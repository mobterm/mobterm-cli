package cli

import (
	"context"
	"errors"
	"time"
)

// Legacy phones see an approval-v3 view of the same native interaction. Only
// its digest and original recipients persist alongside the canonical receipt.
type openCodeLegacyApproval struct {
	Digest string           `json:"digest"`
	Pairs  map[string]int64 `json:"pairs"`
}

func legacyOpenCodeOperation(spec InteractionSpec) ([]byte, error) {
	a := Activity{Agent: spec.Agent, Session: spec.SessionID, Run: spec.RunID}
	input := activityInput{ToolName: "permission", ToolInput: spec.NativeInput, ToolUseID: spec.NativeID}
	return approvalOperation(spec.Locator, a, input, spec.RequestID, spec.CreatedAt, spec.ExpiresAt)
}

func (r *InteractionRecord) addLegacyApprovalAudience(ctx context.Context, s Store, api API, spec InteractionSpec, pairs map[string]Pair) error {
	if r.Agent != "opencode" || r.Kind != "approval" {
		return nil
	}
	configured, err := localApprovals(s, "")
	if err != nil && len(configured) == 0 {
		return err
	}
	raw, err := legacyOpenCodeOperation(spec)
	if err != nil {
		// The complete request cannot be represented by approval v3.
		return nil
	}
	legacy := openCodeLegacyApproval{Digest: digest(string(raw)), Pairs: map[string]int64{}}
	for id, p := range pairs {
		if _, current := r.Pairs[id]; current || configured[id][r.Agent] <= 0 || p.Status != "active" || p.InstallationID != r.Locator.InstallationID {
			continue
		}
		check, cancel := context.WithTimeout(ctx, 2*time.Second)
		c, err := runCapabilities(check, s, api, p)
		cancel()
		if err == nil && c.Enabled && c.States && c.Inbox && c.Approvals[r.Agent] {
			legacy.Pairs[id] = c.PolicyGeneration
		}
	}
	if len(legacy.Pairs) > 0 {
		r.LegacyApproval = &legacy
	}
	return nil
}

func (r InteractionRecord) legacyApprovalView() (ApprovalRequest, error) {
	if r.Agent != "opencode" || r.Kind != "approval" || r.LegacyApproval == nil {
		return ApprovalRequest{}, errors.New("invalid_approval_context")
	}
	v := ApprovalRequest{RuntimeSource: r.RuntimeSource, SharedInteraction: true, V: 3, RequestID: r.RequestID, Digest: r.LegacyApproval.Digest, Agent: r.Agent, Locator: r.Locator,
		ExpiresAt: r.ExpiresAt, CreatedAt: r.CreatedAt, PID: r.PID, Birth: r.Birth, ParentPID: r.ParentPID, ParentBirth: r.ParentBirth, LogicalSession: r.LogicalSession,
		State: r.State, Pairs: r.LegacyApproval.Pairs}
	if r.RequestJSON != "" {
		var spec InteractionSpec
		if interactionJSON([]byte(r.RequestJSON), &spec) != nil {
			return v, errors.New("invalid_approval_context")
		}
		raw, err := legacyOpenCodeOperation(spec)
		if err != nil || digest(string(raw)) != v.Digest {
			return v, errors.New("invalid_approval_context")
		}
		v.OperationJSON = string(raw)
		v.Session, v.Run, v.Instance = spec.SessionID, spec.RunID, spec.RuntimeIdentity
	}
	if r.Frame != nil && r.LegacyApproval.Pairs[r.Frame.PairID] > 0 {
		v.DecidingPair, v.DecisionID, v.Action, v.DecisionGeneration = r.Frame.PairID, r.Frame.DecisionID, r.Frame.Action, r.Frame.PolicyGeneration
	}
	return v, nil
}

