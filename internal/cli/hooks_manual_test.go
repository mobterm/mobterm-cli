package cli

import (
	"bytes"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Exercise the command paths used by SSH management with an isolated HOME,
// agent binaries and CLI store. Discovery must never repair files itself.
func runHookCommand(t *testing.T, agent, action string) {
	t.Helper()
	var out, diag bytes.Buffer
	var receipt struct{ OK bool }
	if code := run([]string{"hooks", action, "--agent", agent, "--json"}, nil, &out, &diag); code != 0 || json.Unmarshal(out.Bytes(), &receipt) != nil || !receipt.OK {
		t.Fatalf("%s %s failed: %d %s %s", agent, action, code, &diag, &out)
	}
}

func requireDiskHealth(t *testing.T, s Store, agent, state string, installed bool) {
	t.Helper()
	before := providerSnapshot(t, s.Dir)
	var out, diag bytes.Buffer
	var response struct {
		Health map[string]agentHealth
		Hooks  map[string]bool
	}
	if code := run([]string{"status", "--agents-json"}, nil, &out, &diag); code != 0 || json.Unmarshal(out.Bytes(), &response) != nil {
		t.Fatalf("status failed: %d %s", code, &diag)
	}
	got := response.Health[agent]
	if got.ConfigurationState != state || got.RecoveryAction != "" || response.Hooks[agent] != installed {
		t.Fatalf("%s: want %s, hooks=%v, got %+v, hooks=%v", agent, state, installed, got, response.Hooks[agent])
	}
	if !maps.Equal(before, providerSnapshot(t, s.Dir)) {
		t.Fatal("status changed the CLI store")
	}
}

func TestHooksAfterManualCodexRemoval(t *testing.T) {
	for _, mode := range []string{"files", "replacement", "wrapper_only", "json_only", "json_group", "toml_group"} {
		t.Run(mode, func(t *testing.T) {
			s, path, exe := codexLayoutEnvironment(t)
			jsonPath := filepath.Join(filepath.Dir(path), "hooks.json")
			current := []byte("notify = ['/bin/echo','old']\nmodel='keep'\n")
			if mode == "toml_group" {
				current = append(current, userCodexTOML...)
			}
			writeLayoutFile(t, path, current, 0600)
			runHookCommand(t, "codex", "install")
			data, _ := os.ReadFile(path)
			wantState, installed := "partial", true
			switch mode {
			case "files":
				if os.Remove(path) != nil || os.Remove(jsonPath) != nil {
					t.Fatal("could not remove fixture")
				}
				wantState, installed = "not_configured", false
			case "replacement", "wrapper_only":
				current = []byte("notify = ['/bin/echo','new'] # keep my notifier\nmodel='after'\n")
				writeLayoutFile(t, path, current, 0600)
				installed = false
				if mode == "replacement" {
					writeLayoutFile(t, jsonPath, []byte(userCodexJSON), 0600)
					wantState = "not_configured"
				}
			case "json_only":
				if err := os.Remove(jsonPath); err != nil {
					t.Fatal(err)
				}
			case "json_group":
				hooksData, _ := os.ReadFile(jsonPath)
				root, hooks, err := parseCodexJSON(hooksData)
				if err != nil {
					t.Fatal(err)
				}
				hooks["Interrupt"] = []json.RawMessage{json.RawMessage(`{"hooks":[{"type":"command","command":"other"}]}`)}
				writeLayoutFile(t, jsonPath, encodeCodexJSON(root, hooks), 0600)
			case "toml_group":
				writeLayoutFile(t, path, bytes.Replace(data, []byte(codexNativeGroup(exe, "SessionStart")), nil, 1), 0600)
			}
			files := providerSnapshot(t, filepath.Dir(path))
			requireDiskHealth(t, s, "codex", wantState, installed)
			want := "unmanaged"
			if wantState == "partial" {
				want = "disabled"
			}
			for _, check := range []bool{true, false} {
				if got := reconcileClassic(t.Context(), s, "codex", exe, classicProbe("codex"), check); got.Reason != want {
					t.Fatal("unexpected automatic maintenance", got)
				}
			}
			if !maps.Equal(files, providerSnapshot(t, filepath.Dir(path))) {
				t.Fatal("discovery wrote agent files")
			}
			runHookCommand(t, "codex", "install")
			requireDiskHealth(t, s, "codex", "complete", true)
			var r HookRecord
			if err := s.readJSON("hooks-codex.json", &r); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "files":
				if len(r.Chain) > 0 || r.Original != "" {
					t.Fatal("resurrected a previous notifier after a fresh installation")
				}
			case "replacement", "wrapper_only":
				if !slices.Equal(r.Chain, []string{"/bin/echo", "new"}) {
					t.Fatal("did not chain current notifier")
				}
			}
			runHookCommand(t, "codex", "uninstall")
			got, _ := os.ReadFile(path)
			jsonData, _ := os.ReadFile(jsonPath)
			if mode == "replacement" && !equalHookJSON(jsonData, []byte(userCodexJSON)) ||
				mode == "json_group" && !bytes.Contains(jsonData, []byte(`"other"`)) ||
				mode == "toml_group" && !bytes.Contains(got, []byte(userCodexTOML)) ||
				(mode == "replacement" || mode == "wrapper_only") && !bytes.Equal(got, current) ||
				bytes.Contains(got, []byte("observe --source codex")) || bytes.Contains(jsonData, []byte("observe --source codex")) {
				t.Fatal("uninstall lost a user edit or left managed commands")
			}
		})
	}
}

