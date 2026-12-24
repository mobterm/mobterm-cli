package cli

import (
	"context"
	"encoding/json"
	"reflect"
)

func workspaceLogicalSession(w workspaceSession) string {
	base, err := logicalSession(w.Agent, w.NativeID)
	if err != nil {
		return ""
	}
	return sessionWithStorage(base, nativeStorageKey(w.Agent, w.Storage))
}

// Called for a single managed/native match by Agent, session and directory.
// The provider may announce its ID before a transcript file exists. Pin
// that file once, without importing the native process's actions or state.
func (r *workspaceRow) matchNative(w workspaceSession) bool {
	if !workspaceProjectRoot(r) || workspaceProviderBinding(w, r.Project) != w.Binding {
		return false
	}
	if w.Agent == "antigravity" || w.Agent == "omp" {
		// Both providers can rotate files. The managed session is bound to its
		// project and ACP ID. An external transcript adds a notification route
		// only, never new write authority or a dependency on one log inode.
		if !workspaceBindingMatches(r.native(), r.Project) {
			return false
		}
		r.Logical = workspaceLogicalSession(w)
		return true
	}
	if r.Storage == "" {
		if r.Binding != "" && !workspaceBindingMatches(r.native(), r.Project) {
			return false
		}
		r.Storage, r.Binding = w.Storage, w.Binding
	}
	if r.Storage != w.Storage || r.Binding != w.Binding {
		return false
	}
	r.Logical = workspaceLogicalSession(w)
	if r.Active == "" && r.Legacy == "" && w.Storage != "" {
		r.NativeRevision = w.Revision
		if w.Updated > r.Session.Updated {
			r.Session.Updated, r.Session.Unread = w.Updated, true
		}
	}
	return true
}

// Read only the original physical transcript. A Codex history request via
// readWorkspaceSession can attach to a live thread and replay approvals.
// Keep the managed snapshot readable if the native store was replaced.
func (r *workspaceRow) reconcileHistory(ctx context.Context, saved []workspaceMessage) []workspaceMessage {
	w := r.native()
	if w.NativeID == "" || w.Storage == "" || !workspaceProjectRoot(r) || !workspaceBindingMatches(w, r.Project) {
		return saved
	}
	var native []workspaceMessage
	var err error
	if w.Agent == "opencode" {
		native, err = readOpenCodeWorkspace(ctx, w)
	} else {
		native, err = readWorkspaceFile(ctx, w)
	}
	if err != nil || !workspaceProjectRoot(r) || !workspaceBindingMatches(w, r.Project) {
		return saved
	}
	return mergeWorkspaceTurns(saved, native)
}

// A read never rewrites managed history. On an explicit next turn, keep the
// verified continuation visible while the live stream owns the conversation.
// Do all native reads and media work outside the lock. Never evict a saved
// message just to import a continuation, or overwrite a newer commitment.
func (srv *agentSessionService) captureWorkspaceContinuation(ctx context.Context, q workspaceRequestFrame, r *workspaceRow) error {
	if r.NativeRevision == "" || r.Legacy != "" || r.Session.Source != "managed" || r.Active != q.Operation {
		return nil
	}
	w := r.native()
	saved, err := loadWorkspaceHistory(srv.store, w.ID)
	if err != nil {
		return err
	}
	merged := r.reconcileHistory(ctx, saved)
	if len(merged) <= len(saved) || len(merged) > workspaceHistoryCount {
		return nil
	}
	w.Revision = r.NativeRevision
	if checkWorkspaceHistory(ctx, w) != nil {
		return nil
	}
	for i, m := range merged {
		merged[i] = freezeWorkspaceMessage(srv.store, w, m)
	}
	return srv.commitWorkspaceContinuation(ctx, q, w, saved, merged)
}

