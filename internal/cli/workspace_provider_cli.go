package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

func workspaceCLIInput(session workspaceSession, q workspaceRequestFrame) ([]string, []byte, error) {
	agent := session.Agent
	args := conversationArgs(agent, session.NativeID)
	text, files, err := workspaceTurnFiles(q, agent)
	if err != nil {
		return nil, nil, err
	}
	prompt := []byte(text)
	switch agent {
	case "claude":
		args = []string{"--print", "--output-format", "stream-json", "--input-format", "stream-json", "--verbose", "--include-partial-messages", "--permission-prompt-tool", "stdio"}
		if session.NativeID != "" {
			args = append(args, "--resume", session.NativeID)
		}
		content := []any{map[string]string{"type": "text", "text": text}}
		for _, b := range files {
			content = append(content, map[string]any{"type": b.Kind, "source": map[string]string{"type": "base64", "media_type": b.MIME, "data": base64.StdEncoding.EncodeToString(b.Data)}})
		}
		payload, err := json.Marshal(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}, "parent_tool_use_id": nil})
		if err != nil || len(payload) > 32<<20 {
			return nil, nil, errProviderInvalid
		}
		prompt = append(payload, '\n')
	case "pi":
		args, prompt, err = workspacePiInput(session, q, text, files)
		if err != nil {
			return nil, nil, err
		}
	case "opencode":
		for _, b := range files {
			args = append(args, "--file", b.Path)
		}
	default:
		return nil, nil, errProviderAction
	}
	if q.Model != "" {
		args = append(args, "--model", q.Model)
	}
	extra, err := workspaceCLIModelArgs(agent, q)
	if err != nil {
		return nil, nil, err
	}
	return append(args, extra...), prompt, nil
}

func runWorkspaceCLI(ctx context.Context, s Store, session workspaceSession, q workspaceRequestFrame, emit func(workspaceMessage)) (workspaceProviderResult, error) {
	if workspaceUsesACP(session.Agent) {
		out, err := runWorkspaceACP(ctx, s, session, q, emit)
		if session.Agent != "opencode" || !errors.Is(err, errWorkspaceACPUnavailable) {
			return out, err
		}
	}
	if session.Agent != "pi" {
		return execWorkspaceCLI(ctx, s, session, q, emit, nil)
	}
	out, err := execWorkspaceCLI(ctx, s, session, q, emit, newWorkspacePiRPC(s, q, true))
	// A failed extension handshake occurs strictly before any prompt.
	if errors.Is(err, errWorkspacePiGate) {
		return execWorkspaceCLI(ctx, s, session, q, emit, newWorkspacePiRPC(s, q, false))
	}
	return out, err
}

