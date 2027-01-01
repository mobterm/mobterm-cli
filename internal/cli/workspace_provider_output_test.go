package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestWorkspaceProviderOutputMonitor(t *testing.T) {
	thread, turn := newRuntimeUUID(), newRuntimeUUID()
	w := workspaceSession{ID: digest("output"), NativeID: thread, Agent: "codex", Source: "managed"}
	c := &workspaceCodex{codexRPC: codexTestRPC(t, func(map[string]json.RawMessage) (any, bool) { return nil, false })}
	add := func(method, body string) {
		c.events = append(c.events, workspaceCodexPacket{Method: method, Params: json.RawMessage(fmt.Sprintf(`{"threadId":%q,"turnId":%q,%s}`, thread, turn, body))})
	}
	add("turn/plan/updated", `"plan":[{"step":"First","status":"pending"}]`)
	add("turn/plan/updated", `"plan":[{"step":"First","status":"completed"},{"step":"Second","status":"inProgress"}]`)
	add("item/plan/delta", `"itemId":"proposal","delta":"Draft"`)
	add("item/completed", `"item":{"id":"proposal","type":"plan","text":"Final plan"}`)
	add("item/reasoning/textDelta", `"itemId":"private","delta":"hidden"`)
	add("item/reasoning/summaryTextDelta", `"itemId":"think","delta":"Brief"`)
	add("item/completed", `"item":{"id":"think","type":"reasoning","content":["hidden"],"summary":["Short","Summary"]}`)
	add("item/started", `"item":{"id":"cmd","type":"commandExecution","status":"inProgress","command":"make","cwd":"/tmp/project"}`)
	add("item/commandExecution/outputDelta", `"itemId":"cmd","delta":"line 1\n"`)
	add("item/commandExecution/outputDelta", `"itemId":"cmd","delta":"line 2\n"`)
	add("item/completed", `"item":{"id":"cmd","type":"commandExecution","status":"failed","exitCode":2,"durationMs":342}`)
	add("item/completed", `"item":{"id":"mcp","type":"mcpToolCall","server":"host","tool":"query","durationMs":91}`)
	add("turn/diff/updated", `"diff":"@@ -1 +1 @@\n-old\n+new"`)
	add("error", `"willRetry":true,"error":{"message":"Retrying","additionalDetails":"hidden"}`)
	add("turn/completed", fmt.Sprintf(`"turn":{"id":%q,"status":"failed","error":{"message":"Out of time","additionalDetails":"hidden"}}`, turn))
	var previews []workspaceMessage
	out, err := c.monitor(t.Context(), w, workspaceTurn{ID: turn, StartedAt: 1234}, newRuntimeUUID(), func(m workspaceMessage) { previews = append(previews, m) })
	if err == nil || err.Error() != "turn_failed" || len(out.Messages) != 8 {
		t.Fatal("wrong failure or count", err, len(out.Messages))
	}
	first := func(n int) workspaceBlock { return out.Messages[n].Blocks[0] }
	if first(0).Category != "steps" || first(0).Text != "- [x] First\n- [~] Second" || first(1).Category != "plan" || first(1).Text != "Final plan" || first(2).Category != "reasoning" || first(2).Text != "Short\n\nSummary" {
		t.Fatal("plan or public summary lost")
	}
	cmd := first(3)
	if cmd.ToolInput != "make" || cmd.Cwd != "/tmp/project" || cmd.Text != "line 1\nline 2\n" || cmd.ExitCode == nil || *cmd.ExitCode != 2 || cmd.DurationMS == nil || *cmd.DurationMS != 342 {
		t.Fatal("command progress or metadata lost")
	}
	if first(4).Server != "host" || first(4).DurationMS == nil || *first(4).DurationMS != 91 || first(5).Category != "turn_diff" || first(6).Category != "retry" || first(7).Category != "failure" || first(7).Text != "Out of time" {
		t.Fatal("wrong provider details")
	}
	var progress bool
	for _, m := range previews {
		b := m.Blocks[0]
		if m.ID == out.Messages[3].ID && b.State == "inProgress" && b.Text == "line 1\n" && b.Cwd == cmd.Cwd {
			progress = true
		}
	}
	if !progress {
		t.Fatal("missing live output")
	}
	raw, _ := json.Marshal(previews)
	if strings.Contains(string(raw), "hidden") || workspaceRecentText(out.Messages, true, workspaceRecentLimit) != "" {
		t.Fatal("hidden or display-only fields escaped")
	}
	if _, reply := latestWorkspaceReply(out.Messages); reply != "" {
		t.Fatal("activity used as final reply")
	}
}

