package cli

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
)

func TestWorkspaceProviderOMPManaged(t *testing.T) {
	f := newWorkspaceFixture(t)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	const script = `#!/bin/sh
if [ "$1" = --version ]; then echo omp/19.8.14; exit; fi
[ "$MOBTERM_MANAGED_AGENT" = omp ] && [ "$*" = 'acp --approval-mode always-ask --no-extensions' ] || exit 2
sid=01960ce1-2065-7e7d-815d-24f58ce5d81a
read_call() {
 IFS= read -r packet || exit 3
 case "$packet" in *"\"method\":\"$1\""*) ;; *) exit 4;; esac
 id=$(printf '%s' "$packet" | sed 's/^.*"id":"\([^"]*\)".*$/\1/')
}
result() { printf '{"jsonrpc":"2.0","id":"%s","result":%s}\n' "$id" "$1"; }
read_call initialize
result '{"protocolVersion":1,"agentInfo":{"name":"omp","version":"19.8.14"},"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"resume":{}},"promptCapabilities":{"image":true,"embeddedContext":true}}}'
if [ -e opened ]; then
 read_call session/resume
 case "$packet" in *"$sid"*) ;; *) exit 5;; esac
 if [ -e resumed ]; then
   printf '{"jsonrpc":"2.0","id":"%s","error":{"code":-32603,"message":"Internal error","data":{"details":"ACP session not found: %s"}}}\n' "$id" "$sid"
   cat > unexpected
   exit
 fi
 touch resumed
 result '{"configOptions":[{"id":"model","currentValue":"test/model"}]}'
 read_call session/prompt
 case "$packet" in *'"text":"continue"'*"$sid"*) ;; *) exit 6;; esac
else
 read_call session/new
 touch opened
 result "{\"sessionId\":\"$sid\"}"
 read_call session/set_config_option
 case "$packet" in *'"value":"test/model"'*) ;; *) exit 7;; esac
 result '{}'
 read_call session/prompt
 case "$packet" in *'"text":"review"'*"$sid"*) ;; *) exit 8;; esac
 printf '{"jsonrpc":"2.0","method":"elicitation/create","id":0,"params":{"mode":"form","sessionId":"%s","message":"Allow tool: bash\\nCommand: make test","requestedSchema":{"type":"object","properties":{"value":{"type":"string","enum":["Approve","Approve bash for this session","Deny"]}},"required":["value"]}}}\n' "$sid"
 IFS= read -r response || exit 9
 case "$response" in *'"id":0'*'"action":"accept"'*'"value":"Approve"'*) ;; *) exit 10;; esac
fi
printf '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"%s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}}}\n' "$sid"
result '{"stopReason":"end_turn","usage":{"inputTokens":4,"outputTokens":2}}'
cat >/dev/null
`
	if err := os.WriteFile(f.dir+"/omp", []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	providers := f.call(t, "inspect", f.frame("providers", nil))
	if !slices.ContainsFunc(providers.Providers, func(p workspaceProvider) bool { return p.Agent == "omp" && p.Available }) {
		t.Fatal("omp not detected")
	}
	q := f.frame("create", nil)
	q.Agent, q.Directory, q.Text, q.Model = "omp", f.dir, "review", "test/model"
	start := f.relay(t, "send", q)
	if start.State != "working" || start.Session == nil {
		t.Fatal("create", start.State, start.Error)
	}
	defer closeWorkspaceACP(*start.Session)
	var page workspaceReceipt
	f.until(t, func() bool {
		page = f.call(t, "inspect", f.frame("history", start.Session))
		return len(page.Requests) == 1
	})
	req := page.Requests[0]
	if req.Kind != "approval" || req.Title != "Oh My Pi" || !strings.Contains(req.Detail, "make test") || !slices.Equal(req.Actions, []string{"allow_once", "deny"}) {
		t.Fatal("invalid permission")
	}
	answer := f.frame("respond", page.Session)
	answer.RequestID, answer.Decision = req.ID, "allow_once"
	if v := f.relay(t, "send", answer); v.State != "accepted" {
		t.Fatal(v.State, v.Error)
	}
	f.srv.jobs.Wait()
	page = f.call(t, "inspect", f.frame("history", start.Session))
	if page.Session == nil || page.Session.Model != q.Model || len(page.Messages) != 2 || page.Messages[1].Blocks[0].Text != "done" {
		t.Fatal("missing response", page.State, page.Error)
	}
	for round := range 2 {
		closeWorkspaceACP(*page.Session)
		reply := f.frame("reply", page.Session)
		reply.Text = "continue"
		if v := f.call(t, "send", reply); v.State != "working" {
			t.Fatal("reply", v.State, v.Error)
		}
		f.srv.jobs.Wait()
		page = f.relay(t, "status", workspaceRequestFrame{agentSessionID: reply.agentSessionID})
		if round == 0 && (page.State != "completed" || page.Session == nil || page.Session.ID != start.Session.ID || page.Session.Summary != "done") {
			t.Fatal("resume", page.State, page.Error)
		}
		if round == 1 && (page.State != "failed" || page.Error != "session_changed") {
			t.Fatal("missing session", page.State, page.Error)
		}
	}
	if info, err := os.Stat(f.dir + "/unexpected"); err == nil && info.Size() != 0 {
		t.Fatal("replaced a missing session")
	}
}

func TestWorkspaceProviderOMPApproval(t *testing.T) {
	for _, tc := range []struct{ detail, choices, once string }{
		{"Command: make test", `"Approve","Deny"`, "Approve"},
		{"Command: make test", `"Approve","Approve bash for this session","Deny"`, "Approve"},
		{"Command: make test", `"Approve","Approve other for this session","Deny"`, ""},
		{"Path: test", `"Approve File","Always Approve File","Approve Once","Deny"`, "Approve Once"},
		{"", `"Approve","Deny"`, ""},
		{"Reason: write requested", `"Approve","Deny"`, ""},
		{"Origin: MCP server tool", `"Approve","Deny"`, ""},
		{"Origin: MCP server tool\nReason: untrusted tool\n  ", `"Approve","Deny"`, ""},
		{"Origin: MCP server tool\nReason: write requested\nArguments: {path: test}", `"Approve","Deny"`, "Approve"},
		{"Command: run […500ch elided…]", `"Approve","Deny"`, ""},
		{"Command: run", `"Always Approve","Deny"`, ""},
	} {
		r := workspaceRequest{Detail: "Allow tool: bash\n" + tc.detail}
		schema := json.RawMessage(`{"type":"object","properties":{"value":{"type":"string","enum":[` + tc.choices + `]}},"required":["value"]}`)
		answer, err := workspaceOMPApproval(&r, schema)
		if err != nil || r.Kind != "approval" || slices.Contains(r.Actions, "allow_once") != (tc.once != "") {
			t.Fatal("wrong actions", err)
		}
		if _, err := answer(workspaceRequestFrame{Decision: "answer", Answers: map[string]json.RawMessage{"value": json.RawMessage(`"Always Approve"`)}}); err == nil {
			t.Fatal("permission bypass")
		}
		if tc.once != "" {
			v, err := answer(workspaceRequestFrame{Decision: "allow_once"})
			raw, _ := json.Marshal(v)
			if err != nil || !strings.Contains(string(raw), `"value":"`+tc.once+`"`) {
				t.Fatal("expected single-use decision")
			}
		}
		if _, err := answer(workspaceRequestFrame{Decision: "deny"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWorkspaceProviderOMPInput(t *testing.T) {
	dir := t.TempDir()
	providerFixtureFile(t, dir+"/file", "plain text")
	providerFixtureFile(t, dir+"/image", "\x89PNG\r\n\x1a\nfixture")
	providerFixtureFile(t, dir+"/pdf", "%PDF-1.7\n")
	c := &workspaceACP{agent: "omp", inputImage: true, inputResource: true}
	q := workspaceRequestFrame{Text: "/new", Attachments: []string{dir + "/file", dir + "/image"}}
	parts, err := workspaceACPInput(q, c)
	raw, _ := json.Marshal(parts)
	if err != nil || len(parts) != 3 || !strings.Contains(string(raw), `"text":"plain text"`) || !strings.Contains(string(raw), `"type":"image"`) || strings.Contains(string(raw), `"text":"/new"`) {
		t.Fatal("wrong OMP attachments or dispatched slash command", err)
	}
	q.Attachments = []string{dir + "/pdf"}
	if _, err := workspaceACPInput(q, c); !errors.Is(err, errProviderAction) {
		t.Fatal("silently sent a URI placeholder")
	}
}
