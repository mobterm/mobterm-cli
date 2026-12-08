package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

type hookInput struct {
	TranscriptPath       string `json:"transcript_path"`
	NativeTurnID         string `json:"turn_id"`
	AgentID              string `json:"agent_id"`
	PromptID             string `json:"prompt_id"`
	LastAssistantMessage string `json:"last-assistant-message"`
	Type                 string `json:"type"`
	ThreadID             string `json:"thread-id"`
	TurnID               string `json:"turn-id"`
	SessionID            string `json:"session_id"`
	HookEventName        string `json:"hook_event_name"`
	NotificationType     string `json:"notification_type"`
}
type claudeCycle struct {
	StopID       string              `json:"stop_id,omitempty"`
	BodyTarget   string              `json:"body_target,omitempty"`
	Bodies       map[string]*bodyRef `json:"bodies,omitempty"`
	PromptID     string              `json:"prompt_id,omitempty"`
	Summary      string              `json:"summary,omitempty"`
	SummaryCycle string              `json:"summary_cycle,omitempty"`
	Cycle        string              `json:"cycle"`
	Updated      int64               `json:"updated"`
}

// UserPromptSubmit may run before the first transcript file is created. The
// classic hooks and the Mod retain the same native path throughout this turn.
func claudeCycleKey(session, transcript string) (string, error) {
	base, err := logicalSession("claude", session)
	if err != nil || transcript == "" {
		return base, err
	}
	if !filepath.IsAbs(transcript) {
		return "", errors.New("invalid_claude_transcript_path")
	}
	return digest(base + "\x00claude-cycle-path\x00" + filepath.Clean(transcript)), nil
}

func parseEvent(ctx context.Context, s Store, source string, payload []byte) (kind, identity string, err error) {
	if len(payload) > 1024*1024 {
		return "", "", errors.New("hook input limit exceeded")
	}
	if source == "opencode" || source == "pi" {
		return parseNativeEvent(source, payload)
	}
	var p hookInput
	if json.Unmarshal(payload, &p) != nil {
		return "", "", errors.New("invalid hook JSON")
	}
	switch source {
	case "codex":
		if p.Type != "agent-turn-complete" {
			return "", "", nil
		}
		if len(p.ThreadID) == 0 || len(p.ThreadID) > 256 || len(p.TurnID) == 0 || len(p.TurnID) > 256 {
			return "", "", errors.New("Codex event lacks stable thread/turn identity")
		}
		if p.SessionID != "" && p.SessionID != p.ThreadID || p.NativeTurnID != "" && p.NativeTurnID != p.TurnID {
			return "", "", errors.New("conflicting_codex_identity")
		}
		if p.AgentID != "" {
			return "", "", nil
		}
		if strings.IndexFunc(p.ThreadID, unicode.IsControl) >= 0 || strings.IndexFunc(p.TurnID, unicode.IsControl) >= 0 {
			return "", "", errors.New("invalid_codex_identity")
		}
		return "turn_completed", digest("codex\x00" + p.ThreadID + "\x00" + p.TurnID), nil
	case "claude":
		if p.SessionID == "" || len(p.SessionID) > 256 {
			return "", "", errors.New("Claude hook lacks session identity")
		}
		if p.HookEventName != "UserPromptSubmit" && p.HookEventName != "Notification" {
			return "", "", nil
		}
		if p.AgentID != "" && (p.HookEventName == "UserPromptSubmit" || p.NotificationType == "idle_prompt") {
			return "", "", nil
		}
		key, err := claudeCycleKey(p.SessionID, p.TranscriptPath)
		if err != nil {
			return "", "", err
		}
		if p.HookEventName == "Notification" {
			switch p.NotificationType {
			case "permission_prompt", "elicitation_dialog":
				// A native human wait does not depend on a recorded prompt cycle.
				// Upstream has no occurrence ID: each invocation gets a fresh identity,
				// held in the bounded envelope cache before any HTTP retries.
				return "needs_input", digest("claude\x00" + key + "\x00input\x00" + randomID()), nil
			case "idle_prompt":
				// Completion still requires a live prompt association below.
			default:
				return "", "", nil
			}
		}
		unlock, err := s.lock(ctx)
		if err != nil {
			return "", "", err
		}
		defer unlock()
		sessions := map[string]claudeCycle{}
		err = s.readJSON("claude-cycles.json", &sessions)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", "", err
		}
		now := time.Now().Unix()
		for k, v := range sessions {
			if v.Updated < now-86400 {
				delete(sessions, k)
			}
		}
		cycle := sessions[key]
		switch p.HookEventName {
		case "UserPromptSubmit":
			if len(sessions) >= 256 && cycle.Cycle == "" {
				return "", "", errors.New("Claude session association limit reached")
			}
			cycle = claudeCycle{Cycle: randomID(), Updated: now, PromptID: p.PromptID}
			sessions[key] = cycle
			return "", "", saveClaudeCycles(s, sessions)
		case "Notification":
			if cycle.Cycle == "" || cycle.PromptID != "" && p.PromptID != "" && cycle.PromptID != p.PromptID {
				return "", "", nil
			}
			return "turn_completed", claudeCompletionOccurrence(p.SessionID, cycle.Cycle), nil
		}
	}
	return "", "", errors.New("unsupported event source")
}

