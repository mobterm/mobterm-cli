package cli

import (
	"bytes"
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type InteractionHint struct {
	UnavailableReason string `json:"unavailable_reason,omitempty"`
	V                 int    `json:"v"`
	RequestID         string `json:"request_id"`
	Digest            string `json:"digest"`
	Kind              string `json:"kind"`
	ExpiresAt         int64  `json:"expires_at"`
}
type InteractionFrame struct {
	V                int    `json:"v"`
	PairID           string `json:"pair_id"`
	RequestID        string `json:"request_id"`
	Digest           string `json:"digest,omitempty"`
	Kind             string `json:"kind,omitempty"`
	Action           string `json:"action,omitempty"`
	ResponseJSON     string `json:"response_json,omitempty"`
	ResponseDigest   string `json:"response_digest,omitempty"`
	DecisionID       string `json:"decision_id,omitempty"`
	PolicyGeneration int64  `json:"policy_generation,omitempty"`
	RequestRevision  int64  `json:"request_revision,omitempty"`
	ExpiresAt        int64  `json:"expires_at,omitempty"`
	Proof            string `json:"proof,omitempty"`
}
type InteractionDecision struct {
	RequestVersion int    `json:"request_version,omitempty"`
	RequestID      string `json:"request_id"`
	Digest         string `json:"digest"`
	Action         string `json:"action"`
	ResponseJSON   string `json:"response_json"`
	ExpiresAt      int64  `json:"expires_at"`
	OwnerToken     string `json:"owner_token"`
}
type InteractionOutput struct {
	Value     any
	RequestID string
}
type InteractionRecord struct {
	Workspace            *workspacePrompt        `json:"workspace,omitempty"`
	CodexReadOnlyDigest  string                  `json:"codex_read_only_digest,omitempty"`
	CodexRuntime         *codexRuntimeSource     `json:"codex_runtime,omitempty"`
	RuntimeSource        *runtimeDecisionSource  `json:"runtime_source,omitempty"`
	LegacyApproval       *openCodeLegacyApproval `json:"legacy_approval,omitempty"`
	PermissionGroup      string                  `json:"permission_group,omitempty"`
	LogicalSession       string                  `json:"logical_session,omitempty"`
	ChildRunKey          string                  `json:"claude_child_run_key,omitempty"`
	ExpectedNativeID     string                  `json:"expected_native_id,omitempty"`
	ExpectedSession      string                  `json:"expected_session,omitempty"`
	ExpectedAnswerDigest string                  `json:"expected_answer_digest,omitempty"`
	UnavailableReason    string                  `json:"unavailable_reason,omitempty"`
	V                    int                     `json:"v"`
	RequestID            string                  `json:"request_id"`
	Digest               string                  `json:"digest"`
	Kind                 string                  `json:"kind"`
	Agent                string                  `json:"agent"`
	RequestJSON          string                  `json:"request_json,omitempty"`
	Locator              Locator                 `json:"locator"`
	NativeIdentity       string                  `json:"native_identity"`
	PID                  int                     `json:"pid"`
	Birth                string                  `json:"birth"`
	ParentPID            int                     `json:"parent_pid"`
	ParentBirth          string                  `json:"parent_birth"`
	ExpiresAt            int64                   `json:"expires_at"`
	CreatedAt            int64                   `json:"created_at"`
	Revision             int64                   `json:"request_revision"`
	State                string                  `json:"state"`
	Pairs                map[string]int64        `json:"pairs"`
	Frame                *InteractionFrame       `json:"frame,omitempty"`
	OwnerToken           string                  `json:"owner_token"`
	Evidence             string                  `json:"evidence,omitempty"`
}
type InteractionCapabilities struct {
	V                    int                        `json:"v"`
	PairID               string                     `json:"pair_id"`
	InstallationID       string                     `json:"installation_id"`
	Enabled              bool                       `json:"enabled"`
	Protocols            []int                      `json:"interaction_protocols"`
	PolicyGeneration     int64                      `json:"policy_generation"`
	CapabilityGeneration int64                      `json:"capability_generation"`
	ExpiresAt            int64                      `json:"expires_at"`
	Interactions         map[string]map[string]bool `json:"interactions"`
}
type InteractionPolicy map[string]map[string]map[string]int64

func interactionMAC(key []byte, f InteractionFrame) (string, error) {
	derived, e := hkdf.Key(sha256.New, key, []byte(f.PairID), "mobterm/interaction/1", 32)
	if e != nil {
		return "", e
	}
	m := hmac.New(sha256.New, derived)
	for _, v := range []string{"mobterm/interaction/1", f.PairID, f.RequestID, f.Digest, f.Kind, f.Action, f.ResponseDigest, f.DecisionID, strconv.FormatInt(f.PolicyGeneration, 10), strconv.FormatInt(f.RequestRevision, 10), strconv.FormatInt(f.ExpiresAt, 10)} {
		_ = binary.Write(m, binary.BigEndian, uint32(len(v)))
		_, _ = io.WriteString(m, v)
	}
	return base64.StdEncoding.EncodeToString(m.Sum(nil)), nil
}
func readInteractionFrame(ctx context.Context, in io.Reader, v any) error {
	return readStrictFrame(ctx, in, v, interactionFrameLimit)
}

func readStrictFrame(ctx context.Context, in io.Reader, v any, limit uint32) error {
	result := make(chan error, 1)
	go func() {
		var header [4]byte
		if _, e := io.ReadFull(in, header[:]); e != nil {
			result <- errors.New("invalid_interaction_frame")
			return
		}
		n := binary.BigEndian.Uint32(header[:])
		if n == 0 || n > limit {
			result <- errors.New("invalid_interaction_frame")
			return
		}
		raw := make([]byte, n)
		if _, e := io.ReadFull(in, raw); e != nil {
			result <- errors.New("truncated_interaction_frame")
			return
		}
		var tail [1]byte
		if n, e := in.Read(tail[:]); n != 0 || e != io.EOF {
			result <- errors.New("trailing_interaction_frame")
			return
		}
		result <- interactionJSON(raw, v)
	}()
	select {
	case e := <-result:
		return e
	case <-ctx.Done():
		return errors.New("interaction_frame_cancelled")
	}
}
func interactionCapabilities(ctx context.Context, s Store, api API, p Pair) (InteractionCapabilities, error) {
	var c InteractionCapabilities
	m, e := api.pairQuery(ctx, s, p, "GET", accessQuery(s, p, "/v2/pairs/"+p.PairID+"/interaction-capabilities"), nil)
	if e != nil {
		return c, e
	}
	return parseInteractionCapabilities(m, p)
}

func parseInteractionCapabilities(m map[string]any, p Pair) (InteractionCapabilities, error) {
	c, err := parseInteractionCapabilityEvidence(m, p)
	if err == nil && c.CapabilityGeneration < 1 {
		return c, errors.New("invalid_interaction_grant")
	}
	return c, err
}

// A default-off device has generation zero until it first negotiates v2.
// Such a receipt is valid evidence of the disabled state, never a grant.
func parseInteractionCapabilityEvidence(m map[string]any, p Pair) (InteractionCapabilities, error) {
	var c InteractionCapabilities
	for _, name := range []string{"v", "pair_id", "installation_id", "enabled", "interaction_protocols", "policy_generation", "capability_generation", "expires_at", "interactions"} {
		if m[name] == nil {
			return c, errors.New("invalid_interaction_grant")
		}
	}
	if _, ok := m["enabled"].(bool); !ok {
		return c, errors.New("invalid_interaction_grant")
	}
	raw, e := json.Marshal(m)
	if e != nil {
		return c, e
	}
	if interactionJSON(raw, &c) != nil || c.V != 1 || c.PairID != p.PairID || c.InstallationID != p.InstallationID || len(c.Protocols) != 1 || c.Protocols[0] != 1 || c.PolicyGeneration < 1 || c.PolicyGeneration >= 1<<53 || c.CapabilityGeneration < 0 || c.CapabilityGeneration >= 1<<53 || c.Enabled && c.CapabilityGeneration == 0 || c.ExpiresAt <= time.Now().Unix() || c.ExpiresAt > time.Now().Unix()+61 || len(c.Interactions) != 4 {
		return c, errors.New("invalid_interaction_grant")
	}
	// encoding/json maps null to false in a bool map. Only an explicit
	// boolean is evidence about the corresponding kind.
	matrix, _ := m["interactions"].(map[string]any)
	for _, agent := range []string{"codex", "claude", "opencode", "pi"} {
		kinds, _ := matrix[agent].(map[string]any)
		if len(kinds) != 6 {
			return c, errors.New("invalid_interaction_grant")
		}
		for _, kind := range []string{"approval", "question", "form", "elicitation", "planApproval", "followupMessage"} {
			if _, ok := kinds[kind].(bool); !ok {
				return c, errors.New("invalid_interaction_grant")
			}
		}
	}
	return c, nil
}
func interactionRead(s Store, id string) (InteractionRecord, error) {
	var r InteractionRecord
	if !opaqueID.MatchString(id) {
		return r, errors.New("invalid_interaction_request")
	}
	e := s.readJSON("interaction-"+id+".json", &r)
	if e == nil && (r.V != 1 || r.RequestID != id || r.RequestJSON != "" && digest(r.RequestJSON) != r.Digest || len(r.RequestJSON) > interactionRequestLimit) {
		e = errors.New("invalid_interaction_request")
	}
	return r, e
}
func interactionAlive(r InteractionRecord) bool {
	a, e := processIdentity(r.PID)
	if e != nil || a != r.Birth {
		return false
	}
	a, e = processIdentity(r.ParentPID)
	return e == nil && a == r.ParentBirth
}
func interactionEligible(ctx context.Context, s Store, api API, p Pair, r InteractionRecord, g int64) error {
	pairs, e := s.pairs()
	if e != nil {
		return e
	}
	current, ok := pairs[p.PairID]
	if !ok || current != p || p.Status != "active" || p.InstallationID != r.installationID() {
		return errors.New("pair_not_active")
	}
	m, e := localInteractions(s, p.PairID)
	if e != nil || m[p.PairID][r.Agent][r.Kind] <= 0 {
		return errors.New("interaction_disabled")
	}
	c, e := interactionCapabilities(ctx, s, api, p)
	if e != nil {
		return e
	}
	if !c.Enabled || c.PolicyGeneration != g || !c.Interactions[r.Agent][r.Kind] {
		return errors.New("interaction_disabled")
	}
	return nil
}
func interactionResult(r InteractionRecord, pair string, inspect bool) map[string]any {
	state := r.State
	if (state == "pending" || state == "decision_recorded") && (time.Now().Unix() >= r.ExpiresAt || !interactionAlive(r)) || state == "unavailable" && time.Now().Unix() >= r.ExpiresAt {
		state = "expired"
	}
	if state == "dispatching" && !interactionAlive(r) {
		state = "delivery_unknown"
	}
	v := map[string]any{"v": 1, "pair_id": pair, "request_id": r.RequestID, "digest": r.Digest, "kind": r.Kind, "agent": r.Agent, "expires_at": r.ExpiresAt, "policy_generation": r.Pairs[pair], "request_revision": r.Revision, "state": state}
	if r.UnavailableReason != "" {
		v["unavailable_reason"] = r.UnavailableReason
	}
	if inspect && (state == "pending" || state == "unavailable") && r.RequestJSON != "" {
		v["request_json"] = r.RequestJSON
		var spec InteractionSpec
		if interactionJSON([]byte(r.RequestJSON), &spec) == nil {
			v["supported_actions"] = spec.SupportedActions
		}
	}
	if r.Frame != nil && r.Frame.PairID == pair {
		v["decision_id"] = r.Frame.DecisionID
		v["action"] = r.Frame.Action
		v["response_digest"] = r.Frame.ResponseDigest
		if r.Evidence != "" {
			v["evidence"] = r.Evidence
		}
	}
	return v
}
func interactionConfigure(ctx context.Context, s Store, api API, in io.Reader) (any, error) {
	var f struct {
		V                int    `json:"v"`
		PairID           string `json:"pair_id"`
		Agent            string `json:"agent"`
		Kind             string `json:"kind"`
		Enabled          bool   `json:"enabled"`
		PolicyGeneration int64  `json:"policy_generation"`
	}
	if e := readInteractionFrame(ctx, in, &f); e != nil {
		return nil, e
	}
	if f.V != 1 || !opaqueID.MatchString(f.PairID) || !interactionAgent(f.Agent) || !interactionKind(f.Kind) {
		return nil, errors.New("invalid_interaction_config")
	}
	pairs, e := s.pairs()
	if e != nil {
		return nil, e
	}
	p, ok := pairs[f.PairID]
	if !ok || p.Status != "active" {
		return nil, errors.New("pair_not_active")
	}
	if err := legacyWriterAllowed(s, f.PairID); err != nil {
		return nil, err
	}
	if f.Enabled {
		c, e := interactionCapabilities(ctx, s, api, p)
		if e != nil {
			return nil, e
		}
		if !c.Enabled || c.PolicyGeneration != f.PolicyGeneration || !c.Interactions[f.Agent][f.Kind] {
			return nil, errors.New("interaction_policy_unconfirmed")
		}
	}
	unlock, e := s.lock(ctx)
	if e != nil {
		return nil, e
	}
	defer unlock()
	if err := legacyWriterAllowed(s, f.PairID); err != nil {
		return nil, err
	}
	m, e := readPairMap[map[string]map[string]int64](s, "interaction-policy-v1.json")
	if e != nil {
		return nil, e
	}
	if m[f.PairID] == nil {
		m[f.PairID] = map[string]map[string]int64{}
	}
	if m[f.PairID][f.Agent] == nil {
		m[f.PairID][f.Agent] = map[string]int64{}
	}
	delete(m[f.PairID][f.Agent], f.Kind)
	if f.Enabled {
		m[f.PairID][f.Agent][f.Kind] = f.PolicyGeneration
	}
	if e = s.writeJSON("interaction-policy-v1.json", m); e != nil {
		return nil, e
	}
	if !f.Enabled {
		if f.Kind == "followupMessage" {
			if e := removeReplyActivationLocked(s, f.PairID, f.Agent); e != nil {
				return nil, e
			}
		}
		if err := settleDisabledRequestsLocked(s, f.PairID, f.Agent, f.Kind); err != nil {
			return nil, err
		}
	}
	return map[string]any{"v": 1, "enabled": f.Enabled, "configuration_saved": true, "loaded": "unknown"}, nil
}
func interactionCommand(ctx context.Context, s Store, api API, command string, in io.Reader) (any, error) {
	// Opportunistic expiry is independent of the outcome for the named
	// request. Each named read also scrubs its own expired record.
	defer maintainInteractionHistory(ctx, s)
	if command == "configure" {
		return interactionConfigure(ctx, s, api, in)
	}
	if command == "receipt" {
		return interactionReceipt(ctx, s, in)
	}
	if command == "authorize-approval" {
		return interactionAuthorizeApproval(ctx, s, api, in)
	}
	if command == "authorize" {
		return interactionAuthorize(ctx, s, api, in)
	}
	if command != "inspect" && command != "respond" && command != "status" && command != "release" {
		return nil, errors.New("invalid_interaction_command")
	}
	var f InteractionFrame
	if e := readInteractionFrame(ctx, in, &f); e != nil {
		return nil, e
	}
	if f.V != 1 || !opaqueID.MatchString(f.PairID) || !opaqueID.MatchString(f.RequestID) {
		return nil, errors.New("invalid_interaction_frame")
	}
	r, e := readCurrentInteraction(ctx, s, f.RequestID)
	if e != nil {
		return nil, e
	}
	r = r.forCodexPair(f.PairID)
	g, ok := r.Pairs[f.PairID]
	if !ok {
		return nil, errors.New("interaction_pair_mismatch")
	}
	pairs, e := s.pairs()
	if e != nil {
		return nil, e
	}
	p, ok := pairs[f.PairID]
	if !ok || p.Status != "active" || p.InstallationID != r.installationID() {
		return nil, errors.New("pair_not_active")
	}
	// Status remains readable after the target exits or a policy is switched off,
	// but only by an original participant with a currently active remote pairing.
	if command == "status" || command == "inspect" && r.State != "pending" {
		if r.CodexRuntime != nil {
			// A new reminder-only Pair can still have policy generation zero.
			// Reading a question does not require enabling a mutation grant.
			c, err := runCapabilities(ctx, s, api, p)
			if err != nil {
				return nil, err
			}
			if command == "inspect" && r.State == "unavailable" {
				r, err = currentCodexInspection(s, p, c, r)
				if err != nil {
					return nil, err
				}
			}
		} else if _, e = interactionCapabilities(ctx, s, api, p); e != nil {
			return nil, e
		}
		return interactionResult(r, f.PairID, command == "inspect"), nil
	}
	if r.CodexRuntime != nil && (r.Kind != "followupMessage" || r.UnavailableReason != "" || g <= 0) {
		return nil, errors.New("interaction_disabled")
	}
	mutation := command == "respond" || command == "release"
	if mutation {
		if !opaqueID.MatchString(f.DecisionID) || f.Digest != r.Digest || f.Kind != r.Kind || f.ExpiresAt != r.ExpiresAt || f.RequestRevision != r.Revision || f.PolicyGeneration != g || f.ResponseDigest != digest(f.ResponseJSON) || len(f.ResponseJSON) > interactionAnswerLimit || (command == "release") != (f.Action == "release") {
			return nil, errors.New("interaction_proof_mismatch")
		}
		key, e := decode64(p.EncryptionKey, 32)
		if e != nil {
			return nil, e
		}
		expected, e := interactionMAC(key, f)
		if e != nil || !hmac.Equal([]byte(expected), []byte(f.Proof)) {
			return nil, errors.New("interaction_proof_mismatch")
		}
		if r.Frame != nil {
			if r.Frame.DecisionID == f.DecisionID && r.Frame.PairID == f.PairID && r.Frame.Action == f.Action && r.Frame.ResponseDigest == f.ResponseDigest {
				if _, e = interactionCapabilities(ctx, s, api, p); e != nil {
					return nil, e
				}
				return interactionResult(r, f.PairID, false), nil
			}
			if r.Frame.DecisionID == f.DecisionID || command != "release" || r.State != "decision_recorded" || r.LegacyApproval != nil {
				return nil, errors.New("interaction_conflict")
			}
		}
	}
	if e = interactionEligible(ctx, s, api, p, r, g); e != nil {
		return nil, e
	}
	if e = r.verifyTarget(ctx, s); e != nil {
		return nil, e
	}
	if e = refreshRuntimeBusinessGrant(ctx, s, api); e != nil {
		return nil, e
	}
	unlock, e := s.lock(ctx)
	if e != nil {
		return nil, e
	}
	defer unlock()
	if e = checkNativeEventGrant(ctx, s, mutation); e != nil {
		return nil, e
	}
	r, e = interactionRead(s, f.RequestID)
	if e != nil {
		return nil, e
	}
	if mutation && r.Workspace != nil && r.Workspace.Claim != "" {
		return nil, errors.New("interaction_conflict")
	}
	if mutation && r.Frame != nil && r.Frame.DecisionID == f.DecisionID && r.Frame.PairID == f.PairID && r.Frame.Action == f.Action && r.Frame.ResponseDigest == f.ResponseDigest {
		return interactionResult(r, f.PairID, false), nil
	}
	if mutation && r.Frame != nil && r.Frame.DecisionID == f.DecisionID {
		return nil, errors.New("interaction_conflict")
	}
	if r.State != "pending" && !(command == "release" && r.State == "decision_recorded" && r.LegacyApproval == nil) {
		return nil, errors.New("interaction_conflict")
	}
	if time.Now().Unix() >= r.ExpiresAt || !interactionAlive(r) {
		r.State = "expired"
		r.RequestJSON = ""
		if e := saveInteractionTransitionLocked(s, r); e != nil {
			return nil, e
		}
		return nil, errors.New("interaction_expired")
	}
	// Recheck local cancellation after network checks and before durable CAS.
	m, e := localInteractions(s, f.PairID)
	if e != nil || m[f.PairID][r.Agent][r.Kind] <= 0 || !accessGenerationCurrent(s, f.PairID, g) || !interactionCurrentPair(s, p) {
		return nil, errors.New("interaction_disabled")
	}
	if command == "respond" && !interactionSourceCurrent(s, r) {
		return nil, errors.New("interaction_source_changed")
	}
	if !mutation {
		return interactionResult(r, f.PairID, true), nil
	}
	var spec InteractionSpec
	if interactionJSON([]byte(r.RequestJSON), &spec) != nil {
		return nil, errors.New("invalid_interaction_request")
	}
	if e = interactionAnswers(spec, f.Action, f.ResponseJSON); e != nil {
		return nil, e
	}
	if r.Agent == "opencode" && f.Action == "deny" {
		r.PermissionGroup = openCodeDispatchGroup(s, r, spec)
	}
	r.RuntimeSource = eventClaim(ctx, p.PairID)
	r.Frame = &f
	r.State = "decision_recorded"
	if command == "release" {
		r.State = "released"
		r.RequestJSON = ""
		r.Frame.ResponseJSON = ""
	}
	e = saveInteractionTransitionLocked(s, r)
	return interactionResult(r, f.PairID, false), e
}
func interactionFileID(name string) (string, bool) {
	if !strings.HasPrefix(name, "interaction-") || !strings.HasSuffix(name, ".json") || name == "interaction-policy-v1.json" {
		return "", false
	}
	id := strings.TrimSuffix(strings.TrimPrefix(name, "interaction-"), ".json")
	return id, opaqueID.MatchString(id)
}
func interactionComplete(s Store, id, state string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	unlock, e := s.lock(ctx)
	if e != nil {
		return e
	}
	defer unlock()
	r, e := interactionRead(s, id)
	if e != nil {
		return e
	}
	if state == "response_written" || state == "delivery_unknown" {
		if r.State == "native_confirmed" || r.State == "superseded" {
			return nil
		}
		if r.State != "dispatching" {
			return errors.New("interaction_completion_conflict")
		}
	} else if r.State != "pending" && r.State != "decision_recorded" {
		return nil
	}
	r.State = state
	r.RequestJSON = ""
	if r.Frame != nil {
		r.Frame.ResponseJSON = ""
	}
	return saveInteractionTransitionLocked(s, r)
}
func interactionReceipt(ctx context.Context, s Store, in io.Reader) (any, error) {
	var f struct {
		V          int    `json:"v"`
		RequestID  string `json:"request_id"`
		OwnerToken string `json:"owner_token"`
		State      string `json:"state"`
		Evidence   string `json:"evidence,omitempty"`
	}
	if e := readInteractionFrame(ctx, in, &f); e != nil {
		return nil, e
	}
	unlock, e := s.lock(ctx)
	if e != nil {
		return nil, e
	}
	defer unlock()
	r, e := readCurrentInteractionLocked(s, f.RequestID, time.Now().Unix())
	if e != nil {
		return nil, e
	}
	birth, e := processIdentity(os.Getppid())
	if e != nil || f.V != 1 || !hmac.Equal([]byte(f.OwnerToken), []byte(r.OwnerToken)) || os.Getppid() != r.ParentPID || birth != r.ParentBirth {
		return nil, errors.New("interaction_owner_mismatch")
	}
	if f.State != "response_written" && f.State != "delivery_unknown" && f.State != "native_cancelled" && f.State != "native_confirmed" && f.State != "superseded" {
		return nil, errors.New("invalid_interaction_receipt")
	}
	if r.State != "dispatching" && !(r.State == "response_written" && (f.State == "native_confirmed" || f.State == "superseded")) {
		return nil, errors.New("interaction_receipt_conflict")
	}
	if (f.State == "native_confirmed" || f.State == "superseded") && (r.Agent != "opencode" && r.Agent != "claude" || f.State == "native_confirmed" && f.Evidence != "question_answer_match" || f.State == "superseded" && f.Evidence != "question_answer_differs") {
		return nil, errors.New("invalid_interaction_evidence")
	}
	r.State = f.State
	r.Evidence = f.Evidence
	r.RequestJSON = ""
	if r.Frame != nil {
		r.Frame.ResponseJSON = ""
	}
	e = s.writeJSON("interaction-"+r.RequestID+".json", r)
	return map[string]any{"v": 1, "state": r.State}, e
}

type interactionSendersKey struct{}

// In-process owners can join notification senders before destroying their store
// or transport. Stop/join all native waiters before calling wait, so no sender
// can be added after the join. Native response delivery itself never waits here.
func withInteractionSenders(ctx context.Context) (context.Context, func()) {
	var senders sync.WaitGroup
	return context.WithValue(ctx, interactionSendersKey{}, &senders), senders.Wait
}

func nativeInteractionIdentity(a Activity, id string, l Locator, owner string) string {
	identity, _ := json.Marshal([]string{a.Agent, a.Session, a.Run, a.Instance, id, l.InstallationID, l.OccupantID, owner})
	return digest(string(identity))
}

func interactionNativeWait(ctx context.Context, s Store, api API, l Locator, a Activity, spec InteractionSpec) (*InteractionDecision, error) {
	if !interactionKind(spec.Kind) || !interactionAgent(a.Agent) || interactionSchema(spec.Fields) != nil {
		return nil, errors.New("unsupported_interaction_schema")
	}
	configured, e := localInteractions(s, "")
	if e != nil && len(configured) == 0 {
		return nil, e
	}
	workspace := workspacePromptAudience(s, l, a, spec.Kind)
	unbound := installationOnly(l) && nativeCompletionAgent(a.Agent)
	if unbound {
		if workspace == nil {
			return nil, nil
		}
		configured = nil
	}
	enabled := workspace != nil
	for _, agents := range configured {
		enabled = enabled || agents[a.Agent][spec.Kind] > 0
	}
	if !enabled && a.Agent == "opencode" && spec.Kind == "approval" {
		legacy, err := localApprovals(s, "")
		if err != nil && len(legacy) == 0 {
			return nil, err
		}
		for _, agents := range legacy {
			enabled = enabled || agents["opencode"] > 0
		}
	}
	if !enabled {
		if a.CodexRuntime != nil {
			return nil, interactionUnavailable(ctx, s, api, l, a, spec, "interaction_disabled")
		}
		_, _, _, err := applyActivity(ctx, s, l, a)
		if err == nil {
			startActivityFlush(s)
		}
		return nil, err
	}
	now := time.Now().Unix()
	ttl := spec.TTL
	if ttl <= 0 || ttl > 300*time.Second {
		ttl = 120 * time.Second
	}
	if spec.Kind == "approval" && ttl > 120*time.Second {
		ttl = 120 * time.Second
	}
	expires := now + int64(ttl/time.Second)
	if end, ok := ctx.Deadline(); ok && end.Unix()-3 < expires {
		expires = end.Unix() - 3
	}
	if expires <= now {
		return nil, nil
	}
	birth, e := processIdentity(os.Getpid())
	if e != nil {
		return nil, e
	}
	parentPID := os.Getppid()
	if spec.OwnerPID > 0 {
		parentPID = spec.OwnerPID
	}
	parent, e := processIdentity(parentPID)
	if e != nil {
		return nil, e
	}
	if spec.OwnerPID > 0 && (spec.OwnerBirth == "" || parent != spec.OwnerBirth) {
		return nil, errors.New("interaction_owner_mismatch")
	}
	if a.Run == "" {
		binding := a
		binding.Reminder = ""
		binding.RequestID = ""
		binding.Approval = nil
		binding.Interaction = nil
		_, run, _, e := applyActivity(ctx, s, l, binding)
		if e != nil {
			return nil, e
		}
		a.Run = run.Run
	}
	spec.V = 1
	if spec.DenyScope != nil {
		spec.V = 2
	}
	spec.RequestID = randomID()
	spec.Agent = a.Agent
	spec.SessionID = a.Session
	spec.RunID = a.Run
	spec.Locator = l
	if a.CodexRuntime != nil {
		spec.InstallationID = a.CodexRuntime.Installation
	}
	spec.CreatedAt = now
	spec.ExpiresAt = expires
	spec.PID = os.Getpid()
	spec.Birth = birth
	spec.ParentPID = parentPID
	spec.ParentBirth = parent
	spec.RuntimeIdentity = a.Instance
	if spec.Fields == nil {
		spec.Fields = []InteractionField{}
	}
	raw, e := json.Marshal(spec)
	if e != nil {
		return nil, e
	}
	if len(raw) > interactionRequestLimit && spec.DenyScope != nil {
		spec.V, spec.DenyScope, spec.SupportedActions = 1, nil, []string{"allow_once", "release"}
		raw, e = json.Marshal(spec)
		if e != nil {
			return nil, e
		}
	}
	if len(raw) > interactionRequestLimit {
		// No record or dispatch exists yet. This helper owns the sole reminder;
		// the adapter must not retry arbitrary child failures after native I/O.
		return nil, interactionUnavailable(ctx, s, api, l, a, spec, "interaction_request_too_large")
	}
	if err := a.identifySession(); err != nil {
		return nil, err
	}
	r := InteractionRecord{Workspace: workspace, LogicalSession: a.LogicalSession, V: 1, RequestID: spec.RequestID, Digest: digest(string(raw)), Kind: spec.Kind, Agent: a.Agent, RequestJSON: string(raw), Locator: l, CodexRuntime: a.CodexRuntime, PID: os.Getpid(), Birth: birth, ParentPID: parentPID, ParentBirth: parent, CreatedAt: now, ExpiresAt: expires, Revision: 1, State: "pending", Pairs: map[string]int64{}, OwnerToken: randomID()}
	if a.ChildWait != nil {
		r.ChildRunKey = childRunKey(a, l)
		a.ChildWait.Until = expires
	}
	// Native IDs belong to the live runtime, not to a phone. An absent native ID
	// represents a distinct held Hook invocation and must never merge by content.
	if spec.NativeID != "" {
		r.NativeIdentity = nativeInteractionIdentity(a, spec.NativeID, l, parent)
	}
	pairs, e := s.pairs()
	if e != nil {
		return nil, e
	}
	for id, p := range pairs {
		if configured[id][a.Agent][spec.Kind] <= 0 || p.Status != "active" || p.InstallationID != r.installationID() {
			continue
		}
		check, cancel := context.WithTimeout(ctx, 2*time.Second)
		c, err := interactionCapabilities(check, s, api, p)
		cancel()
		if err == nil && c.Enabled && c.Interactions[a.Agent][spec.Kind] {
			r.Pairs[id] = c.PolicyGeneration
		}
	}
	if !unbound {
		if e := r.addLegacyApprovalAudience(ctx, s, api, spec, pairs); e != nil {
			return nil, e
		}
	}
	if len(r.Pairs) == 0 && r.LegacyApproval == nil && !r.Workspace.active(s) {
		if a.CodexRuntime != nil {
			return nil, interactionUnavailable(ctx, s, api, l, a, spec, "interaction_disabled")
		}
		_, _, _, err := applyActivity(ctx, s, l, a)
		if err == nil {
			startActivityFlush(s)
		}
		return nil, err
	}
	if r.CodexRuntime != nil {
		for id, p := range pairs {
			if p.Status == "active" && p.InstallationID == r.installationID() && r.Pairs[id] == 0 {
				r.Pairs[id] = 0
				if r.CodexReadOnlyDigest == "" {
					r.CodexReadOnlyDigest = digest(r.codexReadOnlyJSON())
				}
			}
		}
	}
	for id := range r.Pairs {
		wire, _ := json.Marshal(interactionResult(r.forCodexPair(id), id, true))
		if len(wire)+1 > interactionFrameLimit {
			return nil, interactionUnavailable(ctx, s, api, l, a, spec, "interaction_request_too_large")
		}
	}
	unlock, e := s.lock(ctx)
	if e != nil {
		return nil, e
	}
	entries, e := os.ReadDir(s.Dir)
	active := 0
	records := 0
	if e == nil {
		for _, entry := range entries {
			if id, ok := interactionFileID(entry.Name()); ok {
				old, err := interactionRead(s, id)
				if err != nil {
					e = err
					break
				}
				records++
				// Never evict a live runtime's replay tombstone to admit another action.
				parentBirth, parentErr := processIdentity(old.ParentPID)
				if old.ExpiresAt+86400 < now && (parentErr != nil || parentBirth != old.ParentBirth) {
					if err = os.Remove(filepath.Join(s.Dir, entry.Name())); err != nil {
						e = err
						break
					}
					records--
					continue
				}
				if r.NativeIdentity != "" && r.NativeIdentity == old.NativeIdentity {
					unlock()
					return nil, errors.New("interaction_already_registered")
				}
				if old.State == "pending" || old.State == "decision_recorded" {
					if old.ExpiresAt > now && interactionAlive(old) {
						active++
					} else {
						old.State = "expired"
						old.RequestJSON = ""
						if old.Frame != nil {
							old.Frame.ResponseJSON = ""
						}
						if err = saveInteractionTransitionLocked(s, old); err != nil {
							e = err
							break
						}
					}
				}
			}
		}
	}
	if e == nil && (active >= 8 || records >= 1024) {
		e = errors.New("interaction_capacity")
	}
	a.Interaction = &InteractionHint{V: 1, RequestID: r.RequestID, Digest: r.Digest, Kind: r.Kind, ExpiresAt: r.ExpiresAt}
	a.Approval = nil
	if a.CodexRuntime == nil {
		a.Occurrence = digest("interaction\x00" + r.RequestID)
	}
	if a.RequestID == "" {
		a.RequestID = r.RequestID
	}
	a.Reminder = "needs_input"
	a.State = "waiting_input"
	if spec.Kind == "approval" {
		a.State = "waiting_approval"
	}
	if e == nil {
		var accepted bool
		accepted, e = registerInteractionWaitLocked(s, r, a)
		if e == nil && !accepted {
			e = errors.New("interaction_already_registered")
		}
	}
	unlock()
	if e != nil {
		return nil, e
	}
	defer func() { _ = interactionComplete(s, r.RequestID, "native_cancelled") }()
	senders, _ := ctx.Value(interactionSendersKey{}).(*sync.WaitGroup)
	if senders != nil {
		senders.Add(1)
	}
	go func() {
		if senders != nil {
			defer senders.Done()
		}
		sendCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		// This sender already runs independently of the native callback.
		// Its 5s context covers delivery; the shorter synchronous hook
		// budget would also count the local store's durable writes.
		_ = flushRunSnapshotsWithBudget(sendCtx, s, api, 5*time.Second)
	}()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = interactionComplete(s, r.RequestID, "native_cancelled")
			return nil, ctx.Err()
		case <-ticker.C:
		}
		if time.Now().Unix() >= expires || !interactionAlive(r) {
			_ = interactionComplete(s, r.RequestID, "expired")
			return nil, errors.New("interaction_expired")
		}
		current, e := interactionRead(s, r.RequestID)
		if e != nil {
			return nil, e
		}
		if current.State == "released" {
			return &InteractionDecision{RequestID: r.RequestID, Digest: r.Digest, Action: "release", ResponseJSON: "{}", ExpiresAt: expires, OwnerToken: r.OwnerToken}, nil
		}
		if current.State != "pending" && current.State != "decision_recorded" {
			return nil, errors.New("interaction_cancelled")
		}
		policy, e := localInteractions(s, "")
		if e != nil && len(policy) == 0 {
			return nil, e
		}
		if !current.hasLocalParticipant(s, policy) {
			_ = interactionComplete(s, r.RequestID, "native_cancelled")
			return nil, errors.New("interaction_disabled")
		}
		if current.State != "decision_recorded" {
			continue
		}
		f := current.Frame
		if f == nil {
			return nil, errors.New("invalid_interaction_decision")
		}
		p, ok := pairs[f.PairID]
		if !ok {
			return nil, errors.New("pair_not_active")
		}
		check, cancel := context.WithTimeout(ctx, 2*time.Second)
		e = interactionDispatchEligible(check, s, api, p, current)
		if e == nil {
			e = current.verifyTarget(check, s)
		}
		cancel()
		if e != nil {
			_ = interactionComplete(s, r.RequestID, "native_cancelled")
			return nil, e
		}
		unlock, e = s.lock(ctx)
		if e != nil {
			return nil, e
		}
		again, e := interactionRead(s, r.RequestID)
		policy, policyErr := localInteractions(s, f.PairID)
		if e == nil && policyErr == nil && again.locallyAllowed(s, policy, f.PairID) && interactionCurrentPair(s, p) && interactionSourceCurrent(s, again) && again.State == "decision_recorded" && again.Frame != nil && again.Frame.DecisionID == f.DecisionID && time.Now().Unix() < expires && interactionAlive(again) {
			again.State = "dispatching"
			e = s.writeJSON("interaction-"+r.RequestID+".json", again)
		} else {
			e = errors.New("interaction_dispatch_conflict")
		}
		unlock()
		if e != nil {
			return nil, e
		}
		decision := &InteractionDecision{RequestID: r.RequestID, Digest: r.Digest, Action: f.Action, ResponseJSON: f.ResponseJSON, ExpiresAt: expires, OwnerToken: r.OwnerToken}
		if f.Action == "deny" && spec.openCodeDenyValid() {
			decision.RequestVersion = spec.V
		}
		return decision, nil
	}
}

