package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeQuestionNativeMapping(t *testing.T) {
	raw := json.RawMessage(`{"questions":[{"question":"框架?","header":"选择","options":[{"label":"A","description":"one"},{"label":"B","description":"two"}],"multiSelect":false},{"question":"功能?","header":"多选","options":[{"label":"x","description":""},{"label":"y","description":""}],"multiSelect":true}],"metadata":{"kept":true}}`)
	spec, e := claudeQuestionSpec(raw)
	if e != nil {
		t.Fatal(e)
	}
	result, e := claudeQuestionOutput(spec, InteractionDecision{Action: "answer", ResponseJSON: `{"answers":{"q0":"自己的答案","q1":["x","y"]}}`})
	if e != nil {
		t.Fatal(e)
	}
	b, _ := json.Marshal(result)
	var output struct {
		Hook struct {
			Input map[string]json.RawMessage `json:"updatedInput"`
		} `json:"hookSpecificOutput"`
	}
	_ = json.Unmarshal(b, &output)
	if string(output.Hook.Input["metadata"]) != `{"kept":true}` || len(output.Hook.Input["questions"]) == 0 {
		t.Fatalf("original input lost: %s", b)
	}
	var answers map[string]string
	_ = json.Unmarshal(output.Hook.Input["answers"], &answers)
	if answers["框架?"] != "自己的答案" || answers["功能?"] != "x, y" {
		t.Fatal(answers)
	}
	for _, bad := range []string{strings.Replace(string(raw), `功能?`, `框架?`, 1), strings.Replace(string(raw), `"label":"x"`, `"label":"x,z"`, 1)} {
		if _, e = claudeQuestionSpec(json.RawMessage(bad)); e == nil {
			t.Fatal("ambiguous native mapping accepted")
		}
	}
	if _, e = claudeQuestionOutput(spec, InteractionDecision{Action: "answer", ResponseJSON: `{"answers":{"q0":"A","q1":["x,z"]}}`}); e == nil {
		t.Fatal("ambiguous answer accepted")
	}
}
func TestElicitationNativeSchema(t *testing.T) {
	fields, e := elicitationFields(json.RawMessage(`{"type":"object","properties":{"enabled":{"type":"boolean"},"count":{"type":"integer","minimum":0},"name":{"type":"string","enum":["a","b"]}},"required":["enabled","count"]}`))
	if e != nil {
		t.Fatal(e)
	}
	spec := InteractionSpec{Kind: "elicitation", Fields: fields, SupportedActions: []string{"accept", "decline", "cancel"}}
	if e = interactionAnswers(spec, "accept", `{"answers":{"enabled":false,"count":0,"name":"a"}}`); e != nil {
		t.Fatal(e)
	}
	for _, raw := range []string{`{"type":"object","properties":{"x":{"type":"string","pattern":".*"}}}`, `{"type":"object","properties":{"x":{"$ref":"https://remote"}}}`, `{"type":"object","properties":{"x":{"type":"string"}},"required":["missing"]}`} {
		if _, e = elicitationFields(json.RawMessage(raw)); e == nil {
			t.Fatal("unknown constraint accepted")
		}
	}
}
func TestOpenCodeNativeFormConditionsAndExternal(t *testing.T) {
	raw := json.RawMessage(`{"id":"frm_one","sessionID":"session","title":"Form","state":{"status":"pending"},"fields":[{"key":"choices","type":"multiselect","options":[{"value":"a","label":"A"},{"value":"b","label":"B"}],"required":true},{"key":"detail","type":"string","when":[{"key":"choices","op":"eq","value":"a"}],"required":true},{"key":"external","type":"external","url":"https://example.test/verify"}]}`)
	spec, e := openCodeFormSpec(raw, "session")
	if e != nil {
		t.Fatal(e)
	}
	if e = interactionAnswers(spec, "answer", `{"answers":{"choices":["a"],"detail":"说明","external":true}}`); e != nil {
		t.Fatal(e)
	}
	for _, response := range []string{`{"answers":{"choices":["b"],"detail":"hidden","external":true}}`, `{"answers":{"choices":["a"],"detail":"","external":true}}`, `{"answers":{"choices":["b"],"external":false}}`} {
		if interactionAnswers(spec, "answer", response) == nil {
			t.Fatal("invalid native answer accepted")
		}
	}
	if _, e = openCodeFormSpec(raw, "global"); e == nil {
		t.Fatal("global rebound")
	}
	if _, e = openCodeFormSpec(json.RawMessage(strings.Replace(string(raw), `"type":"string"`, `"type":"string","pattern":".+"`, 1)), "session"); e == nil {
		t.Fatal("unknown pattern dropped")
	}
}
func TestOpenCodeNativePrimitiveFields(t *testing.T) {
	raw := json.RawMessage(`{"id":"frm_types","sessionID":"session","fields":[{"key":"text","type":"string","minLength":2,"maxLength":2},{"key":"flag","type":"boolean","required":true},{"key":"count","type":"integer","minimum":0},{"key":"ratio","type":"number","maximum":1.5}]}`)
	spec, err := openCodeFormSpec(raw, "session")
	if err != nil {
		t.Fatal(err)
	}
	if spec.Fields[0].LengthUnit != "utf16" {
		t.Fatal("native UTF-16 length lost")
	}
	for _, f := range spec.Fields[1:] {
		if f.LengthUnit != "" {
			t.Fatal("string constraints attached to non-string")
		}
	}
	if err = interactionAnswers(spec, "answer", `{"answers":{"text":"😀","flag":false,"count":0,"ratio":1.25}}`); err != nil {
		t.Fatal(err)
	}
	if interactionAnswers(spec, "answer", `{"answers":{"text":"a","flag":false,"count":0,"ratio":1.25}}`) == nil {
		t.Fatal("native string minimum lost")
	}
}
func TestNativeInteractionVersionAndIDs(t *testing.T) {
	for agent, minimum := range minimums {
		version := minimum.String()
		if !runtimeVersionSupported(agent, version) || runtimeVersionSupported(agent, version+"-beta") {
			t.Fatal(agent)
		}
	}
	if runtimeVersionSupported("claude", "2.1.282") || !nativeInteractionID("parent/child/call") || nativeInteractionID("call\nnext") {
		t.Fatal("invalid native capability boundary")
	}
}

