package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The admitted worker holds the installation locks until its child returns.
// Only a digest of this one-use stdin frame enters the local operation journal.
// Neither the destination nor any Pair credentials come from the child command.
type upgradeHandoff struct {
	V        int    `json:"v"`
	Key      string `json:"key"`
	ID       string `json:"id"`
	Request  string `json:"request"`
	Nonce    string `json:"nonce"`
	Prior    string `json:"prior"`
	Target   string `json:"target"`
	Deadline int64  `json:"deadline"`
}

var errUpgradeHandoff = errors.New("runtime_upgrade_handoff_invalid")

func upgradeRequestDigest(work lifecycleWork) string {
	work.Handoff = ""
	return nativeDigest(interactionFrameBytes(work))
}

func (h upgradeHandoff) transfer(ctx context.Context, s Store, candidate bool) (lifecycleWork, error) {
	var empty lifecycleWork
	unlock, err := s.lock(ctx)
	if err != nil {
		return empty, err
	}
	defer unlock()
	j, err := loadManagementOperations[lifecycleWork](s, h.Key, lifecycleJournalKind, time.Now().Unix())
	if err != nil {
		return empty, err
	}
	work := j.Entries[h.ID].Receipt
	if work == nil || work.Frame.Action != "upgrade" || work.Envelope.Capability != runtimeUpgradeCapability ||
		work.Envelope.Operation != "send" || work.Result.State != "executing" || work.Result.ID != work.Frame.ID ||
		time.Now().UnixMilli() >= h.Deadline || upgradeRequestDigest(*work) != h.Request {
		return empty, errUpgradeHandoff
	}
	token := nativeDigest(interactionFrameBytes(h))
	if candidate {
		if work.Handoff != token || work.Frame.TargetVersion != version {
			return empty, errUpgradeHandoff
		}
		work.Handoff = "consumed"
	} else {
		if work.Handoff != "" || work.Frame.CurrentVersion != version {
			return empty, errUpgradeHandoff
		}
		work.Handoff = token
	}
	return *work, j.save(s, h.Key, lifecycleJournalKind)
}

func handoffManagedUpgrade(ctx context.Context, s Store, bin string, data []byte, h upgradeHandoff, id string, locks imageCommandLocks) lifecycleResult {
	failed := lifecycleResult{V: 1, ID: id, State: "failed", Error: "runtime_upgrade_unavailable"}
	if len(locks) != 2 {
		return failed
	}
	dir, err := os.MkdirTemp(filepath.Dir(bin), ".runtime-upgrade-")
	if err != nil {
		return failed
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "mobterm-cli")
	if atomicWrite(path, data, 0700) != nil {
		return failed
	}
	cmd := exec.CommandContext(ctx, path, "daemon", "upgrade-candidate")
	// Inherited flock descriptors outlive either process and must never
	// leak into the replacement daemon or a service manager.
	cmd.Env = maintenanceEnvironment(s)
	cmd.ExtraFiles = locks
	if platformOS == "linux" {
		// Execute the same descriptor that was verified, even across a rename.
		f, err := os.Open(path)
		if err != nil {
			return failed
		}
		defer f.Close()
		cmd.ExtraFiles = append(cmd.ExtraFiles, f)
		cmd.Path = "/proc/self/fd/5"
		path = "/proc/self/fd/" + strconv.Itoa(int(f.Fd()))
	}
	if hash, err := runtimeBinaryDigest(path); err != nil || hash != h.Target {
		return failed
	}
	work, err := h.transfer(ctx, s, false)
	if err != nil {
		return failed
	}
	cmd.Stdin = bytes.NewReader(interactionFrameBytes(h))
	cmd.WaitDelay = time.Second
	if err = cmd.Start(); err != nil {
		return failed
	}
	// No stdout or exit code can prove replacement. The parent will
	// read the outcome from the original journal after the child exits.
	_ = cmd.Wait()
	return work.Result
}

func runUpgradeCandidate(ctx context.Context, in io.Reader) error {
	syscall.CloseOnExec(3)
	syscall.CloseOnExec(4)
	if platformOS == "linux" {
		syscall.CloseOnExec(5)
	}
	var h upgradeHandoff
	if os.Geteuid() == 0 || readStrictFrame(ctx, in, &h, 2048) != nil || h.V != 1 ||
		!bodyHashPattern.MatchString(h.Key) || !bodyHashPattern.MatchString(h.ID) ||
		!opaqueID.MatchString(h.Nonce) || h.Deadline <= time.Now().UnixMilli() {
		return errUpgradeHandoff
	}
	s, err := defaultStore()
	if err != nil || !safeUninstallPath(s.Dir) {
		return errUpgradeHandoff
	}
	candidate, err := runningInstallImage()
	if err != nil || filepath.Base(candidate) != "mobterm-cli" || !strings.HasPrefix(filepath.Base(filepath.Dir(candidate)), ".runtime-upgrade-") {
		return errUpgradeHandoff
	}
	bin := filepath.Join(filepath.Dir(filepath.Dir(candidate)), "mobterm-cli")
	meta := installMetadataDir(bin)
	for i, path := range []string{meta, filepath.Join(meta, ".upgrade-lock")} {
		file := os.NewFile(uintptr(i+3), path)
		defer file.Close()
		held, err := file.Stat()
		current, statErr := os.Lstat(path)
		if err != nil || statErr != nil || !os.SameFile(held, current) {
			return errUpgradeHandoff
		}
	}
	prior, err := verifiedUpgradeImage(bin)
	if err != nil || prior.Hash != h.Prior || checkUninstallFence(s) != nil {
		return errUpgradeHandoff
	}
	data, err := secureRead(candidate, 64<<20)
	if err != nil || nativeDigest(data) != h.Target || !runtimeProcessImage(ctx, os.Getpid(), candidate) {
		return errUpgradeHandoff
	}
	run, cancel := context.WithDeadline(ctx, time.UnixMilli(h.Deadline))
	defer cancel()
	work, err := h.transfer(run, s, true)
	if err != nil {
		return err
	}
	res := applyUpgradeCandidate(ctx, run, s, h, work, candidate, bin, data, prior)
	persist, done := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer done()
	return finishMaintenanceWorker(persist, s, h.Key, h.ID, work, &res)
}

func applyUpgradeCandidate(ctx, run context.Context, s Store, h upgradeHandoff, work lifecycleWork, candidate, bin string, data []byte, prior installProvenance) lifecycleResult {
	f, e := work.Frame, work.Envelope
	failed := lifecycleResult{V: 1, ID: f.ID, State: "failed", Error: "runtime_upgrade_unavailable"}
	p, err := replyPair(s, e.PairID)
	if err != nil || !validUpgradeSelection(f.SelectedAgents) || f.Generation == nil ||
		f.InstallGeneration != prior.Generation || work.Image != prior.FileID {
		return failed
	}
	api := API{Client: runtimeHTTPClient(s)}
	c := newManagementClaim[lifecycleWork](s, api, p, lifecycleJournalKind, f.ID, f.Expires, f)
	if c.key != h.Key || c.id != h.ID {
		return failed
	}
	claim := managedUpgrade{key: h.Key, api: api, frame: f, candidate: candidate,
		gate: runtimeBusinessGate{Key: h.Key, Pair: p, Envelope: e, Capability: runtimeUpgradeCapability}}
	return claim.apply(ctx, run, s, bin, data, prior)
}
