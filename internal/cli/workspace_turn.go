package cli

import (
	"context"
	"errors"
	"strings"
	"time"
)

func (srv *agentSessionService) runWorkspaceTurns(ctx context.Context, api API, w workspaceSession, input workspaceQueued, history []workspaceMessage, job *workspaceJob) {
	defer srv.jobs.Done()
	for {
		result, err := srv.doWorkspaceTurn(ctx, api, w, input, history, job)
		job.cancel()
		next, ok, updated, push := srv.finishWorkspaceTurn(w, input, job, result, err)
		if push {
			srv.notifyWorkspaceTurn(api, input, updated)
		}
		if !ok {
			return
		}
		w, input, history = updated, next, nil
		// A queued message has its own authorization and lifetime. A completed
		// predecessor permits the next turn, never the previous operation again.
		ctx = srv.ctx
		srv.board.mu.Lock()
		ctx, job.cancel = context.WithTimeout(ctx, time.Hour)
		if job.stop != "" {
			job.cancel()
		}
		srv.board.mu.Unlock()
	}
}

func (srv *agentSessionService) doWorkspaceTurn(ctx context.Context, api API, w workspaceSession, input workspaceQueued, history []workspaceMessage, job *workspaceJob) (workspaceProviderResult, error) {
	q, g := input.q, input.gate
	empty := workspaceProviderResult{Session: w}
	if q.Action == "queue" {
		q.Action = "reply"
		g.Envelope.Deadline = time.Now().Add(30 * time.Second).Unix()
		g.CloudChecked = time.Time{}
	}
	check := context.WithValue(ctx, runtimeBusinessContextKey{}, &g)
	if q.Action == "reply" || q.Action == "resume" {
		// A device may have revoked one legacy reply scope during the
		// previous turn, without changing the workspace grant itself.
		if !workspaceReplyAllowed(srv.store, g.Pair, w.Agent) {
			return empty, errors.New("authorization_changed")
		}
		check = context.WithValue(check, workspaceReplyAgent{}, w.Agent)
	}
	if !srv.workspaceAllowed(check, q) {
		return empty, errors.New("authorization_changed")
	}
	if !g.cloudGrantFresh() && refreshRuntimeBusinessGrant(check, srv.store, api) != nil {
		return empty, errors.New("authorization_changed")
	}
	idx, e := srv.loadWorkspace(q)
	r := idx.Rows[w.ID]
	if e != nil || r == nil || r.Active != q.Operation || !workspaceProjectRoot(r) {
		return empty, errors.New("target_unverified")
	}
	paths, blocks, e := idx.resolveUploads(srv.store, w, q, accessBinding(g.Pair))
	if e != nil {
		return empty, e
	}
	user := workspaceMessage{ID: q.Operation, Role: "user", Created: time.Now().Unix(), Blocks: append([]workspaceBlock{{Kind: "text", Text: q.Text}}, blocks...)}
	if q.Action == "fork" || q.Action == "handoff" {
		q.Text, q.Action = workspaceTransferText(history, q.Text), "create"
		history = nil
	}
	q.Attachments = paths
	q.uploadBlocks = blocks
	if q.Model == "" && w.Source == "managed" {
		q.Model = w.Model
	}
	emit := func(m workspaceMessage) {
		if ctx.Err() != nil || len(m.Blocks) == 0 || m.ID == "" {
			return
		}
		m = freezeWorkspaceMessage(srv.store, w, m)
		srv.board.mu.Lock()
		defer srv.board.mu.Unlock()
		if current := srv.board.active[w.ID]; current != job || current.op != q.Operation {
			return
		}
		job.messages = upsertWorkspaceMessage(job.messages, m)
		srv.board.generation.Add(1)
	}
	if w.Source == "managed" || q.Action == "resume" || q.Action == "reply" {
		if history != nil {
			frozen := make([]workspaceMessage, 0, len(history))
			for _, m := range history {
				frozen = append(frozen, freezeWorkspaceMessage(srv.store, w, m))
			}
			if saveWorkspaceHistory(srv.store, w.ID, frozen) != nil {
				return empty, errWorkspaceStore
			}
		}
		emit(user)
	}
	if !g.cloudGrantFresh() && refreshRuntimeBusinessGrant(check, srv.store, api) != nil || !srv.workspaceAllowed(check, q) || runtimeBusinessClaim(check, srv.store) != nil {
		return empty, errors.New("authorization_changed")
	}
	// Provider processes are bound to the daemon lifetime, never to an HTTP
	// response or an individual SSH channel. They receive no relay credentials.
	id := w.ID
	if w.Source == "managed" && w.NativeID == "" {
		w.onBind = func(bound workspaceSession) {
			srv.bindWorkspaceTurn(ctx, input, id, bound)
		}
	}
	w.onRequest = func(req workspaceRequest) {
		// Native answer delivery must never wait for a push service.
		srv.board.generation.Add(1)
		srv.jobs.Add(1)
		go func() {
			defer srv.jobs.Done()
			srv.notifyWorkspacePrompt(api, input, id, req)
		}()
	}
	return actWorkspaceSession(withWorkspaceAPI(context.WithValue(check, sessionServiceKey{}, srv), api), srv.store, w, q, emit)
}

