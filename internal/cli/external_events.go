package cli

import (
	"context"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Observers have no terminal or interaction authority. Storage is inspected
// locally and never crosses the wire. Live is mandatory for a waiting hint.
type externalEvent struct {
	Agent, Session, Storage, Run, EventID, RequestID, State string
	At                                                      int64
	Live                                                    func(context.Context) bool
}

func (e externalEvent) waiting() bool {
	return e.State == "waiting_approval" || e.State == "waiting_input"
}

func (e externalEvent) logical() string {
	if !validConversationID(e.Agent, e.Session) {
		return ""
	}
	if e.Agent != "codex" && nativeStorageKey(e.Agent, e.Storage) == "" {
		return ""
	}
	return workspaceLogicalSession(workspaceSession{Agent: e.Agent, NativeID: e.Session, Storage: e.Storage})
}

// Compare native facts across processes. OpenCode's TUI run IDs are per
// instance, whereas the server event and pending request IDs are stable.
// Claude and Codex status snapshots have no individual prompt ID, so only
// use a short hook-precedence window for waits, never for two hook calls.
func (e externalEvent) identity(logical string) string {
	id := e.Run
	state := e.State
	if e.Agent == "opencode" {
		id = e.EventID
		if e.waiting() {
			id = e.RequestID
		}
	}
	if e.waiting() && e.Agent == "claude" {
		id, state = "dialog", "waiting"
	}
	if !validHostTurn(id) {
		return ""
	}
	return digest(strings.Join([]string{"external/v1", logical, state, id}, "\x00"))
}

type externalMark struct {
	Until    int64 `json:"until"`
	Observed bool  `json:"observed,omitempty"`
}

// Serialized with the hook's own durable intent. Never let a second
// observer replace its actionable source or re-alert after an ACK.
func (db *RunStore) externalClaim(pair, key string, observed bool, ttl, now int64) bool {
	if key == "" {
		return !observed
	}
	if db.External == nil {
		db.External = make(map[string]externalMark)
	}
	k := digest(pair + "\x00" + key)
	if m := db.External[k]; m.Until > now {
		if observed || m.Observed {
			return false
		}
	}
	if len(db.External) >= 4096 {
		for id, m := range db.External {
			if m.Until <= now {
				delete(db.External, id)
			}
		}
		if len(db.External) >= 4096 {
			return !observed
		}
	}
	db.External[k] = externalMark{Until: now + ttl, Observed: observed}
	return true
}

func (db *RunStore) admitHook(pair string, a Activity, now int64) bool {
	if a.Reminder != "turn_completed" && a.Reminder != "needs_input" || a.ChildWait != nil ||
		a.Agent != "codex" && a.Agent != "opencode" && a.Agent != "claude" {
		return true
	}
	e := externalEvent{Agent: a.Agent, State: a.State, Run: a.Run, EventID: a.serverEvent, RequestID: a.RequestID}
	ttl := int64(3600)
	if e.waiting() && e.Agent != "opencode" {
		ttl = 15
	}
	// A late actionable request must remain usable even after a generic
	// status hint. In particular, two prompts can share a Codex turn ID.
	return db.externalClaim(pair, e.identity(a.LogicalSession), false, ttl, now) ||
		e.waiting() && (a.Approval != nil || a.Interaction != nil)
}

func (srv *agentSessionService) externalRecipients(ctx context.Context) []runtimeBusinessGate {
	s, r := srv.store, srv.runtime
	if ctx.Err() != nil || !(&agentRecovery{store: s, runtime: r}).active() {
		return nil
	}
	record, err := readRuntimeRecord(s, digest(r.APIURL))
	if err != nil || record.Retirement != nil {
		return nil
	}
	var gates []runtimeBusinessGate
	for id, grant := range record.Grants {
		if !grant.Confirmed || !slices.Contains(grant.Capabilities, runtimeAgentWorkspace) {
			continue
		}
		q := workspaceRequestFrame{agentSessionID: agentSessionID{Pair: id, Origin: r.APIURL, Installation: r.Installation}}
		check, err := srv.localWorkspaceGate(ctx, q, "send")
		if err == nil && srv.workspaceAllowed(check, q) {
			gates = append(gates, *check.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate))
		}
	}
	return gates
}

