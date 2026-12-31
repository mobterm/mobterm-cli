package cli

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Keep the original authorization generations with the intent and the sealed
// delivery. The Pair secrets and the original request stay out of both stores.
type workspaceNotice struct {
	External             string `json:"external_agent,omitempty"`
	Binding              string `json:"binding"`
	RuntimeID            string `json:"runtime_id"`
	RunEpoch             string `json:"run_epoch"`
	StopGeneration       int64  `json:"stop_generation"`
	CredentialGeneration int64  `json:"credential_generation"`
	GrantGeneration      int64  `json:"grant_generation"`
}

func workspaceNoticeFor(g runtimeBusinessGate) *workspaceNotice {
	e := g.Envelope
	return &workspaceNotice{Binding: accessBinding(g.Pair), RuntimeID: e.RuntimeID, RunEpoch: e.RunEpoch,
		StopGeneration: e.StopGeneration, CredentialGeneration: e.CredentialGeneration, GrantGeneration: e.GrantGeneration}
}

func (n *workspaceNotice) gate(p Pair) *runtimeBusinessGate {
	return &runtimeBusinessGate{Key: digest(strings.TrimSuffix(p.APIURL, "/")), Pair: p, Capability: runtimeAgentWorkspace,
		Envelope: runtimeBusinessEnvelope{RuntimeID: n.RuntimeID, RunEpoch: n.RunEpoch, StopGeneration: n.StopGeneration,
			CredentialGeneration: n.CredentialGeneration, GrantGeneration: n.GrantGeneration, InstallationID: p.InstallationID,
			PairID: p.PairID, Capability: runtimeAgentWorkspace, Operation: "send", Deadline: time.Now().Unix() + 30}}
}

// The same logical source can be reached through an external hook or a
// managed conversation. Match within this origin, installation and Pair.
// An ordinary hook may have no workspace entry at all.
func workspaceNoticeMuted(s Store, p Pair, source string, managed bool) (bool, error) {
	q := workspaceRequestFrame{agentSessionID: agentSessionID{Origin: strings.TrimSuffix(p.APIURL, "/"), Installation: p.InstallationID}}
	idx, err := readWorkspaceIndex(s, q)
	if err != nil {
		return false, err
	}
	for id, row := range idx.Rows {
		if !managed && !row.Session.Muted {
			continue
		}
		if row.Session.Source == "managed" && audienceSession(p, id) == source {
			return row.Session.Muted, nil
		}
		if !managed && row.Logical != "" && audienceSession(p, row.Logical) == source {
			return true, nil
		}
	}
	return managed, nil
}

func storeWorkspaceCompletion(ctx context.Context, s Store, intent RunIntent, nativeIdentity string) (RunIntent, error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return intent, err
	}
	defer unlock()
	db, err := loadRuns(s)
	if err != nil {
		return intent, err
	}
	if saved, ok := db.Intents[intent.Key]; ok {
		return saved, nil
	}
	now := time.Now().Unix()
	for key, i := range db.Intents {
		if i.expired(now) {
			delete(db.Intents, key)
		}
	}
	if len(db.Intents) >= 512 {
		return intent, errors.New("activity_pending_capacity")
	}
	// The next queued turn can replace the workspace revision before a
	// native hook or observer arrives. Claim the exact turn for this Pair in
	// the same commit as its reminder. A previous native claim wins too.
	if nativeIdentity != "" && !db.externalClaim(intent.PairID, nativeIdentity, externalManaged, 3600, now) {
		return intent, errNoticeSuppressed
	}
	intent.SyncNative = nativeIdentity
	intent.Payload.Source.RunOrder, err = db.nextSourceOrder()
	if err != nil {
		return intent, err
	}
	db.Intents[intent.Key] = intent
	return intent, saveRuns(s, db)
}

func (c RunCapabilities) completionInboxEnabled() bool {
	return c.Enabled && c.States && c.Inbox && c.UnboundCompletions && c.Policy.TurnCompleted &&
		c.NotificationsEnabled && c.ExpiresAt > time.Now().Unix()
}

// Device registration and enabling its first inbox are separate requests.
// Let the normal recovery worker bridge that gap. Never carry a completion
// across a user opt-out, an existing generation or a missing decoder upgrade.
func (c RunCapabilities) awaitingFirstInbox(occurredAt int64) bool {
	return c.CapabilityGeneration == 0 && !c.Enabled && !c.Inbox && !c.States &&
		c.NotificationsEnabled && c.Policy.TurnCompleted && occurredAt > time.Now().Unix()-firstInboxGraceSeconds
}

var errNoticeSuppressed = errors.New("notification_disabled")

// Only the immediate delivery can reuse the check made before sealing.
// A recovered outbox entry must negotiate again, even with zero prior POSTs.
type workspaceNoticeKey struct{ event string }
type workspaceNoticeCheck struct {
	checkedAt time.Time
	caps      RunCapabilities
}