// The provider can create an on-disk transcript before its first answer.
// Associate the native ID as soon as the private process announces it, so
// discovery cannot offer the same thread as a second, writable conversation.
func (srv *agentSessionService) bindWorkspaceTurn(ctx context.Context, input workspaceQueued, id string, w workspaceSession) {
	if w.ID != id || w.Source != "managed" || !validConversationID(w.Agent, w.NativeID) {
		return
	}
	unlock, err := srv.store.lock(ctx)
	if err != nil {
		return
	}
	defer unlock()
	idx, err := srv.loadWorkspace(input.q)
	row := idx.Rows[id]
	if err != nil || row == nil || row.Session.Source != "managed" || row.NativeID != "" ||
		row.Active != input.q.Operation || row.Epoch != srv.runtime.Epoch || row.Session.Agent != w.Agent ||
		row.Session.Directory != w.Directory || !workspaceProjectRoot(row) {
		return
	}
	binding := workspaceProviderBinding(w, row.Project)
	if binding == "" || w.Binding != "" && binding != w.Binding {
		return
	}
	row.NativeID, row.Storage, row.Binding = w.NativeID, w.Storage, binding
	_ = idx.save(srv.store)
}

func (srv *agentSessionService) finishWorkspaceTurn(w workspaceSession, input workspaceQueued, job *workspaceJob, result workspaceProviderResult, runErr error) (workspaceQueued, bool, workspaceSession, bool) {
	q := input.q
	var none workspaceQueued
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for i, m := range result.Messages {
		result.Messages[i] = freezeWorkspaceMessage(srv.store, w, m)
	}
	unlock, e := srv.store.lock(ctx)
	if e != nil {
		return none, false, w, false
	}
	defer unlock()
	srv.board.mu.Lock()
	defer srv.board.mu.Unlock()
	if srv.board.active[w.ID] != job || job.op != q.Operation {
		return none, false, w, false
	}
	keep := false
	defer func() {
		if !keep {
			delete(srv.board.active, w.ID)
			srv.board.generation.Add(1)
		}
	}()
	idx, e := srv.loadWorkspace(q)
	r := idx.Rows[w.ID]
	a, ok := idx.Claims[q.Operation]
	if e != nil || !ok || r == nil || r.Active != q.Operation || a.Epoch != srv.runtime.Epoch || a.Binding != accessBinding(input.gate.Pair) {
		return none, false, w, false
	}
	a.Epoch, a.State, a.Error = "", result.State, ""
	if runErr != nil || result.State == "" {
		a.State, a.Error = "unknown", "outcome_unknown"
		if runErr != nil && !errors.Is(runErr, errProviderUnknown) && !errors.Is(runErr, context.Canceled) && !errors.Is(runErr, context.DeadlineExceeded) {
			a.State, a.Error = "failed", safeCode(runErr.Error())
		}
	}
	m := result.Session
	m.onRequest, m.onBind = nil, nil
	if m.ID != w.ID || m.Agent != w.Agent || m.Directory != w.Directory || w.NativeID != "" && m.NativeID != w.NativeID ||
		m.NativeID != "" && !validConversationID(m.Agent, m.NativeID) {
		m = w
		a.State, a.Error = "unknown", "target_unverified"
	}
	if q.Action == "resume" && w.Source == "external" && a.State == "completed" {
		m.Source, m.TextOnly = "managed", false
	}
	if m.Source == "managed" {
		if r.NativeID != "" && r.NativeID == m.NativeID && r.Storage != "" && m.Storage == "" {
			m.Storage, m.Binding = r.Storage, r.Binding
		}
		// A user interrupt can occur after the launcher supplied its session
		// ID, but before the normal terminal event established a binding.
		if job.stop != "" && m.NativeID != "" && m.Binding == "" && workspaceProjectRoot(r) {
			m.Binding = workspaceProviderBinding(m, r.Project)
		}
		history, err := loadWorkspaceHistory(srv.store, w.ID)
		if err == nil {
			for _, item := range job.messages {
				history = upsertWorkspaceMessage(history, item)
			}
			for _, item := range result.Messages {
				history = upsertWorkspaceMessage(history, item)
			}
			err = saveWorkspaceHistory(srv.store, w.ID, history)
		}
		if err != nil {
			a.State, a.Error = "unknown", "storage_unavailable"
		}
		r.Legacy = ""
	}
	m.Title, m.Parent = w.Title, w.Parent
	m.Pinned, m.Archived, m.Muted = r.Session.Pinned, r.Session.Archived, r.Session.Muted
	m.Updated, m.Unread = time.Now().Unix(), true
	if m.Source == "external" && a.State == "queued" {
		// A provider queue receipt acknowledges handoff. Its subsequent turn
		// lives in native history and is never resubmitted by this daemon.
		a.State = "accepted"
	} else {
		m.Queued = 0
	}
	if a.State == "unknown" {
		m.State = "unknown"
	} else if a.State == "failed" {
		m.State = "failed"
	} else if m.Source == "managed" {
		m.State = "idle"
	}
	if job.stop != "" {
		m.State = "stopped"
		r.Closed = job.stop == "close"
		if errors.Is(runErr, context.Canceled) {
			a.State, a.Error = "completed", ""
		}
	}
	r.setNative(m)
	r.Active, r.Epoch, r.Stamp = "", "", newRuntimeUUID()
	r.Resume = false
	idx.Claims[q.Operation] = a
	var next workspaceQueued
	advance := len(job.pending) > 0 && job.stop == "" && a.State == "completed" && m.NativeID != "" && m.Source == "managed"
	if advance {
		next = job.pending[0]
		job.pending = job.pending[1:]
		claim := idx.Claims[next.q.Operation]
		claim.State = "working"
		idx.Claims[next.q.Operation] = claim
		r.Active, r.Epoch, r.Session.State = next.q.Operation, srv.runtime.Epoch, "working"
		r.Session.Queued = len(job.pending)
	} else {
		for _, pending := range job.pending {
			id := pending.q.Operation
			claim := idx.Claims[id]
			claim.State, claim.Error, claim.Epoch = "failed", "queue_cancelled", ""
			idx.Claims[id] = claim
		}
	}
	if idx.save(srv.store) != nil {
		return none, false, w, false
	}
	if advance {
		job.op, job.messages = next.q.Operation, nil
		keep = true
	}
	return next, advance, m, !advance && job.stop == "" && a.State == "completed" && m.Source == "managed" && !m.Muted
}

