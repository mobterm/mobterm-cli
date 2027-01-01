package cli

import (
	"context"
	"slices"
)

// Private, host-verified mapping from the initiating user message to its
// provider turn. Neither native identifiers nor Git objects cross the wire.
type workspaceHistoryTurn struct {
	Message    string `json:"message"`
	Turn       string `json:"turn"`
	Checkpoint string `json:"checkpoint,omitempty"`
}

func isWorkspaceHistoryAction(action string) bool {
	switch action {
	case "native_fork", "edit_retry", "rewind", "rewind_files":
		return true
	}
	return false
}

func (r *workspaceRow) historyActions(w workspaceSession) []string {
	if r.Closed || r.Active != "" || r.Legacy != "" || len(r.History) == 0 ||
		!slices.Contains([]string{"idle", "failed", "stopped"}, w.State) || w.Queued != 0 || len(r.Held) > 0 ||
		w.Source != "managed" || w.Agent != "codex" || r.NativeID == "" || r.Binding == "" {
		return nil
	}
	actions := []string{"native_fork", "edit_retry", "rewind"}
	if slices.ContainsFunc(r.History, func(t workspaceHistoryTurn) bool { return validHistoryCheckpoint(t.Checkpoint) }) {
		actions = append(actions, "rewind_files")
	}
	return actions
}

func (r *workspaceRow) historyTurn(id string) (workspaceHistoryTurn, bool) {
	for _, t := range r.History {
		if t.Message == id && codexRolloutUUID.MatchString(t.Turn) {
			return t, true
		}
	}
	return workspaceHistoryTurn{}, false
}

func (r *workspaceRow) permitsHistoryAction(q workspaceRequestFrame) bool {
	t, ok := r.historyTurn(q.Through)
	return ok && slices.Contains(r.historyActions(r.Session), q.Action) && (q.Action != "rewind_files" || validHistoryCheckpoint(t.Checkpoint))
}

func (r *workspaceRow) decorateHistory(history []workspaceMessage) {
	// Message capabilities are stable while the session is busy. Intersect
	// them with session actions at use time, so every new turn need not
	// retransmit the prior 64 prompts or evict a reader's historical pages.
	if len(r.History) == 0 {
		return
	}
	available := []string{"native_fork", "edit_retry", "rewind"}
	withFiles := append(slices.Clone(available), "rewind_files")
	for i, m := range history {
		if m.Role != "user" {
			continue
		}
		t, ok := r.historyTurn(m.ID)
		if !ok || len(workspaceFragments(m)) != 1 {
			continue
		}
		actions := available
		if validHistoryCheckpoint(t.Checkpoint) {
			actions = withFiles
		}
		history[i].HistoryActions = actions
	}
}

func (r *workspaceRow) rememberHistoryTurn(q workspaceRequestFrame, result workspaceProviderResult, state string) {
	w := result.Session
	if (state != "completed" && state != "failed") || w.Agent != "codex" || w.Source != "managed" ||
		!codexRolloutUUID.MatchString(result.historyTurn) || q.RequestID != "" || !runtimeBusinessUUID(q.Operation) {
		return
	}
	for _, status := range []string{"completed", "failed", "interrupted"} {
		if w.Revision == codexTurnRevision(w.Binding, result.historyTurn, status) {
			r.History = append(r.History, workspaceHistoryTurn{Message: q.Operation, Turn: result.historyTurn, Checkpoint: result.checkpoint})
			if n := len(r.History); n > 64 {
				r.History = r.History[n-64:]
			}
			return
		}
	}
}

func codexSupportsHistory(version string) bool {
	// Older servers can silently ignore the boundary on thread/fork.
	return (agentCompatibility{minimum: stableVersion{0, 180, 0}}).evaluate(version) == ""
}

