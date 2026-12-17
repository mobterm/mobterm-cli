package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"slices"

	"github.com/pelletier/go-toml/v2"
)

var errCodexMixedHooks = errors.New("user hooks exist in both hooks.json and config.toml; choose one representation; configuration unchanged")

// Raw messages preserve unrelated values, including integers too large for a
// float64. The existing position parser also rejects ambiguous duplicate keys.
func parseCodexJSON(data []byte) (map[string]json.RawMessage, map[string][]json.RawMessage, error) {
	root := map[string]json.RawMessage{}
	hooks := map[string][]json.RawMessage{}
	if data == nil {
		return root, hooks, nil
	}
	if !json.Valid(data) {
		return nil, nil, errors.New("invalid Codex hooks JSON")
	}
	if _, err := parseJSONC(data); err != nil {
		return nil, nil, err
	}
	if json.Unmarshal(data, &root) != nil || root == nil {
		return nil, nil, errors.New("invalid Codex hooks object")
	}
	if raw, ok := root["hooks"]; ok {
		if json.Unmarshal(raw, &hooks) != nil || hooks == nil {
			return nil, nil, errors.New("invalid Codex JSON events")
		}
		for _, groups := range hooks {
			if groups == nil {
				return nil, nil, errors.New("invalid Codex JSON matcher groups")
			}
			for _, group := range groups {
				var entry map[string]json.RawMessage
				if json.Unmarshal(group, &entry) != nil || entry == nil {
					return nil, nil, errors.New("invalid Codex JSON matcher group")
				}
			}
		}
	}
	return root, hooks, nil
}

func codexJSONBlock(executable string) string {
	var parsed map[string]any
	_ = toml.Unmarshal([]byte(codexNativeBlock(executable)), &parsed)
	encoded, _ := json.Marshal(parsed["hooks"])
	return string(encoded)
}

func equalHookJSON(a, b []byte) bool {
	var left, right any
	for i, data := range [][]byte{a, b} {
		d := json.NewDecoder(bytes.NewReader(data))
		d.UseNumber()
		v := &left
		if i == 1 {
			v = &right
		}
		if d.Decode(v) != nil {
			return false
		}
	}
	return reflect.DeepEqual(left, right)
}

func stripCodexJSON(data []byte, owned string) ([]byte, error) {
	return updateCodexGroups(data, owned, "")
}

// Replace each verified group in its own slot. Other groups can carry trust
// decisions keyed by index, and unrelated JSON retains its original bytes.
func updateCodexGroups(data []byte, previous, target string) ([]byte, error) {
	_, hooks, err := parseCodexJSON(data)
	if err != nil {
		return nil, diagnosticError("config_parse_failed", err)
	}
	decode := func(record string) (map[string][]json.RawMessage, error) {
		if record == "" {
			return nil, nil
		}
		var events map[string][]json.RawMessage
		if _, err := parseJSONC([]byte(record)); err != nil || json.Unmarshal([]byte(record), &events) != nil || len(events) == 0 {
			return nil, errors.New("invalid Codex JSON ownership")
		}
		for _, groups := range events {
			if len(groups) != 1 {
				return nil, errors.New("invalid owned Codex JSON group")
			}
		}
		return events, nil
	}
	old, err := decode(previous)
	if err != nil {
		return nil, diagnosticError("record_invalid", err)
	}
	next, err := decode(target)
	if err != nil {
		return nil, diagnosticError("record_invalid", err)
	}
	var edits []hookJSONEdit
	for _, event := range slices.Sorted(maps.Keys(old)) {
		match := -1
		for i, group := range hooks[event] {
			if equalHookJSON(group, old[event][0]) {
				if match >= 0 {
					return nil, diagnosticError("ownership_ambiguous", errors.New("duplicate managed Codex JSON group"))
				}
				match = i
			}
		}
		if match < 0 {
			code := "managed_semantics_changed"
			if len(hooks[event]) == 0 {
				code = "managed_component_removed"
			}
			return nil, diagnosticError(code, errors.New("managed Codex JSON group missing or changed"))
		}
		edit := hookJSONEdit{event: event, group: match, handler: -1}
		if groups := next[event]; len(groups) != 0 {
			edit.value = groups[0]
			delete(next, event)
			if equalHookJSON(old[event][0], edit.value) {
				continue
			}
		}
		edits = append(edits, edit)
	}
	for _, event := range slices.Sorted(maps.Keys(next)) {
		edits = append(edits, hookJSONEdit{event: event, group: -1, handler: -1, value: next[event][0]})
	}
	result, err := editHookJSON(data, edits, false)
	if err != nil {
		return nil, diagnosticError("edit_span_unavailable", err)
	}
	return result, nil
}