func execWorkspaceCLI(ctx context.Context, s Store, session workspaceSession, q workspaceRequestFrame, emit func(workspaceMessage), pi *workspacePiRPC) (workspaceProviderResult, error) {
	out := workspaceProviderResult{Session: session}
	args, prompt, err := workspaceCLIInput(session, q)
	if err != nil {
		return out, err
	}
	launcher, ok := conversationLauncher(ctx, session.Agent)
	if !ok {
		return out, errProviderUnavailable
	}
	if session.NativeID != "" && session.Storage != "" {
		if hasWorkspaceOwner(s, session) {
			return out, errors.New("session_busy")
		}
		if !workspaceBindingMatches(session, conversationWorkspace(session.Directory)) {
			return out, errProviderChanged
		}
	}
	run, end, err := newWorkspaceRun(session)
	if err != nil {
		return out, err
	}
	defer end()
	if pi != nil {
		defer pi.close()
		args = pi.args(args)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, launcher.executable, append(launcher.args, args...)...)
	cmd.Env = workspaceCLIEnvironment(s, session, launcher)
	cmd.Dir = session.Directory
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return out, errProviderUnavailable
	}
	defer stdout.Close()
	var control io.WriteCloser
	if session.Agent == "claude" || pi != nil {
		control, err = cmd.StdinPipe()
		if err != nil {
			return out, errProviderUnavailable
		}
		defer control.Close()
	} else {
		cmd.Stdin = bytes.NewReader(prompt)
	}
	if err := workspaceBeforePrompt(ctx); err != nil {
		return out, err
	}
	if cmd.Start() != nil {
		return out, errProviderUnavailable
	}
	completed := false
	defer func() {
		if !completed {
			cancel()
			_ = cmd.Wait()
		}
	}()
	events := make(chan []byte)
	go func() {
		defer close(events)
		scan := bufio.NewScanner(io.LimitReader(stdout, 64<<20))
		scan.Buffer(make([]byte, 64<<10), workspaceCodexFrameLimit)
		for scan.Scan() {
			if len(bytes.TrimSpace(scan.Bytes())) == 0 {
				continue
			}
			select {
			case events <- bytes.Clone(scan.Bytes()):
			case <-ctx.Done():
				return
			}
		}
		if scan.Err() != nil {
			select {
			case events <- nil:
			case <-ctx.Done():
			}
		}
	}()
	var awaitingClaude <-chan time.Time
	if pi != nil {
		if json.NewEncoder(control).Encode(map[string]string{"id": q.Operation + "/state", "type": "get_state"}) != nil {
			return out, errProviderUnknown
		}
	} else if q.Options != nil {
		if _, err := io.WriteString(control, claudeModelRequest); err != nil {
			return out, errProviderUnavailable
		}
		awaitingClaude = time.After(15 * time.Second)
	} else {
		// OpenCode receives its stdin from cmd.Start. Claude without
		// negotiated options accepts its prompt on the control pipe.
		if control != nil {
			if _, err = control.Write(prompt); err != nil {
				return out, errProviderUnknown
			}
		}
		workspacePromptSubmitted(ctx)
	}
	state := workspaceCLIStream{out: &out, emit: emit, run: run, operation: q.Operation}
	for {
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-awaitingClaude:
			return out, errProviderUnavailable
		case d := <-run.deliver:
			if err := workspaceBeforeNative(d.ctx); err != nil {
				d.done <- err
				continue
			}
			if d.frame.Action == "interrupt" {
				if pi != nil {
					d.done <- pi.interrupt(&state, control, cancel)
					continue
				}
				cancel()
				d.done <- nil
				return out, context.Canceled
			}
			if control == nil {
				d.done <- errProviderAction
				continue
			}
			v, err := run.take(d.frame)
			if err == nil && json.NewEncoder(control).Encode(v) != nil {
				err = errProviderUnknown
			}
			d.done <- err
		case data, ok := <-events:
			if !ok {
				if control != nil {
					control.Close()
				}
				// EOF without a provider completion cannot prove delivery.
				if !state.finished || out.Session.NativeID == "" {
					return out, errProviderUnknown
				}
				completed = true
				if cmd.Wait() != nil {
					return out, errProviderUnknown
				}
				if pi != nil && pi.storage != "" && out.Session.Storage == "" {
					if path, err := filepath.EvalSymlinks(pi.storage); err == nil {
						if record, err := inspectWorkspaceFile("pi", path); err == nil && record.NativeID == out.Session.NativeID && record.Directory == session.Directory {
							out.Session.Storage = path
						}
					}
				}
				// Failed and interrupted turns also persist out.Session. Commit
				// the model and its options together only after a clean exit.
				if q.Model == "" {
					q.Model = state.model
				}
				return finishWorkspaceCLI(out, q)
			}
			if awaitingClaude != nil {
				status, ok := workspaceClaudeInit(data)
				if !ok {
					var msg struct{ Type string }
					if json.Unmarshal(data, &msg) == nil && msg.Type == "system" {
						continue
					}
					return out, errProviderUnavailable
				}
				if !status.accepts(q) {
					return out, errProviderInvalid
				}
				if err := workspaceBeforePrompt(ctx); err != nil {
					return out, err
				}
				if _, err = control.Write(prompt); err != nil {
					return out, errProviderUnknown
				}
				workspacePromptSubmitted(ctx)
				awaitingClaude = nil
				continue
			}
			if pi != nil {
				err = pi.receive(ctx, &state, data, prompt, control)
			} else {
				err = state.consume(data)
			}
			if err != nil {
				return out, err
			}
			if control != nil && state.finished {
				control.Close()
			}
		}
	}
}

