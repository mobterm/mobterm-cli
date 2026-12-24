package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestIntegrationChoice(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  []string
	}{
		{"\n", allIntegrationAgents()},
		{"2\n\n", []string{"claude"}},
		{"6, 1,4\r\n\n", []string{"codex", "pi", "omp"}},
		{"4,1\na\n\n", allIntegrationAgents()},
		{"0\n", nil}, {"1\nskip\n", nil},
		{"", nil}, {"1,2\n", nil}, {"\r", nil},
		{"2,2\n8\n4,\n3\n\n", []string{"opencode"}},
		{"1,9\n\n", nil},
		{strings.Repeat("x", 260) + "\n\n", nil},
	} {
		var out bytes.Buffer
		got := chooseIntegrations(strings.NewReader(tc.input), humanResult{&out, terminalCaps{Width: 80}})
		if !slices.Equal(got, tc.want) {
			t.Errorf("%q => %v, want %v", tc.input, got, tc.want)
		}
		if !strings.Contains(out.String(), "mobterm-cli hooks uninstall --agent codex") {
			t.Fatal("missing removal guidance")
		}
		if strings.Count(out.String(), "[x]") != len(agentAdapters) {
			t.Fatal("missing checkboxes")
		}
		for _, spec := range agentAdapters {
			item := integrationChoices[spec.name]
			if item.label == "" || item.description == "" || !strings.Contains(out.String(), item.label) {
				t.Fatal("missing explanation", spec.name)
			}
		}
	}
}

func TestIntegrationChoiceAutomation(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	var out, diagnostic bytes.Buffer
	if run([]string{"hooks", "choose"}, forbiddenHelpInput{}, &out, &diagnostic) != 0 ||
		!json.Valid(out.Bytes()) || !strings.Contains(out.String(), `"skipped":true`) || diagnostic.Len() != 0 {
		t.Fatal(out.String(), diagnostic.String())
	}
	if _, err := os.Lstat(s.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("choice initialized state", err)
	}
	caps, err := readCapabilities(s)
	if err != nil || caps["hooks_reconcile_agents"] != 1 || caps["hooks_reconcile_all"] != nil || caps["hooks_reconcile"] != nil {
		t.Fatal("unexpected automatic setup declaration", err)
	}
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{nil, nil},
		{[]string{"--json"}, nil},
		{[]string{"--agents", "none"}, []string{}},
		{[]string{"--agents", "all"}, allIntegrationAgents()},
		{[]string{"--agents=pi,codex"}, []string{"codex", "pi"}},
	} {
		req, err := parseUpgrade(tc.args)
		if err != nil || !slices.Equal(req.agents, tc.want) || (req.agents == nil) != (tc.want == nil) {
			t.Errorf("%v => %v, %v", tc.args, req, err)
		}
	}
}

func TestIntegrationChoiceScope(t *testing.T) {
	s, bin := discoveryEnvironment(t)
	if err := os.Remove(filepath.Join(bin, "agy")); err != nil {
		t.Fatal(err)
	}
	check := func(selected string, preview bool, expected ...string) {
		t.Helper()
		var out, diag bytes.Buffer
		args := []string{"hooks", "reconcile", "--agents", selected}
		if preview {
			args = append(args, "--check")
		}
		args = append(args, "--json")
		var receipt reconcileReceipt
		if run(args, forbiddenHelpInput{}, &out, &diag) != 0 || diag.Len() != 0 || !decodeUpgradeReceipt(out.Bytes(), &receipt) || len(receipt.Agents) != len(expected) {
			t.Fatal(out.String(), diag.String())
		}
		for i, name := range expected {
			want := "updated"
			if preview {
				want = "available"
			}
			if name == "antigravity" {
				want = "skipped"
			}
			if receipt.Agents[i].Agent != name || receipt.Agents[i].Status != want {
				t.Fatal(receipt)
			}
		}
	}
	check("omp,claude,antigravity", true, "claude", "antigravity", "omp")
	if _, err := os.Lstat(s.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preview wrote state", err)
	}
	check("omp,claude,antigravity", false, "claude", "antigravity", "omp")
	for _, spec := range agentAdapters {
		for _, component := range spec.components {
			want := spec.name == "claude" || spec.name == "omp"
			if found, err := reconcileCandidate(s, spec.name, component); err != nil || found != want {
				t.Errorf("%s %s owned=%t, %v", spec.name, component, found, err)
			}
		}
		if spec.name != "claude" && spec.name != "omp" {
			if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), spec.name+".probes")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("unexpected probe of %s", spec.name)
			}
		}
	}
	check("pi", false, "pi")
}

