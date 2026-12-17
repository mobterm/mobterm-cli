package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"
)

func codexNativeEnablement(data []byte) (bool, error) {
	var config map[string]any
	if toml.Unmarshal(data, &config) != nil {
		return false, diagnosticError("config_parse_failed", errors.New("invalid Codex TOML"))
	}
	managed, ok := config["allow_managed_hooks_only"].(bool)
	if !ok && config["allow_managed_hooks_only"] != nil {
		return false, diagnosticError("enablement_unconfirmed", errors.New("invalid managed hooks policy"))
	}
	features, ok := config["features"].(map[string]any)
	if !ok && config["features"] != nil {
		return false, diagnosticError("enablement_unconfirmed", errors.New("invalid Codex features"))
	}
	for _, key := range []string{"hooks", "codex_hooks"} {
		if value, present := features[key]; present {
			enabled, ok := value.(bool)
			if !ok {
				return false, diagnosticError("enablement_unconfirmed", errors.New("invalid hook feature setting"))
			}
			return !managed && enabled, nil
		}
	}
	return !managed, nil
}

func codexNativeTemplateCurrent(layout string, r HookRecord, executable string) bool {
	if layout == "json" {
		return equalHookJSON([]byte(r.CodexJSON), []byte(codexJSONBlock(executable)))
	}
	var saved, target map[string]any
	return toml.Unmarshal([]byte(r.CodexNative), &saved) == nil && toml.Unmarshal([]byte(codexNativeBlock(executable)), &target) == nil && reflect.DeepEqual(saved, target)
}

var codexNativeEvents = []string{"UserPromptSubmit", "PreToolUse", "PostToolUse", "PermissionRequest", "Interrupt", "SessionStart", "SessionEnd"}

func codexNativeBlock(executable string) string {
	var b strings.Builder
	b.WriteString("\n# mobterm-cli managed native hooks v2\n")
	for _, event := range codexNativeEvents {
		b.WriteString(codexNativeGroup(executable, event))
	}
	b.WriteString("# end mobterm-cli managed native hooks\n")
	return b.String()
}

func codexNativeGroup(executable, event string) string {
	command := shellQuote(executable) + " observe --source codex"
	timeout := "3"
	if event == "PermissionRequest" {
		command = shellQuote(executable) + " approval wait --source codex"
		timeout = "130"
	}
	encoded, _ := json.Marshal(command)
	return "[[hooks." + event + "]]\n[[hooks." + event + ".hooks]]\ntype = \"command\"\ncommand = " + string(encoded) + "\ntimeout = " + timeout + "\n"
}

// Match complete, unique historical groups at their event and preserve their
// positions. The remaining document is a semantic reference, never serialized
// back into a user's configuration.
func codexNativeRemainder(data []byte, owned string) (map[string]any, map[string]int, error) {
	var actual map[string]any
	if toml.Unmarshal(data, &actual) != nil {
		return nil, nil, diagnosticError("config_parse_failed", errors.New("invalid Codex TOML"))
	}
	indices := map[string]int{}
	if owned == "" {
		return actual, indices, nil
	}
	var block map[string]any
	if toml.Unmarshal([]byte(owned), &block) != nil || len(block) != 1 {
		return nil, nil, diagnosticError("record_invalid", errors.New("invalid recorded native hooks"))
	}
	want, ok := block["hooks"].(map[string]any)
	if !ok || len(want) == 0 {
		return nil, nil, diagnosticError("record_invalid", errors.New("invalid recorded native hook events"))
	}
	hooks, ok := actual["hooks"].(map[string]any)
	if !ok && actual["hooks"] != nil {
		return nil, nil, diagnosticError("config_parse_failed", errors.New("invalid hooks table"))
	}
	for _, event := range slices.Sorted(maps.Keys(want)) {
		entries := want[event]
		expected, ok := entries.([]any)
		if !ok || len(expected) != 1 {
			return nil, nil, diagnosticError("record_invalid", errors.New("invalid recorded native hook group"))
		}
		current, ok := hooks[event].([]any)
		if !ok && hooks[event] != nil {
			return nil, nil, diagnosticError("config_parse_failed", errors.New("invalid native hook event"))
		}
		if len(current) == 0 {
			return nil, nil, diagnosticError("managed_component_removed", errors.New("recorded native hook missing"))
		}
		index := -1
		for i, group := range current {
			if reflect.DeepEqual(group, expected[0]) {
				if index >= 0 {
					return nil, nil, diagnosticError("ownership_ambiguous", errors.New("duplicate native hook candidates"))
				}
				index = i
			}
		}
		if index < 0 {
			return nil, nil, diagnosticError("managed_semantics_changed", errors.New("native hook differs from ownership record"))
		}
		indices[event] = index
		if len(current) == 1 {
			delete(hooks, event)
		} else {
			hooks[event] = append(current[:index], current[index+1:]...)
		}
	}
	if len(hooks) == 0 {
		delete(actual, "hooks")
	}
	return actual, indices, nil
}

