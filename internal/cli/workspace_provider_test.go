package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const providerFixturePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

func workspaceProviderFixture(t *testing.T) (string, Store) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"HOME": root, "CODEX_HOME": root + "/codex", "CLAUDE_CONFIG_DIR": root + "/claude", "PI_CODING_AGENT_DIR": root + "/pi", "PI_PACKAGE_DIR": "", "OPENCODE_DB": "", "XDG_DATA_HOME": root + "/data", "XDG_CONFIG_HOME": root + "/config", "PATH": root + "/bin:/usr/bin:/bin"} {
		t.Setenv(k, v)
	}
	for _, sub := range []string{"project", "bin", "store", "codex", "claude", "pi", "data/opencode"} {
		if err := os.MkdirAll(root+"/"+sub, 0700); err != nil {
			t.Fatal(err)
		}
	}
	return root, Store{Dir: root + "/store"}
}

func providerFixtureFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceProviderNativeFiles(t *testing.T) {
	root, s := workspaceProviderFixture(t)
	project := root + "/project"
	claude, pi, codex := newRuntimeUUID(), newRuntimeUUID(), newRuntimeUUID()
	claudePath := root + "/claude/projects/-project/" + claude + ".jsonl"
	providerFixtureFile(t, claudePath, fmt.Sprintf(`{"type":"user","sessionId":"%s","cwd":%q,"uuid":"u","message":{"role":"user","content":"ask"}}
{"type":"assistant","uuid":"a","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hidden"},{"type":"text","text":"**ok**"},{"type":"tool_use","name":"Read","id":"call1","input":{"path":"notes.txt"}}],"usage":{"input_tokens":31,"output_tokens":14}}}
{"type":"user","uuid":"r","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call1","content":"full notes"},{"type":"tool_result","tool_use_id":"orphan","content":"hidden"}]}}
{"type":"assistant","uuid":"b","message":{"role":"assistant","content":[{"type":"image","source":{"type":"base64","data":"%s"}}]}}
{"type":"user","sessionId":"%s","message":{"role":"user","content":"hidden"}}
`, claude, project, providerFixturePNG, newRuntimeUUID()))
	piPath := root + "/pi/sessions/--project--/date_" + pi + ".jsonl"
	providerFixtureFile(t, piPath, fmt.Sprintf(`{"type":"session","id":"%s","cwd":%q}
{"type":"message","id":"u","parentId":null,"message":{"role":"user","content":"ask"}}
{"type":"message","id":"other","parentId":"u","message":{"role":"assistant","content":"hidden"}}
{"type":"message","id":"a","parentId":"u","message":{"role":"assistant","content":[{"type":"text","text":"**ok**"},{"type":"thinking","thinking":"hidden"}],"usage":{"input":31,"output":14,"totalTokens":45,"cost":{"total":0.05}}}}
`, pi, project))
	codexPath := root + "/codex/sessions/2026/03/03/rollout-2026-03-03T12-13-14-" + codex + ".jsonl"
	providerFixtureFile(t, codexPath, fmt.Sprintf(`{"type":"session_meta","payload":{"source":"cli","id":"%s","cwd":%q}}
{"type":"response_item","payload":{"role":"developer","type":"message","content":[{"type":"input_text","text":"hidden"}]}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"%s","turn_id":"turn","item":{"type":"UserMessage","id":"q","content":[{"type":"text","text":"ask"}]}}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"%s","turn_id":"turn","item":{"type":"AgentMessage","id":"a","content":[{"type":"Text","text":"**ok**"}]}}}
{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":31,"output_tokens":14}}}}
{"type":"response_item","payload":{"type":"image_generation_call","id":"img-1","status":"completed","result":"%s","internal_chat_message_metadata_passthrough":{"turn_id":"turn"}}}
`, codex, project, codex, codex, providerFixturePNG))
	if err := os.Symlink(claudePath, filepath.Dir(claudePath)+"/"+newRuntimeUUID()+".jsonl"); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	rows, _, err := discoverWorkspaceSessions(ctx, s)
	if err != nil || len(rows) != 3 {
		t.Fatalf("rows=%d err=%v", len(rows), err)
	}
	found := map[string]bool{}
	for _, r := range rows {
		if found[r.Agent] || r.Title != "ask" || r.Source != "external" || r.State != "stopped" || r.Directory != project || !slices.Contains(r.Actions, "resume") {
			t.Fatalf("unexpected %s native summary: %v", r.Agent, r.Actions)
		}
		found[r.Agent] = true
		if r.LastMessagePreview != "**ok**" || r.LastMessageRole != "assistant" {
			t.Fatal("latest public message omitted or private metadata included", r.Agent)
		}
		messages, requests, err := readWorkspaceSession(ctx, nil, r)
		if err != nil || len(messages) < 2 || len(requests) != 0 {
			t.Fatalf("%s messages=%d err=%v", r.Agent, len(messages), err)
		}
		raw, _ := json.Marshal(messages)
		if strings.Contains(string(raw), "hidden") || strings.Contains(string(raw), providerFixturePNG) || messages[0].Role != "user" || messages[1].Blocks[0].Kind != "markdown" || messages[1].Usage == nil || messages[1].Usage.Input != 31 {
			t.Fatalf("%s wrong role, private payload or missing usage", r.Agent)
		}
		if r.Agent == "claude" && (len(messages) != 3 || len(messages[1].Blocks) != 2 || messages[1].Blocks[1].ToolInput != `{"path":"notes.txt"}` || messages[1].Blocks[1].Text != "full notes") {
			t.Fatal("Claude tool result was not attached to the original call")
		}
		if r.Agent != "pi" && !workspaceFixtureHasImage(messages) {
			t.Fatalf("%s image missing", r.Agent)
		}
		if r.Agent == "codex" && !workspaceFixtureHasImage(workspaceCodexStoredItems(ctx, r)["turn"].images) {
			t.Fatal("unmapped stored image")
		}
		if checkWorkspaceHistory(ctx, r) != nil {
			t.Fatal("unchanged transcript rejected")
		}
		if err := os.Rename(r.Storage, r.Storage+".prior"); err != nil {
			t.Fatal(err)
		}
		prior, _ := os.ReadFile(r.Storage + ".prior")
		providerFixtureFile(t, r.Storage, string(prior))
		if _, _, err := readWorkspaceSession(ctx, nil, r); err == nil {
			t.Fatal("replaced transcript accepted")
		}
		if err := checkWorkspaceHistory(ctx, r); !errors.Is(err, errProviderChanged) {
			t.Fatal("replaced transcript has same revision")
		}
	}
}

