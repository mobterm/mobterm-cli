package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestConversationProviderResults(t *testing.T) {
	uuid := newRuntimeUUID()
	cases := []struct{ agent, id, raw string }{
		{"codex", uuid, `{"type":"thread.started","thread_id":"ID"}
{"type":"item.completed","item":{"type":"command_execution","text":"private"}}
{"type":"item.completed","item":{"type":"agent_message","text":"hello"}}
{"type":"turn.completed"}`},
		{"antigravity", uuid, `{"event":"init","conversation_id":"ID"}
{"event":"step_update","step_update":{"conversation_id":"ID","text_delta":"private"}}
{"event":"result","result":{"conversation_id":"ID","status":"SUCCESS","response":"hello"}}`},
		{"claude", uuid, `{"type":"result","is_error":false,"session_id":"ID","result":"hello"}`},
		{"opencode", "ses_abcdefgh123456", `{"type":"step_start","sessionID":"ID"}
{"type":"text","sessionID":"ID","part":{"type":"text","text":"he"}}
{"type":"text","sessionID":"ID","part":{"type":"text","text":"llo"}}
{"type":"step_finish","sessionID":"ID"}`},
		{"omp", "01960ce1-2065-7e7d-815d-24f58ce5d81a", `{"type":"session","id":"ID","version":3}
{"type":"message_end","message":{"role":"assistant","stopReason":"toolUse","content":[{"type":"text","text":"intermediate"}]}}
{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"thinking","thinking":"private"},{"type":"text","text":"hello"}]}}
{"type":"agent_end","messages":[]}`},
		{"pi", uuid, `{"type":"session","id":"ID"}
{"type":"message_end","message":{"role":"system","content":"fixture instruction"}}
{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"thinking","text":"private"},{"type":"text","text":"hello"}]}}`},
	}
	for _, c := range cases {
		t.Run(c.agent, func(t *testing.T) {
			raw := strings.ReplaceAll(c.raw, `"ID"`, `"`+c.id+`"`)
			out, ok := conversationAnswer(c.agent, "", []byte(raw))
			if !ok || out.id != c.id || out.text != "hello" {
				t.Fatal("invalid answer")
			}
			if _, ok = conversationAnswer(c.agent, newRuntimeUUID(), []byte(raw)); ok {
				t.Fatal("accepted a different native session")
			}
			for _, invalid := range []string{raw + "\n" + `{"type":"error"}`, raw + "\n{", strings.ReplaceAll(raw, c.id, "--last")} {
				if _, ok = conversationAnswer(c.agent, "", []byte(invalid)); ok {
					t.Fatal("unverified native answer")
				}
			}
			if !strings.Contains(strings.Join(conversationArgs(c.agent, c.id), " "), c.id) {
				t.Fatal("missing explicit resume selector")
			}
		})
	}
}

func TestConversationFrames(t *testing.T) {
	p := testPair(randomID(), "https://session.fixture.invalid")
	q := agentSessionRequest{agentSessionID: agentSessionID{2, p.APIURL, p.InstallationID, p.PairID, newRuntimeUUID()}, Agent: "codex", Directory: "~/project", Text: "--help\n$(echo hello)"}
	e := runtimeBusinessEnvelope{Operation: "send", PairID: p.PairID, InstallationID: p.InstallationID}
	parse := func(op string, q agentSessionRequest) bool {
		raw, _ := json.Marshal(agentSessionIPC{op, q})
		_, err := parseRuntimeSession(raw, e, p)
		return err == nil
	}
	if !parse("start", q) || parse("close", q) || parse("reply", q) {
		t.Fatal("operation mismatch")
	}
	legacy := q
	legacy.V, legacy.Text = 1, ""
	if parse("start", legacy) {
		t.Fatal("relay launched an interactive terminal")
	}
	legacy.Start, legacy.Directory = newRuntimeUUID(), ""
	if !parse("close", legacy) {
		t.Fatal("relay rejected a legacy close")
	}
	e.Operation = "status"
	if parse("start", q) || parse("status", q) {
		t.Fatal("status became a mutation")
	}
	e.Operation = "inspect"
	query := agentSessionRequest{agentSessionID: q.agentSessionID}
	if !parse("inspect", query) || parse("status", query) {
		t.Fatal("inspection crossed recovery boundary")
	}
	e.Operation = "send"
	for _, text := range []string{"", " \n", "\x1b[2J", strings.Repeat("a", 4097)} {
		q.Text = text
		if parse("start", q) {
			t.Fatal("unbounded or unsafe message")
		}
	}
	q.Text = "test"
	q.Pair = randomID()
	if parse("start", q) {
		t.Fatal("cross-pair frame")
	}
}

