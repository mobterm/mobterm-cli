package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// A local Hook already admitted each notification. Retrying it uses the
// original Pair sender, independently of any grant for remote management.
type agentRecovery struct {
	store   Store
	runtime runtimeRecord
	pairs   map[string]Pair
}

type agentRecoveryKey struct{}

func localAgentRecovery(ctx context.Context) *agentRecovery {
	recovery, _ := ctx.Value(agentRecoveryKey{}).(*agentRecovery)
	return recovery
}

func (a *agentRecovery) active() bool {
	r := a.runtime
	id, err := a.store.existingInstallation()
	if err != nil || id != r.Installation || checkUninstallFence(a.store) != nil {
		return false
	}
	current, err := readRuntimeRecord(a.store, digest(r.APIURL))
	return err == nil && !current.ManualStop && current.ID == r.ID && current.Epoch == r.Epoch &&
		current.Installation == id && current.Owner == r.Owner && current.ServiceToken == r.ServiceToken
}

// A stop, Pair retirement or replacement can happen during capability reads.
// Recheck the original identity before every request, including snapshots.
func (a *agentRecovery) checkPair(p Pair) error {
	if p.Status == "active" && a.pairs[p.PairID] == p && a.active() {
		pairs, err := a.store.pairs()
		if err == nil && pairs[p.PairID] == p {
			return nil
		}
	}
	return errors.New("agent_recovery_superseded")
}

func agentReminder(kind string) bool {
	return terminalRun(kind) || kind == "needs_input"
}

func (a *agentRecovery) acceptsIntent(i RunIntent) bool {
	p, ok := a.pairs[i.PairID]
	if !ok || (!agentReminder(i.Kind) && i.Kind != "state") {
		return false
	}
	id := i.Payload.Locator.InstallationID
	if id == "" {
		id = i.Payload.InstallationID
	}
	return id == p.InstallationID && (i.Envelope == nil || i.Envelope.PairID == p.PairID && i.Envelope.Kind == i.Kind)
}

func (a *agentRecovery) acceptsDelivery(d delivery) bool {
	p, ok := a.pairs[d.PairID]
	if !ok || !agentReminder(d.Kind) || d.Envelope == nil || (d.Envelope.V != 1 && d.Envelope.V != 2) || d.Expires != d.Envelope.ExpiresAt {
		return false
	}
	// Frozen records predate the Runtime and have no installation field in
	// their index. Check it inside the authenticated v1 or v2 payload.
	key, err := decode64(p.EncryptionKey, 32)
	if err != nil {
		return false
	}
	plain, err := authenticatePayload(key, *d.Envelope)
	var target struct {
		InstallationID string  `json:"installation_id"`
		Locator        Locator `json:"locator"`
	}
	if err != nil || json.Unmarshal(plain, &target) != nil {
		return false
	}
	if target.InstallationID == "" {
		target.InstallationID = target.Locator.InstallationID
	}
	return target.InstallationID == p.InstallationID
}

// Avoid a maintenance sweep or a second scan for a receipt summary.
// The index avoids touching any shards when this origin has no pending
// work. Release the store lock between shards and recheck each claim later.
func (a *agentRecovery) pending(ctx context.Context) ([]delivery, error) {
	s := a.store
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	idx, err := s.outboxLoad(true)
	unlock()
	if err != nil {
		return nil, err
	}
	count := 0
	for id := range a.pairs {
		count += idx.Pairs[id].Pending
	}
	if count == 0 {
		return nil, nil
	}
	var result []delivery
	now := time.Now().Unix()
	for prefix, n := range idx.Shards {
		if n <= 0 || len(prefix) != 2 || strings.Trim(prefix, "0123456789abcdef") != "" {
			continue
		}
		unlock, err := s.lock(ctx)
		if err != nil {
			return nil, err
		}
		sh, err := s.loadShard(prefix)
		unlock()
		if err != nil {
			return nil, err
		}
		for _, d := range sh.Records {
			if _, ok := a.pairs[d.PairID]; !ok || d.State != "pending" {
				continue
			}
			count--
			if d.Next <= now && d.Lease <= now && a.acceptsDelivery(d) {
				result = append(result, d)
			}
		}
		if count <= 0 {
			break
		}
	}
	return result, nil
}

func recoverAgentNotifications(ctx context.Context, s Store, r runtimeRecord, api API) {
	a := &agentRecovery{store: s, runtime: r}
	if ctx.Err() != nil || !a.active() {
		return
	}
	pairs, err := s.pairs()
	if err != nil {
		return
	}
	for id, p := range pairs {
		if p.Status != "active" || p.PairID != id || p.InstallationID != r.Installation ||
			strings.TrimSuffix(p.APIURL, "/") != r.APIURL || p.validate() != nil {
			delete(pairs, id)
		}
	}
	if len(pairs) == 0 {
		return
	}
	a.pairs = pairs
	ctx = context.WithValue(ctx, agentRecoveryKey{}, a)
	// A slow capabilities route must not starve already sealed notifications
	// or vice versa. A later pass reuses the durable due times and leases.
	due, cancel := context.WithTimeout(ctx, 15*time.Second)
	if records, err := a.pending(due); err == nil && len(records) > 0 {
		_, _ = processOutbox(due, s, api, records, false)
	}
	cancel()
	for _, states := range []bool{false, true} {
		if ctx.Err() != nil || !a.active() {
			return
		}
		check, cancel := context.WithTimeout(ctx, 15*time.Second)
		_ = flushRunIntents(check, s, api, states)
		cancel()
	}
}

func runRuntimeAgentRecovery(ctx context.Context, s Store, r runtimeRecord, api API, wake <-chan struct{}) {
	// A relay handshake is a useful hint, but HTTPS can recover on its own.
	// There is only one owner and wakeups coalesce while a pass is running.
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		recoverAgentNotifications(ctx, s, r, api)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-wake:
		}
	}
}
