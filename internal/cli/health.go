package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type healthIssue struct {
	Code       string `json:"code"`
	Event      string `json:"event"`
	Capability string `json:"capability"`
}

// No source IDs, hook input or terminal information is retained. Upstream
// discards notify stderr, so status needs one bounded indicator for this stage.
const codexTargetRefusalFile = "codex-terminal-owner-unconfirmed.json"

func (s Store) noteCodexTargetRefusal(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	unlock, err := s.lock(ctx)
	if err != nil {
		return
	}
	defer unlock()
	now := time.Now().Unix()
	var previous int64
	if s.readJSON(codexTargetRefusalFile, &previous) == nil && previous == now {
		return
	}
	// Best effort: a diagnostic write must not affect the chained notifier.
	_ = s.writeJSON(codexTargetRefusalFile, now)
}

type agentHealth struct {
	notifyInstalled    bool          // legacy hooks boolean, derived from parsed handlers
	OwnerRefusalAt     int64         `json:"last_terminal_owner_refusal_at,omitempty"`
	State              string        `json:"state"`
	ConfigurationState string        `json:"configuration_state"`
	Issues             []healthIssue `json:"issues"`
	RestartRequired    bool          `json:"restart_required"`
	Loaded             string        `json:"loaded"`
	RecoveryAction     string        `json:"recovery_action,omitempty"`
	RunState           string        `json:"run_state,omitempty"`
	MobileApproval     string        `json:"mobile_approval,omitempty"`
	ReplyAdapter       string        `json:"reply_adapter,omitempty"`
	NativeTrust        string        `json:"native_trust,omitempty"`
}

