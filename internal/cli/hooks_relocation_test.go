package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestHooksSearchOnlyAncestorAndNoopWithoutWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires unprivileged process")
	}
	discoveryEnvironment(t)
	parent := t.TempDir()
	root := filepath.Join(parent, "claude")
	t.Setenv("CLAUDE_CONFIG_DIR", root)
	if err := os.Mkdir(root, 0300); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(parent, 0111); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(parent, 0700)
	defer os.Chmod(root, 0700)
	runHookCommand(t, "claude", "install")
	path := filepath.Join(root, "settings.json")
	if err := os.Remove(path + ".mobterm-lock"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0500); err != nil {
		t.Fatal(err)
	}
	runHookCommand(t, "claude", "install")
	if _, err := os.Stat(path + ".mobterm-lock"); !os.IsNotExist(err) {
		t.Fatal("unexpected lock", err)
	}
}

func relocateHooks(t *testing.T, s Store, agent, action, want string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := changeHooks(t.Context(), s, agent, action, "", exe, false); err != nil {
		t.Fatal(err)
	}
	if got := hookHealth(s, nil)[agent]; got.ConfigurationState != want {
		t.Fatal(got)
	}
}

func TestHooksExplicitRelocation(t *testing.T) {
	for agent, key := range map[string]string{"codex": "CODEX_HOME", "claude": "CLAUDE_CONFIG_DIR", "opencode": "OPENCODE_CONFIG_DIR", "pi": "PI_CODING_AGENT_DIR"} {
		for _, action := range []string{"install", "uninstall"} {
			t.Run(agent+"/"+action, func(t *testing.T) {
				s, _ := discoveryEnvironment(t)
				relocateHooks(t, s, agent, "install", "complete")
				old := os.Getenv(key)
				newRoot := old + "-moved"
				if err := os.Rename(old, newRoot); err != nil {
					t.Fatal(err)
				}
				t.Setenv(key, newRoot)
				if got := hookHealth(s, nil)[agent]; got.ConfigurationState != "partial" {
					t.Fatal(got)
				}
				if action == "install" {
					relocateHooks(t, s, agent, action, "complete")
				}
				relocateHooks(t, s, agent, "uninstall", "not_configured")
				if _, err := os.Stat(old); !os.IsNotExist(err) {
					t.Fatal("recreated old root", err)
				}
			})
		}
	}
}

func TestHooksUpdateMovedExecutable(t *testing.T) {
	for _, name := range []string{"codex-json", "codex-toml", "claude"} {
		t.Run(name, func(t *testing.T) {
			s, _ := discoveryEnvironment(t)
			agent := "codex"
			if name == "claude" {
				agent = "claude"
			}
			path, _ := configPath(agent)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			original := "notify = ['/bin/echo', 'keep'] # user\n"
			if name == "codex-toml" {
				original += userCodexTOML
			}
			if name == "claude" {
				original = `{"theme":"keep"}`
			}
			writeLayoutFile(t, path, []byte(original), 0600)
			old := filepath.Join(t.TempDir(), "old cli", "mobterm-cli")
			if err := changeHooks(t.Context(), s, agent, "install", "", old, false); err != nil {
				t.Fatal(err)
			}
			if got := hookHealth(s, nil)[agent]; got.ConfigurationState != "partial" {
				t.Fatal(got)
			}
			relocateHooks(t, s, agent, "install", "complete")
			current, err := os.ReadFile(path)
			if err != nil || bytes.Contains(current, []byte(old)) {
				t.Fatal("old path remains", err)
			}
			runHookCommand(t, agent, "uninstall")
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Contains(after, []byte("keep")) || agent == "codex" && string(after) != original {
				t.Fatal("user settings changed", err, string(after))
			}
		})
	}
}

func TestHooksPiNoopWithoutWrite(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	relocateHooks(t, s, "pi", "install", "complete")
	path, err := nativeConfigPath("pi")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path + ".mobterm-lock"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	relocateHooks(t, s, "pi", "install", "complete")
	if _, err := os.Stat(path + ".mobterm-lock"); !os.IsNotExist(err) {
		t.Fatal("unexpected lock", err)
	}
}
