package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
)

// WorkspaceWatermark describes one published history, independent of the
// session revision used for writes. Zero is a valid sequence for an empty chat.
type WorkspaceWatermark struct {
	Epoch        string `json:"epoch"`
	Sequence     int64  `json:"sequence"`
	TailPosition int64  `json:"tail_position"`
}

// Keep only identity and content fingerprints. Replaying the latest version
// of each affected row needs neither a second transcript nor a log of tokens.
type workspaceVersion struct {
	id, turn string
	hash     [sha256.Size]byte
	revision int64
}

type workspaceTimeline struct {
	WorkspaceWatermark
	rows []workspaceVersion
	live *workspaceLiveBodies

	gate  chan struct{}
	used  uint64
	users int

	// Protected by workspaceTimelines.mu, independently of the reader gate.
	watchFile string
	watchWAL  bool
	watchRow  string
}

type workspaceTimelines struct {
	mu      sync.Mutex
	clock   uint64
	entries map[string]*workspaceTimeline
	live    workspaceLiveBodies
}

// Parallel reads must not publish an older snapshot after a newer one.
// Eviction and daemon restart both force a new epoch on the next read.
func (c *workspaceTimelines) acquire(ctx context.Context, id string) (*workspaceTimeline, func()) {
	c.mu.Lock()
	t := c.entries[id]
	if t == nil {
		if c.entries == nil {
			c.entries = make(map[string]*workspaceTimeline)
		}
		if len(c.entries) >= 32 {
			oldest := ""
			for key, entry := range c.entries {
				if entry.users == 0 && (oldest == "" || entry.used < c.entries[oldest].used) {
					oldest = key
				}
			}
			if oldest == "" {
				c.mu.Unlock()
				return nil, nil
			}
			delete(c.entries, oldest)
		}
		t = &workspaceTimeline{gate: make(chan struct{}, 1), live: &c.live}
		c.entries[id] = t
	}
	c.clock++
	t.used = c.clock
	t.users++
	c.mu.Unlock()
	done := func() {
		c.mu.Lock()
		t.users--
		c.mu.Unlock()
	}
	select {
	case t.gate <- struct{}{}:
		return t, func() { <-t.gate; done() }
	case <-ctx.Done():
		done()
		return nil, nil
	}
}

// Positions are immutable within an epoch. Trimming a rolling window, a
// provider rewrite, or inserting a historical turn requires a fresh epoch.
// The returned fragments own their metadata independently of persisted rows.
func (t *workspaceTimeline) project(s Store, w workspaceSession, messages []workspaceMessage) ([]workspaceMessage, error) {
	var live *workspaceLiveBodies
	if w.State == "working" || w.State == "waiting" {
		if t.live == nil {
			t.live = &workspaceLiveBodies{}
		}
		live = t.live
	}
	var all []workspaceMessage
	ids := make(map[string]bool, len(messages))
	turn := ""
	reset := t.Epoch == ""
	for _, m := range messages {
		if w.Agent == "codex" {
			m = projectCodexReplies(m)
		}
		if m.TurnID != "" {
			turn = m.TurnID
		} else if m.Role == "user" || turn == "" {
			turn = m.ID
		}
		m.TurnID = turn
		m.Position, m.Revision = 0, 0
		m = projectWorkspaceBodies(s, w, m, true, live)
		for _, part := range workspaceFragments(m) {
			if part.ID == "" || ids[part.ID] {
				return nil, errors.New("session_changed")
			}
			ids[part.ID] = true
			if i := len(all); i < len(t.rows) && (t.rows[i].id != part.ID || t.rows[i].turn != turn) {
				reset = true
			}
			all = append(all, part)
		}
	}
	mark := t.WorkspaceWatermark
	if reset || len(all) < len(t.rows) || mark.Sequence > (1<<53-1)-int64(len(all)) {
		mark = WorkspaceWatermark{Epoch: newRuntimeUUID()}
	}
	versions := make([]workspaceVersion, len(all))
	for i, m := range all {
		// Freeze attachments before fingerprinting. An attachment reference
		// can change independently of the visible text.
		for _, block := range m.Blocks {
			if block.Path != "" || len(block.Data) > 0 {
				m = freezeWorkspaceMessage(s, w, m)
				break
			}
		}
		for j, b := range m.Blocks {
			m.Blocks[j] = projectWorkspaceTool(s, w, b, live)
		}
		raw, err := json.Marshal(m)
		if err != nil {
			return nil, err
		}
		hash := sha256.Sum256(raw)
		if mark.Epoch == t.Epoch && i < len(t.rows) && t.rows[i].hash == hash {
			versions[i] = t.rows[i]
		} else {
			mark.Sequence++
			versions[i] = workspaceVersion{id: m.ID, turn: m.TurnID, hash: hash, revision: mark.Sequence}
		}
		m.Position, m.Revision = int64(i+1), versions[i].revision
		all[i] = m
	}
	mark.TailPosition = int64(len(all))
	t.WorkspaceWatermark, t.rows = mark, versions
	return all, nil
}

func (t *workspaceTimeline) page(s Store, q workspaceRequestFrame, w workspaceSession, messages []workspaceMessage, requests []workspaceRequest) workspaceReceipt {
	out := q.result("completed", "")
	out.Session = &w
	if err := workspaceRequestPage(q, &out, requests); err != nil {
		return q.result("failed", err.Error())
	}
	if q.RequestCursor != "" {
		return out
	}
	all, err := t.project(s, w, messages)
	if err != nil {
		return q.result("failed", "session_changed")
	}
	mark := t.WorkspaceWatermark
	out.WorkspaceWatermark = &mark
	cursor := func(m workspaceMessage) string {
		return digest(fmt.Sprintf("%s/%s/%s/%d/%s", q.Pair, w.ID, mark.Epoch, m.Position, m.ID))
	}
	if q.Cursor != "" {
		at := slices.IndexFunc(all, func(m workspaceMessage) bool { return cursor(m) == q.Cursor })
		if at < 1 {
			return q.result("failed", "cursor_expired")
		}
		all = all[:at]
	}
	limit := q.Limit
	if limit == 0 {
		limit = 40
	}
	if q.AfterEpoch == mark.Epoch && q.AfterSequence != nil && *q.AfterSequence <= mark.Sequence {
		base := *q.AfterSequence
		out.Delta, out.BaseSequence = true, &base
		for _, m := range all {
			if m.Revision > base {
				out.Messages = append(out.Messages, m)
				if len(out.Messages) > limit {
					break
				}
			}
		}
		if len(out.Messages) <= limit {
			if raw, err := json.Marshal(out); err == nil && len(raw) <= workspaceFrameLimit-512 {
				return out
			}
		}
		// A partial replay must never advance a client's high-water mark.
		out.Delta, out.BaseSequence, out.Messages = false, nil, nil
	}
	// Account for each encoded message once. Serializing the entire page
	// for every row made older-page reads quadratic in the requested limit.
	header, err := json.Marshal(out)
	if err != nil {
		return q.result("failed", "message_too_large")
	}
	size := len(header) + len(`,"messages":[]`)
	for i := len(all) - 1; i >= 0; i-- {
		raw, err := json.Marshal(all[i])
		if err != nil || size+len(raw) > workspaceFrameLimit-512 || len(out.Messages) == limit {
			if len(out.Messages) == 0 {
				return q.result("failed", "message_too_large")
			}
			out.Next = cursor(out.Messages[len(out.Messages)-1])
			break
		}
		out.Messages = append(out.Messages, all[i])
		size += len(raw) + 1 // Following separator.
	}
	slices.Reverse(out.Messages)
	return out
}
