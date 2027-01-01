package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"slices"
	"sync"
)

// Reader positions are independent of pinning, previews and directory order.
// Only the authenticated Pair's notification route is included.
type workspaceActivityRow struct {
	ID                  string `json:"id"`
	ActivitySeq         int64  `json:"activity_seq"`
	Unread              bool   `json:"unread,omitempty"`
	Agent               string `json:"agent"`
	NotificationSession string `json:"notification_session,omitempty"`
}

func (w workspaceSession) activityRow() workspaceActivityRow {
	return workspaceActivityRow{w.SyncID, w.ActivitySeq, w.Unread, w.Agent, w.NotificationSession}
}

func (w workspaceActivityRow) fingerprint() [sha256.Size]byte {
	raw, _ := json.Marshal(w)
	return sha256.Sum256(raw)
}

// Each fingerprint is a fixed-size digest of the complete public activity
// entry, including its ID. Hash in ID order, independently of directory order.
func workspaceActivityDigest(active map[string][sha256.Size]byte) (string, []string) {
	h := sha256.New()
	ids := slices.Sorted(maps.Keys(active))
	for _, id := range ids {
		hash := active[id]
		h.Write(hash[:])
	}
	return hex.EncodeToString(h.Sum(nil)), ids
}

func (q workspaceRequestFrame) activityIndex(idx workspaceIndex, p Pair) workspaceReceipt {
	out := q.result("completed", "")
	project := func(r *workspaceRow) workspaceActivityRow {
		return workspaceActivityRow{r.Session.ID, r.activityPosition(), r.Session.Unread, r.Session.Agent, r.notificationSession(p)}
	}
	hashes := make(map[string][sha256.Size]byte, len(idx.Rows))
	for _, r := range idx.Rows {
		if !r.Session.Archived {
			hashes[r.Session.ID] = project(r).fingerprint()
		}
	}
	hash, ids := workspaceActivityDigest(hashes)
	if q.Cursor != "" {
		at, found := slices.BinarySearch(ids, q.Cursor)
		if !found {
			return q.result("failed", "cursor_expired")
		}
		ids = ids[at+1:]
	}
	limit := q.Limit
	if limit == 0 {
		limit = 100
	}
	if len(ids) > limit {
		ids = ids[:limit]
		out.Next = ids[limit-1]
	}
	active := make([]workspaceActivityRow, len(ids))
	for i, id := range ids {
		active[i] = project(idx.Rows[id])
	}
	out.ActivityDigest, out.Activities = hash, &active
	return out
}

// Keep only opaque IDs and row fingerprints in the per-daemon cache. A
// complete ordered baseline lets a client extend a subscription after it has
// fetched additional pages at the same digest. An evicted baseline forces
// a fresh first page and never authorizes a partial replacement.
type workspaceDirectoryMember struct {
	id             string
	hash, activity [sha256.Size]byte
}

type workspaceDirectoryVersion struct {
	binding, digest, activity string
	rows                      []workspaceDirectoryMember
}

type workspaceDirectoryCache struct {
	mu       sync.Mutex
	versions []workspaceDirectoryVersion
}

func (c *workspaceDirectoryCache) remember(current workspaceDirectoryVersion, after string) workspaceDirectoryVersion {
	c.mu.Lock()
	defer c.mu.Unlock()
	var previous workspaceDirectoryVersion
	// Preserve the requested base across repeated samples while a stream
	// is throttled. A computed snapshot need not have reached the client.
	for _, v := range c.versions {
		if v.binding == current.binding && v.digest == after {
			previous = v
			break
		}
	}
	keep := c.versions[:0]
	older := previous
	for _, v := range c.versions {
		if v.binding == current.binding {
			if (older.digest == "" || older.digest == current.digest) && v.digest != current.digest {
				older = v
			}
			continue
		}
		keep = append(keep, v)
	}
	head := []workspaceDirectoryVersion{current}
	if older.digest != "" && older.digest != current.digest {
		head = append(head, older)
	}
	keep = keep[:min(len(keep), 2*runtimeWatchLimit-len(head))]
	clear(c.versions[len(keep):])
	c.versions = slices.Insert(keep, 0, head...)
	return previous
}

