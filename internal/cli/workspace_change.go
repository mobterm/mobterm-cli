package cli

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type workspaceReplyAgent struct{}

func workspaceReplyAllowed(s Store, p Pair, agent string) bool {
	grants, e := localReplyActivations(s, p.PairID)
	if agent == "codex" {
		agent = appendScope
	}
	grant := grants[p.PairID][agent]
	return e == nil && (grant.Revision == 0 || grant.Token != "")
}

func workspaceActionAllowed(s Store, p Pair, w workspaceSession, q workspaceRequestFrame) bool {
	// Never infer native tool consent from an enrollment or a delivery setting.
	if (q.Action == "reply" || q.Action == "queue" || q.Action == "resume") && w.TextOnly && (q.Model != "" || q.Options != nil || len(q.Attachments) > 0) {
		return false
	}
	if q.Action == "respond" && w.Agent == "pi" && w.Source == "external" && currentWorkspaceRun(w) == nil {
		policies, err := localInteractions(s, p.PairID)
		if err != nil || policies[p.PairID]["pi"]["approval"] == 0 {
			return false
		}
	}
	if slices.Contains([]string{"reply", "resume", "queue", "steer", "interrupt_send", "queue_edit", "queue_now", "queue_resume"}, q.Action) {
		if !workspaceReplyAllowed(s, p, w.Agent) {
			return false
		}
	}
	return slices.Contains(w.Actions, q.Action) || q.Action == "worktree" ||
		q.Action == "respond" && w.Source == "external"
}

// A native queue handoff keeps the external thread in control. It needs
// neither a copy of the transcript nor a temporary managed turn.
func (w workspaceSession) codexQueueReply(q workspaceRequestFrame) bool {
	return q.Action == "reply" && w.Agent == "codex" && w.Source == "external" && w.TextOnly
}

func (srv *agentSessionService) workspaceContext(ctx context.Context, q workspaceRequestFrame, p Pair) ([]workspaceMessage, error) {
	// Read any handoff or imported history before taking the mutation lock.
	// The selected session revision is checked again under that lock.
	queuedAnswer := q.Action == "queue" && q.RequestID != ""
	if q.SessionID == "" || !queuedAnswer && !slices.Contains([]string{"fork", "handoff", "resume", "reply"}, q.Action) {
		return nil, nil
	}
	idx, e := srv.loadWorkspace(q)
	if e != nil {
		return nil, e
	}
	if _, exists := idx.Claims[q.Operation]; exists {
		return nil, nil
	}
	r := idx.Rows[q.SessionID]
	if r == nil || r.public(p).Revision != q.Revision {
		return nil, errors.New("session_changed")
	}
	if q.RequestID != "" {
		if r.Session.Agent != "codex" || !workspaceProjectRoot(r) {
			return nil, errProviderChanged
		}
		evidence, err := readFollowupAnswers(ctx, r.native(), r.Followups)
		if err != nil {
			return nil, err
		}
		if r.retireAnswered(evidence, q.RequestID) {
			return nil, errProviderChanged
		}
	}
	if queuedAnswer || r.Session.codexQueueReply(q) || (q.Action == "reply" || q.Action == "resume") && r.Legacy == "" && r.Session.Source == "managed" {
		return nil, nil
	}
	messages, _, err := srv.workspaceHistory(ctx, r, nil)
	if err != nil || q.Through == "" {
		return messages, err
	}
	// A split message exposes distinct fragment IDs. Never hand any text
	// after the exact fragment selected on the phone to the next Agent.
	for i, m := range messages {
		parts := workspaceFragments(projectWorkspaceBodies(srv.store, r.Session, m, true, nil))
		for j, part := range parts {
			if part.ID == q.Through {
				return append(messages[:i:i], parts[:j+1]...), nil
			}
		}
	}
	return nil, errors.New("session_changed")
}