func (n *workspaceNotice) authorize(ctx context.Context, s Store, api API, p Pair, event string) (workspaceNoticeCheck, error) {
	var current workspaceNoticeCheck
	g := n.gate(p)
	check := context.WithValue(ctx, runtimeBusinessContextKey{}, g)
	if n.External != "" && !externalEnabled(s, n.External) || accessBinding(p) != n.Binding || !workspaceAccessAllowed(check, s, p.PairID, p.InstallationID) {
		if err := ctx.Err(); err != nil {
			return current, err
		}
		return current, errNoticeSuppressed
	}
	if cached, ok := ctx.Value(workspaceNoticeKey{event}).(workspaceNoticeCheck); ok &&
		time.Since(cached.checkedAt) <= runtimeGrantWindow && cached.caps.completionInboxEnabled() {
		return cached, nil
	}
	refresh := func() error {
		if err := refreshRuntimeBusinessGrant(check, s, api); err != nil {
			if err.Error() == "runtime_cloud_grant_unavailable" || ctx.Err() != nil {
				return err
			}
			return errNoticeSuppressed
		}
		current.checkedAt = g.CloudChecked
		return nil
	}
	if err := refresh(); err != nil {
		return current, err
	}
	c, err := runCapabilities(ctx, s, api, p)
	if err != nil {
		return current, err
	}
	if !c.completionInboxEnabled() {
		current.caps = c
		return current, errNoticeSuppressed
	}
	if !g.cloudGrantFresh() {
		if err := refresh(); err != nil {
			return current, err
		}
	}
	if !workspaceAccessAllowed(check, s, p.PairID, p.InstallationID) {
		if err := ctx.Err(); err != nil {
			return current, err
		}
		return current, errNoticeSuppressed
	}
	current.caps = c
	return current, nil
}

// This path never converts a declined workspace completion into a snapshot
// or a legacy terminal alert. The same frozen event moves to the outbox.
func flushWorkspaceCompletion(ctx context.Context, s Store, api API, p Pair, intent RunIntent) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	discard := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return removeRunIntent(ctx, s, intent.Key, intent.Occurrence)
	}
	now := time.Now().Unix()
	if intent.expired(now) || intent.Payload.Source == nil || intent.Payload.InstallationID != p.InstallationID {
		return discard()
	}
	if intent.RetryAt > now {
		return nil
	}
	muted, err := workspaceNoticeMuted(s, p, intent.Payload.Source.Session, intent.Workspace.External == "")
	if err != nil {
		return err
	}
	if muted {
		return discard()
	}
	if intent.Envelope == nil {
		check, err := intent.Workspace.authorize(ctx, s, api, p, intent.Key)
		if err != nil {
			if errors.Is(err, errNoticeSuppressed) {
				if check.caps.awaitingFirstInbox(intent.Payload.OccurredAt) {
					return markFirstInboxPending(ctx, s, intent.Key, intent)
				}
				return discard()
			}
			var remote *APIError
			if errors.As(err, &remote) {
				if remote.Status >= 400 && remote.Status < 500 && remote.Status != 429 {
					return discard()
				}
				if remote.RetryAfter > 0 {
					if e := delayWorkspaceCompletion(ctx, s, intent, remote.RetryAfter); e != nil {
						return e
					}
				}
			}
			return err
		}
		intent, err = encodeRunIntent(ctx, s, intent.Key, intent, check.caps, p)
		if errors.Is(err, errNoticeSuppressed) {
			return nil
		}
		if err != nil {
			return err
		}
		ctx = context.WithValue(ctx, workspaceNoticeKey{intent.Key}, check)
	}
	return deliverRunReminder(ctx, s, api, intent.Key, intent)
}

func delayWorkspaceCompletion(ctx context.Context, s Store, intent RunIntent, delay time.Duration) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	db, err := loadRuns(s)
	if err != nil {
		return err
	}
	current, ok := db.Intents[intent.Key]
	if !ok || current.Occurrence != intent.Occurrence || current.Envelope != nil {
		return nil
	}
	current.RetryAt = max(current.RetryAt, time.Now().Add(delay+time.Second-time.Nanosecond).Unix())
	db.Intents[intent.Key] = current
	return saveRuns(s, db)
}

func checkNoticeDelivery(ctx context.Context, s Store, api API, p Pair, d delivery) error {
	if d.Workspace != nil {
		check, err := d.Workspace.authorize(ctx, s, api, p, d.EventID)
		if err != nil {
			return err
		}
		if check.caps.CapabilityGeneration != d.Envelope.CapabilityGeneration {
			return errNoticeSuppressed
		}
	}
	if d.VisibleSession != "" || d.Workspace != nil {
		muted, err := workspaceNoticeMuted(s, p, d.VisibleSession, d.Workspace != nil && d.Workspace.External == "")
		if err != nil {
			return err
		}
		if muted {
			return errNoticeSuppressed
		}
	}
	return nil
}
