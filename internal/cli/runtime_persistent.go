package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type runtimeServiceDefinition struct {
	System     bool   `json:"system,omitempty"`
	ConfigHome string `json:"config_home,omitempty"`
	Token      string `json:"token"`
	Path       string `json:"path"`
	Hash       string `json:"sha256"`
	EnablePath string `json:"enable_path,omitempty"`
}

func legacyDisabledSupervision(r runtimeRecord) bool {
	if r.Generation == 0 || r.LastOperation == "" || r.SupervisionRevision != "" {
		return false
	}
	g := r.Generation - 1
	q := runtimeRequest{V: 1, APIURL: r.APIURL, InstallationID: r.Installation, RuntimeID: r.ID, OperationID: r.LastOperation, Generation: &g}
	raw, _ := json.Marshal(q)
	return digest("disable-supervision\n"+string(raw)) == r.LastDigest
}

// Resolve directory aliases without ever following the file slot itself.
// Re-derive the route from HOME/XDG on every verification so a changed
// symlink never grants authority to edit or delete a different service.
func runtimeServiceSlot(path string) (string, error) {
	if nativeRealParents(path) == nil {
		return path, nil
	}
	parent, err := userConfigTarget(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	physical := filepath.Join(parent, filepath.Base(path))
	if err = nativeRealParents(physical); err != nil {
		return "", err
	}
	return physical, nil
}

func (d runtimeServiceDefinition) userPath() (string, error) {
	if platformOS == "freebsd" {
		return "", errors.New("runtime_supervision_unavailable")
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return "", errors.New("runtime_service_path_invalid")
	}
	label := runtimeServiceLabel(d.Token)
	if platformOS == "darwin" {
		return runtimeServiceSlot(filepath.Join(home, "Library", "LaunchAgents", label+".plist"))
	}
	config := d.ConfigHome
	if config == "" {
		// Older records derived the unit path from the caller's environment.
		config, err = os.UserConfigDir()
		// The standard path is independently derivable when a later SSH
		// shell supplies a different XDG_CONFIG_HOME. Never guess a previous
		// custom destination or follow a retargeted alias.
		standard := filepath.Join(home, ".config", "systemd", "user", label+".service")
		if d.Path != "" && d.Path == standard {
			return runtimeServiceSlot(standard)
		}
	}
	if err != nil || !filepath.IsAbs(config) || d.ConfigHome != "" && !safeUninstallPath(config) {
		return "", errors.New("runtime_service_path_invalid")
	}
	return runtimeServiceSlot(filepath.Join(config, "systemd", "user", label+".service"))
}

// The selected route is recorded with the definition so verification at
// boot, upgrade and removal never needs a running bus or a new path lookup.
func (manager runtimeUserManager) userDefinition(token string) (runtimeServiceDefinition, error) {
	d := runtimeServiceDefinition{Token: token}
	if platformOS == "linux" {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return d, errors.New("runtime_service_path_invalid")
		}
		config := manager.configHome
		if config == "" {
			config, err = os.UserConfigDir()
		}
		if err != nil || !filepath.IsAbs(config) {
			return d, errors.New("runtime_service_path_invalid")
		}
		d.ConfigHome, err = systemdConfigHome(home, config, manager.unitPaths())
		if err != nil {
			return d, err
		}
	}
	path, err := d.userPath()
	d.Path = path
	return d, err
}

// Quote one unit-file word, including systemd's specifier and argument expansion.
// The saved environment contains only the same restricted keys as the daemon.
func unitWord(word string, command bool) (string, error) {
	if strings.IndexFunc(word, func(c rune) bool { return c < 32 || c == 127 }) >= 0 {
		return "", errors.New("runtime_service_path_invalid")
	}
	word = strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "%", "%%").Replace(word)
	if command {
		word = strings.ReplaceAll(word, "$", "$$")
	}
	return "\"" + word + "\"", nil
}

func serviceUnit(s Store, key string, r runtimeRecord) ([]byte, error) {
	return serviceBytes(s, key, r, systemdUnit)
}

