package cli

import (
	"context"
	"slices"
	"strings"
	"time"
)

// A waiting reminder carries only a link to the requesting Pair's workspace.
// It is offered once while that exact request is live. Never move this into
// the ordinary retry queue, where a stale question could outlive its owner.
func (srv *agentSessionService) notifyWorkspacePrompt(api API, input workspaceQueued, id string, req workspaceRequest) {
	if !bodyHashPattern.MatchString(req.ID) {
		return
	}
	ctx, cancel := context.WithTimeout(srv.ctx, 8*time.Second)
	defer cancel()
	q, g := input.q, input.gate
	g.Envelope.Deadline = time.Now().Unix() + 30
	g.CloudChecked = time.Time{}
	check := context.WithValue(ctx, runtimeBusinessContextKey{}, &g)
	p := g.Pair
	current := func() (workspaceSession, bool) {
		idx, err := srv.loadWorkspace(q)
		r := idx.Rows[id]
		if err != nil || r == nil || r.Active != q.Operation || r.Epoch != srv.runtime.Epoch || r.Closed || r.Session.Muted ||
			req.Expires != 0 && time.Now().Unix() >= req.Expires ||
			!slices.ContainsFunc(liveWorkspaceRequests(r.Session), func(other workspaceRequest) bool { return other.ID == req.ID }) {
			return workspaceSession{}, false
		}
		return r.public(p), true
	}
	w, active := current()
	if !active || !srv.workspaceAllowed(check, q) || refreshRuntimeBusinessGrant(check, srv.store, api) != nil {
		return
	}
	c, err := runCapabilities(ctx, srv.store, api, p)
	if err != nil || !c.Enabled || !c.States || !c.Inbox || !c.WorkspaceRequests || !c.Policy.NeedsInput ||
		c.NotificationsEnabled == nil || !*c.NotificationsEnabled {
		return
	}
	key, err := decode64(p.EncryptionKey, 32)
	if err != nil {
		return
	}
	now := time.Now().Unix()
	expires := now + 180
	if req.Expires > 0 {
		expires = min(expires, req.Expires)
	}
	state := "waiting_input"
	if req.Kind == "approval" || req.Kind == "plan" {
		state = "waiting_approval"
	}
	stream := randomID()
	payload := RunPayload{
		V: 2, InstallationID: q.Installation, Agent: w.Agent, SessionID: w.ID, RunID: q.Operation,
		StreamID: stream, Revision: 1, State: state, WorkspaceRequest: req.ID,
		Tools: []RunTool{}, OccurredAt: now,
		Source: &noticeSource{Session: w.NotificationSession, RunOrder: time.Now().UnixMicro()},
	}
	event := digest(strings.Join([]string{"agent-workspace-prompt", q.Pair, q.Operation, id, req.ID}, "\x00"))
	sealed, err := sealRun(key, Envelope{V: 2, PairID: p.PairID, EventID: event, Kind: "needs_input", StreamID: stream, Revision: 1, CapabilityGeneration: c.CapabilityGeneration, ExpiresAt: expires}, payload, nil)
	if err != nil || !g.cloudGrantFresh() && refreshRuntimeBusinessGrant(check, srv.store, api) != nil {
		return
	}
	if _, active = current(); !active || time.Now().Unix() >= min(c.ExpiresAt, expires) || !srv.workspaceAllowed(check, q) {
		return
	}
	_, _ = api.pairQuery(ctx, srv.store, p, "POST", "/v2/pairs/"+p.PairID+"/events", sealed)
}
