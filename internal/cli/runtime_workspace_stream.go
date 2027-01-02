package cli

import (
	"cmp"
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
	if q.DirectoryMode != "" || q.DirectoryWindow != 0 {
		return directoryScope
	}
	return historyScope | directoryScope
}

// The connector records arrival order before workers can race on admission
// or grant checks. The Pair hint has no effect until the request is verified.
type workspaceInspection struct {
	pair       string
	superseded workspaceScope
	lease      *workspaceStreamLease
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
	window               int
	starting             bool // guarded by workspaceStreams.mu until the initial receipt is written
	order                uint64
	important            string
	nextHint             time.Time
	throttled            bool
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
	order  uint64
	urgent bool
	clock  func() time.Time
}

func newWorkspaceStreams(write func(context.Context, []byte) error, metrics *runtimeTraffic) *workspaceStreams {
	return &workspaceStreams{write: write, metrics: metrics, wake: make(chan struct{}, 1), byPair: make(map[string]workspaceSubscriptions), clock: time.Now}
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
func (h *workspaceStreams) begin(ctx context.Context, pair string) (context.Context, func(bool)) {
	read := &workspaceInspection{pair: pair}
	h.mu.Lock()
	h.pending = append(h.pending, read)
	h.mu.Unlock()
	return context.WithValue(ctx, workspaceInspectionKey{}, read), func(delivered bool) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.pending = slices.DeleteFunc(h.pending, func(r *workspaceInspection) bool { return r == read })
		if l := read.lease; l != nil {
			if !delivered {
				h.currentLocked(l, true)
				return
			}
			l.starting = false
			select {
			case h.wake <- struct{}{}:
			default:
			}
		}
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
		if q.DirectoryWindow != 0 {
			if out.DirectoryWindow == nil || out.Next != "" && *out.DirectoryWindow < q.DirectoryWindow {
				// A byte-limited or reset page cannot replace a larger range the
				// phone is rebuilding from continuation reads.
				return false
			}
			lease.window = q.DirectoryWindow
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
	w.history = g.watchHistory
	lease.watch, lease.envelope = w, e
	lease.important = workspaceMilestone(out)
	lease.starting, read.lease = true, lease
	h.byPair[q.Pair] = slots
	return true
}

func ambientDirectoryInterval(page workspaceReceipt) time.Duration {
	if page.windowBusy || page.RunningCount != nil && *page.RunningCount > 0 || page.AttentionCount != nil && *page.AttentionCount > 0 {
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
	return h.currentLocked(l, remove)
}

func (h *workspaceStreams) currentLocked(l *workspaceStreamLease, remove bool) bool {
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

func (h *workspaceStreams) poll(ctx context.Context, s Store, key string, r runtimeRecord, sessions func() workspaceFingerprints) map[runtimeChange]runtimeWatch {
	changes := map[runtimeChange]runtimeWatch{}
	urgent := h.urgent
	h.urgent = false
	h.mu.Lock()
	// First samples prefer visible conversations, then visible lists.
	var history, live, ambient []*workspaceStreamLease
	for _, pair := range h.byPair {
		if pair.history != nil && !pair.history.starting {
			history = append(history, pair.history)
		}
		if l := pair.directory; l != nil && !l.starting {
			if l.ambient {
				ambient = append(ambient, l)
			} else {
				live = append(live, l)
			}
		}
	}
	h.mu.Unlock()
	leases := slices.Concat(history, live, ambient)
	// If the next burst does not fit, rotate the oldest delivery first
	// across all Pairs and both slots. Otherwise sample history first so
	// a directory refresh cannot advance its revision between samples.
	allowance := h.allowance(h.clock())
	if allowance-h.count < len(leases) {
		slices.SortStableFunc(leases, func(a, b *workspaceStreamLease) int { return cmp.Compare(a.order, b.order) })
	}
	now := time.Now()
	var scan workspaceDirectoryScan
	for _, l := range leases {
		if ctx.Err() != nil {
			return changes
		}
		if !urgent && now.Before(l.watch.next) && now.Before(l.watch.expires) {
			continue
		}
		if _, ok := l.watch.authorizedRecord(s, key, r); !ok {
			h.current(l, true)
			continue
		}
		if l.ambient {
			l.watch.next = now.Add(l.interval)
		}
		sample := sessions()
		current := sample.history
		if l.scope&directoryScope != 0 {
			current = sample.directory
		} else if sample.historyHint(l.watch.history.target) == l.watch.history {
			// Skip loading and fingerprinting the full history for an
			// unrelated managed turn or native transcript update.
			continue
		}
		if current == "" {
			continue
		}
		if current == l.watch.digest {
			// A first history read can establish a specific file watch
			// after the initial broad directory fingerprint was sampled.
			l.watch.history = sample.historyHint(l.watch.history.target)
			continue
		}
		// No unbounded queues. Collapse changes to the latest projection.
		l.throttled = !h.available(h.clock(), true)
		if !l.throttled && !h.push(ctx, s, key, r, l, &scan, sample.structure != l.watch.history.directory) {
			h.current(l, true)
			continue
		}
		if l.throttled {
			// Hints use the independent, coalescing change channel. Do not
			// move the watermark or digest until the next successful write.
			if !now.Before(l.nextHint) && h.current(l, false) {
				changes[runtimeChange{1, "changed", "sessions", l.watch.pair, l.watch.generation}] = l.watch
				l.nextHint = now.Add(5 * time.Second)
			}
			continue
		}
		l.watch.history = sample.historyHint(l.watch.history.target)
		l.watch.digest = current
	}
	return changes
}

// Keep twelve slots for the first text, state changes, questions and refresh
// instructions. Spread ordinary output over the UTC minute with a small burst.
func (h *workspaceStreams) allowance(now time.Time) int {
	if minute := now.Unix() / 60; h.minute != minute {
		h.minute, h.count = minute, 0
	}
	const regular = workspaceFramesPerMinute - 12
	return min(regular, 6+int(now.UnixMilli()%60000)*regular/60000)
}

func (h *workspaceStreams) available(now time.Time, important bool) bool {
	allowance := h.allowance(now)
	return h.count < workspaceFramesPerMinute && (important || h.count < allowance)
}

func workspaceMilestone(out workspaceReceipt) string {
	if w := out.Session; w != nil {
		return runtimeWatchHash([]any{w.State, w.HasFollowups, w.LastMessageRole})
	}
	return runtimeWatchHash([]any{out.RunningCount, out.AttentionCount})
}

type workspaceDirectoryScan struct {
	attempted, ready bool
	index            workspaceIndex
}

// Share one installation snapshot within a tick. Project public rows and
// notification identities afresh for each authorized Pair. A new in-memory
// preview or display clock alone needs no additional provider discovery.
func (scan *workspaceDirectoryScan) page(ctx context.Context, srv *agentSessionService, q workspaceRequestFrame, p Pair, refresh bool) workspaceReceipt {
	if refresh && !scan.attempted {
		scan.attempted = true
		scan.ready = srv.refreshWorkspace(ctx, q) == nil
		scan.index = workspaceIndex{}
	}
	if refresh && !scan.ready {
		return workspaceReceipt{}
	}
	if scan.index.Rows == nil || scan.index.Origin != q.Origin || scan.index.Installation != q.Installation {
		idx, err := srv.loadWorkspace(q)
		if err != nil {
			return workspaceReceipt{}
		}
		scan.index = idx
	}
	return srv.workspaceSessionPage(ctx, scan.index, p, q)
}

func (h *workspaceStreams) push(ctx context.Context, s Store, key string, r runtimeRecord, l *workspaceStreamLease, scan *workspaceDirectoryScan, refresh bool) bool {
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
		q = workspaceRequestFrame{agentSessionID: l.identity, Action: "list", Limit: l.limit, DirectoryWindow: l.window}
		if l.window != 0 {
			q.AfterDigest = l.sessionHash
		}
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
		out = scan.page(sample, srv, q, p, refresh)
		hash = out.DirectoryDigest
		valid = sample.Err() == nil && out.State == "completed" && hash != "" &&
			(l.window == 0 || out.DirectoryBase == l.sessionHash)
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
	milestone := workspaceMilestone(out)
	if !h.available(h.clock(), !valid || l.frames+1 == workspaceStreamFrames || milestone != l.important) {
		l.throttled = true
		return true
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
	if err := h.write(ctx, b); err != nil {
		if err == context.DeadlineExceeded {
			// No frame started in the time left to this sample. Keep
			// the same lease, digest and cursor for the next poll.
			l.throttled = true
			return true
		}
		return false
	}
	h.count++
	h.metrics.streamFrames.Add(1)
	if !body.OK {
		return false
	}
	l.frames++
	h.order++
	l.order, l.important = h.order, milestone
	l.sessionHash = hash
	if l.scope == historyScope {
		l.mark = *out.WorkspaceWatermark
	} else if l.ambient {
		l.interval = ambientDirectoryInterval(out)
		l.watch.next = time.Now().Add(l.interval)
	}
	return true
}