func writeInteractionOutput(out io.Writer, s Store, value any) error {
	wrapped, ok := value.(InteractionOutput)
	if !ok {
		if p, yes := value.(*InteractionOutput); yes && p != nil {
			wrapped = *p
			ok = true
		}
	}
	if ok {
		value = wrapped.Value
	}
	raw, e := json.Marshal(value)
	if e == nil && len(raw)+1 > interactionFrameLimit {
		e = errors.New("interaction_output_too_large")
	}
	if e == nil {
		var written int
		written, e = out.Write(append(raw, '\n'))
		if e == nil && written != len(raw)+1 {
			e = io.ErrShortWrite
		}
	}
	if ok && wrapped.RequestID != "" {
		state := "response_written"
		if e != nil {
			state = "delivery_unknown"
		}
		finish := interactionComplete(s, wrapped.RequestID, state)
		if e == nil {
			e = finish
		}
	}
	return e
}

// Kept separate from old approval v3 framing and HMAC domains.
func interactionFrameBytes(v any) []byte {
	raw, _ := json.Marshal(v)
	b := new(bytes.Buffer)
	_ = binary.Write(b, binary.BigEndian, uint32(len(raw)))
	b.Write(raw)
	return b.Bytes()
}

// Non-actionable native observations can still expose their complete context
// over authenticated SSH. They never acquire dispatch permission or a waiter.
func interactionUnavailable(ctx context.Context, s Store, api API, l Locator, a Activity, spec InteractionSpec, reason string) error {
	if !interactionKind(spec.Kind) || reason == "" || len(reason) > 256 {
		return errors.New("invalid_interaction_unavailable")
	}
	if a.Run == "" {
		binding := a
		binding.Reminder = ""
		binding.RequestID = ""
		binding.Approval = nil
		binding.Interaction = nil
		_, run, _, err := applyActivity(ctx, s, l, binding)
		if err != nil {
			return err
		}
		a.Run = run.Run
	}
	now := time.Now().Unix()
	spec.V = 1
	spec.DenyScope = nil
	spec.RequestID = randomID()
	spec.Agent = a.Agent
	spec.SessionID = a.Session
	spec.RunID = a.Run
	spec.Locator = l
	if a.CodexRuntime != nil {
		spec.InstallationID = a.CodexRuntime.Installation
	}
	spec.CreatedAt = now
	spec.ExpiresAt = now + 300
	spec.SupportedActions = []string{}
	if spec.Fields == nil {
		spec.Fields = []InteractionField{}
	}
	raw, e := json.Marshal(spec)
	if e != nil {
		return e
	}
	if len(raw) > interactionRequestLimit {
		// The full native context is not transportable; never display a truncated
		// plan or command as though it were complete. The reason remains visible.
		spec.ToolInput = nil
		spec.NativeInput = nil
		spec.NativeMetadata = nil
		spec.Message = ""
		spec.Fields = []InteractionField{}
		spec.Title = ""
		spec.Scope = ""
		reason = "complete_context_exceeds_limit"
		raw, e = json.Marshal(spec)
		if e != nil {
			return e
		}
	}
	r := InteractionRecord{V: 1, RequestID: spec.RequestID, Digest: digest(string(raw)), Kind: spec.Kind, Agent: a.Agent, RequestJSON: string(raw), Locator: l, CodexRuntime: a.CodexRuntime, CreatedAt: now, ExpiresAt: spec.ExpiresAt, Revision: 1, State: "unavailable", Pairs: map[string]int64{}, UnavailableReason: reason}
	if a.ChildWait != nil {
		r.ChildRunKey = childRunKey(a, l)
	}
	pairs, e := s.pairs()
	if e != nil {
		return e
	}
	var configured InteractionPolicy
	if reason == "interaction_request_too_large" || reason == "complete_context_exceeds_limit" {
		// The unavailable request has no actions. Its original positive grant
		// may still authorize a reminder when general needs_input is off.
		configured, e = localInteractions(s, "")
		if e != nil && len(configured) == 0 {
			return e
		}
	}
	for id, p := range pairs {
		if p.Status != "active" || p.InstallationID != r.installationID() {
			continue
		}
		r.Pairs[id] = 0 // Read-only observation, never dispatch authority.
		if configured[id][a.Agent][spec.Kind] > 0 {
			check, cancel := context.WithTimeout(ctx, 2*time.Second)
			grant, err := interactionCapabilities(check, s, api, p)
			cancel()
			if err == nil && grant.Enabled && grant.Interactions[a.Agent][spec.Kind] {
				r.Pairs[id] = grant.PolicyGeneration
			}
		}
	}
	if len(r.Pairs) == 0 {
		return publishActivity(ctx, s, api, l, a)
	}
	unlock, e := s.lock(ctx)
	if e != nil {
		return e
	}
	entries, e := os.ReadDir(s.Dir)
	if e == nil {
		count := 0
		for _, entry := range entries {
			if id, ok := interactionFileID(entry.Name()); ok {
				old, err := interactionRead(s, id)
				if err != nil {
					e = err
					break
				}
				if old.ExpiresAt < now && (old.State == "unavailable" ||
					old.CodexRuntime != nil && old.PID == 0 && (old.State == "native_cancelled" || old.State == "expired")) {
					e = os.Remove(filepath.Join(s.Dir, entry.Name()))
					if e != nil {
						break
					}
				} else {
					count++
				}
			}
		}
		if count >= 1024 {
			e = errors.New("interaction_capacity")
		}
	}
	a.Interaction = &InteractionHint{V: 1, RequestID: r.RequestID, Digest: r.Digest, Kind: r.Kind, ExpiresAt: r.ExpiresAt, UnavailableReason: reason}
	a.Approval = nil
	if a.CodexRuntime == nil {
		a.Occurrence = digest("unavailable\x00" + r.RequestID)
	}
	if a.State == "" {
		a.State = "waiting_input"
	}
	a.Reminder = "needs_input"
	var accepted bool
	if e == nil {
		accepted, e = registerInteractionWaitLocked(s, r, a)
	}
	unlock()
	if e != nil || !accepted {
		return e
	}
	if a.CodexRuntime != nil {
		return startActivityFlush(s)
	}
	return flushRunSnapshots(ctx, s, api)
}

