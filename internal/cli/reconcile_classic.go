package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

func classicResult(status, reason, activation string) reconcileComponent {
	return reconcileComponent{Component: "hooks", Status: status, Reason: reason, Activation: activation}
}

func classicAttention(reason string) reconcileComponent {
	row := classicResult("attention", reason, "unknown")
	if reason == "pending_conflict" {
		return row.withDiagnostic("pending_operation_conflict", "transaction")
	}
	return row
}

// Codex keys trust and enablement by source path, event, group and handler
// index. Never let a changed template transfer someone else's stored choice.
func codexStateChange(before, after, beforeJSON, afterJSON []byte, path string, previous, target HookRecord, checkEnabled bool) string {
	var oldConfig, newConfig struct {
		Hooks map[string]any `toml:"hooks" json:"hooks"`
	}
	if toml.Unmarshal(before, &oldConfig) != nil || toml.Unmarshal(after, &newConfig) != nil {
		return "config_parse_failed"
	}
	states, ok := oldConfig.Hooks["state"].(map[string]any)
	if !ok && oldConfig.Hooks["state"] != nil {
		return "enablement_unconfirmed"
	}
	if len(states) == 0 {
		return ""
	}
	var oldJSON, newJSON struct {
		Hooks map[string]any `toml:"hooks" json:"hooks"`
	}
	// Preserve numeric identity when comparing user handlers bound to trust.
	for _, source := range []struct {
		data []byte
		dest any
	}{{beforeJSON, &oldJSON}, {afterJSON, &newJSON}} {
		if len(source.data) > 0 {
			d := json.NewDecoder(bytes.NewReader(source.data))
			d.UseNumber()
			if d.Decode(source.dest) != nil {
				return "config_parse_failed"
			}
		}
	}
	oldOwned, _ := codexRecordEvents(previous)
	nextOwned, _ := codexRecordEvents(target)
	stateKeys := slices.Sorted(maps.Keys(states))
	keyCount := map[string]int{}
	for _, key := range stateKeys {
		keyCount[strings.TrimSpace(key)]++
	}
	for _, source := range []struct {
		path      string
		old, next map[string]any
	}{
		{path, oldConfig.Hooks, newConfig.Hooks},
		{filepath.Join(filepath.Dir(path), "hooks.json"), oldJSON.Hooks, newJSON.Hooks},
	} {
		// If a removed group shifts two identical user groups, comparing
		// only the occupant's content would silently reassign its state.
		shifted := map[string]int{}
		for event, raw := range source.old {
			prev, _ := raw.([]any)
			next, _ := source.next[event].([]any)
			if len(prev) == len(next) {
				continue
			}
			first := 0
			for first < len(prev) && first < len(next) && reflect.DeepEqual(prev[first], next[first]) {
				first++
			}
			shifted[event] = first
		}
		sources := []string{source.path}
		selected, e := configPath("codex")
		if e == nil && selected != path && sameAgentConfigPath("codex", selected, path) {
			if source.path != path {
				selected = filepath.Join(filepath.Dir(selected), "hooks.json")
			}
			sources = append(sources, selected)
		}
		if resolved, e := userConfigTarget(source.path); e == nil && !slices.Contains(sources, resolved) {
			sources = append(sources, resolved)
		}
		for _, rawKey := range stateKeys {
			key := strings.TrimSpace(rawKey)
			entry := states[rawKey]
			var position string
			for _, candidate := range sources {
				if suffix, ok := strings.CutPrefix(key, candidate+":"); ok {
					position = suffix
					break
				}
			}
			if position == "" {
				continue
			}
			slot, ok := parseCodexStateSlot(position)
			if !ok {
				continue
			}
			prev, oldGroup := slot.handlerIn(source.old)
			next, newGroup := slot.handlerIn(source.next)
			tomlSource := source.path == path
			owned := tomlSource == (previous.CodexNative != "") && slot.matchesRecord(oldOwned, oldGroup)
			willOwn := tomlSource == (target.CodexNative != "") && slot.matchesRecord(nextOwned, newGroup)
			first, moved := shifted[slot.event]
			if prev != nil && !owned && moved && slot.group >= first {
				return "ownership_ambiguous"
			}
			// Explicit reinstallation may fill an empty slot. Keep the
			// native trust and disablement settings intact. Any displaced
			// live user handler would still require a separate review.
			filling := !checkEnabled && prev == nil && willOwn
			if !filling && (next != nil || prev != nil && !owned) && !(owned && willOwn) && !reflect.DeepEqual(oldGroup, newGroup) {
				return "ownership_ambiguous"
			}
			if checkEnabled && (owned || willOwn) {
				if keyCount[key] > 1 {
					return "enablement_unconfirmed"
				}
				state, ok := entry.(map[string]any)
				if !ok {
					return "enablement_unconfirmed"
				}
				for _, name := range []string{"trusted_hash", "trusted_content_hash"} {
					if value, present := state[name]; present {
						if _, ok := value.(string); !ok {
							return "enablement_unconfirmed"
						}
					}
				}
				if value, present := state["enabled"]; present {
					enabled, ok := value.(bool)
					if !ok {
						return "enablement_unconfirmed"
					}
					if !enabled {
						return "user_disabled"
					}
				}
			}
		}
	}
	return ""
}

