package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWorkspaceProviderAntigravityManaged(t *testing.T) {
	f := newWorkspaceFixture(t)
	native := newRuntimeUUID()
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo '1.6.6'; exit 0; fi
[ "$*" = acp ] && [ "$MOBTERM_MANAGED_AGENT" = antigravity ] && [ "$AGY_CLI_DISABLE_AUTO_UPDATE" = true ] || exit 1
sid=%s
read_call() {
 IFS= read -r packet || exit 2
 case "$packet" in *"\"method\":\"$1\""*) ;; *) exit 3;; esac
 id=$(printf '%%s' "$packet" | sed 's/^.*"id":"\([^"]*\)".*$/\1/')
}
result() { printf '{"jsonrpc":"2.0","id":"%%s","result":%%s}\n' "$id" "$1"; }
message() { printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"%%s"}}}}\n' "$sid" "$1"; }
read_call initialize
result '{"protocolVersion":1,"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"resume":{}}}}'
if [ -e opened ]; then
 read_call session/resume
 case "$packet" in *"$sid"*) ;; *) exit 4;; esac
 result '{"configOptions":[{"id":"model","currentValue":"fixture"}]}'
 read_call session/prompt
 case "$packet" in *'"text":"continue"'*"$sid"*) ;; *) exit 5;; esac
 message "resumed"
else
 read_call session/new
 touch opened
 result "{\"sessionId\":\"$sid\"}"
 read_call session/set_config_option
 case "$packet" in *'"value":"fixture"'*) ;; *) exit 6;; esac
 result '{}'
 read_call session/prompt
 case "$packet" in *'"text":"review"'*"$sid"*) ;; *) exit 7;; esac
 message "working"
 printf '{"jsonrpc":"2.0","method":"session/request_permission","id":0,"params":{"sessionId":"%%s","toolCall":{"toolCallId":"a","title":"Run test","rawInput":{"CommandLine":"make test"}},"options":[{"optionId":"allow","kind":"allow_once"},{"optionId":"always","kind":"allow_always"},{"optionId":"refuse","kind":"reject_once"}]}}\n' "$sid"
 IFS= read -r response || exit 8
 case "$response" in *'"id":0'*'"optionId":"allow"'*) ;; *) exit 9;; esac
 printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%%s","update":{"sessionUpdate":"tool_call","toolCallId":"a","name":"run_command","status":"completed","rawOutput":{"output":"passed"}}}}\n' "$sid"
 message "done"