type workspaceCLIStream struct {
	out         *workspaceProviderResult
	emit        func(workspaceMessage)
	run         *workspaceRun
	operation   string
	model       string
	finished    bool
	partial     providerStreamBody
	preview     string
	last        time.Time
	sequence    int
	positions   map[string]int
	claudeTasks map[string]string
}

func (s *workspaceCLIStream) publish(m workspaceMessage) {
	if m.ID == "" || len(m.Blocks) == 0 || m.Role == "user" {
		return
	}
	if (s.out.Session.Agent == "claude" || s.out.Session.Agent == "pi") && m.Role == "assistant" {
		for i := range m.Blocks {
			b := &m.Blocks[i]
			b.delegation(s.out.Session.Agent, b.ToolID, m.Created)
			if len(b.Subagents) > 0 && b.State == "" {
				b.Subagents[0].State = "working"
			}
		}
	}
	if m.Usage != nil {
		s.out.Session.Usage = m.Usage
	}
	if s.positions == nil {
		s.positions = make(map[string]int)
	}
	if pos, ok := s.positions[m.ID]; ok {
		// A completion may carry only the result of the original call.
		previous := s.out.Messages[pos]
		for i, b := range m.Blocks {
			if b.Kind != "tool" || i >= len(previous.Blocks) {
				continue
			}
			old := previous.Blocks[i]
			if old.Kind == "tool" && old.Name == b.Name && old.ToolID == b.ToolID {
				if b.ToolInput == "" {
					m.Blocks[i].ToolInput = old.ToolInput
				}
				if b.Cwd == "" {
					m.Blocks[i].Cwd = old.Cwd
				}
				if b.Server == "" {
					m.Blocks[i].Server = old.Server
				}
				if b.Name == "commandExecution" {
					m.Created = previous.Created
				}
			}
		}
		s.out.Messages[pos] = m
	} else {
		s.sequence++
		s.positions[m.ID] = len(s.out.Messages)
		s.out.Messages = append(s.out.Messages, m)
		if len(s.out.Messages) > workspaceTurnLimit {
			s.out.Messages = trimWorkspaceTurn(s.out.Messages)
			clear(s.positions)
			for i, v := range s.out.Messages {
				s.positions[v.ID] = i
			}
		}
	}
	if s.emit != nil {
		s.emit(m)
	}
}

// Claude and Pi can interleave several tool calls with prose in one
// assistant message. Revise the original block, keeping published slices
// immutable and leaving its usage, ID and position intact.
func (s *workspaceCLIStream) updateTool(event workspaceBlock, media []workspaceBlock) {
	for i := len(s.out.Messages) - 1; i >= 0; i-- {
		m := s.out.Messages[i]
		for j, b := range m.Blocks {
			if b.Kind != "tool" || b.ToolID != event.ToolID {
				continue
			}
			if b.State == "completed" || b.State == "failed" {
				return
			}
			if event.ToolInput != "" {
				b.ToolInput = event.ToolInput
			}
			b.State, b.Text = event.State, event.Text
			if event.Cwd != "" {
				b.Cwd = providerText(event.Cwd, 2048)
			}
			b.DurationMS, b.ExitCode = event.DurationMS, event.ExitCode
			b.delegation(s.out.Session.Agent, b.ToolID, time.Now().Unix())
			if s.out.Session.Agent == "pi" && b.Name == event.Name {
				b.applyChildResults(event.Subagents)
			}
			m.Blocks = append(slices.Clone(m.Blocks), media...)
			m.Blocks[j] = b
			// A late result must not roll back the session's latest usage.
			s.out.Messages[i] = m
			if s.emit != nil {
				s.emit(m)
			}
			return
		}
	}
	// Only Pi's native execution events identify a standalone call. Never
	// promote an unpaired Claude user-wrapped result into a message.
	if event.Name != "" {
		if len(event.Subagents) == 0 {
			event.delegation(s.out.Session.Agent, event.ToolID, time.Now().Unix())
		}
		s.publish(providerMsg(s.operation+"/tool/"+event.ToolID, "tool", 0, append([]workspaceBlock{event}, media...)...))
	}
}

