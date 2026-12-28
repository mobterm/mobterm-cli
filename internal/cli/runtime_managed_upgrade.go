package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The ownership index also covers removed temporary stores. Keep those
// pins for uninstall and identity checks if a directory ever reappears.
func exclusiveUpgradeScope(ctx context.Context, s Store, key, bin string) bool {
	owners, err := readScopeOwners(installMetadataDir(bin))
	if err != nil || !registeredScopeCurrent(s, owners[s.Dir]) {
		return false
	}
	for dir := range owners {
		if dir == s.Dir {
			continue
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) || nativeRealParents(dir) != nil {
			return false
		}
	}
	names, err := doctorRecordNames(ctx, filepath.Join(s.Dir, "runtime-v1"), 512, func(n string) bool {
		return strings.HasSuffix(n, ".json")
	})
	if err != nil || !slices.Contains(names, key+".json") {
		return false
	}
	if len(names) == 1 {
		return true
	}
	catalog := doctorReadCatalog(s)
	if catalog.identityErr != nil || catalog.pairsErr != nil || catalog.installation != owners[s.Dir].Installation {
		return false
	}
	for _, name := range names {
		other := strings.TrimSuffix(name, ".json")
		if other != key && (ctx.Err() != nil || !unusedRuntimeOrigin(s, other, catalog)) {
			return false
		}
	}
	return true
}

// A remote Pair can change only the executable used by its own registered
// configuration and API origin. Never adopt an unmanaged installation here.
func eligibleRuntimeUpgrade(ctx context.Context, s Store, key string, r runtimeRecord, bin string, image installProvenance) error {
	return eligibleUpgradeSource(ctx, s, key, r, bin, image, version)
}

func eligibleUpgradeSource(ctx context.Context, s Store, key string, r runtimeRecord, bin string, image installProvenance, sourceVersion string) error {
	scope := runtimeUpdateScope{store: s, key: key, record: r, version: sourceVersion}
	if r.PolicySource == "administrator" || scope.systemUnit() {
		if platformOS != "linux" || os.Geteuid() == 0 || !scope.systemIntent(r) || r.Executable != bin ||
			!verifiedRuntimeManager(bin, image.Hash) {
			return errUpgradeAdministrator
		}
	}
	if r.ManualStop || r.PendingRotation != nil || r.Retirement != nil || r.RetiredService != "" || r.SystemInstallPending ||
		!releaseVersion.MatchString(sourceVersion) || !strings.HasPrefix(image.Generation, ".mobterm-cli-install.") ||
		!sameInstalledPath(bin, r.Executable) || !officialInstallPath(bin) || checkRuntimeInstallerGuard(bin) != nil {
		return errors.New("runtime_upgrade_unavailable")
	}
	if !exclusiveUpgradeScope(ctx, s, key, bin) {
		return errors.New("runtime_shared_installation")
	}
	if scope.systemUnit() {
		// Inspect only the registered service and the two exact permissions.
		// No credential validation, service change or command supplied by a peer.
		enabled, err := serviceEnabled(ctx, r.Definition)
		service := inspectUpgradeService(ctx, scope)
		if err != nil || !enabled || !service.processOnly || !runtimeProcessImage(ctx, service.pid, bin) {
			return errUpgradeAdministrator
		}
		return checkUpgradeUnitPermissions(ctx, runSystemInstallCommand, *r.Definition)
	}
	return nil
}

// An empty array explicitly skips setup. Omitted and null selections fail closed.
func validUpgradeSelection(agents *[]string) bool {
	return agents != nil && *agents != nil && (len(*agents) == 0 || validAgentSelection(*agents))
}

type managedUpgrade struct {
	candidate string
	key       string
	api       API
	frame     lifecycleFrame
	gate      runtimeBusinessGate
	host      *lifecycleHost
}

