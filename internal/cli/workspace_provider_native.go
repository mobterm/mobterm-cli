package cli

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"time"
)

// A workspace Pair can use the same renewable adapter as ordinary replies.
// No notification or terminal locator is needed. Capture the grant effective
// at registration. Re-issuing a Pair or stopping the runtime retires the grant.
func workspaceReplyProof(s Store, p Pair, agent string) (runtimeRecord, string) {
	r, err := readRuntimeRecord(s, digest(strings.TrimSuffix(p.APIURL, "/")))
	grant := r.Grants[p.PairID]
	if err != nil || os.Geteuid() == 0 || p.Status != "active" || r.ManualStop || r.Retirement != nil ||
		r.Installation != p.InstallationID || r.APIURL != strings.TrimSuffix(p.APIURL, "/") ||
		!grant.Confirmed || grant.KeyDigest != digest(p.EncryptionKey) || !slices.Contains(grant.Capabilities, runtimeAgentWorkspace) ||
		checkUninstallFence(s) != nil {
		return runtimeRecord{}, ""
	}
	access, err := readAccess(s)
	row, migrated := access[p.PairID]
	if err != nil || migrated && !row.grants(p, p.PairID, p.InstallationID) {
		return runtimeRecord{}, ""
	}
	legacy, err := localReplyActivations(s, p.PairID)
	a := legacy[p.PairID][agent]
	if err != nil || a.Revision > 0 && a.Token == "" {
		return runtimeRecord{}, ""
	}
	return r, runtimeWatchHash([]any{runtimeAgentWorkspace, accessBinding(p), r.ID, r.Generation, grant.Generation, agent, a})
}

func workspaceReplyAuthorized(s Store, r replyRecord, p Pair) (runtimeRecord, bool) {
	if r.WorkspaceClaim == "" || r.WorkspacePairs[p.PairID] != r.WorkspaceClaim || !r.Renewable ||
		r.NativeStorage == "" || r.Locator.InstallationID != p.InstallationID || !nativeCompletionAgent(r.Agent) ||
		r.Frame == nil || r.Frame.V != 3 || r.Frame.Action != "send" || r.Frame.Pair != p.PairID ||
		r.Frame.Installation != p.InstallationID || r.Frame.Origin != strings.TrimSuffix(p.APIURL, "/") {
		return runtimeRecord{}, false
	}
	record, proof := workspaceReplyProof(s, p, r.Agent)
	return record, proof == r.WorkspaceClaim && record.Grants[p.PairID].Generation == r.Frame.PolicyGeneration
}

func nativeReplyGrantReason(s Store, r replyRecord, p Pair, c InteractionCapabilities) string {
	if r.WorkspaceClaim == "" {
		return replyGrantReason(s, r, p, c)
	}
	if _, ok := workspaceReplyAuthorized(s, r, p); !ok || !c.Enabled || c.PairID != p.PairID || c.InstallationID != p.InstallationID || c.PolicyGeneration != r.Frame.PolicyGeneration {
		return "authorization_changed"
	}
	return ""
}

// Both handoff to the adapter and its last check before native I/O contact
// the runtime authority. The old notification capability stays independent.
func nativeReplyGrant(ctx context.Context, s Store, api API, r replyRecord, p Pair) (InteractionCapabilities, error) {
	if r.WorkspaceClaim == "" {
		return interactionCapabilities(ctx, s, api, p)
	}
	var c InteractionCapabilities
	record, ok := workspaceReplyAuthorized(s, r, p)
	if !ok {
		return c, errors.New("authorization_changed")
	}
	until := time.Now().Add(runtimeGrantWindow)
	check, cancel := context.WithDeadline(ctx, until)
	defer cancel()
	g, err := readRuntimeCloudGrant(check, api, record, p.PairID, "agent-workspace")
	if err != nil || g.GrantGeneration != r.Frame.PolicyGeneration || !slices.Contains(g.Capabilities, runtimeAgentWorkspace) || check.Err() != nil {
		return c, errors.New("runtime_cloud_grant_unconfirmed")
	}
	return InteractionCapabilities{PairID: p.PairID, InstallationID: p.InstallationID, Enabled: true, PolicyGeneration: g.GrantGeneration, ExpiresAt: until.Unix()}, nil
}

