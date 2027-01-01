package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const followupFixture = `{"id":"call_synthetic","type":"agentMessage","text":"","delivery":"async","questions":[{"title":"Pick a letter?","options":["A","B"]},{"title":"Why?","options":null}]}`

func TestWorkspaceFollowupTypedSource(t *testing.T) {
	w := workspaceSession{ID: digest("fixture"), NativeID: newRuntimeUUID(), Agent: "codex", Source: "managed"}
	turn := newRuntimeUUID()
	valid := json.RawMessage(followupFixture)
	q, ok := codexFollowupRequest(w, turn, valid)
	if !ok || len(q.Fields) != 2 || q.Fields[0].Type != "text" || len(q.Fields[0].Options) != 2 {
		t.Fatal("no structured follow-up")
	}
	for _, change := range [][2]string{{"async", "sync"}, {"agentMessage", "userMessage"}, {`"title":"Why?"`, `"title":"Why?","isSecret":true`}, {`"A","B"`, `"A","A"`}, {`"delivery":`, `"moderation":{"moderated":true},"delivery":`}} {
		if _, ok := codexFollowupRequest(w, turn, []byte(strings.ReplaceAll(followupFixture, change[0], change[1]))); ok {
			t.Fatal("unverified question", change[0])
		}
	}
	if _, ok := codexFollowupRequest(w, turn, []byte(`{"id":"message","type":"agentMessage","text":"Status?","delivery":"async","questions":null}`)); ok {
		t.Fatal("plain asynchronous message became a question")
	}
	for _, raw := range []string{followupFixture, strings.ReplaceAll(followupFixture, "agentMessage", "AgentMessage")} {
		var m workspaceMessage
		if strings.Contains(raw, "AgentMessage") {
			m = workspaceCodexFileMessage("key", w.NativeID, "event_msg", []byte(fmt.Sprintf(`{"type":"item_completed","thread_id":%q,"turn_id":%q,"item":%s}`, w.NativeID, turn, raw)), 1, nil)
		} else {
			m, _ = codexWorkspaceMessage(w.NativeID, turn, []byte(raw), 1)
		}
		if len(m.Blocks) != 1 || m.Blocks[0].Text != "Pick a letter?\n- A\n- B\nWhy?" {
			t.Fatal("missing transcript fallback")
		}
	}
	response := workspaceRequestFrame{Action: "queue", RequestID: q.ID, Answers: map[string]json.RawMessage{"q1": json.RawMessage(`"other"`), "q2": json.RawMessage(`"Reason"`)}}
	row := workspaceRow{Session: w, Followups: []workspaceFollowup{{Call: q.followupCall, Request: q}}}
	response.Operation = newRuntimeUUID()
	raw, err := row.takeFollowup(response)
	if err != nil || len(row.Followups) != 1 || row.Followups[0].Reservation != response.Operation || row.public(Pair{}).HasFollowups || len(codexReplies(raw)) != 2 {
		t.Fatal("invalid answer")
	}
	for i, answer := range codexReplies(raw) {
		call, index, ok := answer.identity()
		if !ok || call != "call_synthetic" || index != i || answer.Question != q.Fields[i].Label {
			t.Fatal("native mapping")
		}
	}
}

func TestWorkspaceFollowupHiddenQuestionHasNoFallback(t *testing.T) {
	w := workspaceSession{ID: digest("fixture"), NativeID: newRuntimeUUID(), Agent: "codex", Source: "managed"}
	turn := newRuntimeUUID()
	for _, moderation := range []string{`{"moderated":true}`, `{"display":{"mode":"hide"}}`} {
		raw := strings.Replace(followupFixture, "{", `{"moderation":`+moderation+",", 1)
		_, allowed := codexFollowupRequest(w, turn, []byte(raw))
		live, _ := codexWorkspaceMessage(w.NativeID, turn, []byte(raw), 1)
		event := fmt.Sprintf(`{"type":"item_completed","thread_id":%q,"turn_id":%q,"item":%s}`,
			w.NativeID, turn, strings.Replace(raw, "agentMessage", "AgentMessage", 1))
		history := workspaceCodexFileMessage("key", w.NativeID, "event_msg", []byte(event), 1, nil)
		if allowed || len(live.Blocks) != 0 || len(history.Blocks) != 0 {
			t.Fatal("hidden question exposed")
		}
	}
}

