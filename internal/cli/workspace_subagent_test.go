package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestWorkspaceProviderCodexSubagents(t *testing.T) {
	item := func(raw string) workspaceBlock {
		t.Helper()
		m, _ := codexWorkspaceMessage("root", "turn", json.RawMessage(raw), 13)
		if m.Role != "tool" || len(m.Blocks) != 1 || m.Blocks[0].Kind != "tool" {
			t.Fatal("missing compatible tool")
		}
		return m.Blocks[0]
	}
	const spawned = `{"type":"collabAgentToolCall","id":"call","tool":"spawnAgent","senderThreadId":"root","receiverThreadIds":["child","child"],"prompt":"Review","model":"m","reasoningEffort":"high","status":"completed","agentsStates":{"child":{"status":"running"},"other":{"status":"completed"}},"completedAtMs":15999}`
	spawn := item(spawned)
	if spawn.ToolInput != "Review" || spawn.State != "completed" || len(spawn.Subagents) != 1 || spawn.Subagents[0].State != "working" || spawn.Subagents[0].Model != "m" || spawn.Subagents[0].Effort != "high" || spawn.Subagents[0].Updated != 15 {
		t.Fatal("incorrect spawning snapshot")
	}
	activity := item(`{"type":"subAgentActivity","id":"activity","agentThreadId":"child","kind":"completed","agentPath":"/root/review"}`)
	if activity.Subagents[0].State != "idle" || activity.Subagents[0].ID != spawn.Subagents[0].ID || activity.Subagents[0].Title != "/root/review" {
		t.Fatal("lifecycle event lost")
	}
	wait := item(`{"type":"collabAgentToolCall","id":"wait","tool":"wait","senderThreadId":"root","agentsStates":{"child":{"status":"completed","message":"done"},"second":{"status":"errored"},"root":{"status":"running"}}}`)
	if len(wait.Subagents) != 2 || wait.Subagents[0].Summary != "done" || wait.Subagents[1].State != "failed" {
		t.Fatal("invalid status projection")
	}
	if other := item(strings.Replace(spawned, `"root"`, `"foreign"`, 1)); len(other.Subagents) > 0 {
		t.Fatal("wrong owner")
	}
	if plain := item(`{"type":"mcpToolCall","id":"call","tool":"spawnAgent","arguments":{"agentThreadId":"child"}}`); len(plain.Subagents) > 0 {
		t.Fatal("non-native call promoted")
	}
}