type codexStateSlot struct {
	event          string
	group, handler int
}

func parseCodexStateSlot(position string) (codexStateSlot, bool) {
	var slot codexStateSlot
	fields := strings.Split(position, ":")
	if len(fields) != 3 || fields[0] != strings.ToLower(fields[0]) {
		return slot, false
	}
	group, e := strconv.Atoi(fields[1])
	handler, h := strconv.Atoi(fields[2])
	if e != nil || h != nil || group < 0 || handler < 0 || strconv.Itoa(group) != fields[1] || strconv.Itoa(handler) != fields[2] {
		return slot, false
	}
	var event strings.Builder
	for _, word := range strings.Split(fields[0], "_") {
		if len(word) == 0 {
			return slot, false
		}
		event.WriteString(strings.ToUpper(word[:1]))
		event.WriteString(word[1:])
	}
	return codexStateSlot{event.String(), group, handler}, true
}

func (slot codexStateSlot) handlerIn(hooks map[string]any) (any, any) {
	groups, _ := hooks[slot.event].([]any)
	if slot.group >= len(groups) {
		return nil, nil
	}
	entry, _ := groups[slot.group].(map[string]any)
	handlers, _ := entry["hooks"].([]any)
	if slot.handler >= len(handlers) {
		return nil, nil
	}
	return handlers[slot.handler], entry
}

func (slot codexStateSlot) matchesRecord(events map[string]any, group any) bool {
	owned, _ := events[slot.event].([]any)
	return group != nil && len(owned) == 1 && reflect.DeepEqual(owned[0], group)
}

func codexRecordEvents(r HookRecord) (map[string]any, bool) {
	if r.CodexNative == "" && r.CodexJSON == "" {
		return nil, true
	}
	var events map[string]any
	if r.CodexNative != "" {
		var doc map[string]any
		if r.CodexJSON != "" || toml.Unmarshal([]byte(r.CodexNative), &doc) != nil || len(doc) != 1 {
			return nil, false
		}
		events, _ = doc["hooks"].(map[string]any)
	} else {
		raw := []byte(r.CodexJSON)
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if _, err := parseJSONC(raw); err != nil || !json.Valid(raw) || decoder.Decode(&events) != nil {
			return nil, false
		}
	}
	return events, len(events) > 0
}

// Complete generated groups have one command and an integer timeout. Decode
// only that shape; JSON numbers and TOML integers have different Go types.
type codexManagedCommand struct {
	command string
	timeout int64
}

func codexManagedGroup(raw any) (codexManagedCommand, bool) {
	group, _ := raw.(map[string]any)
	handlers, _ := group["hooks"].([]any)
	if len(group) != 1 || len(handlers) != 1 {
		return codexManagedCommand{}, false
	}
	handler, _ := handlers[0].(map[string]any)
	command, _ := handler["command"].(string)
	timeout, _ := handler["timeout"].(int64)
	if number, ok := handler["timeout"].(json.Number); ok {
		var err error
		timeout, err = number.Int64()
		if err != nil {
			return codexManagedCommand{}, false
		}
	}
	ok := len(handler) == 3 && handler["type"] == "command" && command != "" && timeout > 0
	return codexManagedCommand{command, timeout}, ok
}

// Historical templates can have an earlier timeout and event set. Only this
// install's complete, known handler shapes may confer ownership.
func codexOwnedCommands(r HookRecord, executable string) bool {
	if r.CodexNative == "" && r.CodexJSON == "" {
		return true
	}
	events, ok := codexRecordEvents(r)
	if !ok {
		return false
	}
	for event, raw := range events {
		groups, _ := raw.([]any)
		if !slices.Contains(codexNativeEvents, event) || len(groups) != 1 {
			return false
		}
		actual, ok := codexManagedGroup(groups[0])
		want := shellQuote(executable) + " observe --source codex"
		if event == "PermissionRequest" {
			want = shellQuote(executable) + " approval wait --source codex"
		}
		if !ok || actual.command != want {
			return false
		}
	}
	return len(events) > 0
}

