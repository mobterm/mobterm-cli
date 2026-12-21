package cli

import (
	"context"
	"sync"
)

// agentDiagnostics only probes isolated runtimes and reads owned hook configuration.
// It must never initialize installation identity or access pairs, outbox or API.
func agentDiagnostics(ctx context.Context, s Store) map[string]any {
	var probes [len(agentAdapters)]agentProbe
	var pending sync.WaitGroup
	for i, spec := range agentAdapters {
		pending.Go(func() { probes[i] = probeAgent(ctx, spec.name) })
	}
	pending.Wait()
	capabilities := map[string]any{
		"herdr":  map[string]any{"minimum_version": herdrMinimumVersion.String(), "source": "native Agent hooks only"},
		"tmux":   map[string]any{"minimum_version": tmuxMinimumVersion},
		"target": map[string]any{"resolve": true, "tmux_occupant": "tmux-proc-v1"},
	}
	for i, spec := range agentAdapters {
		capabilities[spec.name] = spec.capabilities(probes[i])
	}
	health := hookHealth(s, capabilities)
	installed := make(map[string]bool, len(agentAdapters))
	for _, spec := range agentAdapters {
		if spec.hasHooks() {
			installed[spec.name] = health[spec.name].notifyInstalled
		} else {
			installed[spec.name] = nativeHooksInstalled(s, spec.name)
		}
	}
	return map[string]any{
		"support_policy": agentSupportPolicy,
		"capabilities":   capabilities,
		"hooks":          installed,
		"health":         health,
	}
}

func discoverAgents(ctx context.Context, s Store) (map[string]any, error) {
	result := agentDiagnostics(ctx, s)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	capabilities := result["capabilities"].(map[string]any)
	delete(capabilities, "herdr")
	delete(capabilities, "tmux")
	delete(capabilities, "target")
	result["v"] = 1
	result["scope"] = "agents"
	result["discovery_version"] = 1
	result["version"] = version
	result["commit"] = commit
	return result, nil
}