func TestWorkspaceProviderOutputPatches(t *testing.T) {
	files := make([]map[string]any, 20)
	for i := range files {
		files[i] = map[string]any{"path": fmt.Sprintf("src/%d.go", i), "kind": map[string]string{"type": "update"}, "diff": "-a\n+b\n"}
	}
	files[0]["kind"] = map[string]string{"type": "update", "move_path": "moved.go"}
	files[1]["diff"] = strings.Repeat("+line\n", 10000)
	raw, _ := json.Marshal(map[string]any{"type": "fileChange", "id": "change", "changes": files})
	m, _ := codexWorkspaceMessage("thread", "turn", raw, 1)
	if len(m.Blocks) != 21 || m.Blocks[1].MoveTo != "moved.go" || m.Blocks[1].Change != "rename" || m.Blocks[2].Partial || m.Blocks[2].Text != files[1]["diff"] || m.Blocks[20].File != "src/19.go" {
		t.Fatal("missing patch or move")
	}
	budget := 4
	b := providerPatch("a", "update", "", "一二", &budget)
	if b.Text != "一" || !b.Partial || b.TotalBytes != 6 || budget != 1 || !utf8.ValidString(b.Text) {
		t.Fatal("unmarked patch clipping")
	}
	large := strings.Repeat("a", providerBodyLimit-1) + "二"
	body := providerTextBlock("assistant", large)
	if !body.Partial || body.TotalBytes != len(large) || !utf8.ValidString(body.Text) || len(body.Text) != providerBodyLimit-1 {
		t.Fatal("unmarked text clipping")
	}
}

func TestWorkspaceProviderOutputACP(t *testing.T) {
	out := workspaceProviderResult{Session: workspaceSession{NativeID: "s"}}
	turn := workspaceACPTurn{workspaceCLIStream: workspaceCLIStream{out: &out, operation: "op"}}
	update := func(value string) {
		t.Helper()
		if err := turn.update(json.RawMessage(`{"sessionId":"s","update":` + value + `}`)); err != nil {
			t.Fatal(err)
		}
	}
	update(`{"sessionUpdate":"plan","entries":[{"content":"Test","status":"in_progress"}]}`)
	update(`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"hidden"}}`)
	update(`{"sessionUpdate":"tool_call","toolCallId":"c","name":"edit","content":[{"type":"diff","path":"/x","oldText":"a\nb\nc\n","newText":"a\nB\nc\n"},{"type":"diff","path":"/y","oldText":null,"newText":"created\n"}]}`)
	update(`{"sessionUpdate":"plan","entries":[{"content":"Test","status":"completed"}]}`)
	if len(out.Messages) != 2 || out.Messages[0].Blocks[0].Text != "- [x] Test" || len(out.Messages[1].Blocks) != 3 {
		t.Fatal("lost plan or tool")
	}
	x, y := out.Messages[1].Blocks[1], out.Messages[1].Blocks[2]
	if x.File != "/x" || x.Text != "@@ -1,3 +1,3 @@\n a\n-b\n+B\n c\n" || y.Change != "add" || y.Text != "@@ -0,0 +1,1 @@\n+created\n" {
		t.Fatal("wrong hunk")
	}
	update(`{"sessionUpdate":"plan_update","plan":{"type":"markdown","planId":"p","content":"# Plan"}}`)
	update(`{"sessionUpdate":"plan_removed","planId":"p"}`)
	if len(out.Messages) != 3 || out.Messages[2].Blocks[0].State != "removed" {
		t.Fatal("plan removal created a new message")
	}
	chunk := func(text string) {
		update(fmt.Sprintf(`{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":%q}}`, text))
	}
	chunk(strings.Repeat("x", providerBodyLimit-1))
	chunk("二")
	chunk("z")
	turn.flush()
	b := out.Messages[3].Blocks[0]
	if !b.Partial || b.TotalBytes != providerBodyLimit+3 || len(b.Text) != providerBodyLimit-1 || strings.HasSuffix(b.Text, "z") {
		t.Fatal("overflow lost its position")
	}
}