func (s *workspaceCLIStream) key() string {
	return fmt.Sprintf("%s/%d", s.operation, s.sequence)
}

// Subsequent tool events can advance the stream before the provider closes
// this assistant message. Keep the preview's identity through that boundary.
func (s *workspaceCLIStream) finishText() string {
	key := s.preview
	s.preview, s.partial, s.last = "", providerStreamBody{}, time.Time{}
	if key == "" {
		return s.key()
	}
	return key
}

func (s *workspaceCLIStream) delta(text string) {
	if text == "" || s.emit == nil {
		return
	}
	s.partial.write(text)
	if time.Since(s.last) < 150*time.Millisecond {
		return
	}
	s.last = time.Now()
	if s.preview == "" {
		s.preview = s.key() + "/preview"
	}
	s.emit(providerMsg(s.preview, "assistant", 0, s.partial.markdown()))
}

func (s *workspaceCLIStream) consume(data []byte) error {
	var e struct {
		Type, ID, Subtype, SessionID, Model string
		Session                             string  `json:"session_id"`
		ParentToolID                        string  `json:"parent_tool_use_id"`
		Error                               bool    `json:"is_error"`
		Cost                                float64 `json:"total_cost_usd"`
		Usage                               struct {
			Input  int64 `json:"input_tokens"`
			Output int64 `json:"output_tokens"`
		}
		Message json.RawMessage
		Part    workspaceOpenPart
		Event   struct {
			Type  string
			Delta struct{ Type, Text string }
		}

		RequestID string `json:"request_id"`
		Result    json.RawMessage
	}
	if json.Unmarshal(data, &e) != nil {
		return errProviderUnknown
	}
	w := &s.out.Session
	bind := func(id string) bool {
		if !validConversationID(w.Agent, id) || w.NativeID != "" && id != w.NativeID {
			return false
		}
		if w.NativeID == "" {
			w.NativeID = id
			if w.onBind != nil {
				w.onBind(*w)
			}
		}
		return true
	}
	// A child stream cannot bind, end or fail the parent, replace its
	// preview or contribute to the parent token accounting.
	if w.Agent == "claude" && e.ParentToolID != "" && (e.Type == "assistant" || e.Type == "user" || e.Type == "stream_event" || e.Type == "result" || e.Type == "error") {
		return nil
	}
	if e.Type == "error" || e.Error {
		if w.NativeID != "" && ((w.Agent == "claude" && w.NativeID == e.Session) || (w.Agent == "opencode" && w.NativeID == e.SessionID && (e.Part.SessionID == "" || e.Part.SessionID == w.NativeID))) {
			var detail struct {
				Errors []string
				Error  struct {
					Message string
					Data    struct{ Message string }
				}
			}
			if json.Unmarshal(data, &detail) == nil {
				message := strings.Join(detail.Errors, "\n")
				if message == "" {
					message = detail.Error.Message
				}
				if message == "" {
					message = detail.Error.Data.Message
				}
				s.publish(providerFailure(s.operation, 0, false, message))
			}
		}
		return errors.New("turn_failed")
	}
	switch w.Agent {
	case "claude":
		if e.Session != "" && !bind(e.Session) {
			return errProviderUnknown
		}
		switch e.Type {
		case "system":
			if w.NativeID != "" && e.Session == w.NativeID && strings.HasPrefix(e.Subtype, "task_") {
				s.claudeTask(e.Subtype, data)
			}
			if e.Subtype == "init" && e.Model != "" {
				s.model = providerText(e.Model, 128)
			}
		case "control_request":
			p, ok := workspaceClaudeRequest(w.NativeID, s.operation, data)
			if !ok {
				return errProviderAction
			}
			s.run.add(p)
		case "control_cancel_request":
			id, _ := json.Marshal(e.RequestID)
			s.run.resolved(id)
		case "stream_event":
			if e.Event.Delta.Type == "text_delta" && w.NativeID != "" {
				s.delta(e.Event.Delta.Text)
			}
		case "user":
			if w.NativeID == "" {
				break
			}
			update := func(event workspaceBlock) { s.updateTool(event, nil) }
			m, media := providerConversationParts(s.key(), e.Message, 0, update)
			if m.Role == "tool" {
				s.publish(m)
			}
			s.publish(media)
		case "assistant":
			if w.NativeID == "" {
				return errProviderUnknown
			}
			s.publish(providerConversationMessage(s.finishText(), e.Message, 0, nil))
		case "result":
			if s.finished || !bind(e.Session) || e.Subtype != "" && e.Subtype != "success" {
				return errProviderUnknown
			}
			s.finished = true
			if e.Usage.Input+e.Usage.Output > 0 || e.Cost > 0 {
				w.Usage = &workspaceUsage{Input: e.Usage.Input, Output: e.Usage.Output, CostUSD: e.Cost}
			}
			var text string
			if json.Unmarshal(e.Result, &text) == nil && text != "" {
				// A tool-only stream can still carry its answer in the
				// terminal result. Avoid duplicating an existing reply.
				at, previous := latestWorkspaceReply(s.out.Messages)
				block := providerTextBlock("assistant", text)
				if s.preview != "" || previous == "" || at < len(s.out.Messages)-1 && previous != block.Text {
					s.publish(providerMsg(s.finishText(), "assistant", 0, block))
				}
			}
		}
	case "opencode":
		if !bind(e.SessionID) || e.Part.SessionID != "" && e.Part.SessionID != w.NativeID {
			return errProviderUnknown
		}
		if e.Type == "step_start" {
			s.finished = false
		}
		if e.Type == "step_finish" {
			s.finished = true
			u := e.Part.Tokens
			if u.Input+u.Output > 0 || e.Part.Cost > 0 {
				w.Usage = &workspaceUsage{Input: u.Input, Output: u.Output, Context: u.Total, CostUSD: e.Part.Cost}
			}
		}
		if e.Type == "text" || e.Type == "tool_use" || e.Type == "file" {
			key, role := s.key(), "assistant"
			if e.Part.Type == "tool" {
				role = "tool"
				if nativeInteractionID(e.Part.ID) {
					key = s.operation + "/tool/" + e.Part.ID
				}
			}
			s.publish(providerMsg(key, role, 0, workspaceOpenBlock(role, e.Part)...))
		}
	}
	return nil
}

