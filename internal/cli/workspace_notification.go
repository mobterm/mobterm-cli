package cli

import (
	"context"
	"slices"
	"strings"
	"time"
)

// A waiting reminder carries only a link to the requesting Pair's workspace.
// It is offered only while that exact request is live. Never move this into
// the ordinary retry queue, where a stale question could outlive its owner.
func (srv *agentSessionService) notifyWorkspacePrompt(api API, input workspaceQueued, id string, req workspaceRequest) {
	if !bodyHashPattern.MatchString(req.ID) {
		return
	}
	ctx, cancel := context.WithTimeout(srv.ctx, 20*time.Second)
	defer cancel()
	q, g := input.q, input.gate
	g.Envelope.Deadline = time.Now().Unix() + 30
	g.CloudChecked = time.Time{}
	check := context.WithValue(ctx, runtimeBusinessContextKey{}, &g)
	p := g.Pair
	current := func() *workspaceRow {
		idx, err := srv.loadWorkspace(q)
		r := idx.Rows[id]
		if err != nil || r == nil || r.Closed || r.Session.Muted ||
			req.Expires != 0 && time.Now().Unix() >= req.Expires {
			return nil
		}
		if req.followupCall != "" {
			if !slices.ContainsFunc(r.Followups, func(f workspaceFollowup) bool { return f.Request.ID == req.ID && f.Reservation == "" }) {
				return nil
			}
		} else if r.Active != q.Operation || r.Epoch != srv.runtime.Epoch ||
			!slices.ContainsFunc(liveWorkspaceRequests(r.Session), func(other workspaceRequest) bool { return other.ID == req.ID }) {
			return nil
		}
		return r
	}
	if !srv.workspaceAllowed(check, q) {
		return
	}
	// Reserve before any network waits. Durable order is independent of
	// capability latency, and a stale prompt never acquires a later slot.
	unlock, err := srv.store.lock(ctx)
	if err != nil {
		return
	}
	row := current()
	if row == nil {
		unlock()
		return
	}
	w := row.public(p)
	order, err := reservePromptOrder(srv.store, row, req.nativeTurn)
	unlock()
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
		Source: &noticeSource{Session: w.NotificationSession, RunOrder: order},
	}
	event := digest(strings.Join([]string{"agent-workspace-prompt", q.Pair, q.Operation, id, req.ID}, "\x00"))
	srv.deliverLivePrompt(check, api, &g, event, expires, payload, func(ctx context.Context) bool {
		return srv.workspaceAllowed(ctx, q) && current() != nil
	}, nil)
}

// A lost response may follow a successful write. Keep the first ciphertext,
// event identity and source order, even when refreshing authorization. The
// observer's optional claim must also still belong to this exact live wait.
func (srv *agentSessionService) deliverLivePrompt(ctx context.Context, api API, g *runtimeBusinessGate, event string, expires int64, payload RunPayload, live, claim func(context.Context) bool) {
	p := g.Pair
	key, err := decode64(p.EncryptionKey, 32)
	if err != nil {
		return
	}
	var sealed Envelope
	_ = retryLivePrompt(ctx, expires, 5*time.Second, func(check context.Context) error {
		if !live(check) {
			return errNoticeSuppressed
		}
		c, err := runCapabilities(check, srv.store, api, p)
		if err != nil {
			return err
		}
		if !c.Enabled || !c.States || !c.Inbox || !c.WorkspaceRequests || !c.Policy.NeedsInput || !c.NotificationsEnabled ||
			sealed.EventID != "" && sealed.CapabilityGeneration != c.CapabilityGeneration {
			return errNoticeSuppressed
		}
		if err := refreshRuntimeBusinessGrant(check, srv.store, api); err != nil {
			return err
		}
		if !live(check) {
			return errNoticeSuppressed
		}
		if !g.cloudGrantFresh() {
			if err := refreshRuntimeBusinessGrant(check, srv.store, api); err != nil {
				return err
			}
		}
		if time.Now().Unix() >= min(c.ExpiresAt, expires) || claim != nil && !claim(check) {
			return errNoticeSuppressed
		}
		if sealed.EventID == "" {
			sealed, err = sealRun(key, Envelope{V: 2, PairID: p.PairID, EventID: event, Kind: "needs_input", StreamID: payload.StreamID,
				Revision: 1, CapabilityGeneration: c.CapabilityGeneration, ExpiresAt: expires}, payload, nil)
			if err != nil {
				return err
			}
		}
		if !g.cloudGrantFresh() || time.Now().Unix() >= min(c.ExpiresAt, expires) || runtimeBusinessLocalCheck(check, srv.store) != nil {
			return errNoticeSuppressed
		}
		_, err = api.pairQuery(check, srv.store, p, "POST", "/v2/pairs/"+p.PairID+"/events", sealed)
		return err
	})
}

// The caller holds the store lock. Only persist the sequence, never the prompt.
func reservePromptOrder(s Store, row *workspaceRow, turn string) (int64, error) {
	db, err := loadRuns(s)
	if err != nil {
		return 0, err
	}
	order, err := db.nextSourceOrder()
	if err != nil {
		return 0, err
	}
	if row.Session.Source == "external" && row.Session.Agent == "codex" && row.Logical != "" && turn != "" {
		db.advanceWaitingRun(row.Logical, "codex", turn, order)
	}
	return order, saveRuns(s, db)
}
