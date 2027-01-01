package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

var errWorkspaceACPUnavailable = errors.New("acp_not_supported")

func workspaceACPInput(q workspaceRequestFrame, c *workspaceACP) ([]any, error) {
	text, files, err := workspaceTurnFiles(q, c.agent)
	if err != nil {
		return nil, err
	}
	if c.agent == "omp" {
		text = ompPrompt(text)
	}
	parts := []any{map[string]string{"type": "text", "text": text}}
	for _, f := range files {
		data, err := secureRead(f.Path, workspaceFileLimit)
		if err != nil || len(data) == 0 {
			return nil, errProviderInvalid
		}
		if image, ok := providerImageBytes(data); ok {
			if !c.inputImage {
				return nil, errProviderAction
			}
			parts = append(parts, map[string]string{"type": "image", "mimeType": image.MIME, "data": base64.StdEncoding.EncodeToString(data)})
			continue
		}
		if c.inputAudio && workspaceMediaKind(f.MIME) == "audio" {
			parts = append(parts, map[string]string{"type": "audio", "mimeType": f.MIME, "data": base64.StdEncoding.EncodeToString(data)})
			continue
		}
		if !c.inputResource {
			return nil, errProviderAction
		}
		resource := map[string]string{"uri": "mobterm://attachment/" + url.PathEscape(f.Name), "mimeType": f.MIME}
		if strings.HasPrefix(f.MIME, "text/") && utf8.Valid(data) && len(data) <= 256<<10 {
			resource["text"] = string(data)
			if c.agent == "omp" {
				// OMP concatenates text resources before dispatching commands,
				// even when the user sends an attachment without a prompt.
				resource["text"] = ompPrompt(resource["text"])
			}
		} else if c.agent == "omp" {
			// OMP replaces non-image blobs with an opaque URI placeholder.
			return nil, errProviderAction
		} else {
			resource["blob"] = base64.StdEncoding.EncodeToString(data)
		}
		parts = append(parts, map[string]any{"type": "resource", "resource": resource})
	}
	if raw, err := json.Marshal(parts); err != nil || len(raw) > 30<<20 {
		return nil, errProviderInvalid
	}
	return parts, nil
}

