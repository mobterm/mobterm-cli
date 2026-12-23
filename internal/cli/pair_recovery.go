package cli

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	pendingQuarantineAge int64 = 24 * 60 * 60
	pendingReviewAge           = 7 * pendingQuarantineAge
	// Reserve the original 32 active and 32 pending slots within the
	// 128-Pair uninstall inventory. Never evict an unknown credential.
	maxQuarantinedPairs = 64
	maxPendingChecks    = 8
)

var errPendingPairLimit = errors.New("pending_pair_limit_reconcile_or_abandon")
var errPairIdentityChanged = errors.New("pair identity conflict")

func (p Pair) pending() bool { return p.Status == "pending" || p.Status == "pending_review" }

func (p Pair) pendingDetails(row map[string]any) {
	if !p.pending() {
		return
	}
	row["action"] = "reconcile_or_abandon_pending"
	if p.PendingSince > 0 {
		row["pending_since"] = p.PendingSince
	}
	if p.QuarantinedAt > 0 {
		row["quarantined_at"] = p.QuarantinedAt
	}
}

// Reserve once under the same lock as recovery. In particular, a stale
// setup must never replace a recently activated Pair with a pending copy.
func (s Store) beginPair(ctx context.Context, packet SetupPacket) (Pair, error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return Pair{}, err
	}
	defer unlock()
	if id, err := s.existingInstallation(); err != nil || id != packet.InstallationID {
		return Pair{}, errPairIdentityChanged
	}
	pairs, err := s.pairs()
	if err != nil {
		return Pair{}, err
	}
	p, exists := pairs[packet.PairID]
	if !exists {
		p = Pair{SetupPacket: packet, Status: "pending"}
	} else if p.SetupPacket != packet {
		return Pair{}, errPairIdentityChanged
	}
	if p.pending() && p.PendingSince == 0 {
		p.PendingSince = time.Now().Unix()
	}
	return p, s.savePairLocked(p)
}

// Only a fully scoped marker can finish deletion after a crash. Older or
// incomplete markers still block setup, but cannot authorize further writes.
func (c doctorCatalog) pendingRetirement(p Pair) string {
	h := c.retired[digest(p.PairID)]
	if h.confirmed() && h.OriginRef == digest(strings.TrimSuffix(p.APIURL, "/")) && h.InstallationRef == digest(p.InstallationID) {
		return h.Status
	}
	return ""
}

// Use the first observation for undated attempts. A shared file's mtime
// cannot prove when an individual Pair was created. Age alone can move a
// pending entry to review, but never activates it or deletes its secrets.
func (s Store) pendingChecks(ctx context.Context, origin, exclude string, now int64, force bool) []Pair {
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil
	}
	defer unlock()
	if !pairRecoveryCurrent(ctx) || checkUninstallFence(s) != nil {
		return nil
	}
	catalog := doctorReadCatalog(s)
	if catalog.identityErr != nil || catalog.pairsErr != nil {
		return nil
	}
	quarantined := 0
	for _, p := range catalog.pairs {
		if p.pending() && p.QuarantinedAt != 0 {
			quarantined++
		}
	}
	var due, unfinished []Pair
	changed := false
	for id, p := range catalog.pairs {
		if id == exclude || !p.pending() || strings.TrimSuffix(p.APIURL, "/") != origin {
			continue
		}
		if reason := catalog.pairReason(id, p); reason != "" {
			if reason == "pair_retirement_pending" && catalog.pendingRetirement(p) != "" {
				unfinished = append(unfinished, p)
			}
			continue
		}
		if p.PendingSince <= 0 || p.PendingSince > now {
			p.PendingSince, p.NextCheckAt = now, 0
		}
		if now-p.PendingSince >= pendingQuarantineAge && p.QuarantinedAt == 0 && quarantined < maxQuarantinedPairs {
			p.Status, p.QuarantinedAt = "pending_review", now
			quarantined++
		}
		if p != catalog.pairs[id] {
			catalog.pairs[id], changed = p, true
		}
		if p.RetryNotBefore <= now && (force && p.QuarantinedAt == 0 || p.NextCheckAt <= now) {
			due = append(due, p)
		}
	}
	if changed && (!pairRecoveryCurrent(ctx) || s.writeJSON("pairs.json", catalog.pairs) != nil) {
		return nil
	}
	// A repeatedly unreachable entry must not starve the rest of the store.
	slices.SortFunc(due, func(a, b Pair) int {
		if force && (a.QuarantinedAt == 0) != (b.QuarantinedAt == 0) {
			return cmp.Compare(a.QuarantinedAt, b.QuarantinedAt)
		}
		return cmp.Or(cmp.Compare(a.NextCheckAt, b.NextCheckAt), cmp.Compare(a.PendingSince, b.PendingSince), strings.Compare(a.PairID, b.PairID))
	})
	return append(unfinished[:min(len(unfinished), maxPendingChecks)], due[:min(len(due), maxPendingChecks)]...)
}

