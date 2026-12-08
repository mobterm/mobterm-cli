package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const cancelPlanFile = "cancelled-plan.json"

type pendingPlanIdentity struct {
	V          int    `json:"v"`
	Operation  string `json:"operation_id"`
	Digest     string `json:"plan_digest"`
	Binary     string `json:"binary_path"`
	Generation string `json:"install_generation"`
	Image      string `json:"binary_identity"`
	Mode       string `json:"mode"`
}
type cancelPlanRequest struct {
	pendingPlanIdentity
	Confirm bool `json:"confirm"`
}
type cancelPlanReceipt struct {
	pendingPlanIdentity
	State string `json:"state"`
}
type cancelPlanRecord struct {
	Epoch   string            `json:"epoch"`
	Receipt cancelPlanReceipt `json:"receipt"`
}

func cancelledPlan(meta string) (cancelPlanRecord, error) {
	var r cancelPlanRecord
	err := doctorReadJSON(filepath.Join(meta, cancelPlanFile), 8192, &r)
	if errors.Is(err, os.ErrNotExist) {
		return cancelPlanRecord{}, nil
	}
	if err != nil || !notificationUUID.MatchString(r.Epoch) || r.Receipt.State != "cancelled_before_start" {
		return cancelPlanRecord{}, errors.New("plan_cancellation_unverified")
	}
	return r, nil
}

// The same installation-directory lock serializes cancellation with the last
// inventory comparison before a destructive command can enter maintenance.
func cancelUnstartedPlan(bin string, q cancelPlanRequest) (cancelPlanReceipt, error) {
	var empty cancelPlanReceipt
	if q.V != 1 || q.Binary != bin || !officialInstallPath(bin) || !notificationUUID.MatchString(q.Operation) ||
		!bodyHashPattern.MatchString(q.Digest) || (q.Mode != "standard" && q.Mode != "purge") {
		return empty, errors.New("invalid_plan_identity")
	}
	meta := installMetadataDir(bin)
	if doctorDirectory(meta) != nil {
		return empty, errors.New("unmanaged_installation")
	}
	gate, err := os.Open(meta)
	if err != nil {
		return empty, err
	}
	defer gate.Close()
	mode := syscall.LOCK_SH
	if q.Confirm {
		mode = syscall.LOCK_EX
	}
	if err = syscall.Flock(int(gate.Fd()), mode|syscall.LOCK_NB); err != nil {
		return empty, errors.New("installation_busy")
	}
	p, err := readInstallProvenance(bin)
	identity, e := uninstallImageIdentity(bin)
	if err != nil || e != nil || p.Generation == "untracked" || p.Generation != q.Generation || p.FileID == "" ||
		p.FileID != imageFileID(bin) || identity != q.Image || !strings.HasPrefix(identity, p.Hash+":") {
		return empty, errors.New("binary_changed")
	}
	old, err := cancelledPlan(meta)
	if err != nil {
		return empty, err
	}
	if old.Receipt.pendingPlanIdentity == q.pendingPlanIdentity && old.Epoch != "" {
		return old.Receipt, nil
	}
	if !q.Confirm {
		return empty, errors.New("no_cancellation_receipt")
	}
	if _, e := os.Lstat(filepath.Join(meta, "maintenance")); !errors.Is(e, os.ErrNotExist) {
		return empty, errors.New("maintenance_in_progress")
	}
	var prior uninstallPlan
	err = doctorReadJSON(filepath.Join(meta, uninstallReceipt), 64<<10, &prior)
	if err == nil && (prior.Operation == q.Operation || prior.InstallGeneration == q.Generation && !prior.retainedInstallation()) ||
		err != nil && !errors.Is(err, os.ErrNotExist) {
		return empty, errors.New("uninstall_receipt_requires_verification")
	}
	r := cancelPlanRecord{newRuntimeUUID(), cancelPlanReceipt{q.pendingPlanIdentity, "cancelled_before_start"}}
	if err = (Store{meta}).writeJSON(cancelPlanFile, r); err != nil {
		return empty, err
	}
	return r.Receipt, nil
}
func runPlanCancellation(ctx context.Context, bin string, confirm bool, in io.Reader, out io.Writer) int {
	var raw json.RawMessage
	var q cancelPlanRequest
	if readStrictFrame(ctx, in, &raw, 8192) != nil || decodeQuickResultObject(raw, &q) != nil || q.Confirm != confirm {
		return 1
	}
	result, err := cancelUnstartedPlan(bin, q)
	if err != nil {
		printJSON(out, map[string]any{"v": 1, "state": "unconfirmed"})
		return 2
	}
	printJSON(out, result)
	return 0
}
