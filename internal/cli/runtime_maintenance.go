package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const lifecycleJournalKind runtimeJournalKind = ".lifecycle"
const runtimeLifecycleCapability = "management.lifecycle/v1"
const runtimeUpgradeCapability = "management.upgrade/v1"

type lifecycleFrame struct {
	PlanDigest        string    `json:"plan_digest,omitempty"`
	V                 int       `json:"v"`
	Action            string    `json:"action"`
	ID                string    `json:"operation_id,omitempty"`
	Installation      string    `json:"installation_id,omitempty"`
	Runtime           string    `json:"runtime_id,omitempty"`
	Epoch             string    `json:"run_epoch,omitempty"`
	Generation        *int64    `json:"stop_generation,omitempty"`
	Expires           int64     `json:"expires_at,omitempty"`
	TargetVersion     string    `json:"target_version,omitempty"`
	CurrentVersion    string    `json:"current_version,omitempty"`
	InstallGeneration string    `json:"install_generation,omitempty"`
	ReleaseID         int64     `json:"release_id,omitempty"`
	SelectedAgents    *[]string `json:"selected_agents,omitempty"`
}

func parseLifecycleFrame(op string, raw []byte) (*lifecycleFrame, error) {
	return parseMaintenanceFrame(runtimeLifecycleCapability, op, raw)
}

func parseMaintenanceFrame(capability, op string, raw []byte) (*lifecycleFrame, error) {
	var f lifecycleFrame
	invalid := errors.New("runtime_lifecycle_frame_invalid")
	if len(raw) > 4096 || decodeQuickResultObject(raw, &f) != nil || f.V != 1 {
		return nil, invalid
	}
	upgrade := capability == runtimeUpgradeCapability
	if !upgrade && capability != runtimeLifecycleCapability {
		return nil, invalid
	}
	if op == "inspect" {
		if f == (lifecycleFrame{V: 1, Action: "status"}) || !upgrade && f == (lifecycleFrame{V: 1, Action: "uninstall"}) {
			return &f, nil
		}
		return nil, invalid
	}
	if op != "send" && op != "status" || !runtimeBusinessUUID(f.ID) || !opaqueID.MatchString(f.Installation) ||
		!runtimeBusinessUUID(f.Runtime) || !runtimeBusinessUUID(f.Epoch) || f.Generation == nil || *f.Generation < 0 ||
		*f.Generation > 1<<53-1 || f.Expires <= 0 || f.Expires > 1<<53-1 {
		return nil, invalid
	}
	if upgrade {
		if f.Action != "upgrade" || !validUpgradeSelection(f.SelectedAgents) || f.PlanDigest != "" || f.ReleaseID < 1 || f.ReleaseID > 1<<53-1 ||
			len(f.TargetVersion) > 128 || len(f.CurrentVersion) > 128 || !releaseVersion.MatchString(f.TargetVersion) ||
			!releaseVersion.MatchString(f.CurrentVersion) || releaseAtLeast(f.CurrentVersion, f.TargetVersion) ||
			len(f.InstallGeneration) > 90 || !strings.HasPrefix(f.InstallGeneration, ".mobterm-cli-install.") {
			return nil, invalid
		}
	} else if f.SelectedAgents != nil || f.TargetVersion != "" || f.CurrentVersion != "" || f.InstallGeneration != "" || f.ReleaseID != 0 ||
		!(((f.Action == "restart" || f.Action == "stop" || f.Action == "disable-supervision" || f.Action == "enable-supervision") && f.PlanDigest == "") ||
			f.Action == "uninstall" && bodyHashPattern.MatchString(f.PlanDigest)) {
		return nil, invalid
	}
	return &f, nil
}