func codexJSONDocument(data []byte) (map[string]any, error) {
	if data == nil {
		return nil, nil
	}
	if _, _, err := parseCodexJSON(data); err != nil {
		return nil, diagnosticError("config_parse_failed", err)
	}
	var root map[string]any
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil {
		return nil, diagnosticError("config_parse_failed", err)
	}
	return root, nil
}

// Trust state is stored under hooks.state even for JSON definitions. It is not
// an inline event source and must never be moved or granted by the installer.
func selectCodexHookLayout(remaining map[string]any, cleanJSON []byte, previous HookRecord, executable string) (string, error) {
	if err := checkCodexNativeCommands(remaining, executable); err != nil {
		return "", err
	}
	jsonRoot, err := codexJSONDocument(cleanJSON)
	if err != nil {
		return "", err
	}
	if err := checkCodexNativeCommands(jsonRoot, executable); err != nil {
		return "", err
	}
	hasEvents := func(root map[string]any) bool {
		hooks, _ := root["hooks"].(map[string]any)
		for name, entries := range hooks {
			if groups, _ := entries.([]any); name != "state" && len(groups) > 0 {
				return true
			}
		}
		return false
	}
	hasTOML, hasJSON := hasEvents(remaining), hasEvents(jsonRoot)
	if hasTOML && hasJSON {
		return "", diagnosticError("hook_sources_mixed", errCodexMixedHooks)
	}
	if hasTOML || (!hasJSON && previous.CodexNative != "") {
		return "toml", nil
	}
	return "json", nil
}

// Only refine a failed ownership lookup. A match in a different file is
// diagnostic evidence: never pass those coordinates to an editor or trust key.
func codexSourceLookupError(lookupErr error, data, jsonData []byte, r HookRecord, executable string) error {
	d, ok := errors.AsType[*integrationError](lookupErr)
	if !ok || (d.code != "managed_component_removed" && d.code != "managed_semantics_changed") {
		return lookupErr
	}
	tomlRoot, _, err := codexNativeRemainder(data, "")
	if err != nil {
		return err
	}
	jsonRoot, err := codexJSONDocument(jsonData)
	if err != nil {
		return err
	}
	origin, alternate := tomlRoot, jsonRoot
	if r.CodexJSON != "" {
		origin, alternate = jsonRoot, tomlRoot
	}
	originCount := 0
	if err := visitCodexNativeCommands(origin, executable, func(string, any) { originCount++ }); err != nil {
		return err
	}
	expected, _ := codexRecordEvents(r) // caller verified the record against the executable
	matched := map[string]bool{}
	alternateCount := 0
	err = visitCodexNativeCommands(alternate, executable, func(event string, group any) {
		alternateCount++
		groups, _ := expected[event].([]any)
		if len(groups) != 1 {
			return
		}
		want, _ := codexManagedGroup(groups[0])
		actual, ok := codexManagedGroup(group)
		if ok && actual == want {
			matched[event] = true
		}
	})
	if err != nil {
		return err
	}
	if alternateCount > 0 && originCount > 0 {
		return diagnosticError("hook_sources_mixed", errCodexMixedHooks)
	}
	if alternateCount > 0 && alternateCount == len(expected) && len(matched) == len(expected) {
		return diagnosticError("config_source_changed", errors.New("recorded Codex hook groups are in a different source"))
	}
	if alternateCount > 0 || (originCount > 0 && d.code == "managed_component_removed") {
		return diagnosticError("ownership_ambiguous", errors.New("cannot uniquely locate all recorded Codex hook groups"))
	}
	return lookupErr
}

