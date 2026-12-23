package cli

import (
	"context"
	"time"
)

type pairRecoveryKey struct{}

// SSH reconciliation has its own caller lifetime. A daemon pass must also
// belong to the same running installation and epoch when its GET completes.
// This read-only check can be used under the Store lock.
func pairRecoveryCurrent(ctx context.Context) bool {
	scope, _ := ctx.Value(pairRecoveryKey{}).(*agentRecovery)
	return ctx.Err() == nil && (scope == nil || scope.active())
}

const (
	runtimePairInterval = 15 * time.Minute
	runtimePairCooldown = 30 * time.Second
	runtimePairBudget   = 30 * time.Second
)

// One worker per running origin, including before its first relay grant.
// The buffered wake retains a reconnect during an offline pass and merges
// subsequent handshakes until the cooldown is over.
func runRuntimePairRecovery(ctx context.Context, s Store, r runtimeRecord, wake <-chan struct{}, reconcile func(context.Context, Store, API, string)) {
	api, closeIdle := newOwnedAPI()
	defer closeIdle()
	ctx = context.WithValue(ctx, pairRecoveryKey{}, &agentRecovery{store: s, runtime: r})
	for pairRecoveryCurrent(ctx) {
		check, cancel := context.WithTimeout(ctx, runtimePairBudget)
		reconcile(check, s, api, r.APIURL)
		cancel()
		if !sleepRuntime(ctx, runtimePairCooldown) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-time.After(runtimePairInterval - runtimePairCooldown):
		}
	}
}
