package cli

import (
	"encoding/json"
	"slices"
	"strings"
)

type workspaceACPOption struct{ OptionID, Kind, Name string }

func (t *workspaceACPTurn) request(id json.RawMessage, method string, raw json.RawMessage) error {
	session := t.out.Session.NativeID
	agy := t.out.Session.Agent == "antigravity"
	provider := "OpenCode"
	if agy {
		provider = "Antigravity CLI"
	} else if t.out.Session.Agent == "omp" {
		provider = "Oh My Pi"
	}
	if !validWorkspaceRPCID(id) || len(raw) > 32<<10 || !uniqueJSONKeys(raw) || t.seen[string(id)] || len(t.seen) >= 512 || len(liveWorkspaceRequests(t.out.Session)) >= 32 {
		return errProviderUnknown
	}
	var p struct {
		SessionID, Mode, Message  string
		ToolCall, RequestedSchema json.RawMessage
		Options                   []workspaceACPOption
	}
	if json.Unmarshal(raw, &p) != nil || p.SessionID != session {
		return errProviderChanged
	}
	r := workspaceRequest{ID: digest(strings.Join([]string{session, t.operation, string(id), method, string(raw)}, "\x00"))}
	var answer func(workspaceRequestFrame) (any, error)
	switch method {
	case "session/request_permission":
		if t.out.Session.Agent == "omp" {
			// OMP uses a form for tool approval. Do not inherit OpenCode's IDs.
			return errProviderAction
		}
		var tool struct {
			Name, Title, ToolCallID string
			RawInput                map[string]json.RawMessage
		}
		if json.Unmarshal(p.ToolCall, &tool) != nil || !nativeInteractionID(tool.ToolCallID) || cleanTerminalText(string(p.ToolCall)) != string(p.ToolCall) {
			return errProviderAction
		}
		if agy && strings.HasPrefix(tool.ToolCallID, "interaction_") {
			var err error
			answer, err = workspaceAntigravityQuestion(&r, tool.Title, p.Options)
			if err != nil {
				return err
			}
			break
		}
		if agy && tool.Name == "" {
			tool.Name = tool.Title
		}
		decisions := map[string]string{}
		used := map[string]bool{}
		for _, opt := range p.Options {
			if !nativeInteractionID(opt.OptionID) || used[opt.OptionID] {
				return errProviderAction
			}
			used[opt.OptionID] = true
			switch opt.Kind {
			case "allow_once":
				// OpenCode uses fixed IDs. agy identifies the single-use
				// choices by kind. Never authorize an opaque tool reference.
				if agy && decisions["allow_once"] != "" {
					return errProviderAction
				}
				if (agy || opt.OptionID == "once") && nativeInteractionID(tool.Name) && len(tool.RawInput) != 0 {
					decisions["allow_once"] = opt.OptionID
				}
			case "reject_once":
				if agy && decisions["deny"] != "" {
					return errProviderAction
				}
				if agy || opt.OptionID == "reject" {
					decisions["deny"] = opt.OptionID
				}
			}
		}
		r.Kind = "approval"
		r.Title = provider
		if tool.Name != "" {
			r.Title += " · " + providerText(tool.Name, 128)
		}
		r.Detail = string(p.ToolCall)
		if decisions["allow_once"] != "" {
			r.Actions = append(r.Actions, "allow_once")
		}
		if decisions["deny"] != "" {
			r.Actions = append(r.Actions, "deny")
			if !agy {
				r.Detail = "Rejecting can also cancel other pending permissions in this OpenCode session.\n" + r.Detail
			}
		}
		answer = func(q workspaceRequestFrame) (any, error) {
			if len(q.Answers) != 0 || decisions[q.Decision] == "" {
				return nil, errProviderInvalid
			}
			return map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": decisions[q.Decision]}}, nil
		}
	case "elicitation/create":
		if p.Mode != "form" || p.Message == "" || cleanTerminalText(p.Message) != p.Message {
			return errProviderAction
		}
		r.Kind, r.Title, r.Detail = "elicitation", provider, p.Message
		var err error
		if t.out.Session.Agent == "omp" && strings.HasPrefix(p.Message, "Allow tool: ") {
			answer, err = workspaceOMPApproval(&r, p.RequestedSchema)
		} else {
			answer, err = workspaceElicitation(&r, workspaceACPSchema(p.RequestedSchema))
		}
		if err != nil {
			return err
		}
	default:
		return errProviderAction
	}
	if b, err := json.Marshal(r); err != nil || len(b) > 40<<10 || len(r.Actions) == 0 {
		return errProviderAction
	}
	t.seen[string(id)] = true
	t.run.add(workspacePending{request: r, rpcID: id, response: func(q workspaceRequestFrame) (any, error) {
		if q.RequestID != r.ID || q.Pair != t.pair || !slices.Contains(r.Actions, q.Decision) {
			return nil, errProviderChanged
		}
		result, err := answer(q)
		if err != nil {
			return nil, err
		}
		return map[string]any{"jsonrpc": "2.0", "id": id, "result": result}, nil
	}})
	return nil
}

