package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const codexQuestionReason = "codex_tui_attach_only_unavailable"

func codexQuestionText(raw []byte) string {
	var input struct {
		Questions []struct {
			ID, Header, Question string
			Options              []struct{ Label, Description string }
		}
	}
	if interactionJSON(raw, &input) != nil || len(input.Questions) == 0 || len(input.Questions) > 64 {
		return ""
	}
	var lines []string
	total := 0
	ids := make(map[string]bool)
	for _, q := range input.Questions {
		if !nativeInteractionID(q.ID) || ids[q.ID] || strings.TrimSpace(q.Question) == "" {
			return ""
		}
		ids[q.ID] = true
		if q.Header != "" {
			lines = append(lines, q.Header)
		}
		lines = append(lines, q.Question)
		for _, option := range q.Options {
			total++
			if total > 256 || strings.TrimSpace(option.Label) == "" {
				return ""
			}
			line := "- " + option.Label
			if option.Description != "" {
				line += " — " + option.Description
			}
			lines = append(lines, line)
		}
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func codexQuestionSpec(raw []byte) (codexAsyncHook, InteractionSpec, error) {
	var p codexAsyncHook
	var spec InteractionSpec
	var fields map[string]json.RawMessage
	invalid := errors.New("codex_question_unverified")
	if interactionJSON(raw, &fields) != nil || json.Unmarshal(raw, &p) != nil || p.AgentID != "" ||
		!codexRolloutUUID.MatchString(p.SessionID) || !codexRolloutUUID.MatchString(p.TurnID) ||
		!nativeInteractionID(p.ToolUseID) || !filepath.IsAbs(p.TranscriptPath) || strings.ContainsAny(p.TranscriptPath, "\x00\r\n") {
		return p, spec, invalid
	}
	if p.ToolName == "request_user_input_async" {
		return codexFollowupSpec(raw)
	}
	if p.ToolName != "request_user_input" || p.HookEventName != "PreToolUse" && p.HookEventName != "PostToolUse" {
		return p, spec, invalid
	}
	spec = InteractionSpec{Kind: "question", AdapterVersion: 1, Title: "Codex question", ToolName: p.ToolName,
		ToolInput: p.ToolInput, NativeInput: p.ToolInput, NativeID: p.ToolUseID, TurnID: p.TurnID, Cwd: p.Cwd,
		Message: codexQuestionText(p.ToolInput), Scope: "Observed in the original Codex session. Answer in that terminal."}
	if p.HookEventName == "PreToolUse" && spec.Message == "" {
		return p, spec, invalid
	}
	return p, spec, nil
}

// The worker has its own process session. Its still-live parent must be the
// same CLI image, invoked by this daemon at the native Hook session boundary.
// Inherited TMUX variables and a daemon anywhere else in the tree prove nothing.
func (c *codexRPC) questionSource(ctx context.Context, installation string) (*codexRuntimeSource, error) {
	invalid := errors.New("codex_question_owner_mismatch")
	parent := os.Getppid()
	hook, err := unix.Getsid(parent)
	if err != nil || hook <= 1 || !codexIsAncestor(hook) {
		return nil, invalid
	}
	if hook != parent {
		launcher, err := codexProcessParent(parent)
		known, _ := codexProcessRole(ctx, hook)
		if err != nil || launcher != hook || known {
			return nil, invalid
		}
	}
	host, err := codexProcessParent(hook)
	if err != nil || host != c.peerPID {
		return nil, invalid
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, invalid
	}
	self, err := os.Stat(exe)
	if err != nil {
		return nil, invalid
	}
	_, err = classicProcessImage(ctx, parent, func(image string) bool {
		info, err := os.Stat(image)
		return err == nil && os.SameFile(self, info)
	})
	if err != nil || parent != os.Getppid() {
		return nil, invalid
	}
	config, err := configPath("codex")
	if err != nil {
		return nil, err
	}
	home, err := filepath.EvalSymlinks(filepath.Dir(config))
	if err != nil || home != c.home {
		return nil, errors.New("codex_home_mismatch")
	}
	source := &codexRuntimeSource{Installation: installation, Home: home, Socket: c.socket,
		UID: os.Geteuid(), PeerPID: c.peerPID, PeerBirth: c.peerBirth}
	return source, c.checkRuntimeOwner(ctx, *source)
}

func (c *codexRPC) questionState(ctx context.Context, p codexAsyncHook) (bool, error) {
	t, latest, err := c.rootTurn(ctx, p.SessionID, p.TurnID)
	if err != nil {
		return false, err
	}
	if latest.Status != "inProgress" {
		return false, errCodexTurnUnconfirmed
	}
	if t.Path != p.TranscriptPath || t.Status.Type != "active" {
		return false, errors.New("codex_thread_identity_unverified")
	}
	return slices.Contains(t.Status.ActiveFlags, "waitingOnUserInput"), nil
}

func (c *codexRPC) awaitQuestion(ctx context.Context, p codexAsyncHook) error {
	// The blocking tool can only begin after PreToolUse has exited. An
	// observed wait is thread-wide and never confers a response capability.
	for _, delay := range []time.Duration{80, 120, 200, 300, 500, 800} {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay * time.Millisecond):
		}
		waiting, err := c.questionState(ctx, p)
		if err != nil || waiting {
			return err
		}
	}
	return errors.New("codex_wait_unconfirmed")
}

