package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

func (srv *agentSessionService) inspectWorkspace(ctx context.Context, q workspaceRequestFrame) workspaceReceipt {
	p := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate).Pair
	out := q.result("completed", "")
	failure := func(err error) workspaceReceipt { return q.result("failed", safeCode(err.Error())) }
	if q.Action == "models" {
		return inspectWorkspaceModels(ctx, srv.store, q)
	}
	if q.Action == "providers" {
		out.Providers = make([]workspaceProvider, len(agentAdapters))
		probe, cancel := context.WithTimeout(ctx, 7*time.Second)
		defer cancel()
		var wg sync.WaitGroup
		for i, spec := range agentAdapters {
			wg.Go(func() {
				result := probeAgent(probe, spec.name)
				out.Providers[i] = workspaceProvider{Agent: spec.name, Version: result.actual, Available: result.installed && result.reason == ""}
			})
		}
		wg.Wait()
		return out
	}
	if q.Action == "list" || q.Action == "resolve" || q.Action == "activity_index" {
		// The activity index follows a directory digest. Avoid another native
		// scan on each page and report any intervening change in its digest.
		if q.Cursor == "" && q.Action != "activity_index" {
			if err := srv.refreshWorkspace(ctx, q); err != nil {
				return failure(err)
			}
		}
		idx, e := srv.loadWorkspace(q)
		if e != nil {
			return failure(e)
		}
		if q.Action == "activity_index" {
			return q.activityIndex(idx, p)
		}
		if q.Action == "resolve" {
			for _, r := range idx.Rows {
				w := r.public(p)
				if w.Agent != q.Agent || w.NotificationSession != q.NotificationSession && (r.Logical == "" || audienceSession(p, r.Logical) != q.NotificationSession) {
					continue
				}
				if out.Session != nil {
					return q.result("failed", "session_ambiguous")
				}
				// A managed row can also match the verified native hook
				// identity. Echo the exact validated Pair-scoped route.
				w.NotificationSession = q.NotificationSession
				out.Session = &w
			}
			if out.Session == nil {
				return q.result("failed", "session_unavailable")
			}
			return out
		}
		return srv.workspaceSessionPage(ctx, idx, p, q)
	}
	if q.Action == "project" && q.SessionID == "" {
		return srv.workspaceProjectResult(ctx, q, workspaceSession{})
	}
	if q.Action == "history" {
		return srv.inspectWorkspaceHistory(ctx, p, q)
	}
	idx, e := srv.loadWorkspace(q)
	if e != nil {
		return failure(e)
	}
	if q.Action == "upload_status" {
		u, ok := idx.Uploads[workspaceUploadKey(q, q.AttachmentID)]
		if !ok || u.Binding != accessBinding(p) || u.SourceSHA256 != q.SourceSHA256 || time.Now().Unix()-u.Created > 86400 {
			return q.result("failed", "upload_unavailable")
		}
		out.AttachmentID, out.Offset, out.Bytes, out.BufferedOffsets, out.SourceSHA256 = q.AttachmentID, u.Next, u.Bytes, u.BufferedOffsets, u.SourceSHA256
		return out
	}
	r := idx.Rows[q.SessionID]
	if r == nil {
		return q.result("failed", "session_unavailable")
	}
	switch q.Action {
	case "queue_list":
		return srv.inspectWorkspaceQueue(q, p, r)
	case "task_list", "task_history", "terminal_interrupt_target":
		w := r.public(p)
		if q.Revision != w.Revision || !slices.Contains(w.Actions, q.Action) {
			return q.result("failed", "session_changed")
		}
		return srv.controlWorkspaceTask(ctx, q, r)
	case "session_reference":
		return srv.inspectWorkspaceReference(ctx, p, q, r)
	case "terminal_resolve":
		return srv.resolveWorkspaceTerminal(ctx, p, q, r)
	case "terminal":
		return srv.inspectWorkspaceTerminal(ctx, p, q, r)
	case "attachment":
		return srv.readWorkspaceAttachment(q)
	default:
		if !workspaceProjectRoot(r) {
			return q.result("failed", "directory_unavailable")
		}
		return srv.workspaceProjectResult(ctx, q, r.native())
	}
}

