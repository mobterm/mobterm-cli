package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"
)

type uninstallConfirm struct {
	RetireRoutes bool   `json:"retire_routes,omitempty"`
	V            int    `json:"v"`
	Mode         string `json:"mode"`
	Operation    string `json:"operation_id"`
	Digest       string `json:"plan_digest"`
	Confirm      bool   `json:"confirm"`
	AllowPartial bool   `json:"allow_partial,omitempty"`
}

func (q uninstallConfirm) valid() bool {
	return q.V == 1 && (q.Mode == "standard" || q.Mode == "purge") && notificationUUID.MatchString(q.Operation) && bodyHashPattern.MatchString(q.Digest) && q.Confirm
}

func runUninstall(s Store, args []string, in io.Reader, out, diag io.Writer) int {
	var retireRoutes, dry, purge, asJSON, framed, cancelPending, cancelStatus, allowPartial bool
	var resume string
	f, err := flags("uninstall", args, func(f *flag.FlagSet) {
		f.BoolVar(&cancelPending, "cancel-pending", false, "")
		f.BoolVar(&cancelStatus, "cancel-status", false, "")
		f.BoolVar(&allowPartial, "allow-partial", false, "")
		f.BoolVar(&retireRoutes, "retire-routes", false, "")
		f.BoolVar(&dry, "dry-run", false, "")
		f.BoolVar(&purge, "purge", false, "")
		f.BoolVar(&asJSON, "json", false, "")
		f.StringVar(&resume, "resume", "", "")
		f.BoolVar(&framed, "stdin-frame", false, "")
	})
	if err != nil || f.NArg() != 0 || (cancelPending || cancelStatus) && (!framed || cancelPending == cancelStatus) || framed && (!asJSON || dry || purge || resume != "" || allowPartial || retireRoutes) || resume != "" && !notificationUUID.MatchString(resume) {
		fmt.Fprintln(diag, "Invalid uninstall arguments. See uninstall --help.")
		return 1
	}
	bin, err := runningInstallImage()
	if err != nil {
		return 1
	}
	base, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(base, 60*time.Second)
	defer cancel()
	if cancelPending || cancelStatus {
		return runPlanCancellation(ctx, bin, cancelPending, in, out)
	}
	mode := "standard"
	if purge {
		mode = "purge"
	}
	retirementSpecified := false
	f.Visit(func(option *flag.Flag) {
		if option.Name == "retire-routes" {
			retirementSpecified = true
		}
	})
	if !retirementSpecified {
		retireRoutes = !asJSON
	}
	q := uninstallConfirm{V: 1, RetireRoutes: retireRoutes, Mode: mode, Operation: newRuntimeUUID(), AllowPartial: allowPartial || !asJSON}
	if framed {
		q = uninstallConfirm{}
		var raw json.RawMessage
		if readStrictFrame(ctx, in, &raw, 2048) != nil || decodeQuickResultObject(raw, &q) != nil || !q.valid() {
			fmt.Fprintln(diag, "Invalid uninstall confirmation frame.")
			return 1
		}
	} else {
		if resume != "" {
			var prior uninstallPlan
			if readInstallJSON(filepath.Join(installMetadataDir(bin), uninstallReceipt), 64<<10, &prior) != nil || prior.Binary != bin || prior.Operation != resume || !slices.Contains([]string{"running", "partial", "ready_to_remove"}, prior.State) {
				fmt.Fprintln(diag, "No matching interrupted operation.")
				return 1
			}
			if retirementSpecified && retireRoutes != prior.RetireRoutes {
				fmt.Fprintln(diag, "Resume the original uninstall scope.")
				return 1
			}
			q.RetireRoutes = prior.RetireRoutes
			q.Mode = prior.Mode
			mode = prior.Mode
			q.Operation = prior.Operation
		}
		p := previewUninstallConfirmation(ctx, s, bin, q)
		if dry {
			printUninstall(out, p.uninstallPlan, asJSON)
			return 0
		}
		f, ok := in.(*os.File)
		if asJSON || !ok || !term.IsTerminal(int(f.Fd())) {
			fmt.Fprintln(diag, "Use --dry-run --json to preview. Execution requires terminal confirmation or a confirmed --stdin-frame --json plan.")
			return 1
		}
		printUninstall(out, p.uninstallPlan, false)
		if len(p.Blockers) > 0 {
			return 2
		}
		if ctx.Err() != nil {
			fmt.Fprintln(diag, "Preview interrupted. Review the plan again.")
			return 1
		}
		cancel()
		fmt.Fprintf(out, "Type %s to confirm the plan: ", mode)
		if !confirmTerminalUninstall(base, in, mode) {
			fmt.Fprintln(out, "Cancelled.")
			return 0
		}
		// Time spent reading the preview must not consume the execution
		// budget. Recheck the frozen digest under the installation lock.
		ctx, cancel = context.WithTimeout(base, 60*time.Second)
		defer cancel()
		q.Confirm = true
		q.Digest = p.Digest
	}
	result := executeUninstall(ctx, s, bin, q)
	printUninstall(out, result, asJSON)
	switch result.State {
	case "standard_removed", "purged":
		return 0
	case "blocked", "partial", "plan_changed":
		return 2
	}
	return 1
}