func systemdUnit(key string, r runtimeRecord, env []string, legacy bool) ([]byte, error) {
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\nDescription=%s\nStartLimitIntervalSec=60s\nStartLimitBurst=5\n", runtimeServiceLabel(r.ServiceToken))
	if r.PolicySource == "administrator" && !legacy {
		// Wait for scheduled remote mounts without pulling in extra mounts
		// or blocking local readiness on a reachable relay.
		b.WriteString("After=remote-fs.target network.target\n")
	}
	b.WriteString("[Service]\nType=notify\nWatchdogSec=30s\nTimeoutStopSec=3s\nKillMode=process\nRestart=on-failure\nRestartSec=5s\nOOMPolicy=continue\nStandardOutput=null\nStandardError=null\n")
	if r.PolicySource == "administrator" {
		fmt.Fprintf(&b, "User=%d\n", os.Geteuid())
	}
	for _, v := range env {
		word, err := unitWord(v, false)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&b, "Environment=%s\n", word)
	}
	bin, err := unitWord(r.Executable, true)
	if err != nil {
		return nil, err
	}
	target := "default.target"
	if r.PolicySource == "administrator" {
		target = "multi-user.target"
	}
	fmt.Fprintf(&b, "ExecStart=%s daemon supervised %s %s\n[Install]\nWantedBy=%s\n", bin, key, r.ServiceToken, target)
	return []byte(b.String()), nil
}

func runtimeEnableLink(path string) string {
	return filepath.Join(filepath.Dir(path), "default.target.wants", filepath.Base(path))
}

func (d *runtimeServiceDefinition) enableLink() string {
	if d.EnablePath != "" {
		return d.EnablePath
	}
	return runtimeEnableLink(d.Path)
}

func verifyEnableLink(d *runtimeServiceDefinition) (bool, error) {
	path := d.Path
	link, err := runtimeServiceSlot(runtimeEnableLink(path))
	if err != nil || link != d.enableLink() {
		return false, errors.New("runtime_service_definition_changed")
	}
	target, err := os.Readlink(link)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	if err != nil || target != path {
		return false, errors.New("runtime_service_definition_changed")
	}
	return true, nil
}

func prepareRuntimeDirectory(path string) error {
	// Service directories belong to the user's service manager, not the
	// private runtime store. A group write bit does not prevent registration.
	if err := nativeRealParents(path); err != nil {
		return err
	}
	if err := ensureDir(filepath.Dir(path), false); err != nil {
		return err
	}
	return unix.Access(filepath.Dir(path), unix.W_OK|unix.X_OK)
}

func prepareRuntimeDirectories(path string) error {
	if err := prepareRuntimeDirectory(path); err != nil {
		return err
	}
	if platformOS == "linux" {
		link, err := runtimeServiceSlot(runtimeEnableLink(path))
		if err != nil {
			return err
		}
		return prepareRuntimeDirectory(link)
	}
	return nil
}

// A reachable manager alone does not guarantee that a private login service can
// be registered. Decide before persisting a token, stopping a running fallback
// or publishing a unit. Never launch a second process after a manager timeout.
func (manager runtimeUserManager) canRegister() bool {
	if manager.backend() == "unavailable" {
		return false
	}
	d, err := manager.userDefinition("")
	return err == nil && prepareRuntimeDirectories(d.Path) == nil
}

