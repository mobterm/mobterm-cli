package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAntigravityDiscoveryAndHookLifecycle(t *testing.T) {
	s, bin := discoveryEnvironment(t)
	if err := os.Remove(filepath.Join(bin, "omp")); err != nil {
		t.Fatal(err)
	}
	home := os.Getenv("HOME")
	fallback := filepath.Join(home, ".local", "bin", "agy")
	if err := os.MkdirAll(filepath.Dir(fallback), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(bin, "agy"), fallback); err != nil {
		t.Fatal(err)
	}
	// An unrelated command with the product's long name must never be used.
	writeLayoutFile(t, filepath.Join(bin, "antigravity"), []byte("#!/bin/sh\nexit 1\n"), 0700)
	if got := probeAgent(t.Context(), "antigravity"); got.reason != "" || got.actual != agentCompatibilities["antigravity"].reference {
		t.Fatal(got)
	}
	writeLayoutFile(t, filepath.Join(bin, "agy"), []byte("#!/bin/sh\n[ \"$AGY_CLI_DISABLE_AUTO_UPDATE\" = true ] && echo 1.5.21\n"), 0700)
	if got := probeAgent(t.Context(), "antigravity"); got.reason != "below_minimum" {
		t.Fatal(got)
	}
	exe, _ := os.Executable()
	change := func(action string) error {
		receipt, err := changeManagedHooks(t.Context(), s, "antigravity", action, false, exe)
		if err == nil && action == "install" && receipt["activation"] != "restart_required" {
			t.Fatal("missing activation")
		}
		return err
	}
	path := filepath.Join(home, ".gemini", "config", "hooks.json")
	if change("install") == nil {
		t.Fatal("installed despite unsupported PATH version")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("changed configuration before successful probe")
	}
	if err := os.Remove(filepath.Join(bin, "agy")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	original := []byte("{\n  \"other\": { \"Stop\": [{\"command\":\"keep\"}] }\n}\n")
	writeLayoutFile(t, path, original, 0600)
	for range 2 {
		if err := change("install"); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil || !json.Valid(data) || bytes.Count(data, []byte("notify --source antigravity")) != 1 || bytes.Contains(data, []byte("PreToolUse")) {
		t.Fatal("incorrect hook")
	}
	if h := inspectHook(s, "antigravity"); !h.notifyInstalled || h.ConfigurationState != "complete" {
		t.Fatal(h)
	}
	if _, _, err := editAntigravity(data, "uninstall", path, exe, HookRecord{}); err == nil {
		t.Fatal("claimed an unowned bundle")
	}
	r := runReconcileTest(t, false, 0)
	if len(r.Agents) != 5 || r.Agents[4].Status != "current" || !r.validUpgrade(r.CLIPath, r.CLIVersion, 0) {
		t.Fatal(r)
	}
	for _, edited := range [][]byte{
		bytes.Replace(data, []byte(`"mobterm-cli":`), []byte(`"renamed":`), 1),
		bytes.Replace(data, []byte(`"mobterm-cli":{`), []byte(`"mobterm-cli":{"enabled":false,`), 1),
		bytes.Replace(data, []byte("notify --source"), []byte("my-notify --source"), 1),
		bytes.Replace(data, []byte(`"mobterm-cli":`), []byte(`"mobterm-cli":{},"mobterm-cli":`), 1),
	} {
		writeLayoutFile(t, path, edited, 0600)
		if change("install") == nil || change("uninstall") == nil || inspectHook(s, "antigravity").notifyInstalled {
			t.Fatal("accepted edited hook")
		}
		runReconcileTest(t, false, 2)
		if now, _ := os.ReadFile(path); !bytes.Equal(now, edited) {
			t.Fatal("overwrote edited hook")
		}
	}
	writeLayoutFile(t, path, data, 0600)
	if err := os.Remove(fallback); err != nil {
		t.Fatal(err)
	}
	status := map[string]any{}
	addStatusDiagnostics(t.Context(), s, "", status)
	if status["health"].(map[string]agentHealth)["antigravity"].ConfigurationState != "complete" {
		t.Fatal("lost installed integration after agy disappeared")
	}
	if err := change("uninstall"); err != nil {
		t.Fatal(err)
	}
	addStatusDiagnostics(t.Context(), s, "", status)
	if len(status["health"].(map[string]agentHealth)) != 4 {
		t.Fatal("legacy full status no longer readable without agy")
	}
	if now, _ := os.ReadFile(path); !bytes.Equal(now, original) {
		t.Fatal("changed unrelated hook bytes")
	}
	if r := runReconcileTest(t, false, 0); len(r.Agents) != 4 || !r.validUpgrade(r.CLIPath, r.CLIVersion, 0) {
		t.Fatal("legacy receipt no longer readable")
	}
}

const agyStop = `{"hookEventName":"Stop","fullyIdle":true,"terminationReason":"NO_TOOL_CALL","conversationId":"ec33ebf9-0cba-4100-8142-c61503f6c587","rootConversationId":"ec33ebf9-0cba-4100-8142-c61503f6c587","lastUserInput":"private prompt","transcriptPath":"private path"}`

func TestAntigravityStopFilterAndNeutralDecision(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	for _, change := range [][2]string{
		{"Stop", "PreToolUse"}, {"true", "false"}, {"NO_TOOL_CALL", "USER_CANCELED"}, {"NO_TOOL_CALL", "ERROR"},
		{"NO_TOOL_CALL", "MAX_INVOCATIONS"}, {"rootConversationId", "missing"}, {"ec33ebf9", "bc33ebf9"},
		{`"fullyIdle":true`, `"fullyIdle":false,"FullyIdle":true`},
		{`"fullyIdle":true`, `"fullyIdle":false,"fullyIdle":true`}, {`"fullyIdle":true`, `"fullyIdle":true,"error":"failed"`},
	} {
		payload := strings.Replace(agyStop, change[0], change[1], 1)
		if a, _ := antigravityCompletion([]byte(payload)); a.State != "" {
			t.Fatal("unexpected completion", change)
		}
	}
	t.Setenv("MOBTERM_MANAGED_AGENT", "antigravity")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"notify", "--source", "antigravity"}, strings.NewReader(agyStop), &stdout, &stderr); code != 0 || stdout.String() != "{\"decision\":\"\"}\n" || stderr.Len() != 0 {
		t.Fatal("invalid Stop response", code)
	}
	if db, err := loadRuns(s); err != nil || len(db.Runs) != 0 {
		t.Fatal("managed turn duplicated")
	}
}

