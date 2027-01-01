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
		if r.Active == "" {
			r.observeActivity(w)
		}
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
		before := r.activityPosition()
		sample := r.Activity.workspaceActivitySample
		r.observeActivity(w)
		r.NativeRevision = w.Revision
		if w.Updated > r.Session.Updated || w.Updated == r.Session.Updated && r.activityPosition() > before {
			r.Session.Updated, r.Session.Unread = w.Updated, true
			// A history read can publish the reconciled preview and precise
			// sample before discovery updates the whole-second display clock.
			// Don't replace it with a shorter tail or an older scan.
			if w.sample == nil || *w.sample != sample && *w.sample == r.Activity.workspaceActivitySample {
				preview := w.preview()
				if w.Agent == "claude" {
					preview = w.projectPreview
				}
				r.Session.setPreview(preview)
			}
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

// The native window can begin halfway through a conversation. Find the
// longest managed suffix present in order, allowing intervening desktop
// turns. Only trust a pair if the earliest and latest placements agree in
// both histories. Otherwise an identical exchange could be an older turn
// in the clipped prefix, or a newer desktop repeat.
func alignWorkspaceText(managed, native []workspaceExchange, matches []int, offset int) {
	start := len(managed)
	for i := len(native) - 1; i >= 0 && start > 0; i-- {
		key := native[i]
		if key.prompt != "" && key.answer != "" && key == managed[start-1] {
			start--
			matches[start] = i + offset
		}
	}
	// The backwards pass already proved an embedding in each direction,
	// so neither forward scan can run past the end of its window.
	m, n := 0, 0
	for i := start; i < len(managed); i++ {
		for managed[m] != managed[i] {
			m++
		}
		for native[n] != managed[i] {
			n++
		}
		if m != i || n+offset != matches[i] {
			matches[i] = -1
		}
		m++
		n++
	}
}

// ID matches must agree before any weaker text evidence is considered.
// Partition the histories at those anchors so a repeated prompt cannot
// move across a known native turn.
func mergeWorkspaceTurns(saved, native []workspaceMessage) []workspaceMessage {
	if len(native) == 0 {
		return saved
	}
	managedStarts, nativeStarts := workspaceTurnStarts(saved), workspaceTurnStarts(native)
	byID := make(map[string]int, len(native))
	for _, m := range native {
		if _, exists := byID[m.ID]; exists || m.ID == "" {
			return saved
		}
		byID[m.ID] = -1
	}
	if len(saved) == 0 {
		return native
	}
	managedKeys := make([]workspaceExchange, len(managedStarts)-1)
	nativeKeys := make([]workspaceExchange, len(nativeStarts)-1)
	matches := make([]int, len(managedKeys))
	for i := range managedKeys {
		turn := saved[managedStarts[i]:managedStarts[i+1]]
		managedKeys[i] = workspaceExchangeKey(turn)
		matches[i] = -1
		for _, m := range turn {
			if previous, ok := byID[m.ID]; ok {
				if previous >= 0 {
					return saved
				}
				byID[m.ID] = i
			}
		}
	}
	managedBase, nativeBase := 0, 0
	for i := range nativeKeys {
		turn := native[nativeStarts[i]:nativeStarts[i+1]]
		nativeKeys[i] = workspaceExchangeKey(turn)
		match := -1
		for _, m := range turn {
			if j := byID[m.ID]; j >= 0 {
				if match != -1 && match != j || j < managedBase {
					return saved
				}
				match = j
			}
		}
		if match >= 0 {
			alignWorkspaceText(managedKeys[managedBase:match], nativeKeys[nativeBase:i], matches[managedBase:match], nativeBase)
			matches[match] = i
			managedBase, nativeBase = match+1, i+1
		}
	}
	alignWorkspaceText(managedKeys[managedBase:], nativeKeys[nativeBase:], matches[managedBase:], nativeBase)

	// Keep managed representations and IDs. Import only intervals between
	// consecutive verified turns and the suffix after the last verified turn.
	var result []workspaceMessage
	copied := 0
	for i, match := range matches {
		if i > 0 && matches[i-1] >= 0 && match > matches[i-1]+1 {
			result = append(result, saved[copied:managedStarts[i]]...)
			result = append(result, native[nativeStarts[matches[i-1]+1]:nativeStarts[match]]...)
			copied = managedStarts[i]
		}
	}
	if len(result) == 0 {
		result = saved[:len(saved):len(saved)]
	} else {
		result = append(result, saved[copied:]...)
	}
	if len(matches) > 0 && matches[len(matches)-1] >= 0 {
		result = append(result, native[nativeStarts[matches[len(matches)-1]+1]:]...)
	}
	// A clipped managed prefix has no user message to anchor it. Check
	// that the imported intervals did not duplicate a retained fragment.
	if managedStarts[0] > 0 && len(result) > len(saved) {
		clear(byID)
		for _, m := range result {
			if _, exists := byID[m.ID]; exists {
				return saved
			}
			byID[m.ID] = 0
		}
	}
	return result
}