fi
result '{"stopReason":"end_turn","usage":{"inputTokens":4,"outputTokens":2}}'
cat >/dev/null
`, native)
	if err := os.WriteFile(f.dir+"/agy", []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	providers := f.call(t, "inspect", f.frame("providers", nil))
	if !slices.ContainsFunc(providers.Providers, func(p workspaceProvider) bool { return p.Agent == "antigravity" && p.Available }) {
		t.Fatal("agy not detected")
	}
	q := f.frame("create", nil)
	q.Agent, q.Directory, q.Text, q.Model = "antigravity", f.dir, "review", "fixture"
	out := f.relay(t, "send", q)
	if out.State != "working" || out.Session == nil {
		t.Fatal(out.State, out.Error)
	}
	defer closeWorkspaceACP(*out.Session)
	var page workspaceReceipt
	f.until(t, func() bool {
		page = f.call(t, "inspect", f.frame("history", out.Session))
		if page.Session != nil && page.Session.State != "waiting" && page.Session.State != "working" {
			t.Fatal(f.call(t, "status", workspaceRequestFrame{agentSessionID: q.agentSessionID}).Error)
		}
		return len(page.Requests) == 1
	})
	req := page.Requests[0]
	if !strings.Contains(req.Title, "Antigravity") || !strings.Contains(req.Detail, "make test") || !slices.Equal(req.Actions, []string{"allow_once", "deny"}) {
		t.Fatal("approval mismatch")
	}
	answer := f.frame("respond", page.Session)
	answer.RequestID, answer.Decision = req.ID, "allow_once"
	if v := f.relay(t, "send", answer); v.State != "accepted" {
		t.Fatal(v.State, v.Error)
	}
	f.srv.jobs.Wait()
	page = f.call(t, "inspect", f.frame("history", out.Session))
	raw, _ := json.Marshal(page)
	if len(page.Messages) != 4 || page.Messages[1].Blocks[0].Text != "working" || page.Messages[2].Role != "tool" || page.Messages[2].Blocks[0].Text != `{"output":"passed"}` || page.Messages[3].Blocks[0].Text != "done" || strings.Contains(string(raw), "hidden") || strings.Contains(string(raw), native) {
		t.Fatal("incomplete or unsafe history")
	}
	closeWorkspaceACP(*out.Session)
	reply := f.frame("reply", page.Session)
	reply.Text = "continue"
	if v := f.call(t, "send", reply); v.State != "working" {
		t.Fatal(v.State, v.Error)
	}
	f.srv.jobs.Wait()
	status := f.relay(t, "status", workspaceRequestFrame{agentSessionID: reply.agentSessionID})
	if status.State != "completed" || status.Session.Summary != "resumed" || status.Session.Usage == nil || status.Session.Usage.Input != 4 {
		t.Fatal(status.State, status.Error)
	}
	if v := f.call(t, "send", f.frame("close", status.Session)); v.State != "completed" || v.Session.State != "stopped" {
		t.Fatal("close failed")
	}
	if child := takeWorkspaceACP(out.Session.ID, nil); child != nil {
		child.close()
		t.Fatal("idle process not released")
	}
}

func TestWorkspaceProviderAntigravityRequests(t *testing.T) {
	w := workspaceSession{Agent: "antigravity", ID: randomID(), NativeID: newRuntimeUUID()}
	run, end, err := newWorkspaceRun(w)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	turn := workspaceACPTurn{workspaceCLIStream: workspaceCLIStream{run: run, out: &workspaceProviderResult{Session: w}, operation: newRuntimeUUID()}, seen: map[string]bool{}, pair: "pair"}
	question := json.RawMessage(fmt.Sprintf(`{"sessionId":"%s","toolCall":{"toolCallId":"interaction_2","title":"Which?"},"options":[{"optionId":"one","name":"First","kind":"allow_once"},{"optionId":"two","name":"Second","kind":"allow_once"}]}`, w.NativeID))
	if err := turn.request(json.RawMessage("0"), "session/request_permission", question); err != nil {
		t.Fatal(err)
	}
	r := liveWorkspaceRequests(w)[0]
	if r.Kind != "question" || slices.Contains(r.Actions, "allow_once") {
		t.Fatal("question treated as approval")
	}
	q := workspaceRequestFrame{RequestID: r.ID, Decision: "answer", Answers: map[string]json.RawMessage{"choice": json.RawMessage(`"Second"`)}}
	q.Pair = "another"
	if _, err := run.take(q); err == nil {
		t.Fatal("cross-pair answer")
	}
	q.Pair = "pair"
	v, err := run.take(q)
	raw, _ := json.Marshal(v)
	if err != nil || !strings.Contains(string(raw), `"optionId":"two"`) {
		t.Fatal("wrong question reply")
	}
	opaque := json.RawMessage(fmt.Sprintf(`{"sessionId":"%s","toolCall":{"toolCallId":"command"},"options":[{"optionId":"yes","kind":"allow_once"},{"optionId":"no","kind":"reject_once"}]}`, w.NativeID))
	if err := turn.request(json.RawMessage("1"), "session/request_permission", opaque); err != nil || !slices.Equal(liveWorkspaceRequests(w)[0].Actions, []string{"deny"}) {
		t.Fatal("permission without visible command")
	}
}

func TestWorkspaceProviderAntigravityHistory(t *testing.T) {
	f := newWorkspaceFixture(t)
	root := f.dir + "/.gemini/antigravity-cli"
	db := root + "/conversation_summaries.db"
	self, child, split := newRuntimeUUID(), newRuntimeUUID(), newRuntimeUUID()
	log := func(id string) string { return root + "/brain/" + id + "/.system_generated/logs/" }
	const user = `{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>question</USER_REQUEST>hidden","created_at":"2026-12-23T09:00:00Z"}
{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"hidden"}
{"source":"MODEL","type":"THOUGHT","content":"hidden"}
`
	const answer = `{"source":"MODEL","type":"PLANNER_RESPONSE","content":"**answer**","tool_calls":[{"name":"read","args":{"path":"README.md"},"output":"ok"},{"args":"hidden"}]}
`
	for _, id := range []string{self, child} {
		providerFixtureFile(t, log(id)+"transcript.jsonl", user+answer)
		providerFixtureFile(t, log(id)+"transcript_full.jsonl", strings.ReplaceAll(answer, "answer", "hidden"))
	}
	chunks := log(split) + "chunks/transcript/"
	providerFixtureFile(t, chunks+"00000002.jsonl", `{"source":"USER","type":"REQUEST","content":"question"}
{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<USER_REQUEST>hidden"}
`)
	providerFixtureFile(t, chunks+"notes.jsonl", strings.ReplaceAll(answer, "answer", "hidden"))
	providerFixtureFile(t, chunks+"chunk_10.jsonl", answer)
	workspaceFixtureSQLite(t, f.dir, db, fmt.Sprintf(`PRAGMA journal_mode=WAL;
 CREATE TABLE conversation_summaries(conversation_id TEXT PRIMARY KEY, title TEXT, workspace_uris TEXT, parent_conversation_id TEXT, non_top_level NUMERIC, last_modified_time DATETIME);
 INSERT INTO conversation_summaries VALUES('%[1]s','Root','["file://%[4]s"]','',0,1),
 ('%[2]s','Child','["file://%[4]s"]','%[1]s',1,3),('%[3]s','Split','["file://%[4]s"]','',0,2);`, self, child, split, strings.ReplaceAll(f.dir, "'", "''")))
	page := f.call(t, "inspect", f.frame("list", nil))
	if len(page.Sessions) != 2 {
		t.Fatal("native list", len(page.Sessions), page.Error)
	}
	for _, w := range page.Sessions {
		if w.Agent != "antigravity" || w.Source != "external" || w.NotificationSession == "" || slices.Contains(w.Actions, "resume") || slices.Contains(w.Actions, "reply") {
			t.Fatal("external session authority")
		}
		if w.LastMessagePreview != "**answer**" || w.LastMessageRole != "assistant" {
			t.Fatal("incorrect latest public text from the selected chunk")
		}
		history := f.call(t, "inspect", f.frame("history", &w))
		raw, _ := json.Marshal(history)
		if len(history.Messages) != 2 || history.Messages[0].Blocks[0].Text != "question" || history.Messages[1].Blocks[0].Text != "**answer**" || strings.Contains(string(raw), "hidden") {
			t.Fatal("bad native projection", w.Title, len(history.Messages), history.Error)
		}
		if b := history.Messages[1].Blocks; len(b) != 2 || b[1].ToolInput != `{"path":"README.md"}` || b[1].Text != "ok" {
			t.Fatal("missing tool details")
		}
		if w.Title == "Split" {
			providerFixtureFile(t, chunks+"chunk_10.jsonl", answer+answer)
			if got := f.call(t, "inspect", f.frame("history", &w)); len(got.Messages) > 0 {
				t.Fatal("stale chunk revision")
			}
		}
	}
	target := log(self) + "transcript.jsonl"
	if err := os.Rename(target, target+".other"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target+".other", target); err != nil {
		t.Fatal(err)
	}
	rows := new(workspaceProviderScan).discoverAntigravityWorkspace(t.Context())
	if len(rows) != 1 || rows[0].NativeID != split {
		t.Fatal("followed symlink")
	}
}

// Optional official Darwin x64 CLI in a fresh, offline home. Do not provide
// credentials, start a login flow or send a prompt in this fixture.
func TestWorkspaceProviderAntigravityIsolatedFixture(t *testing.T) {
	binary := os.Getenv("MOBTERM_AGY_FIXTURE_CLI")
	if binary == "" || runtime.GOOS != "darwin" {
		t.Skip("requires isolated Antigravity fixture")
	}
	binary, err := filepath.EvalSymlinks(binary)
	if err != nil || !strings.HasPrefix(binary, "/private/tmp/") {
		t.Fatal("expected a fixture under /tmp")
	}
	file, err := os.Open(binary)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	file.Close()
	if err != nil || hex.EncodeToString(hash.Sum(nil)) != "4db9c6d1ebbd147cd80df655f35f1bc672da180a420634589689c6dbc61a7d16" {
		t.Fatal("requires Antigravity CLI 1.6.6 Darwin x64")
	}
	f := newWorkspaceFixture(t)
	const policy = `(version 1)(allow default)(deny file-read* file-write* (subpath "/Users"))(deny network-outbound)`
	script := "#!/bin/sh\nexport AGY_CLI_DISABLE_AUTO_UPDATE=true\nexec /usr/bin/sandbox-exec -p " + shellQuote(policy) + " " + shellQuote(binary) + " \"$@\"\n"
	if err := os.WriteFile(f.dir+"/agy", []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(f.ctx, 25*time.Second)
	defer cancel()
	w := workspaceSession{ID: digest(newRuntimeUUID()), Directory: f.dir, Agent: "antigravity", Source: "managed"}
	client, err := openWorkspaceACP(ctx, f.srv.store, w, f.frame("create", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer client.close()
	if err := client.init(ctx); err != nil || !client.resume || !client.inputImage || !client.inputAudio || !client.inputResource {
		t.Fatal("ACP handshake", err)
	}
	if err := client.attach(ctx, &w, ""); !errors.Is(err, errProviderUnavailable) || w.NativeID != "" {
		t.Fatal("unauthenticated session", err)
	}
	client.close()
	select {
	case <-client.dead:
	case <-ctx.Done():
		t.Fatal("child did not terminate")
	}
}