func codexHookRemainders(data, jsonData []byte, r HookRecord, executable string) (map[string]any, []byte, error) {
	remaining, _, err := codexNativeRemainder(data, r.CodexNative)
	if err != nil {
		return nil, nil, codexSourceLookupError(err, data, jsonData, r, executable)
	}
	cleanJSON, err := stripCodexJSON(jsonData, r.CodexJSON)
	if err != nil {
		return nil, nil, codexSourceLookupError(err, data, jsonData, r, executable)
	}
	return remaining, cleanJSON, nil
}

// Keep only commands still present in the recorded source. An explicit
// install can fill holes without taking over a replacement or discarding
// sibling user hooks. Reconciliation deliberately requires the full record.
func currentCodexHooks(data, jsonData []byte, r HookRecord, executable string) (HookRecord, error) {
	if r.Agent == "" && r.Managed == "" {
		return r, nil
	}
	expected, err := codexNotifyRecord(r, "")
	if err != nil || r.Agent != "codex" || !codexOwnedCommands(r, expected[0]) {
		return HookRecord{}, diagnosticError("record_invalid", errors.New("invalid Codex ownership"))
	}
	_, _, argv, err := rootNotify(data)
	if err != nil {
		return HookRecord{}, diagnosticError("config_parse_failed", err)
	}
	if !reflect.DeepEqual(argv, expected) {
		if recursiveNotify(argv, expected[0]) || recursiveNotify(argv, executable) {
			return HookRecord{}, diagnosticError("managed_semantics_changed", errors.New("managed Codex notify changed"))
		}
		r.Managed = ""
		if len(argv) > 0 || data == nil {
			// A replaced notifier or deleted configuration supersedes the old chain.
			r.Original, r.Chain = "", nil
		}
	}
	if r.CodexNative != "" || r.CodexJSON != "" {
		r, err = currentCodexGroups(data, jsonData, r, expected[0])
		if err != nil {
			return r, err
		}
	}
	if r.Managed == "" && r.CodexNative == "" && r.CodexJSON == "" {
		return HookRecord{}, nil
	}
	if executable != expected[0] {
		return r, diagnosticError("cli_path_changed", errors.New("installed Codex commands use a different CLI"))
	}
	return r, nil
}

func currentCodexGroups(data, jsonData []byte, r HookRecord, executable string) (HookRecord, error) {
	source, _, err := codexNativeRemainder(data, "")
	if err != nil {
		return r, err
	}
	other, err := codexJSONDocument(jsonData)
	if err != nil {
		return r, err
	}
	if r.CodexJSON != "" {
		source, other = other, source
	}
	if err := checkCodexNativeCommands(other, executable); err != nil {
		missing := diagnosticError("managed_component_removed", errors.New("Codex native hooks missing"))
		return r, codexSourceLookupError(missing, data, jsonData, r, executable)
	}
	expected, _ := codexRecordEvents(r)
	present := make(map[string]any)
	ambiguous := false
	err = visitCodexNativeCommands(source, executable, func(event string, group any) {
		groups, _ := expected[event].([]any)
		if len(groups) != 1 || present[event] != nil || !reflect.DeepEqual(groups[0], group) {
			ambiguous = true
			return
		}
		present[event] = groups
	})
	if err != nil {
		return r, err
	}
	if ambiguous {
		return r, diagnosticError("ownership_ambiguous", errors.New("duplicate or edited Codex command"))
	}
	switch {
	case len(present) == len(expected):
		return r, nil
	case len(present) == 0:
		r.CodexNative, r.CodexJSON = "", ""
	case r.CodexJSON != "":
		raw, err := json.Marshal(present)
		if err != nil {
			return r, err
		}
		r.CodexJSON = string(raw)
	default:
		raw, err := toml.Marshal(map[string]any{"hooks": present})
		if err != nil {
			return r, err
		}
		r.CodexNative = string(raw)
	}
	return r, nil
}