func workspaceNativeOwner(session workspaceSession) (string, string) {
	base, err := logicalSession(session.Agent, session.NativeID)
	if err != nil {
		return "", ""
	}
	storage := nativeStorageKey(session.Agent, session.Storage)
	if storage == "" {
		return "", ""
	}
	return storage, sessionWithStorage(base, storage)
}

func hasWorkspaceOwner(s Store, session workspaceSession) bool {
	storage, logical := workspaceNativeOwner(session)
	hosts, err := loadNativeHosts(s)
	if err != nil || storage == "" || len(hosts) > 256 {
		return true
	}
	for _, h := range hosts {
		if h.Storage == storage && h.Logical == logical && h.Agent == session.Agent {
			if b, e := processIdentity(h.PID); e == nil && b == h.Birth {
				return true
			}
		}
	}
	return false
}

// Look up a private waiter by the physical storage, current process and
// native input cursor. A late completion or a different terminal cannot win.
func workspaceNativeTarget(s Store, db RunStore, installation string, session workspaceSession) (replyRecord, bool) {
	storage, logical := workspaceNativeOwner(session)
	scope := replyScope(installation, logical)
	head := db.ReplyHeads[scope]
	if storage == "" || head.Cursor == "" || head.Request != "" || db.retiredReplyScope(scope) {
		return replyRecord{}, false
	}
	h, err := currentNativeHost(s, storage, func(h nativeHost) bool { return h.Agent == session.Agent && h.Logical == logical })
	if err != nil {
		return replyRecord{}, false
	}
	instance := head.Instance
	if session.Agent == "claude" {
		instance = session.NativeID
	}
	id := replySourceID(scope, head.Run, instance, head.Cursor, h.Birth)
	r, err := readReply(s, id)
	return r, err == nil && r.Renewable && r.Agent == session.Agent && r.Session == session.NativeID &&
		r.ParentPID == h.PID && r.ParentBirth == h.Birth && r.LogicalSession == logical && r.NativeStorage == storage && r.Frame == nil &&
		r.Cursor == head.Cursor && len(r.WorkspacePairs) > 0 && nativeRuntimeVersionError(r.Agent, r.RuntimeVersion, r.ServerVersion) == nil
}

func markWorkspaceOwners(s Store, rows []workspaceSession) {
	hosts, err := loadNativeHosts(s)
	if err != nil || len(hosts) > 256 {
		for i := range rows {
			rows[i].Actions = nil
		}
		return
	}
	if len(hosts) == 0 || len(rows) == 0 {
		return
	}
	installation, _ := s.existingInstallation()
	db, _ := loadRuns(s)
	for i := range rows {
		row := &rows[i]
		storage, logical := workspaceNativeOwner(*row)
		for _, h := range hosts {
			if h.Storage != storage || h.Logical != logical || h.Agent != row.Agent {
				continue
			}
			if birth, err := processIdentity(h.PID); err != nil || birth != h.Birth {
				continue
			}
			row.State, row.Actions = "working", nil
			if head := db.ReplyHeads[replyScope(installation, logical)]; head.Request != "" {
				pairs, _ := s.pairs()
				for _, p := range pairs {
					if currentWorkspacePrompt(s, p, *row, head) != nil {
						row.State, row.Actions = "waiting", []string{"respond"}
						break
					}
				}
			} else if _, ok := workspaceNativeTarget(s, db, installation, *row); ok {
				row.State, row.Actions, row.TextOnly = "idle", []string{"reply"}, true
			}
			break
		}
	}
}

