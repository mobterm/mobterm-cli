package cli

import (
	"context"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"time"
)

func (srv *agentSessionService) runWorkspaceTurns(ctx context.Context, api API, w workspaceSession, input workspaceQueued, history []workspaceMessage, job *workspaceJob) {
	defer srv.jobs.Done()
	for {
		result, err := srv.doWorkspaceTurn(ctx, api, w, input, history, job)
		job.cancel()
		next, ok, updated, push := srv.finishWorkspaceTurn(w, input, job, result, err)
		if push && updated.Source == "external" {
			srv.notifyExternalCodexTurn(api, input, updated, result.nativeTurn)
		} else if push {
			srv.notifyWorkspaceTurn(api, input, updated, result.nativeTurn, ok)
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

// Called with board.mu held. The connector owns sampling and backpressure.
func (b *workspaceController) signalChange() {
	select {
	case b.urgent <- struct{}{}:
	default:
	}
}

// Called under board.mu. Coalesce token edits while keeping the visible minute
// current. This clock never changes the reply fence or advances the read cursor.
func (b *workspaceController) recordOutput(job *workspaceJob, now int64) {
	job.output = b.contentGeneration.Add(1)
	if now > job.lastActivity && (now/60 != job.lastActivity/60 || now-job.lastActivity >= 15) {
		job.lastActivity = now
		b.previewGeneration.Add(1)
	}
}

// Only a pre-submission check may return the sentinel. A similar error after
// native submission must never cause a turn to be queued a second time.
var errWorkspaceQueueGrant = errors.New("runtime_cloud_grant_unavailable")

type workspaceQueuedTurnKey struct{}

// Only the turn worker owns this callback. Provider setup can still pause
// the queue or switch launchers. The first successful prompt handoff ends
// that window and publishes the user row before processing any output.
type workspaceQueuedTurn struct {
	publish func()
}

func workspacePromptSubmitted(ctx context.Context) {
	turn, _ := ctx.Value(workspaceQueuedTurnKey{}).(*workspaceQueuedTurn)
	if turn != nil && turn.publish != nil {
		publish := turn.publish
		turn.publish = nil
		publish()
	}
}

func (srv *agentSessionService) checkWorkspaceTurnGrant(ctx context.Context, api API, q workspaceRequestFrame) error {
	g := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if g.cloudGrantFresh() {
		return nil
	}
	// Queued turns have no client waiting on a request deadline. Allow two
	// more short rounds of GETs, never extending the grant's freshness.
	check := ctx
	if q.Action == "queue" {
		var cancel context.CancelFunc
		check, cancel = context.WithTimeout(ctx, min(12*time.Second, time.Until(time.Unix(g.Envelope.Deadline, 0))))
		defer cancel()
	}
	for round := 0; ; round++ {
		if !srv.workspaceAllowed(ctx, q) {
			return errors.New("authorization_changed")
		}
		err := refreshRuntimeBusinessGrant(check, srv.store, api)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var transient *runtimeReadFailure
		if !errors.As(err, &transient) {
			return errors.New("authorization_changed")
		}
		if q.Action != "queue" {
			return err
		}
		end, _ := check.Deadline()
		delay := max(transient.after, (500*time.Millisecond<<round)+rand.N(250*time.Millisecond))
		if round >= 2 || time.Until(end) < delay+250*time.Millisecond || !sleepRuntime(check, delay) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return errWorkspaceQueueGrant
		}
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
	if err := srv.checkWorkspaceTurnGrant(check, api, input.q); err != nil {
		return empty, err
	}
	idx, e := srv.loadWorkspace(q)
	r := idx.Rows[w.ID]
	if e != nil || r == nil || r.Active != q.Operation || !workspaceProjectRoot(r) {
		return empty, errors.New("target_unverified")
	}
	if len(q.queueFiles) > 0 && !idx.queueFilesReady(q, accessBinding(g.Pair)) {
		return empty, errWorkspaceAttachment
	}
	paths, blocks, e := idx.resolveUploads(srv.store, w, q, accessBinding(g.Pair))
	if e != nil {
		return empty, e
	}
	if isWorkspaceHistoryAction(q.Action) {
		return srv.runWorkspaceHistory(check, api, w, input, job)
	}
	user := workspaceMessage{ID: q.Operation, Role: "user", Created: time.Now().Unix(), Blocks: append([]workspaceBlock{{Kind: "text", Text: q.Text}}, blocks...)}
	if q.Action == "fork" || q.Action == "handoff" {
		q.Text, q.Action = workspaceTransferText(history, q.Text), "create"
		history = nil
	}
	q.Attachments = paths
	q.uploadBlocks = blocks
	if q.Model == "" && w.Source == "managed" {
		q.Model, q.Options = w.Model, w.Options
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
		job.messages = trimWorkspaceTurn(upsertWorkspaceMessage(job.messages, m))
		now := time.Now().Unix()
		if m.Role == "user" || m.Role == "assistant" {
			// Publish the first user/assistant text without waiting for
			// the next clock change. Coalesce edits to that text.
			if job.preview.role != m.Role || now > job.previewSample {
				// A delayed edit may target an older bubble. Always choose
				// the latest prose on the current timeline.
				preview := latestWorkspacePreview(w.Agent, job.messages)
				job.previewSample = now
				if preview.text != "" && (preview.text != job.preview.text || preview.role != job.preview.role) {
					if preview.role != job.preview.role {
						srv.board.signalChange()
					}
					preview.at = now
					job.preview = preview
					srv.board.previewGeneration.Add(1)
				}
			}
		}
		srv.board.recordOutput(job, now)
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
		} else if input.q.Action == "reply" || input.q.Action == "resume" {
			if err := srv.captureWorkspaceContinuation(check, q, r); err != nil {
				return empty, err
			}
		}
		if q.RequestID == "" && input.q.Action != "queue" {
			emit(user)
		}
	}
	if err := srv.checkWorkspaceTurnGrant(check, api, input.q); err != nil {
		return empty, err
	}
	if !srv.workspaceAllowed(check, q) || runtimeBusinessClaim(check, srv.store) != nil {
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
		if req.followupCall != "" && !srv.recordFollowup(ctx, input, id, req) {
			return
		}
		// Native answer delivery must never wait for a push service.
		srv.board.generation.Add(1)
		srv.board.mu.Lock()
		srv.board.signalChange()
		srv.board.mu.Unlock()
		srv.jobs.Add(1)
		go func() {
			defer srv.jobs.Done()
			srv.notifyWorkspacePrompt(api, input, id, req)
		}()
	}
	checkpoint := srv.captureHistoryCheckpoint(check, w, q)
	if input.q.Action == "queue" {
		check = context.WithValue(check, workspaceQueuedTurnKey{}, &workspaceQueuedTurn{publish: func() {
			// Codex publishes a structured answer after validating its turn.
			if q.RequestID == "" {
				emit(user)
			}
		}})
	}
	result, err := actWorkspaceSession(withWorkspaceAPI(context.WithValue(check, sessionServiceKey{}, srv), api), srv.store, w, q, emit)
	result.checkpoint = checkpoint
	return result, err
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
	srv.board.mu.Lock()
	if job == nil || srv.board.active[w.ID] != job || job.op != q.Operation || job.finishing {
		srv.board.mu.Unlock()
		return none, false, w, false
	}
	job.finishing = true
	stopping := job.stopping
	srv.board.mu.Unlock()
	// A provider can publish turn/completed before the control goroutine
	// observes the matching RPC reply. Settle the two in that order without
	// holding the store or worker lock across I/O.
	if stopping != nil {
		<-stopping
	}
	for i, m := range result.Messages {
		result.Messages[i] = freezeWorkspaceMessage(srv.store, w, m)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var idx workspaceIndex
	unlock, e := srv.store.lock(ctx)
	if e == nil {
		defer unlock()
		idx, e = srv.loadWorkspace(q)
	}
	srv.board.mu.Lock()
	defer srv.board.mu.Unlock()
	if srv.board.active[w.ID] != job || job.op != q.Operation {
		return none, false, w, false
	}
	committed := false
	defer func() {
		srv.board.signalChange()
		if !job.finishing {
			return // The same worker took ownership of the next turn.
		}
		if !committed {
			srv.board.markAbandoned(w.ID, q.Operation, false)
			for _, queued := range job.pending {
				srv.board.markAbandoned(w.ID, queued.q.Operation, true)
			}
		}
		delete(srv.board.active, w.ID)
		srv.board.generation.Add(1)
	}()
	r := idx.Rows[w.ID]
	a, ok := idx.Claims[q.Operation]
	if e != nil || !ok || r == nil || r.Active != q.Operation || a.Epoch != srv.runtime.Epoch || a.Binding != accessBinding(input.gate.Pair) {
		return none, false, w, false
	}
	if errors.Is(runErr, errWorkspaceQueueGrant) && q.Action == "queue" && job.stop == "" && job.uncertainStop == "" &&
		r.Session.Source == "managed" && r.NativeID != "" && !r.Closed {
		if r.pauseUnsubmitted(idx, input, job.pending) == nil {
			committed = idx.save(srv.store) == nil
		}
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
	if q.Action == "rewind_files" {
		bindRewoundProject(r, &w, m, q)
	}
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
			for _, item := range mergeWorkspaceTurn(job.messages, result.Messages) {
				history = upsertWorkspaceMessage(history, item)
			}
			err = saveWorkspaceHistory(srv.store, w.ID, history)
			if err == nil {
				m.setPreview(latestWorkspacePreview(m.Agent, history))
			}
		}
		if err != nil {
			a.State, a.Error = "unknown", "storage_unavailable"
		}
		r.Legacy = ""
	}
	m.Title, m.Parent = w.Title, w.Parent
	m.Pinned, m.Archived, m.Muted = r.Session.Pinned, r.Session.Archived, r.Session.Muted
	finished := time.Now()
	m.Updated, m.Unread = finished.Unix(), true
	if m.Source == "external" && a.State == "queued" {
		// A provider queue receipt acknowledges handoff. Its subsequent turn
		// lives in native history and is never resubmitted by this daemon.
		a.State = "accepted"
	} else {
		m.Queued = 0
		if m.Source != "external" || a.State != "accepted" {
			r.recordResult(finished)
		}
	}
	if a.State == "unknown" {
		m.State = "unknown"
	} else if a.Error == "turn_interrupted" {
		m.State = "stopped"
	} else if a.State == "failed" {
		m.State = "failed"
	} else if m.Source == "managed" {
		m.State = "idle"
	}
	if job.stop != "" && errors.Is(runErr, context.Canceled) && a.Error == "outcome_unknown" && srv.ctx.Err() == nil {
		a.State, a.Error = "failed", "turn_interrupted"
		m.State = "stopped"
	}
	// An interrupt acknowledgement alone cannot override a normal terminal
	// event. In particular an interrupt racing completion must never replace it.
	if job.stop == "close" && (a.Error == "turn_interrupted" || a.State == "completed") {
		r.Closed = true
		r.discardHeld(idx)
	}
	if job.stop == "interrupt" {
		r.discardHeld(idx)
	}
	// Only reservations that never crossed the native submission fence
	// still exist. All other outcomes, including uncertainty, stay consumed.
	r.releaseFollowup(q.Operation)
	r.rememberHistoryTurn(q, result, a.State)
	r.setNative(m)
	r.Active, r.Epoch, r.Stamp = "", "", newRuntimeUUID()
	r.Resume = false
	idx.Claims[q.Operation] = a
	var next workspaceQueued
	canAdvance := m.NativeID != "" && m.Source == "managed" && !r.Closed
	replace := job.replacement != nil && canAdvance && a.Error == "turn_interrupted"
	remaining := slices.Clone(job.pending)
	if len(remaining) > 0 && (job.stop == "interrupt_hold" || job.stop == "" && job.uncertainStop == "interrupt_hold") {
		held, err := holdWorkspaceQueue(idx, remaining)
		if err != nil {
			return none, false, w, false
		}
		r.Held = held
		remaining = nil
	}
	if job.stop == "interrupt_send" && job.replacement != nil && !replace {
		cancelWorkspaceQueueItem(idx, r, job.replacement.q.Operation)
	}
	advance := replace || job.stop == "" && job.uncertainStop == "" && len(remaining) > 0 && canAdvance && a.State == "completed"
	if advance {
		if replace {
			next = *job.replacement
			remaining = slices.DeleteFunc(remaining, func(item workspaceQueued) bool { return item.q.Operation == next.q.Operation })
			r.Held = slices.DeleteFunc(r.Held, func(item workspaceHeld) bool { return item.ID == next.q.Operation })
		} else {
			next = remaining[0]
			remaining = remaining[1:]
		}
		claim := idx.Claims[next.q.Operation]
		if claim.SessionID != w.ID || claim.Binding != accessBinding(next.gate.Pair) {
			return none, false, w, false
		}
		claim.State, claim.Error, claim.Epoch = "working", "", srv.runtime.Epoch
		idx.Claims[next.q.Operation] = claim
		r.Active, r.Epoch, r.Session.State = next.q.Operation, srv.runtime.Epoch, "working"
	} else {
		for _, pending := range remaining {
			cancelWorkspaceQueueItem(idx, r, pending.q.Operation)
		}
		remaining = nil
	}
	if m.Source == "managed" {
		r.Session.Queued = len(remaining) + len(r.Held)
	}
	if idx.save(srv.store) != nil {
		return none, false, w, false
	}
	committed = true
	if advance {
		job.op, job.messages = next.q.Operation, nil
		job.preview, job.previewSample = workspacePreview{}, 0
		srv.board.generation.Add(1)
		job.lastActivity = 0
		job.selection = next.q.selection()
		job.pending = remaining
		job.stop, job.uncertainStop, job.replacement, job.stopping = "", "", nil, nil
		job.finishing = false
	}
	// A native queue receipt isn't completion. A monitored reply, however,
	// has the exact terminal event even when a separate watcher missed it.
	monitored := m.Source == "external" && q.Action == "reply" && m.completedCodexTurn(result.nativeTurn)
	return next, advance, m, (!isWorkspaceHistoryAction(q.Action) || q.Action == "edit_retry") && job.stop == "" && a.State == "completed" && !m.Muted && (m.Source == "managed" || monitored)
}

func (w workspaceSession) completedCodexTurn(turn string) bool {
	return w.Agent == "codex" && codexRolloutUUID.MatchString(turn) && w.Revision == codexTurnRevision(w.Binding, turn, "completed")
}

// Use the existing encrypted v2 completion envelope for the initiating Pair.
// The notification is just a deep link. It contains no reply authority.
func (srv *agentSessionService) notifyWorkspaceTurn(api API, input workspaceQueued, w workspaceSession, nativeTurn string, continuing bool) {
	ctx, cancel := context.WithTimeout(srv.ctx, 10*time.Second)
	defer cancel()
	q, g := input.q, input.gate
	g.Envelope.Deadline = time.Now().Unix() + 30
	g.CloudChecked = time.Time{}
	check := context.WithValue(ctx, runtimeBusinessContextKey{}, &g)
	if w.Muted || !srv.workspaceAllowed(check, q) {
		return
	}
	p := g.Pair
	now := time.Now().Unix()
	stream := randomID()
	payload := RunPayload{V: 2, InstallationID: q.Installation, Agent: w.Agent, SessionID: w.ID, RunID: q.Operation, StreamID: stream, Revision: 1, State: "turn_completed", Summary: cleanMessageSummary(w.Summary), Tools: []RunTool{}, OccurredAt: now, Source: &noticeSource{Session: audienceSession(p, w.ID)}}
	event := digest(strings.Join([]string{"agent-workspace", q.Pair, q.Operation}, "\x00"))
	intent := RunIntent{Key: event, Occurrence: q.Operation, PairID: p.PairID, Kind: "turn_completed",
		Payload: payload, ExpiresAt: now + 3600, Workspace: workspaceNoticeFor(g)}
	var nativeIdentity string
	if w.completedCodexTurn(nativeTurn) {
		e := externalEvent{Agent: w.Agent, Session: w.NativeID, Run: nativeTurn, State: "turn_completed"}
		if logical := e.logical(); logical != "" {
			nativeIdentity = e.identity(logical)
		}
	}
	stored, err := storeWorkspaceCompletion(ctx, srv.store, intent, nativeIdentity)
	if err != nil {
		return
	}
	if !continuing {
		_ = flushWorkspaceCompletion(ctx, srv.store, api, p, stored)
		return
	}
	// Reserve the original recipient and order before advancing, but never
	// make the next prompt wait on a capabilities lookup or a push service.
	srv.jobs.Go(func() {
		delivery, cancel := context.WithTimeout(srv.ctx, 10*time.Second)
		defer cancel()
		_ = flushWorkspaceCompletion(delivery, srv.store, api, p, stored)
	})
}