func TestWorkspaceProviderOpenCodeTables(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			root, _ := workspaceProviderFixture(t)
			project := strings.ReplaceAll(root+"/project", "'", "''")
			path := root + "/data/opencode/opencode.db"
			query := fmt.Sprintf(`CREATE TABLE session_v2(id TEXT,title TEXT,directory TEXT,parent_id TEXT,time_archived INTEGER,time_updated INTEGER,time_busy INTEGER,time_idle INTEGER,tokens_input INTEGER,tokens_output INTEGER,cost REAL);
INSERT INTO session_v2 VALUES('ses_abcdef1234','OpenCode','%s',NULL,NULL,4000,1000,2000,15,7,0.01),('ses_child1234','hidden','%s','ses_abcdef1234',NULL,1000,NULL,NULL,0,0,0);
CREATE TABLE session_message(id TEXT,session_id TEXT,type TEXT,seq INTEGER,time_created INTEGER,data TEXT);
INSERT INTO session_message VALUES('u','ses_abcdef1234','user',1,2000,'{"text":"ask"}'),('a','ses_abcdef1234','assistant',2,3000,'{}');
CREATE TABLE session_part(message_id TEXT,session_id TEXT,ordinal INTEGER,type TEXT,data TEXT);
INSERT INTO session_part VALUES('a','ses_abcdef1234',0,'reasoning','{"type":"reasoning","text":"hidden"}'),('a','ses_abcdef1234',1,'text','{"type":"text","text":"ok"}'),('a','ses_abcdef1234',2,'tool','{"type":"tool","name":"test","state":{"status":"completed","input":{"value":"abc"},"output":"complete"}}');
`, project, project)
			if version == 1 {
				query = fmt.Sprintf(`CREATE TABLE session(id TEXT,title TEXT,directory TEXT,parent_id TEXT,time_archived INTEGER,time_updated INTEGER);
INSERT INTO session VALUES('ses_abcdef1234','OpenCode','%s',NULL,NULL,4000);
CREATE TABLE message(id TEXT,session_id TEXT,time_created INTEGER,data TEXT);
INSERT INTO message VALUES('u','ses_abcdef1234',2000,'{"role":"user"}'),('a','ses_abcdef1234',3000,'{"role":"assistant"}');
CREATE TABLE part(id TEXT,message_id TEXT,session_id TEXT,time_created INTEGER,data TEXT);
INSERT INTO part VALUES('1','u','ses_abcdef1234',2000,'{"type":"text","text":"ask"}'),('2','a','ses_abcdef1234',3000,'{"type":"text","text":"ok"}'),('3','a','ses_abcdef1234',3001,'{"type":"tool","tool":"test","state":{"status":"completed","input":{"value":"abc"},"output":"complete"}}');
`, project)
			}
			workspaceFixtureSQLite(t, root, path, query)
			rows := (&workspaceProviderScan{agent: "opencode"}).discoverOpenCodeWorkspace(t.Context())
			if len(rows) != 1 || rows[0].Updated != 4 || !slices.Contains(rows[0].Actions, "resume") {
				t.Fatalf("OpenCode %d rows=%d", version, len(rows))
			}
			if version == 2 && (rows[0].Usage == nil || rows[0].Usage.Input != 15) {
				t.Fatal("usage unavailable")
			}
			if rows[0].LastMessagePreview != "ok" || rows[0].LastMessageRole != "assistant" || rows[0].LastMessageAt != 3 {
				t.Fatal("missing safe OpenCode preview")
			}
			msgs, _, err := readWorkspaceSession(t.Context(), nil, rows[0])
			if err != nil || len(msgs) != 2 || msgs[0].Role != "user" || msgs[0].Blocks[0].Text != "ask" || len(msgs[1].Blocks) != 2 || msgs[1].Blocks[1].Kind != "tool" {
				t.Fatalf("OpenCode %d %d messages, err=%v", version, len(msgs), err)
			}
			if tool := msgs[1].Blocks[1]; tool.ToolInput != `{"value":"abc"}` || tool.Text != "complete" {
				t.Fatal("OpenCode omitted tool input or output")
			}
			payload, _ := json.Marshal(msgs)
			if strings.Contains(string(payload), "hidden") {
				t.Fatal("private OpenCode payload exposed")
			}
			more := `INSERT INTO session_message VALUES('u2','ses_abcdef1234','user',3,4000,'{"text":"desktop"}'),('a2','ses_abcdef1234','assistant',4,5000,'{}');
INSERT INTO session_part VALUES('a2','ses_abcdef1234',0,'text','{"type":"text","text":"next"}');`
			table := "session_v2"
			if version == 1 {
				more = `INSERT INTO message VALUES('u2','ses_abcdef1234',4000,'{"role":"user"}'),('a2','ses_abcdef1234',5000,'{"role":"assistant"}');
INSERT INTO part VALUES('4','u2','ses_abcdef1234',4000,'{"type":"text","text":"desktop"}'),('5','a2','ses_abcdef1234',5000,'{"type":"text","text":"next"}');`
				table = "session"
			}
			workspaceFixtureSQLite(t, root, path, more)
			managed := &workspaceRow{Project: conversationWorkspace(rows[0].Directory)}
			managed.setNative(rows[0])
			managed.Session.Source = "managed"
			msgs[0].ID, msgs[1].ID = newRuntimeUUID(), digest("local reply")
			got := managed.reconcileHistory(t.Context(), msgs)
			if len(got) != 4 || got[0].ID != msgs[0].ID || got[1].ID != msgs[1].ID || got[2].Blocks[0].Text != "desktop" || got[3].Blocks[0].Text != "next" {
				t.Fatal("missing native continuation")
			}
			workspaceFixtureSQLite(t, root, path, "UPDATE "+table+" SET directory='/' WHERE id='ses_abcdef1234';")
			if got = managed.reconcileHistory(t.Context(), msgs); len(got) != 2 {
				t.Fatal("cross-project native continuation")
			}
			w := rows[0]
			w.NativeID = "ses_abcdef' OR 1=1"
			if _, _, err := readWorkspaceSession(t.Context(), nil, w); err == nil {
				t.Fatal("malformed OpenCode ID")
			}
		})
	}
}