func (srv *agentSessionService) commitWorkspaceContinuation(ctx context.Context, q workspaceRequestFrame, w workspaceSession, saved, merged []workspaceMessage) error {
	if raw, e := json.Marshal(merged); e != nil || len(raw) > workspaceHistoryLimit {
		return nil
	}
	unlock, err := srv.store.lock(ctx)
	if err != nil {
		return errWorkspaceStore
	}
	defer unlock()
	if !srv.workspaceAllowed(ctx, q) {
		return errProviderChanged
	}
	idx, err := srv.loadWorkspace(q)
	if err != nil {
		return err
	}
	claim := idx.Claims[q.Operation]
	gate := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if claim.State != "working" || claim.Epoch != srv.runtime.Epoch || claim.SessionID != w.ID || claim.Binding != accessBinding(gate.Pair) {
		return errProviderChanged
	}
	cur := idx.Rows[w.ID]
	if cur == nil || cur.Active != q.Operation || cur.Epoch != srv.runtime.Epoch || cur.NativeRevision != w.Revision ||
		cur.Binding != w.Binding || !workspaceProjectRoot(cur) || !workspaceBindingMatches(w, cur.Project) {
		return errProviderChanged
	}
	current, err := loadWorkspaceHistory(srv.store, w.ID)
	if err != nil || !reflect.DeepEqual(current, saved) {
		return errProviderChanged
	}
	return saveWorkspaceHistory(srv.store, w.ID, merged)
}

type workspaceExchange struct{ prompt, answer string }

func workspaceExchangeKey(turn []workspaceMessage) workspaceExchange {
	var key workspaceExchange
	for _, m := range turn {
		for _, b := range m.Blocks {
			switch {
			case m.Role == "user" && b.Kind == "text" && key.prompt == "":
				key.prompt = b.Text
			case m.Role == "assistant" && b.Kind == "markdown" && b.Text != "":
				key.answer = b.Text
			}
		}
	}
	return key
}

// Start at user messages. A retained history window can begin with the
// previous turn's partial result. It cannot establish a new turn.
func workspaceTurnStarts(messages []workspaceMessage) []int {
	var starts []int
	for i, m := range messages {
		if m.Role == "user" {
			starts = append(starts, i)
		}
	}
	return append(starts, len(messages))
}

// The streaming adapters use operation-scoped IDs, whereas their native
// transcripts often use independent message IDs. Align turns by shared IDs
// first, then by the exact prompt AND final answer in chronological order.
// Keep each aligned turn in its original managed representation, including
// rich tool state, media handles and stable IDs. Fill only gaps between two
// consecutive anchors or the suffix following the last managed turn.
func mergeWorkspaceTurns(saved, native []workspaceMessage) []workspaceMessage {
	if len(native) == 0 {
		return saved
	}
	managedStarts, nativeStarts := workspaceTurnStarts(saved), workspaceTurnStarts(native)
	// Prefer stable identifiers even when the same exchange was repeated.
	// A truncated transcript may start at any later managed turn.
	byID := make(map[string]int, len(native))
	for _, m := range native {
		if _, exists := byID[m.ID]; exists {
			return saved
		}
		byID[m.ID] = -1
	}
	if len(saved) == 0 {
		return native
	}
	byText := make(map[workspaceExchange][]int)
	for i := 0; i < len(managedStarts)-1; i++ {
		turn := saved[managedStarts[i]:managedStarts[i+1]]
		exact := false
		for _, m := range turn {
			if _, ok := byID[m.ID]; ok {
				exact = true
				byID[m.ID] = i
			}
		}
		if !exact {
			if key := workspaceExchangeKey(turn); key.prompt != "" && key.answer != "" {
				byText[key] = append(byText[key], i)
			}
		}
	}
	lastManaged, lastNative, copied := -1, -1, 0
	var result []workspaceMessage
	for i := 0; i < len(nativeStarts)-1; i++ {
		turn := native[nativeStarts[i]:nativeStarts[i+1]]
		match := -1
		for _, m := range turn {
			if j := byID[m.ID]; j >= 0 {
				if match != -1 && match != j || j <= lastManaged {
					return saved
				}
				match = j
			}
		}
		if match == -1 {
			key := workspaceExchangeKey(turn)
			choices := byText[key]
			for len(choices) > 0 && choices[0] <= lastManaged {
				choices = choices[1:]
			}
			if len(choices) == 0 {
				continue
			}
			byText[key] = choices[1:]
			match = choices[0]
		}
		if lastNative >= 0 && match == lastManaged+1 && i > lastNative+1 {
			result = append(result, saved[copied:managedStarts[match]]...)
			result = append(result, native[nativeStarts[lastNative+1]:nativeStarts[i]]...)
			copied = managedStarts[match]
		}
		lastManaged, lastNative = match, i
	}
	if len(result) == 0 {
		result = saved[:len(saved):len(saved)]
	} else {
		result = append(result, saved[copied:]...)
	}
	if lastNative >= 0 && lastManaged == len(managedStarts)-2 {
		result = append(result, native[nativeStarts[lastNative+1]:]...)
	}
	return result
}