var errCodexSpan = diagnosticError("edit_span_unavailable", errors.New("cannot safely isolate the managed Codex hook edit"))

type codexTOMLEdit struct {
	start, end int
	value      string
}

// editNativeTOML changes historical timeout values in their original slots,
// adds new events at the end, or removes only expressions in proven AOT slots.
// Other TOML representations still admit read-only ownership checks.
func editNativeTOML(data []byte, previous, target, executable string) ([]byte, error) {
	remaining, indices, err := codexNativeRemainder(data, previous)
	if err != nil {
		return nil, err
	}
	var old, next struct{ Hooks map[string][]map[string]any }
	if toml.Unmarshal([]byte(previous), &old) != nil || toml.Unmarshal([]byte(target), &next) != nil {
		return nil, errCodexSpan
	}
	if reflect.DeepEqual(old.Hooks, next.Hooks) {
		return data, nil
	}
	validate := func(out []byte) ([]byte, error) {
		after, _, err := codexNativeRemainder(out, target)
		if err != nil || !maps.EqualFunc(remaining, after, reflect.DeepEqual) {
			return nil, errCodexSpan
		}
		return out, nil
	}
	if target == "" && previous != "" && bytes.Count(data, []byte(previous)) == 1 {
		if stripped, e := validate(bytes.Replace(data, []byte(previous), nil, 1)); e == nil {
			return stripped, nil
		}
	}
	if previous == "" {
		return validate(append(append([]byte{}, data...), target...))
	}

	var edits []codexTOMLEdit
	var parser unstable.Parser
	parser.KeepComments = true
	parser.Reset(data)
	counts := map[string]int{}
	event := ""
	var group, handler bool
	for parser.NextExpression() {
		n := parser.Expression()
		if n.Kind == unstable.Comment {
			continue
		}
		var keys []string
		keyNodes := n.Key()
		keyNodes.Next()
		firstKey := int(keyNodes.Node().Raw.Offset)
		keys = append(keys, string(keyNodes.Node().Data))
		for keyNodes.Next() {
			keys = append(keys, string(keyNodes.Node().Data))
		}
		if n.Kind != unstable.KeyValue {
			group, handler = false, false
			if n.Kind != unstable.ArrayTable || len(keys) < 2 || keys[0] != "hooks" {
				continue
			}
			event = keys[1]
			if len(keys) == 2 {
				counts[event]++
			}
			index, owned := indices[event]
			if !owned || counts[event]-1 != index {
				continue
			}
			group = len(keys) == 2
			handler = len(keys) == 3 && keys[2] == "hooks"
		}
		if !group && !handler {
			continue
		}
		if len(next.Hooks[event]) == 0 {
			start := bytes.LastIndexByte(data[:firstKey], '\n') + 1
			last := firstKey
			if n.Kind == unstable.KeyValue {
				value := n.Value().Raw
				if value.Length == 0 || n.Value().Kind == unstable.Array || n.Value().Kind == unstable.InlineTable {
					return nil, errCodexSpan
				}
				last = int(value.Offset + value.Length)
			}
			end := len(data)
			if comment := n.Next(); comment.Valid() && comment.Kind == unstable.Comment {
				end = int(comment.Raw.Offset)
			} else if newline := bytes.IndexByte(data[last:], '\n'); newline >= 0 {
				end = last + newline + 1
			}
			edits = append(edits, codexTOMLEdit{start: start, end: end})
		} else if handler && n.Kind == unstable.KeyValue && len(keys) == 1 && (keys[0] == "timeout" || keys[0] == "command") && !reflect.DeepEqual(old.Hooks[event], next.Hooks[event]) {
			handlers, ok := next.Hooks[event][0]["hooks"].([]any)
			if !ok || len(handlers) != 1 {
				return nil, errCodexSpan
			}
			fields, _ := handlers[0].(map[string]any)
			var replacement string
			if keys[0] == "timeout" {
				timeout, ok := fields["timeout"].(int64)
				if !ok || n.Value().Kind != unstable.Integer {
					return nil, errCodexSpan
				}
				replacement = strconv.FormatInt(timeout, 10)
			} else {
				command, ok := fields["command"].(string)
				if !ok || n.Value().Kind != unstable.String {
					return nil, errCodexSpan
				}
				if command == string(n.Value().Data) {
					continue
				}
				encoded, _ := json.Marshal(command)
				replacement = string(encoded)
			}
			raw := n.Value().Raw
			edits = append(edits, codexTOMLEdit{int(raw.Offset), int(raw.Offset + raw.Length), replacement})
		}
	}
	if parser.Error() != nil {
		return nil, errCodexSpan
	}
	var result bytes.Buffer
	last := 0
	for _, edit := range edits {
		if edit.start < last || edit.end > len(data) {
			return nil, errCodexSpan
		}
		result.Write(data[last:edit.start])
		result.WriteString(edit.value)
		last = edit.end
	}
	result.Write(data[last:])
	// Only append generated definitions for newly supported events. Keep
	// existing event slots and their state keys in both sources unchanged.
	for _, event := range codexNativeEvents {
		if len(next.Hooks[event]) != 0 && len(old.Hooks[event]) == 0 {
			result.WriteByte('\n')
			result.WriteString(codexNativeGroup(executable, event))
		}
	}
	return validate(result.Bytes())
}

