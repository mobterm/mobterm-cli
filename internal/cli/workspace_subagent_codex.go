package cli

import (
	"encoding/json"
	"maps"
	"slices"
)

type codexAgentState struct {
	Status, Message string
}

// Codex sends both lifecycle items and snapshots from collaboration tools.
// The tool's own success does not mean its recipients finished their work.
func (b *workspaceBlock) codexSubagents(thread string, raw json.RawMessage) {
	var item struct {
		Type, AgentThreadID, AgentPath, Kind, Model, ReasoningEffort string
		SenderThreadID, Prompt, Tool                                 string
		CompletedAtMs, StartedAtMs                                   int64
		ReceiverThreadIDs                                            []string
		AgentsStates                                                 map[string]codexAgentState
	}
	if json.Unmarshal(raw, &item) != nil || item.SenderThreadID != "" && item.SenderThreadID != thread {
		return
	}
	// The fallback message timestamp is the start of the whole turn.
	// Leave it out of a patch when the item has no observation time.
	at := max(item.StartedAtMs, item.CompletedAtMs) / 1000
	if item.Type == "subAgentActivity" {
		if item.AgentThreadID != thread {
			if item.Kind == "interacted" {
				item.Kind = ""
			}
			b.addSubagent(workspaceSubagent{ID: subagentID("codex", item.AgentThreadID), Title: item.AgentPath,
				State: item.Kind, Updated: at, Model: item.Model, Effort: item.ReasoningEffort})
		}
		return
	}
	ids := item.ReceiverThreadIDs
	if len(ids) == 0 {
		// A wait/list can report a snapshot without an explicit recipient.
		ids = slices.Sorted(maps.Keys(item.AgentsStates))
	}
	for _, id := range ids[:min(len(ids), 4*maxWorkspaceSubagents)] {
		if id == thread {
			continue
		}
		state := item.AgentsStates[id]
		a := workspaceSubagent{ID: subagentID("codex", id), State: state.Status, Summary: state.Message, Updated: at}
		if item.Tool == "spawnAgent" || item.Tool == "followupTask" {
			a.Title, a.Model, a.Effort = item.Prompt, item.Model, item.ReasoningEffort
		}
		b.addSubagent(a)
		if len(b.Subagents) == maxWorkspaceSubagents {
			break
		}
	}
}

// File-only history must pair the provider result with its original call in
// the same turn. An orphan result, a user message or a custom tool cannot
// establish a child thread.
func (b *workspaceBlock) codexAgentResult(thread string, at int64) {
	switch b.Name {
	case "spawn_agent":
		var v struct {
			Agent    string `json:"agent_id"`
			Nickname string
		}
		var in struct {
			Message, Model string
			Effort         string `json:"reasoning_effort"`
		}
		if json.Unmarshal([]byte(b.Text), &v) != nil || v.Agent == thread || json.Unmarshal([]byte(b.ToolInput), &in) != nil {
			return
		}
		b.addSubagent(workspaceSubagent{ID: subagentID("codex", v.Agent), Title: firstSubagentText(in.Message, v.Nickname),
			Model: in.Model, Effort: in.Effort, State: "started", Updated: at})
	case "wait", "wait_agent":
		var v struct{ Status map[string]json.RawMessage }
		if json.Unmarshal([]byte(b.Text), &v) != nil {
			return
		}
		for _, id := range slices.Sorted(maps.Keys(v.Status)) {
			if id == thread {
				continue
			}
			var state string
			var summary string
			if json.Unmarshal(v.Status[id], &state) != nil {
				var status map[string]string
				if json.Unmarshal(v.Status[id], &status) != nil || len(status) != 1 {
					continue
				}
				for key, value := range status {
					state, summary = key, value
				}
			}
			if subagentState(state) != "unknown" {
				b.addSubagent(workspaceSubagent{ID: subagentID("codex", id), State: state, Summary: summary, Updated: at})
			}
			if len(b.Subagents) >= maxWorkspaceSubagents {
				break
			}
		}
	}
}

func codexStoredActivity(thread, turn, id string, raw json.RawMessage, at int64) workspaceMessage {
	var event struct {
		Item struct {
			Kind, Model string
			Thread      string `json:"agent_thread_id"`
			Path        string `json:"agent_path"`
			Effort      string `json:"reasoning_effort"`
		}
	}
	if json.Unmarshal(raw, &event) != nil || event.Item.Thread == thread {
		return workspaceMessage{}
	}
	i := event.Item
	b := workspaceBlock{Kind: "tool", Name: "subAgentActivity", State: subagentState(i.Kind), ToolInput: providerText(i.Path, 200)}
	if i.Kind == "interacted" {
		i.Kind = ""
	}
	b.addSubagent(workspaceSubagent{ID: subagentID("codex", i.Thread), Title: i.Path, Model: i.Model, Effort: i.Effort, State: i.Kind, Updated: at})
	if len(b.Subagents) == 0 {
		return workspaceMessage{}
	}
	return providerMsg(thread+"/"+turn+"/"+id, "tool", at, b)
}
