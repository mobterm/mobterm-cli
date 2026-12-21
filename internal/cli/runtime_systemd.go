package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Non-login SSH channels and the daemon's restricted environment may lack
// XDG_RUNTIME_DIR even while a lingering user manager is running. Supply
// only the account's private runtime directory to the manager client.
func userManagerRuntimeDir(cmd *exec.Cmd, dir string) {
	if os.Geteuid() != 0 && os.Getenv("XDG_RUNTIME_DIR") == "" && doctorDirectory(dir) == nil {
		cmd.Env = append(cmd.Environ(), "XDG_RUNTIME_DIR="+dir)
	}
}

func systemdUserLinger(ctx context.Context) (bool, error) {
	probe, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := runtimeManagerCommand(probe, "/usr/bin/loginctl", "show-user", strconv.Itoa(os.Geteuid()), "--property=Linger", "--value")
	out := &limitBuffer{limit: 32}
	cmd.Stdout = out
	if err := cmd.Run(); err == nil {
		switch strings.TrimSpace(out.String()) {
		case "yes":
			return true, nil
		case "no":
			return false, nil
		}
	}
	return false, errors.New("linger_unconfirmed")
}

// UnitPath is an array. A whitespace-split systemctl response would mistake
// a directory containing a space for multiple search roots.
func systemdUnitPaths(ctx context.Context) []string {
	probe, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	cmd := runtimeManagerCommand(probe, "/usr/bin/busctl", "--user", "--json=short", "get-property",
		"org.freedesktop.systemd1", "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager", "UnitPath")
	out := &limitBuffer{limit: 64 << 10}
	cmd.Stdout = out
	var reply struct {
		Type string   `json:"type"`
		Data []string `json:"data"`
	}
	if cmd.Run() != nil || json.Unmarshal(out.Bytes(), &reply) != nil || reply.Type != "as" {
		return nil
	}
	return reply.Data
}

func volatileUnitPath(path string) bool {
	for _, dir := range []string{"/run", "/var/run", os.Getenv("XDG_RUNTIME_DIR")} {
		if filepath.IsAbs(dir) && strings.HasPrefix(path, filepath.Clean(dir)+"/") {
			return true
		}
	}
	return false
}

// Compare complete paths. A different SSH shell may see a different
// XDG_CONFIG_HOME than the login manager. Prefer the operator's explicit
// selection, then the default or the manager's persistent control/regular
// directory pair within HOME. Ignore unrelated and system-wide search roots.
func systemdConfigHome(home, config string, paths []string) (string, error) {
	config = filepath.Clean(config)
	xdgDir := filepath.Join(config, "systemd", "user")
	if len(paths) == 0 || slices.Contains(paths, xdgDir) && !volatileUnitPath(xdgDir) {
		return config, nil
	}
	if slices.Contains(paths, filepath.Join(home, ".config", "systemd", "user")) {
		return filepath.Join(home, ".config"), nil
	}
	for _, path := range paths {
		root, found := strings.CutSuffix(path, "/systemd/user.control")
		if !found || !safeUninstallPath(root) || volatileUnitPath(path) || !slices.Contains(paths, filepath.Join(root, "systemd", "user")) {
			continue
		}
		if rel, err := filepath.Rel(home, root); err == nil && filepath.IsLocal(rel) && rel != "." && nativeRealParents(path) == nil {
			return root, nil
		}
	}
	if slices.Contains(paths, xdgDir) {
		return config, nil
	}
	return "", errors.New("runtime_supervision_unavailable")
}

// An enabled user unit plus linger already provides boot startup. Leave
// administrator registrations, explicit choices and recovery fences alone.
func (manager runtimeUserManager) preferBootService(ctx context.Context, r runtimeRecord) bool {
	if (r.PolicySource != "" && r.PolicySource != "install") || r.SystemInstallPending ||
		r.ManualStop || r.Retirement != nil || r.RetiredService != "" || r.Recovery.CooldownUntil != 0 ||
		legacyDisabledSupervision(r) || r.Definition != nil && r.Definition.System {
		return false
	}
	if linger, err := manager.linger(); err != nil || !linger || manager.backend() != "systemd" {
		return false
	}
	paths := manager.unitPaths()
	if len(paths) == 0 {
		return false
	}
	if r.ServiceToken != "" {
		existing := serviceDefinition(r, r.ServiceToken)
		if existing == nil || volatileUnitPath(existing.Path) || volatileUnitPath(existing.enableLink()) {
			return false
		}
		unitDir := filepath.Dir(existing.Path)
		if existing.ConfigHome != "" {
			unitDir = filepath.Join(existing.ConfigHome, "systemd", "user")
		}
		if !slices.Contains(paths, unitDir) {
			return false
		}
		enabled, err := serviceEnabled(ctx, existing)
		return err == nil && enabled
	}
	d, err := manager.userDefinition(r.ServiceToken)
	if err != nil || volatileUnitPath(d.Path) {
		return false
	}
	link, err := runtimeServiceSlot(runtimeEnableLink(d.Path))
	return err == nil && !volatileUnitPath(link) && prepareRuntimeDirectories(d.Path) == nil
}
