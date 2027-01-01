package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// A headless managed task has no terminal. After a desktop TUI continues
// its pinned native transcript, the app can use the same workspace handle.
func (r *workspaceRow) mayHaveTerminal() bool {
	if r.Closed || r.Session.Agent != "codex" && !nativeCompletionAgent(r.Session.Agent) {
		return false
	}
	return r.Session.Source == "external" || r.Session.Source == "managed" && r.Active == "" &&
		r.Legacy == "" && r.NativeRevision != "" && r.Logical != ""
}

// Resolve an opaque workspace handle on demand. No terminal identifiers from
// the request, APNs history or cached directory are trusted as a destination.
func (srv *agentSessionService) inspectWorkspaceTerminal(ctx context.Context, pair Pair, q workspaceRequestFrame, row *workspaceRow) workspaceReceipt {
	return srv.locateWorkspaceTerminal(ctx, pair, q, row, nil)
}

// A terminal control must retain the proven foreground owner on the host.
// Neither a shell hint nor a locator received from a client is write authority.
func (srv *agentSessionService) locateWorkspaceTerminal(ctx context.Context, pair Pair, q workspaceRequestFrame, row *workspaceRow, proven *sessionProcess) workspaceReceipt {
	missing := q.result("failed", "target_unverified")
	w := row.native()
	if !row.mayHaveTerminal() || w.Storage == "" || !validConversationID(w.Agent, w.NativeID) ||
		!workspaceBindingMatches(w, conversationWorkspace(w.Directory)) {
		return missing
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var locator Locator
	var owner sessionProcess
	switch {
	case w.Agent == "codex":
		p, ok := workspaceCodexOwner(ctx, w)
		if !ok || !p.alive() || !nativeForeground(ctx, p.PID) {
			return missing
		}
		if _, tui := codexProcessRole(ctx, p.PID); !tui {
			return missing
		}
		// The process holding a shared app-server's rollout is not its TUI.
		// An embedded TUI must still have this exact root transcript open.
		owner = p
		locator = workspaceCodexPane(ctx, srv.store, q.Installation, w.NativeID, owner)
		header, err := inspectWorkspaceFile("codex", w.Storage)
		if err != nil || header.NativeID != w.NativeID || header.Binding != w.Binding ||
			!nativeOpenDatabase(ctx, owner.PID, w.Storage) {
			return missing
		}
	case nativeCompletionAgent(w.Agent):
		storage, logical := workspaceNativeOwner(w)
		if storage == "" || logical != row.Logical {
			return missing
		}
		d := delivery{VisibleSession: audienceSession(pair, logical), Navigation: &navigationOwner{Agent: w.Agent, Storage: storage}}
		candidate, err := navigationCandidate(srv.store, pair, d)
		if err != nil {
			return missing
		}
		owner = sessionProcess{PID: candidate.PID, Birth: candidate.Birth}
		locator, err = probeNativeOwner(ctx, srv.store, pair, d, time.Now().Unix()+5, navigationChallenge{Workspace: true})
		if err != nil {
			return missing
		}
		if current, err := navigationCandidate(srv.store, pair, d); err != nil || current != candidate {
			return missing
		}
	default:
		return missing
	}

	out := q.result("completed", "")
	if installationOnly(locator) {
		// The legacy contract can return a scoped PTY hint even for an
		// unlisted multiplexer. Enhanced clients can still find candidates
		// when the exact server query timed out.
		if q.Action == "terminal_resolve" && workspaceMultiplexerParent(ctx, owner) {
			return missing
		}
		out.Shell = workspaceShell(pair.PairID, q.SessionID, owner)
		if out.Shell == "" {
			return missing
		}
	} else if locator.InstallationID == q.Installation && locator.validate() == nil &&
		(locator.Backend == "herdr" || locator.Backend == "tmux" && strongTmuxOccupant.MatchString(locator.OccupantID)) {
		out.Locator = &locator
	} else {
		return missing
	}

	// Messages can arrive during the lookup. Recheck the binding, not the
	// transcript revision. A replacement or close cancels this navigation.
	idx, err := srv.loadWorkspace(q)
	latest := idx.Rows[q.SessionID]
	if err != nil || latest == nil || !latest.mayHaveTerminal() || latest.Binding != w.Binding || latest.NativeID != w.NativeID ||
		latest.Session.Source != w.Source || latest.Session.Agent != w.Agent || latest.Storage != w.Storage ||
		!workspaceBindingMatches(w, conversationWorkspace(w.Directory)) || !nativeForeground(ctx, owner.PID) || !owner.alive() || ctx.Err() != nil {
		return missing
	}
	if proven != nil {
		if latest.Active != "" || latest.Session.Revision != w.Revision || latest.Stamp != row.Stamp {
			return missing
		}
		*proven = owner
	}
	public := latest.public(pair)
	out.Session = &public
	return out
}

// This hint can only match a PTY still owned by the phone. A fresh lookup
// over its own control channel is needed before selecting that existing tab.
func workspaceShell(pair, session string, owner sessionProcess) string {
	sid, err := unix.Getsid(owner.PID)
	if err != nil || sid <= 1 {
		return ""
	}
	root, err := codexProcessParent(sid)
	if err != nil || root <= 1 || !owner.alive() {
		return ""
	}
	return workspaceShellHint(pair, session, root, sid)
}

func workspaceShellHint(pair, session string, root, sid int) string {
	return digest("mobterm/workspace/shell/1\n" + pair + "\n" + session + "\n" + strconv.Itoa(root) + "\n" + strconv.Itoa(sid))
}

// Herdr stores the default socket and named sessions in distinct locations.
// Keep known names available to exact lookups even when discovery is partial.
func workspaceHerdrNamespaces(observed []string) ([]string, string) {
	names := slices.Clone(observed)
	if !slices.Contains(names, "default") {
		names = append(names, "default")
	}
	socket, err := herdrSocket("default")
	if err != nil {
		return names, "herdr_unavailable"
	}
	dir, err := os.Open(filepath.Join(filepath.Dir(socket), "sessions"))
	if os.IsNotExist(err) {
		return names, ""
	}
	if err != nil {
		return names, "herdr_unavailable"
	}
	defer dir.Close()
	entries, err := dir.ReadDir(maxDiscoverySessions + 1)
	issue := ""
	if err != nil && err != io.EOF {
		issue = "herdr_unavailable"
	} else if len(entries) > maxDiscoverySessions {
		issue = "limited"
		entries = entries[:maxDiscoverySessions]
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() && herdrSession.MatchString(name) && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names, issue
}

func workspaceCodexPane(ctx context.Context, store Store, installation, thread string, owner sessionProcess) Locator {
	sid, err := unix.Getsid(owner.PID)
	if err != nil || sid <= 1 {
		return Locator{}
	}
	// A prior observation is useful for a custom socket. Never reuse the
	// observed window, pane, process ID or active selection.
	var sockets, namespaces []string
	if runs, err := loadRuns(store); err == nil {
		for _, r := range runs.Runs {
			l := r.Locator
			if r.Agent != "codex" || r.Session != thread || l.InstallationID != installation || l.validate() != nil {
				continue
			}
			if l.Backend == "tmux" && !slices.Contains(sockets, l.Namespace) {
				sockets = append(sockets, l.Namespace)
			}
			if l.Backend == "herdr" && !slices.Contains(namespaces, l.Namespace) {
				namespaces = append(namespaces, l.Namespace)
			}
		}
	}
	tmux, configured, err := workspaceTmux(store)
	if err == nil {
		sockets, _ = inventoryTmuxSockets(append(sockets, configured...))
		sockets = append([]string{""}, sockets...)
	} else {
		sockets = nil
	}
	for _, socket := range sockets {
		if ctx.Err() != nil {
			return Locator{}
		}
		// A stale named server must leave time to try the next socket
		// or a Herdr namespace in the same lookup.
		scan, stop := context.WithTimeout(ctx, 750*time.Millisecond)
		q := workspaceQuery{V: 1, Executable: tmux, Socket: socket}
		raw, err := q.run(scan, "-N", "-u", "list-panes", "-a", "-F", "#{socket_path}\t#{pane_id}\t#{pane_pid}")
		stop()
		if err != nil {
			continue
		}
		for line := range strings.SplitSeq(string(raw), "\n") {
			fields := strings.Split(line, "\t")
			if len(fields) != 3 || fields[2] != strconv.Itoa(sid) || !inventorySameSocket(socket, fields[0]) {
				continue
			}
			l, pid, err := captureTmuxProcess(ctx, tmux, installation, fields[0], fields[1], processIdentity)
			if err != nil || pid != sid {
				return Locator{}
			}
			return l
		}
	}
	// Herdr exposes the shell PID separately from its snapshot. Bracket
	// that read with the socket incarnation and the exact terminal identity.
	names, _ := workspaceHerdrNamespaces(namespaces)
	for _, namespace := range names {
		path, err := herdrSocket(namespace)
		if err != nil {
			continue
		}
		snapshot, instance, err := readHerdrSnapshot(ctx, namespace, "")
		if err != nil || len(snapshot.Panes) > maxPanesPerSession {
			continue
		}
		for _, pane := range snapshot.Panes {
			if ctx.Err() != nil {
				return Locator{}
			}
			if pid, err := herdrShellPID(ctx, path, pane.PaneID); err == nil && pid == sid {
				before, err := locatorFromHerdr(installation, namespace, pane.PaneID, instance, snapshot)
				if err != nil {
					return Locator{}
				}
				after, err := queryHerdrTarget(ctx, installation, namespace, pane.PaneID, pane.TerminalID, instance)
				if err != nil || before != after {
					return Locator{}
				}
				return after
			}
		}
	}
	return Locator{InstallationID: installation}
}

// A process name can disqualify a direct shell, never select a pane.
func workspaceMultiplexerParent(ctx context.Context, owner sessionProcess) bool {
	sid, err := unix.Getsid(owner.PID)
	if err != nil || sid <= 1 {
		return false
	}
	if parent, err := codexProcessParent(sid); err == nil && parent > 1 {
		raw, err := commandOutput(ctx, "/bin/ps", "-p", strconv.Itoa(parent), "-o", "comm=")
		name := filepath.Base(strings.TrimSpace(string(raw)))
		return err == nil && (name == "tmux" || strings.HasPrefix(name, "tmux:") || name == "herdr")
	}
	return false
}