// A waiter, its reminder intent and the current source share one writer lock.
// A delayed network sender only flushes the durable event and cannot advance the head.
func registerInteractionWaitLocked(s Store, r InteractionRecord, a Activity) (bool, error) {
	a.workspaceOnly = r.Workspace != nil && len(r.Pairs) == 0 && r.LegacyApproval == nil
	if r.CodexRuntime != nil {
		// A detached worker can outlive removal or replacement of this store.
		id, err := s.existingInstallation()
		if err != nil || id != r.installationID() || a.CodexRuntime == nil || *a.CodexRuntime != *r.CodexRuntime || checkUninstallFence(s) != nil {
			return false, errors.New("codex_question_target_mismatch")
		}
	}
	path := "interaction-" + r.RequestID + ".json"
	if err := s.writeJSON(path, r); err != nil {
		return false, err
	}
	runKey, _, changed, err := applyActivityLocked(s, r.Locator, a)
	if err == nil && changed {
		return true, nil
	}
	if err != nil {
		// An atomic rename may have succeeded before directory fsync failed.
		// Keep the associated record if the run already references it.
		db, readErr := loadRuns(s)
		if readErr != nil {
			return false, errors.Join(err, readErr)
		}
		if hint := db.Runs[runKey].Requests[a.RequestID].Interaction; hint != nil && hint.RequestID == r.RequestID {
			return false, err
		}
	}
	// No waiter, sender or persisted run owns this registration. Roll it
	// back before unlocking so a capacity retry can register normally.
	return false, errors.Join(err, os.Remove(filepath.Join(s.Dir, path)))
}

