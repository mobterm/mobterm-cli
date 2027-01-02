package cli

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	runtimeWatchLimit = 32
	runtimeWatchLease = 90 * time.Second
)

// A hint has no authority, payload or object identity.
type runtimeChange struct {
	V          int    `json:"v"`
	Type       string `json:"type"`
	Topic      string `json:"topic"`
	Pair       string `json:"pair_id"`
	Generation int64  `json:"grant_generation"`
}

type runtimeWatchContextKey struct{}

type runtimeWatchSink chan<- runtimeWatch

type runtimeWatchID struct {
	pair, topic, capability, agent string
	scope                          workspaceScope
	job                            quickResultIdentity
	workspace                      runtimeWorkspaceFrame
}

type runtimeWatch struct {
	runtimeWatchID
	binding, jobKeyDigest      string
	jobStateOnly               bool
	streamRequest              string
	generation, stopGeneration int64
	digest                     string
	history                    workspaceHistoryHint
	ambientInterval            time.Duration
	next, expires              time.Time
}

// Only successful, fresh reads from a negotiated connector can renew interest.
// Keep no request, Pair secret, job key, command or response in the watcher.
func registerRuntimeWatch(ctx context.Context, q runtimeBusinessRequest, result any) {
	sink, ok := ctx.Value(runtimeWatchContextKey{}).(runtimeWatchSink)
	if !ok || ctx.Err() != nil {
		return
	}
	g := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	w := runtimeWatch{generation: g.Envelope.GrantGeneration, stopGeneration: g.Envelope.StopGeneration, binding: accessBinding(g.Pair)}
	w.pair, w.capability = g.Pair.PairID, q.Capability
	switch {
	case q.agentWorkspace != nil && q.Operation == "inspect" && g.watchDigest != "":
		out, ok := result.(workspaceReceipt)
		if !ok || out.State != "completed" || out.Stream {
			return
		}
		w.topic, w.digest, w.scope = "sessions", g.watchDigest, q.agentWorkspace.scope()
		w.history = g.watchHistory
		if q.agentWorkspace.DirectoryMode == "ambient" {
			w.ambientInterval = ambientDirectoryInterval(out)
		}
	case q.Operation == "inspect" && g.watchDigest != "" &&
		(q.Capability == runtimeInventoryCapability || q.Capability == runtimeLifecycleCapability && q.lifecycle != nil && q.lifecycle.Action == "status"):
		w.topic, w.digest = "runtime", g.watchDigest
	case q.workspace != nil && q.Operation == "read":
		for _, read := range q.workspace {
			if read.watchDigest != "" {
				w.topic, w.workspace, w.digest = "workspace", read.runtimeWorkspaceFrame, read.watchDigest
				w.offer(sink)
			}
		}
		return
	case q.Operation == "inspect" && (q.doctorFrame != nil || q.integration != nil):
		w.topic, w.digest = "agents", g.watchDigest
		if q.doctorFrame != nil {
			w.agent = q.doctorFrame.Agent
		}
	case q.Operation == "inspect" && q.access != nil:
		w.topic = "access"
		reply, _ := result.(map[string]any)
		if reply["mode"] == "unified" {
			w.digest = runtimeWatchHash([]any{reply["policy_generation"], reply["revision"], reply["enabled"], reply["pi_gate"]})
		} else if reply["legacy_configuration_known"] == true {
			w.digest = runtimeWatchHash([]any{reply["legacy_approvals"], reply["legacy_interactions"], reply["legacy_replies"]})
		}
	case (q.Operation == "status" || q.Operation == "page") && q.jobLookup != nil:
		reply, _ := result.(map[string]any)
		status, ok := reply["receipt"].(quickJobReply)
		if streams := quickStreams(ctx); streams != nil {
			frames := 0
			if ok && status.State == "running" && q.Operation == "page" && q.jobPage.streamFrames > 0 {
				frames = q.jobPage.streamFrames
				w.streamRequest = g.Envelope.RequestID
			}
			streams.replace(q.jobLookup.Identity, w.streamRequest, frames)
		}
		if !ok || status.State != "running" {
			return
		}
		w.topic, w.job, w.jobKeyDigest = "jobs", status.quickResultIdentity, digest(q.jobLookup.ResultKey)
		w.jobStateOnly = q.Operation == "page" && q.jobPage.maxBytes == 0
		live, _ := reply["live"].(quickResultReceipt)
		w.digest = "running:" + live.Nonce
		if q.Operation == "page" && g.watchDigest != "" {
			w.digest = g.watchDigest
		}
	default:
		return
	}
	w.offer(sink)
}

