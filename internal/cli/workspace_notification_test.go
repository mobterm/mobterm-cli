package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAgentWorkspacePromptSharesHookAndObserverOrder(t *testing.T) {
	f := newWorkspaceFixture(t)
	p, s := f.pair[0], f.srv.store
	input, managed := f.completedSession(t)
	api := f.interceptNotices(t)
	old := f.api.Client.Transport
	f.api.Client.Transport = releaseTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			caps := activityCaps(p)
			caps["workspace_requests_v1"] = true
			caps["policy"].(map[string]any)["needs_input"] = true
			data, _ := json.Marshal(caps)
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(data))}, nil
		}
		if strings.HasSuffix(r.URL.Path, "/events") {
			api.eventStatus = 200
			if len(api.posts) == 0 {
				api.eventStatus = 503
			}
		}
		return old.RoundTrip(r)
	})
	e := externalTestEvent()
	w := workspaceSession{ID: digest("external-thread"), Agent: e.Agent, Source: "external", State: "working", NativeID: e.Session}
	row := &workspaceRow{Active: input.q.Operation, Epoch: f.srv.runtime.Epoch, Logical: e.logical()}
	row.setNative(w)
	idx, err := f.srv.loadWorkspace(input.q)
	if err != nil {
		t.Fatal(err)
	}
	idx.Rows[w.ID] = row
	if err = idx.save(s); err != nil {
		t.Fatal(err)
	}
	run, end, err := newWorkspaceRun(w)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	req := workspaceRequest{ID: digest("question"), Kind: "question", nativeTurn: e.Run}
	run.add(workspacePending{request: req})

	// Simulate a hook already active before an upgrade. Its next revision
	// must sort after the prompt in this exact native turn.
	hook := Activity{Agent: e.Agent, Session: e.Session, Instance: e.Session, Run: e.Run, State: "running", Occurrence: randomID(), CodexRoot: true}
	locator := Locator{InstallationID: p.InstallationID}
	prior := hook
	prior.Run, prior.Occurrence = newRuntimeUUID(), randomID()
	olderKey, older, _, err := applyActivity(f.ctx, s, locator, prior)
	if err != nil {
		t.Fatal(err)
	}
	key, active, _, err := applyActivity(f.ctx, s, locator, hook)
	if err != nil {
		t.Fatal(err)
	}
	db, err := loadRuns(s)
	if err != nil {
		t.Fatal(err)
	}
	older.SourceOrder, active.SourceOrder, db.LastSourceOrder = 7, 8, 8
	db.Runs[olderKey], db.Runs[key] = older, active
	if err = saveRuns(s, db); err != nil {
		t.Fatal(err)
	}
	f.srv.notifyWorkspacePrompt(f.api, input, w.ID, req)
	f.api.Client.Transport = old
	if len(api.posts) != 2 || api.posts[0] != api.posts[1] {
		t.Fatal("a transient delivery failure must retry the identical targeted request")
	}
	body := summaryPlaintext(t, p, api.posts[0])
	source := body["source"].(map[string]any)
	order := int64(source["run_order"].(float64))
	if body["session_id"] != w.ID || body["run_id"] != input.q.Operation || source["session"] != audienceSession(p, e.logical()) ||
		order != sourceOrderBase || order <= time.Now().UnixMicro() {
		t.Fatal("wrong workspace handle, route or sequence")
	}
	hook.State, hook.Reminder, hook.Occurrence = "turn_completed", "turn_completed", randomID()
	_, done, _, err := applyActivity(f.ctx, Store{Dir: s.Dir}, locator, hook)
	if err != nil || done.SourceOrder != order || done.Revision <= 1 {
		t.Fatal("completion would be hidden by the prompt", err)
	}
	prior.State, prior.Reminder, prior.Occurrence = "turn_completed", "turn_completed", randomID()
	_, late, _, err := applyActivity(f.ctx, s, locator, prior)
	if err != nil || late.SourceOrder != 7 {
		t.Fatal("late pre-upgrade run passed a newer turn", err)
	}
	e.Run = newRuntimeUUID()
	f.srv.sendExternal(f.ctx, f.api, input.gate, e, e.logical(), nil)
	db, err = loadRuns(s)
	if err != nil || db.LastSourceOrder != order+1 {
		t.Fatal("daemon observation did not advance the shared sequence", err)
	}
	api.capabilityStatus = 503
	f.srv.notifyWorkspaceTurn(f.api, input, managed, "", false)
	f.srv.notifyWorkspaceTurn(f.api, input, managed, "", false)
	db, err = loadRuns(s)
	if err != nil || db.LastSourceOrder != order+2 {
		t.Fatal("managed completion must reserve exactly one durable order", err)
	}
	event := digest(strings.Join([]string{"agent-workspace", input.q.Pair, input.q.Operation}, "\x00"))
	if intent := db.Intents[event]; intent.Payload.Source == nil || intent.Payload.Source.RunOrder != order+2 {
		t.Fatal("retry changed the completion order")
	}
}

func TestWorkspaceRequestOrderPreservesOtherTurnsAndRejectsExhaustion(t *testing.T) {
	store := RunStore{Runs: map[string]StoredRun{
		"earlier": {Run: "a", State: "running", LogicalSession: "session", SourceOrder: 1},
		"latest":  {Run: "b", State: "running", LogicalSession: "session", SourceOrder: 2},
	}}
	store.advanceWaitingRun("session", "codex", "a", sourceOrderBase)
	if store.Runs["earlier"].SourceOrder != 1 || store.Runs["latest"].SourceOrder != 2 {
		t.Fatal("a late hint changed a different or obsolete run")
	}
	store.LastSourceOrder = 1<<53 - 2
	if n, err := store.nextSourceOrder(); err != nil || n != 1<<53-1 {
		t.Fatal("lost the final exact sequence", err)
	}
	if _, err := store.nextSourceOrder(); err == nil || store.LastSourceOrder != 1<<53-1 {
		t.Fatal("unsafe JSON order")
	}
}

