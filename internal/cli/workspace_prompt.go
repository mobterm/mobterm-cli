package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"
)

// An external prompt stays with its original adapter. An observer can cause
// a short wait on an already installed adapter. No hook installation, policy
// migration or new permission is inferred from a notification or a file.
type workspacePrompt struct {
	Agent   string            `json:"agent"`
	Kind    string            `json:"kind"`
	Storage string            `json:"storage"`
	Logical string            `json:"logical"`
	Owner   int               `json:"owner"`
	Birth   string            `json:"birth"`
	Pairs   map[string]string `json:"pairs"`
	Claim   string            `json:"claim,omitempty"`
}

func workspacePromptProof(s Store, p Pair, agent, kind string) (runtimeRecord, string) {
	record, proof := workspaceReplyProof(s, p, agent)
	if proof == "" {
		return runtimeRecord{}, ""
	}
	var generation int64
	if agent == "claude" && kind == "approval" {
		config, err := localApprovals(s, p.PairID)
		if err != nil {
			return runtimeRecord{}, ""
		}
		if prior, exists := config[p.PairID]; exists {
			generation = prior[agent]
			if generation <= 0 {
				return runtimeRecord{}, ""
			}
		}
	} else {
		config, err := localInteractions(s, p.PairID)
		if err != nil {
			return runtimeRecord{}, ""
		}
		prior, exists := config[p.PairID][agent]
		generation = prior[kind]
		// Pi's tool gate changes local execution. Only explicit consent enables it.
		if (exists || agent == "pi") && generation <= 0 {
			return runtimeRecord{}, ""
		}
	}
	return record, runtimeWatchHash([]any{proof, kind, generation})
}

func (w *workspacePrompt) ownerCurrent(s Store) bool {
	if w == nil || !nativeCompletionAgent(w.Agent) || w.Storage == "" || w.Logical == "" {
		return false
	}
	host, err := currentNativeHost(s, w.Storage, func(h nativeHost) bool { return h.Agent == w.Agent && h.Logical == w.Logical })
	return err == nil && host.PID == w.Owner && host.Birth == w.Birth
}

func workspacePromptAudience(s Store, l Locator, a Activity, kind string) *workspacePrompt {
	if a.ChildWait != nil || a.retainedOnly || !nativeCompletionAgent(a.Agent) || !validConversationID(a.Agent, a.Session) ||
		a.identifySession() != nil || a.storageID == "" || !opaqueID.MatchString(l.InstallationID) {
		return nil
	}
	pid := replyParent(a.Agent)
	birth, err := processIdentity(pid)
	if err != nil {
		return nil
	}
	w := &workspacePrompt{Agent: a.Agent, Kind: kind, Storage: a.storageID, Logical: a.LogicalSession, Owner: pid, Birth: birth, Pairs: map[string]string{}}
	if !w.ownerCurrent(s) {
		return nil
	}
	pairs, err := s.pairs()
	if err != nil {
		return nil
	}
	observed := false
	for id, p := range pairs {
		if p.InstallationID != l.InstallationID {
			continue
		}
		if _, proof := workspacePromptProof(s, p, a.Agent, kind); proof != "" {
			w.Pairs[id] = proof
			observed = observed || observingWorkspace(s, p, 0)
		}
	}
	if !observed {
		return nil
	}
	return w
}

func (w *workspacePrompt) eligible(s Store, id string) bool {
	if w == nil || w.Pairs[id] == "" || w.Claim != "" && w.Claim != w.Pairs[id] || !w.ownerCurrent(s) {
		return false
	}
	p, err := replyPair(s, id)
	if err != nil {
		return false
	}
	_, proof := workspacePromptProof(s, p, w.Agent, w.Kind)
	return proof == w.Pairs[id]
}

func (w *workspacePrompt) active(s Store) bool {
	if w == nil {
		return false
	}
	for id := range w.Pairs {
		if w.eligible(s, id) {
			return true
		}
	}
	return false
}

func (w *workspacePrompt) authorize(ctx context.Context, s Store, api API, p Pair) error {
	deny := errors.New("authorization_changed")
	if !w.eligible(s, p.PairID) || w.Claim == "" || !interactionCurrentPair(s, p) {
		return deny
	}
	r, proof := workspacePromptProof(s, p, w.Agent, w.Kind)
	if proof != w.Claim {
		return deny
	}
	g, err := readRuntimeCloudGrant(ctx, api, r, p.PairID, "agent-workspace")
	if _, temporary := promptRetryAfter(err); temporary {
		return err
	}
	if err != nil || g.GrantGeneration != r.Grants[p.PairID].Generation || !slices.Contains(g.Capabilities, runtimeAgentWorkspace) {
		return deny
	}
	return nil
}