type queuedExternal struct {
	event   externalEvent
	logical string
	gates   []runtimeBusinessGate
	due     time.Time
}

func externalEnabled(s Store, agent string) bool {
	disabled, err := integrationOptedOut(s, agent)
	if err != nil || disabled {
		return false
	}
	// Do not bypass an explicit local policy by switching to a native feed.
	switch agent {
	case "claude":
		file, err := configPath(agent)
		return err == nil && checkNativeSettings(context.Background(), agent, file) == nil
	case "codex":
		file, err := configPath(agent)
		if err != nil {
			return false
		}
		data, _, err := readHookFile(file)
		if err != nil {
			return false
		}
		enabled, err := codexNativeEnablement(data)
		return err == nil && enabled
	case "opencode":
		owned, err := reconcileCandidate(s, agent, "adapter")
		return err == nil && (!owned || nativeHooksInstalled(s, agent))
	}
	return false
}

// A fresh enrollment starts a fresh watch. No access to agents for an
// unpaired installation, a stopped service or a revoked workspace.
func (srv *agentSessionService) watchExternal(ctx context.Context, wake chan<- struct{}) {
	api, closeIdle := newOwnedAPI()
	defer closeIdle()
	var wg sync.WaitGroup
	type watcher struct {
		name string
		run  func(context.Context, Store, func(externalEvent))
	}
	watchers := []watcher{{"codex", observeCodex}, {"claude", observeClaude}, {"opencode", observeOpenCode}}
	active := map[string]context.CancelFunc{}
	defer func() {
		for _, cancel := range active {
			cancel()
		}
		wg.Wait()
	}()
	events := make(chan externalEvent, 128)
	queue := make(map[string]queuedExternal)
	refresh := func() {
		enabled := len(srv.externalRecipients(ctx)) > 0
		for _, w := range watchers {
			cancel := active[w.name]
			if !enabled || !externalEnabled(srv.store, w.name) {
				if cancel != nil {
					cancel()
					delete(active, w.name)
				}
				for k, q := range queue {
					if q.event.Agent == w.name {
						delete(queue, k)
					}
				}
			} else if cancel == nil {
				run, cancel := context.WithCancel(ctx)
				active[w.name] = cancel
				wg.Go(func() {
					w.run(run, srv.store, func(e externalEvent) {
						select {
						case events <- e:
						case <-run.Done():
						}
					})
				})
			}
		}
	}
	refresh()
	policy := time.NewTicker(5 * time.Second)
	defer policy.Stop()
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	workers := make(chan struct{}, 4)
	for {
		select {
		case <-ctx.Done():
			return
		case <-policy.C:
			refresh()
		case e := <-events:
			if active[e.Agent] == nil {
				continue
			}
			logical := e.logical()
			if logical == "" {
				continue
			}
			for k, q := range queue {
				if q.logical == logical && q.event.waiting() && (terminalRun(e.State) ||
					e.State == "running" && (e.RequestID == "" || e.RequestID == q.event.RequestID)) {
					delete(queue, k)
				}
			}
			if e.State != "turn_completed" && !(e.waiting() && e.Live != nil) {
				continue
			}
			key := e.identity(logical)
			if key == "" {
				continue
			}
			if prior, ok := queue[key]; ok {
				// A replay on a replacement SSE stream needs the new live
				// check but cannot change the original audience or expiry.
				if e.waiting() && prior.event.Run == e.Run && prior.event.RequestID == e.RequestID {
					prior.event.Live = e.Live
					queue[key] = prior
				}
				continue
			}
			if len(queue) >= 256 {
				continue
			}
			// Prefer a full hook with a body, terminal or approval to an
			// observation-only link. Claude's idle_prompt is delayed upstream.
			delay := 2 * time.Second
			if e.waiting() {
				delay = 4 * time.Second
			}
			if e.Agent == "claude" {
				if e.waiting() {
					delay = 8 * time.Second
				} else if e.EventID == "hook-cycle" {
					delay = 70 * time.Second
				}
			}
			gates := srv.externalRecipients(ctx)
			if len(gates) > 0 {
				queue[key] = queuedExternal{e, logical, gates, time.Now().Add(delay)}
			}
		case now := <-tick.C:
			for key, q := range queue {
				if now.Before(q.due) {
					continue
				}
				select {
				case workers <- struct{}{}:
					delete(queue, key)
					wg.Go(func() {
						defer func() { <-workers }()
						for _, g := range q.gates {
							if ctx.Err() != nil {
								return
							}
							srv.sendExternal(ctx, api, g, q.event, q.logical, wake)
						}
					})
				default:
				}
			}
		}
	}
}

