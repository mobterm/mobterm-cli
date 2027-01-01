package cli

import (
	"encoding/json"
	"slices"
	"strconv"
	"time"
)

type workspaceTaskInput struct {
	Name, Agent, Task, Model, Effort, Description, Prompt string
	Steps                                                 []string
	SubagentType                                          string `json:"subagent_type"`
	Background                                            bool   `json:"run_in_background"`
}

// Project only a provider's named delegation tools and structured parameters.
// Never infer delegation from prose, a command line or a tool's text output.
func (b *workspaceBlock) delegation(agent, callID string, at int64) {
	if !nativeInteractionID(callID) || b.Kind != "tool" {
		return
	}
	switch agent {
	case "claude":
		if b.Name != "Agent" && b.Name != "Task" {
			return
		}
	case "pi":
		if b.Name != "subagent" {
			return
		}
	case "omp":
		if b.Name != "task" {
			return
		}
	case "antigravity":
		if b.Name != "invoke_subagent" {
			return
		}
	default:
		return
	}
	var input struct {
		workspaceTaskInput
		Tasks, Chain []workspaceTaskInput
	}
	if b.ToolInput != "" && json.Unmarshal([]byte(b.ToolInput), &input) != nil {
		return
	}
	items := []workspaceTaskInput{input.workspaceTaskInput}
	if (agent == "pi" || agent == "omp") && len(input.Tasks) > 0 {
		items = input.Tasks
	} else if agent == "pi" && len(input.Chain) > 0 {
		items = input.Chain
	}
	old := b.Subagents
	b.Subagents = nil
	for i, item := range items[:min(len(items), maxWorkspaceSubagents)] {
		state := b.State
		if state == "completed" && (item.Background || agent == "antigravity" || agent == "omp") {
			// An asynchronous launcher returning does not finish the child.
			state = "unknown"
		}
		if agent == "pi" {
			// A declined launch can complete with no children, and a failed
			// chain can stop early. Only per-child results establish outcomes.
			if state == "completed" || state == "failed" || (state == "running" && len(input.Chain) > 0 && i > 0) {
				state = "unknown"
			}
		}
		a := workspaceSubagent{ID: subagentID(agent, callID+"/"+strconv.Itoa(i)), State: state,
			Title: firstSubagentText(item.Description, item.Task, item.Prompt, item.Name, item.Agent, item.SubagentType),
			Model: item.Model, Effort: item.Effort, Updated: at}
		if a.Title == "" && len(item.Steps) != 0 {
			a.Title = item.Steps[0]
		}
		if i < len(old) && old[i].ID == a.ID {
			switch old[i].State {
			case "failed", "idle", "stopped":
				a = old[i]
			default:
				if agent == "claude" {
					// A tool result updates the launcher's state. Keep the
					// task's own progress, usage and full summary intact.
					a = old[i]
					a.State, a.Updated = state, at
				}
			}
		}
		b.addSubagent(a)
	}
}

// Pi extensions and OMP can expose child status in result.details. Keep only
// this small projection; child messages, stderr and tool internals stay local.
func (b *workspaceBlock) taskResults(agent, callID string, raw json.RawMessage, at int64) {
	if !(agent == "pi" && b.Name == "subagent" || agent == "omp" && b.Name == "task") || !nativeInteractionID(callID) || len(raw) == 0 {
		return
	}
	var v struct {
		Details struct {
			Results, Progress []struct {
				Agent, Task, Status, Model, ResolvedModel, ResolvedThinkingLevel string
				ExitCode, Index                                                  *int
				Aborted                                                          bool
			}
		}
	}
	if json.Unmarshal(raw, &v) != nil {
		return
	}
	var event workspaceBlock
	// OMP progress covers background and inline children. The results
	// array can contain just the inline subset.
	items := v.Details.Results
	if agent == "omp" && len(v.Details.Progress) > 0 {
		items = v.Details.Progress
	}
	for i, item := range items[:min(len(items), maxWorkspaceSubagents)] {
		if agent == "omp" && item.Index != nil {
			i = *item.Index
		}
		if item.Status == "" && item.ExitCode != nil {
			switch {
			case item.Aborted:
				item.Status = "aborted"
			case *item.ExitCode == 0:
				item.Status = "completed"
			default:
				item.Status = "failed"
			}
		}
		if item.Agent == "" || item.Task == "" || item.Status == "" || i < 0 || i >= maxWorkspaceSubagents {
			continue
		}
		event.addSubagent(workspaceSubagent{ID: subagentID(agent, callID+"/"+strconv.Itoa(i)),
			Title: item.Task, State: item.Status, Model: firstSubagentText(item.ResolvedModel, item.Model), Effort: item.ResolvedThinkingLevel, Updated: at})
	}
	b.applyChildResults(event.Subagents)
}

