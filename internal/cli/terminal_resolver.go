package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Only exact results can supply the legacy locator or shell. A candidate is
// an explicit window choice, scoped to this Pair, chat AND foreground process.
// Never use it to answer, resume, approve, or close a conversation.
type terminalResolution struct {
	Kind       string              `json:"kind"`
	Reason     string              `json:"reason,omitempty"`
	Issues     []string            `json:"issues,omitempty"`
	Candidates []terminalCandidate `json:"candidates,omitempty"`
}

type terminalCandidate struct {
	ID      string   `json:"id"`
	Locator Locator  `json:"locator"`
	Label   string   `json:"label,omitempty"`
	Match   []string `json:"match"`
	rank    int
}

// Do not fall through when a running daemon failed IPC authentication.
// An offline lookup never launches a daemon, discovers new conversations,
// repairs the index or overrides an explicit stop or revoked grant.
func inspectOfflineTerminal(ctx context.Context, s Store, api API, q workspaceRequestFrame) workspaceReceipt {
	denied := q.result("failed", "runtime_unavailable")
	if q.Action != "terminal" && q.Action != "terminal_resolve" {
		return denied
	}
	key := digest(q.Origin)
	r, err := readRuntimeRecord(s, key)
	if err != nil || r.ManualStop || r.Installation != q.Installation || r.APIURL != q.Origin {
		return denied
	}
	if held, err := runtimeHeld(s, key); err != nil || held {
		return denied
	}
	ctx, cancel := context.WithTimeout(ctx, 14*time.Second)
	defer cancel()
	srv := &agentSessionService{ctx: ctx, store: s, runtime: r}
	out, err := runAgentWorkspace(context.WithValue(ctx, sessionServiceKey{}, srv), s, api, "inspect", q)
	if err != nil {
		return q.result("failed", safeCode(err.Error()))
	}
	return out
}

func (srv *agentSessionService) terminalDirectoryAllowed(ctx context.Context, q workspaceRequestFrame) bool {
	g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok || !g.cloudDirectory || !srv.workspaceAllowed(ctx, q) {
		return false
	}
	r, e := readRuntimeRecord(srv.store, g.Key)
	grant := r.Grants[q.Pair]
	return e == nil && grant.Generation == g.Envelope.GrantGeneration && grant.Confirmed && slices.Contains(grant.Capabilities, runtimeWorkspaceCapability)
}

func (srv *agentSessionService) resolveWorkspaceTerminal(ctx context.Context, pair Pair, q workspaceRequestFrame, row *workspaceRow) workspaceReceipt {
	result := q.result("completed", "")
	resolution := &terminalResolution{Kind: "unavailable"}
	result.TerminalResolution = resolution
	if row.Closed || !registeredAgent(row.Session.Agent) {
		return q.result("failed", "session_unavailable")
	}
	public := row.public(pair)
	result.Session = &public
	w := row.native()
	if w.Source == "managed" && (row.Active != "" || row.Legacy != "" || row.NativeRevision == "" || row.Logical == "") {
		resolution.Reason = "headless"
		return result
	}
	if w.NativeID == "" || !workspaceBindingMatches(w, conversationWorkspace(w.Directory)) {
		return q.result("failed", "target_unverified")
	}
	if row.mayHaveTerminal() {
		exact := srv.inspectWorkspaceTerminal(ctx, pair, q, row)
		if exact.State == "completed" {
			exact.TerminalResolution = &terminalResolution{Kind: "exact"}
			return exact
		}
	}
	if !srv.terminalDirectoryAllowed(ctx, q) {
		resolution.Reason = "directory_denied"
		return result
	}
	hints := &srv.board.terminalHints
	g := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	scope := terminalHintScope(srv, g, q, w)
	cached, reuse := hints.get(scope, g.TrustedLocal || q.Fresh)
	if reuse {
		*resolution = cached
	} else {
		srv.scanTerminalCandidates(ctx, q, w, resolution)
	}
	// Keep a large directory inside the ordinary 96 KiB workspace frame.
	for len(resolution.Candidates) > 0 {
		data, err := json.Marshal(result)
		if err == nil && len(data) < workspaceFrameLimit-1024 {
			break
		}
		resolution.Kind = "partial"
		resolution.Candidates = resolution.Candidates[:len(resolution.Candidates)/2]
	}
	idx, err := srv.loadWorkspace(q)
	latest := idx.Rows[q.SessionID]
	if err != nil || latest == nil || latest.Closed || latest.Active != row.Active || latest.Binding != w.Binding ||
		latest.Session.Source != w.Source || latest.Session.Agent != w.Agent || latest.NativeID != w.NativeID ||
		latest.Storage != w.Storage || latest.Logical != row.Logical || !workspaceBindingMatches(w, conversationWorkspace(w.Directory)) {
		return q.result("failed", "session_changed")
	}
	if !g.cloudGrantFresh() {
		api, ok := ctx.Value(workspaceAPIKey{}).(API)
		if !ok || refreshRuntimeBusinessGrant(ctx, srv.store, api) != nil {
			return q.result("failed", "permission_denied")
		}
	}
	if !srv.terminalDirectoryAllowed(ctx, q) {
		return q.result("failed", "permission_denied")
	}
	if !reuse && !g.TrustedLocal && resolution.Kind == "candidates" && scope == terminalHintScope(srv, g, q, w) {
		hints.put(scope, *resolution)
	}
	return result
}

