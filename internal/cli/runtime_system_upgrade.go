package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"
)

var (
	errUpgradeLocal  = errors.New("runtime_running_version_unconfirmed")
	errUpgradeRelay  = errors.New("runtime_relay_unconfirmed")
	errUpgradeIntent = errors.New("runtime_intent_changed")
	errUpgradeStop   = errors.New("runtime_stop_unconfirmed")
	// The installer treats this exact result as proof that authorization
	// failed before a stop or swap. Never propagate it from recovery.
	errUpgradeAdministrator = errors.New("runtime_service_administrator_required")
)

func verifiedRuntimeManager(dest, hash string) bool {
	dir, err := runtimeRegistryPath(dest)
	if err != nil || doctorDirectory(filepath.Dir(dir)) != nil {
		return false
	}
	f, err := doctorPrivateFile(filepath.Join(dir, "manager"))
	if err != nil {
		return false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 66))
	return err == nil && bodyHashPattern.MatchString(hash) && string(data) == hash+"\n"
}

// Do not accept a unit name, path or command from the installer. Keep the
// root-owned unit and its enablement intact, including the original service
// environment which can differ from the current SSH environment.
func upgradeUnitCommand(ctx context.Context, run systemInstallCommand, d runtimeServiceDefinition, action string, check bool) error {
	if !d.System || !opaqueID.MatchString(d.Token) || d.Path != linuxSystemUnitPath(d.Token) ||
		(action != "stop" && action != "start") {
		return errors.New("runtime_service_definition_changed")
	}
	args := []string{"-n"}
	if check {
		args = append(args, "-l")
	}
	args = append(args, "--", "/usr/bin/systemctl", "--system", action, filepath.Base(d.Path))
	return run(ctx, "", "/usr/bin/sudo", args...)
}

func authorizeSystemUpgrade(ctx context.Context, run systemInstallCommand, units []runtimeUpdateScope) error {
	if err := checkSystemInstall(ctx, run); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errSystemInstallPermission) {
			return errUpgradeAdministrator
		}
		return err
	}
	for _, scope := range units {
		for _, action := range []string{"stop", "start"} {
			if upgradeUnitCommand(ctx, run, *scope.record.Definition, action, true) != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return errUpgradeAdministrator
			}
		}
	}
	return nil
}

func (scope runtimeUpdateScope) systemUnit() bool {
	return scope.record.Definition != nil && scope.record.Definition.System
}

func (scope runtimeUpdateScope) systemIntent(r runtimeRecord) bool {
	old := scope.record
	return old.Definition != nil && old.Definition.System && r.Definition != nil && *r.Definition == *old.Definition &&
		r.PolicySource == "administrator" && r.ServiceToken == old.ServiceToken && r.ServiceToken == r.Definition.Token &&
		r.SupervisionRevision == old.SupervisionRevision && r.ID == old.ID && r.Installation == old.Installation && r.Executable == old.Executable &&
		!r.ManualStop && r.Retirement == nil && r.RetiredService == "" && r.Recovery.CooldownUntil == 0 && !r.SystemInstallPending
}

// Stop through the manager, never by PID. Do not retire the service token:
// it binds the root-owned definition and the same private registration.
func (scope runtimeUpdateScope) stopSystemUnit(ctx context.Context, rollback bool) error {
	r, err := readRuntimeRecord(scope.store, scope.key)
	if err != nil || !scope.systemIntent(r) || checkUninstallFence(scope.store) != nil {
		return errUpgradeIntent
	}
	files, err := verifiedRuntimeServiceFiles(scope.store, scope.key, r, r.ServiceToken)
	if err != nil || files.marker == "" || files.definition == "" || files.registration.DefinitionHash != r.Definition.Hash {
		return errors.New("runtime_service_unverified")
	}
	manager, err := inspectRuntimeService(ctx, scope.store, scope.key, r.ServiceToken)
	if err != nil || !manager.exists {
		return errors.New("runtime_service_unverified")
	}
	// On rollback a failed activation may still be waiting for admission or
	// queued for automatic restart with MainPID=0. Quiesce the same verified
	// system unit in either state before exchanging the image again.
	if !rollback && (manager.pid == 0 || manager.pid != files.registration.PID) ||
		manager.pid != 0 && !runtimeProcessImage(ctx, manager.pid, r.Executable) {
		return errors.New("runtime_service_unverified")
	}
	if err := upgradeUnitCommand(ctx, runSystemInstallCommand, *r.Definition, "stop", false); err != nil {
		return errUpgradeStop
	}
	if waitRuntimeExit(ctx, scope.store, scope.key, r) != nil {
		return errUpgradeStop
	}
	return nil
}