func codexQuestionActivity(p codexAsyncHook, source *codexRuntimeSource) Activity {
	// A tool call gets its own stream. A completion for this very same turn
	// cannot retire the accepted asynchronous question, or vice versa.
	id := digest(strings.Join([]string{"codex-question-v1", source.Installation, source.Home, p.SessionID, p.TurnID, p.ToolUseID}, "\x00"))
	return Activity{Agent: "codex", Session: p.SessionID, Run: p.TurnID, RequestID: p.ToolUseID,
		Occurrence: id, Instance: id, CodexRuntime: source, State: "waiting_input", Reminder: "needs_input"}
}

func observeCodexQuestion(ctx context.Context, s Store, api API, start codexFollowupStart) error {
	p, spec, err := codexQuestionSpec(start.Hook)
	if err != nil {
		return err
	}
	id, err := s.existingInstallation()
	if err != nil || id != start.Installation || start.Locator != (Locator{}) {
		return errors.New("codex_question_target_mismatch")
	}
	discover, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	c, err := codexConnect(discover)
	if err != nil {
		return err
	}
	defer c.conn.Close()
	source, err := c.questionSource(discover, id)
	if err != nil {
		return err
	}
	source.Transcript = p.TranscriptPath
	waiting, err := c.questionState(discover, p)
	if err != nil {
		return err
	}
	spec.AgentVersion = c.version
	a := codexQuestionActivity(p, source)
	if spec.Kind == "question" {
		if p.HookEventName == "PostToolUse" {
			if err = finishCodexQuestion(discover, s, a); err != nil {
				return err
			}
			_, err = io.WriteString(os.Stdout, "ready\n")
			return err
		}
		if waiting { // A different call was already blocking this thread.
			return errors.New("codex_wait_ambiguous")
		}
	}
	if _, err = io.WriteString(os.Stdout, "ready\n"); err != nil {
		return err
	}
	cancel()
	check, stop := context.WithTimeout(ctx, 4*time.Second)
	defer stop()
	if spec.Kind == "question" {
		if err := c.awaitQuestion(check, p); err != nil {
			return err
		}
		if err := c.checkRuntimeOwner(check, *source); err != nil {
			return err
		}
		return interactionUnavailable(check, s, api, Locator{}, a, spec, codexQuestionReason)
	}
	// The accepted Post is sufficient to notify. Direct input is separately
	// negotiated and bound to the exact loaded thread on this same socket.
	if codexFollowupPermission(s) == nil {
		thread, err := c.thread(check, p, p.SessionID)
		if err == nil {
			_, err = c.waitFollowup(ctx, s, api, start, p, spec, a, thread)
			return err
		}
		return interactionUnavailable(check, s, api, Locator{}, a, spec, "codex_thread_identity_unverified")
	}
	return interactionUnavailable(check, s, api, Locator{}, a, spec, "interaction_disabled")
}

// Post can race the worker between the native read and local registration.
// Both share the same store lock and call key. A late worker cannot reopen it.
func finishCodexQuestion(ctx context.Context, s Store, a Activity) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	db, err := loadRuns(s)
	if err != nil {
		return err
	}
	instance := activityInstanceKey(a.Agent, a.Session, a.Instance, "", Locator{})
	key := digest(instance + "\x00" + a.Run)
	run, exists := db.Runs[key]
	if !exists {
		now := time.Now().Unix()
		reclaimRuns(&db, now, false)
		db.Retired[key] = max(db.Retired[key], now+300)
		return saveRuns(s, db)
	}
	h := run.Interaction
	if h == nil || h.Kind != "question" || run.CodexRuntime == nil || *run.CodexRuntime != *a.CodexRuntime {
		return nil
	}
	r, err := interactionRead(s, h.RequestID)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil && r.Digest == h.Digest && r.State == "unavailable" {
		r.State, r.RequestJSON = "native_cancelled", ""
		if err := saveInteractionTransitionLocked(s, r); err != nil {
			return err
		}
	}
	retireCodexQuestion(&db, key)
	return saveRuns(s, db)
}

func retireCodexQuestion(db *RunStore, key string) {
	for k, intent := range db.Intents {
		if intent.Key == key {
			delete(db.Intents, k)
		}
	}
	delete(db.Runs, key)
	db.Retired[key] = time.Now().Unix() + 86400
}

// An installation-only binding is confined to daemon questions. It never
// makes a missing terminal valid for another Agent or an approval.
func (r InteractionRecord) installationID() string {
	if r.CodexRuntime == nil {
		return r.Locator.InstallationID
	}
	if r.Locator != (Locator{}) || r.Agent != "codex" || (r.Kind != "question" && r.Kind != "followupMessage") {
		return ""
	}
	return r.CodexRuntime.Installation
}

