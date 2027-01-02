package cli

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"slices"
	"time"
)

const (
	workspaceQueueLimit  = 8
	workspaceActiveLimit = 8
)

type workspaceQueueItem struct {
	ID              string `json:"id"`
	Text            string `json:"text"`
	AttachmentCount int    `json:"attachment_count"`
	Editable        bool   `json:"editable"`
	Model           string `json:"model,omitempty"`
}

// Resuming is explicit. Keep unsent content out of the plaintext index, and
// never persist a gate, bearer token or provider credentials for later use.
type workspaceHeld struct {
	ID      string `json:"id"`
	Binding string `json:"binding"`
	Sealed  []byte `json:"sealed"`
}

// Pin the original upload record as well as its UUID. Reusing an expired
// upload ID must not silently substitute another file when a queue resumes.
type workspaceHeldContent struct {
	Frame workspaceRequestFrame `json:"frame"`
	Files []string              `json:"files,omitempty"`
}

func (idx workspaceIndex) queueFilesReady(q workspaceRequestFrame, binding string) bool {
	if len(q.Attachments) != len(q.queueFiles) {
		return false
	}
	for i, id := range q.Attachments {
		u, ok := idx.Uploads[workspaceUploadKey(q, id)]
		if !ok || u.Hash == "" || u.Binding != binding || u.Created < time.Now().Unix()-86400 ||
			u.Next != u.Bytes || q.queueFiles[i] != runtimeWatchHash(u) {
			return false
		}
	}
	return true
}

func holdWorkspaceQueue(idx workspaceIndex, pending []workspaceQueued) ([]workspaceHeld, error) {
	held := make([]workspaceHeld, 0, len(pending))
	for _, item := range pending {
		p, q := item.gate.Pair, item.q
		a := idx.Claims[q.Operation]
		if a.State != "queued" || a.Binding != accessBinding(p) || a.SessionID != q.SessionID {
			return nil, errProviderChanged
		}
		key, err := decode64(p.EncryptionKey, 32)
		if err != nil {
			return nil, errProviderChanged
		}
		cipher, err := runtimeBusinessAEAD(key, p.PairID, "mobterm/workspace/held/1")
		if err != nil {
			return nil, errProviderChanged
		}
		raw, err := json.Marshal(workspaceHeldContent{q, q.queueFiles})
		if err != nil {
			return nil, errWorkspaceStore
		}
		nonce := make([]byte, cipher.NonceSize())
		rand.Read(nonce)
		sealed := cipher.Seal(nonce, nonce, raw, []byte(q.SessionID+q.Operation+a.Binding))
		held = append(held, workspaceHeld{q.Operation, a.Binding, sealed})
		a.Epoch = ""
		idx.Claims[q.Operation] = a
	}
	return held, nil
}

func (h workspaceHeld) open(p Pair, session string) (workspaceRequestFrame, error) {
	var q workspaceRequestFrame
	key, err := decode64(p.EncryptionKey, 32)
	if err != nil || h.Binding != accessBinding(p) {
		return q, errProviderChanged
	}
	c, err := runtimeBusinessAEAD(key, p.PairID, "mobterm/workspace/held/1")
	if err != nil || len(h.Sealed) < c.NonceSize()+c.Overhead() {
		return q, errWorkspaceStore
	}
	raw, err := c.Open(nil, h.Sealed[:c.NonceSize()], h.Sealed[c.NonceSize():], []byte(session+h.ID+h.Binding))
	var item workspaceHeldContent
	if err != nil || json.Unmarshal(raw, &item) != nil {
		return q, errWorkspaceStore
	}
	q = item.Frame
	q.queueFiles = item.Files
	if q.Operation != h.ID || q.SessionID != session || q.Pair != p.PairID || q.Action != "queue" {
		return q, errWorkspaceStore
	}
	return q, nil
}

func (r *workspaceRow) addQueueActions(w *workspaceSession, p Pair) {
	if r.Closed || w.Source != "managed" {
		return
	}
	w.QueuePaused = len(r.Held) > 0
	if w.QueuePaused {
		w.Queued = len(r.Held)
	}
	own := r.queueOwner == "" || r.queueOwner == accessBinding(p)
	if w.QueuePaused {
		own = r.Held[0].Binding == accessBinding(p)
	}
	live := r.Active != "" && r.NativeID != "" && currentWorkspaceRun(*w) != nil
	if live {
		if w.Agent == "codex" && w.State != "waiting" {
			w.Actions = append(w.Actions, "steer")
		}
		w.Actions = append(w.Actions, "interrupt_send")
	}
	if w.Queued == 0 {
		return
	}
	if !own {
		w.Actions = slices.DeleteFunc(w.Actions, func(s string) bool { return s == "queue" })
		return
	}
	w.Actions = append(w.Actions, "queue_list", "queue_remove", "queue_edit")
	if w.Queued > 1 {
		w.Actions = append(w.Actions, "queue_move")
	}
	if r.Active != "" {
		w.Actions = append(w.Actions, "interrupt_hold")
		if !w.QueuePaused {
			w.Actions = append(w.Actions, "queue_pause")
		}
	}
	canRun := r.Active != "" || r.NativeID != "" && w.State != "unknown" && w.State != "working"
	if w.QueuePaused && canRun {
		w.Actions = append(w.Actions, "queue_resume")
	}
	if live || r.Active == "" && canRun {
		w.Actions = append(w.Actions, "queue_now")
	}
}