// Health and reconciliation use the same evidence for the installation path
// and the effective settings that govern a personal hook.
func claudeHookBlocker(r HookRecord, executable string, data []byte) reconcileComponent {
	recorded := recordedClaudeExecutable(r.Managed)
	if r.Agent != "claude" || recorded == "" || len(r.ClaudeOwned) == 0 {
		return classicAttention("ownership_conflict").withDiagnostic("record_invalid", "ownership_record")
	}
	if recorded != executable {
		return classicAttention("ownership_conflict").withDiagnostic("cli_path_changed", "installation")
	}
	root, parseErr := parseJSONC(data)
	if parseErr != nil || !json.Valid(data) {
		return classicAttention("ownership_conflict").withDiagnostic("config_parse_failed", "agent_config")
	}
	if setting := claudeHooksSetting(root); setting != nil {
		if errors.Is(setting, errAdapterDisabled) {
			return classicAttention("disabled").withDiagnostic("user_disabled", "agent_settings")
		}
		return classicAttention("ownership_conflict").withDiagnostic("enablement_unconfirmed", "agent_settings")
	}
	return reconcileComponent{}
}

// Planning operates on a pair of snapshots, so recovery can validate the
// journal's intended after-state even when only one of its files was written.
func planClassic(r HookRecord, executable string, data, jsonData []byte, file hookFileChange) (hookTransaction, reconcileComponent) {
	return planClassicMode(r, executable, data, jsonData, file, false)
}

func planClassicMode(r HookRecord, executable string, data, jsonData []byte, file hookFileChange, all bool) (hookTransaction, reconcileComponent) {
	var tx hookTransaction
	var result []byte
	var next HookRecord
	var jsonChange *hookFileChange
	var err error
	activation := "restart_required"

	switch r.Agent {
	case "antigravity":
		return tx, antigravityHookState(data, executable, r)
	case "codex":
		current, e := currentCodexHooks(data, jsonData, r, executable)
		if e != nil {
			subject := "hooks_file"
			if detail, ok := errors.AsType[*integrationError](e); ok {
				switch detail.code {
				case "cli_path_changed":
					subject = "installation"
				case "config_parse_failed", "managed_semantics_changed":
					if _, _, _, err := rootNotify(data); err != nil || detail.code == "managed_semantics_changed" {
						subject = "agent_config"
					}
				}
			}
			return tx, classicAttention("ownership_conflict").withError(e, subject, "record_invalid")
		}
		if current.Agent == "" {
			return tx, classicResult("skipped", "unmanaged", "unknown")
		}
		if current.Managed == "" {
			return tx, classicAttention("disabled").withDiagnostic("managed_component_removed", "agent_config")
		}
		if current.CodexNative != r.CodexNative || current.CodexJSON != r.CodexJSON {
			return tx, classicAttention("disabled").withDiagnostic("managed_component_removed", "hooks_file")
		}
		enabled, e := codexNativeEnablement(data)
		if e != nil {
			return tx, classicAttention("ownership_conflict").withError(e, "agent_settings", "")
		}
		if !enabled {
			return tx, classicAttention("disabled").withDiagnostic("user_disabled", "agent_settings")
		}
		result, next, jsonChange, err = renderCodexLayout(data, jsonData, file, "reconcile", r.Path, executable, executable, r)
		if err != nil {
			if detail, ok := errors.AsType[*integrationError](err); ok {
				return tx, classicAttention(integrationDiagnostics[detail.code].reason).withDiagnostic(detail.code, "hooks_file")
			}
			return tx, classicAttention("ownership_conflict")
		}
		if code := codexStateChange(data, result, jsonData, jsonChange.After, r.Path, r, next, true); code != "" {
			return tx, classicAttention(integrationDiagnostics[code].reason).withDiagnostic(code, "agent_settings")
		}
		activation = "native_review_required"
	case "claude":
		if hooks, err := parseClaudeHooks(data); err == nil {
			if present, _ := hooks.presence(r); !present {
				return tx, classicResult("skipped", "unmanaged", "unknown")
			}
		}
		if blocked := claudeHookBlocker(r, executable, data); blocked.Status != "" {
			return tx, blocked
		}
		_, target, e := editClaude(nil, "install", r.Path, executable, HookRecord{})
		if e != nil {
			return tx, classicAttention("ownership_conflict")
		}
		for event := range r.ClaudeOwned {
			if _, ok := target.ClaudeOwned[event]; !ok {
				return tx, classicAttention("unsupported")
			}
		}
		result, next, err = editClaude(data, "reconcile", r.Path, executable, r)
		if errors.Is(err, errClaudeHookMissing) {
			return tx, classicAttention("disabled").withDiagnostic("managed_component_removed", "hooks_file")
		}
		// Add events introduced since an older complete installation only
		// after every previously owned handler has passed reconciliation.
		if err == nil && all && len(r.ClaudeOwned) < len(target.ClaudeOwned) {
			result, next, err = editClaude(data, "install", r.Path, executable, r)
		}
		if err == nil {
			for event := range r.ClaudeOwned {
				if !equalHookJSON([]byte(next.ClaudeOwned[event]), []byte(target.ClaudeOwned[event])) {
					return tx, classicAttention("ownership_conflict")
				}
			}
		}
	default:
		return tx, classicAttention("ownership_conflict")
	}
	if err != nil {
		return tx, classicAttention("ownership_conflict").withError(err, "agent_config", "")
	}
	if len(result) > 2*1024*1024 {
		return tx, classicAttention("ownership_conflict").withDiagnostic("edit_span_unavailable", "agent_config")
	}
	// Rendering can move an unchanged hook past a later user hook. If the
	// verified owned fragments already match the target, keep every byte.
	if reflect.DeepEqual(r, next) {
		// A fresh disk check can recover from a lost SSH receipt, but cannot
		// verify which hooks the running Codex instance trusts or has loaded.
		if r.Agent == "codex" && (r.CodexJSON != "" || r.CodexNative != "") {
			return tx, classicResult("current", "current", "native_review_required")
		}
		return tx, classicResult("current", "current", "unknown")
	}
	tx = hookTransaction{ReconcileVersion: version, V: 4, Agent: r.Agent, Path: r.Path, Action: "install", BeforeSHA: digest(string(data)), BeforeExists: true, After: result, AfterSHA: digest(string(result)), BeforeRecord: &r, AfterRecord: &next}
	if jsonChange != nil {
		tx.JSONFile, tx.JSONFirst = jsonChange, r.CodexJSON != ""
	}
	return tx, classicResult("available", "template_changed", activation)
}

