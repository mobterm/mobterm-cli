package cli

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
)

type pairRecoveryKey struct{}

// SSH reconciliation has its own caller lifetime. A daemon pass must also
// belong to the same running installation and epoch when its GET completes.
// This read-only check can be used under the Store lock.
func pairRecoveryCurrent(ctx context.Context) bool {
	scope, _ := ctx.Value(pairRecoveryKey{}).(*agentRecovery)
	return ctx.Err() == nil && (scope == nil || scope.active())
}

const (
	runtimePairInterval    = 15 * time.Minute
	runtimePairCooldown    = 30 * time.Second
	runtimePairBudget      = 30 * time.Second
	runtimeRetirementBatch = 8
)

// Pending claims and retirement have independent budgets per running origin.
// The buffered wake retains a reconnect during an offline pass and merges
// subsequent handshakes until the cooldown is over.
func runRuntimePairRecovery(ctx context.Context, s Store, r runtimeRecord, wake <-chan struct{}, reconcile func(context.Context, Store, API, string) time.Duration) {
	api, closeIdle := newOwnedAPI()
	defer closeIdle()
	ctx = context.WithValue(ctx, pairRecoveryKey{}, &agentRecovery{store: s, runtime: r})
	for pairRecoveryCurrent(ctx) {
		check, cancel := context.WithTimeout(ctx, runtimePairBudget)
		interval := reconcile(check, s, api, r.APIURL)
		cancel()
		if !sleepRuntime(ctx, runtimePairCooldown) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-time.After(interval - runtimePairCooldown):
		}
	}
}

// This worker never claims a Pair or changes its policy. An active or
// review-required sender can only lose authority on exact terminal proof.
type runtimePairRetirement struct {
	cursor  string
	retryAt time.Time
	backoff time.Duration
}

func (w *runtimePairRetirement) reconcile(ctx context.Context, s Store, api API, origin string) time.Duration {
	scope, _ := ctx.Value(pairRecoveryKey{}).(*agentRecovery)
	if scope == nil || scope.store != s || scope.runtime.APIURL != origin || !validRuntimeOrigin(origin) || !pairRecoveryCurrent(ctx) {
		return runtimePairInterval
	}
	if remaining := time.Until(w.retryAt); remaining > 0 {
		return remaining
	}
	catalog := doctorReadCatalog(s)
	if catalog.identityErr != nil || catalog.pairsErr != nil || catalog.installation != scope.runtime.Installation {
		return runtimePairInterval
	}
	if len(catalog.retired) != 0 {
		// Earlier versions could remove the credentials first. Only this
		// daemon's own origin may finish a matching, already committed marker.
		_ = s.reconcileRetiredGrants(ctx, "", origin)
	}
	var ids []string
	for id, p := range catalog.pairs {
		if (p.Status == "active" || p.Status == "review_required") && strings.TrimSuffix(p.APIURL, "/") == origin &&
			p.InstallationID == scope.runtime.Installation && p.PairID == id {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	// A slow or rate-limited credential cannot starve its peers.
	start := 0
	for start < len(ids) && ids[start] <= w.cursor {
		start++
	}
	if start == len(ids) {
		start = 0
	}
	for index, id := range ids[start:] {
		if index >= runtimeRetirementBatch || !pairRecoveryCurrent(ctx) {
			return runtimePairCooldown
		}
		w.cursor = id
		p := catalog.pairs[id]
		current := doctorReadCatalog(s)
		if current.pairs[id] != p {
			continue
		}
		if issue := current.pairReason(id, p); issue != "" {
			if reason := current.pendingRetirement(p); issue == "pair_retirement_pending" && reason != "" {
				_ = s.retirePairIfCurrent(ctx, id, reason, false, &p)
			}
			continue
		}
		check, cancel := context.WithTimeout(ctx, 6*time.Second)
		v, err := api.request(check, p, http.MethodGet, "/v1/pairs/"+id, nil)
		cancel()
		if !pairRecoveryCurrent(ctx) {
			return runtimePairCooldown
		}
		if err != nil {
			var failure *APIError
			if errors.As(err, &failure) && failure.RetryAfter == 0 &&
				failure.Status < 500 && failure.Status != http.StatusTooManyRequests {
				continue
			}
			w.backoff = min(runtimePairInterval, max(runtimePairCooldown, 2*w.backoff))
			delay := w.backoff
			if failure != nil {
				delay = max(delay, failure.RetryAfter)
			}
			w.retryAt = time.Now().Add(delay)
			return delay
		}
		w.backoff = 0
		// Unlike a claim response, the sender's GET returns both IDs even
		// after compaction. Never infer retirement from a generic HTTP error.
		if reason := confirmedPairRetirement(p, v, nil); reason != "" {
			_ = s.retirePairIfCurrent(ctx, id, reason, false, &p)
		}
	}
	w.cursor = ""
	return runtimePairInterval
}