func TestWorkspaceProviderOutputMixedClaudeMedia(t *testing.T) {
	raw := fmt.Sprintf(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":[{"type":"image","data":"%s"},{"type":"text","text":"hidden"}]},{"type":"text","text":"Next"}]}}`, providerFixturePNG)
	w := workspaceSession{Agent: "claude", NativeID: newRuntimeUUID(), Updated: 1}
	history, err := workspaceFileMessages(t.Context(), w, []byte(raw), 0)
	if err != nil || len(history) != 2 || history[0].Role != "tool" || history[0].Blocks[0].Kind != "image" || history[1].Role != "user" || history[1].Blocks[0].Text != "Next" {
		t.Fatal("tool media was dropped or reassigned to user")
	}
	out := workspaceProviderResult{Session: w}
	s := workspaceCLIStream{out: &out, operation: "operation"}
	if err := s.consume([]byte(raw)); err != nil || len(out.Messages) != 1 || out.Messages[0].Role != "tool" || out.Messages[0].Blocks[0].Kind != "image" {
		t.Fatal("live mixed media lost")
	}
}

func TestWorkspaceProviderOutputCommandCompletion(t *testing.T) {
	var p workspaceOpenPart
	if err := json.Unmarshal([]byte(`{"type":"tool","name":"bash","state":{"time":{"start":101,"end":255},"metadata":{"exit":0,"private":"hidden"}}}`), &p); err != nil {
		t.Fatal(err)
	}
	b := workspaceOpenBlock("tool", p)[0]
	if b.ExitCode == nil || *b.ExitCode != 0 || b.DurationMS == nil || *b.DurationMS != 154 {
		t.Fatal("missing zero exit or elapsed time")
	}
	out := workspaceProviderResult{Session: workspaceSession{Agent: "pi", NativeID: newRuntimeUUID()}}
	pi := workspacePiRPC{started: true}
	s := workspaceCLIStream{out: &out, operation: "pi"}
	for i, event := range []string{
		`{"type":"tool_execution_start","toolName":"bash","toolCallId":"cmd","args":{"command":"make"}}`,
		`{"type":"tool_execution_update","toolName":"bash","toolCallId":"cmd","partialResult":{"content":[{"type":"text","text":"running"}]}}`,
		`{"type":"tool_execution_end","toolName":"bash","toolCallId":"cmd","result":{"content":[{"type":"text","text":"finished"}],"details":{"exitCode":0,"cwd":"/tmp/x","durationMs":237}}}`,
	} {
		if err := pi.receive(t.Context(), &s, []byte(event), nil, nil); err != nil {
			t.Fatal(err)
		}
		if len(out.Messages) != 1 || i == 1 && out.Messages[0].Blocks[0].Text != "running" {
			t.Fatal("in-place preview lost")
		}
	}
	b = out.Messages[0].Blocks[0]
	if b.ExitCode == nil || *b.ExitCode != 0 || b.DurationMS == nil || *b.DurationMS != 237 || b.Cwd != "/tmp/x" || b.Text != "finished" || b.ToolInput != `{"command":"make"}` {
		t.Fatal("missing Pi result")
	}
}

func TestWorkspaceProviderOutputDiffFormats(t *testing.T) {
	budget := providerPatchBudget
	add := codexPatch("new", "add", "", "a\nb\n", &budget)
	remove := codexPatch("old", "delete", "", "--- body", &budget)
	if add.Text != "@@ -0,0 +1,2 @@\n+a\n+b\n" || remove.Text != "@@ -1,1 +0,0 @@\n---- body\n\\ No newline at end of file\n" {
		t.Fatal("raw file content not normalized")
	}
	left := "a\n" + strings.Repeat("same\n", 12) + "old\nkey\n"
	right := "A\n" + strings.Repeat("same\n", 12) + "new\nkey\n"
	d := acpPatch("source", &left, right, &budget)
	if !strings.Contains(d.Text, "@@ -1,") || !strings.Contains(d.Text, "-old\n+new") || strings.Contains(d.Text, "+key") || strings.Contains(d.Text, "+same") {
		t.Fatal("changed lines lost")
	}
	tooManyLines := strings.Repeat("\n", 200_001)
	if b := acpPatch("source", &tooManyLines, "ok", &budget); !b.Partial || b.File != "source" || b.Text != "" {
		t.Fatal("oversized diff presented as complete")
	}
}

func TestWorkspaceProviderOutputRollout(t *testing.T) {
	raw := []byte(`{"type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"Public"}],"content":[{"type":"reasoning_text","text":"hidden"}]}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"t","turn_id":"u","item":{"type":"Reasoning","id":"r","summary_text":["Public"],"raw_content":["hidden"]}}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"t","turn_id":"u","item":{"type":"Plan","id":"p","text":"Proposal"}}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"t","turn_id":"u","item":{"type":"WebSearch","id":"w","query":"sites"}}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"other","turn_id":"u","item":{"type":"Plan","id":"p","text":"hidden"}}}
`)
	rows, err := workspaceFileMessages(t.Context(), workspaceSession{Agent: "codex", NativeID: "t"}, raw, 0)
	if err != nil || len(rows) != 3 || rows[0].Blocks[0].Text != "Public" || rows[1].Blocks[0].Category != "plan" || rows[2].Blocks[0].ToolInput != "sites" {
		t.Fatal("saved public activity is missing or repeated")
	}
	wire, _ := json.Marshal(rows)
	if strings.Contains(string(wire), "hidden") {
		t.Fatal("private activity exposed")
	}
}

func TestWorkspaceCodexSearchAndSteerHistory(t *testing.T) {
	root, store := workspaceProviderFixture(t)
	id := newRuntimeUUID()
	path := root + "/codex/sessions/2026/03/03/rollout-2026-03-03T12-13-14-" + id + ".jsonl"
	const action = `{"type":"search","query":"test"}`
	const results = `[{"url":"https://example.invalid","title":"test","domain":"example.invalid"}]`
	reply := fixtureEnvelope(fixtureReply("synthetic", 0, "Which?", "A"))
	providerFixtureFile(t, path, fmt.Sprintf(`{"type":"session_meta","payload":{"source":"cli","id":"%[1]s","cwd":%[2]q}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"turn"}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"%[1]s","turn_id":"turn","item":{"type":"UserMessage","id":"start","content":[{"type":"text","text":"Look up"}]}}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"%[1]s","turn_id":"turn","item":{"type":"Extension","kind":"web.search","id":"a","query":"test","action":%[3]s,"results":%[4]s,"private":"hidden"}}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"%[1]s","turn_id":"turn","item":{"type":"UserMessage","id":"steer","content":[{"type":"text","text":%[5]q}]}}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"%[1]s","turn_id":"turn","item":{"type":"WebSearch","id":"b","query":"next","results":%[4]s}}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"%[1]s","turn_id":"turn","item":{"type":"Extension","kind":"other","id":"c","query":"hidden","results":%[4]s}}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"wrong","turn_id":"turn","item":{"type":"Extension","kind":"web.search","id":"d","query":"hidden","results":%[4]s}}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"turn"}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":"%[1]s","turn_id":"next","item":{"type":"UserMessage","id":"new","content":[{"type":"text","text":"Again"}]}}}
`, id, root+"/project", action, results, reply))
	w, err := inspectWorkspaceFile("codex", path)
	if err != nil {
		t.Fatal(err)
	}
	fromFile, err := readWorkspaceFile(t.Context(), w)
	if err != nil {
		t.Fatal(err)
	}
	thread := workspaceThread{ID: id, SessionID: id, Path: path, Source: json.RawMessage(`"cli"`), Cwd: w.Directory}
	thread.Status.Type = "idle"
	user := func(id, text string) any {
		return map[string]any{"id": id, "type": "userMessage", "content": []any{map[string]string{"type": "text", "text": text}}}
	}
	c := &workspaceCodex{codexRPC: codexTestRPC(t, func(req map[string]json.RawMessage) (any, bool) {
		switch string(req["method"]) {
		case `"thread/read"`:
			return map[string]any{"thread": thread}, true
		case `"thread/turns/list"`:
			// One search is missing entirely. The other is present without its results.
			return map[string]any{"data": []any{
				map[string]any{"id": "next", "items": []any{user("new", "Again")}},
				map[string]any{"id": "turn", "items": []any{user("start", "Look up"), user("steer", reply),
					map[string]any{"id": "b", "type": "webSearch", "query": "next", "results": []any{}}}},
			}}, true
		}
		t.Error("unexpected RPC")
		return nil, false
	})}
	fromServer, _, err := c.history(t.Context(), w, nil)
	if err != nil {
		t.Fatal(err)
	}
	for source, history := range map[string][]workspaceMessage{"rollout": fromFile, "app-server": fromServer} {
		var timeline workspaceTimeline
		rows, err := timeline.project(store, w, history)
		if err != nil || len(rows) != 5 {
			t.Fatalf("%s: expected both searches exactly once, got %d rows, %v", source, len(rows), err)
		}
		if rows[0].TurnID != rows[2].TurnID || rows[2].ID == rows[0].ID || rows[2].Blocks[0].Text != "Which?\n\nA" || rows[3].TurnID != rows[0].TurnID || rows[4].TurnID == rows[0].TurnID {
			t.Fatalf("%s: wrong turn grouping or lost projected answer", source)
		}
		for i, want := range map[int]string{1: action, 3: "next"} {
			b := rows[i].Blocks[0]
			if rows[i].Role != "tool" || b.Name != "webSearch" || b.ToolInput != want || b.Text != results {
				t.Fatalf("%s: search at %d lost its input, results, or position", source, i)
			}
		}
		wire, _ := json.Marshal(rows)
		if strings.Contains(string(wire), "hidden") {
			t.Fatal("unrelated fields exposed")
		}
	}
}
