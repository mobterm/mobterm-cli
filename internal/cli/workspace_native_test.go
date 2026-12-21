package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func (f *workspaceFixture) registerHost(t *testing.T, agent, path, id string) (Locator, Activity) {
	t.Helper()
	claudeNotifyEnvironment(t)
	t.Setenv("CLAUDE_PID", "")
	l, err := captureTarget(f.ctx, f.pair[0].InstallationID)
	if err != nil {
		t.Fatal(err)
	}
	rec := nativeHookRecord{Agent: agent, HostToken: randomID(), Revision: nativeAdapterRevision}
	if err = f.srv.store.writeJSON(nativeRecordName(agent), rec); err != nil {
		t.Fatal(err)
	}
	a := Activity{Agent: agent, Session: id, Instance: id, NativeStorage: path, Run: randomID(), Occurrence: randomID()}
	if err = a.identifySession(); err != nil {
		t.Fatal(err)
	}
	pid := replyParent(agent)
	birth, err := processIdentity(pid)
	if err != nil {
		t.Fatal(err)
	}
	host := nativeHost{Agent: agent, PID: pid, Birth: birth, Storage: a.storageID, Logical: a.LogicalSession, Credential: digest(rec.HostToken)}
	if err = f.srv.store.writeJSON(nativeHostsFile, []nativeHost{host}); err != nil {
		t.Fatal(err)
	}
	return l, a
}

func TestAgentWorkspaceExternalReplyHasNoNotificationDependency(t *testing.T) {
	f := newWorkspaceFixture(t)
	s := f.srv.store
	id := newRuntimeUUID()
	dir := filepath.Join(f.dir, ".pi", "agent", "sessions", "demo")
	path := filepath.Join(dir, id+".jsonl")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{"type": "session", "id": id, "cwd": f.dir})
	if err := os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	l, a := f.registerHost(t, "pi", path, id)
	input := replyWaitInput{Version: "1.5.2", Session: id, Run: a.Run, Event: randomID(), Instance: a.Instance, Storage: path, Turn: "test-turn", Expires: time.Now().Unix() + 45}
	waiter, err := replyRegistration(s, "pi", input, l, true)
	if err != nil || len(waiter.Pairs) != 0 || len(waiter.WorkspacePairs) != 2 {
		t.Fatal("incorrect independent audience", err)
	}
	db, err := loadRuns(s)
	if err != nil {
		t.Fatal(err)
	}
	a.Occurrence, a.State, a.Reminder = waiter.Cursor, "turn_completed", "turn_completed"
	if !advanceReplyHead(&db, a, replyScope(l.InstallationID, a.LogicalSession), time.Now().Unix()) || saveRuns(s, db) != nil {
		t.Fatal("no current source")
	}
	list := f.relay(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 1 || !slices.Contains(list.Sessions[0].Actions, "reply") {
		t.Fatal("held source missing", list.Sessions, list.Error)
	}
	reply := f.frame("reply", &list.Sessions[0])
	reply.Text = "Use the original native host"
	out := f.relay(t, "send", reply)
	if out.State != "working" {
		t.Fatal("reply not claimed", out.Error)
	}
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	value, err := waitForReplyDecision(ctx, s, f.api, waiter)
	if err != nil {
		t.Fatal(err)
	}
	msg, ok := value.(map[string]any)
	if !ok || msg["text"] != reply.Text || msg["decision_id"] != reply.Operation {
		t.Fatal("wrong native dispatch")
	}
	frame := replyOwnerFrame{V: 1, Source: waiter.SourceID, Owner: waiter.OwnerToken, Decision: reply.Operation}
	allowed, err := replyNativeCommand(ctx, s, f.api, "authorize", bytes.NewReader(interactionFrameBytes(frame)))
	if err != nil || allowed.(map[string]any)["allowed"] != true {
		t.Fatal("owner could not authorize", err)
	}
	allowed, err = replyNativeCommand(ctx, s, f.api, "authorize", bytes.NewReader(interactionFrameBytes(frame)))
	if err != nil || allowed.(map[string]any)["allowed"] != false {
		t.Fatal("duplicate dispatch permitted")
	}
	frame.State = "native_accepted"
	if _, err = replyNativeCommand(ctx, s, f.api, "receipt", bytes.NewReader(interactionFrameBytes(frame))); err != nil {
		t.Fatal(err)
	}
	f.srv.jobs.Wait()
	if again := f.call(t, "send", reply); again.State != "accepted" {
		t.Fatal("receipt lost", again.State, again.Error)
	}
	decision, err := readReply(s, waiter.SourceID)
	if err != nil || decision.Frame == nil || decision.Frame.Text != "" || decision.Frame.Event != "" || decision.WorkspaceClaim == "" {
		t.Fatal("unexpected retained body or notification", err)
	}
}

