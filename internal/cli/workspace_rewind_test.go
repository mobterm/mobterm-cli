package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func historyRepositoryFixture(t *testing.T, dir string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "fixture.txt"}, {"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "fixture"}} {
		if _, err := workspaceGit(t.Context(), dir, args...); err != nil {
			t.Fatal(args, err)
		}
	}
	return historyCommit(t.Context(), dir)
}

// Called only by the disposable, network-isolated Darwin Codex harness.
func testWorkspaceNativeHistory(t *testing.T, root, dir string) {
	path := os.Getenv("PATH")
	f := newWorkspaceFixture(t)
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "p"))
	t.Setenv("PATH", path)
	historyRepositoryFixture(t, dir)
	submit := func(q workspaceRequestFrame) workspaceReceipt {
		t.Helper()
		initial := f.call(t, "send", q)
		if initial.Session == nil || initial.State != "working" {
			t.Fatal(q.Action, "send", initial.State, initial.Error)
		}
		f.srv.jobs.Wait()
		status := f.call(t, "status", workspaceRequestFrame{agentSessionID: q.agentSessionID})
		if status.State != "completed" || status.Session == nil || status.Session.ID != initial.Session.ID {
			t.Fatal(q.Action, "status", status.State, status.Error)
		}
		again := f.call(t, "send", q)
		if again.Session == nil || again.Session.ID != initial.Session.ID || again.State != "completed" {
			t.Fatal("replayed activity")
		}
		return f.call(t, "inspect", f.frame("history", status.Session))
	}
	first := f.frame("create", nil)
	first.Agent, first.Directory, first.Text = "codex", dir, "fixture-first"
	hist := submit(first)
	second := f.frame("reply", hist.Session)
	second.Text = "fixture-second"
	hist = submit(second)
	if hist.Session == nil || !slices.Contains(hist.Session.Actions, "rewind_files") {
		t.Fatal("no checkpoints", hist.Error)
	}
	if !slices.ContainsFunc(hist.Messages, func(m workspaceMessage) bool {
		return m.ID == second.Operation && slices.Contains(m.HistoryActions, "rewind_files")
	}) {
		t.Fatal("no message capability")
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"native_fork", "rewind", "rewind_files", "edit_retry"} {
		change := f.frame(action, hist.Session)
		change.Through = second.Operation
		if action == "native_fork" {
			change.Through = first.Operation
		}
		if action == "edit_retry" {
			change.Text = "fixture-retry"
		}
		result := submit(change)
		if result.Session == nil || result.Session.Parent != hist.Session.ID || result.Session.ID == hist.Session.ID {
			t.Fatal(action, "not a child")
		}
		var prompts []string
		for _, m := range result.Messages {
			if m.Role == "user" {
				prompts = append(prompts, m.quotedText(false))
			}
		}
		want := []string{"fixture-first"}
		if action == "edit_retry" {
			want = append(want, "fixture-retry")
		}
		if !slices.Equal(prompts, want) {
			t.Fatal(action, "wrong prefix", prompts)
		}
		got, err := os.ReadFile(filepath.Join(result.Session.Directory, "fixture.txt"))
		restored := action == "rewind_files"
		if err != nil || restored != (result.Session.Directory != dir) || restored != (string(got) == "original") {
			t.Fatal(action, "wrong directory", err)
		}
	}
	beforeFirst := f.frame("rewind", hist.Session)
	beforeFirst.Through = first.Operation
	if empty := submit(beforeFirst); empty.Session == nil || len(empty.Messages) != 0 || !slices.Contains(empty.Session.Actions, "reply") {
		t.Fatal("first turn rewind")
	}
	after := f.call(t, "inspect", f.frame("history", hist.Session))
	if after.Session.Revision != hist.Session.Revision || len(after.Messages) != len(hist.Messages) {
		t.Fatal("source history changed")
	}
}

