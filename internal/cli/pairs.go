package cli

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type retiredPair struct {
	PairRef         string `json:"pair_ref"`
	Status          string `json:"status"`
	RetiredAt       int64  `json:"retired_at"`
	OriginRef       string `json:"origin_ref,omitempty"`
	InstallationRef string `json:"installation_ref,omitempty"`
}

func (h retiredPair) confirmed() bool {
	switch h.Status {
	case "local_retired", "revoked", "expired", "installation_replaced", "abandoned":
		return h.RetiredAt > 0
	}
	return false
}

func (s Store) retirePair(ctx context.Context, id, reason string, pendingOnly bool) error {
	return s.retirePairIfCurrent(ctx, id, reason, pendingOnly, nil)
}
func (s Store) retirePairIfCurrent(ctx context.Context, id, reason string, pendingOnly bool, expected *Pair) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	pairs, err := s.pairs()
	if err != nil {
		return err
	}
	p, ok := pairs[id]
	if !ok {
		return errors.New("pair_not_found")
	}
	if p.PairID != id || expected != nil && p != *expected {
		return errors.New("pair_operation_superseded")
	}
	if pendingOnly && !p.pending() {
		return errors.New("only_pending_attempt_can_be_abandoned")
	}
	if !pairRecoveryCurrent(ctx) || pendingOnly && checkUninstallFence(s) != nil {
		return errors.New("pair_operation_superseded")
	}
	// Persist the marker before the credentials commit; a retry resumes deletion.
	if err = s.recordRetirementLocked(id, reason, p.APIURL, p.InstallationID); err != nil {
		return err
	}
	delete(pairs, id)
	if err = s.writeJSON("pairs.json", pairs); err != nil {
		return err
	}
	return s.pruneBodies("", digest(strings.TrimSuffix(p.APIURL, "/")+"\n"+id), time.Now().Unix(), 0, 0)
}
func reconcilePairs(ctx context.Context, s Store, a API, id string) (map[string]any, error) {
	pairs, err := s.pairs()
	if err != nil {
		return nil, err
	}
	results := []map[string]any{}
	var last error
	if _, present := pairs[id]; id == "" || !present {
		last = s.reconcileRetiredGrants(ctx, id, "")
	}
	for pid, p := range pairs {
		if id != "" && id != pid {
			continue
		}
		remote, e := a.request(ctx, p, "GET", "/v1/pairs/"+pid, nil)
		state, _ := remote["status"].(string)
		if reason := confirmedPairRetirement(p, remote, e); reason != "" {
			state = reason
			e = s.retirePairIfCurrent(ctx, pid, state, false, &p)
		} else if e == nil && activePairResponse(p, remote) {
			e = s.transitionPair(ctx, p, "active")
		} else if e == nil && state == "pending" {
			state = p.Status
		} else if failure, ok := e.(*APIError); ok && failure.Status == http.StatusBadGateway && failure.Code == "proxy_rejected" {
			// The upstream never checked this Pair, including a pending claim.
			state = "api_unavailable"
		} else {
			var ae *APIError
			state = "credentials_review_required"
			original := p
			if p.Status == "pending" || p.Status == "pending_review" {
				p.Status = "pending_review"
			} else if errors.As(e, &ae) && (ae.Status == 401 || ae.Status == 403 || ae.Status == 404) || e == nil {
				p.Status = "review_required"
			}
			if saveErr := s.transitionPair(ctx, original, p.Status); saveErr != nil {
				e = saveErr
			}
		}
		v := map[string]any{"pair_id": pid, "status": state}
		if e != nil {
			last = e
			v["error"] = "pair_status_unconfirmed"
		}
		results = append(results, v)
	}
	return map[string]any{"v": 1, "pairs": results}, last
}

// Retirement markers are never evicted: a late setup can outlive any normal
// command timeout. Bound new identities explicitly instead of reopening old IDs.
const maxRetiredPairs = 4096

type RetirePacket struct {
	V              int    `json:"v"`
	APIURL         string `json:"api_url"`
	PairID         string `json:"pair_id"`
	InstallationID string `json:"installation_id"`
}

