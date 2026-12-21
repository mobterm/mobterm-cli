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