func (w *workspacePrompt) verifyTarget(ctx context.Context, s Store, l Locator) error {
	if !installationOnly(l) {
		return approvalTarget(ctx, s, l)
	}
	if w == nil || !w.ownerCurrent(s) || !nativeForeground(ctx, w.Owner) {
		return errProviderTarget
	}
	return nil
}

func (r ApprovalRequest) workspaceOrApprovalGrant(ctx context.Context, s Store, api API, p Pair) error {
	if r.Workspace != nil && r.Workspace.Claim != "" {
		return r.Workspace.authorize(ctx, s, api, p)
	}
	return approvalEligible(ctx, s, api, p, r, r.Pairs[p.PairID])
}

func (r ApprovalRequest) workspaceOrApprovalAllowed(s Store, p Pair) bool {
	if r.Workspace != nil && r.Workspace.Claim != "" {
		return r.DecidingPair == p.PairID && r.Workspace.eligible(s, p.PairID) && interactionCurrentPair(s, p)
	}
	return accessGenerationCurrent(s, p.PairID, r.Pairs[p.PairID]) && approvalLocalAuthority(s, p, r.Agent)
}

// Return only the latest request for the exact physical owner and logical
// session. Hidden run identifiers, credentials and targets stay on the host.
type workspaceHeldPrompt struct {
	request     workspaceRequest
	proof       *workspacePrompt
	interaction *InteractionRecord
	approval    *ApprovalRequest
	spec        InteractionSpec
}

func currentWorkspacePrompt(s Store, p Pair, w workspaceSession, head replyHead) *workspaceHeldPrompt {
	if !nativeCompletionAgent(w.Agent) || w.Source != "external" || !opaqueID.MatchString(head.Request) {
		return nil
	}
	storage, logical := workspaceNativeOwner(w)
	if storage == "" || logical == "" {
		return nil
	}
	valid := func(proof *workspacePrompt) bool {
		return proof != nil && proof.Logical == logical && proof.Storage == storage && proof.Claim == "" && proof.Agent == w.Agent && proof.eligible(s, p.PairID)
	}
	id := head.Request
	if r, err := interactionRead(s, id); err == nil {
		if r.Agent != w.Agent || r.LogicalSession != logical || r.State != "pending" || r.Frame != nil || r.ExpiresAt <= time.Now().Unix() ||
			r.installationID() != p.InstallationID || !valid(r.Workspace) || !interactionAlive(r) || !interactionSourceCurrent(s, r) {
			return nil
		}
		var spec InteractionSpec
		if interactionJSON([]byte(r.RequestJSON), &spec) != nil || spec.SessionID != w.NativeID || spec.RequestID != id || spec.Kind != r.Kind || spec.Agent != w.Agent {
			return nil
		}
		request, ok := workspaceInteractionRequest(spec)
		if !ok {
			return nil
		}
		return &workspaceHeldPrompt{request: request, proof: r.Workspace, interaction: &r, spec: spec}
	}
	r, err := approvalRead(s, id)
	if err != nil || r.Agent != w.Agent || r.Session != w.NativeID || r.LogicalSession != logical ||
		r.State != "pending" || r.DecisionID != "" || r.ExpiresAt <= time.Now().Unix() || r.Locator.InstallationID != p.InstallationID ||
		!valid(r.Workspace) || !approvalAlive(r) || !approvalRunWaiting(s, r) {
		return nil
	}
	var op struct {
		Name  string          `json:"tool_name"`
		Input json.RawMessage `json:"tool_input"`
		Cwd   string          `json:"cwd"`
	}
	if json.Unmarshal([]byte(r.OperationJSON), &op) != nil || op.Name == "" || len(op.Input) == 0 {
		return nil
	}
	detail := strings.TrimSpace(op.Cwd + "\n" + string(op.Input))
	if cleanTerminalText(detail) != detail || cleanTerminalText(op.Name) != op.Name {
		return nil
	}
	return &workspaceHeldPrompt{request: workspaceRequest{ID: id, Kind: "approval", Title: op.Name, Detail: detail, Expires: r.ExpiresAt, Actions: approvalDecisions()}, proof: r.Workspace, approval: &r}
}