func (b *workspaceBlock) applyChildResults(results []workspaceSubagent) {
	if len(results) == 0 {
		return
	}
	if len(b.Subagents) == 0 {
		b.Subagents = results
		return
	}
	old := b.Subagents
	b.Subagents = nil
	for _, prior := range old {
		for _, result := range results {
			if result.ID == prior.ID {
				prior.State, prior.Updated = result.State, result.Updated
				prior.Model = firstSubagentText(result.Model, prior.Model)
				prior.Effort = firstSubagentText(result.Effort, prior.Effort)
				break
			}
		}
		b.addSubagent(prior)
	}
}

// Claude also reports shell tasks. Bind each system event to an existing
// Agent/Task invocation from this turn, never to an arbitrary task ID.
func (s *workspaceCLIStream) claudeTask(event string, data []byte) {
	var v struct {
		TaskID                       string `json:"task_id"`
		ToolID                       string `json:"tool_use_id"`
		Patch                        struct{ Status string }
		Description, Status, Summary string
		Usage                        struct {
			Total  int64 `json:"total_tokens"`
			Input  int64 `json:"input_tokens"`
			Output int64 `json:"output_tokens"`
		}
	}
	if json.Unmarshal(data, &v) != nil || !nativeInteractionID(v.TaskID) {
		return
	}
	if prior := s.claudeTasks[v.TaskID]; prior != "" {
		if v.ToolID != "" && v.ToolID != prior {
			return
		}
		v.ToolID = prior
	}
	if !nativeInteractionID(v.ToolID) {
		return
	}
	for i := len(s.out.Messages) - 1; i >= 0; i-- {
		m := s.out.Messages[i]
		for j, b := range m.Blocks {
			if b.ToolID != v.ToolID || len(b.Subagents) != 1 || b.Name != "Agent" && b.Name != "Task" {
				continue
			}
			a := b.Subagents[0]
			switch event {
			case "task_started", "task_progress":
				if a.State == "idle" || a.State == "stopped" || a.State == "failed" {
					return
				}
				a.State = "working"
				if event == "task_progress" && v.Description != "" {
					a.Summary, a.Partial, a.result, a.ResultID = v.Description, false, "", ""
				}
			case "task_notification", "task_updated":
				a.State = subagentState(firstSubagentText(v.Patch.Status, v.Status))
				if a.State == "unknown" {
					return
				}
				if v.Summary != "" {
					a.Summary, a.Partial, a.result, a.ResultID = v.Summary, false, "", ""
				}
			default:
				return
			}
			if s.claudeTasks == nil {
				s.claudeTasks = make(map[string]string)
			}
			if len(s.claudeTasks) < workspaceTurnLimit {
				s.claudeTasks[v.TaskID] = v.ToolID
			}
			if v.Usage.Input > 0 || v.Usage.Output > 0 || v.Usage.Total > 0 {
				a.Usage = &workspaceUsage{Input: max(v.Usage.Input, 0), Output: max(v.Usage.Output, 0), Total: max(v.Usage.Total, 0)}
			}
			a.Title = firstSubagentText(a.Title, v.Description)
			a.Updated = time.Now().Unix()
			b.Subagents = nil
			b.addSubagent(a)
			m.Blocks = slices.Clone(m.Blocks)
			m.Blocks[j] = b
			s.out.Messages[i] = m
			if s.emit != nil {
				s.emit(m)
			}
			return
		}
	}
}