func TestWorkspaceFollowupMonitor(t *testing.T) {
	thread, turn := newRuntimeUUID(), newRuntimeUUID()
	w := workspaceSession{ID: digest("monitor"), NativeID: thread, Agent: "codex", Source: "managed"}
	c := &workspaceCodex{codexRPC: codexTestRPC(t, func(map[string]json.RawMessage) (any, bool) { return nil, false })}
	var got []workspaceRequest
	w.onRequest = func(q workspaceRequest) { got = append(got, q) }
	packet := func(method, threadID, turnID string) workspaceCodexPacket {
		return workspaceCodexPacket{Method: method, Params: json.RawMessage(fmt.Sprintf(`{"threadId":%q,"turnId":%q,"item":%s}`, threadID, turnID, followupFixture))}
	}
	c.events = []workspaceCodexPacket{
		packet("item/completed", "other", turn), packet("item/completed", thread, "other"),
		packet("item/started", thread, turn), packet("item/completed", thread, turn),
		{Method: "turn/completed", Params: json.RawMessage(fmt.Sprintf(`{"threadId":%q,"turn":{"id":%q,"status":"completed"}}`, thread, turn))},
	}
	result, err := c.monitor(t.Context(), w, workspaceTurn{ID: turn, StartedAt: time.Now().Unix()}, newRuntimeUUID(), nil)
	if err != nil || result.State != "completed" || len(result.Messages) != 1 || len(got) != 1 || got[0].followupCall != "call_synthetic" {
		t.Fatal("lost, duplicate, or blocking follow-up", err, len(got), len(result.Messages))
	}
}

func TestWorkspaceFollowupLifecycle(t *testing.T) {
	f := newWorkspaceFixture(t)
	input, w := f.completedSession(t)
	idx, err := f.srv.loadWorkspace(input.q)
	if err != nil {
		t.Fatal(err)
	}
	row := idx.Rows[w.ID]
	row.Active, row.Epoch, row.NativeID, row.Session.State = input.q.Operation, f.srv.runtime.Epoch, newRuntimeUUID(), "working"
	if err = idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	job := &workspaceJob{op: row.Active}
	f.srv.board.active = map[string]*workspaceJob{w.ID: job}
	q, ok := codexFollowupRequest(row.native(), newRuntimeUUID(), json.RawMessage(followupFixture))
	if !ok {
		t.Fatal("no question")
	}
	input.gate.Envelope.Deadline = time.Now().Unix() - 30
	if !f.srv.recordFollowup(f.ctx, input, w.ID, q) || f.srv.recordFollowup(f.ctx, input, w.ID, q) {
		t.Fatal("lost or duplicated question")
	}
	page := f.call(t, "inspect", f.frame("history", &w))
	if page.Session == nil || page.Session.State != "working" || !page.Session.HasFollowups || len(page.Followups) != 1 || len(page.Requests) != 0 || slices.Contains(page.Session.Actions, "respond") {
		t.Fatal("follow-up blocked work", page.Error)
	}
	raw, _ := json.Marshal(page)
	if strings.Contains(string(raw), "call_synthetic") || strings.Contains(string(raw), row.NativeID) {
		t.Fatal("leaked native metadata")
	}
	frame := f.frame("queue", page.Session)
	frame.RequestID = q.ID
	frame.Answers = map[string]json.RawMessage{"q1": json.RawMessage(`"C"`)}
	if got := f.call(t, "send", frame); got.State != "failed" {
		t.Fatal("accepted incomplete form")
	}
	frame.Answers["q2"] = json.RawMessage(`"Because"`)
	for _, key := range []string{"text", "attachments", "options", "model"} {
		raw, _ := json.Marshal(frame)
		invalid := string(raw[:len(raw)-1]) + fmt.Sprintf(`,%q:"test"}`, key)
		if _, err := parseAgentWorkspace([]byte(invalid), "send"); err == nil {
			t.Fatal("allowed field", key)
		}
	}
	enqueued := f.relay(t, "send", frame)
	if enqueued.State != "queued" || enqueued.Session == nil || enqueued.Session.HasFollowups || enqueued.Session.Queued != 1 {
		t.Fatal("not queued", enqueued.Error)
	}
	if replay := f.call(t, "send", frame); replay.State != "queued" || len(job.pending) != 1 {
		t.Fatal("non-idempotent SSH/relay claim")
	}
	if f.srv.recordFollowup(f.ctx, input, w.ID, q) {
		t.Fatal("replayed event reopened a question")
	}
	frame.Operation, frame.Revision = newRuntimeUUID(), enqueued.Session.Revision
	if got := f.call(t, "send", frame); got.State != "failed" || len(job.pending) != 1 {
		t.Fatal("double answer")
	}
	queued := job.pending[0].q
	if len(codexReplies(queued.Text)) != 2 || codexReplies(queued.Text)[0].Answer != "C" || queued.Answers != nil {
		t.Fatal("queued wrong native message")
	}
	next, ok := codexFollowupRequest(row.native(), newRuntimeUUID(), json.RawMessage(strings.Replace(followupFixture, "call_synthetic", "other", 1)))
	if !ok || !f.srv.recordFollowup(f.ctx, input, w.ID, next) {
		t.Fatal("second question unavailable")
	}
	idx, err = f.srv.loadWorkspace(input.q)
	if err != nil {
		t.Fatal(err)
	}
	row = idx.Rows[w.ID]
	row.Active, row.Epoch, row.Session.State = "", "", "idle"
	if err = idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	restarted := &agentSessionService{ctx: f.srv.ctx, store: f.srv.store, runtime: f.srv.runtime}
	ctx := context.WithValue(f.ctx, sessionServiceKey{}, restarted)
	after, err := runAgentWorkspace(ctx, restarted.store, f.api, "inspect", f.frame("history", &w))
	if err != nil || len(after.Followups) != 1 || after.Followups[0].ID != next.ID || after.Session.State != "idle" || !slices.Contains(after.Session.Actions, "reply") {
		t.Fatal("lost after completion/reopen", err, after.Error)
	}
}