func runManagedUpgrade(ctx context.Context, s Store, api API, key, bin string, r runtimeRecord, p Pair, image installProvenance, work lifecycleWork, locks imageCommandLocks) lifecycleResult {
	f := work.Frame
	res := lifecycleResult{V: 1, ID: f.ID, State: "failed", Error: "runtime_upgrade_unavailable"}
	if !validUpgradeSelection(f.SelectedAgents) || f.CurrentVersion != version || f.InstallGeneration != image.Generation || !r.Grants[p.PairID].Confirmed {
		return res
	}
	if err := eligibleRuntimeUpgrade(ctx, s, key, r, bin, image); err != nil {
		res.Error = safeCode(err.Error())
		return res
	}
	// The logical operation has already been claimed within its signed
	// deadline. Bound the release transfer separately from that admission.
	run, cancel := context.WithTimeout(ctx, 110*time.Second)
	defer cancel()
	target, ok := releaseTarget(platformOS, platformArch)
	if !ok {
		return res
	}
	release, err := officialRelease(run, f.TargetVersion, nil)
	if err != nil || release.id != f.ReleaseID {
		res.Error = "runtime_upgrade_release_unavailable"
		return res
	}
	binary, err := release.verifiedPackage(run, target.archive(f.TargetVersion), nil)
	if err != nil {
		res.Error = "runtime_upgrade_download_failed"
		return res
	}
	c := newManagementClaim[lifecycleWork](s, api, p, lifecycleJournalKind, f.ID, f.Expires, f)
	deadline, _ := run.Deadline()
	h := upgradeHandoff{V: 1, Key: key, ID: c.id, Request: upgradeRequestDigest(work), Nonce: randomID(),
		Prior: image.Hash, Target: nativeDigest(binary), Deadline: deadline.UnixMilli()}
	return handoffManagedUpgrade(ctx, s, bin, binary, h, f.ID, locks)
}

func (claim *managedUpgrade) apply(ctx, run context.Context, s Store, bin string, binary []byte, image installProvenance) lifecycleResult {
	f := claim.frame
	res := lifecycleResult{V: 1, ID: f.ID, State: "failed"}
	if err := replaceRuntimeBinaryWithClaim(run, s, bin, binary, 0, f.TargetVersion, nil, image, claim, false); err != nil {
		res.Error = safeCode(err.Error())
		return res
	}
	res.State, res.Error, res.Host, res.IntegrationState = "completed", "", claim.host, "unconfirmed"
	if len(*f.SelectedAgents) == 0 {
		res.IntegrationState = "complete"
		return res
	}
	// Only the verified replacement can configure or migrate integrations.
	// A partial hook repair cannot make a successful binary swap disappear.
	if current, err := verifiedUpgradeImage(bin); err == nil && current.Hash == nativeDigest(binary) &&
		current.Generation == image.Generation && claim.host != nil {
		if _, err := claim.authorize(ctx, s, claim.host.Status.Epoch, claim.host.Status.Generation); err == nil {
			res.IntegrationState = upgradeSelectedIntegrations(ctx, bin, f.TargetVersion, *f.SelectedAgents).IntegrationState
		}
	}
	return res
}

// Recheck the original cloud generation. Only an epoch minted by this worker
// while holding registry and configuration control may replace the initial
// epoch. The original envelope is immutable and remains bound to the receipt.
func (u *managedUpgrade) authorize(ctx context.Context, s Store, epoch string, generation int64) (context.Context, error) {
	g := u.gate
	g.Envelope.RunEpoch, g.Envelope.StopGeneration = epoch, generation
	// Budget both GETs and the bounded Retry-After, rounding up to Unix
	// seconds. The worker context still limits the transfer and the grant
	// must be fresh from the start of the successful GET at each claim.
	g.Envelope.Deadline = time.Now().Add(3*runtimeGrantWindow).Unix() + 1
	check := context.WithValue(ctx, runtimeBusinessContextKey{}, &g)
	if err := refreshRuntimeBusinessGrant(check, s, u.api); err != nil {
		return check, err
	}
	return check, runtimeBusinessClaim(check, s)
}

// Unlike a user service, a system unit retains its token and original epoch
// until the next admission. Recheck that exact grant on both sides of stop.
// The leaf lock must never span a manager command or a network call.
func (u *managedUpgrade) lockSystemClaim(ctx context.Context, scope runtimeUpdateScope) (func(), error) {
	check, err := u.authorize(ctx, scope.store, u.frame.Epoch, *u.frame.Generation)
	if err != nil {
		return nil, err
	}
	unlock, err := scope.store.lock(check)
	if err != nil {
		return nil, err
	}
	r, err := readRuntimeRecord(scope.store, scope.key)
	if err != nil || !scope.systemIntent(r) || r.PendingRotation != nil || r.Epoch != scope.record.Epoch || r.Generation != scope.record.Generation {
		unlock()
		return nil, errUpgradeIntent
	}
	if err := runtimeBusinessClaim(check, scope.store); err != nil {
		unlock()
		return nil, err
	}
	if !exclusiveUpgradeScope(check, scope.store, scope.key, r.Executable) {
		unlock()
		return nil, errors.New("runtime_shared_installation")
	}
	return unlock, nil
}