func interactionSetExpected(s Store, id, session, nativeID, answerDigest string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	unlock, e := s.lock(ctx)
	if e != nil {
		return e
	}
	defer unlock()
	r, e := interactionRead(s, id)
	if e != nil {
		return e
	}
	if r.State != "dispatching" || r.Agent != "claude" || r.Kind != "question" || nativeID == "" || len(answerDigest) != 64 || r.PID != os.Getpid() {
		return errors.New("invalid_interaction_evidence")
	}
	r.ExpectedNativeID = nativeID
	r.ExpectedSession = session
	r.ExpectedAnswerDigest = answerDigest
	return s.writeJSON("interaction-"+id+".json", r)
}
func confirmClaudeAnswers(s Store, r *InteractionRecord, answersJSON json.RawMessage) error {
	if r.ExpectedAnswerDigest == "" || r.State != "dispatching" && r.State != "response_written" || len(answersJSON) == 0 {
		return nil
	}
	var answers map[string]any
	if interactionJSON(answersJSON, &answers) != nil || answers == nil {
		return nil // Tool return is independent of optional answer evidence.
	}
	canonical, e := json.Marshal(answers)
	if e != nil {
		return e
	}
	answerDigest := digest(string(canonical))
	r.State = "superseded"
	r.Evidence = "question_answer_differs"
	if r.ExpectedAnswerDigest == answerDigest {
		r.State = "native_confirmed"
		r.Evidence = "question_answer_match"
	}
	r.RequestJSON = ""
	if r.Frame != nil {
		r.Frame.ResponseJSON = ""
	}
	return s.writeJSON("interaction-"+r.RequestID+".json", r)
}