func workspaceInteractionRequest(spec InteractionSpec) (workspaceRequest, bool) {
	q := workspaceRequest{ID: spec.RequestID, Kind: spec.Kind, Title: spec.Title, Expires: spec.ExpiresAt}
	if q.Title == "" {
		q.Title = spec.ToolName
	}
	details := []string{spec.Message, spec.Scope}
	if q.Kind == "approval" {
		if len(spec.ToolInput) == 0 {
			return q, false
		}
		details = append(details, spec.ToolName, spec.Cwd, string(spec.ToolInput))
		if spec.DenyScope != nil {
			// A native OpenCode denial can apply to more than one permission.
			// Show its complete scope or suppress the broad decision.
			details = append(details, "Deny also rejects adjacent pending permissions for this OpenCode session.")
		}
	}
	if interactionSchema(spec.Fields) != nil {
		return q, false
	}
	prior := map[string]InteractionField{}
	for _, field := range spec.Fields {
		b := workspaceField{ID: field.ID, Type: field.Type, Label: field.Label, Required: field.Required}
		if b.Type == "external" {
			if b.URL = workspaceExternalURL(spec, field.ID); b.URL == "" {
				return q, false
			}
		}
		if cleanTerminalText(b.Label) != b.Label || cleanTerminalText(b.ID) != b.ID {
			return q, false
		}
		for _, c := range field.When {
			dependency := prior[c.FieldID]
			if len(dependency.Options) > 0 {
				var id string
				if json.Unmarshal(c.Value, &id) != nil {
					return q, false
				}
				for _, option := range dependency.Options {
					if option.ID == id {
						c.Value, _ = json.Marshal(option.Label)
						break
					}
				}
			}
			b.When = append(b.When, c)
		}
		prior[field.ID] = field
		if b.Type == "string" {
			b.Type = "text"
			if len(field.Options) > 0 && !field.Custom {
				b.Type = "select"
			}
		}
		for _, option := range field.Options {
			if option.Label == "" || cleanTerminalText(option.Label) != option.Label || slices.Contains(b.Options, option.Label) {
				return q, false
			}
			b.Options = append(b.Options, option.Label)
		}
		if field.Description != "" {
			details = append(details, field.Label+"\n"+field.Description)
		}
		q.Fields = append(q.Fields, b)
	}
	for _, line := range details {
		if line != "" {
			if q.Detail != "" {
				q.Detail += "\n"
			}
			q.Detail += line
		}
	}
	if cleanTerminalText(q.Title) != q.Title || cleanTerminalText(q.Detail) != q.Detail {
		return q, false
	}
	for _, action := range spec.SupportedActions {
		if action != "release" && interactionAction(spec.Kind, action) && (action != "deny" || spec.Agent != "opencode" || spec.openCodeDenyValid()) {
			q.Actions = append(q.Actions, action)
		}
	}
	return q, len(q.Actions) > 0
}

// A supported external OpenCode form field can offer a user-initiated link.
// The daemon never opens a URL or treats navigation as confirmation.
func workspaceExternalURL(spec InteractionSpec, id string) string {
	if spec.Kind != "form" || spec.Agent != "opencode" {
		return ""
	}
	var form nativeForm
	if interactionJSON(spec.NativeInput, &form) != nil || form.SessionID != spec.SessionID || form.ID != spec.NativeID {
		return ""
	}
	for _, raw := range form.Fields {
		var field struct{ Key, Type, URL string }
		if json.Unmarshal(raw, &field) != nil || field.Key != id || field.Type != "external" {
			continue
		}
		u, err := url.ParseRequestURI(field.URL)
		if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || len(field.URL) > 2048 || strings.Contains(field.URL, "\\") || cleanTerminalText(field.URL) != field.URL {
			return ""
		}
		return field.URL
	}
	return ""
}

