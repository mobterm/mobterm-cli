package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"slices"
	"strings"
	"time"
)

type integrationUpgrade struct {
	Runtime          *runtimeUpdateReport `json:"runtime,omitempty"`
	Version          string               `json:"version"`
	Path             string               `json:"path"`
	Upgraded         bool                 `json:"upgraded"`
	Verified         bool                 `json:"verified"`
	IntegrationState string               `json:"integration_state"`
	Receipt          *reconcileReceipt    `json:"integrations,omitempty"`
}

// A previous release may still automatically install hooks on adoption.
const deferIntegrationEnv = "MOBTERM_DEFER_INTEGRATIONS"

// Only inspect the freshly installed binary. Do not consult PATH or use the
// running (old) process's templates to interpret on-disk ownership.
func installedCLI(ctx context.Context, path string, args ...string) ([]byte, int) {
	cmd := exec.CommandContext(ctx, path, args...)
	if len(args) > 1 && args[0] == "daemon" && args[1] == "adopt-install" {
		cmd.Env = append(cmd.Environ(), deferIntegrationEnv+"=1")
	}
	cmd.WaitDelay = time.Second
	out := &limitBuffer{limit: maxReconcileReceipt}
	cmd.Stdout = out
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && ctx.Err() == nil && !out.exceeded {
			return out.Bytes(), exit.ExitCode()
		}
		return nil, -1
	}
	if out.exceeded {
		return nil, -1
	}
	return out.Bytes(), 0
}

func upgradeSelectedIntegrations(ctx context.Context, path, target string, agents []string) integrationUpgrade {
	result := integrationUpgrade{Version: target, Path: path, Upgraded: true, IntegrationState: "unconfirmed"}
	if !validAgentSelection(agents) {
		return result
	}
	query, cancel := context.WithTimeout(ctx, 10*time.Second)
	banner, code := installedCLI(query, path, "version")
	fields := strings.Fields(string(banner))
	if code != 0 || len(fields) != 4 || fields[0] != "mobterm-cli" || fields[1] != target || fields[3] != platformOS+"/"+platformArch {
		cancel()
		return result
	}
	result.Verified = true
	wire, code := installedCLI(query, path, "capabilities", "--json")
	cancel()
	var caps struct {
		V        int    `json:"v"`
		Version  string `json:"version"`
		Protocol int    `json:"hooks_reconcile_agents"`
		Path     string `json:"hooks_reconcile_path"`
	}
	if code != 0 || json.Unmarshal(wire, &caps) != nil || caps.V != 1 || caps.Version != target {
		return result
	}
	if caps.Protocol != 1 {
		result.IntegrationState = "unsupported"
		return result
	}
	if caps.Path != path {
		return result
	}
	migrate, stop := context.WithTimeout(ctx, reconcileTimeout+2*time.Second)
	defer stop()
	wire, code = installedCLI(migrate, path, "hooks", "reconcile", "--agents", strings.Join(agents, ","), "--json")
	var receipt reconcileReceipt
	if !decodeUpgradeReceipt(wire, &receipt) || !receipt.validUpgrade(path, target, code, agents...) {
		return result
	}
	result.Receipt = &receipt
	result.IntegrationState = receipt.Overall
	return result
}

// encoding/json matches fields case-insensitively and accepts duplicate keys.
// Bind the exact v1 field names and required boolean before using decoded facts.
func decodeUpgradeReceipt(wire []byte, receipt *reconcileReceipt) bool {
	if len(wire) > maxReconcileReceipt || !json.Valid(wire) {
		return false
	}
	root, err := parseJSONC(wire)
	if err != nil || !exactReceiptFields(root, "v", "operation", "cli_version", "cli_path", "overall", "requires_action", "agents") {
		return false
	}
	if action := root.keys["requires_action"]; action.kind != 't' && action.kind != 'f' {
		return false
	}
	for _, agent := range root.keys["agents"].children {
		if !exactReceiptFields(agent, "agent", "status", "components") {
			return false
		}
		for _, row := range agent.keys["components"].children {
			if !exactReceiptFields(row, "component", "status", "reason", "activation") {
				return false
			}
		}
	}
	return json.Unmarshal(wire, receipt) == nil
}

func exactReceiptFields(obj *jsoncNode, names ...string) bool {
	for _, name := range names {
		if obj.keys[name] == nil {
			return false
		}
		for key := range obj.keys {
			if name != key && strings.EqualFold(key, name) {
				return false
			}
		}
	}
	return true
}

func (r reconcileReceipt) validUpgrade(path, target string, code int, selected ...string) bool {
	if r.V != 1 || r.Operation != "reconcile" || r.CLIPath != path || r.CLIVersion != target ||
		!(code == 0 && r.Overall == "complete" || code == 2 && r.Overall == "attention") {
		return false
	}
	// Only unscoped legacy receipts may omit optional rows. A selected
	// upgrade must report every requested Agent and no additional ones.
	i := 0
	for _, spec := range agentAdapters {
		if selected != nil && !slices.Contains(selected, spec.name) {
			continue
		}
		if i == len(r.Agents) || r.Agents[i].Agent != spec.name {
			if selected == nil && spec.optional {
				continue
			}
			return false
		}
		a := r.Agents[i]
		i++
		if len(spec.components) != len(a.Components) {
			return false
		}
		for j, c := range a.Components {
			if c.Component != spec.components[j] || !c.validUpgrade(a.Agent) {
				return false
			}
		}
	}
	if i != len(r.Agents) {
		return false
	}
	expected := reconcileReceipt{Agents: slices.Clone(r.Agents)}
	expected.summarize()
	if expected.Overall != r.Overall || expected.RequiresAction != r.RequiresAction {
		return false
	}
	for i, a := range expected.Agents {
		if r.Agents[i].Status != a.Status {
			return false
		}
	}
	return true
}

func (c reconcileComponent) validUpgrade(agent string) bool {
	switch c.Status {
	case "skipped":
		return c.Activation == "unknown" && (c.neutralSkip() || slices.Contains([]string{"missing_agent", "probe_failed", "unsupported"}, c.Reason))
	case "attention":
		return c.Activation == "unknown" && slices.Contains([]string{"ownership_conflict", "disabled", "pending_conflict", "unsupported", "write_failed", "maintenance_in_progress"}, c.Reason)
	case "current":
		return c.Reason == "current" && (c.Activation == "unknown" || agent == "codex" && c.Activation == "native_review_required")
	case "updated":
		return c.Reason == "updated" && (c.Activation == "restart_required" || agent == "codex" && c.Activation == "native_review_required")
	}
	return false
}

func (r integrationUpgrade) display(h humanResult) {
	if !r.Verified {
		if r.Upgraded {
			h.line("warning", "CLI replaced; version unconfirmed. Integrations were not run.")
		} else {
			h.line("warning", "CLI version unconfirmed. Integrations were not run.")
		}
		return
	}
	h.line("success", "Verified mobterm-cli "+r.Version)
	h.line("", "Path: "+terminalText(r.Path))
	if r.Receipt != nil {
		r.Receipt.display(h)
		return
	}
	if r.IntegrationState == "unsupported" {
		h.line("warning", "Integration migration unsupported. Review existing integrations in Agent management.")
		return
	}
	h.line("warning", "Integration result unconfirmed. Check with hooks reconcile --check.")
}