type cachedEnvelope struct {
	Envelope    Envelope `json:"envelope"`
	LocatorHash string   `json:"locator_hash"`
}

func eventEnvelope(ctx context.Context, s Store, p Pair, kind, identity string, l Locator) (Envelope, error) {
	d, err := enqueueDelivery(ctx, s, p, kind, identity, l, "")
	if err != nil {
		return Envelope{}, err
	}
	if d.Envelope == nil {
		return Envelope{}, errors.New("source_event_already_processed")
	}
	return *d.Envelope, nil
}
func notify(ctx context.Context, s Store, a API, source string, payload []byte, pairID string, test bool) ([]map[string]any, error) {
	if !test {
		if source == "codex" || source == "claude" {
			var err error
			ctx, _, err = classicHookHost(ctx, s, source)
			if err != nil {
				return nil, err
			}
		}
		var metadata struct {
			AdapterRevision int    `json:"adapter_revision"`
			Type            string `json:"type"`
			HookEventName   string `json:"hook_event_name"`
		}
		_ = json.Unmarshal(payload, &metadata)
		var managed HookRecord
		_ = s.readJSON("hooks-"+source+".json", &managed)
		rich := source == "codex" && (managed.CodexNative != "" || managed.CodexJSON != "") || source == "claude" && managed.ClaudeOwned["PermissionRequest"] != ""
		if metadata.AdapterRevision == 2 || rich && (source == "codex" && metadata.Type == "agent-turn-complete" || source == "claude" && (metadata.HookEventName == "UserPromptSubmit" || metadata.HookEventName == "Notification")) {
			if metadata.AdapterRevision == 2 || source == "claude" && metadata.HookEventName == "UserPromptSubmit" {
				short, cancel := context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
				ctx = short
			}
			_, e := observe(ctx, s, a, source, payload)
			return nil, e
		}
	}
	// A delayed v1 native hook can outlive its installation. Parse its
	// stateless wire event before opening or creating any installation state.
	native := !test && (source == "opencode" || source == "pi")
	var kind, identity string
	var err error
	if native {
		kind, identity, err = parseEvent(ctx, s, source, payload)
		if err != nil || kind == "" {
			return nil, err
		}
	}
	id, err := s.installation()
	if err != nil {
		return nil, err
	}
	if test {
		kind, identity = "test", randomID()
	} else if !native {
		kind, identity, err = parseEvent(ctx, s, source, payload)
		if err != nil || kind == "" {
			return nil, err
		}
	}
	var completion Activity
	l := Locator{V: 1, InstallationID: id, Backend: "test"}
	if !test {
		l, err = captureHookTarget(ctx, id, source, false)
		if source == "codex" && kind == "turn_completed" {
			var input activityInput
			var parseErr error
			completion, input, parseErr = parseActivity(ctx, s, source, payload)
			if parseErr != nil {
				return nil, parseErr
			}
			if err != nil {
				return nil, publishUnboundCodexCompletion(ctx, s, a, id, completion, err)
			}
			if ok, gateErr := proveCodexRoot(ctx, s, l, &completion, input); !ok || gateErr != nil {
				return nil, gateErr
			}
		}
		if err != nil {
			return nil, err
		}
	}
	nativeSource := ""
	if native {
		nativeSource = identity
		identity = nativeTargetIdentity(identity, l)
	}
	pairs, err := s.pairs()
	if err != nil {
		return nil, err
	}
	summary := ""
	var body *assistantBody
	if completion.Reminder == "turn_completed" {
		summary, body = completion.Summary, &completion.Body
	}
	if source == "claude" && kind == "turn_completed" {
		var input hookInput
		_ = json.Unmarshal(payload, &input)
		cycle, _, candidate, e := claudeCycleEvent(ctx, s, input.SessionID, input.TranscriptPath, "read", "", input.PromptID)
		if e != nil {
			return nil, e
		}
		if digest("claude\x00"+digest(input.SessionID)+"\x00"+cycle+"\x00completed") == identity {
			summary = candidate
		}
	}
	if source == "opencode" || source == "pi" {
		var native struct {
			Summary string `json:"summary"`
		}
		_ = json.Unmarshal(payload, &native)
		summary = cleanMessageSummary(native.Summary)
	}
	var results []map[string]any
	var pending []delivery
	var lastErr error
	// Finish durable fan-out to every eligible pair before performing any network IO.
	for pid, p := range pairs {
		if pairID != "" && pid != pairID {
			continue
		}
		if p.InstallationID != id || p.Status != "active" {
			continue
		}

		reply := replyIntentBinding(completion, l, p, "")
		d, e := enqueueBoundDelivery(ctx, s, p, kind, identity, l, source, summary, nil, body, reply, nativeSource)
		if e != nil {
			lastErr = e
			results = append(results, map[string]any{"v": 1, "pair_id": pid, "state": "not_saved", "error": safeCode(e.Error())})
			continue
		}
		if d.State == "pending" {
			pending = append(pending, d)
		} else {
			results = append(results, deliveryResult(d))
		}
	}
	for _, d := range pending {
		if ctx.Err() != nil {
			results = append(results, deliveryResult(d))
			lastErr = ctx.Err()
			continue
		}
		v, e := deliverOne(ctx, s, a, d)
		if e != nil {
			lastErr = e
		}
		results = append(results, v)
	}
	if len(results) == 0 && lastErr == nil {
		lastErr = errors.New("no matching active local pair")
	}
	// New deliveries have priority. Old due work only consumes a remaining budget.
	if deadline, ok := ctx.Deadline(); !test && ok && time.Until(deadline) > time.Second {
		_, _ = flushOutbox(ctx, s, a, "", false)
	}

	return results, lastErr
}

// Preserve the original notify argv, its appended input and its exit/output contract. Never eval it.
func runNotifyChain(s Store, payload string) int {
	var r HookRecord
	if err := s.readJSON("hooks-codex.json", &r); err != nil {
		return 0
	}
	if len(r.Chain) == 0 {
		return 0
	}
	for _, arg := range r.Chain {
		if arg == "--mobterm-chain" || filepath.Base(arg) == "mobterm-cli" {
			return 1
		}
	}
	cmd := exec.Command(r.Chain[0], append(r.Chain[1:], payload)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		return 1
	}
	return 0
}
func readHook(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, 1024*1024+1))
	if err != nil || len(b) > 1024*1024 {
		return nil, errors.New("hook input limit exceeded")
	}
	return b, nil
}