func TestWorkspaceProviderCodexRolloutToolDetails(t *testing.T) {
	root, _ := workspaceProviderFixture(t)
	thread := newRuntimeUUID()
	path := root + "/codex/sessions/2026/03/03/rollout-2026-03-03T12-13-14-" + thread + ".jsonl"
	providerFixtureFile(t, path, fmt.Sprintf(`{"type":"session_meta","payload":{"source":"cli","id":"%s","cwd":%q}}
{"type":"event_msg","payload":{"type":"user_message","message":"check status"}}
{"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","input":"text(await tools.exec_command({cmd:\"git status\"}))\n","call_id":"one"}}
{"type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"git diff\"}","call_id":"two"}}
{"type":"response_item","payload":{"type":"function_call_output","call_id":"two","output":[{"type":"input_text","text":"line 1"},{"type":"reasoning","text":"hidden"},{"type":"input_text","text":"line 2"}]}}
{"type":"response_item","payload":{"type":"function_call_output","call_id":"one","output":"hidden"}}
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"one","thread_id":"unrelated","output":"hidden"}}
{"type":"event_msg","payload":{"type":"custom_tool_call_output","call_id":"one","output":"hidden"}}
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"one","output":"clean\n"}}
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"one","output":"hidden"}}
{"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","input":"unfinished","call_id":"three"}}
{"type":"event_msg","payload":{"type":"task_complete"}}
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"three","output":"hidden"}}
`, thread, root+"/project"))
	row, err := inspectWorkspaceFile("codex", path)
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := readWorkspaceFile(t.Context(), row)
	if err != nil || len(msgs) != 4 {
		t.Fatalf("tool results changed history length: %d, %v", len(msgs), err)
	}
	one, two, three := msgs[1].Blocks[0], msgs[2].Blocks[0], msgs[3].Blocks[0]
	if one.Name != "exec" || one.ToolInput != "text(await tools.exec_command({cmd:\"git status\"}))\n" || one.Text != "clean\n" ||
		two.Name != "exec_command" || two.ToolInput != `{"cmd":"git diff"}` || two.Text != "line 1\nline 2" || three.Text != "" {
		t.Fatal("Codex input, output or call matching changed")
	}
	wire, _ := json.Marshal(msgs)
	if strings.Contains(string(wire), "hidden") || strings.Contains(string(wire), "custom_tool_call/") {
		t.Fatal("unmatched data or provider-local IDs exposed")
	}
}

func TestWorkspaceProviderCodexAppServerToolDetails(t *testing.T) {
	var out workspaceProviderResult
	stream := workspaceCLIStream{out: &out}
	for _, raw := range []string{
		`{"type":"commandExecution","id":"one","status":"inProgress","command":"git status --short"}`,
		`{"type":"commandExecution","id":"one","status":"completed","aggregatedOutput":" M file.go\n"}`,
		`{"type":"dynamicToolCall","id":"two","tool":"exec","arguments":{"code":"text(2)"},"contentItems":[{"type":"inputText","text":"2"}]}`,
		`{"type":"mcpToolCall","id":"three","tool":"list","arguments":{},"result":{"content":[{"type":"text","text":"ok"}],"structuredContent":{"total":2}}}`,
		`{"type":"reasoning","id":"hidden","text":"hidden"}`,
	} {
		m, _ := codexWorkspaceMessage("thread", "turn", json.RawMessage(raw), 1)
		stream.publish(m)
	}
	if len(out.Messages) != 3 {
		t.Fatalf("unexpected tool count %d", len(out.Messages))
	}
	for i, want := range []struct{ name, input, output string }{
		{"commandExecution", "git status --short", " M file.go\n"},
		{"exec", `{"code":"text(2)"}`, "2"},
		{"list", "{}", "ok\n{\"total\":2}"},
	} {
		got := out.Messages[i].Blocks[0]
		if got.Name != want.name || got.ToolInput != want.input || got.Text != want.output {
			t.Errorf("lost details for %s", want.name)
		}
	}
}

