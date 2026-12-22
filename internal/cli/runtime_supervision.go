package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// A successful exit tells both managers to leave a stale or exhausted service
// stopped. An explicit start creates a fresh service token after cooldown.
var errServiceInactive = errors.New("runtime_service_inactive")
var errServiceAdmissionPending = errors.New("runtime_service_admission_pending")

// An absent record or a binding to another owner retires the entry. An unreadable store
// gives no such proof; keep admission closed while its owner retries.
func serviceRecordError(err error) error {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errRuntimeOwnerChanged) {
		return errServiceInactive
	}
	return errServiceAdmissionPending
}

type runtimeRecovery struct {
	StartedAt      int64 `json:"started_at,omitempty"`
	Count          int   `json:"count,omitempty"`
	LastRecoveryAt int64 `json:"last_recovery_at,omitempty"`
	CooldownUntil  int64 `json:"cooldown_until,omitempty"`
	CleanExit      bool  `json:"clean_exit,omitempty"`
}

func validRuntimeSupervision(r runtimeRecord) bool {
	if d := r.DisabledSystem; d != nil {
		if platformOS != "linux" || !d.System || d.Path != linuxSystemUnitPath(d.Token) || !opaqueID.MatchString(d.Token) ||
			!bodyHashPattern.MatchString(d.Hash) || r.PolicySource != "disabled" || r.Definition != nil ||
			r.SupervisionRevision != "" || r.ServiceToken != "" || r.RetiredService != "" || r.SystemInstallPending {
			return false
		}
	}
	if r.PolicySource != "" && r.PolicySource != "install" && r.PolicySource != "explicit" && r.PolicySource != "disabled" && r.PolicySource != "administrator" {
		return false
	}
	if d := r.Definition; d != nil && (d.Token == "" || d.Token != r.ServiceToken && d.Token != r.RetiredService || !bodyHashPattern.MatchString(d.Hash)) {
		return false
	}
	for _, id := range []string{r.SupervisionRevision, r.ServiceToken, r.RetiredService} {
		if id != "" && !opaqueID.MatchString(id) {
			return false
		}
	}
	return (r.ServiceToken == "" || r.SupervisionRevision != "") && r.Recovery.Count >= 0 && r.Recovery.Count <= 3
}

// A replacement token is only registered after its predecessor is retired.
// A stop during that handoff must keep the old cleanup target and discard
// the unlaunched replacement before contacting the session manager.
func (r *runtimeRecord) fenceService() {
	r.SystemInstallPending = false
	if r.RetiredService == "" {
		r.RetiredService = r.ServiceToken
	}
	r.ServiceToken = ""
}

// Count consecutive short-lived incarnations on disk. A full minute of
// continuous operation resets the count; merely creating a new PID cannot.
func (r *runtimeRecovery) accept(now int64) bool {
	if r.CooldownUntil != 0 {
		return false
	}
	if r.CleanExit {
		r.Count, r.CleanExit = 0, false
	} else if r.StartedAt != 0 {
		if now-r.StartedAt >= 60 {
			r.Count = 0
		}
		if r.Count >= 3 {
			r.CooldownUntil = now + 300
			return false
		}
		r.Count++
		r.LastRecoveryAt = now
	}
	r.StartedAt = now
	return true
}

// A manager can shut the worker down on logout or reboot. Keep StartedAt
// intact because the next admission must still take the recovery locks.
// If the store is busy, exit within the manager deadline and conservatively
// charge a recovery. Never overwrite a later stop, grant or installation.
func recordRuntimeShutdown(s Store, key, token, epoch string) {
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	unlock, err := s.lock(ctx)
	if err != nil {
		return
	}
	defer unlock()
	r, err := readRuntimeRecord(s, key)
	if err != nil || r.ServiceToken != token || r.Epoch != epoch || r.ManualStop || r.Recovery.CooldownUntil != 0 || checkUninstallFence(s) != nil {
		return
	}
	r.Recovery.CleanExit = true
	_ = saveRuntimeRecord(s, key, r)
}

type runtimeSessionRegistration struct {
	runtimeRegistration
	PID            int    `json:"pid,omitempty"`
	Birth          string `json:"birth,omitempty"`
	DefinitionHash string `json:"definition_hash,omitempty"`
}