// One short-lived display list per service. No raw titles, paths, lookup
// proofs or screen contents. Never consumed on SSH, including verification.
type terminalHintCache struct {
	mu    sync.Mutex
	key   string
	until time.Time
	value terminalResolution
}

func terminalHintScope(srv *agentSessionService, g *runtimeBusinessGate, q workspaceRequestFrame, w workspaceSession) string {
	e := g.Envelope
	fields := []any{accessBinding(g.Pair), q.Pair, q.SessionID, w.Binding, w.NativeID, w.Revision,
		e.RunEpoch, e.GrantGeneration, e.CredentialGeneration, e.StopGeneration, srv.board.generation.Load()}
	for _, name := range []string{"runs-v2.json", nativeHostsFile, "workspace-tools.json"} {
		if st, err := os.Lstat(filepath.Join(srv.store.Dir, name)); err == nil {
			fields = append(fields, name, st.ModTime().UnixNano(), st.Size())
		}
	}
	return runtimeWatchHash(fields)
}

func (c *terminalHintCache) get(key string, fresh bool) (terminalResolution, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.key != key {
		return terminalResolution{}, false
	}
	if fresh || !time.Now().Before(c.until) {
		c.key, c.value = "", terminalResolution{}
		return terminalResolution{}, false
	}
	return c.value, true
}
func (c *terminalHintCache) put(key string, value terminalResolution) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.key, c.value, c.until = key, value, time.Now().Add(3*time.Second)
}

func (srv *agentSessionService) scanTerminalCandidates(ctx context.Context, q workspaceRequestFrame, w workspaceSession, resolution *terminalResolution) {
	scan, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	inventory := discoverTerminalInventory(scan, srv.store, q.Installation)
	resolution.Issues = inventory.Issues
	resolution.Candidates = rankTerminalCandidates(srv.store, q, w, inventory.Panes)
	resolution.Reason = "no_running_agent"
	if len(resolution.Candidates) > 0 {
		resolution.Kind = "candidates"
		resolution.Reason = "unconfirmed"
		if w.Agent == "codex" && terminalSharedCodex(scan, w) {
			resolution.Reason = "shared_daemon"
		}
	}
	if inventory.Partial || scan.Err() != nil || len(resolution.Candidates) > 48 {
		resolution.Kind = "partial"
		if len(resolution.Candidates) > 48 {
			resolution.Candidates = resolution.Candidates[:48]
			resolution.Issues = append(resolution.Issues, "limited")
		}
	}
}

