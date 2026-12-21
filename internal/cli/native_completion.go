package cli

import (
	"context"
	"errors"
	"os"
	"time"
)

// Native hosts can own a reply without a navigation destination. The private
// installation-only value is never a valid wire locator. No malformed known
// multiplexer context may be reinterpreted as a plain shell.
func nativeCompletionAgent(agent string) bool {
	return agent == "claude" || agent == "opencode" || agent == "pi"
}

func installationOnly(l Locator) bool {
	return opaqueID.MatchString(l.InstallationID) && l == (Locator{InstallationID: l.InstallationID})
}

func plainShellContext() bool {
	return os.Getenv("TMUX") == "" && os.Getenv("TMUX_PANE") == "" &&
		os.Getenv("HERDR_PANE_ID") == "" && os.Getenv("HERDR_SOCKET_PATH") == "" && os.Getenv("HERDR_SESSION") == ""
}

func captureNativeContext(ctx context.Context, id, agent string) (Locator, error) {
	if !nativeCompletionAgent(agent) || !plainShellContext() {
		return captureTarget(ctx, id)
	}
	if !nativeForeground(ctx, replyParent(agent)) {
		return Locator{}, errors.New("native_session_unavailable")
	}
	return Locator{InstallationID: id}, nil
}

// Unbound activity advances the local input cursor, but only a completion
// can produce a remote event. In particular a permission or tool callback
// cannot acquire a locator or be converted into an ordinary reply.
func observeNativeSession(ctx context.Context, s Store, api API, l Locator, a Activity, input activityInput) error {
	if a.retainedOnly || input.AgentID != "" {
		return nil
	}
	if a.Reminder == "turn_completed" {
		if a.storageID == "" || a.Agent == "claude" && input.NotificationType != "idle_prompt" ||
			a.Agent == "pi" && input.Event != "agent_settled" || a.Agent == "opencode" && input.Event != "session.execution.succeeded" {
			return errors.New("native_session_unavailable")
		}
		return publishActivity(ctx, s, api, l, a)
	}
	if a.State != "starting" && input.Event != "agent_start" && input.Event != "session.execution.started" {
		return nil
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	db, err := loadRuns(s)
	if err != nil {
		return err
	}
	scope := replyScope(l.InstallationID, a.LogicalSession)
	if !advanceReplyHead(&db, a, scope, time.Now().Unix()) {
		return nil
	}
	if a.legacySession != "" {
		head := db.ReplyHeads[scope]
		head.LegacyScope = replyScope(l.InstallationID, a.legacySession)
		db.ReplyHeads[scope] = head
	}
	return saveRuns(s, db)
}

func claudeBodyTarget(l Locator, storage string) string {
	if installationOnly(l) {
		birth, err := processIdentity(replyParent("claude"))
		if err != nil || storage == "" {
			return ""
		}
		return nativeTargetIdentity(birth+"\x00"+storage, l)
	}
	if l.OccupantID == "" || l.validate() != nil {
		return ""
	}
	return nativeTargetIdentity("", l)
}
