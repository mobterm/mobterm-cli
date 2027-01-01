package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
)

type workspaceImageRef struct {
	ItemID    string `json:"itemId"`
	TurnID    string `json:"turnId"`
	Index     int    `json:"index"`
	SourceKey string `json:"sourceKey,omitempty"`
}

// Native histories can contain several user items in one turn. Scope their
// group to the thread without exposing a provider ID as a workspace action.
func codexHistoryTurn(thread, turn string) string {
	if !nativeInteractionID(turn) {
		return ""
	}
	return digest(thread + "\x00turn\x00" + turn)
}

func (b *workspaceBlock) codexSearch(query string, action, results json.RawMessage) {
	b.ToolInput, b.Text = workspaceToolValue(action), workspaceToolValue(results)
	if b.ToolInput == "" {
		b.ToolInput = query
	}
}

func (c *workspaceCodex) image(ctx context.Context, thread string, ref workspaceImageRef) (workspaceBlock, bool) {
	var image struct{ URL, Result string }
	params := struct {
		Thread string `json:"threadId"`
		workspaceImageRef
	}{thread, ref}
	if c.call(ctx, "thread/images/read", params, &image) != nil {
		return workspaceBlock{}, false
	}
	if image.URL != "" {
		return providerInlineImage(image.URL)
	}
	return providerInlineImage(image.Result)
}

