package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"
)

// User hooks are named bundles in ~/.gemini/config/hooks.json. Stop is a
// direct list of commands. Register no tool hooks: even a nominal no-op
// PreToolUse response can change the host's permission decision.
const antigravityHookName = "mobterm-cli"

func antigravityBundle(command string) []byte {
	raw, _ := json.Marshal(map[string]any{"Stop": []any{map[string]any{"type": "command", "command": command, "timeout": 10}}})
	return raw
}

func antigravityHookState(data []byte, executable string, record HookRecord) reconcileComponent {
	if len(data) == 0 {
		return classicResult("skipped", "unmanaged", "unknown")
	}
	root, err := parseJSONC(data)
	if err != nil || !json.Valid(data) {
		return classicAttention("ownership_conflict").withDiagnostic("config_parse_failed", "agent_config")
	}
	return inspectAntigravityBundle(data, root, executable, record)
}

func inspectAntigravityBundle(data []byte, root *jsoncNode, executable string, record HookRecord) reconcileComponent {
	// A copied or renamed bundle would invoke the notifier twice. Stop
	// does not carry a unique turn ID that could deduplicate these alerts.
	for name, bundle := range root.keys {
		if name == antigravityHookName {
			continue
		}
		for event, handlers := range bundle.keys {
			if !strings.EqualFold(event, "Stop") {
				continue
			}
			for _, handler := range handlers.children {
				if command := handler.keys["command"]; command != nil && strings.HasSuffix(command.text, " notify --source antigravity") {
					return classicAttention("ownership_conflict").withDiagnostic("ownership_ambiguous", "hooks_file")
				}
			}
		}
	}
	item := root.keys[antigravityHookName]
	if item == nil {
		return classicResult("skipped", "unmanaged", "unknown")
	}
	recorded := recordedNotifierExecutable(record.Managed, "antigravity")
	if record.Agent != "antigravity" || recorded == "" {
		return classicAttention("ownership_conflict").withDiagnostic("record_invalid", "ownership_record")
	}
	if recorded != executable {
		return classicAttention("ownership_conflict").withDiagnostic("cli_path_changed", "installation")
	}
	if enabled := item.keys["enabled"]; enabled != nil && enabled.kind == 'f' {
		return classicAttention("disabled").withDiagnostic("user_disabled", "agent_settings")
	}
	if !equalHookJSON(data[item.start:item.end], antigravityBundle(record.Managed)) {
		return classicAttention("ownership_conflict").withDiagnostic("managed_semantics_changed", "hooks_file")
	}
	return classicResult("current", "current", "unknown")
}

func editAntigravity(data []byte, action, path, executable string, record HookRecord) ([]byte, HookRecord, error) {
	if len(data) == 0 {
		if action == "uninstall" {
			return data, record, nil
		}
		data = []byte("{}\n")
	}
	root, err := parseJSONC(data)
	if err != nil || !json.Valid(data) {
		return nil, record, errors.New("invalid Antigravity hooks configuration")
	}
	// Matching command text without this installation's record conveys no
	// ownership. Retain modified and user-disabled bundles verbatim.
	switch inspectAntigravityBundle(data, root, executable, record).Status {
	case "attention":
		return nil, record, errors.New("Antigravity hook ownership or configuration changed")
	case "current":
		if action == "uninstall" {
			data = removeJSONChild(data, root, root.keys[antigravityHookName])
		}
		return data, record, nil
	}
	if action == "uninstall" {
		return data, record, nil
	}
	if record.Agent != "" && recordedNotifierExecutable(record.Managed, "antigravity") != executable {
		return nil, record, errors.New("Antigravity hook owner changed")
	}
	command := "exec " + shellQuote(executable) + " notify --source antigravity"
	entry := append([]byte(`"`+antigravityHookName+`":`), antigravityBundle(command)...)
	if len(root.children) > 0 {
		entry = append([]byte{','}, entry...)
	}
	at := root.end - 1
	return spliceHookJSON(data, at, at, entry), HookRecord{Agent: "antigravity", Path: path, Managed: command}, nil
}

// The Stop protocol has no immutable turn ID or assistant message. Use a
// host-issued occurrence, and never read an untrusted supplied transcript
// path or use the user's last prompt as the assistant's reply.
func antigravityCompletion(payload []byte) (Activity, error) {
	var h struct {
		Event   string `json:"hookEventName"`
		Session string `json:"conversationId"`
		Root    string `json:"rootConversationId"`
		Reason  string `json:"terminationReason"`
		Error   string `json:"error"`
		Idle    bool   `json:"fullyIdle"`
	}
	if len(payload) > 1<<20 {
		return Activity{}, errors.New("invalid_activity")
	}
	root, err := parseJSONC(payload)
	if err != nil || json.Unmarshal(payload, &h) != nil {
		return Activity{}, errors.New("invalid_activity")
	}
	if !exactReceiptFields(root, "hookEventName", "conversationId", "rootConversationId", "terminationReason", "fullyIdle") ||
		h.Event != "Stop" || h.Session != h.Root || !validConversationID("antigravity", h.Session) ||
		!h.Idle || h.Error != "" || h.Reason != "NO_TOOL_CALL" {
		return Activity{}, nil
	}
	run := randomID()
	return Activity{Agent: "antigravity", Session: h.Session, Instance: h.Session, Run: run, Occurrence: digest("antigravity\x00" + h.Session + "\x00" + run), State: "turn_completed", Reminder: "turn_completed"}, nil
}

func notifyAntigravity(ctx context.Context, s Store, api API, payload []byte) error {
	if os.Getenv("MOBTERM_MANAGED_AGENT") == "antigravity" {
		return nil
	}
	a, err := antigravityCompletion(payload)
	if err != nil || a.State == "" {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if !inspectHook(s, a.Agent).notifyInstalled {
		return nil
	}
	pid := os.Getppid()
	if _, _, err = classicHookHost(ctx, s, a.Agent); err != nil {
		return err
	}
	return publishTerminalCompletion(ctx, s, api, pid, a)
}

// Completion-only adapters have no reply or approval authority. Attach a
// terminal only when its foreground process and pane both match the caller.
func publishTerminalCompletion(ctx context.Context, s Store, api API, pid int, a Activity) error {
	id, err := s.existingInstallation()
	if err != nil {
		return err
	}
	target := Locator{InstallationID: id}
	// agy may dispatch from a shared service. Never turn stale inherited
	// tmux/Herdr variables into a destination for a different conversation.
	if !plainShellContext() && navigationForeground(ctx, pid) {
		if verified, e := navigationTarget(ctx, s, pid); e == nil {
			target = verified
		}
	}
	if pid != os.Getppid() {
		return errors.New("agent_host_unverified")
	}
	return publishActivity(ctx, s, api, target, a)
}
