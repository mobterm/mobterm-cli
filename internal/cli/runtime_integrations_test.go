package cli

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestIntegrationPlanBindsPackagedAsset(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	if _, err := s.installation(); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := integrationPlan(s, exe, "opencode", "install")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Dir, "native", "opencode", "tui.js")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("existing file\n"), 0600); err != nil {
		t.Fatal(err)
	}
	next, err := integrationPlan(s, exe, "opencode", "install")
	if err != nil || next == plan {
		t.Fatal("the original plan survived an asset change", err)
	}
}

func TestManagedHookChangeKeepsOriginalReceipt(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	pair := testPair(id, "https://integrations.invalid")
	if err = s.savePair(t.Context(), pair); err != nil {
		t.Fatal(err)
	}
	fx := replyFixture{s: s, pairs: []Pair{pair}, api: API{&http.Client{}}}
	businessRuntimeFixture(t, fx, []string{runtimeIntegrationCapability})
	call := func(op string, frame runtimeIntegrationFrame) any {
		t.Helper()
		value, err := integrationOperationFrame(t.Context(), s, fx.api, op, bytes.NewReader(framed(map[string]any{"v": 1, "pair_id": pair.PairID, "frame": frame})))
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	for _, agent := range []string{"codex", "claude", "opencode", "pi"} {
		for _, action := range []string{"install", "uninstall"} {
			f := runtimeIntegrationFrame{V: 1, Agent: agent, Action: action}
			f.Plan = call("inspect", f).(map[string]any)["plan"].(string)
			f.ID, f.Expires = newRuntimeUUID(), time.Now().Unix()+25
			result := call("send", f).(managementResult[map[string]any])
			if result.State != "completed" || result.Receipt == nil || (*result.Receipt)["ok"] != true {
				t.Fatalf("%s %s %v", agent, action, result)
			}
			// A completed request stays idempotent even if the operator
			// subsequently removes the integration outside this channel.
			manual := agent == "codex" && action == "install"
			path, _ := configPath("codex")
			jsonPath := filepath.Join(filepath.Dir(path), "hooks.json")
			if manual {
				if err := os.Remove(jsonPath); err != nil {
					t.Fatal(err)
				}
			}
			for _, op := range []string{"status", "send"} {
				again := call(op, f).(managementResult[map[string]any])
				if !bytes.Equal(resultBytes(t, result), resultBytes(t, again)) {
					t.Fatal("original receipt changed", agent, action)
				}
			}
			if manual {
				if _, err := os.Stat(jsonPath); !os.IsNotExist(err) {
					t.Fatal("receipt lookup repeated the installation")
				}
				repair := runtimeIntegrationFrame{V: 1, Agent: agent, Action: "install"}
				preview := call("inspect", repair).(map[string]any)
				health := preview["discovery"].(map[string]any)["health"].(map[string]agentHealth)[agent]
				if health.ConfigurationState != "partial" || health.RecoveryAction != "" {
					t.Fatal("live inspection used a previous receipt", health)
				}
				repair.Plan = preview["plan"].(string)
				repair.ID, repair.Expires = newRuntimeUUID(), time.Now().Unix()+25
				got := call("send", repair).(managementResult[map[string]any])
				if got.Receipt == nil || (*got.Receipt)["ok"] != true || inspectHook(s, agent).ConfigurationState != "complete" {
					t.Fatal("confirmed repair failed")
				}
			}
		}
	}
	for _, raw := range []string{`{"v":1,"agent":"codex","action":"install","executable":"/tmp/test"}`, `{"v":1,"agent":"pi","action":"run"}`} {
		if _, err := parseIntegrationFrame("inspect", []byte(raw)); err == nil {
			t.Fatal("accepted invalid integration request")
		}
	}
}
