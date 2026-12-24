package cli

import (
	"context"
	"encoding/json"
	"slices"
	"time"
)

// Bound the handshake even if the service stalls during daemon shutdown.
func openObservedCodex(ctx context.Context) (*workspaceCodex, error) {
	dial, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return openWorkspaceCodex(dial)
}

// Listen only to broadcasts from the existing account daemon. A resume
// would keep other clients' threads alive and can replay native decisions.
func observeCodex(ctx context.Context, _ Store, emit func(externalEvent)) {
	since := time.Now().Unix()
	// A status broadcast has no request identifier. Keep a stable wait
	// edge until the server reports progress, even across reconnects.
	waits := map[string]string{}
	forward := func(e externalEvent) {
		if e.waiting() {
			id := e.Run + "/" + e.State
			if waits[e.Session] == id {
				return
			}
			if len(waits) >= 512 {
				clear(waits)
			}
			waits[e.Session] = id
		} else {
			delete(waits, e.Session)
		}
		emit(e)
	}
	for ctx.Err() == nil {
		c, err := openObservedCodex(ctx)
		if err == nil {
			c.observeExternal(ctx, since, forward)
			since = time.Now().Unix() - 2
			c.close()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

func (c *workspaceCodex) observeExternal(ctx context.Context, since int64, emit func(externalEvent)) {
	stop := context.AfterFunc(ctx, func() { _ = c.conn.Close() })
	defer stop()
	if !c.current(ctx) {
		return
	}
	// Reconcile loaded roots after a disconnect. Never alert for old idle
	// threads just because a user paired or enabled a service.
	var cursor string
	for range 4 {
		var page struct {
			Data       []string
			NextCursor string
		}
		params := map[string]any{"limit": 64}
		if cursor != "" {
			params["cursor"] = cursor
		}
		if c.call(ctx, "thread/loaded/list", params, &page) != nil {
			return
		}
		for _, id := range page.Data {
			if !validConversationID("codex", id) {
				continue
			}
			if e, ok := c.externalCodexFact(ctx, id); ok && (e.waiting() || e.At >= since) {
				emit(e)
			}
			if ctx.Err() != nil {
				return
			}
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	for ctx.Err() == nil {
		var p workspaceCodexPacket
		if len(c.events) > 0 {
			p, c.events = c.events[0], c.events[1:]
		} else {
			c.deadline(ctx, 90*time.Second)
			var err error
			p, err = c.packet()
			if err != nil {
				return
			}
		}
		if p.Method != "thread/status/changed" || len(p.ID) > 0 {
			continue
		}
		var status struct {
			ThreadID string
			Status   struct {
				Type        string
				ActiveFlags []string
			}
		}
		if json.Unmarshal(p.Params, &status) != nil || !validConversationID("codex", status.ThreadID) {
			continue
		}
		if status.Status.Type == "active" && len(status.Status.ActiveFlags) == 0 {
			emit(externalEvent{Agent: "codex", Session: status.ThreadID, State: "running"})
			continue
		}
		if status.Status.Type != "active" && status.Status.Type != "idle" {
			continue
		}
		if e, ok := c.externalCodexFact(ctx, status.ThreadID); ok && (e.waiting() || e.At >= since) {
			emit(e)
		}
	}
}

func (c *workspaceCodex) externalCodexFact(ctx context.Context, id string) (externalEvent, bool) {
	var result struct{ Thread codexRootThread }
	if c.call(ctx, "thread/read", map[string]any{"threadId": id, "includeTurns": false}, &result) != nil ||
		!result.Thread.userRoot(id) {
		return externalEvent{}, false
	}
	turn, err := c.latest(ctx, id)
	if err != nil || !codexRolloutUUID.MatchString(turn.ID) || !c.current(ctx) {
		return externalEvent{}, false
	}
	t := result.Thread
	e := externalEvent{Agent: "codex", Session: id, Run: turn.ID, At: time.Now().Unix()}
	switch {
	case t.Status.Type == "idle" && turn.Status == "completed" && turn.CompletedAt > 0:
		e.State = "turn_completed"
		e.At = turn.CompletedAt
	case t.Status.Type == "active" && turn.Status == "inProgress":
		if slices.Contains(t.Status.ActiveFlags, "waitingOnApproval") {
			e.State = "waiting_approval"
		} else if slices.Contains(t.Status.ActiveFlags, "waitingOnUserInput") {
			e.State = "waiting_input"
		} else {
			return externalEvent{}, false
		}
		peer, birth, thread, state := c.peerPID, c.peerBirth, e.Session, e.State
		e.RequestID = randomID()
		e.Live = func(ctx context.Context) bool {
			current, err := openObservedCodex(ctx)
			if err != nil {
				return false
			}
			defer current.close()
			stop := context.AfterFunc(ctx, func() { _ = current.conn.Close() })
			defer stop()
			if current.peerPID != peer || current.peerBirth != birth {
				return false
			}
			now, ok := current.externalCodexFact(ctx, thread)
			return ok && now.Run == turn.ID && now.State == state
		}
	default:
		return externalEvent{}, false
	}
	return e, true
}
