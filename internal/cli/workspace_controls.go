package cli

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// These handles are regenerated from the live provider, never from transcript
// tool outputs. A child history handle cannot stop a child or enter its shell.
type workspaceTaskControl struct {
	Observation string              `json:"observation_id,omitempty"`
	ID          string              `json:"id"`
	Kind        string              `json:"kind"`
	Title       string              `json:"title"`
	State       string              `json:"state"`
	StopID      string              `json:"stop_id,omitempty"`
	History     []workspaceTaskLine `json:"history,omitempty"`
}

type workspaceTaskLine struct {
	BodyID  string `json:"body_id,omitempty"`
	body    string
	Partial bool   `json:"partial,omitempty"`
	Role    string `json:"role"`
	Text    string `json:"text"`
}

func (r *workspaceRow) taskActions(w workspaceSession) []string {
	if r.Closed || !validConversationID(w.Agent, r.NativeID) {
		return nil
	}
	// Only an active daemon turn or a loaded app-server thread can supply
	// actionable child and background-terminal identifiers.
	if w.Agent == "codex" && (r.Active != "" || w.Source == "external" &&
		(slices.Contains(w.Actions, "interrupt") || w.State == "idle" && !w.TextOnly && slices.Contains(w.Actions, "reply"))) {
		return []string{"task_list", "task_history", "stop_task"}
	}
	if r.Active == "" && r.mayHaveTerminal() && w.Source == "external" && !slices.Contains(w.Actions, "interrupt") &&
		(w.State == "working" || w.Agent == "codex" && w.TextOnly && w.State == "idle") {
		return []string{"terminal_interrupt_target", "interrupt_terminal"}
	}
	return nil
}

