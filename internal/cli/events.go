package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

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

func startClaudeCycle(ctx context.Context, s Store, p activityInput) error {
	key, err := claudeCycleKey(p.SessionID, p.TranscriptPath)
	if err != nil {
		return err
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	sessions := map[string]claudeCycle{}
	if err = s.readJSON("claude-cycles.json", &sessions); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	now := time.Now().Unix()
	for k, v := range sessions {
		if v.Updated < now-86400 {
			delete(sessions, k)
		}
	}
	if len(sessions) >= 256 && sessions[key].Cycle == "" {
		return errors.New("Claude session association limit reached")
	}
	sessions[key] = claudeCycle{Cycle: randomID(), Updated: now, PromptID: p.PromptID}
	return saveClaudeCycles(s, sessions)
}

func notify(ctx context.Context, s Store, a API, source string, payload []byte) error {
	if source == "omp" {
		return notifyOMP(ctx, s, a, payload)
	}
	if source == "antigravity" {
		return notifyAntigravity(ctx, s, a, payload)
	}
	var metadata struct {
		Type          string `json:"type"`
		HookEventName string `json:"hook_event_name"`
	}
	if source == "claude" || source == "codex" {
		var err error
		ctx, _, err = classicHookHost(ctx, s, source)
		if err != nil {
			return err
		}
		if json.Unmarshal(payload, &metadata) != nil {
			return errors.New("invalid_activity")
		}
		if source == "codex" && metadata.Type != "agent-turn-complete" ||
			source == "claude" && metadata.HookEventName != "UserPromptSubmit" && metadata.HookEventName != "Notification" {
			return nil
		}
	}
	if source == "pi" || source == "opencode" || metadata.HookEventName == "UserPromptSubmit" {
		short, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		ctx = short
	}
	_, err := observe(ctx, s, a, source, payload)
	return err
}

func notifyTest(ctx context.Context, s Store, a API, pairID string) ([]map[string]any, error) {
	id, err := s.installation()
	if err != nil {
		return nil, err
	}
	l := Locator{V: 1, InstallationID: id, Backend: "test"}
	identity := randomID()
	pairs, err := s.pairs()
	if err != nil {
		return nil, err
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

		d, e := enqueueDelivery(ctx, s, p, "test", identity, l, "")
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
