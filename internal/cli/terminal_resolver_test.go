package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestTerminalResolutionHerdrEnumeration(t *testing.T) {
	f := newWorkspaceFixtureWithDirectory(t)
	t.Setenv("TMUX_TMPDIR", f.dir)
	t.Setenv("XDG_CONFIG_HOME", f.dir)
	f.claudeLog(t, "no window")
	row := f.call(t, "inspect", f.frame("list", nil)).Sessions[0]
	check := func(kind string, issues ...string) {
		t.Helper()
		got := f.call(t, "inspect", f.frame("terminal_resolve", &row))
		res := got.TerminalResolution
		if got.State != "completed" || res == nil || res.Kind != kind || !slices.Equal(res.Issues, issues) {
			t.Errorf("wanted %s %v, got %s %s %+v", kind, issues, got.State, got.Error, res)
		}
	}
	check("unavailable")
	dir := filepath.Join(f.dir, "herdr", "sessions")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	check("unavailable")
	for i := range maxDiscoverySessions {
		if err := os.Mkdir(filepath.Join(dir, strconv.Itoa(i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	check("unavailable")
	if err := os.Mkdir(filepath.Join(dir, "extra"), 0700); err != nil {
		t.Fatal(err)
	}
	check("partial", "limited")
	// A regular file opens successfully but fails when reading entries.
	if err := os.Rename(dir, dir+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, nil, 0600); err != nil {
		t.Fatal(err)
	}
	check("partial", "herdr_unavailable")
}

func TestTerminalResolutionGrantsAndOffline(t *testing.T) {
	for _, directory := range []bool{false, true} {
		t.Run(map[bool]string{false: "workspace-only", true: "directory"}[directory], func(t *testing.T) {
			makeFixture := newWorkspaceFixture
			if directory {
				makeFixture = newWorkspaceFixtureWithDirectory
			}
			f := makeFixture(t)
			t.Setenv("TMUX_TMPDIR", f.dir)
			t.Setenv("XDG_CONFIG_HOME", f.dir)
			f.claudeLog(t, "no window")
			rows := f.call(t, "inspect", f.frame("list", nil)).Sessions
			if len(rows) != 1 || !slices.Contains(rows[0].Actions, "terminal_resolve") {
				t.Fatal("missing negotiation")
			}
			request := func() workspaceRequestFrame { return f.frame("terminal_resolve", &rows[0]) }
			check := func(r workspaceReceipt) {
				if r.State != "completed" || r.TerminalResolution == nil || r.Locator != nil || r.Shell != "" || len(r.TerminalResolution.Candidates) > 0 ||
					(r.TerminalResolution.Reason == "directory_denied") == directory {
					t.Fatalf("invalid resolution %s %s %+v", r.State, r.Error, r.TerminalResolution)
				}
			}
			check(f.call(t, "inspect", request()))
			check(f.relay(t, "inspect", request()))
			offline := func() workspaceReceipt { return inspectOfflineTerminal(t.Context(), f.srv.store, f.api, request()) }
			check(offline())
			if got := inspectOfflineTerminal(t.Context(), f.srv.store, f.api, f.frame("list", nil)); got.State == "completed" {
				t.Error("offline inspection expanded to conversation discovery")
			}
			release, err := lockFile(t.Context(), runtimeLockPath(f.srv.store, digest(f.srv.runtime.APIURL)))
			if err != nil {
				t.Fatal(err)
			}
			before := f.grants.Load()
			blocked := offline()
			release()
			if blocked.State == "completed" || f.grants.Load() != before {
				t.Error("offline path attempted a lookup while a service held the lock")
			}
			f.denied.Store(true)
			if offline().State == "completed" {
				t.Error("cloud denial ignored")
			}
			f.denied.Store(false)
			r := f.srv.runtime
			r.ManualStop = true
			if err := saveRuntimeRecord(f.srv.store, digest(r.APIURL), r); err != nil {
				t.Fatal(err)
			}
			if offline().State == "completed" {
				t.Error("manual stop ignored")
			}
			raw, _ := json.Marshal(request())
			if _, err := parseAgentWorkspace(raw, "send"); err == nil {
				t.Error("accepted mutation")
			}
			if _, err := parseAgentWorkspace(append(raw[:len(raw)-1:len(raw)-1], `,"locator":{}}`...), "inspect"); err == nil {
				t.Error("caller supplied a locator")
			}
		})
	}
}

func TestTerminalResolutionRankingPrivacyAndReplacement(t *testing.T) {
	f := newWorkspaceFixtureWithDirectory(t)
	q := f.frame("terminal_resolve", nil)
	q.SessionID = digest("thread")
	w := workspaceSession{Agent: "codex", NativeID: "01899999-0000-0000-0000-000000000000", Directory: f.dir}
	if err := os.Mkdir(filepath.Join(f.dir, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	pane := func(id string) terminalPane {
		return terminalPane{Locator: Locator{V: 1, Backend: "tmux", Namespace: "/tmp/fixture.sock", InstallationID: q.Installation, ServerIdentity: "1:2:3", WorkspaceID: "$1", ViewID: "@1", PaneID: "%" + id, OccupantID: "tmux-proc-v1:" + digest(id)}, PID: 25, Birth: "private-birth", Agent: "codex", Label: id}
	}
	title, project, other, child, wrong := pane("1"), pane("2"), pane("3"), pane("4"), pane("5")
	wrong.Agent = "claude"
	title.Title = "private-title " + w.NativeID[:29] + "..."
	project.Directory = w.Directory
	child.Directory = filepath.Join(w.Directory, "src")
	rank := func(pp ...terminalPane) []terminalCandidate { return rankTerminalCandidates(f.srv.store, q, w, pp) }
	items := rank(wrong, other, child, project, title, other)
	if len(items) != 4 || items[0].Label != "1" || items[1].Label != "2" || items[2].Label != "4" {
		t.Fatalf("unexpected order %v", items)
	}
	raw, _ := json.Marshal(items)
	for _, secret := range []string{"private-title", w.NativeID[:29], w.Directory, "private-birth"} {
		if strings.Contains(string(raw), secret) {
			t.Fatal("leaked local evidence")
		}
	}
	old := items[0].ID
	title.Locator.ViewID = "@2"
	if rank(title)[0].ID != old {
		t.Fatal("move lost identity")
	}
	title.Birth = "new"
	if rank(title)[0].ID == old {
		t.Fatal("replacement inherited selection")
	}
	title.Birth = "private-birth"
	q.Pair = f.pair[1].PairID
	if rank(title)[0].ID == old {
		t.Fatal("selection leaked between pairs")
	}
}

func TestTerminalResolutionRefreshAndCacheScope(t *testing.T) {
	f := newWorkspaceFixtureWithDirectory(t)
	t.Setenv("TMUX_TMPDIR", f.dir)
	t.Setenv("XDG_CONFIG_HOME", f.dir)
	f.claudeLog(t, "offline")
	row := f.call(t, "inspect", f.frame("list", nil)).Sessions[0]
	q := f.frame("terminal_resolve", &row)
	ctx, err := f.srv.localWorkspaceGate(f.ctx, q, "inspect")
	if err != nil {
		t.Fatal(err)
	}
	g := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	w := idx.Rows[row.ID].native()
	key := terminalHintScope(f.srv, g, q, w)
	cache := &f.srv.board.terminalHints
	cache.put(key, terminalResolution{Kind: "candidates", Reason: "fixture"})
	if got := f.relay(t, "inspect", q); got.TerminalResolution == nil || got.TerminalResolution.Reason != "fixture" {
		t.Fatal("lost scoped display hints")
	}
	if got := f.call(t, "inspect", f.frame("terminal_resolve", &row)); got.TerminalResolution == nil || got.TerminalResolution.Reason == "fixture" {
		t.Fatal("cached SSH verification")
	}
	cache.put(key, terminalResolution{Kind: "candidates", Reason: "fixture"})
	q = f.frame("terminal_resolve", &row)
	q.Fresh = true
	if got := f.relay(t, "inspect", q); got.TerminalResolution == nil || got.TerminalResolution.Reason == "fixture" {
		t.Fatal("ignored refresh")
	}
	if _, ok := cache.get(key, false); ok {
		t.Fatal("an empty refresh retained stale choices")
	}
	q.Action = "terminal"
	raw, _ := json.Marshal(q)
	if _, err := parseAgentWorkspace(raw, "inspect"); err == nil {
		t.Fatal("changed the legacy wire")
	}
	g.Envelope.GrantGeneration++
	if key == terminalHintScope(f.srv, g, q, w) {
		t.Fatal("cache crossed grant")
	}
}