func (srv *agentSessionService) workspaceProjectResult(ctx context.Context, q workspaceRequestFrame, w workspaceSession) workspaceReceipt {
	v, err := workspaceProject(ctx, srv.store, w, q)
	if err != nil {
		return q.result("failed", safeCode(err.Error()))
	}
	out := q.result("completed", "")
	out.Project, err = json.Marshal(v)
	if err != nil || len(out.Project) > 80<<10 {
		return q.result("unknown", "result_too_large")
	}
	return out
}

func workspaceNativeKey(w workspaceSession) string {
	return w.Agent + "\x00" + w.NativeID + "\x00" + w.Directory
}

func (srv *agentSessionService) refreshWorkspace(ctx context.Context, q workspaceRequestFrame) error {
	// Discovery never takes ownership. Merge an old managed receipt with a
	// native row only on one unambiguous account, provider and project identity.
	native, issues, err := discoverWorkspaceSessions(ctx, srv.store)
	if err != nil {
		return errors.New("discovery_unavailable")
	}
	answers := srv.directoryFollowupAnswers(ctx, q, native)
	unlock, err := srv.store.lock(ctx)
	if err != nil {
		return errWorkspaceStore
	}
	defer unlock()
	if !srv.workspaceAllowed(ctx, q) {
		return errors.New("pair_unavailable")
	}
	idx, err := srv.loadWorkspace(q)
	if err != nil {
		return err
	}
	old, err := readConversations(srv.store, q.Installation)
	if err != nil {
		return errWorkspaceStore
	}
	before := runtimeWatchHash(idx.Rows)
	previous := make(map[string]string)
	for id, turn := range old {
		if turn.Next != "" && turn.Origin == q.Origin {
			previous[turn.Next] = id
		}
	}
	for _, turn := range old {
		if turn.Origin != q.Origin || turn.Next != "" || turn.Native == "" || turn.State == "failed" || turn.State == "unknown" {
			continue
		}
		id := digest(q.Origin + "\x00" + q.Installation + "\x00legacy\x00" + turn.Start)
		r := idx.Rows[id]
		if turn.State == "closed" && r != nil {
			if r.Legacy == turn.Start && !r.Closed {
				r.Closed, r.Session.State, r.Stamp = true, "stopped", turn.Operation
			}
			continue
		}
		working := turn.State == "working" || turn.State == "closing"
		if r != nil && (r.Legacy == "" || r.Active != "" || r.Session.Revision == turn.Operation && (working || r.Session.State != "working")) {
			continue
		}
		if r == nil {
			if len(idx.Rows) >= workspaceSessionCount && !idx.trimPending(1) {
				continue
			}
			r = &workspaceRow{Project: turn.Workspace, Legacy: turn.Start}
			idx.Rows[id] = r
		}
		state := "idle"
		switch turn.State {
		case "working", "closing":
			state = "working"
		case "turn_failed":
			state = "failed"
		case "closed":
			// Closed before the first workspace scan. Preserve the last
			// answer and project for history, without exposing a live writer.
			state, r.Closed = "stopped", true
			if last, ok := old[previous[turn.Operation]]; ok && last.Start == turn.Start && last.Native == turn.Native {
				turn.Answer = last.Answer
			}
		}
		w := workspaceSession{ID: id, Agent: turn.Agent, Directory: turn.Directory, Source: "managed", NativeID: turn.Native, Binding: turn.Workspace,
			Title: filepath.Base(turn.Directory), State: state, Updated: turn.Created, Summary: cleanMessageSummary(turn.Answer), Revision: turn.Operation,
			Archived: r.Session.Archived, Pinned: r.Session.Pinned, Muted: r.Session.Muted, Unread: r.Session.Unread}
		if r.Session.ID == "" {
			r.observeActivity(w)
		} else if working {
			r.Activity.Sequence = r.activityPosition()
		} else if !r.Closed {
			r.recordResult(time.Unix(turn.Created, 0))
		}
		r.setNative(w)
	}
	managed := map[string][]*workspaceRow{}
	starting := map[string]bool{}
	for _, r := range idx.Rows {
		if r.Session.Source == "managed" && r.NativeID != "" {
			// Refresh the extra notification identity and search revision
			// only with current, unambiguous native evidence.
			r.Logical = ""
			if r.Active == "" {
				r.NativeRevision = ""
			}
			k := workspaceNativeKey(r.native())
			managed[k] = append(managed[k], r)
		} else if r.Session.Source == "managed" && r.Active != "" {
			starting[r.Session.Agent+"\x00"+r.Session.Directory] = true
		}
	}
	counts := map[string]int{}
	for _, w := range native {
		counts[workspaceNativeKey(w)]++
	}
	present := map[string]bool{}
	var additions []workspaceSession
	for _, w := range native {
		if !registeredAgent(w.Agent) || !validConversationID(w.Agent, w.NativeID) || w.Binding == "" {
			continue
		}
		k := workspaceNativeKey(w)
		if rows := managed[k]; len(rows) == 1 && counts[k] == 1 && rows[0].matchNative(w) {
			r := rows[0]
			if o, ok := answers[w.Binding]; ok && r.Active == "" && !r.Closed && w.sample != nil && o.sample == *w.sample {
				r.AnswerSample = o.sample
				if r.retireAnswered(o, "") {
					r.Stamp = newRuntimeUUID()
				}
			}
			continue
		}
		id := digest(q.Origin + "\x00" + q.Installation + "\x00external\x00" + w.Binding)
		present[id] = true
		r := idx.Rows[id]
		if r == nil {
			// A transcript can become visible just before the launching
			// process provides its native ID. Defer only new candidates
			// from this provider and project until the ID is known.
			if !starting[w.Agent+"\x00"+w.Directory] {
				w.ID = id
				additions = append(additions, w)
			}
			continue
		}
		if r.Active != "" {
			continue
		}
		r.setExternal(id, w)
	}
	for id, r := range idx.Rows {
		if r.Session.Source == "external" && !present[id] && r.Active == "" {
			incomplete := issues[r.Session.Agent].pending(r)
			// Never reuse a stale live action after the provider lost its session.
			if !incomplete && !r.customized() {
				delete(idx.Rows, id)
				continue
			}
			r.DiscoveryPending = incomplete
			r.Session.Actions, r.Session.State = nil, "unknown"
		}
	}
	// Reclaim absent rows before admitting new ones, even at capacity.
	idx.trimPending(len(additions))
	for _, w := range additions {
		if len(idx.Rows) >= workspaceSessionCount {
			break
		}
		r := &workspaceRow{Project: conversationWorkspace(w.Directory)}
		r.setExternal(w.ID, w)
		idx.Rows[w.ID] = r
	}
	for _, r := range idx.Rows {
		if r.DiscoveryPending && r.Storage != "" {
			// A repair can change only the file, leaving its parent
			// directory's mtime unchanged.
			native = append(native, workspaceSession{Storage: r.Storage})
		}
	}
	srv.board.observeNativeFiles(native)
	if runtimeWatchHash(idx.Rows) != before {
		if err := idx.save(srv.store); err != nil {
			return err
		}
		srv.board.indexChanged(idx)
	}
	return nil
}