func editCodexWithNative(data []byte, action, path, executable string, r HookRecord, installNative bool) ([]byte, HookRecord, error) {
	if !codexOwnedCommands(r, executable) {
		return nil, r, diagnosticError("record_invalid", errors.New("invalid Codex native ownership"))
	}
	remaining, _, err := codexNativeRemainder(data, r.CodexNative)
	if err != nil {
		return nil, r, err
	}
	if action != "uninstall" {
		if err := checkCodexNativeCommands(remaining, executable); err != nil {
			return nil, r, err
		}
	}
	result, record, err := editCodex(data, action, path, executable, r)
	if err != nil {
		return nil, r, err
	}
	target := ""
	if action != "uninstall" && (installNative || r.CodexNative != "") {
		target = codexNativeBlock(executable)
	}
	out, err := editNativeTOML(result, r.CodexNative, target, executable)
	if err != nil {
		return nil, r, err
	}
	if target != "" && bytes.Equal(out, result) {
		target = r.CodexNative
	}
	record.CodexNative = target
	if !bytes.Equal(out, data) {
		if code := codexStateChange(data, out, nil, nil, path, r, record, false); code != "" {
			return nil, r, diagnosticError(code, errors.New("cannot preserve Codex hook state"))
		}
	}
	return out, record, nil
}

func codexExecutableHandler(value any, executable string) bool {
	handler, _ := value.(map[string]any)
	command, _ := handler["command"].(string)
	return handler["type"] == "command" && (strings.Contains(command, "mobterm-cli") || strings.Contains(command, shellQuote(executable))) && (strings.Contains(command, "observe --source codex") || strings.Contains(command, "approval wait --source codex"))
}

func checkCodexNativeCommands(root map[string]any, executable string) error {
	found := false
	err := visitCodexNativeCommands(root, executable, func(string, any) { found = true })
	if err != nil {
		return err
	}
	if found {
		return diagnosticError("ownership_ambiguous", errors.New("unowned Codex native command"))
	}
	return nil
}

func visitCodexNativeCommands(root map[string]any, executable string, visit func(event string, group any)) error {
	bad := diagnosticError("config_parse_failed", errors.New("unrecognized Codex hook definition"))
	hooks, ok := root["hooks"].(map[string]any)
	if !ok && root["hooks"] != nil {
		return bad
	}
	for event, raw := range hooks {
		if event == "state" {
			continue
		}
		groups, ok := raw.([]any)
		if !ok {
			return bad
		}
		for _, g := range groups {
			group, ok := g.(map[string]any)
			if !ok {
				return bad
			}
			if _, present := group["hooks"]; !present {
				continue
			} // Hooks default to an empty list.
			handlers, ok := group["hooks"].([]any)
			if !ok {
				return bad
			}
			for _, h := range handlers {
				handler, ok := h.(map[string]any)
				if !ok {
					return bad
				}
				switch handler["type"] {
				case "command":
					if _, ok := handler["command"].(string); !ok {
						return bad
					}
					if codexExecutableHandler(h, executable) {
						visit(event, group)
					}
				case "mcp_tool", "prompt", "agent": // Only command handlers execute the command field.
				default:
					return bad
				}
			}
		}
	}
	return nil
}
