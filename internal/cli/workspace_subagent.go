package cli

import (
	"encoding/json"
	"slices"
	"strings"
)

// Subagents are observations on an existing tool block. Their identifiers
// never grant session access and cannot be used as native delivery targets.
type workspaceSubagent struct {
	Partial  bool            `json:"partial,omitempty"`
	ResultID string          `json:"result_id,omitempty"`
	Usage    *workspaceUsage `json:"usage,omitempty"`
	result   string
	ID       string `json:"id"`
	Parent   string `json:"parent_id,omitempty"`
	Title    string `json:"title,omitempty"`
	State    string `json:"state,omitempty"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
	Summary  string `json:"summary,omitempty"`
	Updated  int64  `json:"updated_at,omitempty"`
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
	summary := strings.TrimSpace(a.Summary)
	if len(summary) > 384 {
		a.Partial = true
		if len(summary) <= 512<<10 {
			a.result = cleanTerminalText(summary)
		}
	}
	a.Summary = providerText(summary, 384)
	if a.State != "" {
		a.State = subagentState(a.State)
	}
	a.Updated = max(0, a.Updated)
	items := append(b.Subagents, a)
	// The digest is assigned after the session's attachment cache is available.
	// Include its encoded cost in the budget for each pending child.
	reserve := 0
	for _, child := range items {
		if child.result != "" && child.ResultID == "" {
			reserve += len(`,"result_id":""`) + 64
		}
	}
	if data, err := json.Marshal(items); err == nil && len(data)+reserve <= workspaceInlineBody {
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