type lifecycleResult struct {
	V                int            `json:"v"`
	ID               string         `json:"operation_id"`
	State            string         `json:"state"`
	Status           *runtimeStatus `json:"status,omitempty"`
	Host             *lifecycleHost `json:"host,omitempty"`
	IntegrationState string         `json:"integration_state,omitempty"`
	Error            string         `json:"error,omitempty"`
}
type lifecycleWork struct {
	Handoff  string                  `json:"handoff,omitempty"`
	Frame    lifecycleFrame          `json:"frame"`
	Envelope runtimeBusinessEnvelope `json:"envelope"`
	Image    string                  `json:"image"`
	Result   lifecycleResult         `json:"result"`
}

func ownsUninstallScope(s Store, g *runtimeBusinessGate, p uninstallInventory) bool {
	return len(p.Configs) == 1 && sameInstallScope(p.Configs[0], s.Dir) && len(p.Installations) == 1 && p.Installations[0] == g.Pair.InstallationID &&
		len(p.Origins) == 1 && p.Origins[0] == g.Pair.APIURL && len(p.runtimes) == 1 && p.runtimes[0].record.ID == g.Envelope.RuntimeID

}

func inspectManagedLifecycle(ctx context.Context, s Store, g *runtimeBusinessGate, f lifecycleFrame) (any, error) {
	r, err := readRuntimeRecord(s, g.Key)
	if err != nil {
		return nil, err
	}
	bin, err := runningInstallImage()
	if err != nil || !sameInstalledPath(r.Executable, bin) {
		return nil, errors.New("runtime_installation_unverified")
	}
	prov, err := verifiedUpgradeImage(bin)
	if err != nil {
		return nil, errors.New("runtime_installation_unverified")
	}
	if g.Capability == runtimeUpgradeCapability {
		if err := runtimeBusinessClaim(ctx, s); err != nil {
			return nil, err
		}
		if err := eligibleRuntimeUpgrade(ctx, s, g.Key, r, bin, prov); err != nil {
			return nil, err
		}
	}
	if f.Action == "uninstall" {
		q := uninstallConfirm{V: 1, Mode: "standard", Operation: newRuntimeUUID(), AllowPartial: true, RetireRoutes: true}
		p := previewUninstallConfirmation(ctx, s, bin, q)
		if !ownsUninstallScope(s, g, p) {
			return nil, errors.New("runtime_shared_installation")
		}
		// Only this Pair identity is visible over its grant. Other affected
		// owners and independent jobs are represented by counts. The native
		// plan digest still binds the complete impact observed under lock.
		preview := struct {
			uninstallPlan
			AffectedPairs  int `json:"affected_pair_count"`
			ActiveJobCount int `json:"active_job_count"`
		}{p.uninstallPlan, len(p.Pairs), len(p.ActiveJobs)}
		preview.Pairs = []string{g.Pair.PairID}
		preview.ActiveJobs = []string{}
		return preview, runtimeBusinessLocalCheck(ctx, s)
	}
	seedRuntimeHostWatch(ctx, r)
	host, err := inspectLifecycleStatus(ctx, s, r, bin, prov)
	if err != nil {
		return nil, err
	}
	return host, runtimeBusinessLocalCheck(ctx, s)
}

type runtimeStartedImageKey struct{}

type lifecycleHost struct {
	Status             runtimeStatus `json:"status"`
	Executable         string        `json:"executable"`
	Platform           string        `json:"platform"`
	Generation         string        `json:"install_generation"`
	DisableSupervision bool          `json:"supports_disable_supervision"`
}

// Both requested and unsolicited status reports use the same authenticated IPC
// observation. Do not combine a replaced file's generation with an old version.
func inspectLifecycleStatus(ctx context.Context, s Store, r runtimeRecord, bin string, prov installProvenance) (lifecycleHost, error) {
	if started, ok := ctx.Value(runtimeStartedImageKey{}).(string); ok && !sameImageNode(started, prov.FileID) {
		return lifecycleHost{}, errors.New("runtime_installation_unverified")
	}
	q := runtimeRequest{V: 1, APIURL: r.APIURL, InstallationID: r.Installation}
	status, err := manageRuntime(ctx, s, "status", q, false)
	if err != nil {
		return lifecycleHost{}, err
	}
	if !sameImageNode(prov.FileID, imageFileID(bin)) {
		return lifecycleHost{}, errors.New("runtime_installation_unverified")
	}
	return lifecycleHost{status, bin, platformOS + "/" + platformArch, prov.Generation, true}, nil
}