func TestAgentWorkspacePromptNotification(t *testing.T) {
	f := newWorkspaceFixture(t)
	p := f.pair[0]
	var mode atomic.Int32
	events := make(chan Envelope, 10)
	previous := f.api.Client.Transport
	f.api.Client.Transport = releaseTransport(func(r *http.Request) (*http.Response, error) {
		var value any
		switch r.URL.Path {
		case "/v2/pairs/" + p.PairID + "/capabilities":
			caps := activityCaps(p)
			caps["notifications_enabled"] = mode.Load() != 1
			if mode.Load() != 2 {
				caps["workspace_requests_v1"] = true
			}
			caps["policy"].(map[string]any)["needs_input"] = mode.Load() != 3
			value = caps
		case "/v2/pairs/" + p.PairID + "/events":
			var e Envelope
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&e) != nil {
				t.Error("bad request delivery")
			}
			events <- e
			value = map[string]any{"event_id": e.EventID, "state": "accepted", "outbox_handoff": true}
		default:
			return previous.RoundTrip(r)
		}
		body, _ := json.Marshal(value)
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
	})
	transcript := f.claudeLog(t, "local progress")
	native := strings.TrimSuffix(filepath.Base(transcript), ".jsonl")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo '2.1.326 (Claude Code)'; exit 0; fi
IFS= read -r prompt || exit 1
echo '{"type":"system","subtype":"init","session_id":"%[1]s","model":"fixture"}'
for i in 1 2; do
  echo '{"type":"control_request","request_id":"review","request":{"subtype":"can_use_tool","tool_name":"ExitPlanMode","input":{"plan":"Private text"}}}'
done
IFS= read -r first || exit 2
echo '{"type":"result","subtype":"success","session_id":"%[1]s","result":"Done"}'
`, native)
	if err := os.WriteFile(filepath.Join(f.dir, "claude"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	q := f.frame("create", nil)
	q.Agent, q.Directory, q.Text = "claude", f.dir, "Review"
	w := f.relay(t, "send", q).Session
	if w == nil {
		t.Fatal("missing managed session")
	}
	var e Envelope
	select {
	case e = <-events:
	case <-time.After(10 * time.Second):
		t.Fatal("request failed to notify")
	}
	if rows := f.call(t, "inspect", f.frame("list", nil)); len(rows.Sessions) != 1 || rows.Sessions[0].ID != w.ID {
		t.Fatal("new transcript appeared twice while waiting for consent", rows.Error)
	}
	if idx, err := f.srv.loadWorkspace(q); err != nil || idx.Rows[w.ID].NativeID != native || idx.Rows[w.ID].Storage != transcript {
		t.Fatal("native identity not bound to active request", err)
	}
	h := f.call(t, "inspect", f.frame("history", w))
	if len(h.Requests) != 1 {
		t.Fatal("missing native request")
	}
	req := h.Requests[0]
	data := summaryPlaintext(t, p, e)
	source, _ := data["source"].(map[string]any)
	tools, ok := data["tools"].([]any)
	if !ok || len(tools) != 0 || data["active_tool_count"] != float64(0) || data["tools_truncated"] != false ||
		e.Kind != "needs_input" || e.PairID != p.PairID || !bodyHashPattern.MatchString(e.EventID) ||
		e.ExpiresAt > time.Now().Unix()+180 || data["state"] != "waiting_approval" || data["workspace_request_id"] != req.ID ||
		data["session_id"] != w.ID || data["run_id"] != q.Operation || source["session"] != w.NotificationSession {
		t.Fatal("wrong prompt identity")
	}
	for _, k := range []string{"summary", "question_preview", "approval", "interaction", "locator", "detail", "answers"} {
		if _, present := data[k]; present {
			t.Fatalf("extra prompt data: %s", k)
		}
	}
	ctx, err := f.srv.localWorkspaceGate(f.ctx, q, "send")
	if err != nil {
		t.Fatal(err)
	}
	input := workspaceQueued{q: q, gate: *ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)}
	for _, n := range []int32{1, 2, 3} {
		mode.Store(n)
		f.srv.notifyWorkspacePrompt(f.api, input, w.ID, req)
	}
	mode.Store(0)
	mute := f.frame("mute", h.Session)
	on := true
	mute.Enabled = &on
	muted := f.call(t, "send", mute)
	if muted.Session == nil || !muted.Session.Muted {
		t.Fatal("mute failed")
	}
	f.srv.notifyWorkspacePrompt(f.api, input, w.ID, req)
	r := f.frame("respond", muted.Session)
	r.RequestID, r.Decision = req.ID, "deny"
	if response := f.relay(t, "send", r); response.State != "accepted" {
		t.Fatal(response.Error)
	}
	f.srv.jobs.Wait()
	if idx, err := f.srv.loadWorkspace(q); err != nil || idx.Rows[w.ID].Storage != transcript {
		t.Fatal("completed turn lost pinned storage", err)
	}
	f.srv.notifyWorkspacePrompt(f.api, input, w.ID, req)
	if len(events) != 0 {
		t.Fatal("duplicate, suppressed or obsolete request posted")
	}
}