func TestHooksAfterManualRemoval(t *testing.T) {
	for _, agent := range []string{"codex", "claude", "pi", "opencode"} {
		for _, action := range []string{"install", "uninstall"} {
			t.Run(agent+"/"+action, func(t *testing.T) {
				s, _ := discoveryEnvironment(t)
				runHookCommand(t, agent, "install")
				var paths []string
				if agent == "claude" || agent == "codex" {
					path, _ := configPath(agent)
					paths = append(paths, path)
					if agent == "codex" {
						paths = append(paths, filepath.Join(filepath.Dir(path), "hooks.json"))
					}
				}
				if agent != "codex" {
					var r nativeHookRecord
					if err := s.readJSON(nativeRecordName(agent), &r); err != nil {
						t.Fatal(err)
					}
					paths = slices.AppendSeq(paths, maps.Keys(r.Files))
					if agent == "opencode" {
						paths = append(paths, r.Path)
					}
				}
				for _, p := range paths {
					if err := os.Remove(p); err != nil {
						t.Fatal(err)
					}
				}
				requireDiskHealth(t, s, agent, "not_configured", false)
				if action == "install" {
					r := runReconcileTest(t, true, 0)
					if r.RequiresAction {
						t.Fatal("stale records requested maintenance")
					}
					exe, _ := os.Executable()
					for _, a := range r.Agents {
						if a.Agent != agent {
							continue
						}
						for _, row := range a.Components {
							check := doctorComponent{agent, row.Component}.inspect(t.Context(), s, exe, classicProbe(agent), false)
							if row.Reason != "unmanaged" || check.Reason != "unmanaged" || len(check.Actions) != 0 {
								t.Fatal("retired component reports a repair", row, check)
							}
						}
					}
				}
				runHookCommand(t, agent, action)
				if action == "install" {
					requireDiskHealth(t, s, agent, "complete", true)
					return
				}
				for _, p := range append(paths, filepath.Join(s.Dir, "hooks-"+agent+".json"), filepath.Join(s.Dir, nativeRecordName(agent))) {
					if _, err := os.Stat(p); !os.IsNotExist(err) {
						t.Fatalf("unexpected file after uninstall: %s", filepath.Base(p))
					}
				}
			})
		}
	}
}

func TestHooksAfterManualClaudeReplacement(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	path, _ := configPath("claude")
	runHookCommand(t, "claude", "install")
	current := []byte(`{"theme":"keep","hooks":{"Notification":[{"matcher":"^(permission_prompt|elicitation_dialog|idle_prompt)$","hooks":[{"type":"command","command":"other"}]}]}}`)
	writeLayoutFile(t, path, current, 0600)
	requireDiskHealth(t, s, "claude", "partial", false) // reply Mod remains
	runHookCommand(t, "claude", "install")
	requireDiskHealth(t, s, "claude", "complete", true)
	runHookCommand(t, "claude", "uninstall")
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(current, got) {
		t.Fatal("lost third-party hooks", err)
	}
}

func TestCodexRepairKeepsNativeState(t *testing.T) {
	s, path, exe := codexLayoutEnvironment(t)
	jsonPath := filepath.Join(filepath.Dir(path), "hooks.json")
	if err := changeHooks(t.Context(), s, "codex", "install", "", exe, false); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	state := "\n[hooks.state.\"" + jsonPath + ":pre_tool_use:0:0\"]\nenabled=false\ntrusted_hash='preserve'\n"
	data = append(data, state...)
	writeLayoutFile(t, path, data, 0600)
	if err := os.Remove(jsonPath); err != nil {
		t.Fatal(err)
	}
	if err := changeHooks(t.Context(), s, "codex", "install", "", exe, false); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(after, data) || inspectHook(s, "codex").NativeTrust != "disabled_by_configuration" {
		t.Fatal("repair changed native trust or enabled a disabled command")
	}
}

func TestDiscoveryUsesParsedNotifier(t *testing.T) {
	s, path, exe := codexLayoutEnvironment(t)
	if err := changeHooks(t.Context(), s, "codex", "install", path, exe, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The root key is equivalent even though the raw template no longer matches.
	writeLayoutFile(t, path, bytes.Replace(data, []byte("notify = ["), []byte("'notify' = ["), 1), 0600)
	requireDiskHealth(t, s, "codex", "complete", true)
	// A literal copy of the previous template is just data.
	note := append([]byte("note = '''\n"), data...)
	note = append(note, "'''\n"...)
	writeLayoutFile(t, path, note, 0600)
	requireDiskHealth(t, s, "codex", "partial", false)
	claude, _ := configPath("claude")
	if err := changeHooks(t.Context(), s, "claude", "install", claude, exe, false); err != nil {
		t.Fatal(err)
	}
	settings, err := os.ReadFile(claude)
	if err != nil {
		t.Fatal(err)
	}
	writeLayoutFile(t, claude, bytes.ReplaceAll(settings, []byte("notify --source claude"), []byte(`not\u0069fy --source claude`)), 0600)
	requireDiskHealth(t, s, "claude", "complete", true)
}