func codexWorkspaceMessage(thread, turn string, raw json.RawMessage, at int64) (workspaceMessage, []workspaceImageRef) {
	var item struct {
		ID, Type, Text, Status, Tool, SavedPath, Query, Path, Prompt string
		Command, AggregatedOutput, Arguments, Result, ContentItems   json.RawMessage
		Action, Results, AgentsStates, Error, Summary                json.RawMessage
		Cwd, Server                                                  string
		ExitCode                                                     *int
		DurationMs                                                   *int64
		ImageRef                                                     *workspaceImageRef
		StartedAtMs                                                  int64
		Delivery                                                     string
		Questions                                                    json.RawMessage
		Moderation                                                   *codexQuestionModeration
		Content                                                      json.RawMessage
		Changes                                                      []struct {
			Path, Diff string
			Kind       struct {
				Type, MovePath string
				Move           string `json:"move_path"`
			}
		}
	}
	type input struct {
		Type, Text, URL string
		ImageRef        *workspaceImageRef
	}
	if json.Unmarshal(raw, &item) != nil || !nativeInteractionID(item.ID) {
		return workspaceMessage{}, nil
	}
	if item.StartedAtMs > 0 {
		at = item.StartedAtMs / 1000
	}
	m := providerMsg(thread+"/"+turn+"/"+item.ID, "assistant", at)
	var refs []workspaceImageRef
	add := func(b workspaceBlock) { m.Blocks = append(m.Blocks, b) }
	addRef := func(ref *workspaceImageRef, index int) {
		if ref != nil && ref.TurnID == turn && ref.ItemID == item.ID && ref.Index == index && len(ref.SourceKey) <= 256 {
			refs = append(refs, *ref)
		}
	}
	switch item.Type {
	case "userMessage":
		m.Role = "user"
		m.TurnID = codexHistoryTurn(thread, turn)
		var values []input
		if json.Unmarshal(item.Content, &values) != nil {
			return m, nil
		}
		for i, v := range values {
			switch v.Type {
			case "text":
				if v.Text != "" {
					add(providerTextBlock("user", v.Text))
				}
			case "image":
				if b, ok := providerInlineImage(v.URL); ok {
					add(b)
				} else {
					addRef(v.ImageRef, i)
				}
			case "audio":
				if b, ok := (workspaceInlineMedia{Type: "audio", URL: v.URL}).media(); ok {
					add(b)
				}
			}
		}
	case "reasoning":
		m.Role = "system"
		if summary := codexReasoningSummary(item.Summary); summary != "" {
			add(providerBody("markdown", "reasoning", summary, providerBodyLimit))
		}
	case "plan":
		m.Role = "system"
		if item.Text != "" {
			add(providerBody("markdown", "plan", item.Text, providerBodyLimit))
		}
	case "agentMessage":
		if item.Delivery == "async" && item.Text == "" {
			item.Text = codexQuestionFallback(item.Questions, item.Moderation)
		}
		if item.Text != "" {
			add(providerTextBlock("assistant", item.Text))
		}
	case "imageGeneration":
		var encoded string
		_ = json.Unmarshal(item.Result, &encoded)
		if b, ok := providerInlineImage(encoded); ok {
			add(b)
		} else if item.ImageRef != nil {
			addRef(item.ImageRef, 0)
		} else if b, ok := codexSavedImage(thread, item.SavedPath); ok {
			add(b)
		} else if item.Status == "completed" {
			refs = append(refs, workspaceImageRef{TurnID: turn, ItemID: item.ID})
		} else {
			add(workspaceBlock{Kind: "tool", Name: "imageGeneration", State: providerText(item.Status, 64)})
		}
	case "fileChange":
		m.Role = "tool"
		var paths []string
		for _, f := range item.Changes {
			paths = append(paths, f.Path)
		}
		add(workspaceBlock{Kind: "tool", Name: item.Type, State: providerText(item.Status, 64), ToolInput: strings.Join(paths, "\n")})
		budget := providerPatchBudget
		for _, f := range item.Changes {
			if len(m.Blocks) > 256 {
				m.Blocks[0].Partial = true
				break
			}
			if f.Diff != "" || f.Kind.Type != "" {
				move := f.Kind.MovePath
				if move == "" {
					move = f.Kind.Move
				}
				add(codexPatch(f.Path, f.Kind.Type, move, f.Diff, &budget))
			}
		}
	case "commandExecution", "mcpToolCall", "dynamicToolCall", "subAgentActivity", "collabAgentToolCall", "webSearch", "imageView", "contextCompaction":
		m.Role = "tool"
		name := item.Type
		if item.Tool != "" {
			name = providerText(item.Tool, 180)
		}
		tool := workspaceBlock{Kind: "tool", Name: name, State: providerText(item.Status, 64)}
		if item.DurationMs != nil && *item.DurationMs >= 0 {
			tool.DurationMS = item.DurationMs
		}
		var media []workspaceBlock
		switch item.Type {
		case "commandExecution":
			tool.Cwd, tool.ExitCode = providerText(item.Cwd, 2048), item.ExitCode
			tool.ToolInput, tool.Text = workspaceToolValue(item.Command), workspaceToolValue(item.AggregatedOutput)
		case "mcpToolCall":
			tool.Server = providerText(item.Server, 180)
			tool.ToolInput = workspaceToolValue(item.Arguments)
			var result struct{ Content, StructuredContent json.RawMessage }
			_ = json.Unmarshal(item.Result, &result)
			tool.Text, media = workspaceConversationContent(result.Content)
			if structured := workspaceToolValue(result.StructuredContent); structured != "" && structured != tool.Text {
				if tool.Text != "" {
					tool.Text += "\n"
				}
				tool.Text += structured
			}
		case "dynamicToolCall":
			tool.ToolInput = workspaceToolValue(item.Arguments)
			tool.Text, media = workspaceConversationContent(item.ContentItems)
		case "webSearch":
			tool.codexSearch(item.Query, item.Action, item.Results)
		case "imageView":
			tool.ToolInput = item.Path
		case "collabAgentToolCall":
			tool.ToolInput, tool.Text = item.Prompt, workspaceToolValue(item.AgentsStates)
			tool.codexSubagents(thread, raw)
		case "subAgentActivity":
			tool.codexSubagents(thread, raw)
			if len(tool.Subagents) == 0 {
				return workspaceMessage{}, nil
			}
			tool.ToolInput, tool.State = tool.Subagents[0].Title, tool.Subagents[0].State
		}
		if detail := workspaceToolValue(item.Error); detail != "" {
			if tool.Text != "" {
				tool.Text += "\n"
			}
			tool.Text += detail
		}
		add(tool)
		m.Blocks = append(m.Blocks, media...)
	}
	return m, refs
}