func (r InteractionRecord) verifyTarget(ctx context.Context, s Store) error {
	if r.CodexRuntime == nil {
		return r.Workspace.verifyTarget(ctx, s, r.Locator)
	}
	source := *r.CodexRuntime
	id, err := s.existingInstallation()
	if err != nil || id != r.installationID() || r.Kind != "followupMessage" ||
		r.ParentPID != source.PeerPID || r.ParentBirth != source.PeerBirth || !interactionAlive(r) {
		return errors.New("codex_question_target_mismatch")
	}
	// The original waiter owns the live stream and revalidates the native
	// thread and path before queue/add. An SSH command cannot choose a peer.
	return source.checkOwner(ctx)
}

// Outbox retries may occur after the user has already answered. Check the
// original daemon, turn and local Post receipt just before handing off a
// blocking reminder. An accepted asynchronous call survives turn completion.
func codexNoticeCurrent(ctx context.Context, s Store, p Pair, h *InteractionHint) error {
	resolved := errors.New("interaction_resolved")
	if h == nil || h.ExpiresAt <= time.Now().Unix() {
		return resolved
	}
	r, err := interactionRead(s, h.RequestID)
	r = r.forCodexPair(p.PairID)
	if err != nil || r.CodexRuntime == nil || r.installationID() != p.InstallationID ||
		r.Digest != h.Digest || r.Kind != h.Kind || r.ExpiresAt != h.ExpiresAt || r.State != "unavailable" ||
		r.UnavailableReason != h.UnavailableReason {
		return resolved
	}
	if _, ok := r.Pairs[p.PairID]; !ok {
		return resolved
	}
	if r.Kind == "followupMessage" {
		return nil
	}
	var spec InteractionSpec
	if interactionJSON([]byte(r.RequestJSON), &spec) != nil || spec.ToolName != "request_user_input" ||
		spec.InstallationID != p.InstallationID || spec.RunID != spec.TurnID {
		return resolved
	}
	validation, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	source := r.CodexRuntime
	c, err := dialCodex(validation, source.Home, source)
	if err != nil {
		if validation.Err() != nil {
			return validation.Err()
		}
		return resolved
	}
	defer c.conn.Close()
	waiting, err := c.questionState(validation, codexAsyncHook{SessionID: spec.SessionID, TurnID: spec.RunID, TranscriptPath: source.Transcript})
	if err != nil || !waiting {
		if validation.Err() != nil {
			return validation.Err()
		}
		return resolved
	}
	latest, err := interactionRead(s, h.RequestID)
	if err != nil || latest.State != "unavailable" || latest.Digest != r.Digest || latest.ExpiresAt <= time.Now().Unix() {
		return resolved
	}
	return nil
}

// Two phones can share the notification but have different grants. Freeze
// the digest of the read-only view along with the one native decision. Keep
// that digest after settlement, when the original body has been erased.
func (r InteractionRecord) codexReadOnlyJSON() string {
	var spec InteractionSpec
	if interactionJSON([]byte(r.RequestJSON), &spec) != nil {
		return ""
	}
	spec.SupportedActions = []string{}
	raw, _ := json.Marshal(spec)
	return string(raw)
}

func (r InteractionRecord) forCodexPair(pair string) InteractionRecord {
	g, ok := r.Pairs[pair]
	if r.CodexRuntime == nil || !ok || g != 0 || r.CodexReadOnlyDigest == "" {
		return r
	}
	r.Digest = r.CodexReadOnlyDigest
	r.UnavailableReason = "interaction_disabled"
	if r.State == "pending" {
		r.RequestJSON = r.codexReadOnlyJSON()
		if r.RequestJSON != "" && digest(r.RequestJSON) == r.Digest && interactionAlive(r) {
			r.State = "unavailable"
		} else {
			r.State, r.RequestJSON = "expired", ""
		}
	}
	return r
}

// Post or revocation can race the capability lookup. Return only the current
// state of the exact receipt. A settled receipt no longer contains the input.
func currentCodexInspection(s Store, p Pair, caps RunCapabilities, original InteractionRecord) (InteractionRecord, error) {
	invalid := errors.New("interaction_disabled")
	rows, err := readAccess(s)
	id, installErr := s.existingInstallation()
	if err != nil || installErr != nil || !caps.Enabled || !caps.States || !caps.Inbox || !caps.CodexQuestions ||
		id != p.InstallationID || !interactionCurrentPair(s, p) {
		return InteractionRecord{}, invalid
	}
	if row, ok := rows[p.PairID]; ok && (!row.grants(p, p.PairID, id) || row.Generation != caps.PolicyGeneration) {
		return InteractionRecord{}, invalid
	}
	current, err := interactionRead(s, original.RequestID)
	current = current.forCodexPair(p.PairID)
	if _, ok := current.Pairs[p.PairID]; err != nil || !ok || current.Digest != original.Digest || current.installationID() != id || current.CodexRuntime == nil {
		return InteractionRecord{}, invalid
	}
	return current, nil
}