// Use the existing encrypted v2 completion envelope for the initiating Pair.
// The notification is just a deep link. It contains no reply authority.
func (srv *agentSessionService) notifyWorkspaceTurn(api API, input workspaceQueued, w workspaceSession) {
	ctx, cancel := context.WithTimeout(srv.ctx, 10*time.Second)
	defer cancel()
	q, g := input.q, input.gate
	g.Envelope.Deadline = time.Now().Unix() + 30
	g.CloudChecked = time.Time{}
	check := context.WithValue(ctx, runtimeBusinessContextKey{}, &g)
	if !srv.workspaceAllowed(check, q) || refreshRuntimeBusinessGrant(check, srv.store, api) != nil {
		return
	}
	p := g.Pair
	c, err := runCapabilities(ctx, srv.store, api, p)
	if err != nil || !c.Enabled || !c.States || !c.Inbox || !c.UnboundCompletions || !c.Policy.TurnCompleted || c.NotificationsEnabled == nil || !*c.NotificationsEnabled {
		return
	}
	key, e := decode64(p.EncryptionKey, 32)
	if e != nil {
		return
	}
	now := time.Now().Unix()
	stream := randomID()
	payload := RunPayload{V: 2, InstallationID: q.Installation, Agent: w.Agent, SessionID: w.ID, RunID: q.Operation, StreamID: stream, Revision: 1, State: "turn_completed", Summary: cleanMessageSummary(w.Summary), Tools: []RunTool{}, OccurredAt: now, Source: &noticeSource{Session: audienceSession(p, w.ID), RunOrder: time.Now().UnixMicro()}}
	event := digest(strings.Join([]string{"agent-workspace", q.Pair, q.Operation}, "\x00"))
	sealed, e := sealRun(key, Envelope{V: 2, PairID: p.PairID, EventID: event, Kind: "turn_completed", StreamID: stream, Revision: 1, CapabilityGeneration: c.CapabilityGeneration, ExpiresAt: now + 3600}, payload, nil)
	if e != nil || !srv.workspaceAllowed(check, q) {
		return
	}
	d, e := enqueueRunReminder(ctx, srv.store, RunIntent{PairID: p.PairID, Kind: "turn_completed", Payload: payload, Envelope: &sealed})
	if e == nil && d.State == "pending" {
		_, _ = deliverOne(ctx, srv.store, api, d)
	}
}