func confirmTerminalUninstall(ctx context.Context, in io.Reader, mode string) bool {
	// A terminal read can stay blocked after SIGINT is caught. Cancellation
	// exits the command without waiting for another line or using late input.
	answer := make(chan bool, 1)
	go func() {
		line, err := bufio.NewReader(io.LimitReader(in, 64)).ReadString('\n')
		answer <- err == nil && strings.TrimSpace(line) == mode
	}()
	select {
	case ok := <-answer:
		return ok && ctx.Err() == nil
	case <-ctx.Done():
		return false
	}
}

func printUninstall(out io.Writer, p uninstallPlan, asJSON bool) {
	if asJSON {
		printJSON(out, p)
		return
	}
	fmt.Fprintf(out, "Uninstall %s (%s)\nExecutable: %s\nReceipt: %s\n", p.Mode, p.State, terminalText(p.Binary), terminalText(p.Receipt))
	for _, v := range []struct {
		label  string
		values []string
	}{{"Configurations", p.Configs}, {"Installations", p.Installations}, {"Pairs", p.Pairs}, {"API origins", p.Origins}, {"Runtimes", p.Runtimes}, {"Running runtimes", p.Running}, {"Outstanding jobs", p.ActiveJobs}, {"Supervised services", p.Services}, {"Integrations", p.Hooks}, {"Retained", p.Retained}, {"Blockers", p.Blockers}, {"Completed steps", p.Steps}} {
		if len(v.values) > 0 {
			fmt.Fprintf(out, "%s: %s\n", v.label, terminalText(strings.Join(v.values, ", ")))
		}
	}
	if p.RequiresSystemRemoval {
		fmt.Fprintln(out, "This plan uses sudo -n to stop, disable and remove the listed systemd system services, including disabled registrations.")
	}
	if len(p.Retirements) > 0 {
		fmt.Fprintln(out, "Removing this installation withdraws remote management for all Pairs on these runtime routes. A retained installation keeps its routes. Notification pairing stays in place.")
		for _, route := range p.Retirements {
			fmt.Fprintf(out, "  %s %s (%s)\n", terminalText(route.APIURL), terminalText(route.RuntimeID), route.State)
		}
	}
	if p.Mode == "purge" {
		fmt.Fprintln(out, "Purge irreversibly deletes verified local data. Revoke active pairs from the app first.")
	}
	if len(p.Blockers) > 0 {
		fmt.Fprintln(out, "Resolve the listed items, then preview again. For unmanaged installs, follow the manual uninstall guide.")
	}
	if p.State == "partial" && !p.retainedInstallation() && notificationUUID.MatchString(p.Operation) {
		fmt.Fprintf(out, "Preview remaining work with mobterm-cli uninstall --resume %s --dry-run\n", p.Operation)
	}
}

func executeUninstall(ctx context.Context, s Store, bin string, q uninstallConfirm) uninstallPlan {
	return executeUninstallWithClient(ctx, s, bin, q, runtimeHTTPClient(s))
}