// The caller holds the registry and management locks. Fence the current
// incarnation before waiting for exit. Recovery never restores an old epoch,
// rolls back credentials or grants, or clears an explicit stop.
func (u *managedUpgrade) drain(ctx context.Context, s Store, prior runtimeRecord, initial bool) (runtimeRecord, error) {
	if initial {
		check, err := u.authorize(ctx, s, u.frame.Epoch, *u.frame.Generation)
		if err != nil {
			return prior, err
		}
		ctx = check
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return prior, err
	}
	current, err := readRuntimeRecord(s, u.key)
	if err == nil && (current.ID != prior.ID || current.Installation != prior.Installation || current.Epoch != prior.Epoch ||
		current.Generation != prior.Generation || current.ServiceToken != prior.ServiceToken || current.RetiredService != "" ||
		current.ManualStop || checkUninstallFence(s) != nil) {
		err = errors.New("runtime_intent_changed")
	}
	if err == nil && initial {
		err = runtimeBusinessClaim(ctx, s)
	}
	if err == nil {
		current.prepareUpgradeRun()
		err = saveRuntimeRecord(s, u.key, current)
	}
	unlock()
	if err != nil {
		return prior, err
	}
	if err = retireRuntimeService(ctx, s, u.key, &current); err != nil {
		return current, err
	}
	return current, waitRuntimeExit(ctx, s, u.key, prior)
}

func (u *managedUpgrade) swap(ctx context.Context, s Store, bin string, prior installProvenance, scope runtimeUpdateScope, binary []byte, candidate string) error {
	if scope.record.Epoch != u.frame.Epoch || scope.record.Generation != *u.frame.Generation ||
		scope.record.ID != u.frame.Runtime || scope.record.Installation != u.frame.Installation {
		return errUpgradeIntent
	}
	// Freeze the set of registered configuration owners while the registry
	// and lifecycle control locks exclude other launches and transitions.
	unlock, err := lockFile(ctx, filepath.Join(installMetadataDir(bin), ".scopes-lock"))
	if err != nil {
		return err
	}
	defer unlock()
	if err := eligibleUpgradeSource(ctx, s, u.key, scope.record, bin, prior, u.frame.CurrentVersion); err != nil {
		return err
	}
	old, mode, err := secureReadWithMode(bin, 64<<20)
	if err != nil || nativeDigest(old) != prior.Hash || !sameImageNode(prior.FileID, imageFileID(bin)) {
		return errors.New("install_image_changed")
	}
	if scope.systemUnit() {
		// Keep the administrator-owned definition, enablement and token intact.
		// Only the user-owned executable and installation record are exchanged.
		units := []runtimeUpdateScope{scope}
		if err := authorizeSystemUpgrade(ctx, runSystemInstallCommand, units); err != nil {
			return err
		}
		return swapSystemUnits(ctx, s, units, bin, candidate, nativeDigest(binary), mode, u.frame.TargetVersion, &runtimeUpdateReport{}, prior, u)
	}
	current, err := u.drain(ctx, s, scope.record, true)
	if err != nil {
		if current.Epoch == scope.record.Epoch {
			return err
		}
		// A stop can time out after the new epoch has been committed.
		// Finish retiring that exact token before attempting restoration.
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
		defer cancel()
		if retireRuntimeService(recovery, s, u.key, &current) != nil || waitRuntimeExit(recovery, s, u.key, scope.record) != nil ||
			restoreRuntimeScopes(recovery, []runtimeUpdateScope{{store: s, key: u.key, record: current, version: u.frame.CurrentVersion, relayConnected: true}}, "", nil) != nil {
			return errors.New("runtime_upgrade_rollback_unconfirmed")
		}
		return errors.New("runtime_upgrade_rolled_back")
	}
	hash := nativeDigest(binary)
	// The post-drain check covers revocation while waiting for the old process.
	if err = eligibleUpgradeSource(ctx, s, u.key, current, bin, prior, u.frame.CurrentVersion); err == nil {
		err = u.install(ctx, s, bin, current, prior, binary, hash, mode)
	}
	run := []runtimeUpdateScope{{store: s, key: u.key, record: current, version: u.frame.CurrentVersion, relayConnected: true}}
	if err == nil {
		boot, cancel := context.WithTimeout(ctx, 12*time.Second)
		err = restoreRuntimeScopes(boot, run, u.frame.TargetVersion, nil)
		cancel()
		if err == nil {
			u.host, err = u.verify(ctx, s, bin, current, hash)
		}
	}
	if err == nil {
		return nil
	}
	// Only this transaction's image may be removed during recovery. Preserve a
	// concurrent replacement and report an unconfirmed outcome instead.
	recoverCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 25*time.Second)
	defer cancel()
	if u.rollback(recoverCtx, s, bin, current, prior, old, hash, mode) != nil {
		return errors.New("runtime_upgrade_rollback_unconfirmed")
	}
	return errors.New("runtime_upgrade_rolled_back")
}