func TestWorkspaceProviderCodexImageSafety(t *testing.T) {
	root, _ := workspaceProviderFixture(t)
	id := newRuntimeUUID()
	owned := root + "/codex/generated_images/" + id + "/picture.png"
	bytes, _ := base64.StdEncoding.DecodeString(providerFixturePNG)
	providerFixtureFile(t, owned, string(bytes))
	if _, ok := codexSavedImage(id, owned); !ok {
		t.Fatal("owned image rejected")
	}
	other := root + "/project/picture.png"
	providerFixtureFile(t, other, string(bytes))
	if _, ok := codexSavedImage(id, other); ok {
		t.Fatal("arbitrary path accepted")
	}
	link := filepath.Dir(owned) + "/alias.png"
	if err := os.Symlink(other, link); err != nil {
		t.Fatal(err)
	}
	if _, ok := codexSavedImage(id, link); ok {
		t.Fatal("symlink accepted")
	}
	if _, ok := providerInlineImage("data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte("only text"))); ok {
		t.Fatal("declared MIME overrode bytes")
	}
	if _, ok := providerInlineImage("https://invalid.test/image.png"); ok {
		t.Fatal("external URL used")
	}
	w := &workspaceCodex{codexRPC: codexTestRPC(t, func(r map[string]json.RawMessage) (any, bool) {
		var p struct {
			ThreadID, TurnID, ItemID string
			Index                    int
		}
		if string(r["method"]) != `"thread/images/read"` || json.Unmarshal(r["params"], &p) != nil || p.ThreadID != id || p.ItemID != "img" || p.TurnID != "turn" || p.Index != 0 {
			t.Error("wrong image binding")
		}
		return map[string]string{"result": providerFixturePNG}, true
	})}
	raw := json.RawMessage(`{"type":"imageGeneration","id":"img","imageRef":{"turnId":"turn","itemId":"img","index":0}}`)
	_, refs := codexWorkspaceMessage(id, "turn", raw, 1)
	if len(refs) != 1 {
		t.Fatal("deferred image lost")
	}
	if b, ok := w.image(t.Context(), id, refs[0]); !ok || b.MIME != "image/png" {
		t.Fatal("read deferred image")
	}
	_, bad := codexWorkspaceMessage(id, "other", raw, 1)
	if len(bad) != 0 {
		t.Fatal("foreign turn image reference")
	}
}

func TestWorkspaceProviderCodexQuestionScope(t *testing.T) {
	p := workspaceCodexPacket{ID: json.RawMessage("0"), Method: "item/tool/requestUserInput", Params: json.RawMessage(`{"threadId":"thread","turnId":"turn","itemId":"item","questions":[{"id":"choice","question":"Pick","options":[{"label":"First"},{"label":"Second"}]}]}`)}
	pending, ok := codexWorkspaceRequest("peer", "thread", "turn", p)
	if !ok {
		t.Fatal("question rejected")
	}
	if _, ok := codexWorkspaceRequest("peer", "other", "turn", p); ok {
		t.Fatal("wrong thread accepted")
	}
	replaced, _ := codexWorkspaceRequest("newPeer", "thread", "turn", p)
	if replaced.request.ID == pending.request.ID {
		t.Fatal("request survives daemon replacement")
	}
	q := workspaceFixtureAnswer(pending.request.ID)
	wire, err := pending.response(q)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(wire)
	if string(encoded) != `{"id":0,"result":{"answers":{"choice":{"answers":["Second"]}}}}` {
		t.Fatalf("question response: %s", encoded)
	}
	q.Answers["choice"] = json.RawMessage(`"Unexpected"`)
	if _, err := pending.response(q); err == nil {
		t.Fatal("unknown option accepted")
	}
	p.Method = "mcpServer/elicitation/request"
	p.Params = json.RawMessage(`{"threadId":"thread","turnId":"turn","serverName":"helper","mode":"form","message":"How many?","requestedSchema":{"type":"object","required":["count"],"properties":{"count":{"type":"integer","minimum":1}}}}`)
	form, ok := codexWorkspaceRequest("peer", "thread", "turn", p)
	if !ok {
		t.Fatal("elicitation missing")
	}
	q.RequestID = form.request.ID
	q.Answers = map[string]json.RawMessage{"count": json.RawMessage("0")}
	if _, err := form.response(q); err == nil {
		t.Fatal("ignored schema minimum")
	}
	q.Answers["count"] = json.RawMessage("3")
	if _, err := form.response(q); err != nil {
		t.Fatal(err)
	}
	p.Method = "item/commandExecution/requestApproval"
	p.Params = json.RawMessage(`{"threadId":"thread","turnId":"turn","itemId":"item","command":"echo ok","cwd":"/example","availableDecisions":["decline","cancel"]}`)
	approval, ok := codexWorkspaceRequest("peer", "thread", "turn", p)
	if !ok || slices.Contains(approval.request.Actions, "allow_once") {
		t.Fatal("restricted approval widened")
	}
}