func (r *workspaceRow) queueSnapshot(job *workspaceJob, gate runtimeBusinessGate) ([]workspaceQueued, error) {
	if len(r.Held) > 0 {
		var queue []workspaceQueued
		for _, h := range r.Held {
			frame, err := h.open(gate.Pair, r.Session.ID)
			if err != nil {
				return nil, err
			}
			queue = append(queue, workspaceQueued{frame, gate})
		}
		return queue, nil
	}
	if job == nil || job.op != r.Active || job.queueStamp != r.queueStamp || len(job.pending) != r.Session.Queued {
		return nil, errProviderChanged
	}
	for _, item := range job.pending {
		if item.gate.Pair != gate.Pair {
			return nil, errProviderChanged
		}
	}
	return slices.Clone(job.pending), nil
}

func (srv *agentSessionService) inspectWorkspaceQueue(q workspaceRequestFrame, p Pair, r *workspaceRow) workspaceReceipt {
	w := r.public(p)
	if q.Revision != "" && q.Revision != w.Revision || !slices.Contains(w.Actions, "queue_list") {
		return q.result("failed", "session_changed")
	}
	srv.board.mu.Lock()
	queue, err := r.queueSnapshot(srv.board.active[w.ID], runtimeBusinessGate{Pair: p})
	srv.board.mu.Unlock()
	if err != nil {
		return q.result("failed", safeCode(err.Error()))
	}
	out := q.result("completed", "")
	out.Session = &w
	cursor := func(id string) string { return digest(w.Revision + id) }
	for _, pending := range queue {
		frame := pending.q
		if q.Cursor != "" && len(out.QueueItems) == 0 && q.Cursor != cursor(frame.Operation) {
			continue
		}
		item := workspaceQueueItem{ID: frame.Operation, Text: frame.Text, AttachmentCount: len(frame.Attachments), Model: frame.Model, Editable: frame.RequestID == ""}
		// The provider envelope for a question can include hidden IDs and answers.
		if !item.Editable {
			item.Text = ""
		}
		out.QueueItems = append(out.QueueItems, item)
		if raw, e := json.Marshal(out); e != nil || len(raw) > workspaceFrameLimit-512 {
			out.QueueItems = out.QueueItems[:len(out.QueueItems)-1]
			out.Next = cursor(frame.Operation)
			break
		}
	}
	if len(out.QueueItems) == 0 {
		return q.result("failed", "session_changed")
	}
	return out
}

func cancelWorkspaceQueueItem(idx workspaceIndex, r *workspaceRow, id string) {
	r.releaseFollowup(id)
	a := idx.Claims[id]
	a.State, a.Error, a.Epoch = "failed", "queue_cancelled", ""
	idx.Claims[id] = a
}

func (r *workspaceRow) discardHeld(idx workspaceIndex) {
	for _, item := range r.Held {
		cancelWorkspaceQueueItem(idx, r, item.ID)
	}
	r.Held = nil
	r.Session.Queued = 0
}

// A transient grant failure happened before native submission. Commit the
// paused queue and its original claims together. While the head waited, the
// user could have paused, filled or replaced the tail from another Pair.
func (r *workspaceRow) pauseUnsubmitted(idx workspaceIndex, head workspaceQueued, tail []workspaceQueued) error {
	id := head.q.Operation
	a := idx.Claims[id]
	sameOwner := (len(r.Held) == 0 || r.Held[0].Binding == a.Binding) &&
		(len(tail) == 0 || accessBinding(tail[0].gate.Pair) == a.Binding)
	if sameOwner && len(tail)+len(r.Held) < workspaceQueueLimit {
		a.State, a.Error, a.Epoch = "queued", "", ""
		tail = append([]workspaceQueued{head}, tail...)
	} else {
		// Do not mix owners or evict another already acknowledged item.
		a.State, a.Error, a.Epoch = "failed", errWorkspaceQueueGrant.Error(), ""
		r.releaseFollowup(id)
	}
	idx.Claims[id] = a
	held, err := holdWorkspaceQueue(idx, tail)
	if err != nil {
		return err
	}
	r.Held = append(held, r.Held...)
	r.Active, r.Epoch, r.Stamp = "", "", newRuntimeUUID()
	r.Session.State, r.Session.Queued = "idle", len(r.Held)
	r.Session.Unread, r.Resume = true, false
	return nil
}