func interactionConfirmClaude(s Store, session, toolID string, answersJSON json.RawMessage, l Locator) error {
	birth, e := processIdentity(os.Getppid())
	if e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	unlock, e := s.lock(ctx)
	if e != nil {
		return e
	}
	defer unlock()
	entries, e := os.ReadDir(s.Dir)
	if e != nil {
		return e
	}
	for _, entry := range entries {
		if id, ok := interactionFileID(entry.Name()); ok {
			r, e := interactionRead(s, id)
			if e != nil {
				return e
			}
			if r.ChildRunKey != "" || r.Locator != l || r.Agent != "claude" || r.Kind != "question" || r.ExpectedSession != session || r.ExpectedNativeID != toolID || r.ParentPID != os.Getppid() || r.ParentBirth != birth || r.ExpectedAnswerDigest == "" || r.State != "dispatching" && r.State != "response_written" {
				continue
			}
			if e := confirmClaudeAnswers(s, &r, answersJSON); e != nil {
				return e
			}
		}
	}
	return nil
}

func (r InteractionRecord) needsExpiry(now int64) bool {
	if r.ExpiresAt > now {
		return false
	}
	switch r.State {
	case "pending", "decision_recorded", "unavailable", "dispatching":
		return true
	default:
		return false
	}
}