func (p RetirePacket) validate() error {
	u, err := url.Parse(p.APIURL)
	if p.V != 1 || !opaqueID.MatchString(p.PairID) || !opaqueID.MatchString(p.InstallationID) || err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return errors.New("invalid retirement identity or HTTPS origin")
	}
	return nil
}
func retireLocalPair(ctx context.Context, s Store, in io.Reader) (map[string]any, error) {
	var p RetirePacket
	if err := readFrameContext(ctx, in, &p); err != nil {
		return nil, err
	}
	if err := p.validate(); err != nil {
		return nil, err
	}
	// Freeze the expected record before acquiring the write lock; a changed
	// credential/status cannot be silently adopted by this management operation.
	expected, err := s.pairs()
	if err != nil {
		return nil, err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	pairs, err := s.pairs()
	if err != nil {
		return nil, err
	}
	old, exists := pairs[p.PairID]
	before, expectedExists := expected[p.PairID]
	if exists != expectedExists || exists && old != before {
		return nil, errors.New("pair_operation_superseded")
	}
	if exists && (old.PairID != p.PairID || old.InstallationID != p.InstallationID || strings.TrimSuffix(old.APIURL, "/") != strings.TrimSuffix(p.APIURL, "/")) {
		return nil, errors.New("pair_identity_changed")
	}
	if err = s.recordRetirementLocked(p.PairID, "local_retired", p.APIURL, p.InstallationID); err != nil {
		return nil, err
	}
	if exists {
		delete(pairs, p.PairID)
		if err = s.writeJSON("pairs.json", pairs); err != nil {
			return nil, err
		}
	}
	if err = s.pruneBodies("", digest(strings.TrimSuffix(p.APIURL, "/")+"\n"+p.PairID), time.Now().Unix(), 0, 0); err != nil {
		return nil, err
	}
	persisted, err := s.pairs()
	if err != nil {
		return nil, err
	}
	if _, remains := persisted[p.PairID]; remains {
		return nil, errors.New("pair_retirement_unconfirmed")
	}
	status := "local_absent"
	if exists {
		status = "local_retired"
	}
	return map[string]any{"v": 1, "ok": true, "api_url": p.APIURL, "pair_id": p.PairID, "installation_id": p.InstallationID, "status": status}, nil
}

// Caller holds the Store lock. Markers contain no credentials and are never
// evicted: an interrupted setup may resume after arbitrarily many later pairs.
func (s Store) recordRetirementLocked(id, reason, apiURL, installationID string) error {
	if current, err := s.existingInstallation(); err != nil || current != installationID {
		return errors.New("installation_changed")
	}
	var history []retiredPair
	if err := s.readJSON("pair-history.json", &history); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	ref, origin, installation := digest(id), digest(strings.TrimSuffix(apiURL, "/")), digest(installationID)
	recorded := false
	for _, h := range history {
		if h.PairRef == ref {
			if h.OriginRef != "" && h.OriginRef != origin || h.InstallationRef != "" && h.InstallationRef != installation {
				return errors.New("retirement_identity_changed")
			}
			recorded = true
		}
	}
	if !recorded && len(history) >= maxRetiredPairs {
		return errors.New("retired_pair_capacity_reached")
	}
	if err := invalidateAccessLocked(s, id, false); err != nil {
		return err
	}
	if err := removeReplyActivationLocked(s, id, ""); err != nil {
		return err
	}
	if !recorded {
		history = append(history, retiredPair{PairRef: ref, Status: reason, RetiredAt: time.Now().Unix(), OriginRef: origin, InstallationRef: installation})
		if err := s.writeJSON("pair-history.json", history); err != nil {
			return err
		}
	}
	// The durable marker already blocks setup and replyPair. Finish the grant
	// before deleting the credentials so an interrupted write stays retryable.
	if err := s.retireRuntimeGrantsLocked(origin, installationID, map[string]bool{ref: true}); err != nil {
		return err
	}
	return invalidateAccessLocked(s, id, true)
}

// Older versions could finish removing credentials while leaving a live
// Runtime grant. Only a scoped retirement marker can authorize that repair.
func (s Store) reconcileRetiredGrants(ctx context.Context, id, origin string) error {
	dir := filepath.Join(s.Dir, "runtime-v1")
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	var history []retiredPair
	if err = doctorReadJSON(filepath.Join(s.Dir, "pair-history.json"), 2<<20, &history); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || len(history) > maxRetiredPairs {
		return errors.New("retirement_history_unverified")
	}
	installation, err := s.existingInstallation()
	if err != nil {
		return err
	}
	pairs, err := s.pairs()
	if err != nil {
		return err
	}
	present := make(map[string]bool, len(pairs))
	for pid := range pairs {
		present[digest(pid)] = true
	}
	targets := map[string]map[string]bool{}
	installRef, filter, originRef := digest(installation), digest(id), digest(origin)
	for _, h := range history {
		if id != "" && h.PairRef != filter || origin != "" && h.OriginRef != originRef ||
			present[h.PairRef] || h.InstallationRef != installRef ||
			!bodyHashPattern.MatchString(h.OriginRef) || !h.confirmed() {
			continue
		}
		if targets[h.OriginRef] == nil {
			targets[h.OriginRef] = map[string]bool{}
		}
		targets[h.OriginRef][h.PairRef] = true
	}
	if len(targets) == 0 {
		return nil
	}
	if origin != "" {
		if !pairRecoveryCurrent(ctx) {
			return errors.New("pair_operation_superseded")
		}
		return s.retireRuntimeGrantsLocked(originRef, installation, targets[originRef])
	}
	// Only open existing, matching records. Installation history can span
	// thousands of old origins while the current store has very few scopes.
	names, err := doctorRecordNames(ctx, dir, 160, func(name string) bool {
		key, ok := strings.CutSuffix(name, ".json")
		return ok && targets[key] != nil
	})
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := strings.TrimSuffix(name, ".json")
		if err := s.retireRuntimeGrantsLocked(key, installation, targets[key]); err != nil {
			return err
		}
	}
	return nil
}