func (h *agentHealth) issue(state, code, event, capability string) {
	if event != "all" && event != "UserPromptSubmit" && event != "Notification" && event != "agent-turn-complete" {
		event = "unknown"
	}
	if len(h.Issues) < 12 {
		h.Issues = append(h.Issues, healthIssue{code, event, capability})
	}
	rank := map[string]int{"complete": 0, "not_configured": 1, "partial": 2, "unknown": 3, "modified": 4, "conflict": 5}
	if rank[state] >= rank[h.ConfigurationState] {
		h.ConfigurationState = state
	}
	h.State = h.ConfigurationState
}
func executableAvailable(path string) bool {
	p, e := exec.LookPath(path)
	if e != nil {
		return false
	}
	i, e := os.Stat(p)
	return e == nil && i.Mode().IsRegular() && i.Mode().Perm()&0111 != 0
}
func hookHealth(s Store, capabilities map[string]any) map[string]agentHealth {
	result := map[string]agentHealth{}
	for _, spec := range agentAdapters {
		agent := spec.name
		h := inspectHook(s, agent)
		// Classic Claude hooks and the reply Mod can outlive each other.
		// Keep both ownership records visible for repair or cleanup.
		if agent == "claude" {
			managed, err := reconcileCandidate(s, agent, "adapter")
			if err != nil {
				h.issue("unknown", "record_read_failed", "all", "reply")
			} else if managed {
				h = inspectNativeHook(s, agent, h)
			} else if h.ConfigurationState == "complete" {
				h.issue("partial", "reply_adapter_missing", "all", "reply")
			}
			if h.RunState == "not_configured" {
				h.issue("partial", "native_hooks_missing", "all", "run_state")
			}
		}
		c, _ := capabilities[agent].(map[string]any)
		if status, typed := c["probe_status"].(probeStatus); typed && status != probeOK {
			if status == probeNotFound {
				h.State = "not_installed"
			} else {
				h.State = "unknown"
			}
		} else if c["installed"] == false {
			h.State = "not_installed"
		} else if c["supported"] == false {
			h.State = "unknown"
			if c["version_rejection"] == "below_minimum" {
				h.State = "unsupported"
			}
		}
		if agent == "codex" {
			if h.State == "unsupported" {
				h.RunState, h.MobileApproval = "unsupported_version", "unsupported_version"
			} else if c["supported"] == true && h.ConfigurationState == "complete" && h.RunState == "not_configured" {
				h.issue("partial", "native_hooks_missing", "all", "run_state")
			}
		}
		result[agent] = h
	}
	return result
}
func inspectHook(s Store, agent string) agentHealth {
	h := agentHealth{State: "complete", ConfigurationState: "complete", Issues: []healthIssue{}, Loaded: "unknown"}
	if agent == "codex" {
		_ = s.readJSON(codexTargetRefusalFile, &h.OwnerRefusalAt)
	}
	if agent == "claude" {
		h.ReplyAdapter = "not_configured"
		if nativeHooksInstalled(s, agent) {
			h.ReplyAdapter = "installed_load_unverified"
		}
	}
	if agent == "pi" || agent == "omp" || agent == "opencode" {
		return inspectNativeHook(s, agent, h)
	}

	if tx, e := readHookTransaction(s, agent); e == nil {
		path, pathErr := configPath(agent)
		path, _ = filepath.Abs(path)
		_, _, stateErr := hookTransactionState(s, tx)
		if pathErr != nil || !sameAgentConfigPath(agent, path, tx.Path) || stateErr != nil {
			h.issue("conflict", "recovery_conflict", "all", "all")
			h.RecoveryAction = "review_conflict"
		} else {
			h.issue("partial", "operation_incomplete", "all", "all")
			h.RecoveryAction = "continue_install"
			if tx.Action == "uninstall" {
				h.RecoveryAction = "finish_uninstall"
			}
		}
		h.RestartRequired = true
		return h
	} else if !errors.Is(e, os.ErrNotExist) {
		h.issue("conflict", "recovery_invalid", "all", "all")
		h.RecoveryAction = "review_conflict"
		return h
	}
	var r HookRecord
	if err := s.readJSON("hooks-"+agent+".json", &r); err != nil {
		state := "unknown"
		if errors.Is(err, os.ErrNotExist) {
			state = "not_configured"
		}
		h.issue(state, "ownership_unavailable", "all", "all")
		return h
	}
	path, err := configPath(agent)
	if err != nil {
		h.issue("unknown", "config_root_unavailable", "all", "all")
		return h
	}
	path, _ = filepath.Abs(path)
	if !sameAgentConfigPath(agent, path, r.Path) {
		if !formerConfigAbsent(agent, r.Path) {
			h.issue("conflict", "config_root_changed", "all", "all")
			return h
		}
		r.Path = path
		h.issue("partial", "config_root_changed", "all", "all")
	}
	data, config, err := readHookFile(path)
	if err != nil {
		h.issue("unknown", "config_missing_or_unreadable", "all", "all")
		return h
	}
	if agent == "codex" {
		return inspectCodexHooks(data, r, h)
	}
	if !config.BeforeExists {
		h.issue("not_configured", "ownership_unavailable", "all", "all")
		return h
	}
	executable, err := os.Executable()
	if err != nil {
		h.issue("unknown", "cli_entry_unavailable", "all", "all")
		return h
	}
	if agent == "antigravity" {
		row := antigravityHookState(data, executable, r)
		if row.Status == "current" {
			h.notifyInstalled, h.RestartRequired, h.MobileApproval = true, true, "unsupported"
			if !executableAvailable(executable) {
				h.issue("partial", "cli_entry_unavailable", "all", "turn_completed")
			}
		} else if row.Status == "skipped" {
			h.issue("not_configured", "ownership_unavailable", "all", "all")
		} else {
			state := "conflict"
			if row.Reason == "disabled" || row.Diagnostic.Code == "cli_path_changed" {
				state = "partial"
			}
			h.issue(state, row.Diagnostic.Code, "all", "turn_completed")
		}
		return h
	}
	hooks, err := parseClaudeHooks(data)
	if err != nil {
		h.issue("modified", "hooks_shape_invalid", "all", "all")
		return h
	}
	present, notify := hooks.presence(r)
	if !present {
		h.issue("not_configured", "ownership_unavailable", "all", "all")
		return h
	}
	h.notifyInstalled = notify
	if blocked := claudeHookBlocker(r, executable, data); blocked.Diagnostic != nil {
		code, state := blocked.Diagnostic.Code, "conflict"
		switch code {
		case "cli_path_changed":
			state = "partial"
		case "user_disabled":
			state = "partial"
			h.RunState, h.MobileApproval = "disabled_by_configuration", "disabled_by_configuration"
		case "enablement_unconfirmed":
			state = "unknown"
		case "config_parse_failed":
			state = "modified"
		}
		h.issue(state, code, "all", "all")
		return h
	}
	if !executableAvailable(executable) {
		h.issue("partial", "cli_entry_unavailable", "all", "all")
	}
	expectedEvents := map[string]string{"UserPromptSubmit": "turn_completed", "Notification": "turn_completed,needs_input"}
	for _, event := range []string{"PreToolUse", "PostToolUse", "PostToolUseFailure", "PermissionRequest", "Stop", "Elicitation"} {
		if _, ok := r.ClaudeOwned[event]; ok {
			expectedEvents[event] = "run_state"
		}
	}
	h.RunState = "not_configured"
	h.MobileApproval = "default_off"
	if len(expectedEvents) > 2 {
		h.RunState = "configured_unverified"
		h.RestartRequired = true
	}
	counts := map[string]int{}
	for event, entries := range hooks {
		wantCommand := r.Managed
		if event == "PermissionRequest" {
			wantCommand = shellQuote(executable) + " approval wait --source claude"
		} else if event != "UserPromptSubmit" && event != "Notification" {
			wantCommand = shellQuote(executable) + " observe --source claude"
		}
		recorded := r.ClaudeOwned[event]
		oldCommand, proven := recordedClaudeCommand(recorded, event, r.Managed, shellQuote(executable))
		if proven {
			wantCommand = oldCommand
		}

		for _, entry := range entries {
			var commands []map[string]json.RawMessage
			_ = json.Unmarshal(entry["hooks"], &commands)
			for _, cmd := range commands {
				var text string
				_ = json.Unmarshal(cmd["command"], &text)
				if text != wantCommand {
					if looksManagedClaude(text, r.Managed) {
						h.issue("modified", "command_modified", event, expectedEvents[event])
					}
					continue
				}
				counts[event]++
				capability, known := expectedEvents[event]
				if !known {
					h.issue("conflict", "event_moved", event, "all")
					continue
				}
				if !proven {
					h.issue("conflict", "ownership_unknown", event, capability)
				} else if !matchesClaudeEntry(entry, cmd, recorded) {
					h.issue("modified", "owned_entry_modified", event, capability)
				}
			}
		}
	}
	for event, capability := range expectedEvents {
		if counts[event] == 0 {
			h.issue("partial", "event_missing", event, capability)
		} else if counts[event] > 1 {
			h.issue("conflict", "event_duplicate", event, capability)
		}
	}
	return h
}