// Persist a review deadline only if the exact pending record is still
// present. Activation, abandonment and an explicit retry take precedence.
func (s Store) deferPendingCheck(ctx context.Context, p Pair, now int64, err error) {
	next := p
	next.NextCheckAt, next.RetryNotBefore = now+30, 0
	if p.QuarantinedAt != 0 {
		next.NextCheckAt = now + pendingQuarantineAge
		if now-p.PendingSince < pendingReviewAge {
			next.NextCheckAt = min(next.NextCheckAt, p.PendingSince+pendingReviewAge)
		}
	}
	var failure *APIError
	if errors.As(err, &failure) {
		if failure.Status == 401 || failure.Status == 403 || failure.Status == 404 {
			next.Status = "pending_review"
		}
		if failure.RetryAfter > 0 {
			// Whole-second storage must never round a retry down.
			next.RetryNotBefore = now + 1 + int64((failure.RetryAfter+time.Second-1)/time.Second)
			next.NextCheckAt = max(next.NextCheckAt, next.RetryNotBefore)
		}
	}
	unlock, lockErr := s.lock(ctx)
	if lockErr != nil {
		return
	}
	defer unlock()
	id, idErr := s.existingInstallation()
	pairs, readErr := s.pairs()
	if idErr != nil || id != p.InstallationID || readErr != nil || pairs[p.PairID] != p || !pairRecoveryCurrent(ctx) {
		return
	}
	_ = s.savePairLocked(next)
}

func reconcilePendingPairs(ctx context.Context, s Store, api API, origin string) time.Duration {
	checkPendingAt(ctx, s, api, origin, "", time.Now().Unix(), false)
	return runtimePairInterval
}

// Bounded maintenance is independent of the result of the caller's setup.
// Never claim on behalf of a user or send a credential to a different origin.
func checkPendingAt(ctx context.Context, s Store, api API, origin, exclude string, now int64, force bool) {
	started := time.Now()
	origin = strings.TrimSuffix(origin, "/")
	if !validRuntimeOrigin(origin) || !pairRecoveryCurrent(ctx) {
		return
	}
	for _, p := range s.pendingChecks(ctx, origin, exclude, now, force) {
		if !pairRecoveryCurrent(ctx) || checkUninstallFence(s) != nil {
			return
		}
		// A previous request can outlive the user's abandonment or a new
		// installation. Do not use a credential from a stale batch snapshot.
		current := doctorReadCatalog(s)
		if current.pairs[p.PairID] != p {
			continue
		}
		if reason := current.pairReason(p.PairID, p); reason != "" {
			if terminal := current.pendingRetirement(p); reason == "pair_retirement_pending" && terminal != "" {
				_ = s.retirePairIfCurrent(ctx, p.PairID, terminal, true, &p)
			}
			continue
		}
		check, cancel := context.WithTimeout(ctx, 6*time.Second)
		v, err := api.request(check, p, http.MethodGet, "/v1/pairs/"+p.PairID, nil)
		cancel()
		received := now + int64(time.Since(started)/time.Second)
		if !pairRecoveryCurrent(ctx) {
			return
		}
		switch reason := confirmedPairRetirement(p, v, err); {
		case reason != "":
			err = s.retirePairIfCurrent(ctx, p.PairID, reason, true, &p)
		case err == nil && activePairResponse(p, v):
			err = s.transitionPair(ctx, p, "active")
		default:
			s.deferPendingCheck(ctx, p, received, err)
			var failure *APIError
			if errors.As(err, &failure) && failure.Status == http.StatusTooManyRequests {
				return
			}
			continue
		}
		if err != nil {
			s.deferPendingCheck(ctx, p, received, err)
		}
	}
}