func TestAgentWorkspaceExternalQuestionAndObserver(t *testing.T) {
	f := newWorkspaceFixture(t)
	s := f.srv.store
	path := f.claudeLog(t, "choose")
	nativeID := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	l, a := f.registerHost(t, "claude", path, nativeID)
	a.State, a.Reminder = "waiting_input", "needs_input"
	if workspacePromptAudience(s, l, a, "question") != nil {
		t.Fatal("held an unattended prompt")
	}
	list := f.relay(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 1 || workspacePromptAudience(s, l, a, "question") == nil {
		t.Fatal("observer could not register", list.Error)
	}
	spec := InteractionSpec{Kind: "question", Title: "Select a branch", SupportedActions: []string{"answer", "cancel", "release"}, Fields: []InteractionField{{ID: "branch", Type: "string", Label: "Branch", Required: true, Options: []InteractionOption{{ID: "1", Label: "Main"}, {ID: "2", Label: "Release"}}}}}
	ctx, abort := context.WithTimeout(f.ctx, 10*time.Second)
	defer abort()
	ctx, finishSenders := withInteractionSenders(ctx)
	type answer struct {
		d   *InteractionDecision
		err error
	}
	done := make(chan answer, 1)
	go func() {
		d, err := interactionNativeWait(ctx, s, f.api, l, a, spec)
		finishSenders()
		done <- answer{d, err}
	}()
	var history workspaceReceipt
	f.until(t, func() bool {
		select {
		case early := <-done:
			t.Fatal("prompt exited before decision", early.err)
		default:
		}
		history = f.call(t, "inspect", f.frame("history", &list.Sessions[0]))
		return len(history.Requests) > 0
	})
	req := history.Requests[0]
	if req.Kind != "question" || len(req.Fields) != 1 || !slices.Equal(req.Fields[0].Options, []string{"Main", "Release"}) || slices.Contains(req.Actions, "release") {
		t.Fatal("bad question projection", req)
	}
	q := f.frame("respond", history.Session)
	q.RequestID, q.Decision = req.ID, "answer"
	q.Answers = map[string]json.RawMessage{"branch": json.RawMessage(`"Release"`)}
	got := f.relay(t, "send", q)
	if got.State != "accepted" {
		t.Fatal("question refused", got.Error)
	}
	reply := <-done
	if reply.err != nil || reply.d == nil || reply.d.ResponseJSON != `{"answers":{"branch":"2"}}` {
		t.Fatal("wrong native answer", reply.err)
	}
	stored, e := interactionRead(s, req.ID)
	if e != nil || stored.Workspace == nil || stored.Workspace.Claim == "" || len(stored.Pairs) != 0 {
		t.Fatal("answer broadened an old grant", e)
	}
	second := f.frame("respond", got.Session)
	second.RequestID, second.Decision = req.ID, "cancel"
	if reply := f.call(t, "send", second); reply.State == "accepted" {
		t.Fatal("duplicate decision")
	}
}

func TestAgentWorkspaceNativeChangesAndInterruption(t *testing.T) {
	f := newWorkspaceFixture(t)
	path := f.claudeLog(t, "before")
	f.call(t, "inspect", f.frame("list", nil))
	key := digest(f.pair[0].APIURL)
	before := watchWorkspaceSessions(f.ctx, f.srv.store, key)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString("\n")
	file.Close()
	if err != nil || watchWorkspaceSessions(f.ctx, f.srv.store, key) == before {
		t.Fatal("unhooked native activity did not advance watch")
	}
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo '2.1.326 (Claude Code)'; exit 0; fi
IFS= read -r prompt || exit 30
echo '{"type":"system","subtype":"init","session_id":"` + newRuntimeUUID() + `","model":"fixture"}'
echo '{"type":"stream_event","event":{"delta":{"type":"text_delta","text":"still working"}}}'
IFS= read -r stop
`
	if err = os.WriteFile(filepath.Join(f.dir, "claude"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	create := f.frame("create", nil)
	create.Agent, create.Directory, create.Text = "claude", f.dir, "Wait"
	w := f.call(t, "send", create).Session
	if w == nil {
		t.Fatal("create failed")
	}
	f.until(t, func() bool { return len(f.call(t, "inspect", f.frame("history", w)).Messages) > 1 })
	next := f.frame("queue", w)
	next.Text = "Dropped"
	queued := f.call(t, "send", next)
	if queued.State != "queued" {
		t.Fatal("queue failed", queued.Error)
	}
	interrupt := f.frame("interrupt", queued.Session)
	if got := f.relay(t, "send", interrupt); got.State != "accepted" {
		t.Fatal("interrupt failed", got.Error)
	}
	f.srv.jobs.Wait()
	if got := f.call(t, "status", workspaceRequestFrame{agentSessionID: next.agentSessionID}); got.Error != "queue_cancelled" || got.Session.State != "stopped" {
		t.Fatal("queue survived interrupt", got.Error)
	}
}
