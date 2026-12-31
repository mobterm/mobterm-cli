package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWorkspaceProviderCLIModelSelection(t *testing.T) {
	for _, agent := range []string{"claude", "pi"} {
		t.Run(agent, func(t *testing.T) {
			root, s := workspaceProviderFixture(t)
			native := newRuntimeUUID()
			q := workspaceRequestFrame{Action: "create", Agent: agent, Text: "probe-input", Directory: root + "/project",
				Model: "sample", Options: &workspaceModelOptions{Effort: "high", Speed: "fast", Mode: "plan"}}
			q.Operation = newRuntimeUUID()
			start := fmt.Sprintf("#!/bin/sh\nset -eu\nif [ \"$1\" = --version ]; then echo '%s'; exit 0; fi\n", agentOutput(agent, agentCompatibilities[agent].reference))
			script := fmt.Sprintf(`IFS= read -r init || exit 1
case "$init" in *initialize*) :;; *) exit 2;; esac
response='{"type":"control_response","response":{"subtype":"success","request_id":"catalog","response":{"account":{"email":"private"},"models":[{"value":"default"},{"value":"sample","displayName":"Example","supportsFastMode":true,"supportedEffortLevels":["medium","high"]}],"fast_mode_state":"on","current_permission_mode":"plan"}}}'
case "$*" in
*--bare*--no-session-persistence*--strict-mcp-config*)
    [ "$HOME" != '%s' ] && [ "$CLAUDE_CONFIG_DIR" != '%s/claude' ] || exit 3
    if IFS= read -r extra; then exit 4; fi
    echo "$response"
    exit 0;;
*'--model sample --effort '*' --permission-mode plan --settings {"fastMode":true}'*) :;;
*) exit 5;;
esac
echo "$response"
IFS= read -r prompt || exit 6
case "$prompt" in *probe-input*) :;; *) exit 7;; esac
echo '{"type":"system","subtype":"init","model":"sample","session_id":"%s"}'
echo '{"type":"result","subtype":"success","session_id":"%s","result":"ok"}'
`, root, root, native, native)
			if agent == "pi" {
				providerFixtureFile(t, root+"/pi/auth.json", "{}")
				q.Model, q.Options = "local/sample", &workspaceModelOptions{Effort: "high"}
				script = fmt.Sprintf(`IFS= read -r init || exit 1
model='{"id":"sample","name":"Example","provider":"local","reasoning":true,"thinkingLevelMap":{"minimal":null,"xhigh":"xhigh"},"baseUrl":"private"}'
case "$*" in
*--no-session*--offline*--no-extensions*--no-mcp*--no-tools*)
    [ "$HOME" != '%s' ] && [ "$PI_CODING_AGENT_DIR" = '%s/pi' ] || exit 2
    case "$init" in *get_available_models*) :;; *) exit 3;; esac
    IFS= read -r state || exit 4
    if IFS= read -r extra; then exit 5; fi
    echo '{"id":"catalog","type":"response","command":"get_available_models","success":true,"data":{"models":['"$model"']}}'
    echo '{"id":"selection","type":"response","command":"get_state","success":true,"data":{"model":'"$model"',"thinkingLevel":"low"}}'
    exit 0;;
*'--no-tools --model local/sample --thinking '*) :;;
*) exit 6;;
esac
echo '{"id":"%s/state","type":"response","command":"get_state","success":true,"data":{"sessionId":"%s","model":'"$model"',"thinkingLevel":"high"}}'
IFS= read -r prompt || exit 7
case "$prompt" in *probe-input*) :;; *) exit 8;; esac
echo '{"id":"%s","type":"response","command":"prompt","success":true,"data":{"disposition":"started"}}'
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"ok"}]}}'
echo '{"type":"agent_settled","aborted":false}'
`, root, root, q.Operation, native, q.Operation)
			}
			path := root + "/bin/" + agent
			providerFixtureFile(t, path, start+script)
			if err := os.Chmod(path, 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			list, err := workspaceCLICatalog(ctx, s, agent)
			if err != nil || len(list) != 1 || list[0].ID != q.Model || list[0].Label != "Example" {
				t.Fatalf("invalid model catalog, %v", err)
			}
			raw, _ := json.Marshal(list)
			if bytes.Contains(raw, []byte("private")) {
				t.Fatal("unrelated initialization data reached the UI")
			}
			m := list[0]
			if agent == "pi" && (!m.Default || m.DefaultEffort != "low" || !slices.Equal(m.Efforts, []string{"off", "low", "medium", "high", "xhigh"})) {
				t.Fatal("Pi advertised unsupported or missing reasoning levels")
			}
			if agent == "claude" && (m.Default || !m.Plan || len(m.Speeds) != 1 || m.Speeds[0].ID != "fast" || !slices.Equal(m.Efforts, []string{"medium", "high"})) {
				t.Fatal("incomplete Claude capabilities")
			}
			w := workspaceSession{ID: digest("managed " + agent)}
			out, err := actWorkspaceSession(ctx, s, w, q, nil)
			if err != nil || out.Session.NativeID != native || out.Session.Model != q.Model || out.Session.Options == nil || *out.Session.Options != *q.Options {
				t.Fatalf("selection not retained: %v", err)
			}
			q.Options.Effort = "max"
			if _, err := actWorkspaceSession(ctx, s, w, q, nil); !errors.Is(err, errProviderInvalid) {
				t.Fatalf("unsupported selection reached dispatch: %v", err)
			}
		})
	}
}

func TestWorkspaceProviderCLIModelChangeFailure(t *testing.T) {
	for _, agent := range []string{"claude", "pi"} {
		t.Run(agent, func(t *testing.T) {
			root, store := workspaceProviderFixture(t)
			w := workspaceSession{ID: digest("managed " + agent), Agent: agent, Source: "managed",
				NativeID: newRuntimeUUID(), Directory: root + "/project", Model: "local/old",
				Options: &workspaceModelOptions{Effort: "high"}}
			w.Binding = workspaceProviderBinding(w, conversationWorkspace(w.Directory))
			q := workspaceRequestFrame{Action: "reply", Model: "local/new", Text: "switch"}
			q.Operation = newRuntimeUUID()
			script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then echo '%s'; exit; fi\n",
				agentOutput(agent, agentCompatibilities[agent].reference))
			if agent == "pi" {
				script += fmt.Sprintf(`IFS= read -r request || exit 2
echo '{"id":"%s/state","type":"response","command":"get_state","success":true,"data":{"sessionId":"%s","model":{"provider":"local","id":"new"}}}'
`, q.Operation, w.NativeID)
			}
			script += "IFS= read -r prompt || exit 3\n"
			if agent == "claude" {
				script += fmt.Sprintf(`echo '{"type":"system","subtype":"init","model":"local/new","session_id":"%s"}'
`, w.NativeID)
			}
			script += `echo '{"type":"error"}'
`
			if err := os.WriteFile(root+"/bin/"+agent, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			out, err := actWorkspaceSession(ctx, store, w, q, nil)
			if err == nil || err.Error() != "turn_failed" {
				t.Fatal("provider did not fail after accepting the prompt", err)
			}
			if out.Session.Model != w.Model || out.Session.Options == nil || *out.Session.Options != *w.Options {
				t.Fatalf("failed turn changed saved selection: %q %+v", out.Session.Model, out.Session.Options)
			}
		})
	}
}

func TestWorkspaceProviderCLIOptionGuards(t *testing.T) {
	root, _ := workspaceProviderFixture(t)
	if workspacePiCatalogRoot() != "" {
		t.Fatal("initialization of fresh Pi profile allowed")
	}
	providerFixtureFile(t, root+"/pi/auth.json", "{}")
	providerFixtureFile(t, root+"/pi/old.jsonl", "{}")
	if workspacePiCatalogRoot() != "" {
		t.Fatal("migration of legacy sessions allowed")
	}
	for _, o := range []workspaceModelOptions{{Mode: "auto"}, {Speed: "unsupported"}, {Effort: "--settings"}} {
		for _, agent := range []string{"claude", "pi", "opencode"} {
			if _, err := workspaceCLIModelArgs(agent, workspaceRequestFrame{Model: "model", Options: &o}); err == nil {
				t.Fatal("unsupported CLI option accepted")
			}
		}
	}
	q := workspaceRequestFrame{Model: "sample", Options: &workspaceModelOptions{Speed: "default", Mode: "default"}}
	args, err := workspaceCLIModelArgs("claude", q)
	if err != nil || strings.Join(args, " ") != `--permission-mode default --settings {"fastMode":false}` {
		t.Fatal("Claude fast or plan not cleared")
	}
}
