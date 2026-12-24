package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runReconcileTest(t *testing.T, check bool, code int) reconcileReceipt {
	t.Helper()
	args := []string{"hooks", "reconcile", "--json"}
	if check {
		args = append(args, "--check")
	}
	var out, diag bytes.Buffer
	if got := run(args, nil, &out, &diag); got != code || diag.Len() != 0 || out.Len() > maxReconcileReceipt || bytes.Contains(out.Bytes(), []byte{27}) {
		t.Fatalf("exit=%d out=%s diagnostic=%s", got, out.String(), diag.String())
	}
	var r reconcileReceipt
	if err := json.Unmarshal(out.Bytes(), &r); err != nil || r.V != 1 || (len(r.Agents) < 4 || len(r.Agents) > len(agentAdapters)) || r.CLIVersion != version || !filepath.IsAbs(r.CLIPath) {
		t.Fatalf("invalid receipt %v: %+v", err, r)
	}
	return r
}

func TestReconcileNoIdentityOrUnownedProbes(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	for _, check := range []bool{true, false} {
		r := runReconcileTest(t, check, 0)
		if r.RequiresAction || r.Overall != "complete" {
			t.Fatal(r)
		}
		for _, a := range r.Agents {
			if a.Status != "skipped" {
				t.Fatal(a)
			}
			for _, c := range a.Components {
				if c.Reason != "unmanaged" {
					t.Fatal(c)
				}
			}
			if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), a.Agent+".probes")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unmanaged agent was probed")
			}
		}
		if _, err := os.Lstat(s.Dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("unmanaged account was changed")
		}
	}
}

