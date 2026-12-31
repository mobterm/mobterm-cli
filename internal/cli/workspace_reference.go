package cli

import (
	"context"
	"encoding/json"
)

const workspaceReferencePromptLimit = 4 << 10

// Do not run the regular history inspection here. It can replay live Codex
// requests, reconcile approvals and publish a new reader watermark. References
// only read the selected row and its bound transcript.
func (srv *agentSessionService) inspectWorkspaceReference(ctx context.Context, p Pair, q workspaceRequestFrame, r *workspaceRow) workspaceReceipt {
	public := r.public(p)
	if q.Revision != "" && public.Revision != q.Revision {
		return q.result("failed", "session_changed")
	}
	w := r.native()
	verified := func() bool {
		return workspaceProjectRoot(r) && (w.NativeID == "" && w.Source == "managed" ||
			validConversationID(w.Agent, w.NativeID) && workspaceBindingMatches(w, r.Project))
	}
	if !verified() {
		return q.result("failed", "target_unverified")
	}
	out := q.result("completed", "")
	var history []workspaceMessage
	var err error
	if w.Source == "external" {
		// Native readers know whether the beginning survived their byte,
		// branch and row limits. A retained tail is never the initial task.
		w.firstPrompt = &out.ReferenceText
		switch {
		case w.Agent == "opencode":
			history, err = readOpenCodeWorkspace(ctx, w)
			if err == nil && len(history) == 0 {
				// An empty join cannot establish ownership in a shared database.
				err = errProviderChanged
			}
		case w.Agent == "antigravity":
			history, err = readAntigravityWorkspace(ctx, w)
		case w.Agent == "codex" && w.Storage == "":
			err = verifyReferenceThread(ctx, w)
		default:
			history, err = readWorkspaceFile(ctx, w)
		}
	} else if r.Legacy == "" {
		history, _, err = srv.workspaceHistory(ctx, r, nil)
		if w.Agent == "codex" {
			// A saved turn may still carry the original reply envelope.
			// Apply the same classification as native reads before quoting.
			for i, m := range history {
				history[i] = projectCodexReplies(m)
			}
		}
		// Creation binds the session to the first operation ID. When the
		// saved prefix expired, do not substitute a later user message.
		for _, m := range history {
			if m.Role == "user" {
				if workspaceCreatedID(q.Origin, q.Installation, m.ID) == w.ID {
					out.ReferenceText = providerText(m.quotedText(false), workspaceReferencePromptLimit)
				}
				break
			}
		}
	}
	if err != nil {
		return q.result("failed", safeCode(err.Error()))
	}
	idx, err := srv.loadWorkspace(q)
	if err != nil {
		return q.result("failed", safeCode(err.Error()))
	}
	current := idx.Rows[q.SessionID]
	if current == nil || current.Session.Agent != w.Agent || current.Session.Directory != w.Directory || current.Project != r.Project ||
		current.NativeID != w.NativeID || current.Binding != w.Binding || current.Storage != w.Storage ||
		current.Active != r.Active || current.public(p).Revision != public.Revision || !verified() {
		return q.result("failed", "session_changed")
	}
	out.Session, out.NativeID = &public, w.NativeID
	// JSON escaping can expand UTF-8 excerpts beyond the ordinary frame.
	// Prefer an exact ID and the task over the optional recent messages.
	for limit := workspaceRecentLimit; ; limit /= 2 {
		out.ReferenceRecent = workspaceRecentText(history, false, limit)
		raw, err := json.Marshal(out)
		if err == nil && len(raw) < workspaceFrameLimit {
			break
		}
		if out.ReferenceRecent == "" {
			out.ReferenceText = ""
			break
		}
	}
	return out
}

// A loaded thread may have no rollout yet. Verify it without resuming it.
func verifyReferenceThread(ctx context.Context, w workspaceSession) error {
	c, err := openWorkspaceCodex(ctx)
	if err != nil {
		return errProviderUnavailable
	}
	defer c.close()
	thread, err := c.thread(ctx, w.NativeID, false)
	if err != nil || thread.Path != w.Storage || thread.row(c, workspaceTurn{}).Binding != w.Binding {
		return errProviderChanged
	}
	return nil
}

func (w workspaceSession) captureFirstPrompt(messages []workspaceMessage) {
	if w.firstPrompt == nil {
		return
	}
	for _, m := range messages {
		if m.Role == "user" {
			*w.firstPrompt = providerText(m.quotedText(false), workspaceReferencePromptLimit)
			return
		}
	}
}
