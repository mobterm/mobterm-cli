package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

func nativeComponent(status, reason string) reconcileComponent {
	result := reconcileComponent{Component: "adapter", Status: status, Reason: reason, Activation: "unknown"}
	if reason == "pending_conflict" {
		return result.withDiagnostic("pending_operation_conflict", "transaction")
	}
	if status == "updated" {
		result.Activation = "restart_required"
	}
	return result
}

func nativeMigrationFailure(err error) reconcileComponent {
	switch {
	case errors.Is(err, errAdapterDisabled):
		return nativeComponent("attention", "disabled").withDiagnostic("user_disabled", "agent_settings")
	case errors.Is(err, errAdapterSettings):
		return nativeComponent("attention", "ownership_conflict").withError(err, "agent_settings", "enablement_unconfirmed")
	default:
		return nativeComponent("attention", "write_failed").withError(err, "agent_config", "")
	}
}

func reconcileNative(ctx context.Context, s Store, agent, executable string, probe agentProbe, check bool) reconcileComponent {
	return reconcileNativeAuthorized(ctx, s, agent, executable, probe, check, nil)
}

func reconcileNativeAuthorized(ctx context.Context, s Store, agent, executable string, probe agentProbe, check bool, authorize func(nativeReconcilePlan) bool) reconcileComponent {
	return reconcileNativeMode(ctx, s, agent, executable, probe, check, false, authorize)
}

func reconcileNativeMode(ctx context.Context, s Store, agent, executable string, probe agentProbe, check, all bool, authorize func(nativeReconcilePlan) bool) reconcileComponent {
	if probe.status != probeOK || probe.reason != "" {
		return nativeComponent("skipped", "unsupported")
	}
	path, err := nativeConfigPath(agent)
	if err != nil {
		return nativeComponent("attention", "ownership_conflict")
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nativeComponent("attention", "ownership_conflict")
	}
	initial, result := planNativeMode(ctx, s, agent, path, executable, all)
	if check || result.Status != "available" {
		return result
	}

	if err := nativeMigrationNode(filepath.Join(s.Dir, ".lock")); err != nil {
		return nativeComponent("attention", "ownership_conflict").withError(err, "installation", "record_read_failed")
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return nativeComponent("attention", "write_failed")
	}
	defer unlock()
	if checkUninstallFence(s) != nil {
		return nativeComponent("attention", "write_failed").withDiagnostic("maintenance_in_progress", "installation")
	}
	if disabled, err := integrationOptedOut(s, agent); err != nil {
		return nativeComponent("attention", "ownership_conflict").withError(err, "ownership_record", "record_read_failed")
	} else if disabled {
		return nativeComponent("attention", "disabled").withDiagnostic("user_disabled", "agent_settings")
	}
	if extensionAdapter(agent) {
		unlock, e := lockUserConfig(ctx, path)
		if e != nil {
			return nativeComponent("attention", "write_failed")
		}
		defer unlock()
	}

	plan, result := planNativeMode(ctx, s, agent, path, executable, all)
	if result.Status != "available" {
		return result
	}
	if agent == "opencode" && plan.file.Identity.Target != initial.file.Identity.Target {
		return nativeComponent("attention", "ownership_conflict").withDiagnostic("config_root_changed", "agent_config")
	}
	if authorize != nil && !authorize(plan) {
		return nativeComponent("attention", "plan_stale")
	}
	if err = plan.apply(ctx, s); err != nil {
		return nativeMigrationFailure(err)
	}
	if plan.recovering && authorize == nil {
		// An earlier compatible transaction can finish with an old revision
		// or without the current host token. Compare the committed state again.
		plan, result = planNativeMode(ctx, s, agent, path, executable, all)
		if result.Status == "available" {
			if err = plan.apply(ctx, s); err != nil {
				return nativeMigrationFailure(err)
			}
		} else if result.Status != "current" {
			return result
		}
	}
	updated := nativeComponent("updated", "updated")
	updated.Enablement = result.Enablement
	return updated
}