// Publish the private ownership record first. A crash may leave an absent
// definition, which stop can retire, but never an unsourced login service.
func (manager runtimeUserManager) installRuntimeDefinition(ctx context.Context, s Store, key string, r *runtimeRecord) error {
	d, err := manager.userDefinition(r.ServiceToken)
	if err != nil {
		return err
	}
	path := d.Path
	if err := prepareRuntimeDirectories(path); err != nil {
		return errors.New("runtime_supervision_unavailable")
	}
	var data []byte
	if platformOS == "darwin" {
		data, err = servicePlist(s, key, *r)
	} else {
		data, err = serviceUnit(s, key, *r)
	}
	if err != nil {
		return err
	}
	d.Hash = digest(string(data))
	if _, e := os.Lstat(path); !errors.Is(e, os.ErrNotExist) {
		return errors.New("runtime_service_definition_conflict")
	}
	if platformOS == "linux" {
		link, e := runtimeServiceSlot(runtimeEnableLink(path))
		if e != nil {
			return e
		}
		if link != runtimeEnableLink(path) {
			d.EnablePath = link
		}
		if _, e := os.Lstat(link); !errors.Is(e, os.ErrNotExist) {
			return errors.New("runtime_service_definition_conflict")
		}
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	current, err := readRuntimeRecord(s, key)
	if err == nil {
		if current.ServiceToken != r.ServiceToken || current.ManualStop || current.Definition != nil || current.Generation != r.Generation {
			err = errors.New("runtime_intent_changed")
		} else {
			current.Definition = &d
			err = saveRuntimeRecord(s, key, current)
		}
	}
	unlock()
	if err != nil {
		return err
	}
	*r = current
	// The manager watches this directory. Publish the complete file atomically
	// into an empty slot so an existing user definition can never be replaced.
	if current, e := d.userPath(); e != nil || current != path || nativeRealParents(path) != nil {
		return errors.New("runtime_service_definition_changed")
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".mobterm-service-*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return err
	}
	if err = errors.Join(os.Link(f.Name(), path), os.Remove(f.Name())); err != nil {
		return err
	}
	if _, err = verifyRuntimeDefinition(&d); err != nil {
		return err
	}
	if platformOS == "linux" {
		link, err := runtimeServiceSlot(runtimeEnableLink(path))
		if err != nil || link != d.enableLink() {
			return errors.New("runtime_service_definition_changed")
		}
		target := "../" + filepath.Base(path)
		if d.EnablePath != "" {
			target = path
		}
		return os.Symlink(target, link)
	}
	return nil
}

// A code path may receive an old transient token during migration or upgrade.
func serviceDefinition(r runtimeRecord, token string) *runtimeServiceDefinition {
	if r.Definition != nil && r.Definition.Token == token {
		return r.Definition
	}
	return nil
}

func verifyRuntimeDefinition(d *runtimeServiceDefinition) (string, error) {
	if !filepath.IsAbs(d.Path) || !opaqueID.MatchString(d.Token) || !bodyHashPattern.MatchString(d.Hash) {
		return "", errors.New("runtime_service_definition_changed")
	}
	expected, err := d.userPath()
	if d.System {
		expected = runtimeSystemPath(d.Token)
		if d.Path != expected {
			return "", errors.New("runtime_service_definition_changed")
		}
	} else if err != nil || d.Path != expected || nativeRealParents(d.Path) != nil {
		return "", errors.New("runtime_service_definition_changed")
	}
	entry, err := os.Lstat(d.Path)
	if err != nil {
		return "", err
	}
	if !entry.Mode().IsRegular() {
		return "", errors.New("runtime_service_definition_changed")
	}
	// Derive the owner, permissions, stamp and digest from one open file even
	// when the containing directory is shared.
	f, err := os.OpenFile(d.Path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	i, err := f.Stat()
	if err != nil || !os.SameFile(entry, i) || !i.Mode().IsRegular() || i.Size() > 64<<10 {
		return "", errors.New("runtime_service_definition_changed")
	}
	st := i.Sys().(*syscall.Stat_t)
	if d.System {
		if i.Mode().Perm()&0022 != 0 || st.Uid != 0 || platformOS == "freebsd" && i.Mode().Perm()&0001 == 0 {
			return "", errors.New("runtime_service_definition_changed")
		}
	} else if st.Uid != uint32(os.Geteuid()) || i.Mode().Perm()&0077 != 0 {
		return "", errors.New("runtime_service_definition_changed")
	}
	b, err := io.ReadAll(io.LimitReader(f, i.Size()+1))
	if err != nil || int64(len(b)) != i.Size() || st.Nlink != 1 || digest(string(b)) != d.Hash {
		return "", errors.New("runtime_service_definition_changed")
	}
	visible, statErr := os.Lstat(d.Path)
	if statErr != nil || !os.SameFile(i, visible) {
		return "", errors.New("runtime_service_definition_changed")
	}
	return fmt.Sprintf("%d:%d:%d:%d", st.Dev, st.Ino, i.Size(), i.ModTime().UnixNano()), nil
}

func serviceEnabled(ctx context.Context, d *runtimeServiceDefinition) (bool, error) {
	if _, err := verifyRuntimeDefinition(d); err != nil {
		return false, err
	}
	if platformOS == "freebsd" {
		return rcServiceEnabled(ctx, d)
	}
	if platformOS == "linux" {
		if d.System {
			c, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			out, err := runtimeManagerCommand(c, "/usr/bin/systemctl", "--system", "is-enabled", runtimeServiceLabel(d.Token)+".service").Output()
			switch strings.TrimSpace(string(out)) {
			case "enabled":
				return err == nil, err
			case "disabled", "masked":
				return false, nil
			default:
				return false, errors.New("runtime_service_unverified")
			}
		}
		return verifyEnableLink(d)
	}
	c, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	domain := sessionDomain()
	if d.System {
		domain = "system"
	}
	cmd := runtimeManagerCommand(c, "/bin/launchctl", "print-disabled", domain)
	out := &limitBuffer{limit: 64 << 10}
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		return false, err
	}
	label := "\"" + runtimeServiceLabel(d.Token) + "\""
	for _, line := range strings.Split(string(out.Bytes()), "\n") {
		name, state, ok := strings.Cut(strings.TrimSpace(line), " => ")
		if ok && name == label {
			switch state {
			case "disabled", "true":
				return false, nil
			case "enabled", "false":
				return true, nil
			default:
				return false, errors.New("runtime_service_unverified")
			}
		}
	}
	return true, nil
}

func setRuntimeServiceLevel(ctx context.Context, s Store, key string, r runtimeRecord, status *runtimeStatus) {
	status.ServiceLevel = "manual"
	if r.ServiceToken == "" {
		if r.PolicySource == "install" && !r.ManualStop && r.SupervisionRevision == "" {
			status.ServiceReason = "manager_unavailable"
		}
		return
	}
	if d := serviceDefinition(r, r.ServiceToken); d != nil {
		enabled, err := serviceEnabled(ctx, d)
		if err != nil {
			status.ServiceReason = "runtime_service_unverified"
			if d.System && errors.Is(err, os.ErrNotExist) {
				status.ServiceReason = "administrator_registration_required"
			}
			return
		}
		if !enabled {
			status.ServiceReason = "service_disabled"
			return
		}
		if d.System {
			if svc, e := inspectRuntimeService(ctx, s, key, r.ServiceToken); e == nil && svc.exists && (platformOS != "freebsd" || status.State == "running") {
				status.ServiceLevel = "boot"
			} else {
				status.ServiceReason = "administrator_registration_required"
			}
			return
		}
		status.ServiceLevel = "login"
		if platformOS == "linux" {
			if volatileUnitPath(d.Path) || volatileUnitPath(d.enableLink()) {
				status.ServiceLevel, status.ServiceReason = "session", "volatile_service_path"
				return
			}
			if linger, err := systemdUserLinger(ctx); err == nil && linger {
				status.ServiceLevel = "boot"
			} else if err != nil {
				status.ServiceReason = "linger_unconfirmed"
			} else {
				status.ServiceReason = "linger_disabled"
			}
		}
	} else if state, err := inspectRuntimeService(ctx, s, key, r.ServiceToken); err == nil && state.exists {
		status.ServiceLevel = "session"
	}
}

// Explicit installation can promote the detached fallback after the user
// manager becomes available, or resume a failed first launch. A manager that
// already owns the job keeps its crash budget and sole recovery responsibility.
func shouldAdoptInstalledService(ctx context.Context, s Store, key string, r runtimeRecord, status runtimeStatus, live bool) (bool, error) {
	if r.Retirement != nil || r.ManualStop || r.Recovery.CooldownUntil != 0 || status.ServiceReason == "service_disabled" {
		return false, nil
	}
	if r.PolicySource == "" {
		return true, nil
	}
	if r.PolicySource != "install" {
		return false, nil
	}
	if r.ServiceToken == "" {
		return !live || r.SupervisionRevision == "" && status.SupervisionBackend != "unavailable", nil
	}
	if live {
		return false, nil
	}
	if d := serviceDefinition(r, r.ServiceToken); d != nil {
		if _, err := verifyRuntimeDefinition(d); err != nil {
			return false, errors.New("runtime_service_definition_changed")
		}
	}
	st, err := inspectRuntimeService(ctx, s, key, r.ServiceToken)
	if err != nil {
		return false, err
	}
	if st.exists {
		return false, errors.New("runtime_start_unconfirmed")
	}
	if status.SupervisionBackend == "unavailable" {
		return false, errors.New("runtime_supervision_unavailable")
	}
	return true, nil
}

// Run the new binary after publishing its verified installation provenance.
// An explicit local upgrade adopts this configuration's known origins only.
func adoptUpgradedScopes(ctx context.Context, s Store, bin string) error {
	dir := filepath.Join(s.Dir, "runtime-v1")
	names, err := doctorRecordNames(ctx, dir, 160, func(n string) bool {
		return strings.HasSuffix(n, ".json") && bodyHashPattern.MatchString(strings.TrimSuffix(n, ".json"))
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var origins []string
	for _, n := range names {
		r, err := readRuntimeRecord(s, strings.TrimSuffix(n, ".json"))
		if err != nil {
			return err
		}
		if r.Executable == "" || sameInstalledPath(r.Executable, bin) {
			origins = append(origins, r.APIURL)
		}
	}
	if len(names) == 0 {
		origins = []string{"https://api.mobterm.app"}
	}
	for _, origin := range origins {
		if raw, code := installedCLI(ctx, bin, "daemon", "adopt-install", "--origin", origin, "--json"); code != 0 {
			var failure struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(raw, &failure) == nil && failure.Error == errSystemInstallPermission.Error() {
				return errors.New(systemInstallPermissionHint)
			}
			return errors.New("runtime_adoption_unconfirmed")
		}
	}
	return nil
}
