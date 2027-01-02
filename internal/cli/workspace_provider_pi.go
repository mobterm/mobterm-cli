package cli

import (
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

//go:embed workspace_pi_gate.ts
var workspacePiExtension string

var errWorkspacePiGate = errors.New("pi_gate_unavailable")

// A private RPC child neither installs nor changes the separate TUI gate.
// Only the originating live workspace Pair may allow one tool invocation.
// Legacy withdrawals, disabled access and a changed generation remain binding.
func workspacePiProof(s Store, q workspaceRequestFrame) string {
	if q.Pair == "" {
		return ""
	}
	p, err := replyPair(s, q.Pair)
	if err != nil || p.InstallationID != q.Installation || strings.TrimSuffix(p.APIURL, "/") != strings.TrimSuffix(q.Origin, "/") {
		return ""
	}
	_, proof := workspaceReplyProof(s, p, "pi")
	policy, err := localInteractions(s, q.Pair)
	prior, exists := policy[q.Pair]["pi"]
	if err != nil || proof == "" || exists && prior["approval"] <= 0 {
		return ""
	}
	return runtimeWatchHash([]any{proof, prior})
}

func workspacePiInput(session workspaceSession, q workspaceRequestFrame, text string, files []workspaceBlock) ([]string, []byte, error) {
	args := []string{"--mode", "rpc", "--no-extensions", "--no-mcp", "--no-approve", "--no-skills", "--no-prompt-templates", "--no-tools"}
	// An absolute path avoids Pi's prefix and cross-project lookup on resume.
	if session.NativeID != "" {
		path := session.Storage
		if path == "" {
			path = session.NativeID
		}
		args = append(args, "--session", path)
	}
	body := map[string]any{"id": q.Operation, "type": "prompt", "message": text}
	if len(files) > 0 {
		images := make([]map[string]string, 0, len(files))
		for _, f := range files {
			if f.Kind != "image" || len(f.Data) == 0 {
				return nil, nil, errProviderInvalid
			}
			images = append(images, map[string]string{"type": "image", "mimeType": f.MIME, "data": base64.StdEncoding.EncodeToString(f.Data)})
		}
		body["images"] = images
	}
	payload, err := json.Marshal(body)
	if err != nil || len(payload) > 32<<20 {
		return nil, nil, errProviderInvalid
	}
	return args, append(payload, '\n'), nil
}

type workspacePiIdentity struct{ Session, Cwd string }

type workspacePiRPC struct {
	pair, marker, extension, storage        string
	model, effort                           string
	authorize                               func() bool
	ready                                   workspacePiIdentity
	dialogs                                 map[string]bool
	timers                                  []*time.Timer
	started, accepted, settled, interrupted bool
	stopReason, failure                     string
	lastOutput                              map[string]time.Time
}

func newWorkspacePiRPC(s Store, q workspaceRequestFrame, tools bool) *workspacePiRPC {
	p := &workspacePiRPC{pair: q.Pair, dialogs: make(map[string]bool)}
	if q.Options != nil {
		p.model, p.effort = q.Model, q.Options.Effort
	}
	if tools {
		if proof := workspacePiProof(s, q); proof != "" {
			p.authorize = func() bool { return workspacePiProof(s, q) == proof }
		}
	}
	return p
}

func (p *workspacePiRPC) args(args []string) []string {
	index := slices.Index(args, "--no-tools")
	if p.authorize == nil || index < 0 {
		return args
	}
	dir, err := os.MkdirTemp("", "mobterm-pi-")
	if err != nil {
		return args
	}
	path := filepath.Join(dir, "approval.ts")
	token := newRuntimeUUID()
	code := strings.ReplaceAll(workspacePiExtension, "__RUN__", token)
	if os.WriteFile(path, []byte(code), 0600) != nil {
		_ = os.Remove(path)
		_ = os.Remove(dir)
		return args
	}
	p.marker, p.extension = "mobterm-pi-"+token, path
	args = slices.Delete(args, index, index+1)
	return append(args, "--tools", "read,bash,edit,write,grep,find,ls", "-e", path)
}

func (p *workspacePiRPC) close() {
	for _, t := range p.timers {
		t.Stop()
	}
	if p.extension != "" {
		_ = os.Remove(p.extension)
		_ = os.Remove(filepath.Dir(p.extension))
	}
}

// RPC has no dialog-cancel command. Cancel the original pending dialogs as
// well as the agent: an extension may be awaiting a response during abort.
func (p *workspacePiRPC) interrupt(s *workspaceCLIStream, control io.Writer, cancel context.CancelFunc) error {
	if p.interrupted || s.finished {
		return errProviderChanged
	}
	if !p.started {
		cancel()
		return nil
	}
	p.interrupted = true
	p.timers = append(p.timers, time.AfterFunc(3*time.Second, cancel))
	enc := json.NewEncoder(control)
	if enc.Encode(map[string]string{"type": "abort", "id": s.operation + "/abort"}) != nil {
		return errProviderUnknown
	}
	s.run.mu.Lock()
	outstanding := s.run.requests
	s.run.requests = make(map[string]workspacePending)
	s.run.mu.Unlock()
	for _, pending := range outstanding {
		if enc.Encode(map[string]any{"type": "extension_ui_response", "id": pending.rpcID, "cancelled": true}) != nil {
			return errProviderUnknown
		}
	}
	return nil
}

func (p *workspacePiRPC) receive(ctx context.Context, s *workspaceCLIStream, raw, prompt []byte, control io.Writer) error {
	var e struct {
		Type, Command, ID, Method, ToolName, ToolCallID string
		Success, IsError                                bool
		Aborted                                         *bool
		Message, Result, Data, Args, PartialResult      json.RawMessage
		AssistantMessageEvent                           struct{ Type, Delta string }
	}
	if json.Unmarshal(raw, &e) != nil || e.Type == "" {
		return errProviderUnknown
	}
	w := &s.out.Session
	if p.interrupted {
		if e.Type == "response" && e.Command == "abort" && e.ID == s.operation+"/abort" && e.Success || e.Type == "agent_settled" && e.Aborted != nil && *e.Aborted {
			return context.Canceled
		}
		return nil
	}
	switch e.Type {
	case "extension_ui_request":
		switch e.Method {
		case "notify":
			var msg string
			if p.marker != "" && !p.started && json.Unmarshal(e.Message, &msg) == nil && strings.HasPrefix(msg, p.marker) {
				if p.ready.Session != "" || interactionJSON([]byte(msg[len(p.marker):]), &p.ready) != nil {
					return errWorkspacePiGate
				}
			}
			return nil
		case "confirm", "select", "input", "editor":
			if !p.started || p.settled || p.dialogs[e.ID] || len(p.dialogs) >= 512 || len(liveWorkspaceRequests(*w)) >= 32 {
				return errProviderUnknown
			}
			pending, ok := p.request(*w, s.operation, raw)
			if !ok {
				return errProviderAction
			}
			p.dialogs[e.ID] = true
			s.run.add(pending)
			if pending.request.Expires > 0 {
				t := time.AfterFunc(time.Until(time.Unix(pending.request.Expires, 0)), func() {
					s.run.resolved(pending.rpcID)
				})
				p.timers = append(p.timers, t)
			}
		}
	case "response":
		if !e.Success {
			return errors.New("turn_failed")
		}
		switch e.Command {
		case "get_state":
			var v struct {
				SessionID, SessionFile    string
				IsStreaming, IsCompacting bool
				PendingMessageCount       int
				Model                     workspacePiModel
				ThinkingLevel             string
			}
			if e.ID != s.operation+"/state" || p.started || json.Unmarshal(e.Data, &v) != nil || !validConversationID("pi", v.SessionID) || w.NativeID != "" && w.NativeID != v.SessionID {
				return errProviderTarget
			}
			// Pi may fuzzy-match a model id or clamp a thinking level. Verify
			// the effective pair before making the prompt visible to Pi.
			if p.effort != "" && (v.Model.Provider+"/"+v.Model.ID != p.model || v.ThinkingLevel != p.effort || !slices.Contains(v.Model.efforts(), p.effort)) {
				return errProviderInvalid
			}
			if v.IsStreaming || v.IsCompacting || v.PendingMessageCount != 0 {
				return errors.New("session_busy")
			}
			if p.marker != "" && (p.ready.Session != v.SessionID || p.ready.Cwd != w.Directory || !p.authorize()) {
				return errWorkspacePiGate
			}
			if filepath.IsAbs(v.SessionFile) {
				p.storage = filepath.Clean(v.SessionFile)
				if path, err := filepath.EvalSymlinks(v.SessionFile); err == nil {
					p.storage = path
				}
			}
			if w.Storage != "" && (p.storage != w.Storage || !workspaceBindingMatches(*w, conversationWorkspace(w.Directory))) {
				return errProviderChanged
			}
			if w.Source == "external" && checkWorkspaceHistory(ctx, *w) != nil {
				return errProviderChanged
			}
			if w.NativeID == "" {
				w.NativeID = v.SessionID
				if w.onBind != nil {
					w.onBind(*w)
				}
			}
			if v.Model.ID != "" {
				s.model = providerText(strings.TrimPrefix(v.Model.Provider+"/"+v.Model.ID, "/"), 128)
			}
			if err := workspaceBeforePrompt(ctx); err != nil {
				return err
			}
			p.started = true
			if _, err := control.Write(prompt); err != nil {
				return errProviderUnknown
			}
			workspacePromptSubmitted(ctx)
		case "prompt":
			var v struct{ Disposition string }
			if !p.started || p.accepted || e.ID != s.operation || json.Unmarshal(e.Data, &v) != nil {
				return errProviderUnknown
			}
			switch v.Disposition {
			case "started", "queued":
				p.accepted = true
			case "handled":
				s.finished = true
			default:
				return errProviderUnknown
			}
		default:
			return errProviderUnknown
		}
	case "message_update":
		if !p.started {
			return errProviderUnknown
		}
		if e.AssistantMessageEvent.Type == "text_delta" {
			s.delta(e.AssistantMessageEvent.Delta)
		}
	case "message_end":
		var m struct{ Role, StopReason, ErrorMessage string }
		if !p.started || json.Unmarshal(e.Message, &m) != nil {
			return errProviderUnknown
		}
		if m.Role == "assistant" {
			p.stopReason, p.failure = m.StopReason, m.ErrorMessage
			key := s.finishText()
			if m.StopReason != "error" {
				s.publish(providerConversationMessage(key, e.Message, 0, nil))
			}
		}
	case "tool_execution_start", "tool_execution_update", "tool_execution_end":
		if e.Type == "tool_execution_update" && e.ToolName != "subagent" && e.ToolName != "bash" {
			return nil
		}
		if !p.started || !nativeInteractionID(e.ToolCallID) || !nativeInteractionID(e.ToolName) {
			return errProviderUnknown
		}
		block := workspaceBlock{Kind: "tool", Name: providerText(e.ToolName, 128), State: "running",
			ToolID: e.ToolCallID, ToolInput: workspaceToolValue(e.Args)}
		if e.Type == "tool_execution_end" {
			block.State = "completed"
			if e.IsError {
				block.State = "failed"
			}
		}
		var media []workspaceBlock
		var result struct{ Content, Details json.RawMessage }
		if e.Type == "tool_execution_end" && json.Unmarshal(e.Result, &result) == nil {
			block.Text, media = workspaceConversationContent(result.Content)
			block.commandDetails(result.Details)
			delete(p.lastOutput, e.ToolCallID)
		}
		if e.Type == "tool_execution_update" && e.ToolName == "bash" {
			if p.lastOutput == nil {
				p.lastOutput = make(map[string]time.Time)
			}
			if time.Since(p.lastOutput[e.ToolCallID]) < 150*time.Millisecond || len(p.lastOutput) >= workspaceTurnLimit || json.Unmarshal(e.PartialResult, &result) != nil {
				return nil
			}
			block.Text, _ = workspaceConversationContent(result.Content)
			if block.Text == "" {
				return nil
			}
			p.lastOutput[e.ToolCallID] = time.Now()
		} else if e.Type == "tool_execution_update" {
			block.taskResults("pi", e.ToolCallID, e.PartialResult, time.Now().Unix())
			if len(block.Subagents) == 0 {
				return nil
			}
		} else {
			block.taskResults("pi", e.ToolCallID, e.Result, time.Now().Unix())
		}
		s.updateTool(block, media)
	case "auto_retry_start":
		if p.started && p.stopReason == "error" {
			s.publish(providerFailure(s.operation, 0, true, p.failure))
		}
	case "agent_settled":
		if !p.started || e.Aborted == nil {
			return errProviderUnknown
		}
		if *e.Aborted {
			return context.Canceled
		}
		p.settled = true
	case "error":
		return errors.New("turn_failed")
	}
	// message_end and agent_end are followed by retries, compaction or a
	// second tool round. Only agent_settled establishes the final result.
	if p.accepted && p.settled {
		switch p.stopReason {
		case "stop", "length":
			s.finished = true
		case "error":
			s.publish(providerFailure(s.operation, 0, false, p.failure))
			return errors.New("turn_failed")
		case "aborted":
			return context.Canceled
		default:
			return errProviderUnknown
		}
	}
	return nil
}

func (p *workspacePiRPC) request(w workspaceSession, operation string, raw []byte) (workspacePending, bool) {
	var empty workspacePending
	var e struct {
		Type, ID, Method, Title, Message, Placeholder, Prefill string
		Options                                                []string
		Timeout                                                int64
	}
	if len(raw) > 32<<10 || interactionJSON(raw, &e) != nil || e.Type != "extension_ui_request" || !nativeInteractionID(e.ID) || !validConversationID("pi", w.NativeID) ||
		strings.TrimSpace(e.Title) == "" || len(e.Title) > 1024 || cleanTerminalText(e.Title) != e.Title || e.Timeout < 0 || e.Timeout > 24*60*60*1000 {
		return empty, false
	}
	req := workspaceRequest{ID: digest(w.NativeID + "/" + operation + "/" + string(raw)), Kind: "question", Title: e.Title, Actions: []string{"answer", "cancel"}}
	if e.Timeout > 0 {
		req.Expires = time.Now().Add(time.Duration(e.Timeout) * time.Millisecond).Unix()
	}
	gated := p.marker != "" && e.Title == p.marker
	if gated && e.Method != "confirm" {
		return empty, false
	}
	if e.Method == "confirm" {
		if len(e.Options) != 0 || e.Placeholder != "" || e.Prefill != "" {
			return empty, false
		}
		req.Kind, req.Actions, req.Detail = "approval", []string{"allow_once", "deny", "cancel"}, e.Message
		if gated {
			var call struct {
				Session, Cwd, ID, Tool string
				Input                  map[string]json.RawMessage
			}
			if interactionJSON([]byte(e.Message), &call) != nil || call.Session != w.NativeID || call.Cwd != w.Directory ||
				!nativeInteractionID(call.ID) || !slices.Contains([]string{"read", "bash", "edit", "write", "grep", "find", "ls"}, call.Tool) ||
				call.Input == nil || e.Timeout != 120000 || p.authorize == nil || !p.authorize() {
				return empty, false
			}
			req.Title = "Pi · " + call.Tool
		} else if p.marker != "" {
			return empty, false
		}
	} else {
		if e.Message != "" {
			return empty, false
		}
		field := workspaceField{ID: "value", Label: e.Title, Type: "text", Required: true}
		switch e.Method {
		case "select":
			if len(e.Options) == 0 || len(e.Options) > 64 || e.Prefill != "" || e.Placeholder != "" {
				return empty, false
			}
			unique := map[string]bool{}
			for _, option := range e.Options {
				if strings.TrimSpace(option) == "" || len(option) > 1024 || cleanTerminalText(option) != option || unique[option] {
					return empty, false
				}
				unique[option] = true
			}
			field.Type, field.Options = "select", e.Options
		case "editor", "input":
			if len(e.Options) != 0 || e.Method == "editor" && e.Placeholder != "" || e.Method == "input" && e.Prefill != "" {
				return empty, false
			}
			req.Detail = e.Placeholder + e.Prefill
		default:
			return empty, false
		}
		req.Fields = []workspaceField{field}
	}
	if b, err := json.Marshal(req); err != nil || len(b) > 32<<10 || cleanTerminalText(req.Detail) != req.Detail {
		return empty, false
	}
	id, _ := json.Marshal(e.ID)
	return workspacePending{request: req, rpcID: id, response: func(q workspaceRequestFrame) (any, error) {
		if q.Pair != p.pair || q.RequestID != req.ID || !slices.Contains(req.Actions, q.Decision) || req.Expires > 0 && time.Now().Unix() >= req.Expires {
			return nil, errProviderChanged
		}
		if q.Decision != "answer" && len(q.Answers) > 0 {
			return nil, errProviderInvalid
		}
		result := map[string]any{"type": "extension_ui_response", "id": e.ID}
		switch q.Decision {
		case "cancel":
			result["cancelled"] = true
		case "answer":
			var value string
			if len(q.Answers) != 1 || json.Unmarshal(q.Answers["value"], &value) != nil || strings.TrimSpace(value) == "" || len(value) > 32<<10 || cleanTerminalText(value) != value ||
				e.Method == "select" && !slices.Contains(e.Options, value) {
				return nil, errProviderInvalid
			}
			result["value"] = value
		case "allow_once", "deny":
			if gated && q.Decision == "allow_once" && !p.authorize() {
				return nil, errors.New("authorization_changed")
			}
			result["confirmed"] = q.Decision == "allow_once"
		default:
			return nil, errProviderInvalid
		}
		return result, nil
	}}, true
}