// Admission creates the fresh generation and epoch. Clear only the previous
// process's crash counter so this deliberate start can pass the installer FIFO.
func (scope *runtimeUpdateScope) startSystemUnit(ctx context.Context) (*runtimeLive, error) {
	s, key := scope.store, scope.key
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	r, e := readRuntimeRecord(s, key)
	if e != nil || !scope.systemIntent(r) || checkUninstallFence(s) != nil {
		unlock()
		return nil, errUpgradeIntent
	}
	if enabled, e := serviceEnabled(ctx, r.Definition); e != nil || !enabled {
		unlock()
		return nil, errors.New("runtime_service_disabled_or_unverified_stop_first")
	}
	held, e := runtimeHeld(s, key)
	if e != nil || held {
		unlock()
		return nil, errors.New("runtime_stop_unconfirmed")
	}
	r.Recovery = runtimeRecovery{}
	err = saveRuntimeRecord(s, key, r)
	unlock()
	if err != nil {
		return nil, err
	}
	if err = upgradeUnitCommand(ctx, runSystemInstallCommand, *r.Definition, "start", false); err != nil {
		return nil, errors.New("runtime_service_start_unconfirmed")
	}
	live, err := waitForRuntimeService(ctx, s, key, &r)
	if err != nil || live == nil || !scope.systemIntent(r) || !runtimeProcessImage(ctx, live.PID, r.Executable) || r.Epoch == scope.record.Epoch {
		return nil, errUpgradeLocal
	}
	scope.record = r
	if !runtimeUpgradeServiceReady(ctx, *scope) {
		return nil, errUpgradeLocal
	}
	return live, nil
}

func restoreSystemUnits(ctx context.Context, units []runtimeUpdateScope, target string, report *runtimeUpdateReport) error {
	return resumeDrainedScopes(ctx, units, target, report, true)
}

// The old executable retains its exact file identity at the private staging
// path until startup succeeds. Never roll back over an external replacement.
func rollbackSystemImage(dest, backup, newID, newHash string, prior installProvenance) error {
	actual, e := runtimeBinaryDigest(dest)
	old, oldErr := runtimeBinaryDigest(backup)
	if e != nil || actual != newHash || imageFileID(dest) != newID || oldErr != nil || old != prior.Hash ||
		!sameImageNode(prior.FileID, imageFileID(backup)) {
		return errors.New("install_image_changed")
	}
	return os.Rename(backup, dest)
}

// Registry and all store control locks span the whole transaction.
func swapSystemUnits(ctx context.Context, s Store, units []runtimeUpdateScope, dest, candidate, newHash string, mode os.FileMode, target string, report *runtimeUpdateReport, prior installProvenance) error {
	if err := os.Chmod(candidate, mode); err != nil {
		return err
	}
	newID := imageFileID(candidate)
	actualHash, err := runtimeBinaryDigest(candidate)
	if err != nil || actualHash != newHash || newID == "" {
		return errors.New("install_image_changed")
	}
	var stopped []runtimeUpdateScope
	for _, scope := range units {
		if !runtimeUpgradeServiceReady(ctx, scope) {
			err = errors.New("runtime_service_unverified")
			break
		}
		err = scope.stopSystemUnit(ctx, false)
		if err == nil || errors.Is(err, errUpgradeStop) {
			stopped = append(stopped, scope)
		}
		if err != nil {
			break
		}
	}
	// The official install record excludes transient local-upgrade fields.
	prior.liveID, prior.liveHash = "", ""
	if err == nil {
		current, e := verifiedUpgradeImage(dest)
		candidateHash, candidateErr := runtimeBinaryDigest(candidate)
		switch {
		case e != nil || current != prior || candidateErr != nil || candidateHash != newHash || imageFileID(candidate) != newID:
			err = errors.New("install_image_changed")
		case ctx.Err() != nil:
			err = ctx.Err()
		default:
			err = exchangeSystemImage(candidate, dest)
		}
	}
	recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	if err != nil {
		if current, e := verifiedUpgradeImage(dest); e != nil || current != prior {
			return errors.New("runtime_upgrade_rollback_unconfirmed")
		}
		return errors.Join(err, restoreSystemUnits(recovery, stopped, "", nil))
	}
	if imageFileID(dest) != newID || !sameImageNode(imageFileID(candidate), prior.FileID) {
		return errors.New("runtime_upgrade_rollback_unconfirmed")
	}
	report.InstalledVersion, report.installedFileID = target, newID
	err = rememberRuntimeBinary(s, dest)
	if err == nil {
		err = restoreSystemUnits(recovery, stopped, target, report)
	}
	if err == nil || (errors.Is(err, errUpgradeRelay) && !errors.Is(err, errUpgradeLocal) && !errors.Is(err, errUpgradeIntent)) {
		return err
	}
	rollback, done := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer done()
	for _, scope := range stopped {
		if scope.stopSystemUnit(rollback, true) != nil {
			return errors.New("runtime_upgrade_rollback_unconfirmed")
		}
	}
	if rollbackSystemImage(dest, candidate, newID, newHash, prior) != nil {
		return errors.New("runtime_upgrade_rollback_unconfirmed")
	}
	*report = runtimeUpdateReport{}
	if rememberRuntimeBinary(s, dest) != nil || restoreSystemUnits(rollback, stopped, "", nil) != nil {
		return errors.New("runtime_upgrade_rollback_unconfirmed")
	}
	return errors.New("runtime_upgrade_rolled_back")
}
