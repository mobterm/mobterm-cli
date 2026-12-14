package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
)

var errEventBinding = errors.New("notification_source_unconfirmed")

type runtimeSourceFrame struct {
	V       int        `json:"v"`
	Request replyFrame `json:"request"`
	Locator *Locator   `json:"locator,omitempty"`
}

func parseRuntimeSource(raw []byte, p Pair) (*runtimeSourceFrame, error) {
	var f runtimeSourceFrame
	if decodeQuickResultObject(raw, &f) != nil || f.V != 1 || verifyReply("latest", f.Request, p) != nil ||
		f.Locator != nil && (f.Locator.validate() != nil || f.Locator.InstallationID != p.InstallationID) {
		return nil, errEventBinding
	}
	return &f, nil
}

// Recent state snapshots are not reminders and never enter the notification outbox.
type runtimeSnapshotBinding struct {
	Event       string           `json:"event"`
	Envelope    string           `json:"envelope"`
	Locator     string           `json:"locator"`
	Interaction *InteractionHint `json:"interaction,omitempty"`
	Approval    *ApprovalHint    `json:"approval,omitempty"`
}

func boundRuntimeSnapshot(s Store, p Pair, event, envelope string) (delivery, error) {
	db, err := loadRuns(s)
	if err != nil {
		return delivery{}, err
	}
	for _, r := range db.Runs {
		for _, b := range r.RuntimeSnapshots[p.PairID] {
			if b.Event == event && b.Envelope == envelope {
				return delivery{PairID: p.PairID, EventID: event, Kind: "state", EnvelopeDigest: envelope, LocatorHash: b.Locator, Interaction: b.Interaction, Approval: b.Approval}, nil
			}
		}
	}
	return delivery{}, errEventBinding
}

// For older records, recover the authenticated envelope identity from whichever
// original binding survived delivery. Never accept a caller-supplied locator alone.
func boundRuntimeEvent(s Store, p Pair, event, envelope string) (delivery, error) {
	k := deliveryKey(p.PairID, event)
	sh, err := s.loadShard(k)
	d, ok := sh.Records[k]
	if err != nil {
		return delivery{}, err
	}
	if !ok {
		return boundRuntimeSnapshot(s, p, event, envelope)
	}
	if d.PairID != p.PairID || d.EventID != event || !bodyHashPattern.MatchString(envelope) {
		return delivery{}, errEventBinding
	}
	if d.EnvelopeDigest == envelope || d.Envelope != nil && envelopeBodyDigest(*d.Envelope) == envelope ||
		d.Body != nil && d.Body.EnvelopeDigest == envelope || d.Reply != nil && d.Reply.Envelope == envelope ||
		visibleSourceCurrent(s, bodyIdentity{Pair: p.PairID, Event: event, Envelope: envelope}, d.VisibleSession) {
		return d, nil
	}
	return delivery{}, errEventBinding
}

type runtimeDecisionSource struct {
	Family   string `json:"family"`
	Pair     string `json:"pair"`
	Event    string `json:"event"`
	Envelope string `json:"envelope"`
}
type runtimeEventContextKey struct{}

func eventClaim(ctx context.Context, pair string) *runtimeDecisionSource {
	if f, ok := ctx.Value(runtimeEventContextKey{}).(runtimeEventFrame); ok {
		return &runtimeDecisionSource{f.Family, pair, f.Event, f.Envelope}
	}
	return nil
}

