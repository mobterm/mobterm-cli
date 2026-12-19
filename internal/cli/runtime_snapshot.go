package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"
)

const (
	runtimeSnapshotHeader    = "X-Mobterm-Runtime-Snapshot"
	runtimeSnapshotLifetime  = 300
	runtimeSnapshotRenewal   = 3 * time.Minute
	runtimeSnapshotPairs     = 32
	runtimeSnapshotPerMinute = 64
)

func runtimeSnapshotAccepted(resp *http.Response) bool {
	return resp != nil && resp.StatusCode == http.StatusSwitchingProtocols &&
		slices.Equal(resp.Header.Values(runtimeSnapshotHeader), []string{"1"})
}

func snapshotCapability(grant runtimeGrant) string {
	if !grant.Confirmed || grant.KeyDigest == "" {
		return ""
	}
	if slices.Contains(grant.Capabilities, runtimeLifecycleCapability) {
		return runtimeLifecycleCapability
	}
	if slices.Contains(grant.Capabilities, runtimeStatusCapability) && !slices.Contains(grant.Capabilities, runtimeInventoryCapability) {
		return runtimeStatusCapability
	}
	return ""
}

func snapshotRecipients(r runtimeRecord) (lifecycle, status []string) {
	for id, grant := range r.Grants {
		switch snapshotCapability(grant) {
		case runtimeLifecycleCapability:
			lifecycle = append(lifecycle, id)
		case runtimeStatusCapability:
			status = append(status, id)
		}
	}
	slices.Sort(lifecycle)
	slices.Sort(status)
	lifecycle = lifecycle[:min(len(lifecycle), runtimeSnapshotPairs)]
	return lifecycle, status[:min(len(status), runtimeSnapshotPairs-len(lifecycle))]
}

func snapshotActive(r, connected runtimeRecord) bool {
	return !r.ManualStop && r.PendingRotation == nil && r.Retirement == nil &&
		r.ID == connected.ID && r.Installation == connected.Installation && r.APIURL == connected.APIURL &&
		r.Epoch == connected.Epoch && r.Connector == connected.Connector && r.CredentialGeneration == connected.CredentialGeneration
}

// Serialize sealing with local stop, credential changes and revocation. The
// Worker independently checks current cloud authority on admission and read.
// No store lock is held during IPC, service inspection or network writes.
func sealRuntimeSnapshot(ctx context.Context, s Store, key string, sampled runtimeRecord, id string, host *lifecycleHost, issued int64) (runtimeBusinessEnvelope, error) {
	// The data type selects the route, and both sampled and current consent
	// must permit it. A downgrade can never relabel installation details.
	capability, operation := runtimeStatusCapability, "status"
	var result any = runningRuntimeStatus()
	if host != nil {
		capability, operation, result = runtimeLifecycleCapability, "inspect", host
	}
	body, err := json.Marshal(result)
	if err != nil {
		return runtimeBusinessEnvelope{}, err
	}
	raw, err := json.Marshal(runtimeBusinessReply{OK: true, Result: body})
	if err != nil {
		return runtimeBusinessEnvelope{}, err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return runtimeBusinessEnvelope{}, err
	}
	defer unlock()
	r, err := readRuntimeRecord(s, key)
	grant := r.Grants[id]
	if err != nil || !snapshotActive(r, sampled) || r.Generation != sampled.Generation ||
		grant.Generation != sampled.Grants[id].Generation || snapshotCapability(grant) != capability ||
		snapshotCapability(sampled.Grants[id]) != capability || checkUninstallFence(s) != nil {
		return runtimeBusinessEnvelope{}, errors.New("runtime_snapshot_unavailable")
	}
	p, err := replyPair(s, id)
	if err != nil || p.InstallationID != r.Installation || strings.TrimSuffix(p.APIURL, "/") != r.APIURL ||
		grant.KeyDigest != digest(p.EncryptionKey) || grant.KeyDigest != sampled.Grants[id].KeyDigest {
		return runtimeBusinessEnvelope{}, errors.New("runtime_pair_unavailable")
	}
	k, err := decode64(p.EncryptionKey, 32)
	if err != nil {
		return runtimeBusinessEnvelope{}, err
	}
	e := runtimeBusinessEnvelope{Type: "runtime_snapshot", V: 1, RuntimeID: r.ID, InstallationID: r.Installation,
		PairID: id, RequestID: newRuntimeUUID(), CredentialGeneration: r.CredentialGeneration, GrantGeneration: grant.Generation,
		RunEpoch: r.Epoch, StopGeneration: r.Generation, Capability: capability, Operation: operation,
		IssuedAt: issued, Deadline: issued + runtimeSnapshotLifetime}
	return sealRuntimeBusiness(k, r.APIURL, e, raw, nil)
}

