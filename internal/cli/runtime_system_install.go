package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The installer runs as the target account. Never execute the user-writable
// CLI as root or accept a unit, destination or command from the caller.
var (
	errSystemInstallRoot        = errors.New("runtime_system_install_as_user")
	errSystemInstallPermission  = errors.New("runtime_system_install_permission")
	errSystemManagerUnavailable = errors.New("runtime_system_manager_unavailable")
	errSystemEnableFailed       = errors.New("runtime_system_enable_unconfirmed")
	errAdoptUserService         = errors.New("select user service before system registration")
)

const systemInstallPermissionHint = "Linux system service registration requires administrator privileges (sudo -n). Run sudo -v in this terminal, then retry mobterm-cli daemon adopt-install with the same --origin and --json, or ask an administrator."

func systemInstallDiagnostic(w io.Writer, err error) {
	switch err {
	case errSystemInstallRoot:
		fmt.Fprintln(w, "Run the installer as the non-root account that will run MobTerm. Only system service registration uses sudo.")
	case errSystemInstallPermission:
		fmt.Fprintln(w, systemInstallPermissionHint)
	case errSystemManagerUnavailable:
		fmt.Fprintln(w, "Cannot contact the system-wide systemd manager. Check systemctl --system status before retrying.")
	case errSystemEnableFailed:
		fmt.Fprintln(w, "System service activation could not be verified. Check sudo permissions, daemon status and systemctl --system status before retrying.")
	}
}

// Publish from a private root-owned temporary file. ln -T fails for every
// existing destination, including a symlink. Unit bytes are data on stdin.
// The fixed script uses no account-controlled command search path.
const publishSystemUnit = `set -eu
umask 077
tmp=$(/usr/bin/mktemp /etc/systemd/system/.mobterm-unit.XXXXXXXX)
trap '/usr/bin/rm -f -- "$tmp"' EXIT
/usr/bin/cat > "$tmp"
/usr/bin/chmod 0644 "$tmp"
/usr/bin/ln -T -- "$tmp" "$1"
`

type systemInstallCommand func(context.Context, string, string, ...string) error

func runSystemInstallCommand(ctx context.Context, input, path string, args ...string) error {
	cmd := runtimeManagerCommand(ctx, path, args...)
	cmd.Dir = "/"
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
	return cmd.Run()
}

func checkSystemInstall(ctx context.Context, run systemInstallCommand) error {
	if run(ctx, "", "/usr/bin/systemctl", "--system", "show", "--property=Version") != nil {
		return errSystemManagerUnavailable
	}
	// Check credentials before draining any previous user service. Never
	// read a password from the installation stream or the SSH channel.
	if run(ctx, "", "/usr/bin/sudo", "-n", "-v") != nil {
		return errSystemInstallPermission
	}
	return nil
}

// Keep the commands checked by sudo -l identical to those used to install.
// A valid sudo timestamp by itself does not authorize any particular command.
func systemInstallCommands(path string) (publish, reload, enable []string) {
	return []string{"/bin/sh", "-c", publishSystemUnit, "mobterm-install", path},
		[]string{"/usr/bin/systemctl", "--system", "daemon-reload"},
		[]string{"/usr/bin/systemctl", "--system", "enable", "--now", filepath.Base(path)}
}

func authorizeSystemInstall(ctx context.Context, run systemInstallCommand, token string) error {
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := checkSystemInstall(probe, run); err != nil {
		return err
	}
	publish, reload, enable := systemInstallCommands(linuxSystemUnitPath(token))
	for _, command := range [][]string{publish, reload, enable} {
		if run(probe, "", "/usr/bin/sudo", append([]string{"-n", "-l", "--"}, command...)...) != nil {
			return errSystemInstallPermission
		}
	}
	return nil
}

func enableSystemUnit(ctx context.Context, run systemInstallCommand, d runtimeServiceDefinition) error {
	if !d.System || !opaqueID.MatchString(d.Token) || d.Path != linuxSystemUnitPath(d.Token) {
		return errors.New("runtime_service_definition_changed")
	}
	_, reload, enable := systemInstallCommands(d.Path)
	if run(ctx, "", "/usr/bin/sudo", append([]string{"-n", "--"}, reload...)...) != nil ||
		run(ctx, "", "/usr/bin/sudo", append([]string{"-n", "--"}, enable...)...) != nil {
		return errSystemEnableFailed
	}
	return nil
}