// A settled Decision retains only its own original envelope fingerprint. This
// makes a query independent of reminder cleanup or replacement of state snapshots.
func claimedEventReceipt(s Store, p Pair, f runtimeEventFrame) (delivery, error) {
	want := runtimeDecisionSource{f.Family, p.PairID, f.Event, f.Envelope}
	d := delivery{PairID: p.PairID, EventID: f.Event, EnvelopeDigest: f.Envelope, Kind: "needs_input"}
	if f.Family == "approval" {
		r, err := approvalRead(s, f.approval.RequestID)
		if err != nil || r.RuntimeSource == nil || *r.RuntimeSource != want || r.DecidingPair != p.PairID {
			return delivery{}, errEventBinding
		}
		d.Approval = &ApprovalHint{r.RequestID, r.Digest, r.ExpiresAt}
	} else {
		r, err := interactionRead(s, f.interaction.RequestID)
		if err != nil || r.RuntimeSource == nil || *r.RuntimeSource != want || r.Frame == nil || r.Frame.PairID != p.PairID {
			return delivery{}, errEventBinding
		}
		d.Interaction = &InteractionHint{V: 1, RequestID: r.RequestID, Digest: r.Digest, Kind: r.Kind, ExpiresAt: r.ExpiresAt}
	}
	return d, nil
}

func checkRuntimeEvent(ctx context.Context, s Store, api API, p Pair, event, envelope string) (delivery, error) {
	if err := refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
		return delivery{}, err
	}
	unlock, err := s.lockBodyRead(ctx)
	if err != nil {
		return delivery{}, err
	}
	defer unlock()
	if err := checkFreshRuntimeBusinessGrant(ctx, s); err != nil {
		return delivery{}, err
	}
	d, err := boundRuntimeEvent(s, p, event, envelope)
	if f, ok := ctx.Value(runtimeEventContextKey{}).(runtimeEventFrame); errors.Is(err, errEventBinding) && ok && f.Command == "status" {
		return claimedEventReceipt(s, p, f)
	}
	return d, err
}

func readRuntimeSource(ctx context.Context, s Store, api API, p Pair, f runtimeSourceFrame) (any, error) {
	d, err := checkRuntimeEvent(ctx, s, api, p, f.Request.Event, f.Request.Envelope)
	if err != nil {
		return nil, err
	}
	if f.Locator == nil {
		result, err := replyCommand(ctx, s, api, "latest", bytes.NewReader(interactionFrameBytes(f.Request)))
		if err != nil {
			return nil, err
		}
		_, err = checkRuntimeEvent(ctx, s, api, p, f.Request.Event, f.Request.Envelope)
		return result, err
	}
	raw, err := json.Marshal(f.Locator)
	if err != nil || d.LocatorHash != digest(string(raw)) {
		return nil, errEventBinding
	}
	if err = checkRemoteReplyPair(ctx, s, api, p); err != nil {
		return nil, err
	}
	result, err := checkTarget(ctx, s.existingInstallation, bytes.NewReader(interactionFrameBytes(f.Locator)), true)
	if err != nil {
		var failure targetFailure
		if errors.As(err, &failure) && failure.code == "target_invalid" {
			result = map[string]any{"v": 1, "status": "invalid"}
		} else {
			return nil, err
		}
	}
	_, err = checkRuntimeEvent(ctx, s, api, p, f.Request.Event, f.Request.Envelope)
	return result, err
}

type runtimeEventFrame struct {
	V           int             `json:"v"`
	Family      string          `json:"family"`
	Command     string          `json:"command"`
	Event       string          `json:"event_id"`
	Envelope    string          `json:"envelope_digest"`
	Request     json.RawMessage `json:"request"`
	approval    ApprovalFrame
	interaction InteractionFrame
}