func TestClaudeInteractionHookMigration(t *testing.T) {
	data, record, err := editClaude([]byte(`{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"user-audit"}]}]},"theme":"dark"}`), "install", "p", "/opt/mobterm-cli", HookRecord{})
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]json.RawMessage
	_ = json.Unmarshal(data, &root)
	var hooks map[string][]map[string]json.RawMessage
	_ = json.Unmarshal(root["hooks"], &hooks)
	oldCommand := map[string]any{"type": "command", "command": "'/opt/mobterm-cli' observe --source claude", "timeout": 10}
	oldEntry := map[string]any{"hooks": []any{oldCommand}}
	oldRaw, _ := json.Marshal(oldEntry)
	for i, entry := range hooks["PreToolUse"] {
		if strings.Contains(string(entry["hooks"]), "interaction wait") {
			_ = json.Unmarshal(oldRaw, &hooks["PreToolUse"][i])
		}
	}
	record.ClaudeOwned["PreToolUse"] = string(oldRaw)
	delete(hooks, "Elicitation")
	delete(record.ClaudeOwned, "Elicitation")
	root["hooks"], _ = json.Marshal(hooks)
	data, _ = json.Marshal(root)
	migrated, next, err := editClaude(data, "install", "p", "/opt/mobterm-cli", record)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(migrated), "interaction wait --source claude") != 2 || !strings.Contains(string(migrated), "user-audit") {
		t.Fatal("migration duplicated or deleted hooks", string(migrated))
	}
	again, _, err := editClaude(migrated, "install", "p", "/opt/mobterm-cli", next)
	if err != nil || string(again) != string(migrated) {
		t.Fatal("migration is not idempotent", err)
	}
	removed, _, err := editClaude(migrated, "uninstall", "p", "/opt/mobterm-cli", next)
	if err != nil || strings.Contains(string(removed), "mobterm-cli") || !strings.Contains(string(removed), "user-audit") {
		t.Fatal("uninstall ownership", err)
	}
}
func TestCodexMCPApprovalAndOpenCodeLegacyScope(t *testing.T) {
	p := activityInput{Cwd: "/fixture", ToolName: "mcp__filesystem__read_file", ToolInput: json.RawMessage(`{"path":"/fixture/完整","nested":{"all":true}}`)}
	if !approvalInputSupported("codex", p) {
		t.Fatal("complete MCP rejected")
	}
	p.ToolName = "request_permissions"
	if approvalInputSupported("codex", p) {
		t.Fatal("permission set flattened")
	}
	p.ToolName = "mcp__server__tool"
	p.ToolInput = json.RawMessage(`{"path":"a","path":"b"}`)
	if approvalInputSupported("codex", p) {
		t.Fatal("ambiguous MCP input accepted")
	}
	raw, e := approvalOperation(fixtureLocator(), Activity{Agent: "opencode"}, activityInput{ToolName: "permission", ToolInput: json.RawMessage(`{"action":"bash","resources":["echo fixture"]}`)}, "id", 1, 121)
	if e != nil {
		t.Fatal(e)
	}
	var operation struct {
		Allowed []string `json:"allowed_decisions"`
	}
	_ = json.Unmarshal(raw, &operation)
	if len(operation.Allowed) != 1 || operation.Allowed[0] != "allow_once" {
		t.Fatal("legacy batch deny lacks scope")
	}
}