type nativeReconcilePlan struct {
	next           nativeHookRecord
	files          map[string][]byte
	config, result []byte
	file           hookFileChange
	recovering     bool
}

func (p nativeReconcilePlan) apply(ctx context.Context, s Store) error {
	if !p.recovering && p.next.HostToken == "" {
		p.next.HostToken = randomID()
		files, _, err := p.next.renderAssets(s, p.next.Agent, p.next.Path, p.next.Executable, p.next.HostToken)
		if err != nil {
			return err
		}
		p.files = files
		for path, data := range files {
			file := p.next.Files[path]
			file.SHA = nativeDigest(data)
			p.next.Files[path] = file
		}
	}
	if p.next.ClaudeSkill {
		for name, file := range p.next.Files {
			if file.PreviousSHA == "" {
				if err := nativeRealParents(name); err != nil {
					return err
				}
				if err := ensureDir(filepath.Dir(name), false); err != nil {
					return err
				}
			}
		}
	}
	return commitNativeInstall(ctx, s, p.next, p.files, p.config, p.result, p.file, p.recovering)
}

// Credentials in Mobterm-owned adapter files and private locks must stay
// private. Their containing Agent directory can be shared by the user.
func nativeMigrationNode(path string) error {
	if err := nativeRealParents(path); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	owner, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() {
		return diagnosticError("unsafe_file_type", errors.New("unexpected migration file type"))
	}
	if !ok || owner.Uid != uint32(os.Geteuid()) {
		return diagnosticError("unsafe_owner", errors.New("unsafe migration file owner"))
	}
	if info.Mode().Perm()&0077 != 0 {
		return diagnosticError("unsafe_permissions", errors.New("unsafe migration file permissions"))
	}
	return nil
}

// Read all evidence before preparing any intent. A committed record proves
// only matching bytes still present. Missing files may be created solely when
// an existing install journal proves that absence was its recorded pre-state.
func planNativeReconcile(ctx context.Context, s Store, agent, path, executable string) (nativeReconcilePlan, reconcileComponent) {
	return planNativeMode(ctx, s, agent, path, executable, false)
}