func TestIntegrationChoiceInvalidSelection(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	for _, extra := range [][]string{
		{"--agents", ""}, {"--agents", "pi,"}, {"--agents", "pi,unknown"},
		{"--agents", "codex,codex"}, {"--agents", "all,codex"}, {"--agents", "claude", "--agents", "codex"},
		{"--agents", "codex", "--all"},
	} {
		for _, base := range [][]string{{"hooks", "reconcile"}, {"upgrade"}} {
			var out, diag bytes.Buffer
			if run(append(base, extra...), forbiddenHelpInput{}, &out, &diag) != 1 || !strings.Contains(diag.String(), "invalid") {
				t.Fatalf("%v %v => %s / %s", base, extra, &out, &diag)
			}
		}
	}
	if _, err := os.Lstat(s.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("bad selection wrote state", err)
	}
}

func TestIntegrationChoiceNeutralSkip(t *testing.T) {
	s, bin := discoveryEnvironment(t)
	if err := os.Remove(filepath.Join(bin, "agy")); err != nil {
		t.Fatal(err)
	}
	if err := setIntegrationOptOut(t.Context(), s, "claude", true); err != nil {
		t.Fatal(err)
	}
	for _, preview := range []bool{true, false} {
		args := []string{"hooks", "reconcile", "--agents", "claude,antigravity", "--json"}
		if preview {
			args = append(args, "--check")
		}
		var out, diag bytes.Buffer
		var r reconcileReceipt
		if run(args, forbiddenHelpInput{}, &out, &diag) != 0 || diag.Len() != 0 || !decodeUpgradeReceipt(out.Bytes(), &r) || len(r.Agents) != 2 || r.Overall != "complete" || r.RequiresAction {
			t.Fatalf("%s / %s", &out, &diag)
		}
		if !preview && !r.validUpgrade(r.CLIPath, version, 0, "claude", "antigravity") {
			t.Fatal("invalid scoped receipt", r)
		}
		for i, reason := range []string{"opted_out", "not_detected"} {
			for _, part := range r.Agents[i].Components {
				if part.Status != "skipped" || part.Reason != reason {
					t.Fatal(part)
				}
			}
		}
		out.Reset()
		r.display(humanResult{&out, terminalCaps{Width: 120}})
		if strings.Count(out.String(), "Previously removed") != 1 || !strings.Contains(out.String(), "Agent not detected") || !strings.Contains(out.String(), "hooks install --agent claude") {
			t.Fatal(out.String())
		}
	}
}

func TestIntegrationChoiceUninstallOnlyOneAgent(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	codex, err := configPath("codex")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(codex), 0700); err != nil {
		t.Fatal(err)
	}
	const original = "notify = ['personal-notifier']\n"
	writeLayoutFile(t, codex, []byte(original), 0600)
	command := func(args ...string) []byte {
		t.Helper()
		var out, diag bytes.Buffer
		if run(append(args, "--json"), forbiddenHelpInput{}, &out, &diag) != 0 || diag.Len() != 0 {
			t.Fatalf("%v: %s / %s", args, &out, &diag)
		}
		return out.Bytes()
	}
	command("hooks", "reconcile", "--agents", "codex,pi")
	pi, err := nativeConfigPath("pi")
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(pi)
	if err != nil {
		t.Fatal(err)
	}
	checkPi := func() {
		t.Helper()
		now, err := os.Stat(pi)
		if err != nil || !os.SameFile(before, now) || !before.ModTime().Equal(now.ModTime()) || !nativeHooksInstalled(s, "pi") {
			t.Fatal("unrelated Pi integration changed", err)
		}
	}
	command("hooks", "uninstall", "--agent", "codex")
	checkPi()
	var r reconcileReceipt
	if !decodeUpgradeReceipt(command("hooks", "reconcile", "--agents", strings.Join(allIntegrationAgents(), ",")), &r) ||
		len(r.Agents) != len(agentAdapters) || r.Agents[0].Status != "skipped" || r.Agents[0].Components[0].Reason != "opted_out" {
		t.Fatal("batch install ignored uninstall", r)
	}
	if data, err := os.ReadFile(codex); err != nil || !bytes.Contains(data, []byte("personal-notifier")) || bytes.Contains(data, []byte("mobterm")) {
		t.Fatal("failed to preserve original notifier", err)
	}
	checkPi()
	command("hooks", "install", "--agent", "codex")
	if optedOut, err := integrationOptedOut(s, "codex"); err != nil || optedOut || !inspectHook(s, "codex").notifyInstalled {
		t.Fatal("explicit reinstall failed", err)
	}
	checkPi()
}