func (w runtimeWatch) offer(sink runtimeWatchSink) {
	w.expires = time.Now().Add(runtimeWatchLease)
	select {
	case sink <- w:
	default: // Optional hints must never hold up a receipt.
	}
}

// A lease observes only the original local grant and connector incarnation.
// The relay independently checks current cloud authority before forwarding.
func (w runtimeWatch) authorizedRecord(s Store, key string, connected runtimeRecord) (runtimeRecord, bool) {
	if !time.Now().Before(w.expires) {
		return runtimeRecord{}, false
	}
	r, err := readRuntimeRecord(s, key)
	if err != nil || r.ManualStop || r.ID != connected.ID || r.Installation != connected.Installation ||
		r.Epoch != connected.Epoch || r.Generation != w.stopGeneration || r.CredentialGeneration != connected.CredentialGeneration {
		return runtimeRecord{}, false
	}
	p, err := replyPair(s, w.pair)
	g := r.Grants[w.pair]
	if w.capability == runtimeAgentWorkspace {
		access, e := readAccess(s)
		row, exists := access[w.pair]
		if !g.Confirmed || e != nil || exists && !row.grants(p, w.pair, r.Installation) {
			return r, false
		}
	}
	return r, err == nil && p.InstallationID == r.Installation && strings.TrimSuffix(p.APIURL, "/") == r.APIURL &&
		accessBinding(p) == w.binding && g.Generation == w.generation && g.KeyDigest == digest(p.EncryptionKey) && slices.Contains(g.Capabilities, w.capability)
}

func (w runtimeWatch) interval() time.Duration {
	if w.ambientInterval != 0 {
		return w.ambientInterval
	}
	if w.topic == "sessions" {
		return time.Second
	}
	if w.topic == "jobs" {
		return 2 * time.Second
	}
	return 5 * time.Second
}

type runtimeWatches map[runtimeWatchID]runtimeWatch

func (ws runtimeWatches) add(w runtimeWatch) {
	now := time.Now()
	id := w.runtimeWatchID
	// Moving a paginated list offscreen replaces its legacy broad hint
	// even when neither read requested a stream. Keep the history fallback.
	if w.scope == directoryScope {
		legacy := id
		legacy.scope = historyScope | directoryScope
		delete(ws, legacy)
	}
	if old, ok := ws[id]; ok && old.generation == w.generation && old.binding == w.binding && old.stopGeneration == w.stopGeneration {
		if w.digest == "" {
			w.digest = old.digest
		}
		w.next = old.next
		if w.streamRequest != "" || w.ambientInterval != old.ambientInterval {
			w.next = now.Add(w.interval())
		}
	} else {
		delete(ws, id)
		owned := 0
		for k := range ws {
			if k.pair == w.pair {
				owned++
			}
		}
		if len(ws) >= runtimeWatchLimit || owned >= runtimeWatchLimit/2 {
			return
		}
		if w.digest != "" {
			w.next = now.Add(w.interval())
		}
	}
	ws[id] = w
}