func TestWorkspaceFollowupRPC(t *testing.T) {
	for _, blocking := range []bool{false, true} {
		p := workspaceCodexPacket{ID: json.RawMessage("0"), Method: "item/tool/requestUserInput", Params: json.RawMessage(fmt.Sprintf(`{"threadId":"thread","turnId":"turn","itemId":"item","isBlocking":%t,"questions":[{"id":"id","isOther":true,"question":"Pick","options":[{"label":"A"},{"label":"B"}]}]}`, blocking))}
		r, ok := codexWorkspaceRequest("peer", "thread", "turn", p)
		if !ok || r.request.Nonblocking == blocking || r.request.Fields[0].Type != "text" {
			t.Fatal("lost RPC mode or custom option")
		}
		w := workspaceSession{State: "working"}
		w.includeRequests([]workspaceRequest{r.request})
		if (w.State == "waiting") != blocking || !slices.Contains(w.Actions, "respond") || w.HasFollowups == blocking {
			t.Fatal("wrong RPC permissions")
		}
		_, err := r.response(workspaceRequestFrame{RequestID: r.request.ID, Decision: "answer", Answers: map[string]json.RawMessage{"id": json.RawMessage(`"other"`)}})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestWorkspaceFollowupCustomChoices(t *testing.T) {
	input := json.RawMessage(`{"questions":[{"question":"Pick one","header":"Letter","options":[{"label":"A"},{"label":"B"}],"multiSelect":false}]}`)
	p, ok := workspaceClaudeRequest(newRuntimeUUID(), newRuntimeUUID(), []byte(fmt.Sprintf(`{"request_id":"one","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":%s}}`, input)))
	if !ok || p.request.Fields[0].Type != "text" || len(p.request.Fields[0].Options) != 2 {
		t.Fatal("missing Claude custom choice")
	}
	q := workspaceRequestFrame{RequestID: p.request.ID, Decision: "answer", Answers: map[string]json.RawMessage{"q0": json.RawMessage(`"Other"`)}}
	answer, err := p.response(q)
	wire, _ := json.Marshal(answer)
	if err != nil || !strings.Contains(string(wire), `"Pick one":"Other"`) {
		t.Fatal("lost custom native answer")
	}
	spec, err := claudeQuestionSpec(input)
	r, ok := workspaceInteractionRequest(spec)
	if !ok || err != nil || r.Fields[0].Type != "text" {
		t.Fatal("terminal question lost Other")
	}
	if _, err := workspaceInteractionAnswers(spec, q); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceFollowupPreservesOnlyUserMentions(t *testing.T) {
	const call = "call_$agent@tool"
	const title = "Use $agent\r\nwith @tool or \\u0024literal?"
	const answer = "No, use $user and @other."
	f := workspaceFollowup{Call: call, Request: workspaceRequest{Fields: []workspaceField{
		{ID: "q3", Label: title},
	}}}
	raw, err := f.answer(map[string]json.RawMessage{"q3": json.RawMessage(`"No, use $user and @other."`)})
	if err != nil || strings.ContainsAny(strings.ReplaceAll(raw, answer, ""), "$@") || !strings.Contains(raw, answer) {
		t.Fatal("unexpected raw mentions", err)
	}
	replies := codexReplies(raw)
	if len(replies) != 1 || replies[0].Question != "Use $agent  with @tool or \\u0024literal?" || replies[0].Answer != answer {
		t.Fatal("did not preserve decoded question and answer")
	}
	if id, index, ok := replies[0].identity(); !ok || id != call || index != 2 {
		t.Fatal("changed native question identity")
	}
	prefix := strings.Repeat("a", 511)
	if codexAnswerTitle(prefix+"界") != prefix {
		t.Fatal("truncated inside UTF-8 character")
	}
}
