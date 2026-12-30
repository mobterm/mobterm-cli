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
type workspaceInspectionKey struct{}

// The connector records arrival order before workers can race on admission
// or grant checks. The Pair hint has no effect until the request is verified.
type workspaceInspection struct {
	pair       string
	superseded bool
}

// Only one visible directory or thread per Pair and connector. Keep its opaque identity,
// watermarks and fingerprints, never a transcript, request payload or key.
type workspaceStreamLease struct {
	watch                runtimeWatch
	identity             agentSessionID
	session, sessionHash string
	envelope             runtimeBusinessEnvelope
	mark                 WorkspaceWatermark
	frames               int
	directory            bool
	limit                int
}

type workspaceStreams struct {
	write   func(context.Context, []byte) error
	metrics *runtimeTraffic
	wake    chan struct{}
	mu      sync.Mutex
	byPair  map[string]*workspaceStreamLease
	pending []*workspaceInspection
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

func (h *workspaceStreams) subscribed(pair string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.byPair[pair] != nil
}

// Only in-flight inspections occupy the list, bounded by the connector's
// worker slots. A superseded read keeps that fact after its successor exits.
func (h *workspaceStreams) begin(ctx context.Context, pair string) (context.Context, func()) {
	read := &workspaceInspection{pair: pair}
	h.mu.Lock()
	h.pending = append(h.pending, read)
	h.mu.Unlock()
	return context.WithValue(ctx, workspaceInspectionKey{}, read), func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.pending = slices.DeleteFunc(h.pending, func(r *workspaceInspection) bool { return r == read })
	}
}

// The digest sampled before inspect ensures a change concurrent with the
// initial snapshot is considered on the next tick. The relay also requires
// the original committed inspect receipt before accepting any sample.
func (h *workspaceStreams) subscribe(ctx context.Context, q workspaceRequestFrame, out workspaceReceipt) bool {
	read, ok := ctx.Value(workspaceInspectionKey{}).(*workspaceInspection)
	if !ok || read.pair != q.Pair || q.Cursor != "" || q.RequestCursor != "" || q.Query != "" ||
		(q.Action != "list" && q.Action != "history") || out.State != "completed" {
		return false
	}
	g := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	e := g.Envelope
	if g.TrustedLocal || e.Capability != runtimeAgentWorkspace || e.Operation != "inspect" || e.PairID != q.Pair || e.RequestID == "" {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	i := slices.Index(h.pending, read)
	if i < 0 || read.superseded {
		// A late directory fingerprint must not renew the Pair-wide watch.
		g.watchDigest = ""
		return false
	}
	// Only a successful head read may supersede earlier inspections. This
	// includes a plain read that intentionally returns to broad hints.
	for _, earlier := range h.pending[:i] {
		if earlier.pair == q.Pair {
			earlier.superseded = true
		}
	}
	delete(h.byPair, q.Pair)
	if !q.Stream || g.watchDigest == "" || len(out.Requests) > 0 || out.NextRequestCursor != "" {
		return false
	}
	lease := &workspaceStreamLease{identity: q.agentSessionID, session: q.SessionID}
	switch q.Action {
	case "list":
		if out.DirectoryDigest == "" {
			return false
		}
		lease.directory, lease.limit, lease.sessionHash = true, q.Limit, out.DirectoryDigest
	case "history":
		if out.Session == nil || out.Session.ID != q.SessionID || out.WorkspaceWatermark == nil {
			return false
		}
		lease.mark, lease.sessionHash = *out.WorkspaceWatermark, runtimeWatchHash(out.Session)
	default:
		return false
	}
	e.Type, e.Nonce, e.Ciphertext = "workspace_stream", "", ""
	w := runtimeWatch{
		runtimeWatchID: runtimeWatchID{pair: e.PairID, capability: runtimeAgentWorkspace},
		binding:        accessBinding(g.Pair), generation: e.GrantGeneration, stopGeneration: e.StopGeneration,
		digest: g.watchDigest, expires: time.Unix(e.IssuedAt, 0).Add(runtimeWatchLease),
	}
	if len(h.byPair) >= runtimeWatchLimit && h.byPair[q.Pair] == nil {
		return false
	}
	lease.watch, lease.envelope = w, e
	h.byPair[q.Pair] = lease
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

func (h *workspaceStreams) poll(ctx context.Context, s Store, key string, r runtimeRecord, sessions func() workspaceFingerprints) {
	h.mu.Lock()
	leases := slices.Collect(maps.Values(h.byPair))
	h.mu.Unlock()
	// A directory scan can touch all providers. Run it at most once
	// per tick for this installation, after the visible history samples.
	slices.SortStableFunc(leases, func(a, b *workspaceStreamLease) int {
		if a.directory == b.directory {
			return 0
		}
		if a.directory {
			return 1
		}
		return -1
	})
	var scan workspaceDirectoryScan
	for _, l := range leases {
		if ctx.Err() != nil {
			return
		}
		if _, ok := l.watch.authorizedRecord(s, key, r); !ok {
			h.current(l, true)
			continue
		}
		current := sessions().history
		if l.directory {
			current = sessions().directory
		}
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
		if !h.push(ctx, s, key, r, l, &scan) {
			h.current(l, true)
			continue
		}
		l.watch.digest = current
	}
}

type workspaceDirectoryScan struct{ attempted, ready bool }

func (h *workspaceStreams) push(ctx context.Context, s Store, key string, r runtimeRecord, l *workspaceStreamLease, scan *workspaceDirectoryScan) bool {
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
	if l.directory {
		q = workspaceRequestFrame{agentSessionID: l.identity, Action: "list", Limit: l.limit}
	}
	if !srv.workspaceAllowed(ctx, q) {
		return false
	}
	// A slow native read or a concurrent inspection can use up the sample
	// budget. Reserve time to recheck access and send refresh_required so
	// the phone doesn't wait for the rest of a silent 90-second lease.
	sample, stop := context.WithTimeout(ctx, time.Second)
	var out workspaceReceipt
	var hash string
	var valid bool
	if l.directory {
		// Only the installation index is shared. Project the public rows
		// afresh for each Pair (including its own notification identifiers).
		if !scan.attempted {
			scan.attempted = true
			scan.ready = srv.refreshWorkspace(sample, q) == nil
		}
		if scan.ready {
			if idx, err := srv.loadWorkspace(q); err == nil {
				out = srv.workspaceSessionPage(sample, idx, p, q)
				hash = out.DirectoryDigest
				valid = sample.Err() == nil && out.State == "completed" && hash != ""
			}
		}
	} else {
		out = srv.inspectWorkspaceHistory(sample, p, q)
		hash = runtimeWatchHash(out.Session)
		valid = sample.Err() == nil && out.State == "completed" && out.Session != nil && out.Session.ID == l.session && out.Delta &&
			out.WorkspaceWatermark != nil && out.Epoch == l.mark.Epoch && out.BaseSequence != nil && *out.BaseSequence == l.mark.Sequence &&
			len(out.Requests) == 0 && out.NextRequestCursor == ""
	}
	stop()
	if valid && hash == l.sessionHash && (l.directory || *out.WorkspaceWatermark == l.mark) {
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
	l.sessionHash = hash
	if !l.directory {
		l.mark = *out.WorkspaceWatermark
	}
	return true
}
