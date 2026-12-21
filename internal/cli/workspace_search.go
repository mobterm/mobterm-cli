package cli

import (
	"context"
	"strings"
)

// Index the same public text returned by history. Never search raw provider
// records, hidden reasoning, paths to artifacts or serialized tool arguments.
// Native transcript text stays in a bounded daemon cache until the next
// revision. No second durable copy of a user's external archive is required.
type workspaceSearchEntry struct {
	revision string
	body     string
}

func (srv *agentSessionService) workspaceSearch(ctx context.Context, r *workspaceRow, w workspaceSession, query string) bool {
	if strings.Contains(strings.ToLower(w.Title+"\n"+w.Directory+"\n"+w.Summary), query) {
		return true
	}
	b := &srv.board
	if r.Active == "" {
		b.searchMu.Lock()
		entry, ok := b.search[w.ID]
		b.searchMu.Unlock()
		if ok && entry.revision == w.Revision {
			return strings.Contains(entry.body, query)
		}
	}
	var messages []workspaceMessage
	var err error
	if w.Source == "external" && w.Agent == "codex" && r.Storage != "" && r.Active == "" {
		// Reading a local rollout avoids attaching to each shared thread.
		messages, err = readWorkspaceFile(ctx, r.native())
	} else {
		messages, _, err = srv.workspaceHistory(ctx, r)
	}
	if err != nil {
		return false
	}
	var text strings.Builder
	for _, m := range messages {
		for _, part := range m.Blocks {
			if part.Text == "" {
				continue
			}
			text.WriteString(strings.ToLower(part.Text))
			text.WriteByte('\n')
		}
	}
	entry := workspaceSearchEntry{w.Revision, text.String()}
	const capacity = 32 << 20
	if r.Active == "" && len(entry.body) <= capacity {
		b.searchMu.Lock()
		b.searchBytes -= len(b.search[w.ID].body)
		if b.search == nil || len(b.search) >= workspaceSessionCount || len(entry.body)+b.searchBytes > capacity {
			b.search = map[string]workspaceSearchEntry{}
			b.searchBytes = 0
		}
		b.search[w.ID] = entry
		b.searchBytes += len(entry.body)
		b.searchMu.Unlock()
	}
	return strings.Contains(entry.body, query)
}