func planNativeMode(ctx context.Context, s Store, agent, path, executable string, all bool) (nativeReconcilePlan, reconcileComponent) {
	var p nativeReconcilePlan
	conflict := nativeComponent("attention", "ownership_conflict")
	pendingConflict := nativeComponent("attention", "pending_conflict")
	found, err := reconcileCandidate(s, agent, "adapter")
	if err != nil {
		return p, conflict.withError(err, "ownership_record", "record_read_failed")
	}
	if !found {
		return p, nativeComponent("skipped", "unmanaged")
	}
	var r nativeHookRecord
	if err := s.readJSON(nativeRecordName(agent), &r); err != nil {
		return p, conflict.withError(err, "ownership_record", "record_read_failed")
	}
	if r.Pending != "" {
		conflict = pendingConflict
	}
	if nativeValidateRecord(s, r, agent) != nil || r.Revision > nativeAdapterRevision ||
		(r.HostToken != "" && !opaqueID.MatchString(r.HostToken)) {
		return p, conflict.withDiagnostic("record_invalid", "ownership_record")
	}
	if !sameAgentConfigPath(agent, path, r.Path) {
		return p, conflict.withDiagnostic("config_root_changed", "agent_config")
	}
	if executable != r.Executable {
		return p, conflict.withDiagnostic("cli_path_changed", "installation")
	}
	path = r.Path
	if r.ConfigGuard != nil {
		if _, err := r.ConfigGuard.state(); err != nil {
			return p, pendingConflict
		}
	}
	// Reconciliation has no authority to uninstall. An unfinished uninstall
	// is left for the explicit operation which originally requested removal.
	if r.Pending == "uninstall" || (r.ReconcileVersion != "" && r.ReconcileVersion != version) {
		return p, pendingConflict
	}
	enablement, err := nativeUpdateSettings(ctx, agent, path)
	if err != nil {
		if ctx.Err() != nil {
			return p, conflict
		}
		return p, nativeMigrationFailure(err)
	}
	p.recovering = r.Pending == "install"
	p.next = r
	changed := p.recovering || r.Revision != nativeAdapterRevision
	if !p.recovering {
		p.next.Revision = nativeAdapterRevision
		p.next.Pending = "install"
		p.next.ReconcileVersion = version
		p.next.ReferenceRequired = true
		p.next.Files = make(map[string]nativeOwnedFile, len(r.Files))
		if r.HostToken == "" {
			// Never create a host credential merely to perform a check. Mark it
			// as needed; apply renders the final targets under both locks.
			changed = true
		}
	}
	p.files, _, err = r.renderAssets(s, agent, path, executable, r.HostToken)
	if err != nil {
		return p, conflict
	}
	missing := 0
	for asset, file := range r.Files {
		if !bodyHashPattern.MatchString(file.SHA) || (file.PreviousSHA != "" && (!p.recovering || !bodyHashPattern.MatchString(file.PreviousSHA))) {
			return p, conflict.withDiagnostic("record_invalid", "ownership_record")
		}
		target := nativeDigest(p.files[asset])
		if p.recovering && target != file.SHA {
			return p, pendingConflict
		}
		data, exists, _, err := nativeRead(asset)
		if err != nil {
			return p, conflict.withError(err, "owned_asset", "config_read_failed")
		}
		if !exists && !p.recovering {
			missing++
			continue
		}
		if err := nativeMigrationNode(asset); err != nil {
			return p, conflict.withError(err, "owned_asset", "config_read_failed")
		}
		if !nativeAllowed(data, exists, file, r.Pending) {
			return p, conflict.withDiagnostic("managed_semantics_changed", "owned_asset")
		}
		if !p.recovering {
			p.next.Files[asset] = nativeOwnedFile{SHA: target, PreviousSHA: file.SHA}
			changed = changed || target != file.SHA
		}
	}
	if agent == "opencode" {
		p.config, p.file, err = readHookFile(path)
		if err != nil {
			return p, conflict.withError(err, "agent_config", "config_read_failed")
		}
		if err := nativeOtherOpenCodeInstallation(ctx, p.config, r.Reference); err != nil {
			return p, conflict.withError(err, "agent_config", "")
		}
		p.result, err = editNativePlugin(p.config, r.Reference, "install", true, p.recovering && !r.ReferenceRequired)
		if errors.Is(err, errNativeReferenceRemoved) {
			if missing == len(r.Files) {
				return p, nativeComponent("skipped", "unmanaged")
			}
			return p, nativeComponent("attention", "disabled").withDiagnostic("managed_component_removed", "agent_config")
		}
		if err != nil {
			return p, conflict.withError(err, "agent_config", "")
		}
		if p.recovering && r.ConfigGuard == nil && !bytes.Equal(p.config, p.result) {
			if err := legacyConfigRoute(path); err != nil {
				return p, pendingConflict
			}
		}
	}
	if missing != 0 {
		if missing == len(r.Files) && agent != "opencode" {
			return p, nativeComponent("skipped", "unmanaged")
		}
		return p, nativeComponent("attention", "disabled").withDiagnostic("managed_component_removed", "owned_asset")
	}
	// Early Claude integrations shipped a private --plugin-dir copy only.
	// Keep that verified path for existing launches and add the auto-loaded
	// skill to the same upgrade journal, without adopting any existing files.
	if all && agent == "claude" && !p.recovering && !r.ClaudeSkill {
		if e := checkNewClaudeSkill(path); e != nil {
			return p, conflict.withDiagnostic("ownership_ambiguous", "owned_asset")
		}
		p.next.ClaudeSkill = true
		files, _, e := p.next.renderAssets(s, agent, path, executable, r.HostToken)
		if e != nil {
			return p, conflict
		}
		for name, data := range files {
			if _, old := r.Files[name]; !old {
				p.files[name] = data
				p.next.Files[name] = nativeOwnedFile{SHA: nativeDigest(data)}
			}
		}
		changed = true
	}
	row := nativeComponent("current", "current")
	if changed {
		row = nativeComponent("available", "template_changed")
	}
	row.Enablement = enablement
	return p, row
}