func inspectCodexLayout(data, jsonData []byte, r HookRecord, executable string) (string, string, error) {
	remaining, cleanJSON, err := codexHookRemainders(data, jsonData, r, executable)
	if err != nil {
		return "", "", err
	}
	layout, err := selectCodexHookLayout(remaining, cleanJSON, r, executable)
	return layout, codexStateChange(data, data, jsonData, jsonData, r.Path, r, r, true), err
}

func editCodexLayout(data []byte, action, path, executable string, r HookRecord) ([]byte, HookRecord, *hookFileChange, error) {
	// Removing a TOML-only record needs no access to unrelated JSON hooks.
	if action == "uninstall" && r.CodexJSON == "" {
		current, err := currentCodexHooks(data, nil, r, executable)
		if err != nil {
			return nil, r, nil, err
		}
		result, record, err := editCodexWithNative(data, action, path, executable, current, false)
		return result, record, nil, err
	}
	jsonData, file, err := readHookFile(filepath.Join(filepath.Dir(path), "hooks.json"))
	if err != nil {
		return nil, r, nil, err
	}
	recorded := executable
	if action == "install" && r.Managed != "" {
		argv, err := codexNotifyRecord(r, "")
		if err != nil {
			return nil, r, nil, err
		}
		recorded = argv[0]
	}
	current, err := currentCodexHooks(data, jsonData, r, recorded)
	if err != nil {
		return nil, r, nil, err
	}
	return renderCodexLayout(data, jsonData, file, action, path, recorded, executable, current)
}

func renderCodexLayout(data, jsonData []byte, file hookFileChange, action, path, recorded, executable string, r HookRecord) ([]byte, HookRecord, *hookFileChange, error) {
	original := r
	if !codexOwnedCommands(r, recorded) {
		return nil, r, nil, diagnosticError("record_invalid", errors.New("invalid Codex native ownership"))
	}
	remaining, cleanJSON, err := codexHookRemainders(data, jsonData, r, recorded)
	if err != nil {
		return nil, r, nil, err
	}
	layout := ""
	if action != "uninstall" {
		layout, err = selectCodexHookLayout(remaining, cleanJSON, r, executable)
		if err != nil {
			return nil, r, nil, err
		}
		if action == "reconcile" && (layout == "json" && r.CodexNative != "" || layout == "toml" && r.CodexJSON != "") {
			return nil, r, nil, diagnosticError("config_source_changed", errors.New("Codex hook source changed"))
		}
	}
	result, record, err := editCodex(data, action, path, executable, r)
	if err != nil {
		return nil, r, nil, err
	}
	target := ""
	if layout == "toml" {
		target = codexNativeBlock(executable)
	}
	native, err := editNativeTOML(result, r.CodexNative, target, executable)
	if err != nil {
		return nil, r, nil, err
	}
	if target != "" && bytes.Equal(result, native) {
		target = r.CodexNative
	}
	result = native
	record.CodexNative, record.CodexJSON = target, ""
	if layout == "json" {
		record.CodexJSON = codexJSONBlock(executable)
		if equalHookJSON([]byte(original.CodexJSON), []byte(record.CodexJSON)) {
			record.CodexJSON = original.CodexJSON
		}
		cleanJSON, err = updateCodexGroups(jsonData, original.CodexJSON, record.CodexJSON)
		if err != nil {
			return nil, original, nil, err
		}
	}
	// Repeated installs preserve the existing bytes, mode and modification time.
	if equalHookJSON(jsonData, cleanJSON) {
		cleanJSON = jsonData
	}
	file.After, file.AfterSHA = cleanJSON, digest(string(cleanJSON))
	file.AfterExists = file.BeforeExists || cleanJSON != nil
	if len(cleanJSON) > 2*1024*1024 {
		return nil, original, nil, diagnosticError("config_too_large", errors.New("Codex JSON hooks exceed size limit"))
	}
	if action != "reconcile" && (!bytes.Equal(data, result) || !bytes.Equal(cleanJSON, jsonData)) {
		if code := codexStateChange(data, result, jsonData, cleanJSON, path, r, record, false); code != "" {
			return nil, original, nil, diagnosticError(code, errors.New("cannot preserve Codex hook state"))
		}
	}
	return result, record, &file, nil
}