// Multiple devices share one installation check. No payload or Pair key is
// retained between reports.
type runtimeSnapshotPublisher struct {
	minute int64
	sent   int
}

type snapshotSchedule struct {
	includeInstallation bool
	digest              string
	renew               time.Time
}

// The status-only schedule never samples the installed image or service.
// Other devices' installation changes must not trigger status-only traffic.
func (p *runtimeSnapshotPublisher) due(r runtimeRecord, ids []string, now time.Time, schedule *snapshotSchedule) (string, bool) {
	if len(ids) == 0 {
		return "", false
	}
	if minute := now.Unix() / 60; minute != p.minute {
		p.minute, p.sent = minute, 0
	}
	if p.sent+len(ids) > runtimeSnapshotPerMinute {
		return "", false
	}
	grants := make(map[string]int64, len(ids))
	for _, id := range ids {
		grants[id] = r.Grants[id].Generation
	}
	var image string
	if schedule.includeInstallation {
		image = runtimeHostDigest(r, runtimeLifecycleCapability)
	}
	digest := runtimeWatchHash([]any{r.Generation, grants, image})
	return digest, digest != schedule.digest || !now.Before(schedule.renew)
}

func snapshotLifecycleStatus(ctx context.Context, s Store, r runtimeRecord) *lifecycleHost {
	bin, err := runningInstallImage()
	if err != nil || !sameInstalledPath(r.Executable, bin) {
		return nil
	}
	prov, err := verifiedUpgradeImage(bin)
	if err != nil || prov.Generation == "untracked" {
		return nil
	}
	host, err := inspectLifecycleStatus(ctx, s, r, bin, prov)
	if err != nil || host.Status.ID != r.ID || host.Status.Epoch != r.Epoch || host.Status.Generation != r.Generation ||
		host.Status.CredentialGeneration != r.CredentialGeneration || host.Status.State != "running" || host.Status.RunningVersion == "" ||
		host.Status.ManualStop || ctx.Err() != nil {
		return nil
	}
	return &host
}

func (p *runtimeSnapshotPublisher) report(ctx context.Context, s Store, key string, r runtimeRecord, c *websocket.Conn, ids []string, schedule *snapshotSchedule) {
	now := time.Now()
	fingerprint, due := p.due(r, ids, now, schedule)
	if !due {
		return
	}
	// Back off failed observations. A change to the image, service state or
	// recipient set bypasses this delay (e.g. the installer finishes its index).
	schedule.digest, schedule.renew = fingerprint, now.Add(30*time.Second)
	var host *lifecycleHost
	if schedule.includeInstallation {
		host = snapshotLifecycleStatus(ctx, s, r)
		if host == nil {
			return
		}
	}
	sent := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		frame, err := sealRuntimeSnapshot(ctx, s, key, r, id, host, now.Unix())
		if err != nil {
			continue
		}
		wire, err := json.Marshal(frame)
		if err != nil {
			continue
		}
		write, stop := context.WithTimeout(ctx, runtimeReceiptBudget)
		err = c.Write(write, websocket.MessageText, wire)
		stop()
		if err != nil {
			break
		}
		sent++
	}
	p.sent += sent
	if sent > 0 {
		schedule.renew = now.Add(runtimeSnapshotRenewal)
	}
}

// One worker per negotiated connector. Reuse the daemon's IPC and consent
// cycle for change detection. A timer repairs missed wakeups and renews a
// healthy snapshot even when no client is polling.
func publishRuntimeSnapshots(ctx context.Context, s Store, key string, r runtimeRecord, wake <-chan struct{}, c *websocket.Conn) {
	var p runtimeSnapshotPublisher
	full := snapshotSchedule{includeInstallation: true}
	var minimal snapshotSchedule
	for ctx.Err() == nil {
		delay := runtimeSnapshotRenewal
		if current, err := readRuntimeRecord(s, key); err == nil && snapshotActive(current, r) {
			lifecycle, status := snapshotRecipients(current)
			for _, group := range []struct {
				ids      []string
				schedule *snapshotSchedule
			}{{lifecycle, &full}, {status, &minimal}} {
				if len(group.ids) == 0 {
					continue
				}
				check, cancel := context.WithTimeout(ctx, 5*time.Second)
				p.report(check, s, key, current, c, group.ids, group.schedule)
				cancel()
				delay = min(delay, max(5*time.Second, time.Until(group.schedule.renew)))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
			// Coalesce IPC bursts and avoid duplicate issuance timestamps.
			if !sleepRuntime(ctx, time.Second) {
				return
			}
		case <-time.After(delay):
		}
	}
}