func TestAntigravityVerifiedStopDelivery(t *testing.T) {
	ctx := t.Context()
	s, _ := discoveryEnvironment(t)
	t.Setenv("MOBTERM_MANAGED_AGENT", "")
	t.Setenv("TMUX", "")
	t.Setenv("HERDR_PANE_ID", "")
	fixtureClassicHostVersion(t)
	exe, _ := os.Executable()
	if err := changeHooks(ctx, s, "antigravity", "install", "", exe, true); err != nil {
		t.Fatal(err)
	}
	verifyTerminalCompletions(t, s, "antigravity", agyStop, agyStop)
}

func verifyTerminalCompletions(t *testing.T, s Store, agent string, events ...string) {
	t.Helper()
	ctx := t.Context()
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	p := testPair(id, "")
	deliveries := make(chan Envelope, len(events))
	relay := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			caps := activityCaps(p)
			caps["unbound_completions_v1"] = true
			printJSON(w, caps)
			return
		}
		var e Envelope
		if !strings.HasSuffix(r.URL.Path, "/events") || json.NewDecoder(r.Body).Decode(&e) != nil {
			t.Error("unexpected operation")
			http.NotFound(w, r)
			return
		}
		deliveries <- e
		printJSON(w, map[string]any{"v": 2, "event_id": e.EventID, "state": "accepted", "outbox_handoff": true})
	}))
	defer relay.Close()
	p.APIURL = relay.URL
	if err := s.savePair(ctx, p); err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if err := notify(ctx, s, API{relay.Client()}, agent, []byte(event)); err != nil {
			t.Fatal(err)
		}
	}
	if len(deliveries) != 2 {
		t.Fatal("expected two distinct completions")
	}
	var run string
	for range 2 {
		e := <-deliveries
		payload := summaryPlaintext(t, p, e)
		if payload["agent"] != agent || payload["installation_id"] != id || payload["locator"] != nil || payload["source"] == nil || payload["run_id"] == run || e.Kind != "turn_completed" {
			t.Fatal("unexpected completion")
		}
		run, _ = payload["run_id"].(string)
		if b, _ := json.Marshal(payload); bytes.Contains(b, []byte("private")) {
			t.Fatal("prompt or path exposed")
		}
	}
	records, err := outboxRecords(ctx, s, p.PairID, false)
	if err != nil || len(records) != 2 {
		t.Fatal("missing outbox")
	}
	for _, r := range records {
		if r.Reply != nil || r.Navigation != nil {
			t.Fatal("invalid terminal authority")
		}
	}
}