// Caller holds the common Store lock after checking the v3 proof and original
// source. Both protocols compete on the same pending -> recorded transition.
func recordLegacyInteractionLocked(s Store, v ApprovalRequest, f ApprovalFrame) (any, error) {
	r, err := interactionRead(s, v.RequestID)
	if err != nil {
		return nil, err
	}
	if r.State != "pending" || r.Frame != nil || r.LegacyApproval == nil || r.LegacyApproval.Digest != f.Digest ||
		r.LegacyApproval.Pairs[f.PairID] != f.PolicyGeneration || !accessGenerationCurrent(s, f.PairID, f.PolicyGeneration) || (f.Action != "allow_once" && f.Action != "release") || !interactionSourceCurrent(s, r) {
		return nil, errors.New("approval_conflict")
	}
	r.RuntimeSource = v.RuntimeSource
	r.Frame = &InteractionFrame{PairID: f.PairID, DecisionID: f.DecisionID, PolicyGeneration: f.PolicyGeneration, Action: f.Action, ResponseJSON: "{}", ResponseDigest: digest("{}")}
	r.State = "decision_recorded"
	if f.Action == "release" {
		r.State, r.RequestJSON, r.Frame.ResponseJSON = "released", "", ""
	}
	if err := saveInteractionTransitionLocked(s, r); err != nil {
		return nil, err
	}
	v.State = r.State
	return approvalResult(v, f.PairID, f.PolicyGeneration, false), nil
}

// The original audience decides which policy must still authorize native I/O.
// A legacy Pair cannot acquire the interaction protocol's deny action.
func interactionDispatchEligible(ctx context.Context, s Store, api API, p Pair, r InteractionRecord) error {
	if r.Workspace != nil && r.Workspace.Claim != "" {
		if r.Frame == nil || r.Frame.PairID != p.PairID {
			return errors.New("authorization_changed")
		}
		return r.Workspace.authorize(ctx, s, api, p)
	}
	if r.LegacyApproval != nil && r.LegacyApproval.Pairs[p.PairID] > 0 {
		v, err := r.legacyApprovalView()
		if err != nil {
			return err
		}
		if r.Frame == nil || r.Frame.Action != "allow_once" {
			return errors.New("approval_conflict")
		}
		return approvalEligible(ctx, s, api, p, v, v.Pairs[p.PairID])
	}
	return interactionEligible(ctx, s, api, p, r, r.Pairs[p.PairID])
}

func (r InteractionRecord) locallyAllowed(s Store, m InteractionPolicy, id string) bool {
	if r.Workspace != nil && r.Workspace.Claim != "" {
		return r.Frame != nil && r.Frame.PairID == id && r.Workspace.eligible(s, id)
	}
	if r.LegacyApproval != nil && r.LegacyApproval.Pairs[id] > 0 {
		legacy, err := localApprovals(s, id)
		return err == nil && legacy[id][r.Agent] > 0 && accessGenerationCurrent(s, id, r.LegacyApproval.Pairs[id])
	}
	return r.Pairs[id] > 0 && m[id][r.Agent][r.Kind] > 0 && accessGenerationCurrent(s, id, r.Pairs[id])
}

func (r InteractionRecord) hasLocalParticipant(s Store, m InteractionPolicy) bool {
	if r.Workspace.active(s) {
		return true
	}
	for id := range r.Pairs {
		if r.locallyAllowed(s, m, id) {
			return true
		}
	}
	if r.LegacyApproval != nil {
		legacy, err := localApprovals(s, "")
		if err == nil || len(legacy) > 0 {
			for id := range r.LegacyApproval.Pairs {
				if legacy[id][r.Agent] > 0 && accessGenerationCurrent(s, id, r.LegacyApproval.Pairs[id]) {
					return true
				}
			}
		}
	}
	return false
}

// Apply per-Pair wire projection before sealing the state or reminder.
func projectOpenCodeApproval(s Store, pair string, payload *RunPayload) {
	hint := payload.Interaction
	if payload.Agent != "opencode" || hint == nil || hint.Kind != "approval" {
		return
	}
	r, err := interactionRead(s, hint.RequestID)
	if err != nil || r.Digest != hint.Digest || r.LegacyApproval == nil || r.LegacyApproval.Pairs[pair] <= 0 {
		return
	}
	payload.Approval = &ApprovalHint{RequestID: r.RequestID, Digest: r.LegacyApproval.Digest, ExpiresAt: r.ExpiresAt}
	payload.Interaction = nil
}