// Only a provider-owned generation under this thread can become an artifact.
// Neither imageView, localImage, tool arguments nor arbitrary Markdown paths
// grant read access to the host filesystem.
func codexSavedImage(thread, path string) (workspaceBlock, bool) {
	home := embeddedCodexHome()
	if home == "" || !validConversationID("codex", thread) || filepath.Dir(path) != filepath.Join(home, "generated_images", thread) ||
		filepath.Clean(path) != path || workspaceFileIdentity(path) == "" {
		return workspaceBlock{}, false
	}
	physical, err := filepath.EvalSymlinks(path)
	if err != nil || physical != path {
		return workspaceBlock{}, false
	}
	data, err := secureRead(path, 16<<20)
	if err != nil {
		return workspaceBlock{}, false
	}
	return providerImageBytes(data)
}

func validWorkspaceRPCID(raw json.RawMessage) bool {
	var number int64
	var s string
	return len(raw) > 0 && string(raw) != "null" && (json.Unmarshal(raw, &number) == nil && number >= 0 || json.Unmarshal(raw, &s) == nil && nativeInteractionID(s))
}

func (c *workspaceCodex) pending(ctx context.Context, thread, turn string, p workspaceCodexPacket) (workspacePending, bool) {
	if p.Method == "item/fileChange/requestApproval" && len(p.ID) > 0 {
		var target struct{ ThreadID, TurnID, ItemID string }
		if json.Unmarshal(p.Params, &target) != nil || target.ThreadID != thread || target.TurnID != turn || !nativeInteractionID(target.ItemID) {
			return workspacePending{}, false
		}
		var result struct {
			Data []struct {
				TurnID         string
				Item           json.RawMessage
				OutputDeferred bool
			}
		}
		query := map[string]any{"threadId": thread, "turnId": turn, "itemIds": []string{target.ItemID}, "deferImages": true}
		if c.call(ctx, "thread/items/read", query, &result) == nil && len(result.Data) == 1 && result.Data[0].TurnID == turn && !result.Data[0].OutputDeferred {
			p.change = result.Data[0].Item
		}
	}
	return codexWorkspaceRequest(c.peerBirth, thread, turn, p)
}

func workspacePatchDetail(id string, raw json.RawMessage) string {
	var v struct {
		ID, Type, Status string
		Changes          []struct {
			Path, Diff string
			Kind       struct {
				Type     string
				MovePath string `json:"move_path"`
			}
		}
	}
	if len(raw) == 0 || len(raw) > 24<<10 || !uniqueJSONKeys(raw) || json.Unmarshal(raw, &v) != nil ||
		v.ID != id || v.Type != "fileChange" || v.Status != "inProgress" || len(v.Changes) == 0 {
		return ""
	}
	var detail strings.Builder
	for _, change := range v.Changes {
		if !nativeInteractionID(change.Path) || change.Diff == "" || !slices.Contains([]string{"add", "delete", "update"}, change.Kind.Type) {
			return ""
		}
		fmt.Fprintf(&detail, "%s %q", change.Kind.Type, change.Path)
		if change.Kind.MovePath != "" {
			fmt.Fprintf(&detail, " → %q", change.Kind.MovePath)
		}
		detail.WriteString("\n" + change.Diff + "\n")
	}
	return detail.String()
}