func readCurrentInteraction(ctx context.Context, s Store, id string) (InteractionRecord, error) {
	r, err := interactionRead(s, id)
	if err != nil || !r.needsExpiry(time.Now().Unix()) {
		return r, err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return r, err
	}
	defer unlock()
	return readCurrentInteractionLocked(s, id, time.Now().Unix())
}

func readCurrentInteractionLocked(s Store, id string, now int64) (InteractionRecord, error) {
	r, err := interactionRead(s, id)
	if err != nil || !r.needsExpiry(now) {
		return r, err
	}
	if r.State == "dispatching" {
		r.State = "delivery_unknown"
	} else {
		r.State = "expired"
	}
	r.RequestJSON = ""
	if r.Frame != nil {
		r.Frame.ResponseJSON = ""
	}
	return r, saveInteractionTransitionLocked(s, r)
}

// History cleanup advances independently of the addressed request. Enumerate
// names once per sweep, then inspect at most 16 records per maintenance turn.
// Bad history stays on disk and remains diagnosable through its own request.
const interactionCursorFile = ".interaction-expiry.json"

type interactionCursor struct {
	V         int      `json:"v"`
	Remaining []string `json:"remaining,omitempty"`
}

func maintainInteractionHistory(ctx context.Context, s Store) {
	now := time.Now()
	path := filepath.Join(s.Dir, interactionCursorFile)
	due := func() bool {
		info, err := os.Lstat(path)
		if err != nil {
			return errors.Is(err, os.ErrNotExist)
		}
		until := info.ModTime().Sub(now)
		return info.Mode().IsRegular() && (until <= 0 || until > time.Minute)
	}
	if ctx.Err() != nil || !due() {
		return
	}
	maintenance, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	unlock, err := s.lock(maintenance)
	if err != nil {
		return
	}
	defer unlock()
	if !due() {
		return
	}
	var cursor interactionCursor
	if err := s.readJSON(interactionCursorFile, &cursor); err != nil || cursor.V != 1 {
		// The cursor only schedules work. Rebuild it from the original records,
		// dropping any fields that a failed decode may have populated.
		cursor = interactionCursor{}
	}
	if len(cursor.Remaining) == 0 {
		entries, err := os.ReadDir(s.Dir)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if id, ok := interactionFileID(entry.Name()); ok {
				cursor.Remaining = append(cursor.Remaining, id)
			}
		}
	}
	batch := min(16, len(cursor.Remaining))
	for _, id := range cursor.Remaining[:batch] {
		_, _ = readCurrentInteractionLocked(s, id, now.Unix())
	}
	cursor.Remaining = cursor.Remaining[batch:]
	cursor.V = 1
	if err := s.writeJSON(interactionCursorFile, cursor); err == nil {
		next := now.Add(time.Second)
		if len(cursor.Remaining) == 0 {
			next = now.Add(time.Minute)
		}
		_ = os.Chtimes(path, next, next)
	}
}

