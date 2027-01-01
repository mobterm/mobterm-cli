package cli

import (
	"encoding/json"
	"slices"
	"strings"
)

// Subagents are observations on an existing tool block. Their identifiers
// never grant session access and cannot be used as native delivery targets.
type workspaceSubagent struct {
	ID      string `json:"id"`
	Parent  string `json:"parent_id,omitempty"`
	Title   string `json:"title,omitempty"`
	State   string `json:"state,omitempty"`
	Model   string `json:"model,omitempty"`
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
	Updated int64  `json:"updated_at,omitempty"`
}

const maxWorkspaceSubagents = 16

func subagentID(agent, id string) string {
	if !nativeInteractionID(id) || strings.TrimSpace(id) != id {
		return ""
	}
	return digest("workspace/subagent/" + agent + "/" + id)
}

func subagentState(status string) string {
	switch status {
	case "pendingInit", "pending_init", "started", "running", "in_progress", "inProgress", "working":
		return "working"
	case "waiting", "waiting_input", "waiting_approval":
		return "waiting"
	case "completed", "idle", "success":
		return "idle"
	case "errored", "error", "failed":
		return "failed"
	case "interrupted", "shutdown", "stopped", "killed", "cancelled", "aborted":
		return "stopped"
	default:
		return "unknown"
	}
}

// Reserve a bounded amount of metadata alongside the ordinary tool body.
// Check encoded bytes too, as JSON escaping can amplify tool output.
func (b *workspaceBlock) addSubagent(a workspaceSubagent) {
	if a.ID == "" || a.ID == a.Parent || len(b.Subagents) >= maxWorkspaceSubagents ||
		slices.ContainsFunc(b.Subagents, func(other workspaceSubagent) bool { return other.ID == a.ID }) {
		return
	}
	a.Title = providerText(strings.TrimSpace(a.Title), 200)
	a.Model = providerText(a.Model, 128)
	a.Effort = providerText(a.Effort, 40)
	a.Summary = providerText(strings.TrimSpace(a.Summary), 384)
	if a.State != "" {
		a.State = subagentState(a.State)
	}
	a.Updated = max(0, a.Updated)
	items := append(b.Subagents, a)
	if data, err := json.Marshal(items); err == nil && len(data) <= workspaceInlineBody {
		b.Subagents = items
	}
}

func firstSubagentText(fields ...string) string {
	for _, s := range fields {
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}