func TestWorkspaceProviderManagedCLIs(t *testing.T) {
	for _, agent := range []string{"claude", "pi", "opencode"} {
		t.Run(agent, func(t *testing.T) {
			root, s := workspaceProviderFixture(t)
			native := newRuntimeUUID()
			operation := newRuntimeUUID()
			preamble := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then echo '%s';exit 0;fi\ncase \"$*\" in *probe-input*) exit 99 ;; esac\n", agentOutput(agent, agentCompatibilities[agent].reference))
			script := fmt.Sprintf(`case "$*" in *"--mode rpc"*"--no-tools"*) : ;; *) exit 8 ;; esac
IFS= read -r state || exit 2
case "$state" in *get_state*) : ;; *) exit 7 ;; esac
echo '{"type":"response","command":"get_state","id":"%s/state","success":true,"data":{"sessionId":"%s"}}'
IFS= read -r prompt || exit 2
case "$prompt" in *probe-input*) : ;; *) exit 7 ;; esac
echo '{"type":"response","command":"prompt","id":"%s","success":true,"data":{"disposition":"started"}}'
echo '{"type":"extension_ui_request","id":"choice-123","method":"select","title":"Choose","options":["First","Second"]}'
IFS= read -r answer || exit 3
case "$answer" in *'"id":"choice-123"'*'"type":"extension_ui_response"'*'"value":"Second"'*) : ;; *) exit 4 ;; esac
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"error"}}'
echo '{"type":"agent_end"}'
echo '{"type":"message_update","assistantMessageEvent":{"type":"text_delta","delta":"stream"}}'
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"ok"}],"usage":{"input":10,"output":5}}}'
echo '{"type":"agent_settled","aborted":false}'
`, operation, native, operation)
			if agent == "opencode" {
				native = "ses_abcd1234"
				script = `IFS= read -r prompt || [ -n "$prompt" ] || exit 2
echo '{"type":"text","sessionID":"ses_abcd1234","part":{"type":"text","text":"ok"}}'
echo '{"type":"step_finish","sessionID":"ses_abcd1234","part":{"tokens":{"input":10,"output":5}}}'
`
			} else if agent == "claude" {
				script = fmt.Sprintf(`IFS= read -r prompt || exit 2
echo '{"type":"system","subtype":"init","session_id":"%s"}'
echo '{"type":"control_request","request_id":"decision","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":{"questions":[{"question":"Choose one","header":"Fixture","options":[{"label":"First","description":"a"},{"label":"Second","description":"b"}],"multiSelect":false}]}}}'
IFS= read -r answer || exit 3
case "$answer" in *'"behavior":"allow"'*'"Choose one":"Second"'*) : ;; *) exit 4 ;; esac
echo '{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}'
echo '{"type":"result","subtype":"success","session_id":"%s","usage":{"input_tokens":10,"output_tokens":5}}'
`, native, native)
			}
			path := root + "/bin/" + agent
			providerFixtureFile(t, path, preamble+script)
			if err := os.Chmod(path, 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			w := workspaceSession{ID: digest("managed" + agent)}
			q := workspaceRequestFrame{Action: "create", Agent: agent, Text: "probe-input", Directory: root + "/project"}
			q.Operation = operation
			done := make(chan error, 1)
			if agent == "claude" || agent == "pi" {
				go func() {
					for {
						if pending := liveWorkspaceRequests(w); len(pending) == 1 {
							field := pending[0].Fields[0].ID
							_, err := actWorkspaceSession(ctx, s, w, workspaceRequestFrame{Action: "respond", RequestID: pending[0].ID, Decision: "answer", Answers: map[string]json.RawMessage{field: json.RawMessage(`"Second"`)}}, nil)
							done <- err
							return
						}
						select {
						case <-ctx.Done():
							done <- ctx.Err()
							return
						case <-time.After(time.Millisecond):
						}
					}
				}()
			}
			var seen []workspaceMessage
			out, err := actWorkspaceSession(ctx, s, w, q, func(m workspaceMessage) { seen = append(seen, m) })
			if err != nil || out.State != "completed" || out.Session.NativeID != native || len(seen) == 0 || len(out.Messages) != 1 || out.Messages[0].Blocks[0].Text != "ok" || out.Session.Usage == nil || out.Session.Usage.Output != 5 {
				t.Fatalf("%s result=%s count=%d err=%v", agent, out.State, len(out.Messages), err)
			}
			if agent == "claude" || agent == "pi" {
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			}
			if len(liveWorkspaceRequests(w)) != 0 {
				t.Fatal("closed run retained live request")
			}
		})
	}
}