func workspaceClaudeRequest(session, operation string, raw []byte) (workspacePending, bool) {
	var p workspacePending
	var e struct {
		RequestID string `json:"request_id"`
		Request   struct {
			Subtype  string
			ToolName string `json:"tool_name"`
			Input    json.RawMessage
		}
	}
	if !validConversationID("claude", session) || len(raw) > 32<<10 || !uniqueJSONKeys(raw) || json.Unmarshal(raw, &e) != nil ||
		!nativeInteractionID(e.RequestID) || e.Request.Subtype != "can_use_tool" || !nativeInteractionID(e.Request.ToolName) {
		return p, false
	}
	id, _ := json.Marshal(e.RequestID)
	r := workspaceRequest{ID: digest(session + "/" + operation + "/" + string(raw)), Kind: "approval", Title: "Claude Code · " + e.Request.ToolName, Actions: []string{"allow_once", "deny"}}
	var spec InteractionSpec
	if e.Request.ToolName == "AskUserQuestion" {
		var err error
		spec, err = claudeQuestionSpec(e.Request.Input)
		if err != nil {
			return p, false
		}
		r.Kind, r.Actions = "question", []string{"answer", "cancel"}
		for _, f := range spec.Fields {
			field := workspaceField{Type: "select", ID: f.ID, Label: f.Label, Required: true}
			if f.Type == "multiselect" {
				field.Type = f.Type
			} else if f.Custom {
				field.Type = "text"
			}
			for _, o := range f.Options {
				field.Options = append(field.Options, o.Label)
			}
			if f.Description != "" {
				r.Detail += f.Description + "\n"
			}
			r.Fields = append(r.Fields, field)
		}
	} else if e.Request.ToolName == "ExitPlanMode" {
		// Permission changes must not travel behind an incomplete plan. This
		// response never echoes a list of session-wide prompt grants.
		r.Kind = "plan"
		var plan struct {
			Plan string `json:"plan"`
		}
		if interactionJSON(e.Request.Input, &plan) != nil || strings.TrimSpace(plan.Plan) == "" || plan.Plan != cleanTerminalText(plan.Plan) {
			r.Actions = []string{"deny"}
			r.Detail = "Cannot verify a complete plan without additional permissions."
		} else {
			r.Detail = plan.Plan
		}
	} else {
		var input map[string]json.RawMessage
		if json.Unmarshal(e.Request.Input, &input) != nil || len(input) == 0 {
			return p, false
		}
		r.Detail = string(e.Request.Input)
	}
	if body, err := json.Marshal(r); err != nil || len(body) > 32<<10 || cleanTerminalText(r.Detail) != r.Detail || cleanTerminalText(r.Title) != r.Title {
		return p, false
	}
	p = workspacePending{request: r, rpcID: id, response: func(q workspaceRequestFrame) (any, error) {
		if q.RequestID != r.ID || !slices.Contains(r.Actions, q.Decision) {
			return nil, errProviderChanged
		}
		var updated any = e.Request.Input
		if q.Decision == "answer" {
			response, _ := json.Marshal(map[string]any{"answers": q.Answers})
			payload, err := claudeQuestionOutput(spec, InteractionDecision{Action: "answer", ResponseJSON: string(response)})
			if err != nil {
				return nil, errProviderInvalid
			}
			updated = payload.(map[string]any)["hookSpecificOutput"].(map[string]any)["updatedInput"]
		} else if len(q.Answers) != 0 {
			return nil, errProviderInvalid
		}
		reply := map[string]any{"behavior": "deny", "message": "The user declined this request."}
		if q.Decision == "allow_once" || q.Decision == "answer" {
			reply = map[string]any{"behavior": "allow", "updatedInput": updated}
		}
		return map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": e.RequestID, "response": reply}}, nil
	}}
	return p, true
}

