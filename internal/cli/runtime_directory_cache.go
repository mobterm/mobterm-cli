package cli

import (
	"context"
	"sync"
	"time"
)

// Cache only filtered directory data on the connector that produced it. A
// continuation must still re-read tool bindings and pass all grant checks.
const runtimeDirectoryLifetime = 90 * time.Second
const runtimeDirectoryEntries = 4

type runtimeDirectoryCacheKey struct{}
type runtimeDirectoryScope struct {
	pair, binding, epoch, digest string
	grant, credential, stop      int64
	selector                     runtimeWorkspaceFrame
	target                       workspaceQuery
}

type runtimeDirectorySnapshot struct {
	data   []byte
	expiry time.Time
}
type runtimeDirectoryCache struct {
	mu      sync.Mutex
	entries map[runtimeDirectoryScope]runtimeDirectorySnapshot
	timer   *time.Timer
}

func directoryCacheFor(ctx context.Context, f runtimeWorkspaceFrame, target workspaceQuery) (*runtimeDirectoryCache, runtimeDirectoryScope) {
	cache, _ := ctx.Value(runtimeDirectoryCacheKey{}).(*runtimeDirectoryCache)
	g, _ := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if cache == nil || g == nil || g.Capability != runtimeWorkspaceCapability {
		return nil, runtimeDirectoryScope{}
	}
	e := g.Envelope
	digest := f.Digest
	f.Digest, f.Offset = "", 0
	return cache, runtimeDirectoryScope{
		pair: e.PairID, binding: accessBinding(g.Pair), epoch: e.RunEpoch, digest: digest,
		grant: e.GrantGeneration, credential: e.CredentialGeneration, stop: e.StopGeneration,
		selector: f, target: target,
	}
}

func (c *runtimeDirectoryCache) get(scope runtimeDirectoryScope) []byte {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[scope]
	if time.Now().Before(entry.expiry) {
		return entry.data
	}
	return nil
}

func (c *runtimeDirectoryCache) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.timer = nil
	now := time.Now()
	var next time.Time
	for scope, entry := range c.entries {
		if !now.Before(entry.expiry) {
			delete(c.entries, scope)
		} else if next.IsZero() || entry.expiry.Before(next) {
			next = entry.expiry
		}
	}
	if !next.IsZero() {
		c.timer = time.AfterFunc(time.Until(next), c.expire)
	}
}

func (c *runtimeDirectoryCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
	}
	clear(c.entries)
}

func (c *runtimeDirectoryCache) put(scope runtimeDirectoryScope, data []byte) {
	if c == nil || len(data) <= workspacePageBytes || len(data) > maxDiscoveryOutput {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[runtimeDirectoryScope]runtimeDirectorySnapshot)
	}
	if _, exists := c.entries[scope]; !exists && len(c.entries) >= runtimeDirectoryEntries {
		var first runtimeDirectoryScope
		var expiry time.Time
		for key, v := range c.entries {
			if expiry.IsZero() || v.expiry.Before(expiry) {
				first, expiry = key, v.expiry
			}
		}
		delete(c.entries, first)
	}
	c.entries[scope] = runtimeDirectorySnapshot{data, time.Now().Add(runtimeDirectoryLifetime)}
	if c.timer == nil {
		c.timer = time.AfterFunc(runtimeDirectoryLifetime, c.expire)
	}
}
