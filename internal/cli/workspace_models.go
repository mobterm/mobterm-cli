package cli

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"
)

type workspaceModelOptions struct {
	Effort string `json:"effort,omitempty"`
	Speed  string `json:"speed,omitempty"`
	Mode   string `json:"mode,omitempty"`
}

// Only an explicit selection changes what subsequent queued turns inherit.
// Keep this projection separate from the provider's last confirmed settings.
type workspaceModelSelection struct {
	Model   string                 `json:"model"`
	Options *workspaceModelOptions `json:"options,omitempty"`
}

func (q workspaceRequestFrame) selection() *workspaceModelSelection {
	if q.Model == "" {
		return nil
	}
	return &workspaceModelSelection{Model: q.Model, Options: q.Options}
}

// The caller holds board.mu. A snapshot can predate the latest enqueue.
func (job *workspaceJob) nextSelection(queued int) *workspaceModelSelection {
	for i := min(queued, len(job.pending)) - 1; i >= 0; i-- {
		if selection := job.pending[i].q.selection(); selection != nil {
			return selection
		}
	}
	return job.selection
}

type workspaceSpeed struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type workspaceModelChoice struct {
	ID            string           `json:"id"`
	Label         string           `json:"label,omitempty"`
	Default       bool             `json:"is_default,omitempty"`
	Efforts       []string         `json:"efforts,omitempty"`
	DefaultEffort string           `json:"default_effort,omitempty"`
	Speeds        []workspaceSpeed `json:"speeds,omitempty"`
	DefaultSpeed  string           `json:"default_speed,omitempty"`
	Plan          bool             `json:"plan,omitempty"`
}

var workspaceOptionID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:+/-]{0,63}$`)

func validWorkspaceOptions(raw []byte) bool {
	var opts map[string]string
	if decodeQuickResultObject(raw, &opts) != nil || len(opts) == 0 {
		return false
	}
	for key, value := range opts {
		switch key {
		case "effort", "speed":
			if !workspaceOptionID.MatchString(value) {
				return false
			}
		case "mode":
			if value != "plan" && value != "default" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Only forward display names and bounded, selectable native identifiers.
// Never expose raw provider configuration, prompts or discovery errors.
func cleanWorkspaceCatalog(choices []workspaceModelChoice) []workspaceModelChoice {
	var result []workspaceModelChoice
	seen := make(map[string]bool)
	for _, m := range choices {
		if !workspaceModelName.MatchString(m.ID) || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		m.Label = providerText(strings.TrimSpace(m.Label), 128)
		if m.Label == m.ID {
			m.Label = ""
		}
		var efforts []string
		for _, e := range m.Efforts {
			if workspaceOptionID.MatchString(e) && !slices.Contains(efforts, e) && len(efforts) < 24 {
				efforts = append(efforts, e)
			}
		}
		m.Efforts = efforts
		if !slices.Contains(efforts, m.DefaultEffort) {
			m.DefaultEffort = ""
		}
		var speeds []workspaceSpeed
		known := map[string]bool{"default": true}
		for _, v := range m.Speeds {
			if !workspaceOptionID.MatchString(v.ID) || known[v.ID] || len(speeds) >= 8 {
				continue
			}
			known[v.ID] = true
			v.Label = providerText(strings.TrimSpace(v.Label), 64)
			if v.Label == "" {
				v.Label = v.ID
			}
			speeds = append(speeds, v)
		}
		m.Speeds = speeds
		if !known[m.DefaultSpeed] {
			m.DefaultSpeed = ""
		}
		result = append(result, m)
	}
	return result
}

func inspectWorkspaceModels(ctx context.Context, s Store, q workspaceRequestFrame) workspaceReceipt {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var choices []workspaceModelChoice
	var err error
	switch q.Agent {
	case "codex":
		choices, err = workspaceCodexCatalog(ctx, s)
	case "claude", "pi":
		choices, err = workspaceCLICatalog(ctx, s, q.Agent)
	case "opencode", "omp", "antigravity":
		choices, err = workspaceACPCatalog(ctx, s, q.Agent)
	}
	if err != nil {
		return q.result("failed", "agent_unavailable")
	}
	return workspaceCatalogPage(q, cleanWorkspaceCatalog(choices))
}

func workspaceCatalogPage(q workspaceRequestFrame, choices []workspaceModelChoice) workspaceReceipt {
	out := q.result("completed", "")
	size := 0
	found := q.Cursor == ""
	for _, m := range choices {
		if !found {
			found = digest(q.Agent+"\x00"+m.ID) == q.Cursor
			if !found {
				continue
			}
		}
		raw, _ := json.Marshal(m)
		size += len(raw) + 1
		if size > workspaceFrameLimit-4096 {
			out.Next = digest(q.Agent + "\x00" + m.ID)
			break
		}
		out.Catalog = append(out.Catalog, m)
	}
	if !found {
		return q.result("failed", "session_changed")
	}
	return out
}
