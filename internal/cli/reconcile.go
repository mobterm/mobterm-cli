package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	reconcileTimeout     = time.Minute
	reconcileWriteBudget = 8 * time.Second
	maxReconcileReceipt  = 32 * 1024
)

// Installation admission and execution must agree on the final check flag,
// including explicit boolean values and repeated arguments.
func reconcileOptions(args []string) (check, all, valid bool) {
	f, err := flags("hooks reconcile", args, func(f *flag.FlagSet) {
		f.BoolVar(&check, "check", false, "")
		f.BoolVar(&all, "all", false, "")
		f.Bool("json", false, "")
	})
	return check, all, err == nil && f.NArg() == 0
}

type reconcileComponent struct {
	Component  string                 `json:"component"`
	Status     string                 `json:"status"`
	Reason     string                 `json:"reason"`
	Activation string                 `json:"activation"`
	Diagnostic *integrationDiagnostic `json:"diagnostic,omitempty"`
	Enablement string                 `json:"enablement,omitempty"`
}
type reconcileAgent struct {
	ActualVersion  string               `json:"actual_version,omitempty"`
	MinimumVersion string               `json:"minimum_version,omitempty"`
	Agent          string               `json:"agent"`
	Status         string               `json:"status"`
	Components     []reconcileComponent `json:"components"`
}
type reconcileReceipt struct {
	V              int              `json:"v"`
	Operation      string           `json:"operation"`
	CLIVersion     string           `json:"cli_version"`
	CLIPath        string           `json:"cli_path"`
	Overall        string           `json:"overall"`
	RequiresAction bool             `json:"requires_action"`
	Agents         []reconcileAgent `json:"agents"`
}

// SSH clients bind the receipt to the absolute spelling they executed. Keep
// that spelling for system aliases only after checking file identity. Owned
// configuration still uses os.Executable, as it did at the original install.
func reconcileInvocationPath(executable, invoked string) string {
	if executable == invoked || !filepath.IsAbs(invoked) {
		return executable
	}
	running, err := os.Stat(executable)
	if err != nil {
		return executable
	}
	selected, err := os.Stat(invoked)
	if err == nil && os.SameFile(running, selected) {
		return invoked
	}
	return executable
}

// Check the directory and the bounded set of ownership records without
// initializing a store, following a symlink or opening a special file.
func reconcileCandidate(s Store, agent, component string) (bool, error) {
	if err := nativeRealParents(filepath.Join(s.Dir, "ownership")); err != nil {
		return false, err
	}
	checkNode := func(path string, directory bool) (bool, error) {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if directory && !info.IsDir() || !directory && !info.Mode().IsRegular() {
			return false, diagnosticError("unsafe_file_type", errors.New("unexpected ownership record type"))
		}
		if !ok || stat.Uid != uint32(os.Geteuid()) {
			return false, diagnosticError("unsafe_owner", errors.New("unsafe ownership record owner"))
		}
		if info.Mode().Perm()&0077 != 0 {
			return false, diagnosticError("unsafe_permissions", errors.New("unsafe ownership record permissions"))
		}
		return true, nil
	}
	if exists, err := checkNode(s.Dir, true); err != nil || !exists {
		return false, err
	}
	names := []string{nativeRecordName(agent)}
	if component == "hooks" {
		names = []string{"hooks-" + agent + ".json", hookTransactionName(agent)}
	}
	found := false
	for _, name := range names {
		exists, err := checkNode(filepath.Join(s.Dir, name), false)
		if err != nil {
			return false, err
		}
		found = found || exists
	}
	return found, nil
}

func reconcile(ctx context.Context, s Store, executable string, check bool) reconcileReceipt {
	return reconcileAgents(ctx, s, executable, check, false)
}