func TestReconcileIndependentProbeFailures(t *testing.T) {
	s, bin := discoveryEnvironment(t)
	if err := ensureDir(s.Dir, true); err != nil {
		t.Fatal(err)
	}
	for _, spec := range agentAdapters {
		name := nativeRecordName(spec.name)
		if spec.hasHooks() {
			name = "hooks-" + spec.name + ".json"
		}
		if err := s.writeJSON(name, map[string]string{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(bin, "codex")); err != nil {
		t.Fatal(err)
	}
	writeLayoutFile(t, filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 1\n"), 0700)
	writeLayoutFile(t, filepath.Join(bin, "opencode"), []byte("#!/bin/sh\necho 'opencode v1.0.0'\n"), 0700)
	for _, check := range []bool{true, false} {
		r := runReconcileTest(t, check, 2)
		if r.Overall != "attention" || !r.RequiresAction {
			t.Fatal(r)
		}
		for i, want := range []string{"missing_agent", "probe_failed", "unsupported", "ownership_conflict", "ownership_conflict", "ownership_conflict"} {
			if got := r.Agents[i].Components[0].Reason; got != want {
				t.Errorf("%s reason %s, want %s", r.Agents[i].Agent, got, want)
			}
		}
	}
}

func TestReconcilePreservesPartialAgentFacts(t *testing.T) {
	r := reconcileReceipt{Agents: []reconcileAgent{{Agent: "claude", Components: []reconcileComponent{
		{"hooks", "updated", "updated", "restart_required", nil, ""}, {"adapter", "attention", "ownership_conflict", "unknown", nil, ""},
	}}}}
	r.summarize()
	if r.Overall != "attention" || !r.RequiresAction || r.Agents[0].Status != "partial" || r.Agents[0].Components[0].Status != "updated" {
		t.Fatal(r)
	}
}

func TestReplacedCLIReconcile(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	path := filepath.Join(t.TempDir(), "custom cli")
	const target = "v1.2.3"
	capabilities := fmt.Sprintf(`{"v":1,"version":"v1.2.3","hooks_reconcile_agents":1,"hooks_reconcile_path":%q}`, path)
	r := reconcile(context.Background(), s, path, false)
	r.CLIVersion = target
	r.Agents = []reconcileAgent{r.Agents[0], r.Agents[3]}
	receipt, _ := json.Marshal(r)
	r.Agents[0].Components[0] = reconcileComponent{"hooks", "attention", "ownership_conflict", "unknown", nil, ""}
	r.summarize()
	partial, _ := json.Marshal(r)
	for _, tc := range []struct {
		name, banner, caps, receipt string
		exit                        int
		verified                    bool
		state                       string
	}{
		{"old", target, `{"v":1,"version":"v1.2.3"}`, "", 0, true, "unsupported"},
		{"different-version", "v1.0.0", capabilities, "", 0, false, "unconfirmed"},
		{"different-capability-path", target, strings.Replace(capabilities, path, "/other", 1), string(receipt), 0, true, "unconfirmed"},
		{"old-unscoped", target, strings.Replace(capabilities, `"hooks_reconcile_agents":1`, `"hooks_reconcile":1,"hooks_reconcile_all":1`, 1), string(receipt), 0, true, "unsupported"},
		{"wrong-scope", target, capabilities, strings.Replace(string(receipt), `"pi"`, `"omp"`, 1), 0, true, "unconfirmed"},
		{"complete", target, capabilities, string(receipt), 0, true, "complete"},
		{"partial", target, capabilities, string(partial), 2, true, "attention"},
		{"broken-output", target, capabilities, "{", 2, true, "unconfirmed"},
		{"wrong-path", target, capabilities, strings.Replace(string(receipt), path, "/other", 1), 0, true, "unconfirmed"},
		{"bad-exit", target, capabilities, string(receipt), 1, true, "unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in\nversion) echo 'mobterm-cli %s commit %s/%s';;\n'capabilities --json') echo %s;;\n'hooks reconcile --agents codex,pi --json') echo %s; exit %d;;\n*) exit 1;;\nesac\n", tc.banner, platformOS, platformArch, shellQuote(tc.caps), shellQuote(tc.receipt), tc.exit)
			writeLayoutFile(t, path, []byte(source), 0700)
			result := upgradeSelectedIntegrations(context.Background(), path, target, []string{"codex", "pi"})
			if !result.Upgraded || result.Verified != tc.verified || result.IntegrationState != tc.state {
				t.Fatal(result)
			}
			if tc.state == "attention" && (result.Receipt == nil || result.Receipt.Agents[0].Components[0].Reason != "ownership_conflict") {
				t.Fatal("partial receipt lost")
			}
		})
	}
}

func TestMaintenanceProjectionAndUpgradeValidation(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	f := newNativeMigrationFixture(t, "pi")
	f.record.Revision--
	f.saveRecord(t)
	if err := f.s.writeJSON(uninstallFence, map[string]string{}); err != nil {
		t.Fatal(err)
	}
	before := f.snapshot(t)
	row := f.run(false)
	if row.Status != "attention" || row.Reason != "write_failed" || row.Activation != "unknown" || row.Diagnostic == nil || row.Diagnostic.Code != "maintenance_in_progress" {
		t.Fatal(row)
	}
	assertNativeFilesUntouched(t, before)
	// The outer admission gate cannot report component facts.
	t.Setenv("MOBTERM_CONFIG_DIR", f.s.Dir)
	var out, stderr bytes.Buffer
	if code := run([]string{"hooks", "reconcile", "--json"}, nil, &out, &stderr); code != 1 || !strings.Contains(out.String(), "uninstall_in_progress") || strings.Contains(out.String(), "components") {
		t.Fatalf("unexpected admission outcome: %d %s", code, out.String())
	}

	const path = "/installed/bin/mobterm-cli"
	r := reconcile(context.Background(), s, path, false)
	r.Agents[3].Components[0] = row
	r.summarize()
	wire, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	modify := func(from, to string) []byte {
		t.Helper()
		if !bytes.Contains(wire, []byte(from)) {
			t.Fatalf("missing test field %q", from)
		}
		return bytes.Replace(wire, []byte(from), []byte(to), 1)
	}
	detail, _ := json.Marshal(row.Diagnostic)
	for _, tc := range []struct {
		name          string
		wire          []byte
		exit          int
		valid, detail bool
	}{
		{"current producer", wire, 2, true, true},
		{"historical maintenance reason", modify(`"reason":"write_failed"`, `"reason":"maintenance_in_progress"`), 2, true, true},
		{"legacy without detail", modify(`,"diagnostic":`+string(detail), ""), 2, true, false},
		{"unknown code", modify(`"code":"maintenance_in_progress"`, `"code":"future"`), 2, true, false},
		{"unknown version", modify(`"diagnostic":{"v":1`, `"diagnostic":{"v":2`), 2, true, false},
		{"untrusted action", modify(`"action":"retry_after_maintenance"`, `"action":"other"`), 2, true, false},
		{"wrong optional type", modify(string(detail), "true"), 2, true, false},
		{"wrong core combination", modify(`"reason":"write_failed"`, `"reason":"current"`), 2, false, false},
		{"wrong optional combination", modify(`"reason":"write_failed"`, `"reason":"disabled"`), 2, true, false},
		{"unknown core", modify(`"reason":"write_failed"`, `"reason":"future"`), 2, false, false},
		{"wrong summary", modify(`"agent":"pi","status":"attention"`, `"agent":"pi","status":"partial"`), 2, false, false},
		{"wrong activation", modify(`"reason":"write_failed","activation":"unknown"`, `"reason":"write_failed","activation":"restart_required"`), 2, false, false},
		{"missing action", modify(`,"requires_action":true`, ""), 2, false, false},
		{"null action", modify(`"requires_action":true`, `"requires_action":null`), 2, false, false},
		{"wrong action summary", modify(`"requires_action":true`, `"requires_action":false`), 2, false, false},
		{"duplicate core", modify(`"requires_action":true`, `"requires_action":false,"requires_action":true`), 2, false, false},
		{"wrong exit", wire, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var receipt reconcileReceipt
			valid := decodeUpgradeReceipt(tc.wire, &receipt) && receipt.validUpgrade(path, version, tc.exit)
			if valid != tc.valid {
				t.Fatalf("valid=%v, want %v", valid, tc.valid)
			}
			if valid && (receipt.Agents[3].Components[0].Diagnostic != nil) != tc.detail {
				t.Fatal("unexpected diagnostic", receipt.Agents[3].Components[0])
			}
		})
	}
}

