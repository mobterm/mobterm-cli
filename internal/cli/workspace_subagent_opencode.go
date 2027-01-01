package cli

import (
	"encoding/json"
	"strings"
	"time"
)

const openChildMethod = "opencode/session/child_update"

type openChildUpdate struct {
	RootSessionID, ParentSessionID, ChildSessionID string
	Depth                                          int
	Type, Status, Title                            string
	Update                                         struct{ SessionUpdate, Title string }
}

// OpenCode may emit child text, reasoning, usage and tool activity through
// the parent stream. Project lifecycle and tool titles only. Nothing here
// can complete the parent or participate in its response/permission path.
func (t *workspaceACPTurn) openChild(c openChildUpdate) {
	w := t.out.Session
	if w.Agent != "opencode" || w.NativeID == "" || c.RootSessionID != w.NativeID ||
		c.ChildSessionID == w.NativeID || c.ParentSessionID == c.ChildSessionID ||
		!openChildID(c.ChildSessionID) || c.Depth < 1 || c.Depth > 64 ||
		(c.Depth == 1) != (c.ParentSessionID == w.NativeID) || !openChildID(c.ParentSessionID) {
		return
	}
	id := subagentID("opencode", c.ChildSessionID)
	var parent string
	if c.Depth > 1 {
		parent = subagentID("opencode", c.ParentSessionID)
	}
	key := t.operation + "/child/" + id
	m := providerMsg(key, "tool", 0, workspaceBlock{Kind: "tool", Name: "subagent"})
	prev := workspaceSubagent{ID: id, Parent: parent}
	if pos, ok := t.positions[m.ID]; ok {
		old := t.out.Messages[pos]
		prev = old.Blocks[0].Subagents[0]
		if prev.Parent != parent {
			return
		}
		m.Created = old.Created
	}
	a := prev
	a.Title = providerText(firstSubagentText(c.Title, a.Title), 200)
	switch c.Type {
	case "status":
		switch c.Status {
		case "created", "running":
			a.State = "working"
		case "completed", "failed", "interrupted":
			a.State = subagentState(c.Status)
		default:
			return
		}
	case "update":
		if a.State == "" {
			a.State = "working"
		}
		if c.Update.SessionUpdate == "tool_call" && c.Update.Title != "" {
			a.Summary = providerText(c.Update.Title, 384)
		}
	default:
		return
	}
	if a == prev {
		return
	}
	a.Updated = time.Now().Unix()
	b := &m.Blocks[0]
	b.ToolInput, b.State, b.Text = a.Title, a.State, a.Summary
	b.addSubagent(a)
	// Flush before inserting the first position only. Subsequent patches
	// must not cut an in-flight parent message into separate fragments.
	if _, ok := t.positions[m.ID]; !ok {
		t.flush()
	}
	t.publish(m)
}

// Native streams may use shorter IDs than the policy for SQL lookups.
// These values are display-only and never enter a query.
func openChildID(id string) bool {
	return strings.HasPrefix(id, "ses_") && len(id) > 4 && len(id) <= 132 &&
		strings.Trim(id[4:], "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") == ""
}

func (t *workspaceACPTurn) taggedChild(raw json.RawMessage, update, title string) {
	var v struct {
		ID, ParentID, Title string
		Depth               int
	}
	if json.Unmarshal(raw, &v) != nil {
		return
	}
	c := openChildUpdate{RootSessionID: t.out.Session.NativeID, ParentSessionID: v.ParentID, ChildSessionID: v.ID,
		Depth: v.Depth, Type: "update", Title: v.Title}
	c.Update.SessionUpdate, c.Update.Title = update, title
	t.openChild(c)
}

// A saved OpenCode task may include an explicit session binding even when
// the client was not present for child lifecycle notifications.
func (b *workspaceBlock) openCodeTask(root string, metadata json.RawMessage, at int64) {
	if b.Name != "task" && b.Name != "subagent" {
		return
	}
	var v struct{ SessionID, Status string }
	if json.Unmarshal(metadata, &v) != nil || !openChildID(v.SessionID) || v.SessionID == root {
		return
	}
	var input struct{ Description, Prompt, Agent string }
	_ = json.Unmarshal([]byte(b.ToolInput), &input)
	if v.Status == "" && b.Name == "task" {
		v.Status = b.State
	}
	b.Subagents = nil
	b.addSubagent(workspaceSubagent{ID: subagentID("opencode", v.SessionID),
		Title: firstSubagentText(input.Description, input.Prompt, input.Agent), State: v.Status, Updated: at})
}
