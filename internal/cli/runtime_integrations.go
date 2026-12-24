package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const integrationJournalKind runtimeJournalKind = ".integrations"

type integrationGateKey struct{}
type runtimeIntegrationFrame struct {
	V       int    `json:"v"`
	Agent   string `json:"agent"`
	Action  string `json:"action"`
	Plan    string `json:"plan,omitempty"`
	ID      string `json:"operation_id,omitempty"`
	Expires int64  `json:"expires_at,omitempty"`
}

func parseIntegrationFrame(op string, raw []byte) (*runtimeIntegrationFrame, error) {
	var f runtimeIntegrationFrame
	if len(raw) <= 4096 && decodeQuickResultObject(raw, &f) == nil && f.V == 1 && registeredAgent(f.Agent) {
		switch f.Action {
		case "install", "reinstall", "uninstall", "finish_pending_install":
			switch op {
			case "inspect":
				if f.Plan == "" && f.ID == "" && f.Expires == 0 {
					return &f, nil
				}
			case "send", "status":
				if bodyHashPattern.MatchString(f.Plan) && runtimeBusinessUUID(f.ID) && f.Expires > 0 && f.Expires <= 1<<53-1 {
					return &f, nil
				}
			}
		}
	}
	return nil, errors.New("runtime_integration_invalid")
}

// Tie a confirmation to the host-selected installation, component configuration and ownership records.
func integrationPlan(s Store, exe, agent, action string) (string, error) {
	target, safe := doctorTarget(s, exe)
	if !safe {
		return "", errDoctorUnsafe
	}
	fields := []string{"integrations.v1", target, agent, action}
	paths, err := integrationPaths(s, exe, agent)
	if err != nil {
		return "", err
	}
	for _, path := range paths {
		node, err := doctorNode(path)
		if err != nil {
			return "", err
		}
		fields = append(fields, path, node)
	}
	raw, err := json.Marshal(fields)
	return nativeDigest(raw), err
}

func integrationPaths(s Store, exe, agent string) ([]string, error) {
	paths := []string{filepath.Join(s.Dir, integrationPreferenceFile(agent))}
	spec, ok := agentCompatibilities[agent]
	if !ok {
		return nil, errors.New("runtime_integration_invalid")
	}
	if spec.hasHooks() {
		path, err := configPath(agent)
		if err != nil {
			return nil, err
		}
		paths = append(paths, path, filepath.Join(s.Dir, hookTransactionName(agent)), filepath.Join(s.Dir, "hooks-"+agent+".json"))
		if agent == "codex" {
			paths = append(paths, filepath.Join(filepath.Dir(path), "hooks.json"))
		}
	}
	if spec.hasAdapter() {
		path, err := nativeConfigPath(agent)
		if err != nil {
			return nil, err
		}
		paths = append(paths, path, filepath.Join(s.Dir, nativeRecordName(agent)))
		layout := nativeHookRecord{}
		if agent == "claude" {
			layout.ClaudeSkill = true
			layout.Reference = filepath.Join(s.Dir, "native", "claude-reply")
		}
		assets, _, err := layout.renderAssets(s, agent, path, exe, "")
		if err != nil {
			return nil, err
		}
		for name := range assets {
			paths = append(paths, name)
		}
		if agent == "pi" {
			paths = append(paths, filepath.Join(filepath.Dir(filepath.Dir(path)), "settings.json"))
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths), nil
}

func handleRuntimeIntegration(ctx context.Context, s Store, api API, p Pair, op string, f runtimeIntegrationFrame) (any, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if err = refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
		return nil, err
	}
	c := newManagementClaim[map[string]any](s, api, p, integrationJournalKind, f.ID, f.Expires, f)
	if op != "inspect" {
		existing, err := c.result(ctx, f.ID, nil)
		if err != nil || op == "status" || existing.State != "not_seen" {
			return existing, err
		}
		now := time.Now().Unix()
		if f.Expires <= now || f.Expires > now+30 {
			return nil, errors.New("runtime_request_expired")
		}
	}
	if err = checkFreshRuntimeBusinessGrant(ctx, s); err != nil {
		return nil, err
	}
	if op == "inspect" {
		seedAgentWatch(ctx, s, "")
	}
	plan, err := integrationPlan(s, exe, f.Agent, f.Action)
	if err != nil {
		return nil, err
	}
	discovery, err := discoverAgents(ctx, s)
	if err != nil {
		return nil, err
	}
	if err = refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
		return nil, err
	}
	if err = checkFreshRuntimeBusinessGrant(ctx, s); err != nil {
		return nil, err
	}
	if op == "inspect" {
		return map[string]any{"v": 1, "plan": plan, "discovery": discovery}, nil
	}
	path, err := runningInstallImage()
	if err != nil || !runtimeProcessImage(ctx, os.Getpid(), path) {
		return nil, errors.New("runtime_executable_changed")
	}
	allowed := false
	h := discovery["health"].(map[string]agentHealth)[f.Agent]
	supported := discovery["capabilities"].(map[string]any)[f.Agent].(map[string]any)["supported"] == true
	switch f.Action {
	case "finish_pending_install":
		allowed = h.RecoveryAction == "continue_install"
	case "uninstall":
		allowed = h.ConfigurationState != "not_configured"
	case "install":
		allowed = supported && h.RecoveryAction == "" && (h.ConfigurationState == "not_configured" || h.ConfigurationState == "partial")
	case "reinstall":
		allowed = supported && h.RecoveryAction == "" && h.ConfigurationState == "complete"
	}
	action := "install"
	if f.Action == "uninstall" {
		action = "uninstall"
	}
	receipt := map[string]any{"v": 1, "agent": f.Agent, "action": action, "ok": false}
	if allowed && plan == f.Plan {
		gate := func() error {
			if c.acquired {
				return checkFreshRuntimeBusinessGrant(ctx, s)
			}
			actual, err := integrationPlan(s, exe, f.Agent, f.Action)
			if err != nil || actual != f.Plan {
				return errors.New("integration_plan_changed")
			}
			if !c.acquire(ctx) {
				return errors.New("integration_claim_unavailable")
			}
			return nil
		}
		receipt, err = changeManagedHooks(context.WithValue(ctx, integrationGateKey{}, gate), s, f.Agent, action, f.Action == "finish_pending_install", exe)
		if c.err != nil {
			return nil, c.err
		}
	}
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), runtimeReceiptBudget)
	defer cancel()
	out, err := c.result(persist, f.ID, &receipt)
	if err != nil {
		return nil, err
	}
	if err = refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
		return nil, err
	}
	return out, checkFreshRuntimeBusinessGrant(ctx, s)
}

func integrationOperationFrame(ctx context.Context, s Store, api API, op string, in io.Reader) (any, error) {
	raw, p, ctx, err := pairedManagementFrame(ctx, s, runtimeIntegrationCapability, op, in)
	if err != nil {
		return nil, err
	}
	f, err := parseIntegrationFrame(op, raw)
	if err != nil {
		return nil, err
	}
	return handleRuntimeIntegration(ctx, s, api, p, op, *f)
}