func inspectCodexHooks(data []byte, record HookRecord, h agentHealth) agentHealth {
	executable, err := os.Executable()
	if err != nil {
		h.issue("unknown", "cli_entry_unavailable", "all", "all")
		return h
	}
	jsonData, _, err := readHookFile(filepath.Join(filepath.Dir(record.Path), "hooks.json"))
	if err != nil {
		h.issue("unknown", "config_missing_or_unreadable", "all", "all")
		return h
	}
	r, err := currentCodexHooks(data, jsonData, record, executable)
	if err == nil && r.Agent == "" {
		h.issue("not_configured", "ownership_unavailable", "all", "all")
		return h
	}
	h.notifyInstalled = r.Managed != ""
	h.RunState, h.MobileApproval = "not_configured", "not_configured"
	var layout, stateCode string
	native := r.CodexNative != "" || r.CodexJSON != ""
	if err == nil && native {
		layout, stateCode, err = inspectCodexLayout(data, jsonData, r, executable)
	}
	if err != nil {
		code := "ownership_ambiguous"
		if errors.Is(err, errCodexMixedHooks) {
			code = "native_hook_sources_mixed"
		} else if detail, ok := errors.AsType[*integrationError](err); ok {
			code = detail.code
		}
		if code == "cli_path_changed" {
			h.issue("partial", code, "all", "run_state")
			return h
		}
		h.issue("conflict", code, "all", "run_state")
		h.RunState, h.MobileApproval = "configuration_conflict", "configuration_conflict"
		return h
	}
	if !h.notifyInstalled {
		h.issue("partial", "notify_missing", "agent-turn-complete", "turn_completed")
	} else if !executableAvailable(executable) {
		h.issue("partial", "cli_entry_unavailable", "agent-turn-complete", "turn_completed")
	}
	if len(r.Chain) > 0 && !executableAvailable(r.Chain[0]) {
		h.issue("partial", "original_notifier_unavailable", "agent-turn-complete", "turn_completed")
	}
	if !native {
		if record.CodexNative != "" || record.CodexJSON != "" {
			h.issue("partial", "native_hooks_missing", "all", "run_state")
		}
		return h
	}
	h.RunState, h.MobileApproval = "configured_unverified", "configured_default_off"
	h.NativeTrust = "review_required"
	h.RestartRequired = true
	if !codexNativeTemplateCurrent(layout, r, executable) {
		h.issue("partial", "native_hook_migration_required", "all", "run_state")
	}
	if enabled, e := codexNativeEnablement(data); e != nil || stateCode != "" && stateCode != "user_disabled" {
		h.issue("conflict", "native_hook_enablement_unconfirmed", "all", "run_state")
		h.RunState, h.MobileApproval = "configuration_conflict", "configuration_conflict"
	} else if !enabled || stateCode == "user_disabled" {
		h.RunState, h.MobileApproval, h.NativeTrust = "disabled_by_configuration", "disabled_by_configuration", "disabled_by_configuration"
	}
	return h
}