// Only the original workspace grant may receive observations. A native
// wait is an expiring hint, never an approval, a queued action or a retry.
func (srv *agentSessionService) sendExternal(ctx context.Context, api API, g runtimeBusinessGate, e externalEvent, logical string, wake chan<- struct{}) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	p, s := g.Pair, srv.store
	g.Envelope.Deadline = time.Now().Unix() + 12
	check := context.WithValue(ctx, runtimeBusinessContextKey{}, &g)
	allowed := func() bool {
		return externalEnabled(s, e.Agent) && logical != "" && logical == e.logical() &&
			workspaceAccessAllowed(check, s, p.PairID, p.InstallationID)
	}
	if !allowed() {
		return
	}
	source := audienceSession(p, logical)
	now := time.Now().Unix()
	if e.At == 0 {
		e.At = now
	}
	if e.At > now+5 || e.At <= now-3600 {
		return
	}
	key := e.identity(logical)
	if key == "" {
		return
	}
	stream := randomID()
	event := digest(strings.Join([]string{"external/v1", p.PairID, source, key, e.RequestID}, "\x00"))
	body := RunPayload{V: 2, InstallationID: p.InstallationID, Agent: e.Agent, SessionID: source,
		RunID: newRuntimeUUID(), StreamID: stream, Revision: 1, State: e.State, Tools: []RunTool{}, OccurredAt: e.At,
		Source: &noticeSource{Session: source}}
	if e.State == "turn_completed" {
		notice := workspaceNoticeFor(g)
		notice.External = e.Agent
		intent := RunIntent{Workspace: notice, PairID: p.PairID, Key: event, Occurrence: key, Kind: e.State, Payload: body, ExpiresAt: e.At + 3600}
		if srv.claimExternal(check, p, e, logical, &intent, body.Source) {
			select {
			case wake <- struct{}{}:
			default:
			}
		}
		return
	}
	if !e.waiting() || e.Live == nil || now >= e.At+180 || !e.Live(ctx) {
		return
	}
	caps, err := runCapabilities(ctx, s, api, p)
	if err != nil || !caps.Enabled || !caps.NotificationsEnabled || !caps.Inbox || !caps.States || !caps.WorkspaceRequests || !caps.Policy.NeedsInput {
		return
	}
	secret, err := decode64(p.EncryptionKey, 32)
	if err != nil || refreshRuntimeBusinessGrant(check, s, api) != nil || !e.Live(ctx) {
		return
	}
	if !g.cloudGrantFresh() && refreshRuntimeBusinessGrant(check, s, api) != nil {
		return
	}
	// Equal Pair-scoped digests encode an untargeted workspace link.
	// No native IDs, prompt text, request authority or terminal locator.
	body.WorkspaceRequest = source
	if !g.cloudGrantFresh() || time.Now().Unix() >= min(caps.ExpiresAt, e.At+180) || !srv.claimExternal(check, p, e, logical, nil, body.Source) {
		return
	}
	envelope, err := sealRun(secret, Envelope{V: 2, PairID: p.PairID, EventID: event, Kind: "needs_input", StreamID: stream,
		Revision: 1, CapabilityGeneration: caps.CapabilityGeneration, ExpiresAt: e.At + 180}, body, nil)
	if err != nil || time.Now().Unix() >= min(caps.ExpiresAt, envelope.ExpiresAt) {
		return
	}
	if !g.cloudGrantFresh() || !allowed() {
		return
	}
	_, _ = api.pairQuery(ctx, s, p, "POST", "/v2/pairs/"+p.PairID+"/events", envelope)
}