// ACP uses oneOf and array items.anyOf with {const,title}. Normalize only
// those exact shapes before applying MobTerm's shared schema validator.
func workspaceACPSchema(raw json.RawMessage) json.RawMessage {
	var schema map[string]json.RawMessage
	var properties map[string]map[string]json.RawMessage
	if interactionJSON(raw, &schema) != nil || interactionJSON(schema["properties"], &properties) != nil {
		return nil
	}
	enum := func(dst map[string]json.RawMessage, key string) bool {
		var values []struct{ Const, Title, Description string }
		if interactionJSON(dst[key], &values) != nil || len(values) == 0 || len(values) > 64 || dst["enum"] != nil || dst["enumNames"] != nil {
			return false
		}
		ids, names := []string{}, []string{}
		for _, v := range values {
			if !nativeInteractionID(v.Const) || !nativeInteractionID(v.Title) || slices.Contains(ids, v.Const) {
				return false
			}
			if v.Description != "" {
				v.Title += " · " + v.Description
			}
			ids, names = append(ids, v.Const), append(names, v.Title)
		}
		dst["enum"], _ = json.Marshal(ids)
		dst["enumNames"], _ = json.Marshal(names)
		delete(dst, key)
		return true
	}
	for _, prop := range properties {
		if prop["oneOf"] != nil && !enum(prop, "oneOf") {
			return nil
		}
		if prop["items"] != nil {
			var items map[string]json.RawMessage
			if interactionJSON(prop["items"], &items) != nil {
				return nil
			}
			if items["anyOf"] != nil {
				if len(items) != 1 || !enum(items, "anyOf") {
					return nil
				}
				items["type"] = json.RawMessage(`"string"`)
				prop["items"], _ = json.Marshal(items)
			}
		}
	}
	schema["properties"], _ = json.Marshal(properties)
	body, _ := json.Marshal(schema)
	return body
}

// agy can encode single-choice questions as permission requests. Keep these
// separate from approvals even when a choice has an allow_once kind.
func workspaceAntigravityQuestion(r *workspaceRequest, title string, options []workspaceACPOption) (func(workspaceRequestFrame) (any, error), error) {
	if strings.TrimSpace(title) == "" || cleanTerminalText(title) != title || len(options) == 0 || len(options) > 64 {
		return nil, errProviderAction
	}
	field := workspaceField{ID: "choice", Label: title, Type: "select", Required: true}
	choices := map[string]string{}
	ids := map[string]bool{}
	for _, o := range options {
		if !nativeInteractionID(o.OptionID) || ids[o.OptionID] || !nativeInteractionID(o.Name) || choices[o.Name] != "" || o.Kind != "allow_once" && o.Kind != "reject_once" {
			return nil, errProviderAction
		}
		ids[o.OptionID], choices[o.Name] = true, o.OptionID
		field.Options = append(field.Options, o.Name)
	}
	r.Kind, r.Title, r.Fields, r.Actions = "question", "Antigravity CLI", []workspaceField{field}, []string{"answer", "cancel"}
	return func(q workspaceRequestFrame) (any, error) {
		if q.Decision == "cancel" && len(q.Answers) == 0 {
			return map[string]any{"outcome": map[string]string{"outcome": "cancelled"}}, nil
		}
		var label string
		if q.Decision != "answer" || len(q.Answers) != 1 || json.Unmarshal(q.Answers[field.ID], &label) != nil || choices[label] == "" {
			return nil, errProviderInvalid
		}
		return map[string]any{"outcome": map[string]string{"outcome": "selected", "optionId": choices[label]}}, nil
	}, nil
}

// OMP labels a single call "Approve" even with a session option. It uses
// "Approve Once" when it also offers scoped grants. Never forward the menu.
func workspaceOMPApproval(r *workspaceRequest, schema json.RawMessage) (func(workspaceRequestFrame) (any, error), error) {
	fields, err := elicitationFields(schema)
	if err != nil || len(fields) != 1 || fields[0].ID != "value" || !fields[0].Required || fields[0].Type != "string" {
		return nil, errProviderAction
	}
	var options []string
	for _, option := range fields[0].Options {
		options = append(options, option.ID)
	}
	if !slices.Contains(options, "Deny") {
		return nil, errProviderAction
	}
	r.Kind = "approval"
	header, detail, _ := strings.Cut(r.Detail, "\n")
	tool := strings.TrimPrefix(header, "Allow tool: ")
	once := ""
	if slices.Equal(options, []string{"Approve", "Deny"}) ||
		slices.Equal(options, []string{"Approve", "Approve " + tool + " for this session", "Deny"}) {
		once = "Approve"
	} else if slices.Contains(options, "Approve Once") {
		once = "Approve Once"
	}
	// The header can include an origin and an approval reason even when the
	// tool supplied no arguments. Neither identifies what will be executed.
	hasInput := false
	for line := range strings.SplitSeq(detail, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "Reason:") && !strings.HasPrefix(line, "Origin:") {
			hasInput = true
			break
		}
	}
	if once != "" && nativeInteractionID(strings.TrimSpace(tool)) && hasInput && !strings.Contains(detail, "ch elided…]") {
		r.Actions = append(r.Actions, "allow_once")
	}
	r.Actions = append(r.Actions, "deny")
	return func(q workspaceRequestFrame) (any, error) {
		if len(q.Answers) != 0 || !slices.Contains(r.Actions, q.Decision) {
			return nil, errProviderInvalid
		}
		if q.Decision == "deny" {
			return map[string]string{"action": "decline"}, nil
		}
		return map[string]any{"action": "accept", "content": map[string]string{"value": once}}, nil
	}, nil
}
