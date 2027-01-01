package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Invoked by tests/codex_workspace_fixture.py, never against the developer's
// account. The harness owns the scratch home, executable and loopback model.
func TestWorkspaceProviderCodexIsolatedFixture(t *testing.T) {
	root := os.Getenv("MOBTERM_WORKSPACE_FIXTURE")
	if root == "" {
		t.Skip("requires the isolated Codex fixture")
	}
	wd, err := os.Getwd()
	if err != nil || !filepath.IsAbs(root) || !strings.HasPrefix(filepath.Base(root), "mt-a-") ||
		wd != filepath.Join(root, "work") || os.Getenv("HOME") != filepath.Join(root, "home") ||
		os.Getenv("CODEX_HOME") != filepath.Join(root, "p") || os.Getenv("TMPDIR") != filepath.Join(root, "tmp") {
		t.Fatal("fixture not isolated")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
	defer cancel()
	store := Store{Dir: t.TempDir()}
	if os.Getenv("MOBTERM_FIXTURE_MODE") == "tasks" {
		testWorkspaceNativeTasks(t, root, wd)
		return
	}
	if os.Getenv("MOBTERM_FIXTURE_MODE") == "queue" {
		testWorkspaceNativeQueue(t, root, wd)
		return
	}
	if os.Getenv("MOBTERM_FIXTURE_MODE") == "history" {
		testWorkspaceNativeHistory(t, root, wd)
		return
	}
	if os.Getenv("MOBTERM_FIXTURE_MODE") == "followup" {
		path := os.Getenv("PATH")
		f := newWorkspaceFixture(t)
		t.Setenv("HOME", filepath.Join(root, "home"))
		t.Setenv("CODEX_HOME", filepath.Join(root, "p"))
		t.Setenv("PATH", path)
		create := f.frame("create", nil)
		create.Agent, create.Directory, create.Text = "codex", wd, "probe-async"
		first := f.call(t, "send", create)
		if first.Session == nil || first.State != "working" {
			t.Fatal("create failed", first.Error)
		}
		var history workspaceReceipt
		for ctx.Err() == nil {
			history = f.call(t, "inspect", f.frame("history", first.Session))
			if len(history.Followups) > 0 {
				break
			}
			if history.Session != nil && history.Session.State != "working" {
				t.Fatal("missing live question", history.Session.State, f.call(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID}).Error)
			}
			time.Sleep(100 * time.Millisecond)
		}
		if len(history.Followups) != 1 || len(history.Requests) != 0 || history.Session.State != "working" || !history.Session.HasFollowups ||
			!slices.Equal(history.Followups[0].Fields[0].Options, []string{"A", "B"}) {
			t.Fatal("no native question")
		}
		answer := f.frame("queue", history.Session)
		answer.RequestID = history.Followups[0].ID
		answer.Answers = map[string]json.RawMessage{"q1": json.RawMessage(`"Other answer"`)}
		queued := f.call(t, "send", answer)
		if queued.State != "queued" || queued.Session.HasFollowups {
			t.Fatal("queue receipt", queued.Error)
		}
		if err := os.WriteFile(filepath.Join(root, "followup-queued"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		f.srv.jobs.Wait()
		final := f.call(t, "status", workspaceRequestFrame{agentSessionID: answer.agentSessionID})
		if final.State != "completed" || final.Session.ID != first.Session.ID {
			t.Fatal("async answer", final.State, final.Error)
		}
		history = f.call(t, "inspect", f.frame("history", final.Session))
		if len(history.Followups) != 0 || !slices.ContainsFunc(history.Messages, func(m workspaceMessage) bool {
			return m.Role == "user" && len(m.Blocks) > 0 && m.Blocks[0].Name == codexAsyncTool && m.Blocks[0].Text == "Pick a letter?\n\nOther answer"
		}) {
			t.Fatal("missing native answer projection", history.Error)
		}
		return
	}
	if os.Getenv("MOBTERM_FIXTURE_MODE") == "working" {
		f := newWorkspaceFixture(t)
		t.Setenv("HOME", filepath.Join(root, "home"))
		t.Setenv("CODEX_HOME", filepath.Join(root, "p"))
		list := f.call(t, "inspect", f.frame("list", nil))
		if len(list.Sessions) != 1 || list.Sessions[0].State != "working" || !list.Sessions[0].TextOnly {
			t.Fatalf("working thread discovery: %d rows, %s", len(list.Sessions), list.Error)
		}
		before := f.call(t, "inspect", f.frame("history", &list.Sessions[0]))
		if before.Session == nil || before.Session.Revision != list.Sessions[0].Revision || len(before.Messages) == 0 {
			t.Fatal("list and history disagree on active thread", before.Error)
		}
		q := f.frame("reply", before.Session)
		q.Text = "probe-follow-up"
		result := f.relay(t, "send", q)
		if result.State != "accepted" || result.Session == nil || result.Session.State != "working" {
			t.Fatal("active thread reply", result.State, result.Error)
		}
		if got := f.call(t, "status", workspaceRequestFrame{agentSessionID: q.agentSessionID}); got.State != "accepted" {
			t.Fatal("missing queue receipt", got.State, got.Error)
		}
		if _, err := os.Stat(workspaceHistoryPath(f.srv.store, q.SessionID)); !os.IsNotExist(err) {
			t.Fatal("copied external history during queue handoff")
		}
		return
	}
	if os.Getenv("MOBTERM_FIXTURE_MODE") == "embedded" {
		rows, _, err := discoverWorkspaceSessions(ctx, store)
		if err != nil || len(rows) != 1 || !rows[0].TextOnly || !slices.Contains(rows[0].Actions, "reply") {
			t.Fatalf("embedded discovery: %d rows, %v", len(rows), err)
		}
		w := rows[0]
		w.ID = digest(w.Binding)
		p, ok := workspaceCodexOwner(ctx, w)
		if !ok || !p.valid() || !workspaceEmbeddedCurrent(ctx, w, p) {
			t.Fatal("embedded owner")
		}
		image, err := classicProcessImage(ctx, p.PID, codexExecutable)
		queue := embeddedQueue(ctx, embeddedCodexHome(), p.PID)
		if err != nil || image != filepath.Join(root, "codex") || queue == nil {
			t.Fatal("embedded queue")
		}
		sandbox := os.Getenv("MOBTERM_FIXTURE_SANDBOX")
		if !strings.Contains(sandbox, "(deny network-outbound)") {
			t.Fatal("missing embedded fixture profile")
		}
		// This native helper runs under the same profile as the original
		// embedded TUI. Only its Go verifier needs unsandboxed ps.
		c, err := startWorkspaceCodexChild(ctx, store, "/", agentLaunch{executable: "/usr/bin/sandbox-exec", args: []string{"-p", sandbox, image}, path: "/usr/bin:/bin"})
		if err != nil {
			t.Fatal(err)
		}
		defer c.close()
		q := workspaceRequestFrame{Action: "reply", Text: "probe-follow-up"}
		q.Operation = newRuntimeUUID()
		out, err := c.queueInTerminal(ctx, w, q, p, image, queue)
		if err != nil || out.State != "queued" {
			t.Fatalf("embedded submission: %s %v", out.State, err)
		}
		return
	}
	if os.Getenv("MOBTERM_FIXTURE_MODE") == "managed" {
		catalog, err := workspaceCodexCatalog(ctx, store)
		if err != nil {
			t.Fatal("isolated model discovery", err)
		}
		var model, fast string
		for _, m := range catalog {
			if m.Plan && slices.Contains(m.Efforts, "persistent") && slices.Contains(m.Efforts, "high") {
				if i := slices.IndexFunc(m.Speeds, func(s workspaceSpeed) bool { return s.Label == "Fast" }); i >= 0 {
					model, fast = m.ID, m.Speeds[i].ID
					break
				}
			}
		}
		if model == "" {
			t.Fatal("pinned build did not advertise the expected reasoning, speed and plan options")
		}
		var opened workspaceSession
		for _, action := range []string{"create", "reply"} {
			if action == "create" {
				opened.ID = digest("managed")
			}
			q := workspaceRequestFrame{Action: action, Agent: "codex", Text: "probe-question", Directory: wd}
			q.Operation = newRuntimeUUID()
			q.Model, q.Options = model, &workspaceModelOptions{Effort: "persistent", Speed: fast, Mode: "plan"}
			done := make(chan error, 1)
			if action == "create" {
				go func(w workspaceSession) {
					for range 300 {
						if req := liveWorkspaceRequests(w); len(req) == 1 {
							_, err := actWorkspaceSession(ctx, store, w, workspaceFixtureAnswer(req[0].ID), nil)
							done <- err
							return
						}
						select {
						case <-ctx.Done():
							done <- ctx.Err()
							return
						case <-time.After(100 * time.Millisecond):
						}
					}
					cancel()
					done <- errProviderUnavailable
				}(opened)
			} else {
				q.Text = "probe-follow-up"
				q.Options = &workspaceModelOptions{Effort: "high", Speed: "default", Mode: "default"}
			}
			result, err := actWorkspaceSession(ctx, store, opened, q, nil)
			if err != nil || result.State != "completed" || len(result.Messages) == 0 || action == "reply" && result.Session.NativeID != opened.NativeID {
				t.Fatalf("managed %s: %s %v", action, result.State, err)
			}
			if action == "create" {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			} else if !workspaceFixtureHasImage(result.Messages) {
				t.Fatal("missing managed generated image")
			}
			opened = result.Session
		}
		// Verify the native contexts in the fixture's one disposable rollout,
		// independently of what MobTerm reports in its session receipt.
		files, err := filepath.Glob(filepath.Join(root, "p/sessions/*/*/*/*.jsonl"))
		if err != nil || len(files) != 1 {
			t.Fatal("expected exactly one managed rollout")
		}
		file, err := os.Open(files[0])
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		dec := json.NewDecoder(file)
		var applied []string
		for dec.More() {
			var row struct {
				Type    string
				Payload struct {
					Model, Effort string
					Mode          struct{ Mode string } `json:"collaboration_mode"`
				}
			}
			if err := dec.Decode(&row); err != nil {
				t.Fatal(err)
			}
			if row.Type == "turn_context" && row.Payload.Model == model {
				applied = append(applied, row.Payload.Effort+"/"+row.Payload.Mode.Mode)
			}
		}
		if !slices.Equal(applied, []string{"persistent/plan", "high/default"}) {
			t.Fatal("native turn contexts did not match selection and reset")
		}
		return
	}
	// This third client only observes broadcasts. It must not resume the
	// TUI or answer its question.
	observed := make(chan externalEvent, 32)
	observer, stopObserver := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		observeCodex(observer, store, func(e externalEvent) {
			select {
			case observed <- e:
			case <-observer.Done():
			}
		})
	}()
	defer func() { stopObserver(); <-done }()
	expect := func(state string) externalEvent {
		t.Helper()
		deadline := time.After(9 * time.Second)
		for {
			select {
			case e := <-observed:
				if e.State == state && e.Session == os.Getenv("MOBTERM_FIXTURE_THREAD") {
					return e
				}
			case <-deadline:
				t.Fatalf("missing external %s broadcast", state)
			}
		}
	}
	waiting := expect("waiting_input")
	if waiting.Live == nil || !waiting.Live(ctx) {
		t.Fatal("waiting thread lost")
	}
	find := func(state string) workspaceSession {
		rows, _, err := discoverWorkspaceSessions(ctx, store)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.Agent == "codex" && r.NativeID == os.Getenv("MOBTERM_FIXTURE_THREAD") && r.State == state {
				r.ID = digest(r.Binding)
				return r
			}
		}
		return workspaceSession{}
	}
	session := find("waiting")
	if session.NativeID == "" {
		c, err := openWorkspaceCodex(ctx)
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		defer c.close()
		_, err = c.thread(ctx, os.Getenv("MOBTERM_FIXTURE_THREAD"), false)
		t.Fatalf("list missing TUI, native read error: %v", err)
	}
	messages, requests, err := readWorkspaceSession(ctx, nil, session)
	if err != nil || len(messages) == 0 || len(requests) != 1 {
		t.Fatalf("history messages=%d requests=%d err=%v", len(messages), len(requests), err)
	}
	req := requests[0]
	if req.Kind != "question" || len(req.Fields) != 1 || !slices.Contains(req.Fields[0].Options, "Second") {
		t.Fatal("native request lost choices")
	}
	q := workspaceFixtureAnswer(req.ID)
	res, err := actWorkspaceSession(ctx, store, session, q, nil)
	if err != nil || res.State != "accepted" {
		t.Fatalf("answer: %s %v", res.State, err)
	}
	for range 30 {
		time.Sleep(120 * time.Millisecond)
		if row := find("idle"); row.ID == session.ID {
			session = row
			break
		}
	}
	if completed := expect("turn_completed"); completed.Run != waiting.Run || waiting.Live(ctx) {
		t.Fatal("external completion did not settle the same turn")
	}
	if session.State != "idle" {
		t.Fatal("TUI did not consume reply")
	}
	if _, err := actWorkspaceSession(ctx, store, session, q, nil); err == nil {
		t.Fatal("stale request reused")
	}
	q = workspaceRequestFrame{Action: "reply", Text: "probe-follow-up"}
	q.Operation = newRuntimeUUID()
	res, err = actWorkspaceSession(ctx, store, session, q, nil)
	if err != nil || res.State != "completed" || res.Session.NativeID != session.NativeID || len(res.Messages) == 0 {
		t.Fatalf("same thread reply: %s %v", res.State, err)
	}
	if !workspaceFixtureHasImage(res.Messages) {
		t.Fatal("live generated image missing")
	}
	history, _, err := readWorkspaceSession(ctx, nil, session)
	if err != nil || !workspaceFixtureHasImage(history) {
		t.Fatalf("history image: %v", err)
	}
	files, err := readWorkspaceFile(ctx, session)
	if err != nil || !workspaceFixtureHasImage(files) || !slices.ContainsFunc(files, func(m workspaceMessage) bool { return m.Role == "user" && m.Blocks[0].Text == "probe-question" }) {
		t.Fatalf("persisted native transcript: %v", err)
	}
}

func workspaceFixtureHasImage(messages []workspaceMessage) bool {
	for _, m := range messages {
		for _, b := range m.Blocks {
			if b.Kind == "image" && b.MIME == "image/png" && len(b.Data) > 0 {
				return true
			}
		}
	}
	return false
}

func workspaceFixtureAnswer(id string) workspaceRequestFrame {
	return workspaceRequestFrame{Action: "respond", RequestID: id, Decision: "answer", Answers: map[string]json.RawMessage{"choice": json.RawMessage(`"Second"`)}}
}