func (srv *agentSessionService) claimExternal(ctx context.Context, p Pair, e externalEvent, logical string, intent *RunIntent, source *noticeSource) bool {
	s := srv.store
	unlock, err := s.lockData(ctx, os.O_RDWR, syscall.LOCK_EX)
	if err != nil {
		return false
	}
	defer unlock()
	if !externalEnabled(s, e.Agent) || !workspaceAccessAllowed(ctx, s, p.PairID, p.InstallationID) || logical == "" || e.logical() != logical {
		return false
	}
	// Claude's delayed idle fallback must not eclipse a newer prompt.
	if e.Agent == "claude" && e.EventID == "hook-cycle" {
		key, err := claudeCycleKey(e.Session, e.Storage)
		cycles := map[string]claudeCycle{}
		if err != nil || s.readJSON("claude-cycles.json", &cycles) != nil ||
			cycles[key].Cycle != e.Run || cycles[key].StopID == "" {
			return false
		}
	}
	idx, err := readWorkspaceIndex(s, workspaceRequestFrame{agentSessionID: agentSessionID{Origin: srv.runtime.APIURL, Installation: p.InstallationID}})
	if err != nil {
		return false
	}
	for _, row := range idx.Rows {
		if row.Session.Agent != e.Agent || (row.Logical != logical && row.NativeID != e.Session) {
			continue
		}
		// A workspace resume may have just promoted a TUI-origin Codex
		// thread to a managed session. Match the exact completed turn.
		managedTurn := row.Session.Source == "managed" && e.Agent == "codex" &&
			row.Session.Revision == codexTurnRevision(row.Binding, e.Run, "completed")
		if row.Session.Muted || managedTurn || row.Active != "" && (row.Session.Source == "managed" || row.Resume || e.waiting()) {
			return false
		}
	}
	db, err := loadRuns(s)
	if err != nil {
		return false
	}
	now := time.Now().Unix()
	ttl := int64(3600)
	if e.waiting() && e.Agent != "opencode" {
		ttl = 15
	}
	if !db.externalClaim(p.PairID, e.identity(logical), true, ttl, now) {
		return false
	}
	if db.LastSourceOrder < 0 || db.LastSourceOrder >= 1<<53-1 {
		return false
	}
	db.LastSourceOrder++
	source.RunOrder = db.LastSourceOrder
	if e.waiting() {
		// Keep subsequent hook revisions newer than this revision-1 hint.
		// Only the most recent open root can advance, never an older run.
		var latest string
		for id, r := range db.Runs {
			if r.LogicalSession == logical && r.ChildWait == nil && r.SourceOrder > db.Runs[latest].SourceOrder {
				latest = id
			}
		}
		if r, ok := db.Runs[latest]; ok && !terminalRun(r.State) && (e.Agent != "codex" || r.Run == e.Run) {
			r.SourceOrder = source.RunOrder
			db.Runs[latest] = r
		}
	}
	if intent != nil {
		for k, i := range db.Intents {
			if i.ExpiresAt <= now {
				delete(db.Intents, k)
			}
		}
		if len(db.Intents) >= 512 {
			return false
		}
		db.Intents[intent.Key] = *intent
	}
	return saveRuns(s, db) == nil
}
