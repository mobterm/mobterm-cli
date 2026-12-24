package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Stored only on the paired host. This is provenance for a notification, not
// authorization to reconnect, enqueue input, or select a terminal.
type codexRuntimeSource struct {
	Embedded     bool   `json:"embedded,omitempty"`
	Transcript   string `json:"transcript_path,omitempty"`
	Installation string `json:"installation_id"`
	Home         string `json:"home"`
	Socket       string `json:"socket"`
	UID          int    `json:"uid"`
	PeerPID      int    `json:"peer_pid"`
	PeerBirth    string `json:"peer_birth"`
}

func publishUnboundCodexCompletion(ctx context.Context, s Store, api API, installation string, activity Activity, targetErr error) error {
	if activity.Reminder != "turn_completed" || !codexRolloutUUID.MatchString(activity.Session) || !codexRolloutUUID.MatchString(activity.Run) {
		return targetErr
	}
	// An embedded TUI has no RPC listener. Accept only its direct notification
	// process, with the exact root rollout still open in the foreground TUI.
	// Never infer a plain shell from a failed tmux or Herdr verification.
	if plainShellContext() {
		pid := os.Getppid()
		if process := codexTerminalProcess(ctx, pid, pid); process.valid() {
			if !nativeForeground(ctx, pid) || codexRolloutOrigin(ctx, activity.Session, pid) != codexOriginRoot ||
				os.Getppid() != pid || !process.alive() {
				return targetErr
			}
			activity.CodexRoot, activity.codexShell = true, &process
			return publishActivity(ctx, s, api, Locator{InstallationID: installation}, activity)
		}
	}
	client, err := codexConnect(ctx)
	if err != nil {
		return targetErr
	}
	defer client.conn.Close()
	config, err := configPath("codex")
	if err != nil {
		return err
	}
	home := filepath.Dir(config)
	source, err := client.completionSource(ctx, installation, home)
	if err != nil {
		return err
	}
	activity.CodexRoot = true
	activity.CodexRuntime = source
	// Preserve the original notification identity, including a configured
	// home alias. Append groups use the canonical home proved by initialize.
	activity.Instance = digest(home + "\x00" + activity.Session)
	activity.Occurrence = digest(home + "\x00" + activity.Occurrence)
	var completedAt int64
	activity.appendCreated = &completedAt
	confirm := func() error {
		if err := client.confirmCompletionTime(ctx, activity.Session, activity.Run, &completedAt); err != nil {
			return err
		}
		if !client.currentCompletionParent() {
			return errors.New("codex_notification_owner_changed")
		}
		return nil
	}
	return publishRegisteredActivity(ctx, s, api, func() error {
		return registerCodexCompletion(ctx, s, activity, confirm)
	})
}

func (c *codexRPC) completionSource(ctx context.Context, installation, home string) (*codexRuntimeSource, error) {
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil || realHome != c.home {
		return nil, errors.New("codex_home_mismatch")
	}
	// Codex directly spawns notify. An indirect descendant cannot author a
	// completion by supplying an otherwise valid thread and turn.
	if !c.currentCompletionParent() || !codexDaemonImage(ctx, c.peerPID) {
		return nil, errors.New("codex_notification_owner_mismatch")
	}
	return &codexRuntimeSource{
		Installation: installation, Home: realHome, Socket: c.socket,
		UID: os.Geteuid(), PeerPID: c.peerPID, PeerBirth: c.peerBirth,
	}, nil
}

func (c *codexRPC) currentCompletionParent() bool {
	if c.peerPID != os.Getppid() {
		return false
	}
	birth, err := processIdentity(c.peerPID)
	return err == nil && birth == c.peerBirth
}

func registerCodexCompletion(ctx context.Context, s Store, activity Activity, confirm func() error) error {
	// Shared daemons spawn notify children independently. Hold the same
	// cross-process lock from the native current-turn read through the
	// durable run/order write. Bucket the private locks to bound files and
	// keep RPC waits outside the general Store lock and network fan-out.
	if err := ensureDir(s.Dir, true); err != nil {
		return err
	}
	bucket := digest(activity.LogicalSession)[:2]
	unlock, err := lockFileWait(ctx, filepath.Join(s.Dir, ".codex-completion-"+bucket+".lock"), true)
	if err != nil {
		return err
	}
	defer unlock()
	if err := confirm(); err != nil {
		return err
	}
	_, _, _, err = applyActivity(ctx, s, Locator{}, activity)
	return err
}