// Look up the exact predecessor by native ID. A missing cursor, a busy
// thread or a truncated scan is never interpreted as the beginning of a chat.
func (c *workspaceCodex) historyHead(ctx context.Context, thread, anchor string, inclusive bool) (string, error) {
	cursor := ""
	found := false
	for range 8 {
		params := map[string]any{"threadId": thread, "limit": 32, "itemsView": "notLoaded", "sortDirection": "desc"}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var page struct {
			Data       []workspaceTurn
			NextCursor string
		}
		if c.call(ctx, "thread/turns/list", params, &page) != nil {
			return "", errProviderChanged
		}
		for _, t := range page.Data {
			if !codexRolloutUUID.MatchString(t.ID) || !slices.Contains([]string{"completed", "failed", "interrupted"}, t.Status) {
				return "", errProviderChanged
			}
			if found || (inclusive && t.ID == anchor) {
				return t.ID, nil
			}
			found = t.ID == anchor
		}
		if page.NextCursor == "" {
			if found {
				return "", nil
			}
			break
		}
		if page.NextCursor == cursor {
			break
		}
		cursor = page.NextCursor
	}
	return "", errProviderChanged
}

func (c *workspaceCodex) hasHistoryHead(ctx context.Context, thread, expected string) bool {
	var page struct {
		Data       []workspaceTurn
		NextCursor string
	}
	if c.call(ctx, "thread/turns/list", map[string]any{"threadId": thread, "limit": 1, "sortDirection": "desc", "itemsView": "notLoaded"}, &page) != nil || page.Data == nil {
		return false
	}
	if expected == "" {
		return len(page.Data) == 0 && page.NextCursor == ""
	}
	return len(page.Data) == 1 && page.Data[0].ID == expected && slices.Contains([]string{"completed", "failed", "interrupted"}, page.Data[0].Status)
}

// Verify both the original revision and the child claim just before crossing
// each native boundary. A new operation may have started while Codex loaded.
func (srv *agentSessionService) historySource(ctx context.Context, q workspaceRequestFrame, child workspaceSession) (*workspaceRow, error) {
	if err := workspaceBeforeNative(ctx); err != nil {
		return nil, err
	}
	idx, err := srv.loadWorkspace(q)
	if err != nil {
		return nil, err
	}
	g := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	source, target := idx.Rows[q.SessionID], idx.Rows[child.ID]
	claim := idx.Claims[q.Operation]
	if source == nil || target == nil || source.public(g.Pair).Revision != q.Revision ||
		!source.permitsHistoryAction(q) || !workspaceProjectRoot(source) || !workspaceBindingMatches(source.native(), source.Project) ||
		target.Session.Parent != q.SessionID || target.Project != source.Project || target.Active != q.Operation || target.Epoch != srv.runtime.Epoch ||
		claim.Binding != accessBinding(g.Pair) || claim.SessionID != child.ID || claim.State != "working" || claim.Epoch != srv.runtime.Epoch {
		return nil, errProviderChanged
	}
	return source, nil
}