// Include unconfigured components only during installation and explicit
// --all runs. Older clients and Doctor can still inspect owned entries alone.
func reconcileAgents(ctx context.Context, s Store, executable string, check, all bool) reconcileReceipt {
	result := reconcileReceipt{V: 1, Operation: "reconcile", CLIPath: reconcileInvocationPath(executable, os.Args[0]), CLIVersion: version}
	if check {
		result.Operation = "check"
	}
	probes := make([]agentProbe, len(agentAdapters))
	var pending sync.WaitGroup
	for i, spec := range agentAdapters {
		agent := reconcileAgent{Agent: spec.name}
		needsProbe := false
		disabled, prefErr := integrationOptedOut(s, spec.name)
		for _, component := range spec.components {
			row := reconcileComponent{Component: component, Activation: "unknown"}
			switch exists, err := reconcileCandidate(s, spec.name, component); {
			case prefErr != nil:
				row.Status, row.Reason = "attention", "ownership_conflict"
				row = row.withError(prefErr, "ownership_record", "record_read_failed")
			case err != nil:
				row.Status, row.Reason = "attention", "ownership_conflict"
				row = row.withError(err, "ownership_record", "record_read_failed")
			case disabled && exists:
				row.Status, row.Reason = "attention", "disabled"
				row = row.withDiagnostic("user_disabled", "agent_settings")
			case disabled || !exists && !all:
				row.Status, row.Reason = "skipped", "unmanaged"
			case !exists:
				row.Reason = firstInstall
				needsProbe = true
			default:
				needsProbe = true
			}
			agent.Components = append(agent.Components, row)
		}
		// Older upgraders validate exactly the four original entries. Do not
		// add a fifth row to a legacy installation until it owns this hook.
		if spec.name == "antigravity" && agent.Components[0].Reason == "unmanaged" {
			continue
		}
		result.Agents = append(result.Agents, agent)
		if needsProbe {
			pending.Go(func() { probes[i] = probeAgent(ctx, spec.name) })
		}
	}
	pending.Wait()
	for i := range result.Agents {
		a := &result.Agents[i]
		writeCtx, cancel := context.WithTimeout(ctx, reconcileWriteBudget)
		for j, row := range a.Components {
			if row.Status != "" {
				continue
			}
			p := probes[i]
			a.MinimumVersion = minimums[a.Agent].String()
			if p.status == probeOK && p.reason != "unknown_output" {
				a.ActualVersion = p.actual
			}
			switch {
			case p.status == probeNotFound && row.Reason == firstInstall:
				row.Status, row.Reason = "skipped", "unmanaged"
				a.MinimumVersion = ""
			case p.status == probeNotFound:
				row.Status, row.Reason = "skipped", "missing_agent"
			case p.status != probeOK || p.reason == "unknown_output":
				row.Status, row.Reason = "skipped", "probe_failed"
			case p.reason != "":
				row.Status, row.Reason = "skipped", "unsupported"
			case row.Reason == firstInstall:
				row = installNewComponent(writeCtx, s, a.Agent, row.Component, executable, check)
			case row.Component == "hooks":
				row = reconcileClassicMode(writeCtx, s, a.Agent, executable, p, check, all, nil)
			default:
				row = reconcileNativeMode(writeCtx, s, a.Agent, executable, p, check, all, nil)
			}
			a.Components[j] = row
		}
		cancel()
	}
	if n := len(result.Agents); n > 0 && result.Agents[n-1].Agent == "antigravity" && result.Agents[n-1].Components[0].Reason == "unmanaged" && result.Agents[n-1].ActualVersion == "" {
		result.Agents = result.Agents[:n-1]
	}
	result.summarize()
	return result
}

func (r *reconcileReceipt) summarize() {
	r.Overall, r.RequiresAction = "complete", false
	for i := range r.Agents {
		a := &r.Agents[i]
		var attention, done bool
		a.Status = "skipped"
		for _, c := range a.Components {
			switch c.Status {
			case "attention":
				a.Status = "attention"
				attention = true
			case "skipped":
				attention = attention || c.Reason != "unmanaged"
			case "updated", "available":
				done = true
				a.Status = c.Status
			case "current":
				done = true
				if a.Status == "skipped" {
					a.Status = "current"
				}
			}
			if c.Status == "available" {
				r.RequiresAction = true
			}
		}
		if attention {
			r.Overall, r.RequiresAction = "attention", true
			if done {
				a.Status = "partial"
			}
		}
	}
}

func (r reconcileReceipt) display(h humanResult) {
	h.line("title", "Agent integrations ("+r.Operation+")")
	for _, a := range r.Agents {
		for _, c := range a.Components {
			label := strings.ReplaceAll(c.Reason, "_", " ")
			if c.Diagnostic != nil {
				label = integrationDiagnostics[c.Diagnostic.Code].description
			} else if c.Reason == "unsupported" && a.ActualVersion != "" {
				label = fmt.Sprintf("update %s; %s requires >=%s for integration", a.Agent, a.ActualVersion, a.MinimumVersion)
			} else if c.Reason == "ownership_conflict" {
				label = "Integration ownership is unclear. Run Doctor to check whether an update is safe."
			}
			line := fmt.Sprintf("%s %s: %s (%s)", a.Agent, c.Component, c.Status, label)
			if c.Status == "attention" && c.Reason != "write_failed" && c.Reason != "maintenance_in_progress" {
				if r.Operation == "check" {
					line += " This component is ineligible for automatic update."
				} else {
					line += " Check the component before attempting another update."
				}
			}
			if c.Enablement == "unknown" && a.Agent == "pi" {
				line += " Pi extension rules could not confirm enablement."
			}
			switch c.Activation {
			case "native_review_required":
				line += " Verify trust in Codex /hooks. Runtime loading unknown."
			case "restart_required":
				line += " Restart the Agent."
			default:
				if c.Reason != "unmanaged" {
					line += " Agent configuration loading has not been confirmed."
				}
			}
			h.line("", line)
		}
	}
}