func reconcileClassic(ctx context.Context, s Store, agent, executable string, probe agentProbe, check bool) reconcileComponent {
	return reconcileClassicAuthorized(ctx, s, agent, executable, probe, check, nil)
}

func reconcileClassicAuthorized(ctx context.Context, s Store, agent, executable string, probe agentProbe, check bool, authorize func(hookTransaction) bool) reconcileComponent {
	return reconcileClassicMode(ctx, s, agent, executable, probe, check, false, authorize)
}

func reconcileClassicMode(ctx context.Context, s Store, agent, executable string, probe agentProbe, check, all bool, authorize func(hookTransaction) bool) reconcileComponent {
	path, err := configPath(agent)
	if err != nil {
		return classicAttention("ownership_conflict")
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return classicAttention("ownership_conflict")
	}
	initial, _, planned := planClassicReconcileMode(s, agent, path, executable, probe, all)
	if check || planned.Status != "available" {
		return planned
	}
	if err := nativeMigrationNode(filepath.Join(s.Dir, ".lock")); err != nil {
		return classicAttention("ownership_conflict").withError(err, "installation", "record_read_failed")
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return classicAttention("write_failed")
	}
	defer unlock()
	if checkUninstallFence(s) != nil {
		return classicAttention("write_failed").withDiagnostic("maintenance_in_progress", "installation")
	}
	if disabled, err := integrationOptedOut(s, agent); err != nil {
		return classicAttention("ownership_conflict").withError(err, "ownership_record", "record_read_failed")
	} else if disabled {
		return classicAttention("disabled").withDiagnostic("user_disabled", "agent_settings")
	}
	target, err := userConfigTarget(path)
	if err != nil || initial.Identity != nil && initial.Identity.Target != target {
		return classicAttention("write_failed").withDiagnostic("config_write_limited", "agent_config")
	}
	unlockConfig, err := lockUserConfigTarget(ctx, path, target)
	if err != nil {
		return classicAttention("write_failed").withDiagnostic("config_write_limited", "agent_config")
	}
	defer unlockConfig()
	tx, pending, planned := planClassicReconcileMode(s, agent, path, executable, probe, all)
	if planned.Status != "available" {
		return planned
	}
	activation := planned.Activation
	for {
		if tx.Identity != nil && tx.Identity.Target != target {
			return classicAttention("ownership_conflict").withDiagnostic("config_root_changed", "agent_config")
		}
		if authorize != nil && !authorize(tx) {
			return classicAttention("plan_stale")
		}
		if !pending {
			if ctx.Err() != nil {
				return classicAttention("write_failed")
			}
			if err := writeHookTransaction(s, tx); err != nil {
				return classicAttention("write_failed").withError(err, "agent_config", "")
			}
			tx, err = readHookTransaction(s, agent)
			if err != nil {
				return classicAttention("write_failed")
			}
		}
		if ctx.Err() != nil {
			return classicAttention("write_failed")
		}
		if err := finishHookTransaction(s, tx); err != nil {
			return classicAttention("write_failed").withError(err, "agent_config", "")
		}
		if !pending {
			break
		}
		// Recheck both files and ownership after journal recovery. A
		// verified older Claude install can still lack newly added events.
		tx, pending, planned = planClassicReconcileMode(s, agent, path, executable, probe, all)
		if planned.Status == "current" {
			break
		}
		if planned.Status != "available" {
			return planned
		}
		if pending || !all || authorize != nil {
			return classicAttention("pending_conflict")
		}
	}
	return classicResult("updated", "updated", activation)
}