func parseRuntimeEvent(version int, operation string, raw []byte, p Pair) (*runtimeEventFrame, error) {
	var f runtimeEventFrame
	if decodeQuickResultObject(raw, &f) != nil || f.V != version || !opaqueID.MatchString(f.Event) || !bodyHashPattern.MatchString(f.Envelope) {
		return nil, errEventBinding
	}
	var pair, request string
	switch f.Family {
	case "approval":
		if decodeQuickResultObject(f.Request, &f.approval) != nil || f.approval.V != 3 {
			return nil, errEventBinding
		}
		pair, request = f.approval.PairID, f.approval.RequestID
	case "interaction":
		if decodeQuickResultObject(f.Request, &f.interaction) != nil || f.interaction.V != 1 {
			return nil, errEventBinding
		}
		pair, request = f.interaction.PairID, f.interaction.RequestID
	default:
		return nil, errEventBinding
	}
	if pair != p.PairID || !opaqueID.MatchString(request) {
		return nil, errEventBinding
	}
	switch operation {
	case "inspect", "status":
		if f.Command != operation {
			return nil, errEventBinding
		}
	case "send":
		if f.Command != "release" && !(f.Family == "approval" && f.Command == "decide" || f.Family == "interaction" && f.Command == "respond") {
			return nil, errEventBinding
		}
	default:
		return nil, errEventBinding
	}
	return &f, nil
}

func runRuntimeEvent(ctx context.Context, s Store, api API, p Pair, f runtimeEventFrame) (any, error) {
	ctx = context.WithValue(ctx, runtimeEventContextKey{}, f)
	d, err := checkRuntimeEvent(ctx, s, api, p, f.Event, f.Envelope)
	if err != nil {
		return nil, err
	}
	if d.Kind != "needs_input" && d.Kind != "state" {
		return nil, errEventBinding
	}
	var result any
	if f.Family == "approval" {
		hint := d.Approval
		if hint == nil || hint.RequestID != f.approval.RequestID {
			return nil, errEventBinding
		}
		r, err := approvalRead(s, hint.RequestID)
		if err != nil || r.Digest != hint.Digest || r.ExpiresAt != hint.ExpiresAt || r.Locator.InstallationID != p.InstallationID {
			return nil, errEventBinding
		}
		if f.Command == "decide" && (f.approval.Action != "deny" || r.Agent == "opencode") {
			return nil, errors.New("interaction_native_review_required")
		}
		result, err = approvalCommand(ctx, s, api, f.Command, bytes.NewReader(interactionFrameBytes(f.approval)))
		if err != nil {
			return nil, err
		}
	} else {
		hint := d.Interaction
		if hint == nil || hint.UnavailableReason != "" && f.Command != "inspect" && f.Command != "status" || hint.RequestID != f.interaction.RequestID {
			return nil, errEventBinding
		}
		r, err := interactionRead(s, hint.RequestID)
		r = r.forCodexPair(p.PairID)
		if err != nil || r.Kind != hint.Kind || r.Digest != hint.Digest || r.ExpiresAt != hint.ExpiresAt || r.installationID() != p.InstallationID {
			return nil, errEventBinding
		}
		if r.CodexRuntime != nil && f.Command != "inspect" && f.Command != "status" {
			return nil, errors.New("interaction_native_review_required")
		}
		if f.Command == "respond" && !runtimeInteractionAction(f.V, r, f.interaction.Action) {
			return nil, errors.New("interaction_native_review_required")
		}
		result, err = interactionCommand(ctx, s, api, f.Command, bytes.NewReader(interactionFrameBytes(f.interaction)))
		if err != nil {
			return nil, err
		}
	}
	_, err = checkRuntimeEvent(ctx, s, api, p, f.Event, f.Envelope)
	return result, err
}

func runtimeInteractionAction(version int, r InteractionRecord, action string) bool {
	// The native handler verifies the signed request, the original form schema
	// or v2 deny scope, and the current Agent policy under its claim lock.
	switch r.Kind {
	case "approval", "planApproval":
		return action == "deny" && (r.Agent != "opencode" || version == 2 && r.Kind == "approval")
	case "question", "form":
		return action == "answer" || action == "cancel"
	case "elicitation":
		return action == "decline" || action == "cancel" || version == 2 && r.Agent == "claude" && action == "accept"
	}
	return false
}

func checkNativeEventGrant(ctx context.Context, s Store, mutation bool) error {
	if mutation {
		return runtimeBusinessClaim(ctx, s)
	}
	return checkFreshRuntimeBusinessGrant(ctx, s)
}