func (c *codexRPC) confirmCompletion(ctx context.Context, thread, turn string) error {
	return c.confirmCompletionTime(ctx, thread, turn, nil)
}

func (c *codexRPC) confirmCompletionTime(ctx context.Context, thread, turn string, completedAt *int64) error {
	// Codex spawns notify before the app-server finishes publishing turn
	// metadata. A completed turn with no completedAt can generate an inbox
	// event without an append source. Give only this same turn a short
	// chance to settle, on the original connection and under the order lock.
	delays := [...]time.Duration{20, 60, 160}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, latest, err := c.rootTurn(ctx, thread, turn)
		if err != nil {
			return err
		}
		switch latest.Status {
		case "completed":
			if completedAt == nil {
				return nil
			}
			if latest.CompletedAt != 0 || attempt == len(delays) {
				// A timestamp-less completion remains notification-only.
				*completedAt = latest.CompletedAt
				return nil
			}
		case "inProgress":
			if attempt == len(delays) {
				return errCodexTurnUnconfirmed
			}
		default:
			return errCodexTurnUnconfirmed
		}
		if attempt == 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, time.Second)
			defer cancel()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delays[attempt] * time.Millisecond):
		}
	}
}

type codexRootThread struct {
	SessionID      string          `json:"sessionId"`
	Source         string          `json:"source"`
	ID             string          `json:"id"`
	Path           string          `json:"path"`
	ParentThreadID json.RawMessage `json:"parentThreadId"`
	ThreadSource   string          `json:"threadSource"`
	Originator     string          `json:"originator"`
	Ephemeral      *bool           `json:"ephemeral"`
	Status         struct {
		Type        string   `json:"type"`
		ActiveFlags []string `json:"activeFlags"`
	} `json:"status"`
}
type codexLatestTurn struct {
	ID          string `json:"id"`
	Status      string `json:"status"`
	CompletedAt int64  `json:"completedAt"`
}

var errCodexTurnUnconfirmed = errors.New("codex_completion_turn_unconfirmed")

// Both notifications require the same root and latest native turn. Request
// metadata only, never the items or the contents of the rollout file.
func (c *codexRPC) rootTurn(ctx context.Context, thread, turn string) (codexRootThread, codexLatestTurn, error) {
	var metadata struct {
		Thread codexRootThread `json:"thread"`
	}
	var zero codexLatestTurn
	t := &metadata.Thread
	result, err := c.request(ctx, "thread/read", map[string]any{"threadId": thread, "includeTurns": false})
	if err != nil {
		return *t, zero, err
	}
	if json.Unmarshal(result, &metadata) != nil || !t.userRoot(thread) {
		return *t, zero, errors.New("codex_completion_thread_unconfirmed")
	}
	// Request no items/text. A delayed callback may refer to a past turn;
	// decline it rather than promoting it ahead of a newer native input.
	result, err = c.request(ctx, "thread/turns/list", map[string]any{"threadId": thread, "limit": 1, "itemsView": "notLoaded", "sortDirection": "desc"})
	if err != nil {
		return *t, zero, err
	}
	var latest struct {
		Data []codexLatestTurn `json:"data"`
	}
	if json.Unmarshal(result, &latest) != nil || len(latest.Data) != 1 || latest.Data[0].ID != turn {
		return *t, zero, errCodexTurnUnconfirmed
	}
	return *t, latest.Data[0], nil
}

func (t codexRootThread) userRoot(thread string) bool {
	if t.ID != thread || t.SessionID != thread || string(t.ParentThreadID) != "null" ||
		t.ThreadSource != "user" || t.Originator != "codex-tui" || t.Ephemeral == nil || *t.Ephemeral ||
		(t.Status.Type != "idle" && t.Status.Type != "active") {
		return false
	}
	// threadSource is an analytics label. source independently identifies
	// the native creator; unknown/custom and subAgent origins cannot prove root.
	switch t.Source {
	case "cli", "vscode", "exec", "appServer":
	default:
		return false
	}
	return true
}