// One bounded observer per connector. Group a burst by Pair and topic, and
// rotate expensive directory queries so they cannot monopolize the loop.
func (ws runtimeWatches) poll(ctx context.Context, s Store, key string, r runtimeRecord) map[runtimeChange]runtimeWatch {
	sessions := sync.OnceValue(func() workspaceFingerprints { return watchWorkspaceDirectory(ctx, s, key) })
	hub, _ := ctx.Value(workspaceStreamKey{}).(*workspaceStreams)
	changes := map[runtimeChange]runtimeWatch{}
	if hub != nil {
		changes = hub.poll(ctx, s, key, r, sessions)
	}
	now := time.Now()
	due := slices.SortedFunc(maps.Values(ws), func(a, b runtimeWatch) int {
		return a.next.Compare(b.next)
	})
	directories := map[runtimeWorkspaceFrame]string{}
	agents := map[string]string{}
	for _, w := range due {
		if ctx.Err() != nil {
			break
		}
		id := w.runtimeWatchID
		if !now.Before(w.expires) {
			delete(ws, id)
			continue
		}
		if w.next.After(now) {
			continue
		}
		if w.topic == "workspace" && len(directories) > 0 {
			if _, cached := directories[w.workspace]; !cached {
				continue
			}
		}
		// A targeted stream supersedes the matching broad hints. In
		// particular a stale list watch must not scan on every token,
		// or wake a phone that only needs ambient directory updates.
		if w.topic == "sessions" && hub != nil && hub.subscribed(id.pair, id.scope) {
			delete(ws, id)
			continue
		}
		record, allowed := w.authorizedRecord(s, key, r)
		if !allowed {
			delete(ws, id)
			continue
		}
		var current string
		var finished bool
		switch w.topic {
		case "sessions":
			sample := sessions()
			current = sample.history
			if w.scope == directoryScope {
				current = sample.directory
			} else if w.scope == historyScope {
				// Legacy clients rely on Pair-wide output hints. Narrow them
				// only alongside an independently negotiated directory.
				next := sample.historyHint(w.history.target)
				directory := id
				directory.scope = directoryScope
				if next == w.history && (now.Before(ws[directory].expires) ||
					hub != nil && hub.subscribed(id.pair, directoryScope)) {
					w.digest = current
				}
				w.history = next
			}
		case "runtime":
			current = runtimeHostDigest(record, w.capability)
		case "workspace":
			if _, ok := directories[w.workspace]; !ok {
				directories[w.workspace] = watchDirectory(ctx, s, w.workspace)
			}
			current = directories[w.workspace]
		case "agents":
			if _, ok := agents[w.agent]; !ok {
				agents[w.agent] = watchAgentDigest(s, w.agent)
			}
			current = agents[w.agent]
		case "access":
			current = w.accessDigest(s)
		case "jobs":
			current, finished = w.jobDigest(ctx, s, key, r)
		}
		if current != "" && w.digest != "" && w.digest != current && (w.streamRequest == "" || finished) {
			changes[runtimeChange{1, "changed", w.topic, w.pair, w.generation}] = w
		}
		if finished {
			delete(ws, id)
			continue
		}
		if current != "" {
			w.digest = current
		}
		w.next = now.Add(w.interval())
		if w.streamRequest != "" {
			// A slow socket write must not cause an immediate catch-up push.
			w.next = time.Now().Add(w.interval())
		}
		ws[id] = w
	}
	return changes
}

func watchRuntimeChanges(ctx context.Context, s Store, key string, r runtimeRecord, in <-chan runtimeWatch, send func(context.Context, []byte) error) {
	ws := runtimeWatches{}
	hub := ctx.Value(workspaceStreamKey{}).(*workspaceStreams)
	var urgent <-chan struct{}
	if srv, ok := ctx.Value(sessionServiceKey{}).(*agentSessionService); ok {
		srv.board.mu.Lock()
		srv.board.urgent = make(chan struct{}, 1)
		urgent = srv.board.urgent
		srv.board.mu.Unlock()
	}
	var tick <-chan time.Time
	var queue []runtimeChange
	var nextBurst time.Time
	pending := map[runtimeChange]runtimeWatch{}
	for {
		// Keep an idle connector asleep. Additional reads cannot postpone a
		// scheduled sample. Limit bursts to the negotiated relay's 240/minute.
		if tick == nil {
			if hub.active() {
				tick = time.After(500 * time.Millisecond)
			} else if len(ws) != 0 || len(queue) != 0 {
				tick = time.After(time.Second)
			}
		}
		select {
		case <-ctx.Done():
			return
		case w := <-in:
			ws.add(w)
		case <-hub.wake:
			// New subscription while idle. Keep any earlier scheduled tick.
		case <-urgent:
			if hub.active() && !hub.urgent {
				// Coalesce near-simultaneous starts, first text, questions
				// and completions. Ordinary edits stay on the regular timer.
				hub.urgent = true
				tick = time.After(25 * time.Millisecond)
			}
		case <-tick:
			tick = nil
			for event, w := range ws.poll(ctx, s, key, r) {
				if _, exists := pending[event]; !exists {
					if len(queue) >= runtimeWatchLimit {
						continue
					}
					queue = append(queue, event)
				}
				pending[event] = w
			}
			if len(queue) == 0 || time.Now().Before(nextBurst) {
				continue
			}
			nextBurst = time.Now().Add(time.Second)
			for range min(len(queue), 4) {
				event := queue[0]
				queue = queue[1:]
				w := pending[event]
				delete(pending, event)
				if _, allowed := w.authorizedRecord(s, key, r); !allowed || ctx.Err() != nil {
					continue
				}
				raw, _ := json.Marshal(event)
				write, stop := context.WithTimeout(ctx, runtimeReceiptBudget)
				err := send(write, raw)
				stop()
				if err != nil {
					// Retry a coalesced hint on the next authorized sample.
					// A real socket failure cancels the connector.
					pending[event] = w
					queue = append(queue, event)
					break
				}
			}
		}
	}
}