func codexWorkspaceRequest(peer, thread, turn string, p workspaceCodexPacket) (workspacePending, bool) {
	var pending workspacePending
	if !validWorkspaceRPCID(p.ID) || len(p.Params) > 32<<10 || !uniqueJSONKeys(p.Params) {
		return pending, false
	}
	var v struct {
		ThreadID, TurnID, ItemID, Command, Reason, Cwd, GrantRoot string
		Kind, EnvironmentID                                       string
		ServerName, Mode, Message                                 string
		IsBlocking                                                *bool
		RequestedSchema, Permissions                              json.RawMessage
		AdditionalPermissions, NetworkApprovalContext             json.RawMessage
		AvailableDecisions                                        []json.RawMessage
		Questions                                                 []struct {
			ID, Question, Header string
			IsSecret, IsOther    bool
			Options              []struct{ Label, Description string }
		}
	}
	if json.Unmarshal(p.Params, &v) != nil || v.ThreadID != thread || v.TurnID != turn ||
		p.Method != "mcpServer/elicitation/request" && !nativeInteractionID(v.ItemID) {
		return pending, false
	}
	r := workspaceRequest{ID: digest(strings.Join([]string{peer, thread, turn, p.Method, string(p.ID), string(p.Params)}, "\x00"))}
	var answer func(workspaceRequestFrame) (any, error)
	switch p.Method {
	case "mcpServer/elicitation/request":
		if !nativeInteractionID(v.ServerName) || v.Mode != "form" || v.Message == "" || v.Message != cleanTerminalText(v.Message) {
			return pending, false
		}
		r.Kind, r.Title, r.Detail = "elicitation", "MCP · "+v.ServerName, v.Message
		var err error
		answer, err = workspaceElicitation(&r, v.RequestedSchema)
		if err != nil {
			return pending, false
		}
	case "item/permissions/requestApproval":
		var permission map[string]json.RawMessage
		if json.Unmarshal(v.Permissions, &permission) != nil || len(permission) == 0 || !nativeKeys(permission, "network", "fileSystem") {
			return pending, false
		}
		r.Kind, r.Title, r.Detail = "approval", "Codex · "+v.Cwd, "Turn permissions\n"+string(v.Permissions)
		if v.Reason != "" {
			r.Detail += "\n" + v.Reason
		}
		if r.Title != cleanTerminalText(r.Title) || r.Detail != cleanTerminalText(r.Detail) {
			return pending, false
		}
		r.Actions = []string{"allow_once", "deny"}
		answer = func(q workspaceRequestFrame) (any, error) {
			if len(q.Answers) != 0 {
				return nil, errProviderInvalid
			}
			grant := json.RawMessage("{}")
			if q.Decision == "allow_once" {
				grant = v.Permissions
			}
			return map[string]any{"scope": "turn", "permissions": grant}, nil
		}
	case "item/tool/requestUserInput":
		if len(v.Questions) == 0 || len(v.Questions) > 32 {
			return pending, false
		}
		r.Kind, r.Title, r.Actions = "question", "Codex", []string{"answer"}
		r.Nonblocking = v.IsBlocking != nil && !*v.IsBlocking
		seen := map[string]bool{}
		for _, q := range v.Questions {
			if !nativeInteractionID(q.ID) || seen[q.ID] || q.IsSecret || strings.TrimSpace(q.Question) == "" || len(q.Options) > 64 {
				return pending, false
			}
			seen[q.ID] = true
			field := workspaceField{ID: q.ID, Label: cleanTerminalText(q.Question), Type: "text", Required: true}
			if q.Header != "" {
				field.Label = cleanTerminalText(q.Header) + "\n" + field.Label
			}
			for _, option := range q.Options {
				if option.Label == "" || option.Label != cleanTerminalText(option.Label) || slices.Contains(field.Options, option.Label) {
					return pending, false
				}
				field.Options = append(field.Options, option.Label)
				if option.Description != "" {
					r.Detail += option.Label + " · " + cleanTerminalText(option.Description) + "\n"
				}
			}
			if len(field.Options) > 0 && !q.IsOther {
				field.Type = "select"
			}
			r.Fields = append(r.Fields, field)
		}
		answer = func(q workspaceRequestFrame) (any, error) {
			if q.Decision != "answer" || len(q.Answers) != len(r.Fields) {
				return nil, errProviderInvalid
			}
			answers := map[string]any{}
			for i, field := range r.Fields {
				var val string
				if json.Unmarshal(q.Answers[field.ID], &val) != nil || strings.TrimSpace(val) == "" || len(val) > 16<<10 || cleanTerminalText(val) != val ||
					len(field.Options) > 0 && !v.Questions[i].IsOther && !slices.Contains(field.Options, val) {
					return nil, errProviderInvalid
				}
				answers[field.ID] = map[string][]string{"answers": {val}}
			}
			return map[string]any{"answers": answers}, nil
		}
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval":
		r.Kind, r.Title = "approval", "Codex"
		command := p.Method == "item/commandExecution/requestApproval"
		mayApprove := false
		if command {
			r.Title = "Codex · " + v.Cwd
			r.Detail = v.Command
			mayApprove = v.Command != "" && v.Cwd != "" && (v.Kind == "" || v.Kind == "command" || v.Kind == "humanCommand")
			if v.Kind == "writeStdin" {
				r.Title = "Codex · stdin"
			}
			if v.EnvironmentID != "" {
				r.Detail += "\nEnvironment: " + v.EnvironmentID
			}
		} else {
			r.Title = "Codex · file changes"
			r.Detail = workspacePatchDetail(v.ItemID, p.change)
			mayApprove = r.Detail != "" && v.GrantRoot == ""
			if v.GrantRoot != "" {
				r.Detail += "\nGrant root: " + v.GrantRoot
			}
			r.ID = digest(r.ID + "\x00" + r.Detail)
		}
		if v.Reason != "" {
			r.Detail += "\n" + v.Reason
		}
		for _, extra := range []json.RawMessage{v.AdditionalPermissions, v.NetworkApprovalContext} {
			if len(extra) > 0 && string(extra) != "null" {
				r.Detail += "\n" + string(extra)
			}
		}
		if r.Detail != cleanTerminalText(r.Detail) || r.Title != cleanTerminalText(r.Title) {
			return pending, false
		}
		allowed := func(name string) bool {
			return v.AvailableDecisions == nil || slices.ContainsFunc(v.AvailableDecisions, func(raw json.RawMessage) bool { return string(raw) == fmt.Sprintf("%q", name) })
		}
		if mayApprove && allowed("accept") {
			r.Actions = append(r.Actions, "allow_once")
		}
		if allowed("decline") {
			r.Actions = append(r.Actions, "deny")
		}
		if allowed("cancel") {
			r.Actions = append(r.Actions, "cancel")
		}
		answer = func(q workspaceRequestFrame) (any, error) {
			if !slices.Contains(r.Actions, q.Decision) || len(q.Answers) != 0 {
				return nil, errProviderInvalid
			}
			return map[string]string{"decision": map[string]string{"allow_once": "accept", "deny": "decline", "cancel": "cancel"}[q.Decision]}, nil
		}
	default:
		return pending, false
	}
	if raw, err := json.Marshal(r); err != nil || len(raw) > 40<<10 || len(r.Actions) == 0 {
		return pending, false
	}
	pending = workspacePending{request: r, rpcID: p.ID, response: func(q workspaceRequestFrame) (any, error) {
		if q.RequestID != r.ID || !slices.Contains(r.Actions, q.Decision) {
			return nil, errProviderChanged
		}
		result, err := answer(q)
		if err != nil {
			return nil, err
		}
		return map[string]any{"id": p.ID, "result": result}, nil
	}}
	return pending, true
}

