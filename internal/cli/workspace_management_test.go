package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAgentWorkspacePlansFormsAndExplicitToolGate(t *testing.T) {
	f := newWorkspaceFixture(t)
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo '2.1.326 (Claude Code)'; exit 0; fi
IFS= read -r prompt || exit 1
echo '{"type":"system","subtype":"init","session_id":"%[1]s","model":"fixture"}'
echo '{"type":"control_request","request_id":"review","request":{"subtype":"can_use_tool","tool_name":"ExitPlanMode","input":{"plan":"Review this plan"}}}'
IFS= read -r first || exit 2
case "$first" in *"allow"*) ;; *) exit 3 ;; esac
echo '{"type":"control_request","request_id":"unsafe","request":{"subtype":"can_use_tool","tool_name":"ExitPlanMode","input":{"allowedPrompts":[{"tool":"Bash"}]}}}'
IFS= read -r second || exit 4
case "$second" in *"deny"*) ;; *) exit 5 ;; esac
echo '{"type":"result","subtype":"success","session_id":"%[1]s","result":"Done"}'
`, newRuntimeUUID())
	if err := os.WriteFile(filepath.Join(f.dir, "claude"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	request := f.frame("create", nil)
	request.Agent, request.Directory, request.Text = "claude", f.dir, "Review"
	w := f.relay(t, "send", request).Session
	if w == nil {
		t.Fatal("create failed")
	}
	var prior string
	for _, decision := range []string{"allow_once", "deny"} {
		var page workspaceReceipt
		f.until(t, func() bool {
			page = f.call(t, "inspect", f.frame("history", w))
			return len(page.Requests) == 1 && page.Requests[0].ID != prior
		})
		req := page.Requests[0]
		if req.Kind != "plan" || decision == "allow_once" && req.Detail != "Review this plan" || decision == "deny" && !slices.Equal(req.Actions, []string{"deny"}) {
			t.Fatal("incomplete or overly broad proposal", req)
		}
		answer := f.frame("respond", page.Session)
		answer.RequestID, answer.Decision = req.ID, decision
		if got := f.relay(t, "send", answer); got.State != "accepted" {
			t.Fatal("plan acknowledgement", got.Error)
		}
		prior = req.ID
	}
	f.srv.jobs.Wait()
	if got := f.call(t, "status", workspaceRequestFrame{agentSessionID: request.agentSessionID}); got.State != "completed" {
		t.Fatal("did not reach original native request", got.Error)
	}
	// Verify option projection, native limits and explicit tool consent.
	form := json.RawMessage(`{"id":"frm_pair","sessionID":"ses_testing","title":"Options","fields":[{"key":"branch","type":"multiselect","options":[{"value":"main","label":"Main"}],"required":true},{"key":"count","type":"integer","maximum":10}]}`)
	spec, err := openCodeFormSpec(form, "ses_testing")
	if err != nil {
		t.Fatal(err)
	}
	spec.Agent = "opencode"
	if r, ok := workspaceInteractionRequest(spec); !ok || len(r.Fields) != 2 || r.Fields[0].Options[0] != "Main" {
		t.Fatal("bad OpenCode form")
	}
	q := workspaceRequestFrame{Decision: "answer", Answers: map[string]json.RawMessage{"branch": json.RawMessage(`["Main"]`), "count": json.RawMessage("5")}}
	if response, err := workspaceInteractionAnswers(spec, q); err != nil || !strings.Contains(response, `"branch":["main"]`) {
		t.Fatal("bad OpenCode answer", err)
	}
	q.Answers["count"] = json.RawMessage("11")
	if _, err = workspaceInteractionAnswers(spec, q); err == nil {
		t.Fatal("ignored native constraint")
	}
	if _, proof := workspacePromptProof(f.srv.store, f.pair[0], "pi", "approval"); proof != "" {
		t.Fatal("workspace grant expanded the Pi gate")
	}
	policy := InteractionPolicy{f.pair[0].PairID: {"pi": {"approval": 1}}}
	if err = f.srv.store.writeJSON("interaction-policy-v1.json", policy); err != nil {
		t.Fatal(err)
	}
	if _, proof := workspacePromptProof(f.srv.store, f.pair[0], "pi", "approval"); proof == "" {
		t.Fatal("explicit consent not recognized")
	}
}

func TestAgentWorkspaceFirstScanAfterLegacyClose(t *testing.T) {
	f := newWorkspaceFixture(t)
	p := f.pair[0]
	id := agentSessionID{2, p.APIURL, p.InstallationID, p.PairID, newRuntimeUUID()}
	first := conversationTurn{agentSessionReceipt: agentSessionReceipt{agentSessionID: id, Start: id.Operation, State: "ready", Agent: "pi", Directory: f.dir, Answer: "First"},
		Created: time.Now().Unix(), Binding: accessBinding(p), Request: digest("initial"), Workspace: conversationWorkspace(f.dir), Native: newRuntimeUUID()}
	next, closed := first, first
	first.Next, next.Next = newRuntimeUUID(), newRuntimeUUID()
	next.Operation, next.Answer = first.Next, "Second"
	closed.Operation, closed.State, closed.Answer = next.Next, "closed", ""
	log := conversationLog{first.Operation: first, next.Operation: next, closed.Operation: closed}
	if err := log.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		list := f.call(t, "inspect", f.frame("list", nil))
		if len(list.Sessions) != 1 {
			t.Fatal("closed conversation missing or duplicated")
		}
		w := list.Sessions[0]
		if w.State != "stopped" || w.Summary != "Second" || slices.Contains(w.Actions, "reply") || slices.Contains(w.Actions, "resume") {
			t.Fatal("closed conversation lost its last response or still allows writes")
		}
		page := f.call(t, "inspect", f.frame("history", &w))
		if len(page.Messages) != 2 || page.Messages[0].ID != first.Operation || page.Messages[1].ID != next.Operation {
			t.Fatal("out-of-order or missing legacy answers", page.Error)
		}
	}
}

func TestAgentWorkspaceLegacyTakeoverAndHandoff(t *testing.T) {
	f := newWorkspaceFixture(t)
	p := f.pair[0]
	id := agentSessionID{2, p.APIURL, p.InstallationID, p.PairID, newRuntimeUUID()}
	turn := conversationTurn{agentSessionReceipt: agentSessionReceipt{agentSessionID: id, Start: id.Operation, State: "ready", Agent: "pi", Directory: f.dir, Answer: "Original work"},
		Created: time.Now().Unix(), Binding: accessBinding(p), Request: digest("initial"), Workspace: conversationWorkspace(f.dir), Native: newRuntimeUUID()}
	log := conversationLog{id.Operation: turn}
	if err := log.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	page := f.call(t, "inspect", f.frame("list", nil))
	if len(page.Sessions) != 1 || page.Sessions[0].Summary != turn.Answer {
		t.Fatal("legacy import failed", page.Error)
	}
	w := page.Sessions[0]
	old := agentSessionRequest{agentSessionID: id, Start: id.Operation}
	if workspaceOwnsConversation(f.srv.store, old) {
		t.Fatal("read took over old session")
	}
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo '2.1.326 (Claude Code)'; exit 0; fi
IFS= read -r prompt || exit 3
case "$prompt" in *"Original work"*"Continue here"*) ;; *) exit 4 ;; esac
echo '{"type":"result","subtype":"success","session_id":"%s","result":"Transferred"}'
`, newRuntimeUUID())
	if err := os.WriteFile(filepath.Join(f.dir, "claude"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	q := f.frame("handoff", &w)
	q.Agent, q.Text, q.Through = "claude", "Continue here", id.Operation
	missing := q
	missing.Operation, missing.Through = newRuntimeUUID(), digest("not in this conversation")
	if rejected := f.relay(t, "send", missing); rejected.Error != "session_changed" {
		t.Fatal("stale handoff anchor accepted", rejected.Error)
	}
	first := f.relay(t, "send", q)
	if first.Session == nil || first.Session.Parent != w.ID || first.Session.ID == w.ID || first.Session.Agent != "claude" {
		t.Fatal("wrong handoff", first.Error)
	}
	f.srv.jobs.Wait()
	receipt := f.call(t, "status", workspaceRequestFrame{agentSessionID: q.agentSessionID})
	if receipt.State != "completed" || receipt.Session.Summary != "Transferred" {
		t.Fatal("no handoff", receipt.Error)
	}
	if workspaceOwnsConversation(f.srv.store, old) {
		t.Fatal("handoff took over the original")
	}
	if got := f.call(t, "send", f.frame("close", &w)); got.State != "completed" || !workspaceOwnsConversation(f.srv.store, old) {
		t.Fatal("old writer survived close", got.Error)
	}
}

func TestAgentWorkspaceDeltaAndPartialFork(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.claudeLog(t, strings.Repeat("a", 16<<10)+"STOP")
	page := f.call(t, "inspect", f.frame("list", nil))
	if len(page.Sessions) != 1 {
		t.Fatal("missing external chat", page.Error)
	}
	w := page.Sessions[0]
	h := f.frame("history", &w)
	head := f.relay(t, "inspect", h)
	if len(head.Messages) != 4 || head.LatestID != head.Messages[3].ID || !bodyHashPattern.MatchString(head.LatestDigest) || head.Delta {
		t.Fatal("wrong initial anchor", head.Error, len(head.Messages))
	}
	h.Operation, h.AfterID, h.AfterDigest = newRuntimeUUID(), head.LatestID, head.LatestDigest
	if delta := f.relay(t, "inspect", h); !delta.Delta || len(delta.Messages) != 0 || delta.LatestDigest != h.AfterDigest || delta.Session == nil {
		t.Fatal("unchanged snapshot retransmitted", delta.Error)
	}
	prior := slices.Clone(head.Messages)
	prior[3].Blocks = []workspaceBlock{{Kind: "text", Text: "previous stream contents"}}
	h.AfterDigest = workspaceHistoryPage(f.srv.store, f.frame("history", &w), w, prior, nil).LatestDigest
	if delta := f.call(t, "inspect", h); !delta.Delta || len(delta.Messages) != 1 || delta.Messages[0].ID != head.LatestID {
		t.Fatal("changed last message missing", delta.Error)
	}
	h.AfterID, h.AfterDigest = head.Messages[1].ID, workspaceHistoryPage(f.srv.store, f.frame("history", &w), w, head.Messages[:2], nil).LatestDigest
	if delta := f.call(t, "inspect", h); !delta.Delta || len(delta.Messages) != 2 || delta.Messages[0].ID != head.Messages[2].ID {
		t.Fatal("delta lost new messages", delta.Error)
	}
	h.Limit = 1
	if full := f.call(t, "inspect", h); full.Delta || len(full.Messages) != 1 || full.Next == "" {
		t.Fatal("truncated delta was accepted", full.Error)
	}
	h.Limit, h.AfterID = 0, digest("evicted")
	if full := f.call(t, "inspect", h); full.Delta || len(full.Messages) != 4 {
		t.Fatal("unknown anchor did not reset", full.Error)
	}
	h.Cursor = head.Messages[2].ID
	b, _ := json.Marshal(h)
	if _, err := parseAgentWorkspace(b, "inspect"); err == nil {
		t.Fatal("ambiguous cursor accepted")
	}
	fork := f.frame("fork", &w)
	fork.Text, fork.Through = "Continue", head.Messages[2].ID
	messages, err := f.srv.workspaceContext(f.ctx, fork, f.pair[0])
	if err != nil || len(messages) != 3 || messages[2].ID != fork.Through || strings.Contains(workspaceTransferText(messages, "Continue"), "STOP") {
		t.Fatal("fork leaked later content", err)
	}
}

func TestAgentWorkspaceWorktreeReceiptAndRestart(t *testing.T) {
	f := newWorkspaceFixture(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	dir := filepath.Join(f.dir, "project")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=Test", "-c", "user.email=test@example.invalid", "commit", "-qm", "fixture", "--allow-empty"}} {
		if _, err := workspaceGit(t.Context(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	q := f.frame("list", nil)
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	id := digest("project")
	row := &workspaceRow{Session: workspaceSession{ID: id, Source: "managed", Directory: dir, Agent: "claude", State: "idle", Title: "Project"}, Project: conversationWorkspace(dir)}
	idx.Rows[id] = row
	if err = idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	w := row.public(f.pair[0])
	change := f.frame("worktree", &w)
	change.Project = json.RawMessage("{}")
	out := f.relay(t, "send", change)
	if out.State != "completed" || !bytes.Contains(out.Project, []byte("directory")) {
		t.Fatal("worktree failed", out.State, out.Error)
	}
	for _, retry := range []workspaceReceipt{f.call(t, "send", change), f.relay(t, "status", workspaceRequestFrame{agentSessionID: change.agentSessionID})} {
		if retry.State != "completed" || !bytes.Equal(retry.Project, out.Project) {
			t.Fatal("worktree result changed", retry.Error)
		}
	}
	idx, err = f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	aborted := f.frame("create", nil)
	idx.Claims[aborted.Operation] = workspaceClaim{Created: time.Now().Unix(), Hash: runtimeWatchHash(aborted), State: "working", SessionID: id, Binding: accessBinding(f.pair[0]), Epoch: "prior"}
	idx.Rows[id].Active, idx.Rows[id].Epoch = aborted.Operation, "prior"
	if err = idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	status := f.call(t, "status", workspaceRequestFrame{agentSessionID: aborted.agentSessionID})
	if status.State != "unknown" || status.Session.State != "unknown" || slices.Contains(status.Session.Actions, "reply") {
		t.Fatal("restart permitted blind replay")
	}
}

func TestAgentWorkspaceQueuedReplyRevalidatesLocalConsent(t *testing.T) {
	f := newWorkspaceFixture(t)
	w := workspaceSession{ID: digest("chat"), Agent: "codex", Source: "managed", Actions: []string{"queue"}}
	q := f.frame("queue", &w)
	ctx, err := f.srv.localWorkspaceGate(f.ctx, q, "send")
	if err != nil || !workspaceActionAllowed(f.srv.store, f.pair[0], w, q) {
		t.Fatal("initial grant", err)
	}
	input := workspaceQueued{q: q, gate: *ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)}
	if err = f.srv.store.writeJSON("reply-activations-v1.json", replyActivations{q.Pair: {appendScope: {Revision: 2}}}); err != nil {
		t.Fatal(err)
	}
	_, err = f.srv.doWorkspaceTurn(f.ctx, f.api, w, input, nil, &workspaceJob{})
	if err == nil || err.Error() != "authorization_changed" || workspaceActionAllowed(f.srv.store, f.pair[0], w, q) {
		t.Fatal("queued reply ignored a revoked legacy activation", err)
	}
}

func TestAgentWorkspaceConditionalFieldsAndVerification(t *testing.T) {
	raw := json.RawMessage(`{"id":"frm_pair","sessionID":"ses_testing","title":"Options","fields":[{"key":"branch","type":"multiselect","options":[{"value":"main","label":"Main"},{"value":"dev","label":"Develop"}],"required":true},{"key":"count","type":"integer","minimum":1,"maximum":10,"required":true,"when":[{"key":"branch","op":"eq","value":"main"}]},{"key":"auth","type":"external","url":"https://example.test/verify"}]}`)
	read := func(raw json.RawMessage) (InteractionSpec, workspaceRequest, bool) {
		t.Helper()
		spec, e := openCodeFormSpec(raw, "ses_testing")
		if e != nil {
			t.Fatal(e)
		}
		spec.Agent, spec.SessionID = "opencode", "ses_testing"
		r, ok := workspaceInteractionRequest(spec)
		return spec, r, ok
	}
	spec, req, ok := read(raw)
	if !ok || len(req.Fields) != 3 || len(req.Fields[1].When) != 1 || string(req.Fields[1].When[0].Value) != `"Main"` ||
		req.Fields[2].URL != "https://example.test/verify" || !req.Fields[2].Required {
		t.Fatal("lost conditional or verification field", req)
	}
	for _, data := range []struct {
		raw    string
		accept bool
	}{
		{`{"branch":["Main"],"auth":true}`, false},
		{`{"branch":["Develop"],"count":1,"auth":true}`, false},
		{`{"branch":["Develop"],"auth":false}`, false},
		{`{"branch":["Develop"]}`, false},
		{`{"branch":["Develop"],"auth":true}`, true},
		{`{"branch":["Main","Develop"],"count":1,"auth":true}`, true},
	} {
		q := workspaceRequestFrame{Decision: "answer"}
		if json.Unmarshal([]byte(data.raw), &q.Answers) != nil {
			t.Fatal("fixture")
		}
		if _, err := workspaceInteractionAnswers(spec, q); (err == nil) != data.accept {
			t.Fatal("wrong visibility or confirmation check", data.raw, err)
		}
	}
	for _, unsafe := range []string{"http://example.test", "https://other@example.test", "javascript:check()", "file:///private/secret"} {
		if _, _, ok = read(bytes.ReplaceAll(raw, []byte("https://example.test/verify"), []byte(unsafe))); ok {
			t.Fatal("unsafe link accepted")
		}
	}
}