func runWorkspaceACP(ctx context.Context, s Store, w workspaceSession, q workspaceRequestFrame, emit func(workspaceMessage)) (workspaceProviderResult, error) {
	out := workspaceProviderResult{Session: w}
	if q.Options != nil && q.Options.Speed != "" {
		return out, errProviderAction
	}
	project := conversationWorkspace(w.Directory)
	if project == "" || w.NativeID != "" && !workspaceBindingMatches(w, project) {
		return out, errProviderChanged
	}
	if (w.Agent == "antigravity" || w.Agent == "omp") && (w.Source != "managed" || w.Storage != "") {
		// A transcript cannot prove that another process no longer owns it.
		return out, errProviderAction
	}
	if w.NativeID != "" && w.Storage != "" {
		if hasWorkspaceOwner(s, w) {
			return out, errors.New("session_busy")
		}
		if workspaceOpenCodeDB() != w.Storage {
			return out, errProviderChanged
		}
	}
	run, end, err := newWorkspaceRun(w)
	if err != nil {
		return out, err
	}
	defer end()
	c, err := openWorkspaceACP(ctx, s, w, q)
	if err != nil {
		return out, err
	}
	keep := false
	defer func() {
		if keep {
			c.park(out.Session)
		} else {
			c.close()
		}
	}()
	prep, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	if err = c.init(prep); err != nil {
		// Only an unsupported handshake may fall back. Once a session or
		// message has been submitted, ambiguity cannot cause a second run.
		if w.Agent == "opencode" && q.Options == nil && ctx.Err() == nil && (errors.Is(err, errProviderUnknown) || errors.Is(err, errProviderUnavailable)) {
			return out, errWorkspaceACPUnavailable
		}
		return out, err
	}
	parts, err := workspaceACPInput(q, c)
	if err != nil {
		return out, err
	}
	if w.NativeID != "" && w.Storage != "" && hasWorkspaceOwner(s, w) {
		return out, errors.New("session_busy")
	}
	if w.Source == "external" && checkWorkspaceHistory(ctx, w) != nil {
		return out, errProviderChanged
	}
	if conversationWorkspace(w.Directory) != project {
		return out, errProviderChanged
	}
	out.Session.Options = q.Options
	attachErr := c.attach(prep, &out.Session, q.Model)
	if attachErr != nil {
		if c.native == "" {
			out.Session.Options = w.Options
			return out, attachErr
		}
		if w.NativeID != "" {
			return out, attachErr
		}
	}
	if w.Agent == "opencode" && out.Session.Storage == "" {
		if path := workspaceOpenCodeDB(); path != "" {
			for _, row := range discoverOpenCodeWorkspace(ctx) {
				if row.NativeID == out.Session.NativeID && row.Directory == w.Directory {
					out.Session.Storage = path
					break
				}
			}
		}
	}
	if conversationWorkspace(w.Directory) != project || w.Storage != "" && (!workspaceBindingMatches(w, project) || hasWorkspaceOwner(s, w)) {
		return out, errProviderChanged
	}
	if attachErr != nil {
		// session/new already succeeded. Keep its verified identity so the
		// user can resume it with corrected settings without replaying input.
		out.Session.Binding = workspaceProviderBinding(out.Session, project)
		return out, attachErr
	}
	turn := &workspaceACPTurn{
		workspaceCLIStream: workspaceCLIStream{out: &out, run: run, operation: q.Operation, emit: emit},
		pair:               q.Pair, seen: make(map[string]bool), config: &c.config,
	}
	result, err := c.call(ctx, "session/prompt", map[string]any{"sessionId": c.native, "prompt": parts}, turn)
	if err != nil {
		return out, err
	}
	var final struct {
		StopReason string
		Usage      struct{ InputTokens, OutputTokens, TotalTokens int64 }
	}
	if json.Unmarshal(result, &final) != nil {
		return out, errProviderUnknown
	}
	switch final.StopReason {
	case "cancelled":
		return out, context.Canceled
	case "end_turn", "max_tokens", "max_turn_requests":
	default:
		return out, errors.New("turn_failed")
	}
	turn.flush()
	if final.Usage.TotalTokens+final.Usage.InputTokens+final.Usage.OutputTokens > 0 {
		u := &workspaceUsage{}
		if out.Session.Usage != nil {
			*u = *out.Session.Usage
		}
		out.Session.Usage = u
		u.Input, u.Output = final.Usage.InputTokens, final.Usage.OutputTokens
	}
	out, err = finishWorkspaceCLI(out, q)
	c.config.publish(&out.Session)
	keep = err == nil && len(liveWorkspaceRequests(w)) == 0
	return out, err
}

type workspaceACPTurn struct {
	workspaceCLIStream
	config                *workspaceACPConfig
	pair, messageID       string
	blocks                []workspaceBlock
	textBytes, mediaCount int
	seen                  map[string]bool
}

// A provider can resume a message after an intervening tool event. Each
// contiguous segment owns the next stream position until flush publishes it.
// Use that same key for every preview, even when messageId is absent.
func (t *workspaceACPTurn) segment() workspaceMessage {
	blocks := t.blocks
	if t.partial != "" {
		// Don't let future media mutate a preview retained by the live reader.
		blocks = append(blocks[:len(blocks):len(blocks)], providerTextBlock("assistant", t.partial))
	}
	return providerMsg(t.key(), "assistant", 0, blocks...)
}

func (t *workspaceACPTurn) flush() {
	if t.partial != "" || len(t.blocks) != 0 {
		t.publish(t.segment())
	}
	t.messageID, t.partial, t.blocks = "", "", nil
	t.textBytes, t.mediaCount = 0, 0
}

