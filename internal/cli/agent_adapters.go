package cli

import "slices"

// This ordered list is also the component order in the SSH and Runtime
// upgrade receipts. Registration describes how to inspect and maintain a
// provider. Each action still requires its own supported wire type, local
// consent and proof from the original running host.
type agentAdapter struct {
	name, command, alternateCommand string
	components                      []string
	agentCompatibility
	completion     string
	inputEvents    []string
	inputReason    string
	mobileApproval string
	nativeReview   bool
	optional       bool // Omit from legacy status and upgrade receipts when absent.
}

func (a agentAdapter) launcher() string {
	if a.command != "" {
		return a.command
	}
	return a.name
}

var agentAdapters = [...]agentAdapter{
	{
		name:               "codex",
		components:         []string{"hooks"},
		agentCompatibility: agentCompatibility{minimums["codex"], "0.179.0", "codex-cli ", ""},
		completion:         "agent-turn-complete",
		mobileApproval:     "default_off",
		nativeReview:       true,
		inputReason:        "PermissionRequest is pre-decision; no verified external human-wait event",
	},
	{
		name:               "claude",
		components:         []string{"hooks", "adapter"},
		agentCompatibility: agentCompatibility{minimums["claude"], "2.1.353", "", " (Claude Code)"},
		completion:         "native idle_prompt after user prompt; delayed by Claude",
		mobileApproval:     "default_off",
		inputEvents:        []string{"permission_prompt", "elicitation_dialog"},
	},
	{
		name:               "opencode",
		alternateCommand:   "opencode2",
		components:         []string{"adapter"},
		agentCompatibility: agentCompatibility{minimums["opencode"], "2.6.6", "opencode v", ""},
		completion:         "session.execution.succeeded: visible root only",
		mobileApproval:     "default_off",
		inputEvents:        []string{"permission.asked", "form.created"},
	},
	{
		name:               "pi",
		components:         []string{"adapter"},
		agentCompatibility: agentCompatibility{minimums["pi"], "1.10.0", "", ""},
		completion:         "agent_settled: aborted=false in TUI",
		mobileApproval:     "unsupported",
		inputEvents:        []string{"ui_prompt_start"},
		inputReason:        "UI prompt observation only; no generic approval reply",
	},
	{
		name:               "antigravity",
		optional:           true,
		command:            "agy",
		components:         []string{"hooks"},
		agentCompatibility: agentCompatibility{minimums["antigravity"], "1.6.4", "", ""},
		completion:         "Stop: fully idle root conversation only",
		mobileApproval:     "unsupported",
		inputReason:        "No verified external human-wait event",
	},
	{
		name:               "omp",
		optional:           true,
		components:         []string{"adapter"},
		agentCompatibility: agentCompatibility{minimums["omp"], "19.8.14", "omp/", ""},
		completion:         "agent_end: completed main TUI run only",
		mobileApproval:     "unsupported",
		inputReason:        "No verified external human-wait event",
	},
}

var agentCompatibilities = func() map[string]agentAdapter {
	byName := make(map[string]agentAdapter, len(agentAdapters))
	for _, spec := range agentAdapters {
		byName[spec.name] = spec
	}
	return byName
}()

// Discovery, management and managed conversations share the provider registry.
// Native terminal replies and approvals have their own narrower allowlist.
func registeredAgent(agent string) bool {
	_, ok := agentCompatibilities[agent]
	return ok
}

func (a agentAdapter) hasHooks() bool {
	return slices.Contains(a.components, "hooks")
}

func (a agentAdapter) hasAdapter() bool {
	return slices.Contains(a.components, "adapter")
}

// Build a fresh discovery response for every read. The legacy "needs_input"
// and "managed_hooks" fields describe the notification source only.
func (a agentAdapter) capabilities(probe agentProbe) map[string]any {
	result := map[string]any{
		"version": a.reference, "version_role": "validation_reference",
		"validation_reference": a.reference, "state_validation_reference": a.reference,
		"minimum_version": a.minimum.String(), "supported_range": ">=" + a.minimum.String(),
		"probe_status": probe.status, "actual_version": probe.actual,
		"installed": probe.installed, "supported": probe.reason == "",
		"turn_completed": a.completion, "needs_input": false,
		"mobile_approval": a.mobileApproval, "run_state": "requires_v2_and_loaded_adapter",
	}
	if len(a.inputEvents) != 0 {
		result["needs_input"] = slices.Clone(a.inputEvents)
	}
	if a.inputReason != "" {
		result["reason"] = a.inputReason
	}
	if a.nativeReview {
		result["native_trust"] = "review_required"
	}
	if !a.hasHooks() && a.hasAdapter() {
		result["managed_hooks"] = true
		result["adapter_revision"] = 2
	}
	if probe.reason != "" {
		result["version_rejection"] = probe.reason
	}
	return result
}
