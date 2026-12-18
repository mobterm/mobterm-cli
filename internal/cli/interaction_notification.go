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

// notificationQuestionPreview runs under the intent writer lock after policy
// negotiation. It can omit display text without changing delivery or granting
// access. In particular, a read-only Codex Pair must be allowed to inspect its
// own view of this exact request, including its distinct digest.
func notificationQuestionPreview(s Store, p Pair, c RunCapabilities, activity RunPayload) string {
	h := activity.Interaction
	if !c.Enabled || !c.States || !c.Inbox || h == nil || activity.State != "waiting_input" ||
		h.ExpiresAt <= time.Now().Unix() || !interactionCurrentPair(s, p) {
		return ""
	}
	var request InteractionRecord
	if h.UnavailableReason == "" {
		current, ok := currentNotificationRequest(s, h, p.PairID)
		if !ok || current.Pairs[p.PairID] != c.PolicyGeneration {
			return ""
		}
		request = current
	} else if activity.codexQuestion() {
		original, err := interactionRead(s, h.RequestID)
		if err != nil {
			return ""
		}
		request, err = currentCodexInspection(s, p, c, original.forCodexPair(p.PairID))
		if err != nil || request.State != "unavailable" {
			return ""
		}
	} else if activity.Agent == "codex" && h.Kind == "question" && h.UnavailableReason == codexQuestionReason {
		// A terminal-bound synchronous Codex question has no responder.
		current, err := interactionRead(s, h.RequestID)
		_, participant := current.Pairs[p.PairID]
		rows, accessErr := readAccess(s)
		row, unified := rows[p.PairID]
		id, installErr := s.existingInstallation()
		if err != nil || !participant || current.State != "unavailable" || accessErr != nil || installErr != nil ||
			id != p.InstallationID || unified && (!row.grants(p, p.PairID, id) || row.Generation != c.PolicyGeneration) {
			return ""
		}
		request = current
	} else {
		return ""
	}
	if request.Agent != activity.Agent || request.installationID() != p.InstallationID || request.Locator != activity.Locator ||
		request.Digest != h.Digest || request.Kind != h.Kind || request.ExpiresAt != h.ExpiresAt || request.UnavailableReason != h.UnavailableReason {
		return ""
	}
	var spec InteractionSpec
	if interactionJSON([]byte(request.RequestJSON), &spec) != nil || spec.Agent != activity.Agent ||
		spec.RequestID != h.RequestID || spec.Kind != h.Kind || spec.ExpiresAt != h.ExpiresAt ||
		spec.SessionID != activity.SessionID || spec.RunID != activity.RunID ||
		spec.Locator != activity.Locator || spec.InstallationID != activity.InstallationID {
		return ""
	}
	return questionPrompt(spec)
}

// Project only the first native prompt. Message/description fields can contain
// choices, defaults, tool arguments, approval text or other private metadata.
func questionPrompt(spec InteractionSpec) string {
	switch spec.Agent {
	case "codex":
		var input struct {
			Questions []struct{ Question, Title string }
		}
		// The native parser sets Message only after validating the complete
		// schema. The message itself also contains choices, so never send it.
		if spec.Message == "" || json.Unmarshal(spec.ToolInput, &input) != nil || len(input.Questions) == 0 {
			return ""
		}
		if spec.Kind == "question" && spec.ToolName == "request_user_input" {
			return input.Questions[0].Question
		}
		if spec.Kind == "followupMessage" && spec.ToolName == "request_user_input_async" {
			return input.Questions[0].Title
		}
	case "claude":
		if spec.Kind == "question" && spec.ToolName == "AskUserQuestion" && len(spec.Fields) > 0 {
			return spec.Fields[0].Label
		}
	case "opencode":
		var metadata struct{ Kind string }
		if spec.Kind == "form" && json.Unmarshal(spec.NativeMetadata, &metadata) == nil && metadata.Kind == "question" &&
			len(spec.Fields) > 0 && spec.Fields[0].Type != "external" && spec.Fields[0].Label != spec.Fields[0].ID {
			return spec.Fields[0].Label
		}
	}
	return ""
}
