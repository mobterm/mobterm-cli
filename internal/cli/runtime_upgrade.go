package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func runtimeBinaryDigest(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, 64<<20+1))
	if err != nil || n == 0 || n > 64<<20 {
		return "", errors.New("runtime_binary_unverified")
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// The installer binds a manager to the executable recorded at trusted
// startup. A verified Linux candidate also checks this pin before takeover.
func rememberRuntimeBinary(s Store, path string) error {
	hash, err := runtimeBinaryDigest(path)
	if err != nil {
		return err
	}
	dir, err := runtimeRegistryPath(path)
	if err != nil {
		return err
	}
	return atomicWrite(filepath.Join(dir, "manager"), []byte(hash+"\n"), 0600)
}

func runtimeInstallerUpdate(ctx context.Context, s Store, args []string, candidate bool) (any, error) {
	if len(args) != 3 || !releaseVersion.MatchString(args[1]) || !bodyHashPattern.MatchString(args[2]) {
		return nil, errors.New("runtime_install_arguments")
	}
	dest, err := runningInstallImage()
	if err != nil {
		return nil, err
	}
	other := args[0]
	if candidate {
		// The verified Linux release coordinates system service updates.
		// Bind both executable paths before admitting the handoff.
		if platformOS != "linux" || version != args[1] {
			return nil, errors.New("runtime_install_arguments")
		}
		dest, other = other, dest
		if !safeUninstallPath(dest) {
			return nil, errors.New("runtime_install_destination")
		}
	}
	if !officialInstallPath(dest) {
		return nil, errors.New("runtime_install_destination")
	}
	prior, err := verifiedUpgradeImage(dest)
	if err != nil {
		return nil, err
	}
	parent := filepath.Dir(dest)
	stagedParent, err := filepath.EvalSymlinks(filepath.Dir(other))
	staged := filepath.Join(stagedParent, filepath.Base(other))
	if err != nil || !filepath.IsAbs(other) || stagedParent != parent || !strings.HasPrefix(filepath.Base(staged), ".mobterm-cli-install.") {
		return nil, errors.New("runtime_install_staged_path")
	}
	data, _, err := secureReadWithMode(staged, 64<<20)
	sum := sha256.Sum256(data)
	if err != nil || hex.EncodeToString(sum[:]) != args[2] || verifyExecutable(data, platformOS, platformArch) != nil {
		return nil, errors.New("runtime_install_unverified")
	}
	if candidate {
		if !runtimeProcessImage(ctx, os.Getpid(), staged) || !verifiedRuntimeManager(dest, prior.Hash) {
			return nil, errors.New("runtime_install_unverified")
		}
	}
	var report runtimeUpdateReport
	err = replaceRuntimeBinaryWithClaim(ctx, s, dest, data, 0755, args[1], &report, prior, nil, candidate)
	if err != nil {
		// The installer stops on error. A failed restore after a successful
		// swap must still leave the verified installation recoverable.
		if report.installedFileID != "" {
			err = errors.Join(err, recordUpgradeImage(dest, prior, args[2], report.installedFileID))
		}
		if err != errUpgradeAdministrator && err.Error() == errUpgradeAdministrator.Error() {
			return nil, errors.New("runtime_transition_unconfirmed")
		}
		return nil, err
	}
	return report, nil
}

type runtimeUpdateScope struct {
	store          Store
	relayConnected bool
	key            string
	record         runtimeRecord
	version        string
	configHome     string
}

// Serialize the inventory, drain, atomic replacement and restoration with
// local lifecycle actions. A stop queued during an update wins afterwards.
type runtimeVersionCheck struct {
	ID             string `json:"runtime_id"`
	RunningVersion string `json:"running_version,omitempty"`
	IPC            bool   `json:"ipc_verified"`
	Relay          string `json:"relay"`
}
type runtimeUpdateReport struct {
	installedFileID  string
	InstalledVersion string                `json:"installed_version,omitempty"`
	Scopes           []runtimeVersionCheck `json:"scopes,omitempty"`
}

func runtimeBusinessUpgradeCompatible(scopes []runtimeUpdateScope, protocols []int, capabilities []string) bool {
	for _, scope := range scopes {
		for _, grant := range scope.record.Grants {
			for _, capability := range grant.Capabilities {
				if !slices.Contains(protocols, 1) || !slices.Contains(capabilities, capability) {
					return false
				}
			}
		}
	}
	return true
}

// An enabled unit can still be unreachable from the upgrading session. Check
// its manager and registration before fencing any epoch. Retirement repeats
// the ownership checks immediately before removing the service.
func runtimeUpgradeServiceReady(ctx context.Context, scope runtimeUpdateScope) bool {
	return inspectUpgradeService(ctx, scope).exists
}

func inspectUpgradeService(ctx context.Context, scope runtimeUpdateScope) serviceInspection {
	r := scope.record
	files, err := verifiedRuntimeServiceFiles(scope.store, scope.key, r, r.ServiceToken)
	if err != nil || files.marker == "" || r.Definition != nil && files.definition == "" {
		return serviceInspection{}
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	service, err := inspectRuntimeService(probe, scope.store, scope.key, r.ServiceToken)
	if err != nil || !service.exists || service.pid == 0 || service.pid != files.registration.PID {
		return serviceInspection{}
	}
	live, err := observeRuntime(scope.store, scope.key, r)
	if err != nil || live == nil || live.PID != service.pid || live.Birth != files.registration.Birth || live.Version != scope.version {
		return serviceInspection{}
	}
	if scope.systemUnit() && files.registration.DefinitionHash != r.Definition.Hash {
		return serviceInspection{}
	}
	return service
}

func replaceRuntimeBinary(ctx context.Context, s Store, dest string, data []byte, mode os.FileMode, target string, report *runtimeUpdateReport, prior installProvenance) error {
	return replaceRuntimeBinaryWithClaim(ctx, s, dest, data, mode, target, report, prior, nil, prior.liveID != "")
}

func replaceRuntimeBinaryWithClaim(ctx context.Context, s Store, dest string, data []byte, mode os.FileMode, target string, report *runtimeUpdateReport, prior installProvenance, claim *managedUpgrade, allowSystem bool) error {
	dir, release, err := lockRuntimeRegistry(ctx, dest)
	if err != nil {
		return err
	}
	defer release()
	running, err := liveRuntimeInventory(ctx, dir)
	if err != nil {
		return err
	}
	// Lock order matches explicit operations: binary registry, config
	// management, then short-lived store writes. A second executable can
	// legitimately manage the same scope through the trusted local interface.
	// Different origins can have been created before and after a hostname
	// or timestamp change. Deduplicate the actual control lock directory.
	lockedStores := make(map[string]bool)
	for _, scope := range running {
		controlDir := filepath.Join(scope.store.Dir, "runtime-v1")
		identity, e := scopeDirectoryID(controlDir)
		if e != nil {
			return e
		}
		if lockedStores[identity] {
			continue
		}
		unlock, e := lockFile(ctx, filepath.Join(controlDir, ".control"))
		if e != nil {
			return e
		}
		defer unlock()
		lockedStores[identity] = true
	}
	running, err = liveRuntimeInventory(ctx, dir)
	if err != nil {
		return err
	}
	for _, scope := range running {
		identity, e := scopeDirectoryID(filepath.Join(scope.store.Dir, "runtime-v1"))
		if e != nil || !lockedStores[identity] {
			return errors.New("runtime_inventory_changed")
		}
	}
	var system []runtimeUpdateScope
	var candidate string
	if len(running) > 0 {
		// Old target versions can still be installed after an explicit stop.
		// Probe only the verified release image, before disturbing a live scope.
		if claim != nil {
			// The admitted parent already staged the authenticated image and
			// owns its cleanup through both system-service swap and rollback.
			candidate = claim.candidate
			if hash, err := runtimeBinaryDigest(candidate); err != nil || hash != nativeDigest(data) {
				return errors.New("install_image_changed")
			}
		} else {
			staging, err := os.MkdirTemp(filepath.Dir(dest), ".runtime-upgrade-")
			if err != nil {
				return err
			}
			defer os.RemoveAll(staging)
			candidate = filepath.Join(staging, "mobterm-cli")
			if err := atomicWrite(candidate, data, 0700); err != nil {
				return err
			}
		}
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		wire, code := installedCLI(probe, candidate, "capabilities", "--json")
		cancel()
		var caps struct {
			Version              string   `json:"version"`
			Protocols            []int    `json:"runtime_lifecycle_protocols"`
			PersistentProtocols  []int    `json:"runtime_persistent_service_protocols"`
			SupervisionProtocols []int    `json:"runtime_supervision_protocols"`
			BusinessProtocols    []int    `json:"runtime_business_protocols"`
			Capabilities         []string `json:"runtime_capabilities"`
		}
		if code != 0 || json.Unmarshal(wire, &caps) != nil || caps.Version != target || !slices.Contains(caps.Protocols, 1) {
			return errors.New("runtime_target_incompatible_stop_first")
		}
		manager := newRuntimeUserManager(ctx)
		for i, scope := range running {
			if d := scope.record.Definition; d != nil {
				if d.System {
					// Reinstalling the same verified image needs no replacement
					// or disruption of an administrator-owned service.
					if platformOS == "linux" && claim == nil && prior.liveID == "" && target == version && prior.Hash == nativeDigest(data) {
						current, e := verifiedUpgradeImage(dest)
						if e != nil || current != prior {
							return errors.New("install_image_changed")
						}
						if report != nil {
							report.InstalledVersion, report.installedFileID = target, current.FileID
						}
						return nil
					}
					if (!allowSystem && claim == nil) || platformOS != "linux" || os.Geteuid() == 0 {
						return errUpgradeAdministrator
					}
					if !scope.systemIntent(scope.record) || scope.record.Executable != dest || checkUninstallFence(scope.store) != nil {
						return errors.New("runtime_intent_changed")
					}
					system = append(system, scope)
				}
				if !slices.Contains(caps.PersistentProtocols, 1) {
					return errors.New("runtime_target_incompatible_stop_first")
				}
				if enabled, err := serviceEnabled(ctx, d); err != nil || !enabled {
					return errors.New("runtime_service_disabled_or_unverified_stop_first")
				}
				if !d.System && platformOS == "linux" {
					// Do not drain a working service when this SSH environment
					// cannot re-register it in the user's manager.
					if claim == nil {
						running[i].configHome = d.ConfigHome
					}
					manager.configHome = running[i].configHome
					if !manager.canRegister() {
						return errors.New("runtime_service_disabled_or_unverified_stop_first")
					}
				}
			}
			if scope.record.SupervisionRevision != "" && !slices.Contains(caps.SupervisionProtocols, 1) {
				return errors.New("runtime_target_incompatible_stop_first")
			}
			if scope.record.ServiceToken != "" && !runtimeUpgradeServiceReady(ctx, scope) {
				return errors.New("runtime_service_disabled_or_unverified_stop_first")
			}
		}
		if !runtimeBusinessUpgradeCompatible(running, caps.BusinessProtocols, caps.Capabilities) {
			return errors.New("runtime_target_business_incompatible")
		}
	}
	if claim != nil {
		if len(running) != 1 || running[0].key != claim.key || !sameInstallScope(running[0].store.Dir, s.Dir) ||
			running[0].version != claim.frame.CurrentVersion || !running[0].relayConnected {
			return errors.New("runtime_shared_installation")
		}
		return claim.swap(ctx, s, dest, prior, running[0], data, candidate)
	}
	if len(system) != 0 {
		current, e := verifiedUpgradeImage(dest)
		expected := prior
		expected.liveID, expected.liveHash = "", ""
		if e != nil || current != expected || !verifiedRuntimeManager(dest, current.Hash) {
			return errors.New("install_image_changed")
		}
		if err := authorizeSystemUpgrade(ctx, runSystemInstallCommand, system); err != nil {
			return err
		}
	}
	var drained []runtimeUpdateScope
	restore := func(expected string) error {
		recoverCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return restoreRuntimeScopes(recoverCtx, drained, expected, report)
	}
	for _, scope := range running {
		if scope.systemUnit() {
			continue
		}
		var unlock func()
		unlock, err = scope.store.lock(ctx)
		if err != nil {
			break
		}
		latest, e := readRuntimeRecord(scope.store, scope.key)
		if e == nil && (latest.ManualStop || latest.ID != scope.record.ID || latest.Epoch != scope.record.Epoch || latest.Executable != scope.record.Executable) {
			e = errors.New("runtime_inventory_changed")
		}
		prior := latest
		if e == nil {
			// Preserve grants, rotation journal and operator intent. Only the
			// superseded epoch and its generation belong to this transition.
			latest.prepareUpgradeRun()
			e = saveRuntimeRecord(scope.store, scope.key, latest)
		}
		unlock()
		if e != nil {
			err = e
			break
		}
		if latest.RetiredService != "" {
			if err = retireRuntimeService(ctx, scope.store, scope.key, &latest); err != nil {
				break
			}
		}
		scope.record = latest
		drained = append(drained, scope)
		if err = waitRuntimeExit(ctx, scope.store, scope.key, prior); err != nil {
			break
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		var current installProvenance
		if prior.liveID != "" {
			current, err = localUpgradeImage(dest)
		} else {
			current, err = verifiedUpgradeImage(dest)
		}
		if err == nil && current != prior {
			err = errors.New("install_image_changed")
		}
	}
	if err == nil && len(system) != 0 {
		if report == nil {
			report = &runtimeUpdateReport{}
		}
		err = swapSystemUnits(ctx, s, system, dest, candidate, nativeDigest(data), mode, target, report, prior, nil)
		return errors.Join(err, restore(report.InstalledVersion))
	}
	if err == nil {
		err = atomicWrite(dest, data, mode)
	}
	if err != nil {
		return errors.Join(err, restore(""))
	}
	if report != nil {
		report.InstalledVersion = target
		report.installedFileID = imageFileID(dest)
	}
	if len(drained) > 0 {
		err = rememberRuntimeBinary(s, dest)
	} else {
		err = os.Remove(filepath.Join(dir, "manager"))
		if errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	}
	return errors.Join(err, restore(target))
}

func restoreRuntimeScopes(ctx context.Context, drained []runtimeUpdateScope, expected string, report *runtimeUpdateReport) error {
	return resumeDrainedScopes(ctx, drained, expected, report, false)
}

// Restart every local scope before spending the shared recovery budget on
// relay connectivity. Only an authorized system transition may run sudo.
func resumeDrainedScopes(ctx context.Context, drained []runtimeUpdateScope, expected string, report *runtimeUpdateReport, system bool) error {
	type restoredScope struct {
		runtimeUpdateScope
		live        *runtimeLive
		err         error
		verifyRelay bool
	}
	var failures []error
	var restored []restoredScope
	var pending []int
	for _, scope := range drained {
		snapshot := &scope.record
		current, readErr := readRuntimeRecord(scope.store, scope.key)
		if system {
			// A failed launch may already have admitted a new epoch.
			// Re-read the same service before starting its previous image.
			if !scope.systemIntent(current) {
				failures = append(failures, errUpgradeIntent)
				continue
			}
			scope.record = current
		}
		if readErr != nil || scope.systemUnit() != system || current.ManualStop || current.ID != snapshot.ID || current.Epoch != snapshot.Epoch || current.RetiredService != "" || checkUninstallFence(scope.store) != nil {
			failures = append(failures, errUpgradeIntent)
			continue
		}
		if expected != "" {
			scope.version = expected
		}
		// A supervised start updates the snapshot with its admitted epoch.
		var live *runtimeLive
		var err error
		if system {
			live, err = scope.startSystemUnit(ctx)
		} else {
			manager := newRuntimeUserManager(ctx)
			manager.configHome = scope.configHome
			live, err = manager.startDesiredRuntime(ctx, scope.store, scope.key, snapshot)
		}
		verifyRelay := err == nil && live != nil && live.Version == scope.version && scope.relayConnected && !live.RelayConnected
		if verifyRelay {
			pending = append(pending, len(restored))
		}
		restored = append(restored, restoredScope{scope, live, err, verifyRelay})
	}
	for len(pending) > 0 && sleepRuntime(ctx, 100*time.Millisecond) {
		next := pending[:0]
		for _, i := range pending {
			if ctx.Err() != nil {
				break
			}
			s := &restored[i]
			s.live, s.err = observeRuntime(s.store, s.key, s.record)
			if s.err == nil && s.live != nil && s.live.Version == s.version && !s.live.RelayConnected {
				next = append(next, i)
			}
		}
		pending = next
	}
	for _, scope := range restored {
		live := scope.live
		if scope.verifyRelay && (live == nil || !live.RelayConnected) {
			failures = append(failures, errUpgradeRelay)
		}
		if report != nil {
			check := runtimeVersionCheck{ID: scope.record.ID, Relay: "unconfirmed"}
			if live != nil {
				check.IPC = true
				check.RunningVersion = live.Version
				if live.RelayConnected {
					check.Relay = "connected"
				} else if !scope.relayConnected {
					check.Relay = "not_observed"
				}
			}
			report.Scopes = append(report.Scopes, check)
		}
		if scope.err != nil || live == nil || live.Version != scope.version {
			failures = append(failures, errUpgradeLocal)
		}
	}
	return errors.Join(failures...)
}

func (r *runtimeRecord) prepareUpgradeRun() {
	r.Epoch = newRuntimeUUID()
	r.Generation++
	if r.ServiceToken != "" {
		r.RetiredService = r.ServiceToken
		r.ServiceToken = newRuntimeUUID()
		r.Recovery = runtimeRecovery{}
	}
}