// The native plugin performs this bounded recheck after its last awaited native
// GET and immediately before the only POST/return. It cannot allocate a new send.
func interactionAuthorize(ctx context.Context, s Store, api API, in io.Reader) (any, error) {
	var f struct {
		V          int    `json:"v"`
		RequestID  string `json:"request_id"`
		OwnerToken string `json:"owner_token"`
	}
	if e := readInteractionFrame(ctx, in, &f); e != nil {
		return nil, e
	}
	r, e := readCurrentInteraction(ctx, s, f.RequestID)
	if e != nil {
		return nil, e
	}
	birth, e := processIdentity(os.Getppid())
	if e != nil || f.V != 1 || os.Getppid() != r.ParentPID || birth != r.ParentBirth || !hmac.Equal([]byte(f.OwnerToken), []byte(r.OwnerToken)) {
		return nil, errors.New("interaction_owner_mismatch")
	}
	// A released Pi request returns to this extension's own confirmation UI.
	// It still needs the releasing Pair's original grant when the user confirms.
	held := r.State == "dispatching" || r.State == "released" && r.Agent == "pi" && r.Frame != nil && r.Frame.Action == "release"
	allowed := held && r.Frame != nil && time.Now().Unix() < r.ExpiresAt
	if allowed {
		pairs, err := s.pairs()
		if err != nil {
			return nil, err
		}
		p, ok := pairs[r.Frame.PairID]
		if !ok {
			allowed = false
		} else {
			check, cancel := context.WithTimeout(ctx, 2*time.Second)
			e = interactionDispatchEligible(check, s, api, p, r)
			if e == nil {
				e = r.Workspace.verifyTarget(check, s, r.Locator)
			}
			cancel()
			allowed = e == nil
		}
	}
	if allowed && r.Agent == "opencode" && r.Frame.Action == "deny" {
		var spec InteractionSpec
		allowed = interactionJSON([]byte(r.RequestJSON), &spec) == nil && spec.openCodeDenyValid()
		if allowed {
			birth, err := processIdentity(spec.DenyScope.ServerPID)
			allowed = err == nil && birth == spec.DenyScope.ServerBirth
		}
	}
	if allowed {
		current, err := interactionRead(s, r.RequestID)
		policy, pe := localInteractions(s, r.Frame.PairID)
		allowed = err == nil && pe == nil && interactionSourceCurrent(s, current) && current.State == r.State && time.Now().Unix() < r.ExpiresAt && current.locallyAllowed(s, policy, r.Frame.PairID) && current.Frame != nil && current.Frame.DecisionID == r.Frame.DecisionID
	}
	return map[string]any{"v": 1, "allowed": allowed}, nil
}