func TestOpenCodeServerRequiredForNewResponsibilities(t *testing.T) {
	s := testStore(t)
	floor := minimums["opencode"].String()
	for _, server := range []string{"", "1.0.0", floor + "-rc.1", "invalid"} {
		event := map[string]any{"adapter_revision": 2, "runtime_version": floor, "event": "session.execution.succeeded",
			"session_id": "original", "event_id": "occurrence", "instance_id": "instance", "run_id": "run"}
		if server != "" {
			event["server_version"] = server
		}
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = parseActivity(context.Background(), s, "opencode", raw); err == nil || !strings.HasPrefix(err.Error(), "opencode_server_version_") {
			t.Fatalf("new activity accepted or misclassified server %q: %v", server, err)
		}
		_, err = replyRegistration(s, "opencode", replyWaitInput{Version: floor, ServerVersion: server}, Locator{}, true)
		if err == nil || !strings.HasPrefix(err.Error(), "opencode_server_version_") {
			t.Fatalf("new reply accepted or misclassified server %q: %v", server, err)
		}
	}
	// A persisted source from a previous helper has no server evidence.
	record := replyRecord{Agent: "opencode", RuntimeVersion: floor}
	if got := replyOpportunityReason(s, record, true); got != "opencode_server_version_unconfirmed" {
		t.Fatalf("unclaimed legacy source: %s", got)
	}
}

func TestNativeCapabilityMinimums(t *testing.T) {
	for agent, minimum := range minimums {
		next := minimum
		next[2]++
		for _, v := range []string{minimum.String(), minimum.String() + "+build.04", next.String(), next.String() + "-rc.3+build", "15.2.0-preview"} {
			if !runtimeVersionSupported(agent, v) {
				t.Fatalf("%s refused %s", agent, v)
			}
		}
		for _, v := range []string{"", "0.0.1", minimum.String() + "-rc.1", "15.2.0-alpha.01", "15.2.0-preview..7", "v15.2.0", "15.2.0+", "15.2.0\n"} {
			if runtimeVersionSupported(agent, v) {
				t.Fatalf("%s accepted %q", agent, v)
			}
		}
	}
	if runtimeVersionSupported("new-agent", "99.0.0") {
		t.Fatal("ordinary reply needs an implemented adapter")
	}
}

func TestRunningClaudeCannotBorrowPATHVersion(t *testing.T) {
	claudeNotifyEnvironment(t)
	t.Setenv("FIXTURE_CLAUDE_VERSION", "99.1.0 (Claude Code)")
	t.Setenv("CLAUDE_PID", "1")
	if v := runningClassicVersion(context.Background(), testStore(t), "claude"); v != "" {
		t.Fatalf("accepted unrelated binary %s", v)
	}
}

