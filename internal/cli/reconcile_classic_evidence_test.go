package cli

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/mobterm/mobterm-cli/internal/doctor"
)

func TestClaudeStatusAndCheckUseSameSettingsAndInstallation(t *testing.T) {
	for _, tc := range []struct{ name, setting, state, code string }{
		{"disabled", "true", "partial", "user_disabled"},
		{"wrong type", `"false"`, "unknown", "enablement_unconfirmed"},
		{"other installation", "false", "conflict", "cli_path_changed"},
		{"enabled", "false", "complete", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := discoveryEnvironment(t)
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			if tc.code == "cli_path_changed" {
				exe = filepath.Join(t.TempDir(), "mobterm-cli")
				writeLayoutFile(t, exe, []byte("#!/bin/sh\nexit 0\n"), 0700)
			}
			path, err := configPath("claude")
			if err != nil {
				t.Fatal(err)
			}
			if err = changeClassicHooks(t.Context(), s, "claude", "install", path, exe, false, nil); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			edited := bytes.Replace(data, []byte("{"), []byte(`{"disableAllHooks":`+tc.setting+","), 1)
			writeLayoutFile(t, path, edited, 0600)
			storeBefore, configBefore := providerSnapshot(t, s.Dir), providerSnapshot(t, filepath.Dir(path))
			var stdout, stderr bytes.Buffer
			var status struct {
				Hooks  map[string]bool
				Health map[string]agentHealth
			}
			if run([]string{"status", "--agents-json"}, nil, &stdout, &stderr) != 0 || json.Unmarshal(stdout.Bytes(), &status) != nil {
				t.Fatal(stdout.String(), stderr.String())
			}
			h := status.Health["claude"]
			if !status.Hooks["claude"] || h.State != tc.state || h.ConfigurationState != tc.state || h.Loaded != "unknown" {
				t.Fatal(h, status.Hooks)
			}
			exit := 0
			if tc.code != "" {
				exit = 2
				if len(h.Issues) != 1 || h.Issues[0].Code != tc.code {
					t.Fatal(h.Issues)
				}
			}
			row := runReconcileTest(t, true, exit).Agents[1].Components[0]
			if tc.code == "" {
				if row.Status != "current" || row.Diagnostic != nil {
					t.Fatal(row)
				}
			} else if row.Status != "attention" || row.Diagnostic == nil || row.Diagnostic.Code != tc.code {
				t.Fatal(row, row.Diagnostic)
			}
			if !maps.Equal(storeBefore, providerSnapshot(t, s.Dir)) || !maps.Equal(configBefore, providerSnapshot(t, filepath.Dir(path))) {
				t.Fatal("read-only evidence changed configuration or ownership")
			}
		})
	}
}

func TestClassicPlanChecksExistingLocksBeforeOfferingRepair(t *testing.T) {
	for _, tc := range []struct{ name, subject, code string }{
		{"no locks", "", ""},
		{"store mode", "installation", "unsafe_permissions"},
		{"config mode", "agent_config", "unsafe_permissions"},
		{"store symlink", "installation", "unsafe_file_type"},
		{"config symlink", "agent_config", "unsafe_file_type"},
		{"config owner", "agent_config", "unsafe_owner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.code == "unsafe_owner" && os.Geteuid() != 0 {
				t.Skip("different-UID fixture requires root")
			}
			s, path, exe := codexLayoutEnvironment(t)
			config, r, err := editCodex([]byte("model='keep'\n"), "install", path, exe, HookRecord{})
			if err != nil || s.writeJSON("hooks-codex.json", r) != nil {
				t.Fatal("setup notify-only record", err)
			}
			writeLayoutFile(t, path, config, 0600)
			lock := path + ".mobterm-lock"
			if tc.subject == "installation" {
				lock = filepath.Join(s.Dir, ".lock")
			}
			switch tc.code {
			case "unsafe_permissions":
				writeLayoutFile(t, lock, nil, 0600)
				if err := os.Chmod(lock, 0644); err != nil {
					t.Fatal(err)
				}
			case "unsafe_file_type":
				if err := os.Symlink(path, lock); err != nil {
					t.Fatal(err)
				}
			case "unsafe_owner":
				writeLayoutFile(t, lock, nil, 0600)
				if err := os.Chown(lock, 65534, -1); err != nil {
					t.Fatal(err)
				}
			}
			beforeStore, beforeConfig := providerSnapshot(t, s.Dir), providerSnapshot(t, filepath.Dir(path))
			exit := 2
			if tc.code == "" {
				exit = 0
			}
			check := runReconcileTest(t, true, exit).Agents[0].Components[0]
			var stdout, stderr bytes.Buffer
			var report doctor.Report
			if run([]string{"doctor", "--scope", "agent", "--agent", "codex", "--json"}, nil, &stdout, &stderr) != 2 || json.Unmarshal(stdout.Bytes(), &report) != nil {
				t.Fatal(stdout.String(), stderr.String())
			}
			finding := providerFinding(t, report, "agent.integration", "codex.hooks")
			if !maps.Equal(beforeStore, providerSnapshot(t, s.Dir)) || !maps.Equal(beforeConfig, providerSnapshot(t, filepath.Dir(path))) {
				t.Fatal("check or Doctor wrote an integration file")
			}
			result := runReconcileTest(t, false, exit).Agents[0].Components[0]
			if tc.code == "" {
				if check.Status != "available" || len(report.Actions) != 1 || result.Status != "updated" {
					t.Fatal(check, report.Actions, result)
				}
				return
			}
			if len(report.Actions) != 0 || finding.Reason != "ownership_conflict" || finding.Details["diagnostic_code"] != tc.code || finding.Details["diagnostic_subject"] != tc.subject {
				t.Fatal(finding, report.Actions)
			}
			for _, row := range []reconcileComponent{check, result} {
				if row.Reason != "ownership_conflict" || row.Diagnostic == nil || row.Diagnostic.Code != tc.code || row.Diagnostic.Subject != tc.subject {
					t.Fatal(row, row.Diagnostic)
				}
			}
			if !maps.Equal(beforeStore, providerSnapshot(t, s.Dir)) || !maps.Equal(beforeConfig, providerSnapshot(t, filepath.Dir(path))) {
				t.Fatal("reconcile changed state after refusing the lock")
			}
		})
	}
}