func (u *managedUpgrade) install(ctx context.Context, s Store, bin string, current runtimeRecord, prior installProvenance, data []byte, hash string, mode os.FileMode) error {
	image, err := verifiedUpgradeImage(bin)
	if err != nil || image != prior {
		return errors.New("install_image_changed")
	}
	check, err := u.authorize(ctx, s, current.Epoch, current.Generation)
	if err != nil {
		return err
	}
	unlock, err := s.lock(check)
	if err != nil {
		return err
	}
	defer unlock()
	if err = runtimeBusinessClaim(check, s); err != nil {
		return err
	}
	if !exclusiveUpgradeScope(check, s, u.key, bin) {
		return errors.New("runtime_shared_installation")
	}
	if !sameImageNode(prior.FileID, imageFileID(bin)) {
		return errors.New("install_image_changed")
	}
	if err = atomicWrite(bin, data, mode); err != nil {
		return err
	}
	if err = recordUpgradeImage(bin, prior, hash, imageFileID(bin)); err != nil {
		return err
	}
	return rememberRuntimeBinary(s, bin)
}

func (u *managedUpgrade) verify(ctx context.Context, s Store, bin string, prior runtimeRecord, hash string) (*lifecycleHost, error) {
	image, err := verifiedUpgradeImage(bin)
	if err != nil || image.Hash != hash || image.Generation != u.frame.InstallGeneration {
		return nil, errors.New("install_image_changed")
	}
	r, err := readRuntimeRecord(s, u.key)
	if err != nil || r.ID != prior.ID || r.Installation != prior.Installation || r.Generation < prior.Generation ||
		r.ManualStop || r.ServiceToken != prior.ServiceToken || r.Epoch == u.frame.Epoch {
		return nil, errors.New("runtime_intent_changed")
	}
	live, err := observeRuntime(s, u.key, r)
	if err != nil || live == nil || live.Version != u.frame.TargetVersion || !live.RelayConnected {
		return nil, errors.New("runtime_running_version_unconfirmed")
	}
	status := runtimeProjection(ctx, s, u.key, r, live, false)
	status.InstalledVersion = u.frame.TargetVersion
	setRuntimeServiceLevel(ctx, s, u.key, r, &status)
	if prior.Definition != nil && prior.Definition.System {
		scope := runtimeUpdateScope{store: s, key: u.key, record: prior}
		if !scope.systemIntent(r) || r.Generation <= prior.Generation || status.ServiceLevel != "boot" ||
			!verifiedRuntimeManager(bin, hash) {
			return nil, errUpgradeLocal
		}
		status.SupervisionBackend = "systemd"
	} else if r.DisabledSystem != nil {
		status.SupervisionBackend = "systemd"
	} else {
		status.SupervisionBackend = runtimeSupervisionBackend(ctx)
	}
	return &lifecycleHost{status, bin, platformOS + "/" + platformArch, image.Generation, true}, nil
}

func (u *managedUpgrade) rollback(ctx context.Context, s Store, bin string, staged runtimeRecord, prior installProvenance, old []byte, hash string, mode os.FileMode) error {
	r, err := readRuntimeRecord(s, u.key)
	if err != nil || r.ID != staged.ID || r.ManualStop || r.ServiceToken != staged.ServiceToken || r.Installation != staged.Installation ||
		r.Generation < staged.Generation || checkUninstallFence(s) != nil {
		return errors.New("runtime_intent_changed")
	}
	actual, err := runtimeBinaryDigest(bin)
	if err != nil || actual != hash && actual != prior.Hash {
		return errors.New("install_image_changed")
	}
	if actual == hash {
		r, err = u.drain(ctx, s, r, false)
		if err != nil {
			return err
		}
		image, err := readInstallProvenance(bin)
		if err != nil || image.Generation != prior.Generation || image.Hash != hash && image != prior {
			return errors.New("install_image_changed")
		}
		if err = atomicWrite(bin, old, mode); err != nil {
			return err
		}
		if err = recordUpgradeImage(bin, image, prior.Hash, imageFileID(bin)); err != nil {
			return err
		}
		if err = rememberRuntimeBinary(s, bin); err != nil {
			return err
		}
	}
	if restored, err := verifiedUpgradeImage(bin); err != nil || restored.Hash != prior.Hash || restored.Generation != prior.Generation {
		return errors.New("install_image_changed")
	}
	return restoreRuntimeScopes(ctx, []runtimeUpdateScope{{store: s, key: u.key, record: r, version: u.frame.CurrentVersion, relayConnected: true}}, "", nil)
}