func finishWorkspaceCLI(out workspaceProviderResult, q workspaceRequestFrame) (workspaceProviderResult, error) {
	out.Session.Binding = workspaceProviderBinding(out.Session, conversationWorkspace(out.Session.Directory))
	if out.Session.Binding == "" {
		return out, errProviderUnknown
	}
	out.Session.State, out.State = "idle", "completed"
	out.Session.Actions = []string{"reply"}
	out.Session.Updated = time.Now().Unix()
	out.Session.Revision = digest(out.Session.Binding + "/" + q.Operation)
	if q.Model != "" {
		out.Session.Model, out.Session.Options = q.Model, q.Options
	}
	out.summarizeReply()
	return out, nil
}

// Tool calls and media can appear before or after text in a single answer.
// A media-only turn still has an assistant message for the usage footer.
func latestWorkspaceReply(messages []workspaceMessage) (int, string) {
	last := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "assistant" {
			continue
		}
		if last == -1 {
			last = i
		}
		for _, block := range messages[i].Blocks {
			if (block.Kind == "markdown" || block.Kind == "text" || block.Kind == "code") && block.Text != "" {
				return i, block.Text
			}
		}
	}
	return last, ""
}

func (out *workspaceProviderResult) summarizeReply() {
	at, text := latestWorkspaceReply(out.Messages)
	if at >= 0 {
		out.Messages[at].Usage = out.Session.Usage
	}
	out.Session.Summary = cleanMessageSummary(text)
}
