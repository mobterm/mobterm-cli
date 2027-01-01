package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// Strings such as Codex's custom tool input are already source code. Keep
// objects and arrays intact, including large numeric arguments and key order.
func workspaceToolValue(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	if raw[0] == '"' {
		var value string
		if json.Unmarshal(raw, &value) != nil {
			return ""
		}
		return value
	}
	return string(raw)
}

const workspaceInlineBody = 8 << 10

func largeWorkspaceTool(b workspaceBlock) bool {
	return b.Kind == "tool" && len(b.ToolInput)+len(b.Text) > workspaceInlineBody
}

// Keep a long tool call at one timeline position. The attachment is scoped
// to the session and can be recreated from history on a later read.
func projectWorkspaceTool(s Store, w workspaceSession, b workspaceBlock, live *workspaceLiveBodies) workspaceBlock {
	if !largeWorkspaceTool(b) {
		return b
	}
	data, err := json.Marshal(struct {
		Input  string `json:"input"`
		Output string `json:"output"`
	}{b.ToolInput, b.Text})
	if err == nil {
		switch strings.ToLower(b.State) {
		case "running", "inprogress", "in_progress":
		default:
			live = nil
		}
		blob := cacheWorkspaceBody(s, w, workspaceBlock{Name: "tool.json", MIME: "application/json", Data: data}, live)
		b.ToolDataID = blob.Attachment
	}
	if b.ToolDataID == "" {
		b.ToolDataUnavailable = true
	}
	// This prefix is for the closed row only. Never present it as the
	// full input or allow a copy action to silently copy just the prefix.
	if len(b.ToolInput) > 1024 {
		n := 1024
		for !utf8.RuneStart(b.ToolInput[n]) {
			n--
		}
		b.ToolInput = b.ToolInput[:n]
	}
	b.Text = ""
	return b
}

type codexStoredTurn struct {
	images []workspaceMessage
	tools  []codexStoredTool
}

type codexStoredTool struct {
	after   string
	message workspaceMessage
}

// Insert calls after the preceding native user or assistant item. Match
// by ID, since two identical commands in the same turn are still distinct.
func (s codexStoredTurn) mergeTools(messages []workspaceMessage) []workspaceMessage {
	if len(s.tools) == 0 {
		return messages
	}
	byID := make(map[string]int, len(messages))
	start := 0
	for i, m := range messages {
		byID[m.ID] = i
		// Only the initial prompt is a lower bound. Later user items
		// can be steers sent after the first tool completed.
		if start == 0 && m.Role == "user" || turnTruncationNotice(m) {
			start = i + 1
		}
	}
	pending := make(map[int][]workspaceMessage)
	seen := make(map[string]bool)
	for _, t := range s.tools {
		m := t.message
		if seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		if i, found := byID[m.ID]; found {
			if b := messages[i].Blocks; len(b) > 0 && b[0].Kind == "tool" && m.Blocks[0].Kind == "tool" {
				saved := m.Blocks[0]
				search := saved.Name == "webSearch" && saved.ToolID == ""
				if search && b[0].Name != "webSearch" {
					continue
				}
				if saved.ToolInput != "" && (!search || b[0].ToolInput == "") {
					b[0].ToolInput = saved.ToolInput
				}
				if b[0].Text == "" || search && b[0].Text == "[]" && saved.Text != "" {
					b[0].Text = saved.Text
				}
			}
			start = max(start, i+1)
			continue
		}
		if i, ok := byID[t.after]; ok {
			start = max(start, i+1)
		}
		pending[start] = append(pending[start], m)
	}
	if len(pending) == 0 {
		return messages
	}
	out := make([]workspaceMessage, 0, len(messages)+len(s.tools))
	out = append(out, pending[0]...)
	for i, m := range messages {
		out = append(out, m)
		out = append(out, pending[i+1]...)
	}
	return out
}