func sessionRegistration(s Store, key string, r runtimeRecord, token string, pid int, birth, definitionHash string) error {
	dir, err := runtimeRegistryPath(r.Executable)
	if err != nil || doctorDirectory(dir) != nil || !opaqueID.MatchString(token) {
		return errors.New("runtime_service_unverified")
	}
	if pid != 0 {
		var prior runtimeSessionRegistration
		if err := doctorReadJSON(filepath.Join(dir, "session-"+token), 8192, &prior); err != nil || prior.Dir != s.Dir || prior.Key != key || prior.ID != r.ID {
			return errors.New("runtime_service_unverified")
		}
		definitionHash = prior.DefinitionHash
	}
	b, err := json.Marshal(runtimeSessionRegistration{runtimeRegistration{s.Dir, key, r.ID}, pid, birth, definitionHash})
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, "session-"+token), b, 0600)
}

func admitSupervisedRuntime(ctx context.Context, s Store, key, token string) (runtimeRecord, error) {
	var r runtimeRecord
	// The service owns the lifetime lock. Management holds registry/control
	// across launch and readiness, so this entry only takes the leaf store lock.
	c, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	unlock, err := s.lock(c)
	if err != nil {
		return r, errServiceAdmissionPending
	}
	defer unlock()
	r, err = readRuntimeRecord(s, key)
	if err != nil {
		return r, serviceRecordError(err)
	}
	id, err := s.existingInstallation()
	if err != nil {
		return r, serviceRecordError(err)
	}
	bin, err := os.Executable()
	if err != nil {
		return r, errServiceAdmissionPending
	}
	if id != r.Installation || bin != r.Executable || r.ManualStop || r.SupervisionRevision == "" || token != r.ServiceToken || r.RetiredService != "" || checkUninstallFence(s) != nil {
		return r, errServiceInactive
	}
	// A coordinated upgrade permits its first launch under the install guard.
	if r.Recovery.StartedAt != 0 && checkRuntimeInstallerGuard(bin) != nil {
		return r, errServiceAdmissionPending
	}
	if d := serviceDefinition(r, token); d != nil {
		if _, err := verifyRuntimeDefinition(d); err != nil {
			return r, errServiceInactive
		}
		dir, err := runtimeRegistryPath(bin)
		if err != nil {
			return r, errServiceAdmissionPending
		}
		if _, err = os.Lstat(filepath.Join(dir, "session-"+token)); errors.Is(err, os.ErrNotExist) {
			// Rebuild volatile registrations from the installed image, durable
			// account record and exact manager definition after a cold start.
			if _, err = verifiedUpgradeImage(bin); err != nil {
				return r, errServiceInactive
			}
			if err = ensureDir(dir, true); err != nil || doctorDirectory(filepath.Dir(dir)) != nil || doctorDirectory(dir) != nil {
				return r, errServiceAdmissionPending
			}
			if err = rememberRuntimeBinary(s, bin); err != nil {
				return r, errServiceAdmissionPending
			}
			if err = sessionRegistration(s, key, r, token, 0, "", d.Hash); err != nil {
				return r, errServiceAdmissionPending
			}
			if err = checkRuntimeInstallerGuard(bin); err != nil {
				return r, errServiceAdmissionPending
			}
		}
	}
	if !r.Recovery.accept(time.Now().Unix()) {
		r.Generation++
		if err = saveRuntimeRecord(s, key, r); err != nil {
			return r, errServiceAdmissionPending
		}
		return r, errServiceInactive
	}
	r.Epoch = newRuntimeUUID()
	r.Generation++
	birth, e := processIdentity(os.Getpid())
	if e != nil || sessionRegistration(s, key, r, token, os.Getpid(), birth, "") != nil || saveRuntimeRecord(s, key, r) != nil {
		return r, errServiceAdmissionPending
	}
	return r, nil
}