func workspaceElicitation(r *workspaceRequest, schema json.RawMessage) (func(workspaceRequestFrame) (any, error), error) {
	fields, err := elicitationFields(schema)
	if err != nil {
		return nil, errProviderAction
	}
	r.Actions = []string{"answer", "deny", "cancel"}
	for _, f := range fields {
		field := workspaceField{ID: f.ID, Type: f.Type, Label: f.Label, Required: f.Required}
		if field.Type == "string" {
			field.Type = "text"
		}
		for _, o := range f.Options {
			if field.Type == "text" {
				field.Type = "select"
			}
			field.Options = append(field.Options, o.ID)
			if o.Label != o.ID {
				r.Detail += "\n" + o.ID + " · " + o.Label
			}
		}
		if f.Description != "" {
			field.Label += "\n" + f.Description
		}
		r.Fields = append(r.Fields, field)
	}
	return func(q workspaceRequestFrame) (any, error) {
		action := map[string]string{"answer": "accept", "deny": "decline", "cancel": "cancel"}[q.Decision]
		spec := InteractionSpec{Kind: "elicitation", Fields: fields, SupportedActions: []string{"accept", "decline", "cancel"}}
		raw, err := json.Marshal(map[string]any{"answers": q.Answers})
		if err != nil || interactionAnswers(spec, action, string(raw)) != nil {
			return nil, errProviderInvalid
		}
		result := map[string]any{"action": action}
		if action == "accept" {
			result["content"] = q.Answers
		}
		return result, nil
	}, nil
}