// A rewind is an independent persisted fork before the selected turn. Never
// issue thread/rollback on the original, even if fork is unavailable.
func (srv *agentSessionService) forkHistory(ctx context.Context, w workspaceSession, q workspaceRequestFrame) (workspaceSession, []workspaceMessage, string, error) {
	source, err := srv.historySource(ctx, q, w)
	if err != nil {
		return w, nil, "", err
	}
	anchor, _ := source.historyTurn(q.Through)
	c, err := startWorkspaceCodex(ctx, srv.store, w.Directory)
	if err != nil {
		return w, nil, "", err
	}
	defer c.close()
	if !codexSupportsHistory(c.version) {
		return w, nil, "", errProviderAction
	}
	t, err := c.thread(ctx, source.NativeID, false)
	if err != nil || t.Cwd != source.Session.Directory || t.Status.Type == "active" || source.Storage != "" && t.Path != source.Storage || !c.current(ctx) {
		return w, nil, "", errProviderChanged
	}
	inclusive := q.Action == "native_fork"
	head, err := c.historyHead(ctx, t.ID, anchor.Turn, inclusive)
	if err != nil {
		return w, nil, "", err
	}
	dir := w.Directory
	if q.Action == "rewind_files" {
		if _, err = srv.historySource(ctx, q, w); err != nil {
			return w, nil, "", err
		}
		dir, err = restoreHistoryCheckpoint(ctx, w.Directory, source.Project, q.Operation, anchor.Checkpoint)
		if err != nil {
			return w, nil, "", err
		}
	}
	project := conversationWorkspace(dir)
	if project == "" {
		return w, nil, "", errProviderTarget
	}
	if _, err = srv.historySource(ctx, q, w); err != nil {
		return w, nil, "", err
	}
	args := map[string]any{"threadId": t.ID, "cwd": dir, "deferGoalContinuation": true, "excludeTurns": true}
	if inclusive {
		args["lastTurnId"] = anchor.Turn
	} else {
		args["beforeTurnId"] = anchor.Turn
	}
	var res struct {
		Thread struct {
			workspaceThread
			ForkedFromID string
		}
		Cwd string
	}
	if err = c.call(ctx, "thread/fork", args, &res); err != nil {
		return w, nil, "", errProviderUnknown
	}
	child := res.Thread
	if !child.root() || child.ID == t.ID || child.ForkedFromID != t.ID || child.Cwd != dir || res.Cwd != dir || child.Status.Type != "idle" ||
		child.Path == "" || child.Path == t.Path || !c.current(ctx) || project != conversationWorkspace(dir) || !c.hasHistoryHead(ctx, child.ID, head) {
		return w, nil, "", errProviderUnknown
	}
	w.NativeID, w.Storage, w.Directory = child.ID, child.Path, dir
	w.Binding = workspaceProviderBinding(w, project)
	if w.Binding == "" {
		return workspaceSession{}, nil, "", errProviderUnknown
	}
	w.Model, w.State = child.Model, "idle"
	w.Revision = digest(w.Binding + "/" + head)
	messages, _, err := c.history(ctx, w, nil)
	if err != nil || !c.hasHistoryHead(ctx, child.ID, head) || !workspaceBindingMatches(w, project) {
		return workspaceSession{}, nil, "", errProviderUnknown
	}
	for i, m := range messages {
		messages[i] = freezeWorkspaceMessage(srv.store, w, m)
	}
	return w, messages, head, nil
}

func (srv *agentSessionService) runWorkspaceHistory(ctx context.Context, api API, w workspaceSession, input workspaceQueued, job *workspaceJob) (workspaceProviderResult, error) {
	q := input.q
	out := workspaceProviderResult{Session: w}
	ctx = withWorkspaceAPI(context.WithValue(ctx, sessionServiceKey{}, srv), api)
	if q.Action == "edit_retry" {
		ctx = context.WithValue(ctx, workspaceReplyAgent{}, "codex")
	}
	child, messages, head, err := srv.forkHistory(ctx, w, q)
	if err != nil {
		return out, err
	}
	if saveWorkspaceHistory(srv.store, w.ID, messages) != nil {
		return out, errProviderUnknown
	}
	out.Session = child
	if q.Action != "edit_retry" {
		out.State = "completed"
		return out, nil
	}
	if _, err = srv.historySource(ctx, q, w); err != nil {
		return out, err
	}
	srv.bindWorkspaceTurn(ctx, input, w.ID, child)
	idx, err := srv.loadWorkspace(q)
	r := idx.Rows[w.ID]
	if err != nil || r == nil || r.NativeID != child.NativeID || r.Binding != child.Binding {
		return out, errProviderTarget
	}
	input.q.Action, input.q.SessionID, input.q.Through = "reply", child.ID, ""
	input.q.expectedHistoryHead = &head
	return srv.doWorkspaceTurn(ctx, api, child, input, nil, job)
}