var errMaintenanceDeferred = errors.New("runtime_maintenance_deferred")

func handleManagedLifecycle(ctx context.Context, s Store, api API, p Pair, op string, f lifecycleFrame) (any, error) {
	g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok {
		return nil, errors.New("runtime_capability_not_authorized")
	}
	if err := refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
		return nil, err
	}
	if op == "inspect" {
		return inspectManagedLifecycle(ctx, s, g, f)
	}
	c := newManagementClaim[lifecycleWork](s, api, p, lifecycleJournalKind, f.ID, f.Expires, f)
	bin, err := runningInstallImage()
	if err != nil {
		return nil, err
	}
	image, err := verifiedUpgradeImage(bin)
	if err != nil {
		return nil, err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	if err = runtimeBusinessClaim(ctx, s); err != nil {
		unlock()
		return nil, err
	}
	entry, _, err := c.record(nil, false)
	if err != nil {
		unlock()
		return nil, err
	}
	if op == "status" {
		unlock()
		if entry.Receipt == nil {
			state := "not_seen"
			if time.Now().Unix() >= f.Expires {
				state = "expired"
			}
			return lifecycleResult{V: 1, ID: f.ID, State: state}, nil
		}
		return inspectLifecycleOperation(ctx, s, c.key, *entry.Receipt)
	}
	if entry.Receipt != nil {
		unlock()
		if entry.Receipt.Frame.Action != "uninstall" && entry.Receipt.Envelope.RequestID == g.Envelope.RequestID &&
			(entry.Receipt.Result.State == "accepted" || entry.Receipt.Result.State == "executing") {
			return nil, errMaintenanceDeferred
		}
		return inspectLifecycleOperation(ctx, s, c.key, *entry.Receipt)
	}
	if entry.Receipt == nil {
		// Serialize a fresh claim with the durable connector rotation intent.
		// Existing outcomes remain queryable while adoption is pending.
		current, readErr := readRuntimeRecord(s, c.key)
		if readErr != nil || current.PendingRotation != nil {
			unlock()
			return nil, errors.New("runtime_rotation_unconfirmed")
		}
		e := g.Envelope
		if f.Installation != e.InstallationID || f.Runtime != e.RuntimeID || f.Epoch != e.RunEpoch || *f.Generation != e.StopGeneration || f.Expires <= time.Now().Unix() || f.Expires > time.Now().Unix()+30 {
			unlock()
			return nil, errors.New("runtime_lifecycle_scope_changed")
		}
		if f.Action == "enable-supervision" && (current.DisabledSystem == nil || current.ManualStop) {
			unlock()
			return nil, errors.New("runtime_lifecycle_scope_changed")
		}
		if g.Capability == runtimeUpgradeCapability && (f.Action != "upgrade" || f.CurrentVersion != version || image.Generation != f.InstallGeneration || !current.Grants[p.PairID].Confirmed) {
			unlock()
			return nil, errors.New("runtime_upgrade_unavailable")
		}
		work := lifecycleWork{Frame: f, Envelope: e, Image: image.FileID, Result: lifecycleResult{V: 1, ID: f.ID, State: "accepted"}}
		entry, _, err = c.record(&work, true)
	}
	unlock()
	if err != nil {
		return nil, err
	}
	work := entry.Receipt
	if work == nil {
		return nil, errors.New("runtime_operations_unavailable")
	}
	if time.Now().Unix() >= min(work.Frame.Expires, work.Envelope.Deadline) {
		return lifecycleResult{V: 1, ID: f.ID, State: "expired"}, nil
	}
	r, err := readRuntimeRecord(s, c.key)
	if err != nil || !sameInstalledPath(r.Executable, bin) {
		return nil, errors.New("runtime_installation_unverified")
	}
	if err = launchMaintenanceWorker(ctx, s, r, c.key, c.id, work.Frame.Action); err != nil {
		return nil, err
	}
	if op == "send" && f.Action != "uninstall" && runtimeBusinessUUID(work.Envelope.RequestID) && work.Envelope.RequestID == g.Envelope.RequestID {
		return nil, errMaintenanceDeferred
	}
	return work.Result, nil
}