// Re-exec before dispatch or network initialization. User service managers
// inherit an account-wide environment including SSH agents and terminal state.
// Only systemd's private notification socket is needed in addition to the same
// minimal environment as a detached runtime.
func runRuntimeService(entry, key, token string) int {
	if !bodyHashPattern.MatchString(key) || !opaqueID.MatchString(token) || os.Geteuid() == 0 {
		return 0
	}
	s, err := defaultStore()
	if err != nil {
		return 0
	}
	env := runtimeEnvironment(s)
	if path := os.Getenv("NOTIFY_SOCKET"); platformOS == "linux" && (strings.HasPrefix(path, "/") || strings.HasPrefix(path, "@")) {
		env = append(env, "NOTIFY_SOCKET="+path)
	}
	if entry == "supervised" {
		binary, e := os.Executable()
		if e != nil {
			return 0
		}
		_ = syscall.Exec(binary, []string{binary, "daemon", "supervised-loop", key, token}, env)
		return 0
	}
	os.Clearenv()
	for _, field := range env {
		name, value, _ := strings.Cut(field, "=")
		if os.Setenv(name, value) != nil {
			return 0
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// A busy store is not a crash or a user stop. Retry within this same
	// manager process, releasing the control and lifetime locks between tries.
	// Each attempt revalidates the service identity before admitting any work.
	for delay := 250 * time.Millisecond; ctx.Err() == nil; delay = min(5*time.Second, delay*2) {
		err := serveRuntimeLoop(ctx, s, key, "", token, nil)
		switch {
		case err == nil || errors.Is(err, errServiceInactive):
			return 0
		case errors.Is(err, errServiceAdmissionPending):
			notifyRuntimeManager("EXTEND_TIMEOUT_USEC=20000000")
			if !sleepRuntime(ctx, delay) {
				return 0
			}
		default:
			return 1
		}
	}
	return 0
}

func sessionDomain() string { return "gui/" + strconv.Itoa(os.Geteuid()) }

func runtimeManagerCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 100 * time.Millisecond
	if platformOS == "linux" && len(args) > 0 && args[0] == "--user" {
		userManagerRuntimeDir(cmd, "/run/user/"+strconv.Itoa(os.Geteuid()))
	}
	if platformOS == "linux" && os.Getenv("NOTIFY_SOCKET") != "" {
		// Only the main daemon sends readiness and watchdog notifications.
		// Manager probes must not notify systemd on the daemon's behalf.
		cmd.Env = slices.DeleteFunc(cmd.Environ(), func(v string) bool { return strings.HasPrefix(v, "NOTIFY_SOCKET=") })
	}
	return cmd
}

// Keep preflight and activation on the same manager and search path. No
// probe survives this one lifecycle operation or changes the process env.
type runtimeUserManager struct {
	backend   func() string
	unitPaths func() []string
	linger    func() (bool, error)
	// A verified replacement can reuse an explicitly selected XDG
	// location even if a later SSH login no longer exports it.
	configHome string
}

func newRuntimeUserManager(ctx context.Context) runtimeUserManager {
	return runtimeUserManager{
		backend: sync.OnceValue(func() string { return runtimeSupervisionBackend(ctx) }),
		unitPaths: sync.OnceValue(func() []string {
			if platformOS == "linux" {
				return systemdUnitPaths(ctx)
			}
			return nil
		}),
		linger: func() (bool, error) { return systemdUserLinger(ctx) },
	}
}

func runtimeSupervisionBackend(ctx context.Context) string {
	c, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancel()
	if os.Geteuid() == 0 {
		return "unavailable"
	}
	switch platformOS {
	case "darwin":
		if runtimeManagerCommand(c, "/bin/launchctl", "print", sessionDomain()).Run() == nil {
			return "launchd"
		}
	case "linux":
		if runtimeManagerCommand(c, "/usr/bin/systemctl", "--user", "show", "--property=Version").Run() == nil {
			return "systemd"
		}
	}
	return "unavailable"
}

func runtimeServiceLabel(token string) string { return "com.mobterm.runtime." + digest(token)[:32] }
func runtimePlist(s Store, key, token string) string {
	return filepath.Join(filepath.Dir(runtimeStateFile(s, key)), key+"."+token+".service.plist")
}

func serviceXMLText(s string) (string, error) {
	for _, c := range s {
		if c < 32 {
			return "", errors.New("runtime_service_path_invalid")
		}
	}
	var b bytes.Buffer
	if err := xml.EscapeText(&b, []byte(s)); err != nil {
		return "", err
	}
	return b.String(), nil
}

func servicePlist(s Store, key string, r runtimeRecord) ([]byte, error) {
	environment := runtimeEnvironment(s)
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Label</key><string>`)
	b.WriteString(runtimeServiceLabel(r.ServiceToken))
	b.WriteString(`</string>`)
	if r.PolicySource == "administrator" {
		name, err := systemServiceUser()
		if err != nil {
			return nil, err
		}
		v, err := serviceXMLText(name)
		if err != nil {
			return nil, err
		}
		b.WriteString("<key>UserName</key><string>" + v + "</string>")
	}
	if r.PolicySource != "" {
		b.WriteString(`<key>RunAtLoad</key><true/>`)
	}
	b.WriteString(`<key>AbandonProcessGroup</key><true/><key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict><key>ThrottleInterval</key><integer>5</integer><key>ProgramArguments</key><array>`)
	for _, arg := range []string{r.Executable, "daemon", "supervised", key, r.ServiceToken} {
		v, err := serviceXMLText(arg)
		if err != nil {
			return nil, err
		}
		b.WriteString("<string>" + v + "</string>")
	}
	b.WriteString(`</array><key>EnvironmentVariables</key><dict>`)
	for _, env := range environment {
		name, value, _ := strings.Cut(env, "=")
		v, err := serviceXMLText(value)
		if err != nil {
			return nil, err
		}
		b.WriteString("<key>" + name + "</key><string>" + v + "</string>")
	}
	b.WriteString("</dict></dict></plist>\n")
	return []byte(b.String()), nil
}

func (manager runtimeUserManager) startDesiredRuntime(ctx context.Context, s Store, key string, r *runtimeRecord) (*runtimeLive, error) {
	if r.ServiceToken == "" {
		return startRuntimeProcess(ctx, s, key, *r)
	}
	definitionHash := ""
	label := runtimeServiceLabel(r.ServiceToken)
	var cmd *exec.Cmd
	backend := manager.backend()
	persistent := r.PolicySource != "" && officialInstallPath(r.Executable) && backend != "unavailable"
	if persistent {
		if err := manager.installRuntimeDefinition(ctx, s, key, r); err != nil {
			return nil, err
		}
		definitionHash = r.Definition.Hash
		if backend == "launchd" {
			cmd = runtimeManagerCommand(ctx, "/bin/launchctl", "bootstrap", sessionDomain(), r.Definition.Path)
		} else {
			if runtimeManagerCommand(ctx, "/usr/bin/systemctl", "--user", "daemon-reload").Run() != nil {
				return nil, errors.New("runtime_service_reload_unconfirmed")
			}
			cmd = runtimeManagerCommand(ctx, "/usr/bin/systemctl", "--user", "--no-block", "start", label+".service")
		}
	} else {
		switch backend {
		case "systemd":
			args := []string{"--user", "--quiet", "--collect", "--no-block", "--unit=" + label, "--description=" + label,
				"--property=Type=notify", "--property=WatchdogSec=30s", "--property=TimeoutStopSec=3s", "--property=KillMode=process",
				"--property=Restart=on-failure", "--property=RestartSec=5s", "--property=OOMPolicy=continue", "--property=StartLimitIntervalSec=60s", "--property=StartLimitBurst=5",
				"--property=StandardOutput=null", "--property=StandardError=null"}
			for _, v := range runtimeEnvironment(s) {
				args = append(args, "--setenv="+v)
			}
			if strings.ContainsAny(r.Executable, "%$\n\r") {
				return nil, errors.New("runtime_service_path_invalid")
			}
			args = append(args, "--", r.Executable, "daemon", "supervised", key, r.ServiceToken)
			cmd = runtimeManagerCommand(ctx, "/usr/bin/systemd-run", args...)
		case "launchd":
			b, err := servicePlist(s, key, *r)
			if err != nil {
				return nil, err
			}
			definitionHash = digest(string(b))
			path := runtimePlist(s, key, r.ServiceToken)
			if err = atomicWrite(path, b, 0600); err != nil {
				return nil, err
			}
			cmd = runtimeManagerCommand(ctx, "/bin/launchctl", "bootstrap", sessionDomain(), path)
		default:
			return nil, errors.New("runtime_supervision_unavailable")
		}
	}
	if err := sessionRegistration(s, key, *r, r.ServiceToken, 0, "", definitionHash); err != nil {
		return nil, err
	}
	if cmd.Run() != nil {
		return nil, errors.New("runtime_service_start_unconfirmed")
	}
	return waitForRuntimeService(ctx, s, key, r)
}

func waitForRuntimeService(ctx context.Context, s Store, key string, r *runtimeRecord) (*runtimeLive, error) {
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		current, e := readRuntimeRecord(s, key)
		if e != nil || current.ManualStop || current.ServiceToken != r.ServiceToken {
			return nil, errors.New("runtime_start_superseded")
		}
		if live, e := observeRuntime(s, key, current); e == nil && live != nil {
			*r = current
			return live, nil
		}
		if !sleepRuntime(wait, 40*time.Millisecond) {
			return nil, errors.New("runtime_start_unconfirmed")
		}
	}
}

func notifyRuntimeManager(message string) {
	if platformOS != "linux" {
		return
	}
	path := os.Getenv("NOTIFY_SOCKET")
	if path == "" || path[0] != '/' && path[0] != '@' {
		return
	}
	conn, err := net.DialTimeout("unixgram", path, 100*time.Millisecond)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	_, _ = conn.Write([]byte(message))
}

type serviceInspection struct {
	exists      bool
	inactive    bool
	pid         int
	processOnly bool
}

// A same-account worker stays in the system unit's cgroup. It can survive
// stopping the main process only under the loaded, unmodified MobTerm policy.
func systemServiceHandoff(fields []string) bool {
	return slices.Contains(fields, "KillMode=process") && slices.Contains(fields, "NeedDaemonReload=no") &&
		slices.Contains(fields, "DropInPaths=") && slices.Contains(fields, "User="+strconv.Itoa(os.Geteuid()))
}

// Check the exact manager handle before retiring it. Absence must be an
// explicit manager answer; loss of the user session or bus is inconclusive.
func inspectRuntimeService(ctx context.Context, s Store, key, token string) (serviceInspection, error) {
	var result serviceInspection
	label := runtimeServiceLabel(token)
	unverified := errors.New("runtime_service_unverified")
	record, e := readRuntimeRecord(s, key)
	if e != nil {
		return result, unverified
	}
	def := serviceDefinition(record, token)
	if platformOS == "freebsd" {
		return inspectRCService(ctx, s, key, record, def)
	}
	if platformOS == "linux" {
		domain := "--user"
		properties := "LoadState,MainPID,Transient,Description,FragmentPath"
		if def != nil && def.System {
			domain = "--system"
			properties += ",KillMode,NeedDaemonReload,DropInPaths,User,ActiveState"
		}
		cmd := runtimeManagerCommand(ctx, "/usr/bin/systemctl", domain, "show", label+".service", "--all", "--property="+properties)
		out := &limitBuffer{limit: 4096}
		cmd.Stdout = out
		err := cmd.Run()
		fields := strings.Split(strings.TrimSpace(string(out.Bytes())), "\n")
		for _, field := range fields {
			if field == "LoadState=not-found" {
				return result, nil
			}
		}
		if err != nil {
			return result, unverified
		}
		owned, transient, pidKnown := false, false, false
		for _, field := range fields {
			if field == "Description="+label {
				owned = true
			}
			if field == "Transient=yes" {
				transient = true
			}
			if field == "LoadState=loaded" {
				result.exists = true
			}
			if v, ok := strings.CutPrefix(field, "MainPID="); ok {
				n, e := strconv.Atoi(v)
				if e != nil || n < 0 {
					return result, unverified
				}
				result.pid = n
				pidKnown = true
			}
		}
		matched := transient
		if def != nil {
			matched = false
			for _, field := range fields {
				if path, ok := strings.CutPrefix(field, "FragmentPath="); ok && !transient {
					matched = path == def.Path || !def.System && filepath.IsAbs(path) && sameInstalledPath(path, def.Path)
				}
			}
		}
		if !result.exists || !owned || !matched || !pidKnown {
			return result, unverified
		}
		result.processOnly = def != nil && def.System && systemServiceHandoff(fields)
		result.inactive = result.processOnly && result.pid == 0 && (slices.Contains(fields, "ActiveState=inactive") || slices.Contains(fields, "ActiveState=failed"))
		return result, nil
	}
	domain := sessionDomain()
	if def != nil && def.System {
		domain = "system"
	}
	cmd := runtimeManagerCommand(ctx, "/bin/launchctl", "print", domain+"/"+label)
	out := &limitBuffer{limit: 65536}
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		if cmd.ProcessState != nil && (cmd.ProcessState.ExitCode() == 113 || cmd.ProcessState.ExitCode() == 3) && strings.Contains(string(out.Bytes()), "Could not find service") {
			return result, nil
		}
		return result, unverified
	}
	validPath := false
	for _, line := range strings.Split(string(out.Bytes()), "\n") {
		// Only immediate fields of the target job (not nested service data).
		if !strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "\t\t") {
			continue
		}
		field := strings.TrimSpace(line)
		if path, ok := strings.CutPrefix(field, "path = "); ok {
			expected := runtimePlist(s, key, token)
			if def != nil {
				expected = def.Path
			}
			// launchd may report the logical user service directory.
			if nativeRealParents(expected) == nil && (nativeRealParents(path) == nil || def != nil && !def.System) && sameInstalledPath(path, expected) {
				validPath = true
			}
		}
		if v, ok := strings.CutPrefix(field, "pid = "); ok {
			n, e := strconv.Atoi(v)
			if e != nil || n < 1 {
				return result, unverified
			}
			result.pid = n
		}
	}
	if !validPath {
		return result, unverified
	}
	result.exists = true
	return result, nil
}

type runtimeServiceFiles struct {
	registration                runtimeSessionRegistration
	marker, markerStamp         string
	definition, definitionStamp string
}

func verifiedRuntimeServiceFiles(s Store, key string, r runtimeRecord, token string) (runtimeServiceFiles, error) {
	var files runtimeServiceFiles
	dir, err := runtimeRegistryPath(r.Executable)
	if err != nil {
		return files, err
	}
	marker := filepath.Join(dir, "session-"+token)
	reg := &files.registration
	markerErr := doctorReadJSON(marker, 8192, reg)
	if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
		return files, errors.New("runtime_service_scope_unverified")
	}
	if markerErr == nil {
		if reg.Dir != s.Dir || reg.Key != key || reg.ID != r.ID {
			return files, errors.New("runtime_service_scope_unverified")
		}
		files.markerStamp, err = privateDataStamp(marker)
		if err != nil {
			return files, errors.New("runtime_service_scope_unverified")
		}
		files.marker = marker
	}
	if d := serviceDefinition(r, token); d != nil {
		stamp, err := verifyRuntimeDefinition(d)
		if errors.Is(err, os.ErrNotExist) {
			return files, nil
		}
		if err != nil {
			return files, err
		}
		if !d.System && platformOS == "linux" {
			if _, err = verifyEnableLink(d); err != nil {
				return files, err
			}
		}
		files.definition, files.definitionStamp = d.Path, stamp
		return files, nil
	}
	if platformOS == "darwin" {
		path := runtimePlist(s, key, token)
		stamp, e := privateDataStamp(path)
		if errors.Is(e, os.ErrNotExist) {
			return files, nil
		}
		if e != nil {
			return files, errors.New("runtime_service_definition_changed")
		}
		data, _, e := secureReadWithMode(path, 64<<10)
		if e != nil || files.marker == "" || reg.DefinitionHash != digest(string(data)) {
			return files, errors.New("runtime_service_definition_changed")
		}
		files.definition, files.definitionStamp = path, stamp
	}
	return files, nil
}

func removeRuntimeService(ctx context.Context, s Store, key string, r runtimeRecord, token string) error {
	files, err := verifiedRuntimeServiceFiles(s, key, r, token)
	if err != nil {
		return err
	}
	st, err := inspectRuntimeService(ctx, s, key, token)
	if err != nil {
		return err
	}
	if d := serviceDefinition(r, token); d != nil && d.System {
		if st.exists || files.definition != "" {
			return errors.New("runtime_service_administrator_required")
		}
		if files.marker != "" {
			return os.Remove(files.marker)
		}
		return nil
	}
	// The lifetime lock can close before the manager reaps its PID. Wait
	// briefly while image lookup and the manager's process view disagree;
	// signal only a verified target, or unload an independently verified idle job.
	check, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for st.exists && st.pid != 0 {
		birth, e := processIdentity(st.pid)
		if e == nil && files.marker != "" && files.registration.PID == st.pid && birth == files.registration.Birth && runtimeProcessImage(check, st.pid, r.Executable) {
			break
		}
		if !sleepRuntime(check, 70*time.Millisecond) {
			return errors.New("runtime_service_process_unverified")
		}
		st, err = inspectRuntimeService(check, s, key, token)
		if err != nil {
			return err
		}
	}
	if st.exists {
		if files.marker == "" && (files.definition == "" || st.pid != 0) {
			return errors.New("runtime_service_scope_unverified")
		}
		label := runtimeServiceLabel(token)
		var cmd *exec.Cmd
		if platformOS == "linux" {
			cmd = runtimeManagerCommand(ctx, "/usr/bin/systemctl", "--user", "stop", label+".service")
		} else {
			cmd = runtimeManagerCommand(ctx, "/bin/launchctl", "bootout", sessionDomain()+"/"+label)
		}
		if cmd.Run() != nil {
			return errors.New("runtime_service_stop_unconfirmed")
		}
	}
	// Inspecting and stopping the manager can outlive the original file reads.
	current, err := verifiedRuntimeServiceFiles(s, key, r, token)
	if err != nil || current != files {
		return errors.New("runtime_service_scope_unverified")
	}
	if d := serviceDefinition(r, token); d != nil && platformOS == "linux" {
		enabled, e := verifyEnableLink(d)
		if e != nil {
			return e
		}
		if enabled {
			if e = os.Remove(d.enableLink()); e != nil {
				return e
			}
		}
	}
	if files.definition != "" {
		if err = os.Remove(files.definition); err != nil {
			return err
		}
	}
	if serviceDefinition(r, token) != nil && platformOS == "linux" {
		if runtimeManagerCommand(ctx, "/usr/bin/systemctl", "--user", "daemon-reload").Run() != nil {
			return errors.New("runtime_service_reload_unconfirmed")
		}
	}
	if files.marker != "" {
		return os.Remove(files.marker)
	}
	return nil
}

func retireRuntimeService(ctx context.Context, s Store, key string, r *runtimeRecord) error {
	if r.RetiredService == "" {
		return nil
	}
	// Give a responsive child a chance to drain and close its handlers. The
	// stale token has already been fenced in the private record.
	_, _ = runtimeIPC(*r)
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	_ = waitRuntimeExit(wait, s, key, *r)
	cancel()
	if err := removeRuntimeService(ctx, s, key, *r, r.RetiredService); err != nil {
		return err
	}
	if err := waitRuntimeExit(ctx, s, key, *r); err != nil {
		return err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := readRuntimeRecord(s, key)
	if err != nil || current.RetiredService != r.RetiredService || current.Generation != r.Generation {
		return errors.New("runtime_intent_changed")
	}
	if d := serviceDefinition(current, current.RetiredService); d != nil {
		if platformOS == "freebsd" && d.System && current.ManualStop {
			// There is no FreeBSD user manager to inherit the retired
			// administrator policy. An explicit start can run detached again.
			current.SupervisionRevision = ""
			current.PolicySource = "disabled"
		}
		current.Definition = nil
	}
	current.RetiredService = ""
	if err = saveRuntimeRecord(s, key, current); err == nil {
		*r = current
	}
	return err
}

// Caller holds the executable registry and configuration management locks.
func stopRuntimeForMaintenance(ctx context.Context, s Store, key string, r runtimeRecord) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	current, err := readRuntimeRecord(s, key)
	if err == nil && (current.ID != r.ID || current.Installation != r.Installation) {
		err = errors.New("runtime_intent_changed")
	}
	if err == nil && current.DisabledSystem != nil {
		// Only confirmed uninstall removes a parked registration. Keep its
		// identity through marker cleanup, even when already manually stopped.
		if _, e := os.Lstat(current.DisabledSystem.Path); !errors.Is(e, os.ErrNotExist) {
			err = errors.New("runtime_service_removal_unconfirmed")
		} else {
			current.Definition, current.DisabledSystem = current.DisabledSystem, nil
			current.ServiceToken = current.Definition.Token
		}
	}
	if err == nil && (!current.ManualStop || current.ServiceToken != "" || current.SupervisionRevision != "") {
		current.ManualStop = true
		current.Generation++
		current.fenceService()
		current.SupervisionRevision = ""
		if current.Definition != nil && current.Definition.System {
			current.PolicySource = "disabled"
		}
		err = saveRuntimeRecord(s, key, current)
	}
	unlock()
	if err != nil {
		return err
	}
	if err = retireRuntimeService(ctx, s, key, &current); err != nil {
		return err
	}
	return waitRuntimeExit(ctx, s, key, r)
}