func TestWorkspaceProviderUploadsAndTypedMedia(t *testing.T) {
	root, _ := workspaceProviderFixture(t)
	path := root + "/store/document.upload"
	providerFixtureFile(t, path, "package example\nvar Name = \"张三\"")
	q := workspaceRequestFrame{Text: "review", Attachments: []string{path}, uploadBlocks: []workspaceBlock{{Name: "sample.go"}}}
	for _, agent := range []string{"codex", "claude", "pi"} {
		text, files, err := workspaceTurnFiles(q, agent)
		if err != nil || len(files) != 0 || !strings.Contains(text, "sample.go") || !strings.Contains(text, "张三") || strings.Contains(text, root) {
			t.Fatalf("bad document %s: %v", agent, err)
		}
	}
	providerFixtureFile(t, path, "%PDF-1.4\nsample")
	if _, _, err := workspaceTurnFiles(q, "pi"); err == nil {
		t.Fatal("PDF interpreted as a text document")
	}
	args, data, err := workspaceCLIInput(workspaceSession{Agent: "claude"}, q)
	if err != nil || strings.Contains(strings.Join(args, " "), "review") || strings.Contains(string(data), root) || !strings.Contains(string(data), `"type":"document"`) || !strings.Contains(string(data), `"media_type":"application/pdf"`) {
		t.Fatalf("Claude PDF: %v", err)
	}
	if args, _, err := workspaceCLIInput(workspaceSession{Agent: "opencode"}, q); err != nil || !slices.Contains(args, "--file") {
		t.Fatal("OpenCode attachment")
	}
	content, err := workspaceACPInput(q, &workspaceACP{agent: "opencode", inputResource: true})
	encoded, _ := json.Marshal(content)
	if err != nil || !strings.Contains(string(encoded), `"type":"resource"`) || strings.Contains(string(encoded), root) {
		t.Fatal("OpenCode embedded document")
	}
	image, _ := base64.StdEncoding.DecodeString(providerFixturePNG)
	providerFixtureFile(t, path, string(image))
	if _, payload, err := workspaceCLIInput(workspaceSession{Agent: "pi"}, q); err != nil || !strings.Contains(string(payload), providerFixturePNG) || strings.Contains(string(payload), root) {
		t.Fatal("Pi RPC image")
	}
	if _, err := workspaceACPInput(q, &workspaceACP{agent: "opencode"}); err == nil {
		t.Fatal("OpenCode image sent without negotiated capability")
	}
	content, err = workspaceACPInput(q, &workspaceACP{agent: "opencode", inputImage: true})
	encoded, _ = json.Marshal(content)
	if err != nil || !strings.Contains(string(encoded), providerFixturePNG) || strings.Contains(string(encoded), root) {
		t.Fatal("OpenCode embedded image")
	}
	event := fmt.Sprintf(`{"type":"tool_execution_end","toolName":"read","toolCallId":"call","result":{"content":[{"type":"text","text":"read result"},{"type":"image","data":"%s"}]}}`, providerFixturePNG)
	out := workspaceProviderResult{}
	state := workspaceCLIStream{out: &out, operation: "test"}
	pi := workspacePiRPC{started: true}
	if err := pi.receive(t.Context(), &state, []byte(event), nil, nil); err != nil || len(out.Messages) != 1 || len(out.Messages[0].Blocks) != 2 || out.Messages[0].Blocks[0].Text != "read result" || out.Messages[0].Blocks[1].Kind != "image" {
		t.Fatal("Pi did not preserve typed tool media")
	}
	for _, raw := range []string{
		`{"role":"user","content":[{"type":"tool_result","content":[{"type":"text","text":"hidden"},{"type":"image","source":{"type":"base64","data":"%s"}}]}]}`,
		`{"role":"toolResult","content":[{"type":"text","text":"hidden"},{"type":"image","data":"%s"}]}`,
	} {
		m := providerConversationMessage("key", json.RawMessage(fmt.Sprintf(raw, providerFixturePNG)), 0, nil)
		if m.Role != "tool" || len(m.Blocks) != 1 || m.Blocks[0].Kind != "image" {
			t.Fatal("incorrect transcript tool media")
		}
	}
	providerFixtureFile(t, path, "RIFFxxxxWAVEfmt test")
	if _, files, err := workspaceTurnFiles(q, "codex"); err != nil || len(files) != 1 || files[0].Kind != "audio" {
		t.Fatal("Codex audio")
	}
	providerFixtureFile(t, path, strings.Repeat("a", 257<<10))
	if _, _, err := workspaceTurnFiles(q, "codex"); err == nil {
		t.Fatal("oversized document silently truncated")
	}
	raw := json.RawMessage(fmt.Sprintf(`{"type":"mcpToolCall","id":"media","tool":"test","status":"completed","arguments":{"count":3},"result":{"content":[{"type":"text","text":"results"},{"type":"thinking","text":"hidden"},{"type":"resource","resource":{"uri":"file:///private/resource","text":"readme"}},{"type":"audio","data":"%s"},{"type":"image","data":"%s"},{"type":"resource","resource":{"uri":"file:///private/test","blob":"%s"}}]}}`, base64.StdEncoding.EncodeToString([]byte("RIFFxxxxWAVEfmt test")), providerFixturePNG, base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\nsample"))))
	msg, _ := codexWorkspaceMessage("thread", "turn", raw, 1)
	if len(msg.Blocks) != 4 || msg.Blocks[0].ToolInput != `{"count":3}` || msg.Blocks[0].Text != "results\nreadme" || msg.Blocks[1].Kind != "audio" || msg.Blocks[2].Kind != "image" || msg.Blocks[3].MIME != "application/pdf" {
		t.Fatalf("typed media=%d", len(msg.Blocks))
	}
	public, _ := json.Marshal(msg)
	if strings.Contains(string(public), "hidden") || strings.Contains(string(public), "private") || strings.Contains(string(public), providerFixturePNG) {
		t.Fatal("leaked tool result")
	}
}

func TestWorkspaceProviderClaudePlan(t *testing.T) {
	for _, plan := range []string{`{"plan":"Complete step 1\nComplete step 2"}`, `{}`, `{"plan":"Incomplete","allowedPrompts":[{"tool":"Bash","prompt":"hidden"}]}`, `{"plan":"   "}`, `{"plan":"A","plan":"B"}`} {
		raw := []byte(fmt.Sprintf(`{"type":"control_request","request_id":"plan","request":{"subtype":"can_use_tool","tool_name":"ExitPlanMode","input":%s}}`, plan))
		p, ok := workspaceClaudeRequest(newRuntimeUUID(), newRuntimeUUID(), raw)
		q := workspaceRequestFrame{Action: "respond", Decision: "allow_once", RequestID: p.request.ID}
		if strings.Contains(plan, "Complete step") {
			if !ok || p.request.Detail != "Complete step 1\nComplete step 2" {
				t.Fatal("plan not shown completely")
			}
			if _, err := p.response(q); err != nil {
				t.Fatal(err)
			}
		} else if ok {
			if slices.Contains(p.request.Actions, "allow_once") {
				t.Fatal("partial plan approval offered")
			}
			if _, err := p.response(q); err == nil {
				t.Fatal("partial plan approved")
			}
		}
	}
}

func TestWorkspaceProviderPatchBinding(t *testing.T) {
	p := workspaceCodexPacket{ID: json.RawMessage("2"), Method: "item/fileChange/requestApproval", Params: json.RawMessage(`{"threadId":"thread","turnId":"turn","itemId":"patch","grantRoot":null}`)}
	denied, ok := codexWorkspaceRequest("peer", "thread", "turn", p)
	if !ok || slices.Contains(denied.request.Actions, "allow_once") {
		t.Fatal("unavailable patch offered approval")
	}
	p.change = json.RawMessage(`{"id":"patch","type":"fileChange","status":"inProgress","changes":[{"path":"file.go","kind":{"type":"update"},"diff":"-old\n+new"}]}`)
	approved, ok := codexWorkspaceRequest("peer", "thread", "turn", p)
	if !ok || !slices.Contains(approved.request.Actions, "allow_once") || !strings.Contains(approved.request.Detail, "-old\n+new") {
		t.Fatal("no exact patch for approval")
	}
	p.change = json.RawMessage(strings.ReplaceAll(string(p.change), "+new", "+other"))
	other, ok := codexWorkspaceRequest("peer", "thread", "turn", p)
	if !ok || approved.request.ID == other.request.ID {
		t.Fatal("approval survived patch replacement")
	}
	if _, err := other.response(workspaceRequestFrame{Decision: "allow_once", RequestID: approved.request.ID}); err == nil {
		t.Fatal("stale patch decision")
	}
	p.Params = json.RawMessage(`{"threadId":"thread","turnId":"turn","itemId":"patch","grantRoot":"/tmp"}`)
	wide, ok := codexWorkspaceRequest("peer", "thread", "turn", p)
	if !ok || slices.Contains(wide.request.Actions, "allow_once") {
		t.Fatal("session permission treated as a single patch")
	}
}

func TestWorkspaceProviderRejectsExpiredAction(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := workspaceSession{Agent: "codex", Source: "external", NativeID: newRuntimeUUID()}
	if _, err := workspaceQueueCodex(ctx, nil, w, workspaceRequestFrame{Text: "expired"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("before native: %v", err)
	}
}

func workspaceFixtureSQLite(t *testing.T, root, path, query string) {
	t.Helper()
	var cmd *exec.Cmd
	if _, err := os.Stat("/usr/bin/sqlite3"); err == nil {
		cmd = exec.Command("/usr/bin/sqlite3", "-batch", "-init", os.DevNull, path)
	} else if _, err = os.Stat("/usr/bin/python3"); err == nil {
		cmd = exec.Command("/usr/bin/python3", "-IBS", "-c", `import sqlite3,sys;sqlite3.connect(sys.argv[1]).executescript(sys.stdin.read())`, path)
	} else {
		t.Skip("needs SQLite or Python for the fixture")
	}
	cmd.Env = []string{"HOME=" + root, "LANG=C.UTF-8"}
	cmd.Stdin = strings.NewReader(query)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceProviderCodexRestoresCustomToolOmittedByServer(t *testing.T) {
	root, _ := workspaceProviderFixture(t)
	thread := newRuntimeUUID()
	path := root + "/codex/sessions/2026/03/03/rollout-2026-03-03T12-13-14-" + thread + ".jsonl"
	providerFixtureFile(t, path, fmt.Sprintf(`{"type":"session_meta","payload":{"source":"cli","id":"%s","cwd":%q}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}
{"type":"event_msg","payload":{"type":"item_completed","turn_id":"turn","thread_id":"%[1]s","item":{"type":"AgentMessage","id":"plan"}}}
{"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","input":"text(1)","call_id":"one"}}
{"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","input":"text(1)","call_id":"two"}}
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"two","output":"wrong turn","internal_chat_message_metadata_passthrough":{"turn_id":"old"}}}
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"two","output":"second"}}
{"type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"one","output":"first"}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn"}}
{"type":"response_item","payload":{"type":"custom_tool_call","name":"exec","input":"no turn","call_id":"three"}}
`, thread, root+"/project"))
	row, err := inspectWorkspaceFile("codex", path)
	if err != nil {
		t.Fatal(err)
	}
	saved := workspaceCodexStoredItems(t.Context(), row)["turn"]
	id := thread + "/turn/"
	messages := []workspaceMessage{
		providerMsg(id+"question", "user", 1, providerTextBlock("user", "question")),
		providerMsg(id+"plan", "assistant", 2, providerTextBlock("assistant", "checking")),
		providerMsg(id+"answer", "assistant", 3, providerTextBlock("assistant", "done")),
	}
	got := saved.mergeTools(messages)
	if len(got) != 5 || got[2].Blocks[0].ToolInput != "text(1)" || got[2].Blocks[0].Text != "first" || got[3].Blocks[0].Text != "second" || got[4].ID != messages[2].ID {
		t.Fatal("missing or misplaced call")
	}
	if merged := mergeWorkspaceTurn(slices.Clone(messages), got[1:]); len(merged) != 5 || merged[2].ID != got[2].ID || merged[4].ID != messages[2].ID {
		t.Fatal("late tool appended after the final reply")
	}
	partial := []workspaceMessage{messages[0], messages[1], providerMsg(id+"one", "tool", 1, workspaceBlock{Kind: "tool", Name: "exec"}), messages[2]}
	if merged := saved.mergeTools(partial); len(merged) != 5 || merged[2].Blocks[0].Text != "first" || merged[3].Blocks[0].Text != "second" {
		t.Fatal("parallel calls reordered")
	}
	got[2] = providerMsg(id+"one", "tool", 1, workspaceBlock{Kind: "tool", Name: "exec"})
	if again := saved.mergeTools(got); len(again) != 5 || again[2].Blocks[0].Text != "first" {
		t.Fatal("lost or duplicated call already present on app server")
	}
}

func TestWorkspaceProviderCodexQueueTracksRunningTurn(t *testing.T) {
	root, _ := workspaceProviderFixture(t)
	allow := true
	id := newRuntimeUUID()
	thread := workspaceThread{ID: id, SessionID: id, Cwd: root + "/project", Source: json.RawMessage(`"cli"`), UpdatedAt: 12, CanAcceptDirectInput: &allow}
	thread.Status.Type = "active"
	turn := workspaceTurn{ID: "turn1", Status: "inProgress"}
	c := &workspaceCodex{codexRPC: &codexRPC{peerBirth: "owner"}}
	first := thread.row(c, turn)
	if !first.TextOnly || !slices.Contains(first.Actions, "reply") {
		t.Fatal("missing native queue action")
	}
	thread.UpdatedAt++
	later := thread.row(c, turn)
	if later.Updated <= first.Updated || later.Revision != first.Revision {
		t.Fatal("output during the same turn invalidated the reply")
	}
	if thread.row(c, workspaceTurn{ID: "turn2", Status: "inProgress"}).Revision == first.Revision {
		t.Fatal("write revision followed a different turn")
	}
	for _, invalid := range []workspaceTurn{{}, {ID: "turn1", Status: "completed"}} {
		if row := thread.row(c, invalid); row.TextOnly || slices.Contains(row.Actions, "reply") {
			t.Fatal("unverified turn exposed a queue action")
		}
	}
	c.peerBirth = "replacement"
	if thread.row(c, turn).Revision == first.Revision {
		t.Fatal("write revision followed a new server")
	}
	c.peerBirth = "owner"
	thread.Status.ActiveFlags = []string{"waitingOnApproval"}
	if row := thread.row(c, turn); row.TextOnly || slices.Contains(row.Actions, "reply") || row.Revision == first.Revision {
		t.Fatal("queue remained writable across an approval")
	}
}

func TestAgentWorkspaceCodexQueueRefusalPreservesNativeHistory(t *testing.T) {
	f := newWorkspaceFixture(t)
	id := newRuntimeUUID()
	path := filepath.Join(os.Getenv("CODEX_HOME"), "sessions", "2026/03/03", "rollout-2026-03-03T12-13-14-"+id+".jsonl")
	providerFixtureFile(t, path, fmt.Sprintf(`{"type":"session_meta","payload":{"source":"cli","id":"%s","cwd":%q}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"%s","turn_id":"turn","item":{"type":"UserMessage","id":"q","content":[{"type":"text","text":"ask"}]}}}
`, id, f.dir, id))
	list := f.call(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 1 {
		t.Fatal("missing external chat")
	}
	q := f.frame("reply", &list.Sessions[0])
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	// Discovery saw the running thread but the App Server is gone at send.
	row := idx.Rows[q.SessionID]
	row.Session.State, row.Session.TextOnly, row.Session.Actions = "working", true, []string{"reply", "interrupt"}
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	q.Text = "queue this"
	result := f.call(t, "send", q)
	if result.State != "failed" || result.Error != "agent_unavailable" || result.Session == nil || result.Session.State != "working" {
		t.Fatal("queue refusal replaced native state", result.State, result.Error)
	}
	status := f.relay(t, "status", workspaceRequestFrame{agentSessionID: q.agentSessionID})
	if !status.ClaimFound || status.State != "failed" || status.Error != result.Error {
		t.Fatal("missing original operation result")
	}
	got := f.call(t, "inspect", f.frame("history", result.Session))
	if len(got.Messages) != 1 || got.Messages[0].Blocks[0].Text != "ask" {
		t.Fatal("refusal hid native history or added an unsubmitted message")
	}
	if _, err := os.Stat(workspaceHistoryPath(f.srv.store, q.SessionID)); !os.IsNotExist(err) {
		t.Fatal("wrote a stale managed snapshot")
	}
}