func (r *workspaceRow) setExternal(id string, w workspaceSession) {
	r.DiscoveryPending = false
	w.Pinned, w.Muted, w.Archived = r.Session.Pinned, r.Session.Muted, r.Session.Archived
	w.Unread = r.Session.Unread || r.Session.Updated > 0 && w.Updated > r.Session.Updated
	w.ID, w.Source = id, "external"
	r.observeActivity(w)
	r.Logical = workspaceLogicalSession(w)
	r.setNative(w)
}

func (srv *agentSessionService) workspaceSessionPage(ctx context.Context, idx workspaceIndex, p Pair, q workspaceRequestFrame) workspaceReceipt {
	rows := make([]workspaceSession, 0, len(idx.Rows))
	running, attention := 0, 0
	for _, r := range idx.Rows {
		row := r.public(p)
		if !row.Archived && row.State == "working" {
			running++
		}
		if !row.Archived && (row.State == "waiting" || row.HasFollowups) {
			attention++
		}
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b workspaceSession) int {
		if a.Pinned != b.Pinned {
			if a.Pinned {
				return -1
			}
			return 1
		}
		left, right := max(a.Updated, a.LastActivityAt), max(b.Updated, b.LastActivityAt)
		if left > right {
			return -1
		}
		if left < right {
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	out := q.result("completed", "")
	if q.Query == "" {
		out.RunningCount = &running
		out.AttentionCount = &attention
		if q.DirectoryWindow != 0 {
			var complete bool
			out, complete = srv.board.directories.update(p, q, rows, out)
			if complete {
				return out
			}
		} else {
			out.DirectoryDigest = runtimeWatchHash(rows)
		}
	}
	if q.Cursor != "" {
		at := slices.IndexFunc(rows, func(w workspaceSession) bool { return w.ID == q.Cursor })
		if at < 0 {
			return q.result("failed", "cursor_expired")
		}
		rows = rows[at+1:]
	}
	limit := q.Limit
	if limit == 0 {
		limit = 50
	}
	if q.DirectoryWindow != 0 {
		limit = min(limit, q.DirectoryWindow)
	}
	size := 1024
	query := strings.ToLower(strings.TrimSpace(q.Query))
	for _, v := range rows {
		if ctx.Err() != nil {
			return q.result("failed", "search_unavailable")
		}
		if query != "" && !srv.workspaceSearch(ctx, idx.Rows[v.ID], v, query) {
			continue
		}
		b, _ := json.Marshal(v)
		if len(out.Sessions) == limit || size+len(b) > workspaceFrameLimit-2048 {
			if len(out.Sessions) == 0 {
				return q.result("failed", "result_too_large")
			}
			out.Next = out.Sessions[len(out.Sessions)-1].ID
			break
		}
		out.Sessions = append(out.Sessions, v)
		size += len(b) + 1
	}
	if q.DirectoryWindow != 0 {
		out.DirectoryWindow = new(len(out.Sessions))
	}
	return out
}

// Serialize readers for this session through publication of the watermark.
// The worker never waits on a slow provider read. If it advanced while the
// read was in progress, discard both halves and start with the new index.
func (srv *agentSessionService) inspectWorkspaceHistory(ctx context.Context, p Pair, q workspaceRequestFrame) workspaceReceipt {
	timeline, release := srv.board.timelines.acquire(ctx, q.SessionID)
	if timeline == nil {
		return q.result("failed", "session_busy")
	}
	defer release()
	for range 3 {
		idx, err := srv.loadWorkspace(q)
		if err != nil {
			return q.result("failed", safeCode(err.Error()))
		}
		r := idx.Rows[q.SessionID]
		if r == nil {
			return q.result("failed", "session_unavailable")
		}
		// Capture exactly the file or database version used by this read.
		// A subsequent list must not rediscover the displayed messages as new.
		observeActivity := !r.Closed && r.Active == "" && r.Legacy == ""
		managedClaude := r.Session.Source == "managed" && r.Session.Agent == "claude" && r.Active == ""
		if observeActivity || managedClaude {
			r.Session.sample = &workspaceActivitySample{}
		}
		var observation codexObservation
		history, requests, err := srv.workspaceHistory(ctx, r, &observation)
		if errors.Is(err, errWorkspaceAdvanced) {
			continue
		}
		if err != nil {
			return q.result("failed", safeCode(err.Error()))
		}
		preview := latestWorkspacePreview(r.Session.Agent, history)
		clipped := managedClaude && r.Session.sample.Size > workspaceHistoryTailBytes
		if clipped {
			// A clipped history cannot rule out an earlier project switch.
			preview = workspacePreview{}
		}
		if !observeActivity {
			r.Session.sample = nil
		}
		if observation.row.Binding != "" {
			observation.row.setPreview(preview)
		}
		r, err = srv.currentHistoryRow(ctx, p, q, r, observation, preview)
		if errors.Is(err, errWorkspaceAdvanced) {
			continue
		}
		if err != nil {
			return q.result("failed", safeCode(err.Error()))
		}
		public := r.public(p)
		if len(history) > 0 || clipped {
			preview.at = min(preview.at, max(public.Updated, public.LastActivityAt))
			public.setPreview(preview)
		}
		if r.DiscoveryPending {
			requests = nil
		} else if !r.Closed && r.Active == "" && r.Session.Source == "external" && nativeCompletionAgent(r.Session.Agent) {
			if held := workspacePendingPrompt(srv.store, p, r.native()); held != nil {
				requests = append(requests, held.request)
			}
		}
		public.includeRequests(requests)
		if !r.Closed && !r.DiscoveryPending {
			for _, followup := range r.Followups {
				if followup.Reservation != "" {
					continue
				}
				req := followup.Request
				req.followupCall = followup.Call
				requests = append(requests, req)
			}
		}
		out := timeline.page(srv.store, q, public, history, requests)
		if out.State == "completed" && q.Cursor == "" && q.RequestCursor == "" {
			srv.board.timelines.observeHistory(timeline, r)
		}
		return out
	}
	return q.result("failed", "session_changed")
}

// A frontmost chat can receive native changes without a directory refresh.
// Publish the state and actions from the same daemon as its messages. A
// concurrent list refresh, local mutation or new owner invalidates this read.
func (srv *agentSessionService) currentHistoryRow(ctx context.Context, p Pair, q workspaceRequestFrame, prior *workspaceRow, o codexObservation, preview workspacePreview) (*workspaceRow, error) {
	fresh := o.row
	observed := prior.Session.Agent == "codex" && prior.Session.Source == "external" && !prior.Closed && prior.Active == "" &&
		fresh.Binding != "" && fresh.Binding == prior.Binding && fresh.NativeID == prior.NativeID && fresh.Storage == prior.Storage && fresh.Directory == prior.Session.Directory
	update := observed && (fresh.Revision != prior.Session.Revision || fresh.Updated > prior.Session.Updated || fresh.State != prior.Session.State || !slices.Equal(fresh.Actions, prior.Session.Actions))
	candidate := *prior
	if observed {
		candidate.observeActivity(fresh)
	} else if sample := prior.Session.sample; sample != nil && sample.Stamp > 0 {
		candidate.observeActivity(workspaceSession{sample: sample})
		// Persist the same projection as the managed history alongside its
		// exact sample. A same-second list may see no further movement.
		if prior.Session.Source == "managed" && *sample == candidate.Activity.workspaceActivitySample {
			candidate.Session.setPreview(preview)
			update = candidate.Session.preview() != prior.Session.preview()
		}
	}
	if sample := prior.Session.sample; prior.Active == "" && !prior.Closed && len(prior.Followups) != 0 &&
		sample != nil && sample.Stamp > 0 && *sample != prior.AnswerSample && workspaceProjectRoot(prior) {
		if evidence, err := readFollowupAnswers(ctx, prior.native(), prior.Followups); err == nil && evidence.sample == *sample {
			candidate.AnswerSample = evidence.sample
			if candidate.retireAnswered(evidence, "") {
				candidate.Stamp = newRuntimeUUID()
			}
			update = true
		}
	}
	update = update || candidate.Activity != prior.Activity
	if update || observed && len(o.questions) > 0 {
		unlock, err := srv.store.lock(ctx)
		if err != nil {
			return nil, errWorkspaceStore
		}
		defer unlock()
		if !srv.workspaceAllowed(ctx, q) {
			return nil, errors.New("pair_unavailable")
		}
	}
	latest, err := srv.loadWorkspace(q)
	if err != nil {
		return nil, err
	}
	current := latest.Rows[q.SessionID]
	if current == nil || current.Active != prior.Active || current.public(p).Revision != prior.public(p).Revision || current.Closed != prior.Closed || current.Binding != prior.Binding ||
		current.Activity != prior.Activity || current.Session.Updated != prior.Session.Updated || current.Session.State != prior.Session.State || !slices.Equal(current.Session.Actions, prior.Session.Actions) {
		return nil, errWorkspaceAdvanced
	}
	if update {
		if candidate.AnswerSample != prior.AnswerSample {
			current.AnswerSample = candidate.AnswerSample
			current.Followups, current.Stamp = candidate.Followups, candidate.Stamp
		}
		if observed {
			current.setExternal(q.SessionID, fresh)
		} else {
			current.Activity = candidate.Activity
			if candidate.Session.preview() != prior.Session.preview() {
				current.Session.setPreview(candidate.Session.preview())
			}
		}
		if err := latest.save(srv.store); err != nil {
			return nil, err
		}
		srv.board.indexChanged(latest)
	}
	if observed && len(o.questions) > 0 {
		o.source.Installation = q.Installation
		// A receipt failure must not hide a successfully loaded transcript.
		_ = o.withdrawAnswered(srv.store)
	}
	return current, nil
}

var errWorkspaceAdvanced = errors.New("session_changed")

// A new turn can install its continuation on disk before emitting its first
// user message. A read spanning that transition must also reload the prefix.
func (b *workspaceController) historyStart(r *workspaceRow) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	job := b.active[r.Session.ID]
	if job == nil {
		if r.Active != "" {
			return false, errWorkspaceAdvanced
		}
		return false, nil
	}
	if job.op != r.Active {
		return false, errWorkspaceAdvanced
	}
	return len(job.messages) > 0, nil
}

func (b *workspaceController) withLiveHistory(r *workspaceRow, started bool, history []workspaceMessage) ([]workspaceMessage, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	job := b.active[r.Session.ID]
	if job == nil {
		if r.Active != "" {
			return nil, errWorkspaceAdvanced
		}
		return history, nil
	}
	if job.op != r.Active || started != (len(job.messages) > 0) {
		return nil, errWorkspaceAdvanced
	}
	for _, m := range job.messages {
		history = upsertWorkspaceMessage(history, m)
	}
	return history, nil
}

func (srv *agentSessionService) workspaceHistory(ctx context.Context, r *workspaceRow, observation *codexObservation) ([]workspaceMessage, []workspaceRequest, error) {
	started, err := srv.board.historyStart(r)
	if err != nil {
		return nil, nil, err
	}
	w := r.native()
	var history []workspaceMessage
	var requests []workspaceRequest
	// The external worker installs the prefix before its first emission.
	// Until then the saved copy can be absent or belong to an earlier reply.
	if w.Source == "external" && !started || r.Legacy != "" && r.Active == "" {
		messages, items, e := readWorkspaceSession(ctx, observation, w)
		if e == nil {
			history, requests = messages, items
		}
		if e != nil && w.Source == "external" {
			return nil, nil, e
		}
		if r.Legacy != "" && len(history) == 0 {
			log, err := readConversations(srv.store, srv.runtime.Installation)
			if err != nil {
				return nil, nil, err
			}
			// Seconds are not unique. Follow the original mutation chain so
			// fast replies do not swap positions on successive history reads.
			previous := make(map[string]string)
			for id, turn := range log {
				if turn.Start == r.Legacy && turn.Origin == srv.runtime.APIURL {
					previous[turn.Next] = id
				}
			}
			for id := previous[""]; id != "" && len(previous) > 0; id = previous[id] {
				turn := log[id]
				delete(previous, turn.Next)
				if turn.Answer != "" {
					history = append(history, workspaceMessage{ID: turn.Operation, TurnID: turn.Operation, Role: "assistant", Created: turn.Created, Blocks: []workspaceBlock{{Kind: "markdown", Text: turn.Answer}}})
				}
			}
			slices.Reverse(history)
		}
	} else {
		var err error
		history, err = loadWorkspaceHistory(srv.store, w.ID)
		if err != nil {
			return nil, nil, err
		}
		if w.Source == "managed" && r.Active == "" {
			history = r.reconcileHistory(ctx, history)
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
		}
	}
	history, err = srv.board.withLiveHistory(r, started, history)
	if err != nil {
		return nil, nil, err
	}
	if live := liveWorkspaceRequests(w); len(live) > 0 {
		requests = live
	}
	if r.Closed {
		requests = nil
	}
	r.decorateHistory(history)
	return history, requests, nil
}

// Keep long replies available across pages, including heavily escaped JSON
// and multi-byte code points. A fragment has its own stable cursor.
func workspaceFragments(m workspaceMessage) []workspaceMessage {
	const maxBody = workspaceInlineBody
	var result []workspaceMessage
	part := m
	part.Blocks = nil
	size, metadata := 0, 0
	flush := func() {
		if len(part.Blocks) == 0 {
			return
		}
		if len(result) > 0 {
			part.ID = digest(fmt.Sprintf("%s/%d", m.ID, len(result)))
		}
		result = append(result, part)
		part.Blocks = nil
		size, metadata = 0, 0
	}
	for _, b := range m.Blocks {
		// Long paths can grow sixfold under JSON escaping. Bound aggregate
		// file and command metadata separately from the 8 KiB text budget.
		extra := len(b.File) + len(b.MoveTo) + len(b.Cwd) + len(b.Server)
		if b.Name == codexAsyncTool && b.Kind == "text" && len(b.Text) > maxBody {
			// A fragment alone is not a complete question and answer.
			b.Name = ""
		}
		if b.Kind == "tool" {
			n := min(maxBody, len(b.ToolInput)+len(b.Text))
			if b.ToolDataID != "" || b.ToolDataUnavailable || len(b.Subagents) > 0 {
				n = maxBody
			}
			if size+n > maxBody || metadata+extra > 4096 || len(part.Blocks) >= 12 {
				flush()
			}
			part.Blocks = append(part.Blocks, b)
			size += n
			metadata += extra
			continue
		}
		for {
			n := min(len(b.Text), maxBody)
			for n < len(b.Text) && n > 0 && !utf8.RuneStart(b.Text[n]) {
				n--
			}
			if size+n > maxBody || metadata+extra > 4096 || len(part.Blocks) >= 12 {
				flush()
			}
			block := b
			block.Text = b.Text[:n]
			part.Blocks = append(part.Blocks, block)
			size += n
			metadata += extra
			if n >= len(b.Text) {
				break
			}
			b.Text = b.Text[n:]
			b.Continuation = true
			flush()
		}
	}
	flush()
	if len(result) > 1 {
		for i := range result {
			result[i].SourceID, result[i].Part, result[i].Parts = m.ID, i+1, len(result)
		}
	}
	return result
}

// Bind each continuation to the exact ordered set, including the content
// the user will review. A resolved or replaced request invalidates the page.
func workspaceRequestPage(q workspaceRequestFrame, out *workspaceReceipt, requests []workspaceRequest) error {
	if len(requests) == 0 && q.RequestCursor == "" {
		return nil
	}
	snapshot := runtimeWatchHash(requests)
	cursor := func(i int) string {
		return digest(fmt.Sprintf("%s/%s/%s/%d", q.Pair, q.SessionID, snapshot, i))
	}
	start, budget := 0, 40<<10
	if q.RequestCursor != "" {
		for start < len(requests) && cursor(start) != q.RequestCursor {
			start++
		}
		if start == len(requests) {
			return errors.New("cursor_expired")
		}
		budget = workspaceFrameLimit - 512
	}
	for i := start; i < len(requests); i++ {
		dst := &out.Requests
		if requests[i].followupCall != "" {
			dst = &out.Followups
		}
		*dst = append(*dst, requests[i])
		if b, err := json.Marshal(out); err != nil || len(b) > budget {
			*dst = (*dst)[:len(*dst)-1]
			if start == i && q.RequestCursor != "" {
				return errors.New("request_too_large")
			}
			out.NextRequestCursor = cursor(i)
			break
		}
	}
	return nil
}