func TestOwnedConfigFileDiagnostics(t *testing.T) {
	for _, tc := range []struct{ change, code, subject string }{
		{"mode", "", ""}, {"link", "", ""},
		{"too large", "config_too_large", "agent_config"}, {"bad record", "record_invalid", "ownership_record"},
		{"bad format", "config_parse_failed", "agent_config"}, {"new config root", "config_root_changed", "agent_config"},
	} {
		t.Run(tc.change, func(t *testing.T) {
			s, path, exe := codexLayoutEnvironment(t)
			if err := changeClassicHooks(context.Background(), s, "codex", "install", path, exe, true); err != nil {
				t.Fatal(err)
			}
			switch tc.change {
			case "mode":
				if err := os.Chmod(path, 0666); err != nil {
					t.Fatal(err)
				}
			case "link":
				if err := os.Rename(path, path+".original"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".original", path); err != nil {
					t.Fatal(err)
				}
			case "too large":
				writeLayoutFile(t, path, bytes.Repeat([]byte("x"), 2*1024*1024+1), 0600)
			case "bad record":
				writeLayoutFile(t, filepath.Join(s.Dir, "hooks-codex.json"), []byte(`{"private":"DO_NOT_PRINT"}broken`), 0600)
			case "bad format":
				writeLayoutFile(t, path, []byte("DO_NOT_PRINT=\n"), 0600)
			case "new config root":
				t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "missing"))
			}
			for _, check := range []bool{true, false} {
				row := reconcileClassic(context.Background(), s, "codex", exe, classicProbe("codex"), check)
				if tc.code == "" {
					if row.Status != "current" || row.Diagnostic != nil {
						t.Fatalf("correct config reported %+v", row)
					}
					continue
				}
				if row.Diagnostic == nil || row.Diagnostic.Code != tc.code || row.Diagnostic.Subject != tc.subject {
					t.Fatalf("%+v %+v", row, row.Diagnostic)
				}
				wire, _ := json.Marshal(row)
				if bytes.Contains(wire, []byte("DO_NOT_PRINT")) || bytes.Contains(wire, []byte(path)) {
					t.Fatal("diagnostic disclosed configuration")
				}
			}
		})
	}
}