func TestOpenCodeDenyScopeBoundToServerAndNativeRequest(t *testing.T) {
	s, config := setupNativeTest(t, "opencode")
	cli, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err = changeNativeHooks(context.Background(), s, "opencode", "install", config, cli, false); err != nil {
		t.Fatal(err)
	}
	var installation nativeHookRecord
	if err = s.readJSON(nativeRecordName("opencode"), &installation); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(t.TempDir(), "opencode.db")
	if err = os.WriteFile(db, nil, 0600); err != nil {
		t.Fatal(err)
	}
	p := activityInput{NativeStorage: db, SessionID: "native", RequestID: "p1", Cwd: "/project", RuntimeVersion: "2.2.5"}
	storage := nativeStorageKey("opencode", db)
	route, err := logicalSession("opencode", "route")
	if err != nil {
		t.Fatal(err)
	}
	owner := os.Getppid()
	ownerBirth, err := processIdentity(owner)
	if err != nil {
		t.Fatal(err)
	}
	server := os.Getpid()
	birth, err := processIdentity(server)
	if err != nil {
		t.Fatal(err)
	}
	host := nativeHost{Agent: "opencode", Logical: sessionWithStorage(route, storage), Storage: storage, PID: owner, Birth: ownerBirth, Credential: digest(installation.HostToken), ServerPID: server, ServerBirth: birth}
	saveHost := func(h nativeHost) {
		t.Helper()
		if err := s.writeJSON(nativeHostsFile, []nativeHost{h}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		version, kind, source, message string
		valid                          bool
	}{
		{"2.2.5", "session", "", "", true}, {"2.3.0", "session", "", "", true},
		{"2.3.1", "message", `,"source":{"type":"tool","id":"tool","messageID":"step"}`, "step", true},
		{"2.3.2", "unassociated", "", "", true}, {"2.3.2", "message", "", "step", false},
		{"2.3.2", "session", "", "", false}, {"2.3.2", "unassociated", `,"source":null`, "", false},
		{"2.3.2", "message", `,"source":{"type":"tool","id":"tool","messageID":"other"}`, "step", false},
		{"2.3.2", "message", `,"source":{"type":"tool","id":"tool","messageID":"step","extra":true}`, "step", false},
		{"2.3.3", "session", "", "", false}, {"2.3.2-rc.1", "unassociated", "", "", true}, {"2.3.1-rc.1", "session", "", "", false}, {"2.3.1+build", "unassociated", "", "", true}, {"3.0.0", "unassociated", "", "", true}, {"3.0.0", "session", "", "", false},
	} {
		host.ServerVersion = tc.version
		saveHost(host)
		p.ToolInput = json.RawMessage(`{"id":"p1","sessionID":"native","action":"edit","resources":["file"]` + tc.source + "}")
		scope := map[string]any{"kind": tc.kind, "server_version": tc.version, "server_pid": server, "route_id": "route", "directory": p.Cwd, "pending_ids": []string{"p1", "p2"}}
		if tc.message != "" {
			scope["message_id"] = tc.message
		}
		p.PendingPermissions = json.RawMessage(`["p1","p2"]`)
		if verifiedOpenCodeScope(s, p) != nil {
			t.Fatal("an old adapter's session list supplied no server proof")
		}
		p.PendingPermissions, _ = json.Marshal(scope)
		proof := verifiedOpenCodeScope(s, p)
		if (proof != nil) != tc.valid {
			t.Fatalf("unexpected scope for %+v", tc)
		}
		if proof == nil {
			continue
		}
		spec := InteractionSpec{V: 2, Agent: "opencode", Kind: "approval", DenyScope: proof, SessionID: p.SessionID, NativeID: p.RequestID, Cwd: p.Cwd, NativeInput: p.ToolInput, ToolInput: p.ToolInput, SupportedActions: []string{"allow_once", "deny", "release"}}
		if err := interactionAnswers(spec, "deny", "{}"); err != nil {
			t.Fatal(err)
		}
		spec.V = 1
		if interactionAnswers(spec, "deny", "{}") == nil || interactionAnswers(spec, "allow_once", "{}") != nil {
			t.Fatal("legacy request action policy")
		}
		for key, value := range map[string]any{"server_pid": server + 1, "server_version": "0.0.0", "route_id": "other", "directory": "/other", "pending_ids": []string{"p1", "p1"}, "workspace_id": nil, "server_birth": birth} {
			changed := make(map[string]any, len(scope))
			for k, v := range scope {
				changed[k] = v
			}
			changed[key] = value
			p.PendingPermissions, _ = json.Marshal(changed)
			if verifiedOpenCodeScope(s, p) != nil {
				t.Fatalf("accepted conflicting %s", key)
			}
		}
		p.PendingPermissions, _ = json.Marshal(scope)
		changed := host
		changed.ServerBirth = digest("restarted")
		saveHost(changed)
		if verifiedOpenCodeScope(s, p) != nil {
			t.Fatal("server incarnation changed")
		}
	}
}

func TestNotificationQuestionPromptExcludesOptionsAndNonQuestions(t *testing.T) {
	claude, err := claudeQuestionSpec(json.RawMessage(`{"questions":[{"question":"选择哪个版本？","header":"Private header","options":[{"label":"One","description":"Private option"},{"label":"Two","description":"Other option"}],"multiSelect":false}]}`))
	if err != nil {
		t.Fatal(err)
	}
	claude.Agent = "claude"
	form, err := openCodeFormSpec(json.RawMessage(`{"id":"frm_question","sessionID":"session","metadata":{"kind":"question"},"fields":[{"key":"id","type":"string","title":"Choose a version?","default":"Private default"}]}`), "session")
	if err != nil {
		t.Fatal(err)
	}
	form.Agent = "opencode"
	if questionPrompt(claude) != "选择哪个版本？" || questionPrompt(form) != "Choose a version?" {
		t.Fatal("expected just the first question")
	}
	form.NativeMetadata = nil
	claude.Kind = "planApproval"
	for _, other := range []InteractionSpec{form, claude,
		{Agent: "pi", Kind: "question", Title: "Private prompt"},
		{Agent: "codex", Kind: "approval", Message: "Private command", ToolInput: json.RawMessage(`{"questions":[{"question":"Private"}]}`)},
		{Agent: "claude", Kind: "elicitation", Message: "Private URL"},
	} {
		if questionPrompt(other) != "" {
			t.Fatal("non-question exposed a preview")
		}
	}
}
