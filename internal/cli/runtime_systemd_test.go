package cli

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Exercise the user-manager environment without contacting a real manager.
func TestRuntimeSystemdSSHSession(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires unprivileged account")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	manager := exec.Command("/usr/bin/systemctl", "--user", "show")
	userManagerRuntimeDir(manager, dir)
	if !slices.Contains(manager.Environ(), "XDG_RUNTIME_DIR="+dir) || os.Getenv("XDG_RUNTIME_DIR") != "" {
		t.Fatal("missing command-local manager environment")
	}
	for _, env := range runtimeEnvironment(Store{Dir: dir}) {
		if strings.HasPrefix(env, "XDG_RUNTIME_DIR=") {
			t.Fatal("runtime dir escaped into daemon environment")
		}
	}
	t.Setenv("XDG_RUNTIME_DIR", "/preserve")
	custom := exec.Command("/usr/bin/systemctl")
	userManagerRuntimeDir(custom, dir)
	if !slices.Contains(custom.Environ(), "XDG_RUNTIME_DIR=/preserve") {
		t.Fatal("overrode original directory")
	}
	t.Setenv("XDG_RUNTIME_DIR", "")
	if err := os.Chmod(dir, 0775); err != nil {
		t.Fatal(err)
	}
	shared := exec.Command("/usr/bin/systemctl")
	userManagerRuntimeDir(shared, dir)
	if shared.Env != nil {
		t.Fatal("selected a shared runtime directory")
	}
}

func TestRuntimeSystemdSearchPaths(t *testing.T) {
	home := filepath.Join(t.TempDir(), "test user")
	const xdg = "/srv/user config"
	persistent := home + "/.config/systemd/user"
	const custom = xdg + "/systemd/user"
	manager := home + "/systemd config/systemd/user"
	outside := home + "/../other"
	const session = "/run/user/1001"
	t.Setenv("XDG_RUNTIME_DIR", "/custom/session")
	for _, check := range []struct {
		config string
		dirs   []string
		want   string
	}{
		{xdg, nil, xdg},
		{home + "/.config", []string{persistent}, home + "/.config"},
		{xdg, []string{persistent, custom}, xdg},
		{xdg, []string{persistent}, home + "/.config"},
		{xdg, []string{"/etc/systemd/user", "/other/systemd/user"}, ""},
		{xdg, []string{custom + ".control"}, ""},
		{xdg, []string{manager, manager + ".control"}, home + "/systemd config"},
		{xdg, []string{manager}, ""},
		{xdg, []string{"/other/systemd/user.control", "/other/systemd/user"}, ""},
		{xdg, []string{outside + "/systemd/user.control", filepath.Join(outside, "systemd", "user")}, ""},
		{session, []string{session + "/systemd/user", persistent}, home + "/.config"},
		{session, []string{session + "/systemd/user"}, session},
	} {
		got, err := systemdConfigHome(home, check.config, check.dirs)
		if (err != nil) != (check.want == "") || got != check.want {
			t.Fatalf("paths %v selected %q err=%v", check.dirs, got, err)
		}
	}
	for path, want := range map[string]bool{
		"/run/user/1001/systemd/user/service": true,
		"/var/run/service":                    true,
		"/custom/session/unit":                true,
		"/custom/session-local/unit":          false,
		"/runner/home/service":                false,
		custom:                                false,
	} {
		if volatileUnitPath(path) != want {
			t.Fatal(path)
		}
	}
}

func TestRuntimeSystemdUserBootSelection(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	paths := []string{filepath.Join(home, ".config/systemd/user")}
	manager := fixtureUserManager("systemd", paths, true)
	for _, r := range []runtimeRecord{
		{ManualStop: true}, {SystemInstallPending: true}, {Retirement: &runtimeRetirement{}},
		{Recovery: runtimeRecovery{CooldownUntil: 1}}, {PolicySource: "administrator"},
		{PolicySource: "explicit"}, {PolicySource: "disabled"}, {RetiredService: newRuntimeUUID()},
		{Definition: &runtimeServiceDefinition{System: true}}, {ServiceToken: newRuntimeUUID()},
	} {
		if manager.preferBootService(t.Context(), r) {
			t.Fatal("overrode a saved policy or unverified service")
		}
	}
	unknown := manager
	unknown.linger = func() (bool, error) { return false, errors.New("unavailable") }
	for _, unavailable := range []runtimeUserManager{
		unknown,
		fixtureUserManager("systemd", paths, false),
		fixtureUserManager("unavailable", paths, true),
		fixtureUserManager("systemd", nil, true),
	} {
		if unavailable.preferBootService(t.Context(), runtimeRecord{}) {
			t.Fatal("selected user service without boot evidence")
		}
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Fatal("created directories during unsuccessful checks")
	}
	if platformOS != "freebsd" && !manager.preferBootService(t.Context(), runtimeRecord{}) {
		t.Fatal("system registration preferred when boot already available")
	}
}