func lockUninstallFence(ctx context.Context, cfg Store, purge bool) (func(), error) {
	unlock, err := cfg.lock(ctx)
	if err != nil || !purge {
		return unlock, err
	}
	// Endpoint writers check the fence under their own lock. Drain them after
	// taking the store lock and publish the fence before admitting another.
	// Create this inode only for a new purge, never when resuming a journal.
	release, err := lockFileWait(ctx, filepath.Join(cfg.Dir, endpointLock), true)
	if err != nil {
		unlock()
		return nil, err
	}
	return func() { release(); unlock() }, nil
}

func executeUninstallWithClient(ctx context.Context, s Store, bin string, q uninstallConfirm, client *http.Client) uninstallPlan {
	p := previewUninstallConfirmation(ctx, s, bin, q)
	reject := func(state, code string) uninstallPlan {
		p.State = state
		if code != "" {
			p.block(code)
		}
		return p.uninstallPlan
	}
	if !q.valid() {
		return reject("blocked", "invalid_confirmation")
	}
	if ctx.Err() != nil {
		return reject("blocked", "cancelled")
	}
	if len(p.Blockers) > 0 {
		return reject("blocked", "")
	}
	meta := installMetadataDir(bin)
	d, err := openInstallDirectory(meta)
	if err != nil {
		return reject("blocked", "install_record_unavailable")
	}
	defer d.Close()
	if syscall.Flock(int(d.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return reject("blocked", "active_command")
	}
	dir, release, err := lockRuntimeRegistry(ctx, bin)
	if err != nil {
		return reject("blocked", "lifecycle_busy")
	}
	defer release()
	if checkRuntimeInstallerGuard(bin) != nil {
		return reject("blocked", "installer_active")
	}
	p = previewUninstallConfirmation(ctx, s, bin, q)
	if p.Digest != q.Digest {
		return reject("plan_changed", "impact_changed")
	}
	if len(p.Blockers) > 0 {
		return reject("blocked", "")
	}
	if p.releaseOnly {
		return finishRetainedUninstall(ctx, p.uninstallPlan)
	}
	live, err := liveRuntimeInventory(ctx, dir)
	if err != nil {
		return reject("blocked", "runtime_unverified")
	}
	for _, v := range live {
		if !slices.ContainsFunc(p.runtimes, func(r uninstallRuntime) bool {
			return sameInstallScope(r.s.Dir, v.store.Dir) && r.record.ID == v.record.ID
		}) {
			return reject("blocked", "unknown_runtime_scope")
		}
	}
	configs := []Store{}
	for _, cfg := range p.stores {
		path := cfg.Dir
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			continue
		}
		configs = append(configs, cfg)
		if slices.ContainsFunc(p.runtimes, func(r uninstallRuntime) bool { return r.s == cfg }) {
			unlock, e := lockFile(ctx, filepath.Join(path, "runtime-v1", ".control"))
			if e != nil {
				return reject("blocked", "runtime_control_busy")
			}
			defer unlock()
		}
	}
	persist := func(state string) error {
		p.State = state
		raw, err := json.Marshal(p.uninstallPlan)
		if err != nil || len(raw) > 48<<10 {
			return errors.New("receipt_capacity")
		}
		return atomicWrite(p.Receipt, raw, 0600)
	}
	fail := func(code string) uninstallPlan {
		p.block(code)
		if persist("partial") != nil {
			p.State = "unknown"
		}
		return p.uninstallPlan
	}
	if g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate); ok {
		if g.Capability != runtimeLifecycleCapability || q.Mode != "standard" || !q.RetireRoutes || !ownsUninstallScope(s, g, p) {
			return reject("blocked", "runtime_shared_installation")
		}
		if err := refreshRuntimeBusinessGrant(ctx, s, API{Client: client}); err != nil {
			return reject("blocked", "runtime_cloud_grant_unconfirmed")
		}
		unlock, err := s.lock(ctx)
		if err != nil {
			return reject("blocked", "configuration_busy")
		}
		err = runtimeBusinessClaim(ctx, s)
		unlock()
		if err != nil {
			return reject("blocked", "runtime_capability_not_authorized")
		}
	}
	// A rejected privilege check must leave the installation usable. Do this
	// only after verifying the confirmation and any online grant.
	if p.purge == nil {
		for _, r := range p.runtimes {
			if err := r.removeSystemRegistration(ctx, p.versions, true); err != nil {
				return reject("blocked", safeCode(err.Error()))
			}
		}
	}
	if ctx.Err() != nil {
		return reject("blocked", "cancelled")
	}
	if p.purge == nil {
		// Installer checks this marker while holding the same directory lock.
		// It survives a crash and prevents an accidental reinstall mid-operation.
		if err := atomicWrite(filepath.Join(meta, "maintenance"), []byte(q.Operation+"\n"), 0600); err != nil {
			return reject("blocked", "maintenance_unavailable")
		}
		if err := persist("running"); err != nil {
			return fail("receipt_unavailable")
		}
		for _, cfg := range configs {
			unlock, e := lockUninstallFence(ctx, cfg, q.Mode == "purge")
			if e != nil {
				return fail("configuration_busy")
			}
			e = cfg.writeJSON(uninstallFence, maintenanceFence{p.Binary, p.InstallGeneration, q.Operation})
			unlock()
			if e != nil {
				return fail("fence_unavailable")
			}
		}
		// Include work accepted by another already-running CLI up to the final
		// per-store fence. Checking again is essential even under the binary lock.
		recheck := inventoryUninstallPlan(ctx, s, bin, q.Mode, q.Operation, q.AllowPartial)
		if recheck.scopeDigest != p.scopeDigest || len(recheck.Blockers) > 0 {
			return fail("impact_changed")
		}
		p.Steps = append(p.Steps, "admission_stopped")
		if persist("running") != nil {
			return fail("receipt_unavailable")
		}
		for _, r := range p.runtimes {
			if r.record.ManualStop && r.record.RetiredService == "" && r.record.ServiceToken == "" && r.record.DisabledSystem == nil && r.record.SupervisionRevision == "" && !slices.Contains(p.Running, r.record.ID) {
				continue
			}
			if err := r.removeSystemRegistration(ctx, p.versions, false); err != nil {
				return fail("runtime_service_removal_unconfirmed")
			}
			if err := stopRuntimeForMaintenance(ctx, r.s, r.key, r.record); err != nil {
				return fail("runtime_stop_unconfirmed")
			}
		}
		p.Steps = append(p.Steps, "runtimes_stopped")
		for _, h := range p.hooks {
			cfg := Store{h.dir}
			if h.native {
				err = changeNativeHooksConfirmed(ctx, cfg, h.agent, "uninstall", h.path, h.executable, false, &h.input)
			} else {
				err = changeClassicHooksConfirmed(ctx, cfg, h.agent, "uninstall", h.path, h.executable, false, &h.input)
			}
			if err != nil {
				if !p.AllowPartial {
					return fail("hook_cleanup_incomplete")
				}
				p.retainedHooks = true
				p.Retained = append(p.Retained, h.agent+" "+h.path+": hook_cleanup_incomplete")
				continue
			}
			if p.AllowPartial {
				p.Steps = append(p.Steps, "removed "+h.agent+" "+h.path)
			}
		}
		if p.retainedHooks {
			if !slices.Contains(p.Retained, "binary") {
				p.Retained = append(p.Retained, "binary", "required_configuration")
			}
			p.Steps = append(p.Steps, "releasing_fences")
			if persist("partial") != nil {
				return fail("receipt_unavailable")
			}
			return finishRetainedUninstall(ctx, p.uninstallPlan)

		}
		if len(p.Retirements) > 0 {
			if err := settleUninstallRoutes(ctx, &p, client, persist); err != nil {
				return fail(err.Error())
			}
			p.Steps = append(p.Steps, "runtime_routes_retired")
		}
		p.Steps = append(p.Steps, "integrations_removed")
		if persist("running") != nil {
			return fail("receipt_unavailable")
		}
	}
	// Existing receipt/worker finish paths still own their store locks. Pin
	// the final inventories through the unlink so they cannot race our checks.
	for _, cfg := range configs {
		unlock, e := cfg.lock(ctx)
		if e != nil {
			return fail("configuration_busy")
		}
		defer unlock()
	}
	live, err = liveRuntimeInventory(ctx, dir)
	if err != nil || len(live) > 0 {
		return fail("runtime_stop_unconfirmed")
	}
	if p.purge == nil {
		last := inventoryUninstallPlan(ctx, s, bin, q.Mode, q.Operation, q.AllowPartial)
		if len(last.Blockers) > 0 || last.retainedHooks || len(last.hooks) > 0 || !slices.Equal(last.Pairs, p.Pairs) || !slices.Equal(last.Installations, p.Installations) || !slices.Equal(last.Configs, p.Configs) {
			return fail("residual_dependencies")
		}
		if q.Mode == "purge" {
			for path, stamp := range last.remove {
				before, ok := p.remove[path]
				ownRuntimeChange := slices.ContainsFunc(p.runtimes, func(r uninstallRuntime) bool { return path == runtimeStateFile(r.s, r.key) })
				if !ok || before != stamp && !ownRuntimeChange {
					return fail("purge_data_changed")
				}
			}
			p.purge, err = freezePurge(ctx, &p, last, configs)
			if err != nil {
				return fail("purge_manifest_unavailable")
			}
		}
	}
	if p.purge != nil {
		if err = persist("running"); err != nil {
			return fail("receipt_unavailable")
		}
		if err = p.purge.run(ctx, s, bin); err != nil {
			return fail("purge_incomplete")
		}
		p.Steps = append(p.Steps, "verified_data_removed")
	}
	if err := ctx.Err(); err != nil {
		return fail("cancelled")
	}
	identity, e := uninstallImageIdentity(bin)
	if e != nil || identity != p.Image {
		return fail("binary_changed")
	}
	p.Steps = append(p.Steps, "dependencies_checked")
	if persist("ready_to_remove") != nil {
		return fail("checkpoint_unavailable")
	}
	// The checkpoint is durable before the original pathname can disappear.
	// A fresh installer can recover this specific handoff after CLI exit.
	frozenReceipt, e := secureRead(p.Receipt, 64<<10)
	if e != nil || atomicWrite(filepath.Join(meta, "maintenance"), []byte("ready "+q.Operation+" "+strings.SplitN(p.Image, ":", 2)[0]+" "+nativeDigest(frozenReceipt)+"\n"), 0600) != nil {
		return fail("checkpoint_unavailable")
	}
	quarantine := filepath.Join(meta, "removing-image")
	if _, e = os.Lstat(quarantine); !errors.Is(e, os.ErrNotExist) {
		return fail("removal_in_progress")
	}
	if e = os.Rename(bin, quarantine); e != nil {
		return fail("binary_removal_failed")
	}
	restoreBinary := func() {
		// Link cannot overwrite a new path. Keep both potential recovery
		// targets if a concurrent user replacement already occupies it.
		if os.Link(quarantine, bin) == nil {
			_ = os.Remove(quarantine)
		}
	}
	if got, e := uninstallImageIdentity(quarantine); e != nil || got != identity {
		restoreBinary()
		return fail("binary_changed")
	}
	if e = os.Remove(quarantine); e != nil {
		restoreBinary()
		return fail("binary_removal_failed")
	}
	if e = d.Sync(); e != nil {
		return reject("unknown", "directory_sync_failed")
	}
	parent, err := os.Open(filepath.Dir(bin))
	if err != nil {
		return reject("unknown", "directory_sync_failed")
	}
	err = parent.Sync()
	parent.Close()
	if err != nil {
		return reject("unknown", "directory_sync_failed")
	}
	p.Steps = append(p.Steps, "binary_removed")
	state := "standard_removed"
	if p.Mode == "purge" {
		state = "purged"
	}
	if persist(state) != nil {
		return reject("unknown", "receipt_unavailable")
	}
	// A crash after final persistence leaves a ready marker. The installer
	// recognizes the same operation and absent image under its lock.
	if p.purge != nil {
		if os.Remove(filepath.Join(meta, purgeManifestFile)) == nil {
			_ = os.Remove(filepath.Join(meta, purgeCursorFile))
		}
	}
	_ = os.Remove(filepath.Join(meta, "maintenance"))
	return p.uninstallPlan
}