func TestWorkspaceHistoryCheckpoint(t *testing.T) {
	f := newWorkspaceFixture(t)
	dir := filepath.Join(f.dir, "repo")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	commit := historyRepositoryFixture(t, dir)
	w := workspaceSession{Agent: "codex", Source: "managed", Directory: dir}
	capture := func() string { return f.srv.captureHistoryCheckpoint(t.Context(), w, workspaceRequestFrame{}) }
	if got := capture(); got != commit || !validHistoryCheckpoint(got) {
		t.Fatal("missing clean checkpoint")
	}
	if err := os.WriteFile(filepath.Join(dir, "untouched"), []byte("not tracked"), 0600); err != nil {
		t.Fatal(err)
	}
	if capture() != "" {
		t.Fatal("untracked files allowed")
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture.txt"), []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	op := newRuntimeUUID()
	if _, err := restoreHistoryCheckpoint(t.Context(), dir, digest("replaced"), op, commit); err == nil {
		t.Fatal("changed project accepted")
	}
	worktree, err := restoreHistoryCheckpoint(t.Context(), dir, conversationWorkspace(dir), op, commit)
	if err != nil {
		t.Fatal(err)
	}
	for project, want := range map[string]string{dir: "new", worktree: "original"} {
		got, err := os.ReadFile(filepath.Join(project, "fixture.txt"))
		if err != nil || string(got) != want {
			t.Fatal("incorrect worktree", err)
		}
	}
	if _, err := restoreHistoryCheckpoint(t.Context(), dir, conversationWorkspace(dir), op, commit); err == nil {
		t.Fatal("existing worktree reused")
	}
	if _, err := restoreHistoryCheckpoint(t.Context(), dir, conversationWorkspace(dir), newRuntimeUUID(), "HEAD"); err == nil {
		t.Fatal("symbolic revision")
	}
}

func TestWorkspaceHistoryTurnDelta(t *testing.T) {
	f := newWorkspaceFixture(t)
	w := workspaceSession{Agent: "codex", Source: "managed", State: "working", ID: digest("source"), NativeID: newRuntimeUUID(), Binding: digest("bound")}
	r := workspaceRow{Active: newRuntimeUUID()}
	r.setNative(w)
	q := f.frame("history", &w)
	m := workspaceMessage{ID: r.Active, Role: "user", Blocks: []workspaceBlock{{Kind: "text", Text: "original"}}}
	timeline := workspaceTimeline{}
	page := func() workspaceReceipt {
		history := []workspaceMessage{m}
		r.decorateHistory(history)
		return timeline.page(f.srv.store, q, r.public(f.pair[0]), history, nil)
	}
	first := page()
	if first.State != "completed" || len(first.Messages) != 1 || len(first.Messages[0].HistoryActions) != 0 {
		t.Fatal("live prompt offered history actions")
	}
	turn := newRuntimeUUID()
	w.State = "idle"
	w.Revision = codexTurnRevision(w.Binding, turn, "completed")
	original := f.frame("create", nil)
	original.Operation = m.ID
	r.rememberHistoryTurn(original, workspaceProviderResult{Session: w, historyTurn: turn, checkpoint: strings.Repeat("a", 40)}, "completed")
	r.setNative(w)
	r.Active = ""
	q.AfterEpoch, q.AfterSequence = first.Epoch, &first.Sequence
	second := page()
	if !second.Delta || second.Epoch != first.Epoch || second.Sequence != first.Sequence+1 || len(second.Messages) != 1 ||
		second.Messages[0].ID != m.ID || second.Messages[0].Position != first.Messages[0].Position ||
		!slices.Contains(second.Messages[0].HistoryActions, "rewind_files") || !slices.Contains(second.Session.Actions, "edit_retry") {
		t.Fatal("settlement did not update the same visible prompt", second)
	}
	bytes, err := json.Marshal(second)
	if err != nil || strings.Contains(string(bytes), turn) || strings.Contains(string(bytes), strings.Repeat("a", 40)) {
		t.Fatal("private anchor leaked")
	}
	q.AfterSequence = &second.Sequence
	r.Active = newRuntimeUUID()
	active := page()
	if !active.Delta || len(active.Messages) != 0 || slices.Contains(active.Session.Actions, "rewind") {
		t.Fatal("prompt replayed on next turn or unsafe live action")
	}
}

func TestWorkspaceHistoryWireAndTargets(t *testing.T) {
	f := newWorkspaceFixture(t)
	w := workspaceSession{Agent: "codex", Source: "managed", State: "idle", ID: digest("source"), NativeID: newRuntimeUUID(), Binding: digest("binding")}
	r := workspaceRow{History: []workspaceHistoryTurn{{Message: newRuntimeUUID(), Turn: newRuntimeUUID()}, {Message: newRuntimeUUID(), Turn: newRuntimeUUID(), Checkpoint: strings.Repeat("a", 40)}}}
	r.setNative(w)
	row := r.public(f.pair[0])
	check := func(q workspaceRequestFrame, valid bool) {
		t.Helper()
		b, _ := json.Marshal(q)
		_, err := parseAgentWorkspace(b, "send")
		if (err == nil) != valid {
			t.Fatal(q.Action, "expected", valid, err)
		}
	}
	for _, action := range []string{"native_fork", "rewind", "rewind_files", "edit_retry"} {
		q := f.frame(action, &row)
		if action == "edit_retry" {
			q.Text = "edited"
		}
		check(q, false)
		q.Through = r.History[1].Message
		check(q, true)
		if !r.permitsHistoryAction(q) {
			t.Fatal("valid selection refused")
		}
		q.Through = r.History[0].Message
		if r.permitsHistoryAction(q) != (action != "rewind_files") {
			t.Fatal("sibling checkpoint crossed prompts")
		}
		q.Through = newRuntimeUUID()
		if r.permitsHistoryAction(q) {
			t.Fatal("unknown prompt accepted")
		}
		q.Directory = "/elsewhere"
		check(q, false)
		q.Directory = ""
		if action == "edit_retry" {
			q.Text = "   "
		} else {
			q.Text = "wrong"
		}
		check(q, false)
	}
	for _, version := range []string{"", "0.179.0", "0.180.0-beta.1"} {
		if codexSupportsHistory(version) {
			t.Fatal("unsafe fork protocol")
		}
	}
	if !codexSupportsHistory("0.180.0") {
		t.Fatal("known host unsupported")
	}
}
