package cli

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"
)

const workspaceStreamFrames = 90
const workspaceFramesPerMinute = 120

type workspaceStreamKey struct{}
type workspaceInspectionKey struct{}

// Legacy list reads compete with both slots. A negotiated directory and
// history replace only their own slot, regardless of worker completion order.
type workspaceScope uint8

const (
	historyScope workspaceScope = 1 << iota
	directoryScope
)

func (q workspaceRequestFrame) scope() workspaceScope {
	if q.Action == "history" {
		return historyScope
	}
	if q.DirectoryMode != "" {
		return directoryScope
	}
	return historyScope | directoryScope
}

// The connector records arrival order before workers can race on admission
// or grant checks. The Pair hint has no effect until the request is verified.
type workspaceInspection struct {
	pair       string
	superseded workspaceScope
}

type workspaceSubscriptions struct {
	history, directory *workspaceStreamLease
}

// Keep opaque identities, watermarks and fingerprints, never a transcript,
// request payload or key.
type workspaceStreamLease struct {
	watch                runtimeWatch
	identity             agentSessionID
	session, sessionHash string
	envelope             runtimeBusinessEnvelope
	mark                 WorkspaceWatermark
	frames               int
	scope                workspaceScope
	ambient              bool
	interval             time.Duration
	limit                int
}

type workspaceStreams struct {
	write   func(context.Context, []byte) error
	metrics *runtimeTraffic
	wake    chan struct{}
	mu      sync.Mutex
	byPair  map[string]workspaceSubscriptions
	pending []*workspaceInspection
	// Only the connector observer advances leases and the minute counter.
	minute int64
	count  int
}

func newWorkspaceStreams(write func(context.Context, []byte) error, metrics *runtimeTraffic) *workspaceStreams {
	return &workspaceStreams{write: write, metrics: metrics, wake: make(chan struct{}, 1), byPair: make(map[string]workspaceSubscriptions)}
}

func (h *workspaceStreams) active() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.byPair) != 0
}

func (h *workspaceStreams) subscribed(pair string, scope workspaceScope) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	slots := h.byPair[pair]
	return slots.history != nil && slots.history.scope&scope != 0 ||
		slots.directory != nil && slots.directory.scope&scope != 0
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
	scope := q.scope()
	if i < 0 || read.superseded&scope != 0 {
		// A late directory fingerprint must not renew the Pair-wide watch.
		g.watchDigest = ""
		return false
	}
	// Only a successful head read may supersede earlier inspections. This
	// includes a plain read that intentionally returns to broad hints.
	for _, earlier := range h.pending[:i] {
		if earlier.pair == q.Pair {
			earlier.superseded |= scope
		}
	}
	slots := h.byPair[q.Pair]
	if scope&historyScope != 0 {
		slots.history = nil
	}
	if slots.directory != nil && scope&slots.directory.scope != 0 {
		slots.directory = nil
	}
	h.store(q.Pair, slots)
	if !q.Stream || g.watchDigest == "" || len(out.Requests) > 0 || out.NextRequestCursor != "" {
		return false
	}
	lease := &workspaceStreamLease{identity: q.agentSessionID, session: q.SessionID, scope: scope}
	switch q.Action {
	case "list":
		if out.DirectoryDigest == "" {
			return false
		}
		lease.limit, lease.sessionHash = q.Limit, out.DirectoryDigest
		lease.ambient = q.DirectoryMode == "ambient"
		if lease.ambient {
			lease.interval = ambientDirectoryInterval(out)
		}
		slots.directory = lease
	case "history":
		if out.Session == nil || out.Session.ID != q.SessionID || out.WorkspaceWatermark == nil {
			return false
		}
		lease.mark, lease.sessionHash = *out.WorkspaceWatermark, runtimeWatchHash(out.Session)
		slots.history = lease
	default:
		return false
	}
	e.Type, e.Nonce, e.Ciphertext = "workspace_stream", "", ""
	w := runtimeWatch{
		runtimeWatchID: runtimeWatchID{pair: e.PairID, capability: runtimeAgentWorkspace},
		binding:        accessBinding(g.Pair), generation: e.GrantGeneration, stopGeneration: e.StopGeneration,
		digest: g.watchDigest, expires: time.Unix(e.IssuedAt, 0).Add(runtimeWatchLease),
	}
	if _, exists := h.byPair[q.Pair]; !exists && len(h.byPair) >= runtimeWatchLimit {
		return false
	}
	lease.watch, lease.envelope = w, e
	h.byPair[q.Pair] = slots
	select {
	case h.wake <- struct{}{}:
	default:
	}
	return true
}

func ambientDirectoryInterval(page workspaceReceipt) time.Duration {
	if page.RunningCount != nil && *page.RunningCount > 0 || page.AttentionCount != nil && *page.AttentionCount > 0 {
		return 2 * time.Second
	}
	for _, row := range page.Sessions {
		if row.State == "working" || row.State == "waiting" || row.HasFollowups || row.Queued > 0 {
			return 2 * time.Second
		}
	}
	return 5 * time.Second
}

// Caller holds h.mu.
func (h *workspaceStreams) store(pair string, slots workspaceSubscriptions) {
	if slots == (workspaceSubscriptions{}) {
		delete(h.byPair, pair)
	} else {
		h.byPair[pair] = slots
	}
}

func (h *workspaceStreams) current(l *workspaceStreamLease, remove bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	slots := h.byPair[l.identity.Pair]
	slot := &slots.history
	if l.scope&directoryScope != 0 {
		slot = &slots.directory
	}
	if *slot != l {
		return false
	}
	if remove {
		*slot = nil
		h.store(l.identity.Pair, slots)
	}
	return true
}

func (h *workspaceStreams) poll(ctx context.Context, s Store, key string, r runtimeRecord, sessions func() workspaceFingerprints) {
	h.mu.Lock()
	// Always serve visible conversations and lists before ambient reads.
	var history, live, ambient []*workspaceStreamLease
	for _, pair := range h.byPair {
		if pair.history != nil {
			history = append(history, pair.history)
		}
		if l := pair.directory; l != nil {
			if l.ambient {
				ambient = append(ambient, l)
			} else {
				live = append(live, l)
			}
		}
	}
	h.mu.Unlock()
	leases := slices.Concat(history, live, ambient)
	now := time.Now()
	var scan workspaceDirectoryScan
	for _, l := range leases {
		if ctx.Err() != nil {
			return
		}
		if now.Before(l.watch.next) && now.Before(l.watch.expires) {
			continue
		}
		if _, ok := l.watch.authorizedRecord(s, key, r); !ok {
			h.current(l, true)
			continue
		}
		if l.ambient {
			l.watch.next = now.Add(l.interval)
		}
		current := sessions().history
		if l.scope&directoryScope != 0 {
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
	if l.scope&directoryScope != 0 {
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
	if l.scope&directoryScope != 0 {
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
	if valid && hash == l.sessionHash && (l.scope&directoryScope != 0 || *out.WorkspaceWatermark == l.mark) {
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
	if l.scope == historyScope {
		l.mark = *out.WorkspaceWatermark
	} else if l.ambient {
		l.interval = ambientDirectoryInterval(out)
		l.watch.next = time.Now().Add(l.interval)
	}
	return true
}