func (srv *agentSessionService) controlWorkspaceTask(ctx context.Context, q workspaceRequestFrame, r *workspaceRow) workspaceReceipt {
	if !workspaceProjectRoot(r) || r.Closed {
		return q.result("failed", "target_unverified")
	}
	if q.Action == "terminal_interrupt_target" || q.Action == "interrupt_terminal" {
		return srv.controlTerminalInterrupt(ctx, q, r)
	}
	w := r.native()
	if w.Agent != "codex" || !workspaceBindingMatches(w, r.Project) {
		return q.result("failed", "target_unverified")
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	q.taskResults = make(chan []workspaceTaskControl, 1)
	q.taskRun = r.Active
	var err error
	if r.Active != "" {
		run := currentWorkspaceRun(w)
		if run == nil {
			return q.result("failed", "session_changed")
		}
		_, err = run.act(ctx, w, q)
	} else {
		c, e := openWorkspaceCodex(ctx)
		if e != nil {
			return q.result("failed", "agent_unavailable")
		}
		defer c.close()
		t, e := c.thread(ctx, w.NativeID, false)
		if e != nil || (t.Status.Type != "active" && t.Status.Type != "idle") || t.Path != w.Storage || t.currentRow(ctx, c).Binding != w.Binding || !c.current(ctx) {
			return q.result("failed", "session_changed")
		}
		err = c.handleTask(workspaceDelivery{ctx: ctx, frame: q}, w, func(method string, params, result any) error { return c.call(ctx, method, params, result) })
	}
	if err != nil {
		if q.Action == "stop_task" && (errors.Is(err, errProviderUnknown) || ctx.Err() != nil) {
			return q.result("unknown", "outcome_unknown")
		}
		return q.result("failed", safeCode(err.Error()))
	}
	if q.Action == "stop_task" {
		return q.result("accepted", "")
	}
	out := q.result("completed", "")
	select {
	case out.Tasks = <-q.taskResults:
		if q.Action == "task_history" && len(out.Tasks) == 1 && out.Tasks[0].ID == q.TaskID {
			for i, line := range out.Tasks[0].History {
				if line.body == "" {
					continue
				}
				blob := cacheWorkspaceBlock(srv.store, w, workspaceBlock{Name: "reply.md", MIME: "text/markdown", Data: []byte(line.body)})
				line.body = ""
				line.BodyID = blob.Attachment
				line.Partial = line.BodyID == ""
				out.Tasks[0].History[i] = line
			}
		}
	default:
		return q.result("failed", "target_unverified")
	}
	return out
}

// A provider read can span another client closing the chat or advancing a
// queue. The operation must still own the original claim at dispatch.
func currentTaskClaim(ctx context.Context, q workspaceRequestFrame, w workspaceSession) bool {
	srv, ok := ctx.Value(sessionServiceKey{}).(*agentSessionService)
	gate, authorized := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok || !authorized || !srv.workspaceAllowed(ctx, q) {
		return false
	}
	idx, err := srv.loadWorkspace(q)
	row, claim := idx.Rows[q.SessionID], idx.Claims[q.Operation]
	return err == nil && row != nil && !row.Closed && row.Stamp == q.Operation && row.NativeID == w.NativeID &&
		row.Session.Agent == w.Agent && row.Session.Directory == w.Directory && workspaceProjectRoot(row) &&
		row.Active == q.taskRun && row.Binding == w.Binding && row.Storage == w.Storage && claim.SessionID == q.SessionID &&
		claim.Epoch == srv.runtime.Epoch && claim.Binding == accessBinding(gate.Pair) && claim.State == "unknown"
}

type workspaceTaskRPC func(method string, params, result any) error

func (c *workspaceCodex) handleTask(d workspaceDelivery, session workspaceSession, rpc func(method string, params, result any) error) error {
	q := d.frame
	if q.SessionID != session.ID || !validConversationID("codex", session.NativeID) {
		return errProviderChanged
	}
	run := q.taskRun
	if run == "" {
		if session.Source != "external" || c.peerPID <= 1 || c.peerBirth == "" {
			return errProviderChanged
		}
		run = strconv.Itoa(c.peerPID) + "/" + c.peerBirth
	}
	scope := strings.Join([]string{"workspace/task/1", q.Pair, q.SessionID, run, session.NativeID, session.Binding}, "\x00")
	tasks, err := codexTasks(rpc, session, q, scope, func() error {
		if err := workspaceBeforeNative(d.ctx); err != nil {
			return err
		}
		if !currentTaskClaim(d.ctx, q, session) || !c.current(d.ctx) || !workspaceBindingMatches(session, conversationWorkspace(session.Directory)) {
			return errProviderChanged
		}
		return nil
	})
	if err == nil && q.Action != "stop_task" {
		q.taskResults <- tasks
	}
	return err
}

type codexBackgroundTerminal struct {
	ItemID, ProcessID, Command, Cwd string
}

// Codex 0.180 can project the child ID in sessionId for thread/list,
// whereas thread/read reports the shared root. In that case require the
// spawn provenance as well. Neither form alone permits a mutation.
func directCodexChild(w workspaceSession, t workspaceThread) bool {
	if !validConversationID("codex", t.ID) || t.ID == w.NativeID || t.ParentThreadID != w.NativeID || t.Cwd != w.Directory {
		return false
	}
	if t.SessionID == w.NativeID {
		return true
	}
	var source struct {
		SubAgent struct {
			Spawn struct {
				Parent string `json:"parent_thread_id"`
			} `json:"thread_spawn"`
		}
	}
	return t.SessionID == t.ID && json.Unmarshal(t.Source, &source) == nil && source.SubAgent.Spawn.Parent == w.NativeID
}

func codexTasks(rpc workspaceTaskRPC, w workspaceSession, q workspaceRequestFrame, scope string, before func() error) ([]workspaceTaskControl, error) {
	var processes struct{ Data []codexBackgroundTerminal }
	var tasks []workspaceTaskControl
	processesOK := q.Action != "task_history" && rpc("thread/backgroundTerminals/list", map[string]any{"threadId": w.NativeID, "limit": 32}, &processes) == nil
	if processesOK {
		seen := map[string]int{}
		for _, p := range processes.Data {
			seen[p.ProcessID]++
		}
		for _, p := range processes.Data[:min(len(processes.Data), 32)] {
			if seen[p.ProcessID] != 1 || !nativeInteractionID(p.ItemID) || !nativeInteractionID(p.ProcessID) || p.Command == "" {
				continue
			}
			raw, _ := json.Marshal(p)
			id := digest(scope + "/command/" + string(raw))
			stop := digest(scope + "/terminate/" + id)
			if q.Action == "stop_task" && q.TaskID == stop {
				if err := before(); err != nil {
					return nil, err
				}
				var result struct{ Terminated *bool }
				if rpc("thread/backgroundTerminals/terminate", map[string]string{"threadId": w.NativeID, "processId": p.ProcessID}, &result) != nil || result.Terminated == nil {
					return nil, errProviderUnknown
				}
				if !*result.Terminated {
					return nil, errProviderChanged
				}
				return nil, nil
			}
			tasks = append(tasks, workspaceTaskControl{ID: id, Kind: "command", Title: providerText(p.Command, 512), State: "working", StopID: stop})
		}
	}
	var children struct{ Data []workspaceThread }
	err := rpc("thread/list", map[string]any{"parentThreadId": w.NativeID, "sourceKinds": []string{"subAgentThreadSpawn", "subAgent"}, "cwd": w.Directory, "limit": 32}, &children)
	if err != nil && (!processesOK || q.Action != "task_list") {
		return nil, errProviderUnavailable
	}
	seen := map[string]bool{}
	for _, t := range children.Data[:min(len(children.Data), 32)] {
		// Older hosts can ignore a filter. Require native parent and session
		// evidence on every row and never accept an arbitrary thread ID as input.
		if !directCodexChild(w, t) || seen[t.ID] {
			continue
		}
		seen[t.ID] = true
		id := digest(scope + "/child/" + t.ID)
		if q.Action != "task_list" {
			if q.Action == "task_history" && q.TaskID != id || q.Action == "stop_task" && !strings.HasPrefix(q.TaskID, id[:32]) {
				continue
			}
			var detail struct{ Thread workspaceThread }
			if rpc("thread/read", map[string]string{"threadId": t.ID}, &detail) != nil || detail.Thread.ID != t.ID || !directCodexChild(w, detail.Thread) {
				return nil, errProviderChanged
			}
			t = detail.Thread
		}
		child := workspaceTaskControl{ID: id, Observation: subagentID("codex", t.ID), Kind: "child", State: "unknown", Title: providerText(firstSubagentText(t.Name, t.Preview), 512)}
		switch t.Status.Type {
		case "active":
			child.State = "working"
			if slices.Contains(t.Status.ActiveFlags, "waitingOnApproval") || slices.Contains(t.Status.ActiveFlags, "waitingOnUserInput") {
				child.State = "waiting"
			}
		case "idle":
			child.State = "idle"
		case "systemError":
			child.State = "failed"
		}
		if q.Action == "task_list" {
			tasks = append(tasks, child)
			continue
		}
		var page struct{ Data []workspaceTurn }
		args := map[string]any{"threadId": t.ID, "limit": 4, "itemsView": "full", "sortDirection": "desc", "deferImages": true}
		if q.Action == "stop_task" {
			args["limit"], args["itemsView"] = 1, "notLoaded"
		}
		if rpc("thread/turns/list", args, &page) != nil {
			return nil, errProviderUnavailable
		}
		if t.Status.Type == "active" && len(page.Data) > 0 && page.Data[0].Status == "inProgress" && nativeInteractionID(page.Data[0].ID) {
			child.StopID = id[:32] + digest(id + "/interrupt/" + page.Data[0].ID)[:32]
		}
		if q.Action == "stop_task" {
			if child.StopID == "" || child.StopID != q.TaskID {
				return nil, errProviderChanged
			}
			if err := before(); err != nil {
				return nil, err
			}
			if err := rpc("turn/interrupt", map[string]string{"threadId": t.ID, "turnId": page.Data[0].ID}, nil); err != nil {
				if errors.Is(err, errProviderChanged) {
					return nil, errProviderChanged
				}
				return nil, errProviderUnknown
			}
			return nil, nil
		}
		child.History = codexTaskHistory(page.Data)
		return []workspaceTaskControl{child}, nil
	}
	if q.Action != "task_list" {
		return nil, errProviderChanged
	}
	return tasks, nil
}

// A bounded text-only projection. Do not hydrate media, nested prompts, paths,
// tool data or controls using a delegated thread's transcript.
func codexTaskHistory(turns []workspaceTurn) []workspaceTaskLine {
	var lines []workspaceTaskLine
	remaining := 48 << 10
	for _, turn := range turns {
		for _, raw := range slices.Backward(turn.Items) {
			var item struct {
				Type, Text string
				Content    []struct{ Type, Text string }
			}
			if json.Unmarshal(raw, &item) != nil {
				continue
			}
			role, text := "assistant", item.Text
			switch item.Type {
			case "agentMessage", "plan":
			case "userMessage":
				var content []string
				for _, v := range item.Content {
					if v.Type == "text" {
						content = append(content, v.Text)
					}
				}
				role, text = "user", strings.Join(content, "\n")
			default:
				continue
			}
			var body string
			partial := len(text) > 8192
			if partial && role == "assistant" && len(text) <= 512<<10 {
				body = cleanTerminalText(text)
			}
			text = providerText(text, 8192)
			if text == "" {
				continue
			}
			line := workspaceTaskLine{Role: role, Text: text, Partial: partial, body: body}
			data, _ := json.Marshal(line)
			cost := len(data)
			if body != "" {
				cost += len(`,"body_id":""`) + 64
			}
			if remaining < cost || len(lines) >= 32 {
				slices.Reverse(lines)
				return lines
			}
			remaining -= cost
			lines = append(lines, line)
		}
	}
	slices.Reverse(lines)
	return lines
}