// A status lookup never starts a worker. If the original worker exited after
// applying its mutation, the native operation digest and observed process state
// can still prove its result. A different operation cannot supply that proof.
func inspectLifecycleOperation(ctx context.Context, s Store, key string, work lifecycleWork) (lifecycleResult, error) {
	out := work.Result
	if out.State == "accepted" && time.Now().Unix() >= min(work.Envelope.Deadline, work.Frame.Expires) {
		out.State = "expired"
		return out, nil
	}
	if out.State != "executing" || work.Frame.Action == "uninstall" || work.Frame.Action == "upgrade" {
		return out, nil
	}
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		return out, err
	}
	q := runtimeRequest{V: 1, APIURL: r.APIURL, InstallationID: work.Frame.Installation, RuntimeID: work.Frame.Runtime, Generation: work.Frame.Generation, OperationID: work.Frame.ID}
	raw, _ := json.Marshal(q)
	if r.LastOperation != q.OperationID || r.LastDigest != digest(work.Frame.Action+"\n"+string(raw)) || r.Generation <= *q.Generation {
		return out, nil
	}
	found, err := manageRuntime(ctx, s, "status", runtimeRequest{V: 1, APIURL: r.APIURL, InstallationID: r.Installation}, false)
	if err != nil {
		return out, err
	}
	if found.Generation != r.Generation || found.Epoch != r.Epoch || found.ID != q.RuntimeID || found.CleanupPending {
		return out, nil
	}
	replacedRun := found.State == "running" && !found.ManualStop && found.Epoch != work.Frame.Epoch
	if work.Frame.Action == "stop" && found.State == "stopped" && found.ManualStop ||
		work.Frame.Action == "restart" && replacedRun || work.Frame.Action == "disable-supervision" && replacedRun && found.SupervisionMode == "detached" && found.PolicySource == "disabled" ||
		work.Frame.Action == "enable-supervision" && replacedRun && found.PolicySource == "administrator" && found.SupervisionBackend == "systemd" && found.ServiceLevel == "boot" {
		out.State = "completed"
		out.Status = &found
	}
	return out, runtimeBusinessLocalCheck(ctx, s)
}