// Legacy OpenCode allow-once also performs the final native-side policy check.
// Its original held parent is the authority; this never reclaims consumed state.
func interactionAuthorizeApproval(ctx context.Context, s Store, api API, in io.Reader) (any, error) {
	var f struct {
		V         int    `json:"v"`
		RequestID string `json:"request_id"`
		Digest    string `json:"digest"`
	}
	if e := readInteractionFrame(ctx, in, &f); e != nil {
		return nil, e
	}
	r, e := approvalRead(s, f.RequestID)
	if e != nil {
		return nil, e
	}
	birth, e := processIdentity(os.Getppid())
	if e != nil || f.V != 1 || r.Agent != "opencode" || r.ParentPID != os.Getppid() || r.ParentBirth != birth || r.Digest != f.Digest {
		return nil, errors.New("interaction_owner_mismatch")
	}
	allowed := r.State == "consumed" && r.Action == "allow_once" && time.Now().Unix() < r.ExpiresAt
	if allowed {
		pairs, err := s.pairs()
		if err != nil {
			return nil, err
		}
		p, ok := pairs[r.DecidingPair]
		if !ok {
			allowed = false
		} else {
			check, cancel := context.WithTimeout(ctx, 2*time.Second)
			e = approvalEligible(check, s, api, p, r, r.Pairs[r.DecidingPair])
			if e == nil {
				e = approvalTarget(check, s, r.Locator)
			}
			cancel()
			allowed = e == nil
		}
	}
	if allowed {
		policy, e := localApprovals(s, r.DecidingPair)
		allowed = e == nil && policy[r.DecidingPair][r.Agent] > 0 && accessGenerationCurrent(s, r.DecidingPair, r.Pairs[r.DecidingPair]) && time.Now().Unix() < r.ExpiresAt && nativeRequestCurrent(s, r.Agent, r.Session, r.RequestID, r.Locator, r.LogicalSession)
	}
	return map[string]any{"v": 1, "allowed": allowed}, nil
}

func interactionCurrentPair(s Store, expected Pair) bool {
	pairs, e := s.pairs()
	if e != nil {
		return false
	}
	current, ok := pairs[expected.PairID]
	return ok && current == expected && current.Status == "active"
}