func TestWorkspaceProviderSubagentFiles(t *testing.T) {
	read := func(agent, raw string) []workspaceMessage {
		t.Helper()
		m, err := workspaceFileMessages(t.Context(), workspaceSession{Agent: agent, NativeID: "root", Updated: 11}, []byte(raw), 0)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	c := read("codex", `{"type":"response_item","payload":{"type":"function_call","name":"spawn_agent","call_id":"a","arguments":{"message":"check"}}}
{"type":"response_item","payload":{"type":"function_call_output","call_id":"a","output":"{\"agent_id\":\"child\"}"}}
{"type":"response_item","payload":{"type":"function_call","name":"wait_agent","call_id":"b","arguments":{}}}
{"type":"response_item","payload":{"type":"function_call_output","call_id":"b","output":"{\"status\":{\"child\":{\"completed\":\"ok\"}}}"}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"root","turn_id":"turn","item":{"type":"SubAgentActivity","id":"end","kind":"interrupted","agent_thread_id":"child"}}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"foreign","turn_id":"turn","item":{"type":"SubAgentActivity","id":"foreign","kind":"interrupted","agent_thread_id":"child"}}}`)
	if len(c) != 3 {
		t.Fatal("codex history length", len(c))
	}
	for i, state := range []string{"working", "idle", "stopped"} {
		children := c[i].Blocks[0].Subagents
		if len(children) != 1 || children[0].ID != subagentID("codex", "child") || children[0].State != state {
			t.Fatalf("invalid codex row %d", i)
		}
	}
	for _, agent := range []string{"pi", "omp"} {
		tool := "subagent"
		if agent == "omp" {
			tool = "task"
		}
		m := read(agent, fmt.Sprintf(`{"id":"msg1","type":"message","message":{"role":"assistant","content":[{"type":"toolCall","id":"call","name":%q,"arguments":{"tasks":[{"agent":"a","task":"review"},{"agent":"b","task":"test"}]}}]}}
{"id":"msg2","parentId":"msg1","type":"message","message":{"role":"toolResult","toolCallId":"call","content":[],"details":{"results":[{"agent":"a","task":"review","exitCode":0,"stderr":"private"},{"agent":"b","task":"test","exitCode":1}]}}}`, tool))
		if len(m) != 1 || len(m[0].Blocks[0].Subagents) != 2 || m[0].Blocks[0].Subagents[0].State != "idle" || m[0].Blocks[0].Subagents[1].State != "failed" {
			t.Fatal("invalid results", agent)
		}
		raw, _ := json.Marshal(m)
		if bytes.Contains(raw, []byte("private")) {
			t.Fatal("child stderr leaked")
		}
	}
	claude := read("claude", `{"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"call","name":"Agent","input":{"description":"check"}}]}}
{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call","content":"done"}]}}`)
	if len(claude) != 1 || claude[0].Blocks[0].Subagents[0].State != "idle" {
		t.Fatal("lost Claude result")
	}
}

func TestWorkspaceProviderPiSubagentsRequireIndividualResults(t *testing.T) {
	const args = `{"chain":[{"agent":"a","task":"review"},{"agent":"b","task":"test"}]}`
	const call = `{"role":"assistant","content":[{"type":"toolCall","id":"call","name":"subagent","arguments":` + args + `}]}`
	for _, tc := range []struct {
		name, results, tool, first string
	}{
		{"stopped at first error", `[{"agent":"a","task":"review","status":"failed"}]`, "failed", "failed"},
		{"declined before launch", `[]`, "completed", "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failed := tc.tool == "failed"
			details := `{"mode":"chain","results":` + tc.results + `}`
			raw := fmt.Sprintf(`{"id":"msg1","type":"message","message":%s}
{"id":"msg2","parentId":"msg1","type":"message","message":{"role":"toolResult","toolCallId":"call","content":[],"isError":%t,"details":%s}}`, call, failed, details)
			session := workspaceSession{Agent: "pi", NativeID: "root", Updated: 11}
			saved, err := workspaceFileMessages(t.Context(), session, []byte(raw), 0)
			if err != nil {
				t.Fatal(err)
			}
			out := workspaceProviderResult{Session: session}
			stream := workspaceCLIStream{out: &out}
			pi := workspacePiRPC{started: true}
			for _, event := range []string{
				`{"type":"message_end","message":` + call + `}`,
				`{"type":"tool_execution_start","toolName":"subagent","toolCallId":"call","args":` + args + `}`,
				fmt.Sprintf(`{"type":"tool_execution_end","toolName":"subagent","toolCallId":"call","isError":%t,"result":{"content":[],"details":%s}}`, failed, details),
			} {
				if err := pi.receive(t.Context(), &stream, []byte(event), nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			for source, messages := range map[string][]workspaceMessage{"saved": saved, "live": out.Messages} {
				if len(messages) != 1 || len(messages[0].Blocks) != 1 {
					t.Fatalf("%s: expected one tool call", source)
				}
				b := messages[0].Blocks[0]
				if b.State != tc.tool || len(b.Subagents) != 2 || b.Subagents[0].State != tc.first || b.Subagents[1].State != "unknown" {
					t.Errorf("%s: tool %q, children %+v", source, b.State, b.Subagents)
				}
			}
		})
	}
}

func TestWorkspaceProviderClaudeSubagents(t *testing.T) {
	session := newRuntimeUUID()
	out := workspaceProviderResult{Session: workspaceSession{Agent: "claude", NativeID: session}}
	s := workspaceCLIStream{out: &out}
	consume := func(event string) {
		t.Helper()
		if err := s.consume([]byte(`{"session_id":"` + session + `",` + event + `}`)); err != nil {
			t.Fatal(err)
		}
	}
	consume(`"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"call","name":"Agent","input":{"description":"check","run_in_background":true}}]}`)
	before := out.Messages[0]
	consume(`"type":"system","subtype":"task_started","task_id":"task","tool_use_id":"call"`)
	consume(`"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call","content":"started"}]}`)
	consume(`"type":"assistant","parent_tool_use_id":"call","message":{"role":"assistant","content":"private"}`)
	consume(`"type":"system","subtype":"task_notification","task_id":"other","status":"completed"`)
	consume(`"type":"system","subtype":"task_progress","task_id":"task","description":"checking"`)
	consume(`"type":"system","subtype":"task_progress","task_id":"task","usage":{"total_tokens":852}`)
	if usage := out.Messages[0].Blocks[0].Subagents[0].Usage; usage == nil || usage.Total != 852 || usage.Context != 0 {
		t.Fatal("child token total should not imply context size")
	}
	if len(out.Messages) != 1 || out.Messages[0].Blocks[0].Subagents[0].Summary != "checking" {
		t.Fatal("unexpected progress")
	}
	consume(`"type":"system","subtype":"task_updated","task_id":"task","patch":{"status":"killed"}`)
	if out.Messages[0].Blocks[0].Subagents[0].State != "stopped" || before.Blocks[0].Subagents[0].State != "working" {
		t.Fatal("wrong final or original state")
	}
}

func TestWorkspaceClaudeTaskProgressSurvivesToolResult(t *testing.T) {
	_, store := workspaceProviderFixture(t)
	summary := strings.Repeat("进度", 100)
	for _, tc := range []struct {
		name, state        string
		background, failed bool
	}{
		{"Agent", "idle", false, false},
		{"Task", "failed", false, true},
		{"Agent", "unknown", true, false},
	} {
		t.Run(tc.state, func(t *testing.T) {
			w := workspaceSession{ID: digest(tc.state), Agent: "claude", NativeID: newRuntimeUUID()}
			out := workspaceProviderResult{Session: w}
			var live []workspaceMessage
			s := workspaceCLIStream{out: &out, emit: func(m workspaceMessage) { live = upsertWorkspaceMessage(live, m) }}
			consume := func(event string) {
				t.Helper()
				if err := s.consume([]byte(`{"session_id":"` + w.NativeID + `",` + event + `}`)); err != nil {
					t.Fatal(err)
				}
			}
			consume(fmt.Sprintf(`"type":"assistant","message":{"role":"assistant","content":[{"type":"tool_use","id":"call","name":%q,"input":{"description":"check","run_in_background":%t}}]}`, tc.name, tc.background))
			consume(fmt.Sprintf(`"type":"system","subtype":"task_progress","task_id":"task","tool_use_id":"call","description":%q,"usage":{"input_tokens":28,"output_tokens":14,"total_tokens":42}`, summary))
			before := live[0]
			consume(fmt.Sprintf(`"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call","is_error":%t,"content":"returned"}]}`, tc.failed))
			if before.Blocks[0].Subagents[0].State != "working" {
				t.Fatal("tool completion mutated the published progress")
			}
			if err := saveWorkspaceHistory(store, w.ID, mergeWorkspaceTurn(live, out.Messages)); err != nil {
				t.Fatal(err)
			}
			saved, err := loadWorkspaceHistory(store, w.ID)
			if err != nil {
				t.Fatal(err)
			}
			for source, messages := range map[string][]workspaceMessage{"live": live, "saved": saved} {
				var timeline workspaceTimeline
				rows, err := timeline.project(store, w, messages)
				if err != nil || len(rows) != 1 || len(rows[0].Blocks[0].Subagents) != 1 {
					t.Fatalf("%s: task lost, %v", source, err)
				}
				child := rows[0].Blocks[0].Subagents[0]
				if child.State != tc.state || child.Usage == nil || child.Usage.Total != 42 || child.Usage.Input != 28 || child.Usage.Output != 14 ||
					!child.Partial || child.Summary == "" || child.ResultID == "" {
					t.Fatalf("%s: wrong state or lost task details", source)
				}
				blob, err := secureRead(workspaceBlobPath(store, w.ID, child.ResultID), 1<<20)
				if err != nil || !strings.HasSuffix(string(blob), summary) {
					t.Fatalf("%s: missing task summary body", source)
				}
			}
		})
	}
}

type childACPWrite func([]byte) (int, error)

func (w childACPWrite) Write(p []byte) (int, error) { return w(p) }
func (w childACPWrite) Close() error                { return nil }

func TestWorkspaceProviderOpenCodeSubagents(t *testing.T) {
	c := &workspaceACP{agent: "opencode", events: make(chan []byte, 10), cancel: func() {}}
	c.send = childACPWrite(func(p []byte) (int, error) {
		var req struct{ Method, ID string }
		if json.Unmarshal(p, &req) != nil {
			return 0, io.ErrUnexpectedEOF
		}
		if req.Method == "initialize" {
			if !bytes.Contains(p, []byte(`"opencode/child-session-updates":true`)) {
				t.Fatal("missing capability")
			}
		} else {
			for _, e := range []string{
				`{"rootSessionId":"ses_root","parentSessionId":"ses_root","childSessionId":"ses_child","depth":1,"title":"Test","type":"status","status":"running"}`,
				`{"rootSessionId":"ses_wrong","parentSessionId":"ses_wrong","childSessionId":"ses_other","depth":1,"type":"status","status":"running"}`,
				`{"rootSessionId":"ses_root","parentSessionId":"ses_child","childSessionId":"ses_nested","depth":2,"type":"status","status":"failed"}`,
				`{"rootSessionId":"ses_root","parentSessionId":"ses_root","childSessionId":"ses_child","depth":1,"type":"status","status":"completed"}`,
			} {
				c.events <- []byte(`{"jsonrpc":"2.0","method":"opencode/session/child_update","params":` + e + `}`)
			}
		}
		c.events <- []byte(`{"jsonrpc":"2.0","id":"` + req.ID + `","result":{"protocolVersion":1,"agentCapabilities":{"loadSession":true}}}`)
		return len(p), nil
	})
	if err := c.init(t.Context()); err != nil {
		t.Fatal(err)
	}
	out := workspaceProviderResult{Session: workspaceSession{Agent: "opencode", NativeID: "ses_root"}}
	turn := &workspaceACPTurn{workspaceCLIStream: workspaceCLIStream{out: &out, run: &workspaceRun{}}}
	if _, err := c.call(t.Context(), "session/prompt", nil, turn); err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 2 || out.Messages[0].Blocks[0].Subagents[0].State != "idle" || out.Messages[1].Blocks[0].Subagents[0].Parent != out.Messages[0].Blocks[0].Subagents[0].ID {
		t.Fatal("wrong graph or duplicate statuses")
	}
	if err := turn.update(json.RawMessage(`{"sessionId":"ses_root","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"private"},"_meta":{"opencode/child-session":{"id":"ses_legacy","parentID":"ses_root","depth":1}}}}`)); err != nil {
		t.Fatal(err)
	}
	turn.flush()
	if len(out.Messages) != 3 || out.Messages[2].Role != "tool" || out.Messages[2].Blocks[0].Text != "" {
		t.Fatal("child content reached parent")
	}
	var part workspaceOpenPart
	if json.Unmarshal([]byte(`{"type":"tool","tool":"subagent","sessionID":"ses_root","state":{"status":"completed","metadata":{"sessionID":"ses_child","status":"running"}}}`), &part) != nil || workspaceOpenBlock("assistant", part)[0].Subagents[0].State != "working" {
		t.Fatal("lost native metadata")
	}
}

func TestWorkspaceProviderDelegationACP(t *testing.T) {
	for _, agent := range []string{"antigravity", "omp"} {
		out := workspaceProviderResult{Session: workspaceSession{Agent: agent, NativeID: "root"}}
		turn := workspaceACPTurn{workspaceCLIStream: workspaceCLIStream{out: &out}}
		name := "task"
		if agent == "antigravity" {
			name = "invoke_subagent"
		}
		for _, frame := range []string{fmt.Sprintf(`{"sessionUpdate":"tool_call","name":%q,"toolCallId":"a","rawInput":{"task":"Review"},"status":"in_progress"}`, name), `{"sessionUpdate":"tool_call_update","toolCallId":"a","status":"completed"}`} {
			if err := turn.update(json.RawMessage(`{"sessionId":"root","update":` + frame + `}`)); err != nil {
				t.Fatal(err)
			}
		}
		if len(out.Messages) != 1 || len(out.Messages[0].Blocks[0].Subagents) != 1 || out.Messages[0].Blocks[0].Subagents[0].State != "unknown" {
			t.Fatal("launcher completion is not a child result", agent)
		}
	}
}

func TestWorkspaceProviderSubagentLimits(t *testing.T) {
	b := workspaceBlock{Kind: "tool"}
	for i := range 30 {
		b.addSubagent(workspaceSubagent{ID: subagentID("codex", fmt.Sprint(i)), Title: strings.Repeat("中", 240), Summary: strings.Repeat("<", 500)})
	}
	raw, _ := json.Marshal(b.Subagents)
	if len(raw) > workspaceInlineBody || len(b.Subagents) == 0 || !utf8.ValidString(b.Subagents[0].Title) {
		t.Fatal("unbounded metadata")
	}
	if len(workspaceFragments(workspaceMessage{Blocks: []workspaceBlock{b, b, b}})) != 3 {
		t.Fatal("oversize fragment")
	}
}
