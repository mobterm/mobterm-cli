package cli

import (
	"slices"
	"strings"
	"sync"
	"time"
)

// A new command prefix can arrive several times a second. Keep immutable
// versions off disk until the tool completes. The daemon shares one bounded
// cache across timelines, with the same session binding and content IDs as
// durable attachments. A slow multi-chunk read gets a renewable grace period.
const (
	workspaceLiveBytes = 32 << 20
	workspaceLiveCount = 128
)

type workspaceLiveKey struct{ session, id string }

type workspaceLiveBody struct {
	block        workspaceBlock
	header, data []byte
	used, hold   time.Time
}

type workspaceLiveBodies struct {
	mu      sync.Mutex
	entries map[workspaceLiveKey]*workspaceLiveBody
	bytes   int
}

func (c *workspaceLiveBodies) put(session string, b workspaceBlock, header, data []byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	key := workspaceLiveKey{session, b.Attachment}
	if entry := c.entries[key]; entry != nil {
		entry.used = now
		return true
	}
	size := len(header) + len(data)
	for len(c.entries) >= workspaceLiveCount || c.bytes+size > workspaceLiveBytes {
		var oldest workspaceLiveKey
		var victim *workspaceLiveBody
		for k, e := range c.entries {
			if !now.Before(e.hold) && (victim == nil || e.used.Before(victim.used)) {
				oldest, victim = k, e
			}
		}
		if victim == nil {
			return false
		}
		delete(c.entries, oldest)
		c.bytes -= len(victim.header) + len(victim.data)
	}
	if c.entries == nil {
		c.entries = make(map[workspaceLiveKey]*workspaceLiveBody)
	}
	c.entries[key] = &workspaceLiveBody{block: b, header: header, data: data, used: now}
	c.bytes += size
	return true
}

func (c *workspaceLiveBodies) read(q workspaceRequestFrame) (workspaceLiveBody, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[workspaceLiveKey{q.SessionID, q.AttachmentID}]
	if entry == nil || q.Offset >= entry.block.Bytes {
		return workspaceLiveBody{}, false
	}
	entry.used = time.Now()
	if q.Offset+workspaceChunk < entry.block.Bytes {
		entry.hold = entry.used.Add(30 * time.Second)
	} else {
		// A client can finish many snapshots during a single grace period.
		// Keep this one recently used, but make room for subsequent versions.
		entry.hold = time.Time{}
	}
	return *entry, true
}

// Binary transfers use the existing, session-bound content hash. A missing
// cache entry must never turn a prefix into a complete, copyable patch.
func projectWorkspaceBodies(s Store, w workspaceSession, m workspaceMessage, patches bool, live *workspaceLiveBodies) workspaceMessage {
	var copied bool
	for i, b := range m.Blocks {
		changed := false
		if patches && b.Kind == "diff" && len(b.Text) > 32<<10 && b.BodyID == "" {
			if !b.Partial {
				plus, minus := patchCounts(b.Text)
				b.Additions, b.Deletions = &plus, &minus
			}
			data := []byte(b.Text)
			var cache *workspaceLiveBodies
			if b.streaming {
				cache = live
			}
			blob := cacheWorkspaceBody(s, w, workspaceBlock{Name: "change.diff", MIME: "text/x-diff", Data: data}, cache)
			b.BodyID = blob.Attachment
			b.TotalBytes = max(len(data), b.TotalBytes)
			b.Text = providerText(b.Text, 2048)
			if j := strings.LastIndexByte(b.Text, '\n'); j > 0 {
				b.Text = b.Text[:j]
			}
			b.Text += "\n…"
			b.Partial = b.Partial || b.BodyID == ""
			changed = true
		}
		childrenCopied := false
		for j, child := range b.Subagents {
			if child.result == "" {
				continue
			}
			if !childrenCopied {
				b.Subagents = slices.Clone(b.Subagents)
				childrenCopied = true
			}
			var cache *workspaceLiveBodies
			if child.State == "working" {
				cache = live
			}
			blob := cacheWorkspaceBody(s, w, workspaceBlock{Name: "summary.md", MIME: "text/markdown", Data: []byte(child.result)}, cache)
			child.ResultID = blob.Attachment
			child.result = ""
			b.Subagents[j] = child
			changed = true
		}
		if changed {
			if !copied {
				m.Blocks = slices.Clone(m.Blocks)
				copied = true
			}
			m.Blocks[i] = b
		}
	}
	return m
}

// A deleted source line can itself start with "-- ". Only skip file
// headers outside hunks.
func patchCounts(patch string) (plus, minus int) {
	inHunk := false
	for line := range strings.Lines(patch) {
		switch {
		case strings.HasPrefix(line, "diff --git "):
			inHunk = false
		case strings.HasPrefix(line, "@@"):
			inHunk = true
		case !inHunk && (strings.HasPrefix(line, "+++ ") || strings.HasPrefix(line, "--- ")):
			continue
		case strings.HasPrefix(line, "+"):
			plus++
		case strings.HasPrefix(line, "-"):
			minus++
		}
	}
	return
}