// Caller owns the store lock. Publish changes to the worker only after the
// matching queue, session revision and operation receipts commit together.
func (srv *agentSessionService) changeWorkspaceQueue(ctx context.Context, q workspaceRequestFrame, idx workspaceIndex, r *workspaceRow, a workspaceClaim, gate runtimeBusinessGate) workspaceReceipt {
	srv.board.mu.Lock()
	defer srv.board.mu.Unlock()
	job := srv.board.active[q.SessionID]
	fail := func(code string) workspaceReceipt { return q.result("failed", code) }
	if r.Active != "" && (job == nil || job.op != r.Active || job.finishing || job.stop != "") || r.Active == "" && job != nil {
		return fail("session_busy")
	}
	queue, err := r.queueSnapshot(job, gate)
	if err != nil {
		return fail(safeCode(err.Error()))
	}
	paused := len(r.Held) > 0
	at := slices.IndexFunc(queue, func(item workspaceQueued) bool { return item.q.Operation == q.QueueID })
	if q.QueueID != "" && at < 0 {
		return fail("session_changed")
	}
	var start *workspaceQueued
	switch q.Action {
	case "queue":
		if len(queue) >= workspaceQueueLimit {
			return fail("queue_full")
		}
		for _, id := range q.Attachments {
			q.queueFiles = append(q.queueFiles, runtimeWatchHash(idx.Uploads[workspaceUploadKey(q, id)]))
		}
		if !idx.queueFilesReady(q, a.Binding) {
			return fail("attachment_unavailable")
		}
		a.State, a.Epoch = "queued", srv.runtime.Epoch
		queue = append(queue, workspaceQueued{q, gate})
	case "queue_pause":
		paused = true
	case "queue_edit":
		if queue[at].q.RequestID != "" {
			return fail("unsupported_action")
		}
		queue[at].q.Text = q.Text
	case "queue_remove":
		cancelWorkspaceQueueItem(idx, r, q.QueueID)
		queue = slices.Delete(queue, at, at+1)
	case "queue_move":
		if *q.QueueIndex >= len(queue) {
			return fail("session_changed")
		}
		item := queue[at]
		queue = slices.Insert(slices.Delete(queue, at, at+1), *q.QueueIndex, item)
	case "queue_resume", "queue_now":
		for i, item := range queue {
			if (q.Action == "queue_resume" || i == at) && !idx.queueFilesReady(item.q, a.Binding) {
				return fail("attachment_unavailable")
			}
		}
		if q.Action == "queue_resume" {
			paused = false
			at = 0
		}
		if job == nil {
			if len(queue) == 0 || !workspaceProjectRoot(r) || !workspaceBindingMatches(r.native(), r.Project) {
				return fail("target_unverified")
			}
			if len(srv.board.active) >= workspaceActiveLimit {
				return fail("workspace_busy")
			}
			selected := queue[at]
			start = &selected
			queue = slices.Delete(queue, at, at+1)
		}
	default:
		return fail("unsupported_action")
	}
	idx.Claims[q.Operation] = a
	r.Stamp = q.Operation
	r.Session.Queued = len(queue)
	r.Held = nil
	if paused {
		r.Held, err = holdWorkspaceQueue(idx, queue)
		if err != nil {
			return fail(safeCode(err.Error()))
		}
		queue = nil
	} else {
		for _, item := range queue {
			claim := idx.Claims[item.q.Operation]
			claim.Epoch = srv.runtime.Epoch
			idx.Claims[item.q.Operation] = claim
		}
	}
	if start != nil {
		id := start.q.Operation
		claim := idx.Claims[id]
		if claim.State != "queued" || claim.SessionID != r.Session.ID || claim.Binding != a.Binding {
			return fail("session_changed")
		}
		claim.State, claim.Epoch = "working", srv.runtime.Epoch
		idx.Claims[id] = claim
		r.Active, r.Epoch = id, srv.runtime.Epoch
		r.Session.State, r.Session.Unread, r.Session.Updated = "working", false, time.Now().Unix()
		job = &workspaceJob{op: id, selection: start.q.selection()}
	}
	if idx.save(srv.store) != nil {
		if q.Action == "queue" && !paused {
			srv.board.markAbandoned(q.SessionID, q.Operation, true)
		}
		return q.result("unknown", "outcome_unknown")
	}
	if job != nil {
		job.queueStamp = q.Operation
		job.pending = queue
		r.nextSelection = job.nextSelection(len(queue))
	}
	if start != nil {
		run, cancel := context.WithTimeout(srv.ctx, time.Hour)
		job.cancel = cancel
		if srv.board.active == nil {
			srv.board.active = make(map[string]*workspaceJob)
		}
		srv.board.active[q.SessionID] = job
		srv.jobs.Add(1)
		go srv.runWorkspaceTurns(run, ctx.Value(workspaceAPIKey{}).(API), r.native(), *start, nil, job)
	}
	srv.board.generation.Add(1)
	return workspaceClaimReceipt(q, idx, gate.Pair, a)
}