func launchDarwinMaintenance(ctx context.Context, label string, env, args []string) error {
	// A temporary RunAtLoad job has its own termination scope and no restart
	// policy. Its definition is never installed into a login or boot directory.
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>Label</key><string>` + label + `</string><key>RunAtLoad</key><true/><key>ProgramArguments</key><array>`)
	fields := append([]string{"/usr/bin/env", "-i"}, env...)
	for _, arg := range append(fields, args...) {
		escaped, err := serviceXMLText(arg)
		if err != nil {
			return err
		}
		b.WriteString("<string>" + escaped + "</string>")
	}
	b.WriteString("</array></dict></plist>\n")
	f, err := os.CreateTemp("", "mobterm-maintenance-*.plist")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(b.String())
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	cmd := runtimeManagerCommand(ctx, "/bin/launchctl", "bootstrap", sessionDomain(), f.Name())
	cmd.Env = env
	return cmd.Run()
}

func retireDarwinMaintenance(id string) {
	if platformOS != "darwin" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	target := sessionDomain() + "/com.mobterm.maintenance." + id[:32]
	raw, err := runtimeManagerCommand(ctx, "/bin/launchctl", "print", target).Output()
	if err == nil && strings.Contains(string(raw), "\n\tpid = "+strconv.Itoa(os.Getpid())+"\n") {
		_ = runtimeManagerCommand(ctx, "/bin/launchctl", "bootout", target).Run()
	}
}

func maintenanceEnvironment(s Store) []string {
	env := runtimeEnvironment(s)
	if platformOS == "linux" {
		env = append(env, "XDG_RUNTIME_DIR=/run/user/"+strconv.Itoa(os.Geteuid()))
	}
	return env
}

func launchMaintenanceWorker(ctx context.Context, s Store, r runtimeRecord, key, id, action string) error {
	args := []string{r.Executable, "daemon", "maintenance-worker", s.Dir, key, id}
	label := "com.mobterm.maintenance." + id[:32]
	var cmd *exec.Cmd
	env := maintenanceEnvironment(s)
	// A boot service may have no user manager or login session. Its maintenance
	// worker stays unprivileged, with its own session. The worker verifies
	// the manager's effective KillMode again before stopping the service.
	systemWorker := platformOS == "linux" && r.Definition != nil && r.Definition.System && r.PolicySource == "administrator"
	if !systemWorker && r.ServiceToken != "" && platformOS != "freebsd" {
		// An independent manager job has a different service termination scope.
		if platformOS == "linux" {
			opts := []string{"--user", "--quiet", "--collect", "--unit=" + label, "--property=Type=exec"}
			if action == "disable-supervision" {
				// The verified replacement runs detached without a restart policy.
				// setsid leaves it in this cgroup when the one-shot worker exits.
				opts = append(opts, "--property=KillMode=process")
			}
			for _, field := range env {
				opts = append(opts, "--setenv="+field)
			}
			cmd = runtimeManagerCommand(ctx, "/usr/bin/systemd-run", append(append(opts, "--"), args...)...)
		} else {
			if err := launchDarwinMaintenance(ctx, label, env, args); err != nil {
				return errors.New("runtime_maintenance_handoff_unconfirmed")
			}
			return nil
		}
		cmd.Env = env
		if err := cmd.Run(); err != nil {
			return errors.New("runtime_maintenance_handoff_unconfirmed")
		}
		return nil
	}
	cmd = exec.Command(args[0], args[1:]...)
	cmd.Env = env
	cmd.Dir = "/"
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return errors.New("runtime_maintenance_handoff_unconfirmed")
	}
	go cmd.Wait()
	return nil
}

func claimMaintenanceWorker(ctx context.Context, s Store, key, id string) (lifecycleWork, error) {
	var work lifecycleWork
	unlock, err := s.lock(ctx)
	if err != nil {
		return work, err
	}
	defer unlock()
	j, err := loadManagementOperations[lifecycleWork](s, key, lifecycleJournalKind, time.Now().Unix())
	if err != nil {
		return work, err
	}
	entry := j.Entries[id]
	if entry.Receipt == nil || entry.Receipt.Result.State != "accepted" {
		return work, errors.New("runtime_maintenance_already_claimed")
	}
	work = *entry.Receipt
	if err := runtimeBusinessClaim(ctx, s); err != nil {
		return work, err
	}
	work.Result.State = "executing"
	entry.Receipt = &work
	j.Entries[id] = entry
	return work, j.save(s, key, lifecycleJournalKind)
}

func finishMaintenanceWorker(ctx context.Context, s Store, key, id string, work lifecycleWork, result *lifecycleResult) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	j, err := loadManagementOperations[lifecycleWork](s, key, lifecycleJournalKind, time.Now().Unix())
	if err != nil {
		return err
	}
	entry := j.Entries[id]
	if entry.Receipt == nil || entry.Receipt.Frame.ID != work.Frame.ID || entry.Receipt.Envelope != work.Envelope {
		return errors.New("runtime_maintenance_owner_changed")
	}
	// The candidate persists its own outcome before exiting. The parent
	// relays that same receipt, even if it lost the child's exit status.
	if work.Frame.Action == "upgrade" && result.State == "executing" {
		switch entry.Receipt.Result.State {
		case "completed", "failed", "partial":
			*result = entry.Receipt.Result
			return nil
		case "executing":
			result.State, result.Error = "failed", "runtime_upgrade_unavailable"
			if entry.Receipt.Handoff == "consumed" {
				result.State, result.Error = "partial", "runtime_upgrade_rollback_unconfirmed"
			}
		}
	}
	if entry.Receipt.Result.State != "executing" {
		return errors.New("runtime_maintenance_owner_changed")
	}
	entry.Receipt.Handoff = ""
	entry.Receipt.Result = *result
	j.Entries[id] = entry
	return j.save(s, key, lifecycleJournalKind)
}

func runMaintenanceWorker(ctx context.Context, s Store, key, id string, api API) error {
	if os.Geteuid() == 0 || !safeUninstallPath(s.Dir) || !bodyHashPattern.MatchString(key) || !bodyHashPattern.MatchString(id) {
		return errors.New("runtime_maintenance_invalid")
	}
	defer retireDarwinMaintenance(id)
	bin, err := runningInstallImage()
	if err != nil {
		return err
	}
	image, err := verifiedUpgradeImage(bin)
	if err != nil {
		return err
	}
	j, err := loadManagementOperations[lifecycleWork](s, key, lifecycleJournalKind, time.Now().Unix())
	if err != nil {
		return err
	}
	entry := j.Entries[id]
	if entry.Receipt == nil {
		return errors.New("runtime_maintenance_missing")
	}
	work := *entry.Receipt
	e := work.Envelope
	upgrade := work.Frame.Action == "upgrade"
	if upgrade != (e.Capability == runtimeUpgradeCapability) || !upgrade && e.Capability != runtimeLifecycleCapability {
		return errors.New("runtime_maintenance_invalid")
	}
	var locks imageCommandLocks
	if work.Frame.Action != "uninstall" {
		args := []string{"daemon", "maintenance-worker"}
		if upgrade {
			args = []string{"upgrade"}
		}
		if err := checkUninstallFence(s); err != nil {
			return err
		}
		locks, err = lockImageCommand(ctx, args, bin)
		if err != nil {
			return err
		}
		defer locks.release()
		if locked, err := verifiedUpgradeImage(bin); err != nil || locked != image {
			return errors.New("install_image_changed")
		}
	}
	if work.Image != image.FileID || e.Operation != "send" || time.Now().Unix() >= min(work.Frame.Expires, e.Deadline) {
		return errors.New("runtime_maintenance_expired")
	}
	r, err := readRuntimeRecord(s, key)
	if err != nil || !sameInstalledPath(r.Executable, bin) {
		return errors.New("runtime_installation_unverified")
	}
	p, err := replyPair(s, e.PairID)
	if err != nil {
		return err
	}
	c := newManagementClaim[lifecycleWork](s, api, p, lifecycleJournalKind, work.Frame.ID, work.Frame.Expires, work.Frame)
	if c.id != id || entry.Digest != c.input || c.owner != entry.Owner || c.key != key {
		return errors.New("runtime_maintenance_owner_changed")
	}
	run, cancel := context.WithDeadline(ctx, time.Unix(min(e.Deadline, work.Frame.Expires), 0))
	defer cancel()
	run = context.WithValue(run, runtimeBusinessContextKey{}, &runtimeBusinessGate{Key: key, Envelope: e, Capability: e.Capability, Pair: p})
	if err = refreshRuntimeBusinessGrant(run, s, api); err != nil {
		return err
	}
	if work.Frame.Action == "uninstall" && e.RequestID != "" {
		// The controller can retrieve its encrypted handoff before the only
		// route capable of returning it retires. An absent acknowledgement
		// never authorizes creating a replacement operation.
		for {
			j, err := loadRuntimeBusinessJournal(s, key, runtimeSendJournal, time.Now().Unix())
			if err != nil {
				return err
			}
			if a := j.Attempts[digest(e.PairID+"\n"+e.RequestID)]; a.Receipt != nil {
				break
			}
			if !sleepRuntime(run, 40*time.Millisecond) {
				return run.Err()
			}
		}
		if err = refreshRuntimeBusinessGrant(run, s, api); err != nil {
			return err
		}
	}
	work, err = claimMaintenanceWorker(run, s, key, id)
	if err != nil {
		return err
	}
	q := runtimeRequest{V: 1, APIURL: r.APIURL, InstallationID: r.Installation, RuntimeID: r.ID, Generation: work.Frame.Generation, OperationID: work.Frame.ID}
	res := lifecycleResult{V: 1, ID: work.Frame.ID, State: "completed"}
	if upgrade {
		res = runManagedUpgrade(ctx, s, api, key, bin, r, p, image, work, locks)
	} else if work.Frame.Action == "uninstall" {
		confirm := uninstallConfirm{V: 1, Mode: "standard", Operation: work.Frame.ID, Digest: work.Frame.PlanDigest, Confirm: true, AllowPartial: true, RetireRoutes: true}
		plan := executeUninstallWithClient(run, s, bin, confirm, api.Client)

		if plan.State != "standard_removed" {
			res.State = plan.State
		}
	} else {
		status, err := manageRuntime(run, s, work.Frame.Action, q, false)
		if err == nil {
			res.Status = &status
		} else {
			res.State = "failed"
			res.Error = safeCode(err.Error())
			if observed, e := manageRuntime(ctx, s, "status", runtimeRequest{V: 1, APIURL: r.APIURL, InstallationID: r.Installation}, false); e == nil && (observed.Generation > *work.Frame.Generation || observed.ManualStop) {
				res.State = "partial"
				res.Status = &observed
			}
		}
	}
	persist, done := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer done()
	if err = finishMaintenanceWorker(persist, s, key, id, work, &res); err != nil {
		return err
	}
	if e.RequestID == "" || work.Frame.Action == "uninstall" {
		return nil
	}
	k, err := decode64(p.EncryptionKey, 32)
	if err != nil || len(k) != 32 {
		return errors.New("runtime_key_invalid")
	}
	out, err := runtimeBusinessReceipt(k, r.APIURL, e, res, nil)
	if err != nil {
		return err
	}
	unlock, err := s.lock(persist)
	if err != nil {
		return err
	}
	attemptKey := digest(e.PairID + "\n" + e.RequestID)
	journal, err := loadRuntimeBusinessJournal(s, key, runtimeSendJournal, time.Now().Unix())
	requestBytes, _ := json.Marshal(e)
	attempt := journal.Attempts[attemptKey]
	if err == nil && attempt.Digest != digest(string(requestBytes)) {
		err = errors.New("runtime_operation_conflict")
	}
	if err == nil {
		if attempt.Receipt == nil {
			attempt.Receipt = &out
			journal.Attempts[attemptKey] = attempt
			err = saveRuntimeBusinessJournal(s, key, runtimeSendJournal, journal)
		} else {
			out = *attempt.Receipt
		}
	}
	unlock()
	if err != nil {
		return err
	}
	encoded, _ := json.Marshal(out)
	deadline := e.Deadline
	if upgrade {
		deadline = e.IssuedAt + 600
	}
	delivery, closeDelivery := context.WithDeadline(persist, time.Unix(deadline, 0))
	defer closeDelivery()
	for attempt := 0; attempt < 3; attempt++ {
		_, err = runtimeCredentialRequest(delivery, api.Client, http.MethodPost, r.APIURL+"/runtime/v1/connect/"+r.ID+"/receipts", r.Connector, encoded)
		if err == nil || err.Error() != "runtime_api_unavailable" || !sleepRuntime(delivery, 100*time.Millisecond) {
			break
		}
	}
	return err
}