func (t *workspaceACPTurn) update(raw json.RawMessage) error {
	var p struct {
		SessionID string
		Update    struct {
			SessionUpdate, MessageID, ToolCallID, Name, Kind, Title, Status string
			Meta                                                            struct {
				Child json.RawMessage `json:"opencode/child-session"`
			} `json:"_meta"`
			Content, RawInput, RawOutput json.RawMessage
			ConfigOptions                []workspaceACPConfigOption
			Used, Size                   int64
			Cost                         struct {
				Amount   float64
				Currency string
			}
		}
	}
	if json.Unmarshal(raw, &p) != nil || p.SessionID != t.out.Session.NativeID {
		return errProviderChanged
	}
	u := p.Update
	if t.out.Session.Agent == "opencode" && len(u.Meta.Child) > 0 {
		t.taggedChild(u.Meta.Child, u.SessionUpdate, u.Title)
		return nil
	}
	switch u.SessionUpdate {
	case "config_option_update":
		if t.config != nil {
			*t.config = readWorkspaceACPConfig(t.out.Session.Agent, u.ConfigOptions)
			t.config.publish(&t.out.Session)
		}
	case "agent_message_chunk":
		var block struct {
			workspaceInlineMedia
			Text string
		}
		if json.Unmarshal(u.Content, &block) != nil {
			return errProviderUnknown
		}
		if t.messageID != u.MessageID {
			t.flush()
			t.messageID = u.MessageID
		}
		if block.Type == "text" && t.textBytes+len(block.Text) <= 512<<10 {
			t.textBytes += len(block.Text)
			t.partial += block.Text
			if t.partial != "" && t.emit != nil && time.Since(t.last) > 150*time.Millisecond {
				t.last = time.Now()
				t.emit(t.segment())
			}
		} else if t.mediaCount < 16 {
			if b, ok := block.media(); ok {
				if t.partial != "" {
					t.blocks = append(t.blocks, providerTextBlock("assistant", t.partial))
					t.partial = ""
				}
				t.blocks = append(t.blocks, b)
				t.mediaCount++
			}
		}
	case "tool_call", "tool_call_update":
		if !nativeInteractionID(u.ToolCallID) {
			return errProviderUnknown
		}
		t.flush()
		m := providerMsg(t.operation+"/tool/"+u.ToolCallID, "tool", 0, workspaceBlock{Kind: "tool"})
		// ACP events are patches. A final status may arrive alone, after
		// input, output and media have each arrived in separate updates.
		if pos, ok := t.positions[m.ID]; ok {
			m = t.out.Messages[pos]
			m.Blocks = append([]workspaceBlock(nil), m.Blocks...)
		}
		tool := m.Blocks[0]
		if u.Name != "" {
			tool.Name = providerText(u.Name, 128)
		} else if tool.Name == "" {
			tool.Name = providerText(u.Kind, 128)
			if tool.Name == "" {
				tool.Name = providerText(u.Title, 128)
			}
		}
		if u.Status != "" {
			tool.State = providerText(u.Status, 40)
		}
		if input := workspaceToolValue(u.RawInput); input != "" {
			tool.ToolInput = input
		}
		var data []struct {
			Type, OldText, NewText string
			Content                struct {
				workspaceInlineMedia
				Text string
			}
		}
		var text []string
		if json.Unmarshal(u.Content, &data) == nil && data != nil {
			m.Blocks = m.Blocks[:1]
			for _, d := range data {
				if d.Type == "content" && d.Content.Type == "text" {
					text = append(text, d.Content.Text)
				} else if len(m.Blocks) < 10 {
					if d.Type == "content" {
						if media, ok := d.Content.media(); ok {
							m.Blocks = append(m.Blocks, media)
						}
					} else if d.Type == "diff" && len(d.OldText)+len(d.NewText) <= 64<<10 {
						m.Blocks = append(m.Blocks, workspaceBlock{Kind: "diff", Text: "-" + strings.ReplaceAll(cleanTerminalText(d.OldText), "\n", "\n-") + "\n+" + strings.ReplaceAll(cleanTerminalText(d.NewText), "\n", "\n+")})
					}
				}
			}
		}
		if output := workspaceToolValue(u.RawOutput); output != "" {
			tool.Text = output
		} else if len(text) != 0 {
			tool.Text = strings.Join(text, "\n")
		}
		observed := time.Now().Unix()
		switch t.out.Session.Agent {
		case "opencode":
			var v struct{ Metadata json.RawMessage }
			if json.Unmarshal(u.RawOutput, &v) == nil {
				tool.openCodeTask(p.SessionID, v.Metadata, observed)
			}
		case "antigravity", "omp":
			if u.Name == "" && (t.out.Session.Agent == "omp" && u.Title == "task" || t.out.Session.Agent == "antigravity" && u.Title == "invoke_subagent") {
				tool.Name = u.Title
			}
			tool.delegation(t.out.Session.Agent, u.ToolCallID, observed)
			tool.taskResults(t.out.Session.Agent, u.ToolCallID, u.RawOutput, observed)
		}
		m.Blocks[0] = tool
		t.publish(m)
	case "usage_update":
		usage := &workspaceUsage{Context: u.Used, Limit: u.Size}
		if u.Cost.Currency == "USD" {
			usage.CostUSD = u.Cost.Amount
		}
		t.out.Session.Usage = usage
	}
	return nil
}