func looksManagedClaude(command, owned string) bool {
	if command == "" {
		return false
	}
	prefix := strings.TrimSuffix(owned, " notify --source claude")
	return prefix != "" && strings.Contains(command, prefix) || strings.Contains(command, "mobterm-cli") && strings.Contains(command, "notify")
}
func inspectNativeHook(s Store, agent string, h agentHealth) agentHealth {
	var r nativeHookRecord
	if err := s.readJSON(nativeRecordName(agent), &r); err != nil {
		state := "unknown"
		if errors.Is(err, os.ErrNotExist) {
			state = "not_configured"
		}
		h.issue(state, "ownership_unavailable", "all", "all")
		return h
	}
	before := h
	present := false
	h.RestartRequired = true
	if nativeValidateRecord(s, r, agent) != nil {
		h.issue("conflict", "ownership_invalid", "all", "all")
		return h
	}
	path, err := nativeConfigPath(agent)
	if err != nil || !sameAgentConfigPath(agent, path, r.Path) {
		if err == nil && relocateNativeRecord(&r, path) {
			h.issue("partial", "config_root_changed", "all", "all")
		} else {
			h.issue("conflict", "config_root_changed", "all", "all")
		}
	}
	if r.Pending != "" {
		h.RecoveryAction = "continue_install"
		if r.Pending == "uninstall" {
			h.RecoveryAction = "finish_uninstall"
		} else if executable, e := os.Executable(); e != nil || executable != r.Executable || r.Revision != nativeAdapterRevision || err != nil || !sameAgentConfigPath(agent, path, r.Path) {
			h.RecoveryAction = "uninstall_before_install"
		}
		h.issue("partial", "installation_incomplete", "all", "all")
	}
	if r.Revision != nativeAdapterRevision {
		h.issue("partial", "adapter_revision_changed", "all", "all")
	}
	if !executableAvailable(r.Executable) {
		h.issue("partial", "cli_entry_unavailable", "all", "all")
	}
	files, _, err := nativeRenderedFiles(s, agent, r.Path, r.Executable)
	if err != nil {
		h.issue("unknown", "adapter_unavailable", "all", "all")
		return h
	}
	capability := "turn_completed"
	if agent == "opencode" {
		capability += ",needs_input"
	} else if agent == "claude" {
		capability = "reply"
	}
	for path, file := range r.Files {
		if r.Pending == "install" && nativeDigest(files[path]) != file.SHA && h.RecoveryAction != "review_conflict" {
			h.RecoveryAction = "uninstall_before_install"
		}
		b, exists, _, err := nativeRead(path)
		present = present || exists
		if err != nil {
			h.issue("unknown", "asset_unreadable", "all", capability)
		} else if !exists {
			h.issue("partial", "asset_missing", "all", capability)
		} else if nativeDigest(b) != file.SHA {
			if r.Pending != "" && !nativeAllowed(b, exists, file, r.Pending) {
				h.RecoveryAction = "review_conflict"
			}
			h.issue("modified", "asset_modified", "all", capability)
		} else if !bytes.Equal(b, files[path]) {
			h.issue("partial", "adapter_revision_changed", "all", capability)
		}
	}
	if agent == "opencode" {
		b, config, err := readHookFile(r.Path)
		if err != nil {
			h.issue("unknown", "config_missing_or_unreadable", "all", capability)
		} else if !config.BeforeExists {
			h.issue("partial", "plugin_reference_missing", "all", capability)
		} else if _, err = editNativePlugin(b, r.Reference, "install", true, false); err != nil {
			if errors.Is(err, errNativeReferenceRemoved) {
				h.issue("partial", "plugin_reference_missing", "all", capability)
			} else {
				h.issue("conflict", "plugin_reference_modified", "all", capability)
				if r.Pending != "" {
					h.RecoveryAction = "review_conflict"
				}
			}
		} else {
			present = true
		}
	}
	if !present && r.Pending == "" && h.ConfigurationState == "partial" && (agent != "claude" || before.ConfigurationState == "not_configured") {
		if before.ConfigurationState != "not_configured" {
			before.issue("not_configured", "ownership_unavailable", "all", "all")
		}
		return before
	}
	if agent == "claude" && before.ConfigurationState == "not_configured" {
		h.issue("partial", "native_hooks_missing", "all", "run_state")
	}
	return h
}