func replyWorkspaceNative(ctx context.Context, s Store, session workspaceSession, q workspaceRequestFrame) (workspaceProviderResult, error) {
	out := workspaceProviderResult{Session: session}
	if len(q.Attachments) != 0 || q.Model != "" || len(q.Text) > replyTextLimit || strings.TrimSpace(q.Text) == "" {
		return out, errProviderAction
	}
	api, ok := ctx.Value(workspaceAPIKey{}).(API)
	g, hasGate := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok || !hasGate || g.Capability != runtimeAgentWorkspace || g.Pair.PairID != q.Pair || g.Pair.InstallationID != q.Installation {
		return out, errProviderUnavailable
	}
	p := g.Pair
	db, err := loadRuns(s)
	if err != nil {
		return out, errProviderTarget
	}
	r, ok := workspaceNativeTarget(s, db, q.Installation, session)
	_, proof := workspaceReplyProof(s, p, session.Agent)
	if !ok || proof == "" || r.WorkspacePairs[p.PairID] != proof || checkWorkspaceHistory(ctx, session) != nil {
		return out, errProviderChanged
	}
	if _, err = wakeReply(ctx, s, r, g.Envelope.Deadline); err != nil {
		return out, errProviderChanged
	}
	if checkWorkspaceHistory(ctx, session) != nil {
		return out, errProviderChanged
	}
	if !g.cloudGrantFresh() && refreshRuntimeBusinessGrant(ctx, s, api) != nil {
		return out, errProviderTarget
	}
	if err = recordWorkspaceReply(ctx, s, p, r, q, proof); err != nil {
		return out, err
	}

	// Only the original native adapter can attest acceptance. Never infer
	// submission from a local write or replay a decision on a timeout.
	wait, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	tick := time.NewTicker(120 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-wait.Done():
			return out, errProviderUnknown
		case <-tick.C:
			current, e := readReply(s, r.SourceID)
			if e != nil || current.Frame == nil || current.Frame.DecisionID != q.Operation || current.WorkspaceClaim != proof {
				return out, errProviderUnknown
			}
			switch current.State {
			case "decision_recorded", "dispatching":
				continue
			case "native_accepted", "native_consumed":
				out.State, out.Session.State, out.Session.Actions = "accepted", "working", nil
				return out, nil
			case "not_dispatched", "native_rejected":
				return out, errors.New("native_rejected")
			default:
				return out, errProviderUnknown
			}
		}
	}
}

func recordWorkspaceReply(ctx context.Context, s Store, p Pair, expected replyRecord, q workspaceRequestFrame, proof string) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return errProviderUnavailable
	}
	defer unlock()
	r, err := readReply(s, expected.SourceID)
	if err != nil || !r.Renewable || r.Frame != nil || r.State != "pending" || r.OwnerToken != expected.OwnerToken || r.LogicalSession != expected.LogicalSession ||
		r.NativeStorage != expected.NativeStorage || r.Cursor != expected.Cursor || replyOpportunityReason(s, r, true) != "" ||
		unusedReplyDecision(s, q.Operation, r.SourceID) != nil {
		return errProviderChanged
	}
	record, current := workspaceReplyProof(s, p, r.Agent)
	if current == "" || current != proof || r.WorkspacePairs[p.PairID] != proof || runtimeBusinessClaim(ctx, s) != nil {
		return errProviderTarget
	}
	r.Frame = &replyFrame{bodyIdentity: bodyIdentity{V: 3, Origin: q.Origin, Installation: q.Installation, Pair: q.Pair},
		Agent: r.Agent, SourceID: r.SourceID, Cursor: r.Cursor, Action: "send", ResponseDigest: digest(q.Text), DecisionID: q.Operation, Text: q.Text,
		PolicyGeneration: record.Grants[p.PairID].Generation, Expires: min(r.Expires, time.Now().Unix()+20)}
	r.WorkspaceClaim, r.State = proof, "decision_recorded"
	if err = saveReply(s, r); err != nil {
		return errProviderUnknown
	}
	return nil
}