func TestRuntimeSystemdPersistedRoute(t *testing.T) {
	if platformOS != "linux" {
		t.Skip("requires Linux configuration path semantics")
	}
	for _, root := range []string{".config", "manager config", "external"} {
		t.Run(root, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "shell config"))
			s, _, key, r := supervisedFixture(t)
			r.PolicySource = "install"
			if err := saveRuntimeRecord(s, key, r); err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(home, root)
			if root == "external" {
				config = t.TempDir()
				t.Setenv("XDG_CONFIG_HOME", config)
			}
			unitDir := filepath.Join(config, "systemd/user")
			paths := []string{unitDir + ".control", unitDir}
			manager := fixtureUserManager("systemd", paths, true)
			if err := manager.installRuntimeDefinition(t.Context(), s, key, &r); err != nil {
				t.Fatal(err)
			}
			if r.Definition.ConfigHome != config || filepath.Dir(r.Definition.Path) != unitDir || !manager.preferBootService(t.Context(), r) {
				t.Fatal("missed persistent user service")
			}
			if _, err := os.Stat(filepath.Join(home, "shell config")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("created unused definition directory")
			}
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "other config"))
			saved, err := readRuntimeRecord(s, key)
			if err != nil || saved.Definition == nil || !manager.preferBootService(t.Context(), saved) {
				t.Fatal("different SSH environment lost existing service", err)
			}
			if _, err := verifiedRuntimeServiceFiles(s, key, saved, r.ServiceToken); err != nil {
				t.Fatal("failed offline ownership check", err)
			}
			if root == "external" && manager.canRegister() {
				t.Fatal("manager search paths alone authorized a directory outside HOME")
			}
			manager.configHome = saved.Definition.ConfigHome
			next, err := manager.userDefinition(newRuntimeUUID())
			if err != nil || filepath.Dir(next.Path) != unitDir || !manager.canRegister() {
				t.Fatal("could not reuse the verified service location", err)
			}
			if root == ".config" {
				legacy := *saved.Definition
				legacy.ConfigHome = ""
				if _, err := verifyRuntimeDefinition(&legacy); err != nil {
					t.Fatal("lost legacy default route", err)
				}
			}
			if err := os.Remove(r.Definition.enableLink()); err != nil {
				t.Fatal(err)
			}
			if manager.preferBootService(t.Context(), r) {
				t.Fatal("disabled service classified as enabled")
			}
		})
	}
}

func TestRuntimeSystemdMountOrderAndLegacyReplay(t *testing.T) {
	t.Setenv("PI_PACKAGE_DIR", "")
	s, _, key, r := supervisedFixture(t)
	r.PolicySource = "administrator"
	unit, err := serviceUnit(s, key, r)
	const order = "After=remote-fs.target network.target\n"
	if err != nil || !strings.Contains(string(unit), order+"[Service]\n") {
		t.Fatal("missing mount or network ordering", err)
	}
	for _, want := range []string{string(unit), strings.Replace(string(unit), order, "", 1)} {
		r.Definition = &runtimeServiceDefinition{System: true, Hash: digest(want)}
		got, err := serviceUnit(s, key, r)
		if err != nil || string(got) != want {
			t.Fatal("changed a stored administrator plan", err)
		}
	}
	r.PolicySource = "install"
	got, err := serviceUnit(s, key, r)
	if err != nil || strings.Contains(string(got), order) || !strings.Contains(string(got), "WantedBy=default.target") {
		t.Fatal("system dependencies on user unit", err)
	}
}
