package cli

import (
	"context"
	"crypto/hmac"
	"errors"
)

func approvalLocalAuthority(s Store, p Pair, agent string) bool {
	m, err := localApprovals(s, p.PairID)
	return err == nil && m[p.PairID][agent] > 0 && interactionCurrentPair(s, p)
}

// A receipt has a distinct signed action. Neither an expired request nor a
// business-policy change permits this frame to submit or replay a decision.
func approvalStatus(ctx context.Context, s Store, api API, p Pair, r ApprovalRequest, f ApprovalFrame) (any, error) {
	generation := r.DecisionGeneration
	// Records written before receipt negotiation have the generation in Pairs.
	if generation == 0 {
		generation = r.Pairs[p.PairID]
	}
	if !opaqueID.MatchString(f.DecisionID) || f.Action != "status" || r.DecisionID != f.DecisionID || r.DecidingPair != p.PairID ||
		f.Digest != r.Digest || f.ExpiresAt != r.ExpiresAt || f.PolicyGeneration != generation ||
		p.Status != "active" || p.InstallationID != r.Locator.InstallationID {
		return nil, errors.New("approval_receipt_unavailable")
	}
	key, err := decode64(p.EncryptionKey, 32)
	if err != nil {
		return nil, err
	}
	proof, err := approvalMAC(key, f)
	if err != nil || !hmac.Equal([]byte(proof), []byte(f.Proof)) {
		return nil, errors.New("approval_receipt_unavailable")
	}
	// The Pair sender must still authenticate at its original API. A missing v2
	// route has no authenticated receipt. Business flags may all have been revoked.
	c, err := runCapabilities(ctx, s, api, p)
	if err != nil {
		return nil, err
	}
	if c.V != 2 || !interactionCurrentPair(s, p) {
		return nil, errors.New("pair_not_active")
	}
	result := approvalResult(r, p.PairID, generation, false)
	result["decision_id"], result["action"] = r.DecisionID, r.Action
	return result, nil
}