func TestConversationRequiresConfirmedGrant(t *testing.T) {
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeSessionCapability})
	key := digest(p.APIURL)
	gate := &runtimeBusinessGate{Key: key, Pair: p, Capability: runtimeSessionCapability,
		Envelope: watchRequest(t, r, p, runtimeSessionCapability, "inspect", nil)}
	ctx := context.WithValue(t.Context(), runtimeBusinessContextKey{}, gate)
	if err := runtimeBusinessLocalCheck(ctx, fx.s); err == nil || err.Error() != "runtime_capability_not_authorized" {
		t.Fatal("unconfirmed enrollment accepted", err)
	}
	grant := r.Grants[p.PairID]
	grant.Confirmed = true
	r.Grants[p.PairID] = grant
	if err := saveRuntimeRecord(fx.s, key, r); err != nil {
		t.Fatal(err)
	}
	if err := runtimeBusinessLocalCheck(ctx, fx.s); err != nil {
		t.Fatal(err)
	}
	if err := runtimeBusinessClaim(ctx, fx.s); err == nil {
		t.Fatal("local grant alone authorized a relay operation")
	}
}

func TestConversationFinishingWorker(t *testing.T) {
	var srv agentSessionService
	r := conversationTurn{agentSessionReceipt: agentSessionReceipt{State: "working"}}
	r.Operation = newRuntimeUUID()
	srv.turns.Store(r.Operation, r.Target)
	if got := srv.turnResult(r, "inspect"); got.State != "working" {
		t.Fatal("lost the live worker between reaping the child and saving the answer")
	}
	srv.turns.Delete(r.Operation)
	if got := srv.turnResult(r, "inspect"); got.State != "unknown" {
		t.Fatal("reported progress without a child or a worker")
	}
}

func TestConversationLifecycle(t *testing.T) {
	for _, agent := range []string{"codex", "antigravity", "omp"} {
		t.Run(agent, func(t *testing.T) { testConversationLifecycle(t, agent) })
	}
}

func testConversationLifecycle(t *testing.T, agent string) {
	if os.Geteuid() == 0 {
		t.Skip("unprivileged runtime only")
	}
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeSessionCapability})
	ctx, cancel := context.WithCancel(t.Context())
	srv := agentSessionService{ctx: ctx, store: fx.s, runtime: r}
	defer func() { cancel(); srv.jobs.Wait() }()
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "codex-cli 0.179.0"; exit; fi
case "$*" in
  'exec --json -'|'exec --json resume 11111111-1111-4111-8111-111111111111 -') ;;
  *) exit 3 ;;