// Wire choices are readable labels. Convert each back to its immutable
// option ID before running the original provider's full schema validator.
func workspaceInteractionAnswers(spec InteractionSpec, q workspaceRequestFrame) (string, error) {
	answers := map[string]json.RawMessage{}
	for id, raw := range q.Answers {
		field := slices.IndexFunc(spec.Fields, func(f InteractionField) bool { return f.ID == id })
		if field < 0 {
			return "", errProviderInvalid
		}
		f := spec.Fields[field]
		if len(f.Options) > 0 {
			optionID := func(v string) (string, bool) {
				for _, o := range f.Options {
					if o.Label == v {
						return o.ID, true
					}
				}
				return v, f.Custom
			}
			if f.Type == "multiselect" {
				var chosen []string
				if json.Unmarshal(raw, &chosen) != nil {
					return "", errProviderInvalid
				}
				for i, v := range chosen {
					value, ok := optionID(v)
					if !ok {
						return "", errProviderInvalid
					}
					chosen[i] = value
				}
				raw, _ = json.Marshal(chosen)
			} else {
				var value string
				if json.Unmarshal(raw, &value) != nil {
					return "", errProviderInvalid
				}
				id, ok := optionID(value)
				if !ok {
					return "", errProviderInvalid
				}
				raw, _ = json.Marshal(id)
			}
		}
		answers[id] = raw
	}
	payload := "{}"
	if len(answers) > 0 {
		raw, err := json.Marshal(map[string]any{"answers": answers})
		if err != nil {
			return "", errProviderInvalid
		}
		payload = string(raw)
	}
	if interactionAnswers(spec, q.Decision, payload) != nil {
		return "", errProviderInvalid
	}
	return payload, nil
}

func workspacePendingPrompt(s Store, p Pair, w workspaceSession) *workspaceHeldPrompt {
	_, logical := workspaceNativeOwner(w)
	if logical == "" {
		return nil
	}
	db, err := loadRuns(s)
	scope := replyScope(p.InstallationID, logical)
	if err != nil || db.retiredReplyScope(scope) {
		return nil
	}
	return currentWorkspacePrompt(s, p, w, db.ReplyHeads[scope])
}

func (srv *agentSessionService) respondWorkspacePrompt(ctx context.Context, w workspaceSession, q workspaceRequestFrame) workspaceReceipt {
	s := srv.store
	g := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	p := g.Pair
	stale := q.result("failed", "session_changed")
	held := workspacePendingPrompt(s, p, w)
	if held == nil || held.request.ID != q.RequestID || !slices.Contains(held.request.Actions, q.Decision) {
		return stale
	}
	locator := held.spec.Locator
	if held.approval != nil {
		locator = held.approval.Locator
	}
	if held.proof.verifyTarget(ctx, s, locator) != nil {
		return stale
	}
	if !g.cloudGrantFresh() && refreshRuntimeBusinessGrant(ctx, s, ctx.Value(workspaceAPIKey{}).(API)) != nil {
		return q.result("failed", "authorization_changed")
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return q.result("failed", "storage_unavailable")
	}
	defer unlock()
	current := workspacePendingPrompt(s, p, w)
	if current == nil || current.request.ID != q.RequestID || current.proof.Pairs[p.PairID] != held.proof.Pairs[p.PairID] ||
		!slices.Contains(current.request.Actions, q.Decision) || !srv.workspaceAllowed(ctx, q) || runtimeBusinessClaim(ctx, s) != nil {
		return stale
	}
	current.proof.Claim = current.proof.Pairs[p.PairID]
	if r := current.approval; r != nil {
		if held.approval == nil || held.approval.Digest != r.Digest || len(q.Answers) > 0 {
			return stale
		}
		r.State, r.DecisionID, r.DecidingPair, r.Action = "decision_recorded", q.Operation, p.PairID, q.Decision
		err = s.writeJSON("approval-"+r.RequestID+".json", r)
	} else if r := current.interaction; r != nil {
		if held.interaction == nil || held.interaction.Digest != r.Digest {
			return stale
		}
		response, e := workspaceInteractionAnswers(current.spec, q)
		if e != nil {
			return q.result("failed", "invalid_request")
		}
		r.Frame = &InteractionFrame{V: 1, PairID: p.PairID, RequestID: r.RequestID, Digest: r.Digest, Kind: r.Kind, Action: q.Decision, ResponseJSON: response, ResponseDigest: digest(response),
			DecisionID: q.Operation, PolicyGeneration: g.Envelope.GrantGeneration, RequestRevision: r.Revision, ExpiresAt: r.ExpiresAt}
		if r.Agent == "opencode" && q.Decision == "deny" {
			r.PermissionGroup = openCodeDispatchGroup(s, *r, current.spec)
		}
		r.State = "decision_recorded"
		err = saveInteractionTransitionLocked(s, *r)
	} else {
		return stale
	}
	if err != nil {
		return q.result("unknown", "outcome_unknown")
	}
	return q.result("accepted", "")
}
