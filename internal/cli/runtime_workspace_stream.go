package cli

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sync"
	"time"
)

const workspaceStreamFrames = 90
const workspaceFramesPerMinute = 120

type workspaceStreamKey struct{}

// Only one visible thread per Pair and connector. Keep its opaque identity,
// watermarks and fingerprints, never a transcript, request payload or key.
type workspaceStreamLease struct {
	watch                runtimeWatch
	identity             agentSessionID
	session, sessionHash string
	envelope             runtimeBusinessEnvelope
	mark                 WorkspaceWatermark
	frames               int
}

type workspaceStreams struct {
	write   func(context.Context, []byte) error
	metrics *runtimeTraffic
	wake    chan struct{}
	mu      sync.Mutex
	byPair  map[string]*workspaceStreamLease
	// Only the connector observer advances leases and the minute counter.
	minute int64
	count  int
}

func newWorkspaceStreams(write func(context.Context, []byte) error, metrics *runtimeTraffic) *workspaceStreams {
	return &workspaceStreams{write: write, metrics: metrics, wake: make(chan struct{}, 1), byPair: make(map[string]*workspaceStreamLease)}
}

func (h *workspaceStreams) active() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.byPair) != 0
}

// The digest sampled before inspect ensures a change concurrent with the
// initial snapshot is considered on the next tick. The relay also requires
// the original committed inspect receipt before accepting any sample.
func (h *workspaceStreams) subscribe(g *runtimeBusinessGate, q workspaceRequestFrame, out workspaceReceipt) bool {
	e := g.Envelope
	if g.TrustedLocal || e.Capability != runtimeAgentWorkspace || e.Operation != "inspect" ||
		q.Action != "history" || !q.Stream || q.Cursor != "" || q.RequestCursor != "" ||
		e.PairID != q.Pair || out.Session == nil || out.Session.ID != q.SessionID || g.watchDigest == "" ||
		out.WorkspaceWatermark == nil || out.State != "completed" || len(out.Requests) > 0 || out.NextRequestCursor != "" {
		return false
	}
	e.Type, e.Nonce, e.Ciphertext = "workspace_stream", "", ""
	w := runtimeWatch{
		runtimeWatchID: runtimeWatchID{pair: e.PairID, capability: runtimeAgentWorkspace},
		binding:        accessBinding(g.Pair), generation: e.GrantGeneration, stopGeneration: e.StopGeneration,
		digest: g.watchDigest, expires: time.Unix(e.IssuedAt, 0).Add(runtimeWatchLease),
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.byPair) >= runtimeWatchLimit && h.byPair[q.Pair] == nil {
		return false
	}
	h.byPair[q.Pair] = &workspaceStreamLease{watch: w, identity: q.agentSessionID, session: q.SessionID,
		sessionHash: runtimeWatchHash(out.Session), envelope: e, mark: *out.WorkspaceWatermark}
	select {
	case h.wake <- struct{}{}:
	default:
	}
	return true
}

func (h *workspaceStreams) current(l *workspaceStreamLease, remove bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.byPair[l.identity.Pair] != l {
		return false
	}
	if remove {
		delete(h.byPair, l.identity.Pair)
	}
	return true
}

func (h *workspaceStreams) poll(ctx context.Context, s Store, key string, r runtimeRecord, sessions func() string) {
	h.mu.Lock()
	leases := slices.Collect(maps.Values(h.byPair))
	h.mu.Unlock()
	for _, l := range leases {
		if ctx.Err() != nil {
			return
		}
		if _, ok := l.watch.authorizedRecord(s, key, r); !ok {
			h.current(l, true)
			continue
		}
		current := sessions()
		if current == "" || current == l.watch.digest {
			continue
		}
		minute := time.Now().Unix() / 60
		if h.minute != minute {
			h.minute, h.count = minute, 0
		}
		if h.count >= workspaceFramesPerMinute {
			continue
		}
		// No unbounded queues. Collapse changes to the latest projection.
		if !h.push(ctx, s, key, r, l) {
			h.current(l, true)
			continue
		}
		l.watch.digest = current
	}
}

func (h *workspaceStreams) push(ctx context.Context, s Store, key string, r runtimeRecord, l *workspaceStreamLease) bool {
	srv, ok := ctx.Value(sessionServiceKey{}).(*agentSessionService)
	if !ok || srv.store.Dir != s.Dir || !h.current(l, false) {
		return false
	}
	p, err := replyPair(s, l.identity.Pair)
	if err != nil || accessBinding(p) != l.watch.binding {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, runtimeReceiptBudget)
	defer cancel()
	// The read-only lease has its own lifetime. Keep both original header
	// times in the AEAD, and never extend a command or inspect operation.
	g := runtimeBusinessGate{Key: key, Pair: p, Envelope: l.envelope, Capability: runtimeAgentWorkspace}
	g.Envelope.Deadline = l.watch.expires.Unix()
	ctx = context.WithValue(ctx, runtimeBusinessContextKey{}, &g)
	q := workspaceRequestFrame{agentSessionID: l.identity, Action: "history", SessionID: l.session,
		AfterEpoch: l.mark.Epoch, AfterSequence: &l.mark.Sequence}
	if !srv.workspaceAllowed(ctx, q) {
		return false
	}
	// A slow native read or a concurrent inspection can use up the sample
	// budget. Reserve time to recheck access and send refresh_required so
	// the phone doesn't wait for the rest of a silent 90-second lease.
	sample, stop := context.WithTimeout(ctx, time.Second)
	out := srv.inspectWorkspaceHistory(sample, p, q)
	valid := sample.Err() == nil && out.State == "completed" && out.Session != nil && out.Session.ID == l.session && out.Delta &&
		out.WorkspaceWatermark != nil && out.Epoch == l.mark.Epoch && out.BaseSequence != nil && *out.BaseSequence == l.mark.Sequence &&
		len(out.Requests) == 0 && out.NextRequestCursor == ""
	stop()
	hash := runtimeWatchHash(out.Session)
	if valid && hash == l.sessionHash && *out.WorkspaceWatermark == l.mark {
		return true // Another conversation changed.
	}
	body := runtimeBusinessReply{Error: "refresh_required"}
	if valid && l.frames+1 < workspaceStreamFrames {
		out.FrameSequence = l.frames + 1
		if b, err := json.Marshal(out); err == nil && len(b) <= workspaceFrameLimit {
			body = runtimeBusinessReply{OK: true, Result: b}
		}
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return false
	}
	secret, err := decode64(p.EncryptionKey, 32)
	if err != nil {
		return false
	}
	frame, err := sealRuntimeBusiness(secret, r.APIURL, l.envelope, raw, nil)
	if err != nil {
		return false
	}
	b, err := json.Marshal(frame)
	if err != nil || len(b) > 192<<10 || !srv.workspaceAllowed(ctx, q) || !h.current(l, false) {
		return false
	}
	if _, ok := l.watch.authorizedRecord(s, key, r); !ok {
		return false
	}
	h.count++
	if h.write(ctx, b) != nil {
		return false
	}
	h.metrics.streamFrames.Add(1)
	if !body.OK {
		return false
	}
	l.frames++
	l.sessionHash, l.mark = hash, *out.WorkspaceWatermark
	return true
}