func planClassicReconcile(s Store, agent, path, executable string, probe agentProbe) (hookTransaction, bool, reconcileComponent) {
	return planClassicReconcileMode(s, agent, path, executable, probe, false)
}

func planClassicReconcileMode(s Store, agent, path, executable string, probe agentProbe, all bool) (hookTransaction, bool, reconcileComponent) {
	var tx hookTransaction
	ok, err := reconcileCandidate(s, agent, "hooks")
	if err != nil {
		return tx, false, classicAttention("ownership_conflict").withError(err, "ownership_record", "record_read_failed")
	}
	if !ok {
		return tx, false, classicResult("skipped", "unmanaged", "unknown")
	}

	if probe.status != probeOK || probe.reason != "" {
		return tx, false, classicResult("skipped", "unsupported", "unknown")
	}

	var record HookRecord
	tx, journalErr := readHookTransaction(s, agent)
	if journalErr != nil && !errors.Is(journalErr, os.ErrNotExist) {
		return tx, false, classicAttention("pending_conflict")
	}
	if journalErr != nil {
		if err := s.readJSON("hooks-"+agent+".json", &record); err != nil {
			return tx, false, classicAttention("ownership_conflict").withError(err, "ownership_record", "record_read_failed")
		}
		if record.Agent != agent || !filepath.IsAbs(record.Path) {
			return tx, false, classicAttention("ownership_conflict").withDiagnostic("record_invalid", "ownership_record")
		}
		if !sameAgentConfigPath(agent, record.Path, path) {
			return tx, false, classicAttention("ownership_conflict").withDiagnostic("config_root_changed", "agent_config")
		}
		path = record.Path
	}
	var jsonData []byte
	var file hookFileChange
	if agent == "codex" {
		jsonPath := filepath.Join(filepath.Dir(path), "hooks.json")
		jsonData, file, err = readHookFile(jsonPath)
		if err != nil {
			return tx, false, classicAttention("ownership_conflict").withError(err, "hooks_file", "config_read_failed")
		}
	}

	var planned reconcileComponent
	if journalErr == nil {
		if !sameAgentConfigPath(agent, tx.Path, path) || tx.Action != "install" || tx.AfterRecord == nil || tx.ReconcileVersion != "" && tx.ReconcileVersion != version {
			return tx, false, classicAttention("pending_conflict")
		}
		if _, _, err = hookTransactionState(s, tx); err != nil {
			return tx, false, classicAttention("pending_conflict")
		}
		if f := tx.JSONFile; f != nil {
			jsonData = f.After
			file = hookFileChange{Path: f.Path, BeforeSHA: f.AfterSHA, BeforeExists: f.AfterExists, After: f.After, AfterSHA: f.AfterSHA, AfterExists: f.AfterExists, Mode: f.Mode}
		}
		_, verified := planClassic(*tx.AfterRecord, executable, tx.After, jsonData, file)
		if verified.Status != "current" {
			return tx, false, classicAttention("pending_conflict")
		}
		activation := "restart_required"
		if agent == "codex" && (tx.AfterRecord.CodexNative != "" || tx.AfterRecord.CodexJSON != "") {
			activation = "native_review_required"
		}
		return tx, true, classicResult("available", "template_changed", activation)
	}
	data, primary, err := readHookFile(path)
	if err != nil {
		return tx, false, classicAttention("ownership_conflict").withError(err, "agent_config", "config_read_failed")
	}
	tx, planned = planClassicMode(record, executable, data, jsonData, file, all)
	tx.Mode, tx.Identity = primary.Mode, primary.Identity
	return tx, false, planned
}
