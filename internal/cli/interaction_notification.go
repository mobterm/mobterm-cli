package cli

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// Older outbox shards stored only the sealed payload for interaction hints.
// Recover the original field once, under the outbox claim lock. Plaintext
// never leaves the process and the original sealed bytes are never changed.
func restoreInteractionHint(s Store, d *delivery) error {
	if d.InteractionChecked || d.Envelope == nil || d.Envelope.V != 2 || d.Envelope.Kind != "needs_input" || d.Approval != nil {
		return nil
	}
	pairs, err := s.pairs()
	if err != nil {
		return err
	}
	p, ok := pairs[d.PairID]
	if !ok || p.Status != "active" {
		return nil
	}
	key, err := decode64(p.EncryptionKey, 32)
	if err != nil {
		return err
	}
	plain, err := authenticatePayload(key, *d.Envelope)
	if err != nil {
		return err
	}
	var payload struct {
		Interaction *InteractionHint `json:"interaction"`
	}
	if err := json.Unmarshal(plain, &payload); err != nil {
		return err
	}
	d.Interaction, d.InteractionChecked = payload.Interaction, true
	return nil
}
func currentNotificationRequest(s Store, h *InteractionHint, pair string) (InteractionRecord, bool) {
	r, err := interactionRead(s, h.RequestID)
	if err != nil || r.Digest != h.Digest || r.Kind != h.Kind || r.ExpiresAt != h.ExpiresAt || r.ExpiresAt <= time.Now().Unix() || r.State != "pending" || r.Pairs[pair] <= 0 || !interactionAlive(r) || !interactionSourceCurrent(s, r) {
		return r, false
	}
	m, err := localInteractions(s, pair)
	return r, err == nil && m[pair][r.Agent][r.Kind] > 0 && accessGenerationCurrent(s, pair, r.Pairs[pair])
}
func interactionNotificationValid(s Store, h *InteractionHint, pair string) bool {
	_, ok := currentNotificationRequest(s, h, pair)
	return ok
}
func interactionNotificationEligible(ctx context.Context, s Store, api API, p Pair, h *InteractionHint) error {
	r, ok := currentNotificationRequest(s, h, p.PairID)
	if !ok {
		return errors.New("interaction_resolved")
	}
	if err := interactionEligible(ctx, s, api, p, r, r.Pairs[p.PairID]); err != nil {
		return err
	}
	if !interactionNotificationValid(s, h, p.PairID) {
		return errors.New("interaction_resolved")
	}
	return nil
}