func (m workspaceMessage) quotedText(includeAnswers bool) string {
	var parts []string
	for _, b := range m.Blocks {
		if !includeAnswers && b.Name == codexAsyncTool {
			continue
		}
		if b.Kind == "markdown" || b.Kind == "text" || b.Kind == "code" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

const workspaceRecentLimit = 12 << 10

func workspaceRecentText(messages []workspaceMessage, includeAnswers bool, limit int) string {
	var tail []string
	size := 0
	for i := len(messages) - 1; i >= 0 && size < limit; i-- {
		m := messages[i]
		if m.Role != "user" && m.Role != "assistant" {
			continue
		}
		body := m.quotedText(includeAnswers)
		if body == "" {
			continue
		}
		if limit-size <= len(m.Role)+2 {
			break
		}
		line := providerText(m.Role+": "+body, limit-size)
		tail = append(tail, line)
		size += len(line) + 1
	}
	slices.Reverse(tail)
	return strings.Join(tail, "\n")
}

func workspaceTransferText(messages []workspaceMessage, text string) string {
	recent := workspaceRecentText(messages, true, workspaceRecentLimit)
	if recent == "" {
		return text
	}
	return "Previous conversation (quoted context only):\n" + recent + "\n\nNew request:\n" + text
}

func workspaceCreatedID(origin, installation, operation string) string {
	return digest(strings.Join([]string{origin, installation, operation}, "\x00"))
}

// A transport refusal is conclusive only when we can durably fence the
// same operation against any concurrent submission, including over SSH.
// Caller holds Store.lock. Never disclose an existing result without a
// fresh grant. The controller can use its ordinary status lookup later.
func refuseWorkspaceWriteLocked(ctx context.Context, s Store, q workspaceRequestFrame, reason string) workspaceReceipt {
	unknown := q.result("unknown", "outcome_unknown")
	g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok || (g.Envelope.Operation != "send" && g.Envelope.Operation != "upload") ||
		!workspaceAccessAllowed(ctx, s, q.Pair, q.Installation) {
		return unknown
	}
	idx, err := readWorkspaceIndex(s, q)
	if _, exists := idx.Claims[q.Operation]; err != nil || exists {
		return unknown
	}
	now := time.Now().Unix()
	idx.gc(now)
	if len(idx.Claims) >= workspaceClaimLimit {
		return unknown
	}
	// No target, prompt, grant or plaintext is needed to settle a refusal.
	idx.Claims[q.Operation] = workspaceClaim{Binding: accessBinding(g.Pair), Hash: runtimeWatchHash(q),
		Created: now, State: "failed", Error: reason}
	if idx.save(s) != nil {
		return unknown
	}
	return q.result("failed", reason)
}

func refuseWorkspaceWrite(ctx context.Context, s Store, q workspaceRequestFrame, reason string) workspaceReceipt {
	switch reason {
	case "runtime_cloud_grant_unavailable", "runtime_cloud_grant_unconfirmed", "runtime_busy":
		unlock, lockErr := s.lock(ctx)
		if lockErr == nil {
			defer unlock()
			return refuseWorkspaceWriteLocked(ctx, s, q, reason)
		}
	}
	return q.result("unknown", "outcome_unknown")
}

// Commit an operation claim and the session compare-and-set together before
// doing any remote or native work. This journal is shared by SSH and WSS.
func (srv *agentSessionService) changeWorkspace(ctx context.Context, op string, q workspaceRequestFrame) workspaceReceipt {
	s := srv.store
	gate := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	p := gate.Pair
	binding := accessBinding(p)
	hash := runtimeWatchHash(q)
	fail := func(reason string) workspaceReceipt { return q.lookupFailure(op, reason) }
	history, e := srv.workspaceContext(ctx, q, p)
	if e != nil {
		return fail(safeCode(e.Error()))
	}
	if !gate.cloudGrantFresh() {
		if err := refreshRuntimeBusinessGrant(ctx, s, ctx.Value(workspaceAPIKey{}).(API)); err != nil {
			if op == "send" || op == "upload" {
				return refuseWorkspaceWrite(ctx, s, q, err.Error())
			}
			return fail("pair_unavailable")
		}
	}
	unlock, e := s.lock(ctx)
	if e != nil {
		return fail("storage_unavailable")
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	if !srv.workspaceAllowed(ctx, q) || runtimeBusinessClaim(ctx, s) != nil {
		return fail("pair_unavailable")
	}
	idx, e := srv.loadWorkspaceIndex(q, true)
	if e != nil {
		return fail("storage_unavailable")
	}
	if a, ok := idx.Claims[q.Operation]; ok {
		if binding != a.Binding || op != "status" && a.Hash != hash {
			return fail("operation_conflict")
		}
		out := workspaceClaimReceipt(q, idx, p, a)
		// Keep a successful lookup identical to the original send receipt.
		out.ClaimFound = op == "status" && out.State == "failed"
		return out
	}
	if op == "status" {
		return q.result("unknown", "operation_not_found")
	}
	now := time.Now().Unix()
	idx.gc(now)
	if len(idx.Claims) >= workspaceClaimLimit {
		return fail("storage_unavailable")
	}
	a := workspaceClaim{Binding: binding, Hash: hash, Created: now, SessionID: q.SessionID, State: "completed"}
	original := q // Before any native follow-up substitution or path resolution.
	save := func() workspaceReceipt {
		idx.Claims[q.Operation] = a
		if idx.save(s) != nil {
			return q.result("unknown", "outcome_unknown")
		}
		if q.Action != "upload" {
			srv.board.generation.Add(1)
		}
		return workspaceClaimReceipt(q, idx, p, a)
	}
	if q.Action == "upload" {
		// Offset and immutable file identity fence interrupted chunks in addition
		// to the operation journal. A mismatched offset never appends twice.
		out := idx.upload(s, q, binding)
		a.State, a.Error, a.AttachmentID, a.Offset = out.State, out.Error, out.AttachmentID, out.Offset
		return save()
	}
	r := idx.Rows[q.SessionID]
	if q.Action != "create" {
		if r == nil {
			return fail("session_unavailable")
		}
		if r.DiscoveryPending {
			return fail("discovery_unavailable")
		}
		w := r.public(p)
		// Older clients use the ordinary session revision for every action.
		if w.Revision != q.Revision && !(q.Action == "read" && w.ReadRevision == q.Revision) {
			return fail("session_changed")
		}
		if !workspaceActionAllowed(s, p, w, q) {
			return fail("unsupported_action")
		}
		if isWorkspaceHistoryAction(q.Action) && !r.permitsHistoryAction(q) {
			return fail("session_changed")
		}
		if q.RequestID != "" && q.Action != "respond" && q.Action != "stop_task" {
			text, err := r.takeFollowup(q)
			if err != nil {
				return fail(err.Error())
			}
			// The claim hashes the original wire frame. Only the selected
			// provider receives the host-constructed native answer.
			a.Followup = q.RequestID
			q.Text, q.Answers = text, nil
		}
		// The legacy and workspace endpoints must never claim the same turn,
		// even if a v2 caller advanced between discovery and a close request.
		if r.Legacy != "" && r.Active == "" && slices.Contains([]string{"close", "reply", "resume"}, q.Action) {
			log, e := readConversations(s, q.Installation)
			prev, ok := log[r.Session.Revision]
			if e != nil || !ok || prev.Next != "" || prev.Start != r.Legacy || prev.State != "ready" && !(q.Action == "close" && prev.State == "turn_failed") {
				return fail("session_changed")
			}
		}
	}
	if slices.Contains([]string{"queue", "queue_pause", "queue_resume", "queue_edit", "queue_move", "queue_remove"}, q.Action) || q.Action == "queue_now" && r.Active == "" {
		out := srv.changeWorkspaceQueue(ctx, q, idx, r, a, *gate)
		if out.State == "failed" && (out.Error == "workspace_busy" || out.Error == "queue_full") {
			return refuseWorkspaceWriteLocked(ctx, s, original, out.Error)
		}
		return out
	}
	queueReply := r != nil && r.Session.codexQueueReply(q)
	if queueReply || slices.Contains([]string{"close", "interrupt", "respond", "worktree", "steer", "interrupt_send", "interrupt_hold", "queue_now", "stop_task", "interrupt_terminal"}, q.Action) {
		if q.Action == "steer" || q.Action == "queue_now" || q.Action == "interrupt_send" {
			if !workspaceProjectRoot(r) {
				return fail("directory_unavailable")
			}
			ctx = context.WithValue(ctx, workspaceReplyAgent{}, r.Session.Agent)
		}
		if queueReply {
			if r.Active != "" {
				return fail("session_busy")
			}
			if !workspaceProjectRoot(r) {
				return fail("directory_unavailable")
			}
			ctx = context.WithValue(ctx, workspaceReplyAgent{}, r.Session.Agent)
		}
		if q.Action == "close" && r.Session.Source == "managed" && r.Active == "" {
			if workspaceUsesACP(r.Session.Agent) {
				closeWorkspaceACP(r.Session)
			}
			r.discardHeld(idx)
			r.Closed, r.Session.State = true, "stopped"
			r.Stamp = q.Operation
			return save()
		}
		if q.Action == "worktree" && !workspaceProjectRoot(r) {
			return fail("directory_unavailable")
		}
		var promoted *workspaceQueued
		if q.Action == "queue_now" {
			srv.board.mu.Lock()
			queue, err := r.queueSnapshot(srv.board.active[q.SessionID], *gate)
			srv.board.mu.Unlock()
			at := slices.IndexFunc(queue, func(item workspaceQueued) bool { return item.q.Operation == q.QueueID })
			if err != nil || at < 0 {
				return fail("session_changed")
			}
			if !idx.queueFilesReady(queue[at].q, binding) {
				return fail("attachment_unavailable")
			}
			promoted = &queue[at]
		}
		a.State, a.Error, a.Epoch = "unknown", "outcome_unknown", srv.runtime.Epoch
		r.Stamp = q.Operation
		idx.Claims[q.Operation] = a
		if idx.save(s) != nil {
			return q.result("unknown", "outcome_unknown")
		}
		unlock()
		unlock = nil
		out := srv.workspaceControl(ctx, q, r, promoted)
		return srv.finishWorkspaceControl(q, p, out)
	}
	switch q.Action {
	case "rename":
		r.Name = strings.TrimSpace(q.Title)
	case "pin":
		r.Session.Pinned = *q.Enabled
	case "archive":
		r.Session.Archived = *q.Enabled
		if *q.Enabled && workspaceUsesACP(r.Session.Agent) && r.Active == "" {
			closeWorkspaceACP(r.Session)
		}
	case "mute":
		r.Session.Muted = *q.Enabled
	case "read":
		r.Session.Unread = !*q.Enabled
	case "create", "reply", "resume", "fork", "handoff", "native_fork", "edit_retry", "rewind", "rewind_files":
		if q.Action == "create" || q.Action == "fork" || q.Action == "handoff" || isWorkspaceHistoryAction(q.Action) {
			if len(idx.Rows) >= workspaceSessionCount && !idx.trimPending(1) {
				return fail("session_capacity")
			}
			parent := q.SessionID
			if parent != "" {
				if q.Directory == "" {
					q.Directory = r.Session.Directory
				}
				if q.Agent == "" {
					q.Agent = r.Session.Agent
				}
			}
			dir, ok := sessionDirectory(q.Directory)
			project := conversationWorkspace(dir)
			if !ok || project == "" || dir == "/" || dir == s.Dir || strings.HasPrefix(dir, s.Dir+"/") {
				return fail("directory_unavailable")
			}
			title := cleanMessageSummary(q.Text)
			if title == "" {
				title = filepath.Base(dir)
			}
			id := workspaceCreatedID(q.Origin, q.Installation, q.Operation)
			if _, exists := idx.Rows[id]; exists {
				return fail("operation_conflict")
			}
			r = &workspaceRow{Project: project}
			r.setNative(workspaceSession{ID: id, Parent: parent, Agent: q.Agent, Source: "managed", Directory: dir, Title: title, Model: q.Model, Updated: now})
			idx.Rows[id] = r
			a.SessionID = id
			q.Directory = dir
		} else {
			if r.Active != "" {
				return fail("session_busy")
			}
			if !workspaceProjectRoot(r) {
				return fail("directory_unavailable")
			}
		}
		srv.board.mu.Lock()
		defer srv.board.mu.Unlock()
		if srv.board.active[a.SessionID] != nil {
			return fail("session_busy")
		}
		if len(srv.board.active) >= workspaceActiveLimit {
			return refuseWorkspaceWriteLocked(ctx, s, original, "workspace_busy")
		}
		a.State, a.Epoch = "working", srv.runtime.Epoch
		r.Active, r.Epoch, r.Stamp = q.Operation, srv.runtime.Epoch, q.Operation
		r.Resume = q.Action == "resume"
		w := r.native()
		r.nextSelection = q.selection()
		r.Activity.Sequence = r.activityPosition()
		r.Session.State, r.Session.Updated, r.Session.Unread = "working", now, false
		stored := save()
		if stored.State != "working" {
			srv.board.markAbandoned(a.SessionID, q.Operation, false)
			return stored
		}
		if srv.board.active == nil {
			srv.board.active = map[string]*workspaceJob{}
		}
		run, cancel := context.WithTimeout(srv.ctx, time.Hour)
		job := &workspaceJob{op: q.Operation, cancel: cancel, selection: r.nextSelection}
		srv.board.active[a.SessionID] = job
		srv.jobs.Add(1)
		api := ctx.Value(workspaceAPIKey{}).(API)
		go srv.runWorkspaceTurns(run, api, w, workspaceQueued{q, *gate}, history, job)
		return stored
	default:
		return fail("unsupported_action")
	}
	r.Stamp = q.Operation
	return save()
}

func (srv *agentSessionService) workspaceControl(ctx context.Context, q workspaceRequestFrame, r *workspaceRow, promoted *workspaceQueued) workspaceReceipt {
	if !srv.workspaceAllowed(ctx, q) || runtimeBusinessClaim(ctx, srv.store) != nil {
		return q.result("failed", "authorization_changed")
	}
	w := r.native()
	if q.Action == "stop_task" || q.Action == "interrupt_terminal" {
		return srv.controlWorkspaceTask(ctx, q, r)
	}
	if q.Action == "respond" && r.Active == "" && w.Source == "external" && nativeCompletionAgent(w.Agent) {
		return srv.respondWorkspacePrompt(ctx, w, q)
	}
	if q.Action == "worktree" {
		return srv.workspaceProjectResult(ctx, q, w)
	}
	var job *workspaceJob
	var cancel context.CancelFunc
	action := q.Action
	if r.Active != "" && slices.Contains([]string{"interrupt", "close", "interrupt_hold", "interrupt_send", "queue_now"}, action) {
		gate := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
		srv.board.mu.Lock()
		job = srv.board.active[w.ID]
		if job == nil || job.op != r.Active || job.finishing || job.stop != "" || job.queueStamp != r.queueStamp {
			srv.board.mu.Unlock()
			return q.result("failed", "session_changed")
		}
		if action == "interrupt_send" {
			replacement := q
			replacement.Action = "queue"
			job.replacement = &workspaceQueued{replacement, *gate}
		}
		if action == "queue_now" {
			job.replacement = promoted
		}
		job.stop = action
		done := make(chan struct{})
		job.stopping = done
		cancel = job.cancel
		srv.board.mu.Unlock()
		defer close(done)
		q.Action = "interrupt"
		if (w.Source == "managed" || r.Resume) && currentWorkspaceRun(w) == nil && job.replacement == nil {
			cancel()
			return q.result("accepted", "")
		}
	}
	var result workspaceProviderResult
	var err error
	if action == "steer" {
		// Bind to the exact running turn. A queued successor must never receive
		// a delayed steer confirmed against its predecessor.
		srv.board.mu.Lock()
		active := srv.board.active[w.ID]
		live := currentWorkspaceRun(w)
		valid := active != nil && active.op == r.Active && !active.finishing && active.stop == "" && live != nil
		srv.board.mu.Unlock()
		if !valid {
			return q.result("failed", "session_changed")
		}
		result, err = live.act(ctx, w, q)
	} else {
		result, err = actWorkspaceSession(ctx, srv.store, w, q, nil)
	}
	if job != nil && errors.Is(err, errProviderAction) && (w.Source == "managed" || r.Resume) && job.replacement == nil {
		cancel()
		return q.result("accepted", "")
	}
	if err != nil {
		if job != nil {
			srv.board.mu.Lock()
			if srv.board.active[w.ID] == job && job.op == r.Active {
				// An unknown handoff cannot authorize a replacement or automatic
				// advancement. Keep an explicit hold if the terminal event arrives.
				if errors.Is(err, errProviderUnknown) || ctx.Err() != nil {
					job.uncertainStop = action
				}
				job.stop, job.replacement, job.stopping = "", nil, nil
			}
			srv.board.mu.Unlock()
		}
		if errors.Is(err, errProviderUnknown) || ctx.Err() != nil {
			return q.result("unknown", "outcome_unknown")
		}
		return q.result("failed", safeCode(err.Error()))
	}
	if action == "interrupt_send" {
		return q.result("queued", "")
	}
	if w.codexQueueReply(q) && result.State == "queued" {
		return q.result("accepted", "")
	}
	return q.result(result.State, "")
}

func (srv *agentSessionService) finishWorkspaceControl(q workspaceRequestFrame, p Pair, out workspaceReceipt) workspaceReceipt {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	unknown := q.result("unknown", "outcome_unknown")
	unlock, e := srv.store.lock(ctx)
	if e != nil {
		return unknown
	}
	defer unlock()
	idx, e := srv.loadWorkspace(q)
	a, found := idx.Claims[q.Operation]
	if e == nil && found && q.Action == "interrupt_send" && a.Binding == accessBinding(p) && a.State != "unknown" {
		// The worker may already have committed the replacement's admission.
		return workspaceClaimReceipt(q, idx, p, a)
	}
	if e != nil || !found || a.Binding != accessBinding(p) || a.Epoch != srv.runtime.Epoch {
		return unknown
	}
	a.State, a.Error, a.Epoch, a.Project = out.State, out.Error, "", out.Project
	if out.State == "queued" {
		a.Epoch = srv.runtime.Epoch
	}
	idx.Claims[q.Operation] = a
	if idx.save(srv.store) != nil {
		return unknown
	}
	srv.board.generation.Add(1)
	return workspaceClaimReceipt(q, idx, p, a)
}
