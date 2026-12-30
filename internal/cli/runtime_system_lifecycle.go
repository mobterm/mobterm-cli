package cli

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"
)

// Check the original fixed account's executable and configuration without
// assuming that the caller still has the installer's shell environment.
func systemUnitMatchesScope(s Store, key string, r runtimeRecord, d runtimeServiceDefinition) bool {
	bin, err := unitWord(r.Executable, true)
	dir, dirErr := unitWord("MOBTERM_CONFIG_DIR="+s.Dir, false)
	if err != nil || dirErr != nil || d.Path != linuxSystemUnitPath(d.Token) {
		return false
	}
	raw, err := os.ReadFile(d.Path)
	return err == nil && digest(string(raw)) == d.Hash &&
		strings.Contains(string(raw), "\nEnvironment="+dir+"\n") &&
		strings.Contains(string(raw), "\nExecStart="+bin+" daemon supervised "+key+" "+d.Token+"\n")
}

// A disabled boot unit stays on disk. While detached, ordinary process
// controls remain unprivileged. Only a request to restore supervision needs
// to use that unit again.
func systemLifecycleAction(r runtimeRecord, op string) bool {
	if r.DisabledSystem != nil {
		return op == "enable-supervision"
	}
	if op == "stop" {
		// Preserve the normal retirement path after manual removal and on
		// platforms whose administrator registrations are managed externally.
		if platformOS != "linux" || r.Definition == nil || r.RetiredService != "" {
			return false
		}
		if _, err := os.Lstat(r.Definition.Path); errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	if r.PolicySource != "administrator" && (r.Definition == nil || !r.Definition.System) {
		return false
	}
	switch op {
	case "start", "stop", "restart", "enable-supervision", "disable-supervision":
		return true
	}
	return false
}

func systemLifecycleCommands(op string, running bool) []string {
	switch op {
	case "start":
		if running {
			return nil
		}
		return []string{"start"}
	case "stop":
		return []string{"stop"}
	case "restart":
		return []string{"stop", "start"}
	case "disable-supervision":
		return []string{"disable"}
	case "enable-supervision":
		if running {
			return []string{"enable", "start"}
		}
		return []string{"enable"}
	}
	return nil
}

func authorizeSystemLifecycle(ctx context.Context, run systemInstallCommand, d runtimeServiceDefinition, commands []string) error {
	if err := checkSystemInstall(ctx, run); err != nil {
		if errors.Is(err, errSystemInstallPermission) {
			return errUpgradeAdministrator
		}
		return err
	}
	for _, action := range commands {
		if err := systemUnitCommand(ctx, run, d, action, true); err != nil {
			return errUpgradeAdministrator
		}
	}
	return nil
}

// For a stopped service the volatile registration may have disappeared at
// reboot. The installed file, system manager and durable definition must all
// still match. An active service also needs the private PID/birth registration.
func verifySystemLifecycle(ctx context.Context, s Store, key string, r runtimeRecord, bin, op string, live *runtimeLive) (runtimeServiceDefinition, error) {
	d := r.Definition
	disabled := r.DisabledSystem != nil
	if disabled {
		d = r.DisabledSystem
	}
	if platformOS != "linux" || os.Geteuid() == 0 || d == nil || !d.System || r.SystemInstallPending ||
		r.RetiredService != "" || r.Executable != bin || !validRuntimeSupervision(r) ||
		!disabled && (r.PolicySource != "administrator" || r.ServiceToken != d.Token) {
		return runtimeServiceDefinition{}, errUpgradeAdministrator
	}
	image, err := verifiedUpgradeImage(bin)
	if err != nil || checkRuntimeInstallerGuard(bin) != nil || live != nil && !verifiedRuntimeManager(bin, image.Hash) {
		return *d, errors.New("runtime_installation_unverified")
	}
	enabled, err := serviceEnabled(ctx, d)
	// An interrupted policy change may already have switched the enable link.
	// An explicit matching request still verifies the entire original unit.
	reconcile := disabled && op == "enable-supervision" || !disabled && op == "disable-supervision"
	if err != nil || enabled == disabled && !reconcile && op != "stop" {
		return *d, errors.New("runtime_service_disabled_or_unverified_stop_first")
	}
	service, err := inspectRuntimeService(ctx, s, key, d.Token)
	if err != nil || !service.exists || !service.processOnly {
		return *d, errUpgradeAdministrator
	}
	files, err := verifiedRuntimeServiceFiles(s, key, r, d.Token)
	if err != nil || files.definition == "" || files.marker != "" && files.registration.DefinitionHash != d.Hash || !systemUnitMatchesScope(s, key, r, *d) {
		return *d, errors.New("runtime_service_unverified")
	}
	if service.pid == 0 {
		if !disabled && live != nil {
			return *d, errors.New("runtime_service_process_unverified")
		}
	} else {
		// A wedged local IPC socket must not prevent an operator from
		// stopping the exact registered manager process.
		pid := service.pid
		birth, err := processIdentity(pid)
		if disabled || err != nil || files.marker == "" || files.registration.PID != pid || files.registration.Birth != birth ||
			!runtimeProcessImage(ctx, pid, bin) || live != nil && (live.PID != pid || live.Birth != birth) ||
			live == nil && op != "stop" && op != "restart" {
			return *d, errors.New("runtime_service_process_unverified")
		}
	}
	return *d, nil
}

// Registry and control locks span the operation. Never hold the store lock
// across network I/O, systemctl or process admission. The durable operation
// identity makes duplicate SSH frames and lost Runtime receipts read-only.
func claimSystemLifecycle(ctx context.Context, s Store, key string, r *runtimeRecord, op, id, content string) error {
	gate, managed := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if managed {
		if gate.Capability != runtimeLifecycleCapability || gate.Envelope.Operation != "send" || gate.Key != key ||
			(op != "restart" && op != "stop" && op != "disable-supervision" && !(op == "enable-supervision" && r.DisabledSystem != nil)) {
			return errors.New("runtime_capability_not_authorized")
		}
		if err := refreshRuntimeBusinessGrant(ctx, s, API{Client: runtimeHTTPClient(s)}); err != nil {
			return err
		}
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := runtimeBusinessClaim(ctx, s); err != nil {
		return err
	}
	current, err := readRuntimeRecord(s, key)
	if err != nil || !sameSystemLifecycle(*r, current) || (managed || op != "stop") && (current.PendingRotation != nil || current.Retirement != nil) ||
		managed && !current.Grants[gate.Pair.PairID].Confirmed {
		return errUpgradeIntent
	}
	current.Generation++
	current.LastOperation, current.LastDigest = id, content
	if op == "stop" {
		current.ManualStop = true
	} else if op == "start" || op == "restart" {
		current.ManualStop = false
		current.Recovery = runtimeRecovery{}
	}
	*r = current
	return saveRuntimeRecord(s, key, current)
}

func sameSystemLifecycle(a, b runtimeRecord) bool {
	sameDefinition := func(x, y *runtimeServiceDefinition) bool {
		return x == y || x != nil && y != nil && *x == *y
	}
	return a.ID == b.ID && a.Installation == b.Installation && a.Executable == b.Executable &&
		a.Generation == b.Generation && a.Epoch == b.Epoch && a.ManualStop == b.ManualStop &&
		a.PolicySource == b.PolicySource && a.ServiceToken == b.ServiceToken && a.SupervisionRevision == b.SupervisionRevision &&
		sameDefinition(a.Definition, b.Definition) && sameDefinition(a.DisabledSystem, b.DisabledSystem) &&
		!b.SystemInstallPending && b.RetiredService == ""
}

func changeSystemSupervision(ctx context.Context, s Store, key string, r *runtimeRecord, d runtimeServiceDefinition, enable bool) error {
	action := "disable"
	if enable {
		action = "enable"
	}
	if err := systemUnitCommand(ctx, runSystemInstallCommand, d, action, false); err != nil {
		return errors.New("runtime_service_policy_unconfirmed")
	}
	if enabled, err := serviceEnabled(ctx, &d); err != nil || enabled != enable {
		return errors.New("runtime_service_policy_unconfirmed")
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := readRuntimeRecord(s, key)
	if err != nil || !sameSystemLifecycle(*r, current) || current.Retirement != nil || checkUninstallFence(s) != nil {
		return errUpgradeIntent
	}
	current.Recovery = runtimeRecovery{}
	current.Epoch = newRuntimeUUID()
	if enable {
		current.PolicySource, current.SupervisionRevision = "administrator", newRuntimeUUID()
		current.Definition, current.DisabledSystem, current.ServiceToken = &d, nil, d.Token
	} else {
		current.PolicySource, current.SupervisionRevision = "disabled", ""
		current.DisabledSystem, current.Definition, current.ServiceToken = &d, nil, ""
	}
	*r = current
	return saveRuntimeRecord(s, key, current)
}

func releaseSystemRegistration(ctx context.Context, s Store, key string, r runtimeRecord, token string) error {
	service, err := inspectRuntimeService(ctx, s, key, token)
	if err != nil || service.pid != 0 {
		return errUpgradeStop
	}
	files, err := verifiedRuntimeServiceFiles(s, key, r, token)
	if err != nil {
		return err
	}
	if files.marker != "" {
		return os.Remove(files.marker)
	}
	return nil
}

func manageSystemLifecycle(ctx context.Context, s Store, key, bin, op, id, content string, r *runtimeRecord, live *runtimeLive) error {
	d, err := verifySystemLifecycle(ctx, s, key, *r, bin, op, live)
	if err != nil {
		return err
	}
	if _, managed := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate); managed && (live == nil || r.ManualStop) {
		return errors.New("runtime_lifecycle_scope_changed")
	}
	if op == "start" && live != nil || op == "enable-supervision" && r.DisabledSystem == nil {
		return nil
	}
	if (op == "start" || op == "restart") && r.Recovery.CooldownUntil > time.Now().Unix() {
		return errors.New("runtime_recovery_cooldown")
	}
	if err = authorizeSystemLifecycle(ctx, runSystemInstallCommand, d, systemLifecycleCommands(op, live != nil)); err != nil {
		return err
	}
	old := *r
	if err = claimSystemLifecycle(ctx, s, key, r, op, id, content); err != nil {
		return err
	}
	switch op {
	case "stop", "restart":
		if err := systemUnitCommand(ctx, runSystemInstallCommand, d, "stop", false); err != nil {
			return errUpgradeStop
		}
	case "enable-supervision", "disable-supervision":
		if err := changeSystemSupervision(ctx, s, key, r, d, op == "enable-supervision"); err != nil {
			return err
		}
	case "start":
	default:
		return errors.New("invalid_runtime_operation")
	}
	if err := waitRuntimeExit(ctx, s, key, old); err != nil {
		return err
	}
	if op == "stop" || op == "disable-supervision" {
		if err := releaseSystemRegistration(ctx, s, key, *r, d.Token); err != nil {
			return err
		}
		if op == "disable-supervision" && live != nil {
			_, err = startRuntimeProcess(ctx, s, key, *r)
		}
		return err
	}
	if op == "enable-supervision" && live == nil {
		return nil
	}
	if old.ManualStop {
		// A start can be refused after preflight. Never clear a persisted
		// manual stop in that case. An admitted process has a new epoch.
		defer func() {
			if r.Epoch == old.Epoch {
				restoreManualSystemStop(context.WithoutCancel(ctx), s, key, *r)
			}
		}()
	}
	if err := rememberRuntimeBinary(s, bin); err != nil {
		return err
	}
	if err := sessionRegistration(s, key, *r, d.Token, 0, "", d.Hash); err != nil {
		return err
	}
	scope := runtimeUpdateScope{store: s, key: key, record: *r, version: version}
	if _, err := scope.startSystemUnit(ctx); err != nil {
		return err
	}
	*r = scope.record
	return nil
}

func restoreManualSystemStop(parent context.Context, s Store, key string, claimed runtimeRecord) {
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	unlock, err := s.lock(ctx)
	if err != nil {
		return
	}
	current, err := readRuntimeRecord(s, key)
	if err != nil || !sameSystemLifecycle(claimed, current) || checkUninstallFence(s) != nil {
		unlock()
		return
	}
	current.ManualStop = true
	err = saveRuntimeRecord(s, key, current)
	unlock()
	if err == nil {
		_ = releaseSystemRegistration(ctx, s, key, current, current.ServiceToken)
	}
}