// Compare hints on the host. Raw titles, paths, process IDs, native thread
// IDs and command lines are not candidate fields.
func rankTerminalCandidates(store Store, q workspaceRequestFrame, w workspaceSession, panes []terminalPane) []terminalCandidate {
	prior := map[string]bool{}
	if runs, err := loadRuns(store); err == nil {
		for _, r := range runs.Runs {
			if r.Agent == w.Agent && r.Session == w.NativeID && r.Locator.InstallationID == q.Installation && r.Locator.validate() == nil && r.Locator.OccupantID != "" {
				prior[nativeTargetIdentity("", r.Locator)] = true
			}
		}
	}
	// A registered adapter is useful even if several windows are displaying
	// the same session. Only the independent live challenge can auto-select.
	registered := map[sessionProcess]bool{}
	if nativeCompletionAgent(w.Agent) {
		storage, logical := workspaceNativeOwner(w)
		if hosts, err := loadNativeHosts(store); err == nil && storage != "" && len(hosts) <= 256 {
			for _, host := range hosts {
				if host.Agent == w.Agent && host.Storage == storage && host.Logical == logical {
					registered[sessionProcess{host.PID, host.Birth}] = true
				}
			}
		}
	}
	root := terminalGitRoot(w.Directory)
	seen := map[string]bool{}
	var out []terminalCandidate
	for _, p := range panes {
		l := p.Locator
		if p.Agent != w.Agent || p.PID <= 1 || p.Birth == "" || l.InstallationID != q.Installation || l.validate() != nil ||
			(l.Backend != "herdr" && (l.Backend != "tmux" || !strongTmuxOccupant.MatchString(l.OccupantID))) {
			continue
		}
		key := nativeTargetIdentity("", l)
		if seen[key] {
			continue
		}
		seen[key] = true
		id := digest(strings.Join([]string{"mobterm/terminal-choice/1", q.Pair, q.SessionID, key, strconv.Itoa(p.PID), p.Birth}, "\x00"))
		c := terminalCandidate{ID: id, Locator: l, Match: []string{"agent"}}
		if len(p.Label) <= 192 && cleanTerminalText(p.Label) == p.Label && !strings.ContainsAny(p.Label, "\t\n\r") {
			c.Label = p.Label
		}
		if registered[sessionProcess{p.PID, p.Birth}] {
			c.rank += 32
			c.Match = append(c.Match, "registered")
		}
		if prior[key] {
			c.rank += 16
			c.Match = append(c.Match, "previous")
		}
		if len(w.NativeID) >= 12 && (strings.Contains(p.Title, w.NativeID) || w.Agent == "codex" && len(w.NativeID) == 36 && strings.Contains(p.Title, w.NativeID[:29]+"...")) {
			c.rank += 8
			c.Match = append(c.Match, "thread_hint")
		}
		if w.Directory != "" && p.Directory == w.Directory {
			c.rank += 4
			c.Match = append(c.Match, "project")
		} else if root != "" && strings.HasPrefix(p.Directory, root+string(os.PathSeparator)) && terminalGitRoot(p.Directory) == root {
			c.rank += 2
			c.Match = append(c.Match, "repository")
		} else if project := filepath.Base(w.Directory); len(project) >= 3 && strings.Contains(p.Title, project) {
			c.rank++
			c.Match = append(c.Match, "project_hint")
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b terminalCandidate) int {
		if a.rank != b.rank {
			return b.rank - a.rank
		}
		if n := strings.Compare(a.Label, b.Label); n != 0 {
			return n
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// A daemon can confirm the thread is loaded, but it cannot identify which
// client is displaying it. Use thread/read for the explanation only.
func terminalSharedCodex(ctx context.Context, w workspaceSession) bool {
	if !validConversationID("codex", w.NativeID) || w.Storage == "" {
		return false
	}
	probe, cancel := context.WithTimeout(ctx, 550*time.Millisecond)
	defer cancel()
	c, err := openWorkspaceCodex(probe)
	if err != nil {
		return false
	}
	defer c.close()
	thread, err := c.thread(probe, w.NativeID, false)
	return err == nil && thread.Path == w.Storage && (thread.Status.Type == "idle" || thread.Status.Type == "active") && c.current(probe)
}

func terminalGitRoot(dir string) string {
	if !filepath.IsAbs(dir) {
		return ""
	}
	for i := 0; i < 24 && dir != "/"; i++ {
		if info, err := os.Lstat(filepath.Join(dir, ".git")); err == nil && (info.IsDir() || info.Mode().IsRegular()) {
			return dir
		}
		dir = filepath.Dir(dir)
	}
	return ""
}