esac
prompt=$(cat)
echo called >> calls
if [ "$prompt" = "wait" ]; then exec /bin/sleep 90; fi
[ "$prompt" = '--help $(touch unsafe)' ] || exit 4
echo '{"type":"thread.started","thread_id":"11111111-1111-4111-8111-111111111111"}'
echo '{"type":"item.completed","item":{"type":"agent_message","text":"answer"}}'
echo '{"type":"turn.completed"}'
`
	if agent == "omp" {
		script = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "omp/19.8.14"; exit; fi
[ "$MOBTERM_MANAGED_AGENT" = "omp" ] || exit 2
flags="--print --mode json --no-extensions --no-tools"
if [ -f calls ]; then
 sid=$(cat calls)
 [ "$*" = "$flags --resume $sid" ] || exit 3
else
 sid=$7
 [ -n "$sid" ] && [ "$*" = "$flags --session-id $sid" ] || exit 3
 echo "$sid" > calls
fi
prompt=$(cat)
if [ "$prompt" = "wait" ]; then exec /bin/sleep 90; fi
[ "$prompt" = '--help $(touch unsafe)' ] || exit 4
printf '{"type":"session","id":"%s"}\n' "$sid"
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"answer"}]}}'
`
	}
	if agent == "antigravity" {
		script = `#!/bin/sh
if [ "$1" = "--version" ]; then echo "1.6.4"; exit; fi
[ "$MOBTERM_MANAGED_AGENT" = "antigravity" ] || exit 2
sid=11111111-1111-4111-8111-111111111111
flags="--input-format stream-json --output-format stream-json --disable-slash-commands"
if [ -f calls ]; then flags="$flags --conversation $sid"; fi
[ "$*" = "$flags" ] || exit 3
prompt=$(cat)
echo called >> calls
case "$prompt" in
  '{"event":"user","message":{"content":"wait"}}') exec /bin/sleep 90 ;;
  '{"event":"user","message":{"content":"--help $(touch unsafe)"}}') ;;
  *) exit 4 ;;
esac
printf '{"event":"init","conversation_id":"%s"}\n' "$sid"
printf '{"event":"result","result":{"conversation_id":"%s","status":"SUCCESS","response":"answer"}}\n' "$sid"
`
	}
	if err := os.WriteFile(filepath.Join(dir, agentCompatibilities[agent].launcher()), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	start := agentSessionRequest{agentSessionID: agentSessionID{2, p.APIURL, p.InstallationID, p.PairID, newRuntimeUUID()}, Agent: agent, Directory: dir, Text: "--help $(touch unsafe)"}
	call := func(op string, q agentSessionRequest) agentSessionReceipt { return srv.execute(ctx, fx.api, op, q) }
	inspect := func(id string) agentSessionRequest {
		q := agentSessionRequest{agentSessionID: start.agentSessionID}
		q.Operation = id
		return q
	}
	if got := call("start", start); got.State != "working" {
		t.Fatal(got.State, got.Error)
	}
	srv.jobs.Wait()
	if got := call("inspect", inspect(start.Operation)); got.State != "ready" || got.Answer != "answer" {
		t.Fatal(got.State, got.Error)
	}
	if got := call("status", inspect(start.Operation)); got.State != "ready" || got.Answer != "" {
		t.Fatal("status disclosed an answer")
	}
	if got := call("start", start); got.State != "ready" {
		t.Fatal("duplicate lost prior result")
	}
	other := inspect(start.Operation)
	other.Pair = fx.pairs[1].PairID
	if got := call("inspect", other); got.Error != "operation_conflict" || got.Answer != "" {
		t.Fatal("cross-pair inspection")
	}
	changed := start
	changed.Text = "different"
	if got := call("start", changed); got.Error != "operation_conflict" {
		t.Fatal("conflicting operation permitted")
	}
	reply := start
	reply.Directory, reply.Start, reply.Previous, reply.Operation = "", start.Operation, start.Operation, newRuntimeUUID()
	if got := call("reply", reply); got.State != "working" {
		t.Fatal(got.State, got.Error)
	}
	srv.jobs.Wait()
	if got := call("inspect", inspect(reply.Operation)); got.State != "ready" {
		t.Fatal(got.State, got.Error)
	}
	stale := reply
	stale.Operation = newRuntimeUUID()
	if got := call("reply", stale); got.Error != "target_unverified" {
		t.Fatal("superseded turn accepted")
	}
	var group sync.WaitGroup
	results := make(chan agentSessionReceipt, 2)
	for range 2 {
		q := reply
		q.Previous, q.Operation, q.Text = reply.Operation, newRuntimeUUID(), "wait"
		group.Go(func() { results <- call("reply", q) })
	}
	group.Wait()
	a, b := <-results, <-results
	if a.State != "working" {
		a, b = b, a
	}
	if a.State != "working" || b.Error != "target_unverified" {
		t.Fatalf("race: %s %s", a.State, b.Error)
	}
	stop := reply
	stop.Operation, stop.Text = newRuntimeUUID(), ""
	if got := call("close", stop); got.Error != "target_unverified" {
		t.Fatal("stale close accepted")
	}
	stop.Previous = a.Operation
	if got := call("close", stop); got.State != "closing" && got.State != "closed" {
		t.Fatal(got.State, got.Error)
	}
	select {
	case <-srv.drain():
	case <-time.After(5 * time.Second):
		t.Fatal("working child survived close")
	}
	if got := call("status", inspect(stop.Operation)); got.State != "closed" {
		t.Fatal(got.State)
	}
	if _, err := os.Stat(filepath.Join(dir, "unsafe")); !os.IsNotExist(err) {
		t.Fatal("shell interpreted prompt")
	}
	data, err := os.ReadFile(filepath.Join(fx.s.Dir, conversationFile))
	if err != nil || strings.Contains(string(data), "touch unsafe") {
		t.Fatal("stored input")
	}
}

func TestAntigravityConversationFrames(t *testing.T) {
	id := newRuntimeUUID()
	prompt := "--help\n{\"event\":\"user\"}\n"
	raw := conversationInput("antigravity", prompt)
	var frame struct {
		Event   string
		Message struct{ Content string }
	}
	if strings.Count(string(raw), "\n") != 1 || json.Unmarshal(raw, &frame) != nil || frame.Event != "user" || frame.Message.Content != prompt {
		t.Fatal("expected exactly one literal prompt")
	}
	args := strings.Join(conversationArgs("antigravity", id), " ")
	if args != "--input-format stream-json --output-format stream-json --disable-slash-commands --conversation "+id {
		t.Fatal("unexpected Antigravity launch")
	}
	init := `{"event":"init","conversation_id":"` + id + `"}` + "\n"
	result := `{"event":"result","result":{"conversation_id":"` + id + `","status":"SUCCESS","response":"answer"}}`
	for _, raw := range []string{init, result, init + init + result, init + result + "\n" + result,
		init + strings.Replace(result, id, newRuntimeUUID(), 1), init + strings.Replace(result, "SUCCESS", "ERROR", 1),
		init + `{"event":"step_update","step_update":{"conversation_id":"other"}}` + "\n" + result} {
		if _, ok := conversationAnswer("antigravity", id, []byte(raw)); ok {
			t.Fatal("accepted invalid Antigravity stream")
		}
	}
}