// Marshal each row once. Hash the same JSON array as ordinary cursor pages
// so a negotiated head can be extended with a legacy continuation read.
func (c *workspaceDirectoryCache) update(p Pair, q workspaceRequestFrame, rows []workspaceSession, out workspaceReceipt) (workspaceReceipt, bool) {
	members := make([]workspaceDirectoryMember, len(rows))
	active := make(map[string][sha256.Size]byte, len(rows))
	h := sha256.New()
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	h.Write([]byte("["))
	for i := range rows {
		row := &rows[i]
		buffer.Reset()
		if err := encoder.Encode(row); err != nil {
			return q.result("failed", "invalid_response"), true
		}
		raw := bytes.TrimSuffix(buffer.Bytes(), []byte("\n"))
		if i > 0 {
			h.Write([]byte(","))
		}
		h.Write(raw)
		members[i] = workspaceDirectoryMember{id: row.ID, hash: sha256.Sum256(raw)}
		if !row.Archived {
			members[i].activity = row.activityRow().fingerprint()
			active[row.ID] = members[i].activity
		}
	}
	h.Write([]byte("]"))
	out.DirectoryDigest = hex.EncodeToString(h.Sum(nil))
	out.ActivityDigest, _ = workspaceActivityDigest(active)
	previous := c.remember(workspaceDirectoryVersion{accessBinding(p), out.DirectoryDigest, out.ActivityDigest, members}, q.AfterDigest)
	if previous.digest == "" {
		return out, false
	}
	before := previous.rows[:min(len(previous.rows), q.DirectoryWindow)]
	base := make(map[string][sha256.Size]byte, len(before))
	for _, prior := range before {
		base[prior.id] = prior.hash
	}
	n := min(len(rows), q.DirectoryWindow)
	delta := out
	delta.DirectoryBase, delta.DirectoryWindow = q.AfterDigest, &n
	if n < len(rows) {
		delta.Next = rows[n-1].ID
	}
	for i, member := range members[:n] {
		if row := rows[i]; row.State == "working" || row.State == "waiting" || row.HasFollowups || row.Queued > 0 {
			delta.windowBusy = true
		}
		if prior, exists := base[member.id]; !exists || prior != member.hash {
			delta.Sessions = append(delta.Sessions, rows[i])
		}
		delete(base, member.id)
	}
	for _, prior := range before {
		if _, removed := base[prior.id]; removed {
			delta.RemovedIDs = append(delta.RemovedIDs, prior.id)
		}
	}
	// An independent index covers non-archived sessions beyond this window.
	// Keep the directory delta usable when activity must be rebuilt by page.
	delta.ActivityBase = previous.activity
	if delta.ActivityDigest != previous.activity {
		clear(base)
		for _, prior := range previous.rows {
			if prior.activity != [sha256.Size]byte{} {
				base[prior.id] = prior.activity
			}
		}
		changed := []workspaceActivityRow{}
		for i, member := range members {
			if rows[i].Archived {
				continue
			}
			if prior, exists := base[member.id]; !exists || member.activity != prior {
				changed = append(changed, rows[i].activityRow())
			}
			delete(base, member.id)
		}
		delta.Activities = &changed
		for _, prior := range previous.rows {
			if _, removed := base[prior.id]; removed {
				delta.ActivityRemovedIDs = append(delta.ActivityRemovedIDs, prior.id)
			}
		}
	}
	fits := func() bool {
		raw, err := json.Marshal(delta)
		return err == nil && len(raw) <= workspaceFrameLimit-512
	}
	if !fits() {
		delta.ActivityBase, delta.Activities, delta.ActivityRemovedIDs = "", nil, nil
		if !fits() {
			return out, false
		}
	}
	return delta, true
}