// The caller holds the executable registry and scope control locks. The
// original admission uses the pre-published registration, as for user units.
func adoptSystemRuntime(ctx context.Context, s Store, key string, r runtimeRecord, bin string, run systemInstallCommand) (runtimeStatus, error) {
	var empty runtimeStatus
	live, err := observeRuntime(s, key, r)
	if err != nil {
		return empty, err
	}
	status := func() runtimeStatus {
		result := runtimeProjection(ctx, s, key, r, live, false)
		setRuntimeServiceLevel(ctx, s, key, r, &result)
		result.SupervisionBackend = "systemd"
		return result
	}
	if r.ManualStop || r.Retirement != nil || r.RetiredService != "" || r.Recovery.CooldownUntil != 0 ||
		r.PolicySource == "disabled" || r.PolicySource == "explicit" || legacyDisabledSupervision(r) {
		return status(), nil
	}
	if d := r.Definition; d != nil && !r.SystemInstallPending {
		if d.System {
			existing := status()
			if existing.ServiceLevel != "boot" && existing.ServiceReason != "service_disabled" {
				return empty, errSystemEnableFailed
			}
			return existing, nil
		}
		enabled, e := serviceEnabled(ctx, d)
		if e != nil {
			return empty, e
		}
		if !enabled {
			return status(), nil
		}
	}
	token := r.ServiceToken
	if !r.SystemInstallPending {
		token = newRuntimeUUID()
		// No system intent or command has been submitted yet. Once a plan
		// exists, even a permission error can follow a successful publication.
		if err = authorizeSystemInstall(ctx, run, token); err != nil {
			if ctx.Err() != nil {
				return empty, ctx.Err()
			}
			if r.PolicySource == "administrator" {
				return empty, err
			}
			return empty, errAdoptUserService
		}
		// Validate the unit inputs before changing an existing process.
		candidate := runtimeRecord{PolicySource: "administrator", Executable: bin, ServiceToken: token}
		if unit, e := serviceUnit(s, key, candidate); e != nil || len(unit) > 64<<10 {
			return empty, errors.New("runtime_service_path_invalid")
		}
		if err = stopRuntimeForMaintenance(ctx, s, key, r); err != nil {
			return empty, err
		}
		if r, err = readRuntimeRecord(s, key); err != nil {
			return empty, err
		}
		live = nil
		r.SystemInstallPending = true
	} else if err = checkSystemInstall(ctx, run); err != nil {
		return empty, err
	}
	planned, err := prepareSystemRuntime(ctx, s, key, r, bin, token)
	if err != nil {
		return empty, err
	}
	plan := planned.SystemService
	if r, err = readRuntimeRecord(s, key); err != nil {
		return empty, err
	}
	d := r.Definition
	if d == nil || !d.System || r.PolicySource != "administrator" || r.Executable != bin ||
		r.ServiceToken != token || d.Path != plan.Path || d.Path != linuxSystemUnitPath(token) || d.Hash != plan.Hash || !r.SystemInstallPending ||
		plan.UID == 0 || plan.UID != os.Geteuid() || !strings.Contains(plan.Definition, "\nUser="+strconv.Itoa(plan.UID)+"\n") {
		return empty, errors.New("runtime_intent_changed")
	}
	if _, err = os.Lstat(plan.Path); errors.Is(err, os.ErrNotExist) {
		publish, _, _ := systemInstallCommands(plan.Path)
		if run(ctx, plan.Definition, "/usr/bin/sudo", append([]string{"-n", "--"}, publish...)...) != nil {
			return empty, errSystemInstallPermission
		}
	}
	if _, err = verifyRuntimeDefinition(d); err != nil {
		return empty, err
	}
	if live == nil {
		if r.Recovery.StartedAt != 0 {
			return empty, errSystemEnableFailed
		}
		if err = rememberRuntimeBinary(s, bin); err != nil {
			return empty, err
		}
		if err = sessionRegistration(s, key, r, r.ServiceToken, 0, "", d.Hash); err != nil {
			return empty, err
		}
		if err = enableSystemUnit(ctx, run, *d); err != nil {
			return empty, err
		}
		if live, err = waitForRuntimeService(ctx, s, key, &r); err != nil {
			return empty, errSystemEnableFailed
		}
	}
	result := status()
	manager, err := inspectRuntimeService(ctx, s, key, r.ServiceToken)
	if result.ServiceLevel != "boot" || result.State != "running" || err != nil || !manager.exists || manager.pid != live.PID {
		return empty, errSystemEnableFailed
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return empty, err
	}
	defer unlock()
	current, err := readRuntimeRecord(s, key)
	if err != nil || current.ServiceToken != r.ServiceToken || current.Epoch != live.Epoch || current.ManualStop {
		return empty, errors.New("runtime_intent_changed")
	}
	current.SystemInstallPending = false
	return result, saveRuntimeRecord(s, key, current)
}
