package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func (f *workspaceFixture) operationStatus(t *testing.T, q workspaceRequestFrame) workspaceReceipt {
	t.Helper()
	return f.relay(t, "status", workspaceRequestFrame{agentSessionID: q.agentSessionID})
}

func (f *workspaceFixture) setActiveLimit(full bool) {
	f.srv.board.mu.Lock()
	defer f.srv.board.mu.Unlock()
	f.srv.board.active = make(map[string]*workspaceJob)
	if full {
		for range workspaceActiveLimit {
			f.srv.board.active[newRuntimeUUID()] = &workspaceJob{}
		}
	}
}

func TestWorkspaceQueueGrantRecovery(t *testing.T) {
	for _, mode := range []string{"short", "hold", "slow provider", "revoked"} {
		t.Run(mode, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			var outage atomic.Bool
			var failures atomic.Int32
			base := f.api.Client.Transport
			f.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
				if outage.Load() && strings.Contains(req.URL.Path, "/grants/") {
					w := httptest.NewRecorder()
					switch mode {
					case "hold", "slow provider":
						if mode == "slow provider" {
							if _, err := os.Stat(filepath.Join(f.dir, "checked-thread")); err != nil {
								return base.RoundTrip(req)
							}
						}
						failures.Add(1)
						w.Header().Set("Retry-After", "60")
						w.WriteHeader(http.StatusTooManyRequests)
					case "revoked":
						failures.Add(1)
						w.WriteHeader(http.StatusForbidden)
						_, _ = w.WriteString(`{"error":"unauthorized"}`)
					case "short":
						if failures.Load() >= 2 {
							return base.RoundTrip(req)
						}
						failures.Add(1)
						w.WriteHeader(http.StatusServiceUnavailable)
					}
					return w.Result(), nil
				}
				return base.RoundTrip(req)
			})
			a := codexTurnFixture(t, f, "completed", 0)
			if mode == "slow provider" {
				// The grant was fresh at worker admission, then aged out
				// before the provider could resume the original thread.
				path := filepath.Join(f.dir, "codex")
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				script := strings.Replace(string(raw), "case \"$request\" in", `case "$request" in
    *'"method":"thread/read"'*)
      if [ ! -f checked-thread ]; then
        touch reading-thread
        while [ ! -f release-thread ]; do sleep 0.02; done
        sleep 2.1
        touch checked-thread
      fi
      echo '{"id":2,"result":{"thread":'"$thread"'}}'; id=3 ;;`, 1)
				if err = os.WriteFile(path, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
			}
			first := f.relay(t, "send", a)
			if first.State != "working" || first.Session == nil {
				t.Fatal("create", first.State, first.Error)
			}
			calls := filepath.Join(f.dir, "calls")
			f.until(t, func() bool { _, err := os.Stat(calls); return err == nil })
			mute := f.frame("mute", first.Session)
			on := true
			mute.Enabled = &on
			muted := f.relay(t, "send", mute)
			b := f.frame("queue", muted.Session)
			b.Text = "second private message"
			second := f.relay(t, "send", b)
			c := f.frame("queue", second.Session)
			c.Text = "third private message"
			third := f.relay(t, "send", c)
			if second.State != "queued" || third.State != "queued" {
				t.Fatal("enqueue", second.Error, third.Error)
			}
			outage.Store(true)
			if err := os.WriteFile(filepath.Join(f.dir, "finish"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			// A foreground history read can arrive after the worker took
			// the head but before Codex has even resumed the thread.
			checkHistory := func(pair string, want ...string) string {
				t.Helper()
				q := f.frame("history", first.Session)
				q.Pair = pair
				page := f.call(t, "inspect", q)
				var users []string
				for _, m := range page.Messages {
					if m.Role == "user" {
						users = append(users, m.ID)
					}
				}
				if page.Session == nil || page.WorkspaceWatermark == nil || !slices.Equal(users, want) {
					t.Fatal("wrong prompts in history", page.Error, users, want)
				}
				if len(want) == 1 && page.Session.LastMessagePreview == b.Text {
					t.Fatal("unsubmitted prompt reached the directory preview")
				}
				return page.Epoch
			}
			var epoch string
			if mode == "slow provider" {
				f.until(t, func() bool { _, err := os.Stat(filepath.Join(f.dir, "reading-thread")); return err == nil })
				if got := f.operationStatus(t, b); got.State != "working" {
					t.Fatal("expected worker admission", got.State)
				}
				epoch = checkHistory(a.Pair, a.Operation)
				checkHistory(f.pair[1].PairID, a.Operation)
				if err := os.WriteFile(filepath.Join(f.dir, "release-thread"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			f.srv.jobs.Wait()
			outage.Store(false)
			count := func(want int) {
				t.Helper()
				raw, err := os.ReadFile(calls)
				if err != nil || strings.Count(string(raw), "start") != want {
					t.Fatal("unexpected native submissions", string(raw), err)
				}
			}
			if got := f.operationStatus(t, a); got.State != "completed" {
				t.Fatal("predecessor changed", got.State, got.Error)
			}
			bs, cs := f.operationStatus(t, b), f.operationStatus(t, c)
			switch mode {
			case "revoked":
				count(1)
				if failures.Load() != 1 || bs.Error != "authorization_changed" || cs.Error != "queue_cancelled" {
					t.Fatal("explicit denial", failures.Load(), bs.Error, cs.Error)
				}
				return
			case "hold", "slow provider":
				count(1)
				if paused := checkHistory(a.Pair, a.Operation); epoch != "" && paused != epoch {
					t.Fatal("pausing an unsubmitted turn reset history")
				}
				if failures.Load() != 1 || bs.State != "queued" || cs.State != "queued" || cs.Session == nil || !cs.Session.QueuePaused || cs.Session.Queued != 2 {
					t.Fatal("outage lost pending turns", failures.Load(), bs.State, cs.State, cs.Session)
				}
				index, err := os.ReadFile(c.indexPath(f.srv.store))
				if err != nil || strings.Contains(string(index), "private message") {
					t.Fatal("queue leaked", err)
				}
				list := f.call(t, "inspect", f.frame("queue_list", cs.Session))
				if len(list.QueueItems) != 2 || list.QueueItems[0].ID != b.Operation || list.QueueItems[1].ID != c.Operation {
					t.Fatal("held order changed", list.Error)
				}
				f.setActiveLimit(true)
				busy := f.frame("queue_resume", cs.Session)
				if out := f.relay(t, "send", busy); out.Error != "workspace_busy" {
					t.Fatal("valid target marked unavailable", out.Error)
				}
				f.setActiveLimit(false)
				if out := f.operationStatus(t, busy); !out.ClaimFound || out.Error != "workspace_busy" {
					t.Fatal("capacity refusal not retained", out.Error)
				}
				if mode == "slow provider" {
					if err := os.Remove(filepath.Join(f.dir, "finish")); err != nil {
						t.Fatal(err)
					}
				}
				if out := f.relay(t, "send", f.frame("queue_resume", cs.Session)); out.State != "completed" {
					t.Fatal("explicit resume failed", out.State, out.Error)
				}
				if mode == "slow provider" {
					// Once turn/start succeeds, show the original prompt even
					// while the provider has produced no output.
					f.until(t, func() bool {
						got := f.operationStatus(t, b)
						return got.Session != nil && slices.Contains(got.Session.Actions, "steer")
					})
					checkHistory(a.Pair, a.Operation, b.Operation)
					if err := os.WriteFile(filepath.Join(f.dir, "finish"), nil, 0600); err != nil {
						t.Fatal(err)
					}
				}
				f.srv.jobs.Wait()
			case "short":
				if failures.Load() != 2 {
					t.Fatal("transient reads", failures.Load())
				}
			}
			count(3)
			checkHistory(a.Pair, a.Operation, b.Operation, c.Operation)
			for _, q := range []workspaceRequestFrame{b, c} {
				if out := f.operationStatus(t, q); out.State != "completed" || out.Session.QueuePaused || out.Session.Queued != 0 {
					t.Fatal("missed turn", out.State, out.Error)
				}
			}
		})
	}
}

func TestWorkspaceQueueCLIPromptHandoff(t *testing.T) {
	for _, agent := range []string{"claude", "pi", "opencode"} {
		t.Run(agent, func(t *testing.T) {
			root, store := workspaceProviderFixture(t)
			w := workspaceSession{ID: digest("queued"), NativeID: newRuntimeUUID(), Source: "managed", Agent: agent, Directory: root + "/project"}
			q := workspaceRequestFrame{Action: "reply", Text: "check-handoff"}
			q.Operation = newRuntimeUUID()
			init := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = --version ]; then echo '%s'; exit; fi\n", agentOutput(agent, agentCompatibilities[agent].reference))
			var answer string
			switch agent {
			case "claude":
				q.Model, q.Options = "selected", &workspaceModelOptions{Effort: "high"}
				init += `IFS= read -r hello || exit 1
echo '{"type":"control_response","response":{"subtype":"success","request_id":"catalog","response":{"models":[{"value":"selected","supportedEffortLevels":["high"]}]}}}'
`
				answer = fmt.Sprintf(`echo '{"type":"result","subtype":"success","session_id":"%s","result":"ok"}'
`, w.NativeID)
			case "pi":
				init += fmt.Sprintf(`IFS= read -r hello || exit 1
echo '{"type":"response","command":"get_state","id":"%s/state","success":true,"data":{"sessionId":"%s"}}'
`, q.Operation, w.NativeID)
				answer = fmt.Sprintf(`echo '{"type":"response","command":"prompt","id":"%s","success":true,"data":{"disposition":"started"}}'
echo '{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"ok"}]}}'
echo '{"type":"agent_settled","aborted":false}'
`, q.Operation)
			case "opencode":
				w.NativeID = "ses_abcd1234"
				init += "if [ \"$1\" = acp ]; then exit 1; fi\n"
				answer = `echo '{"type":"text","sessionID":"ses_abcd1234","part":{"type":"text","text":"ok"}}'
echo '{"type":"step_finish","sessionID":"ses_abcd1234"}'
`
			}
			w.Binding = workspaceProviderBinding(w, conversationWorkspace(w.Directory))
			script := init + `IFS= read -r prompt || [ -n "$prompt" ] || exit 2
case "$prompt" in *check-handoff*) : ;; *) exit 3 ;; esac
` + answer
			if err := os.WriteFile(root+"/bin/"+agent, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			var roles []string
			ctx = context.WithValue(ctx, workspaceQueuedTurnKey{}, &workspaceQueuedTurn{publish: func() { roles = append(roles, "user") }})
			out, err := actWorkspaceSession(ctx, store, w, q, func(m workspaceMessage) { roles = append(roles, m.Role) })
			if err != nil || out.State != "completed" || !slices.Equal(roles, []string{"user", "assistant"}) {
				t.Fatal("prompt and first answer published out of order", roles, err)
			}
		})
	}
}

func TestWorkspaceWriteRefusalFencesOperation(t *testing.T) {
	for _, reason := range []string{"runtime_cloud_grant_unconfirmed", "runtime_cloud_grant_unavailable", "runtime_busy", "workspace_busy", "already submitted"} {
		t.Run(reason, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			q := codexTurnFixture(t, f, "completed", 0)
			base := f.api.Client.Transport
			switch reason {
			case "runtime_cloud_grant_unconfirmed":
				f.denied.Store(true)
			case "runtime_cloud_grant_unavailable":
				f.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					w.Header().Set("Retry-After", "60")
					w.WriteHeader(429)
					return w.Result(), nil
				})
			case "workspace_busy":
				f.setActiveLimit(true)
			case "already submitted":
				if err := os.WriteFile(filepath.Join(f.dir, "finish"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				if out := f.call(t, "send", q); out.State != "working" {
					t.Fatal(out.Error)
				}
				f.srv.jobs.Wait()
			}
			r, p := f.srv.runtime, f.pair[0]
			req := watchRequest(t, r, p, runtimeAgentWorkspace, "send", q)
			raw, _ := json.Marshal(req)
			busy := reason == "runtime_busy" || reason == "already submitted"
			receipt, err := admitRuntimeBusiness(f.ctx, f.srv.store, digest(r.APIURL), r, f.api, raw, busy, nil)
			if err != nil || receipt == nil {
				t.Fatal("admission", err)
			}
			answer, _ := businessResultFixture(t, p, receipt)
			var out workspaceReceipt
			if !answer.OK || json.Unmarshal(answer.Result, &out) != nil || out.agentSessionID != q.agentSessionID || out.Session != nil {
				t.Fatal("unscoped refusal", answer.Error)
			}
			f.api.Client.Transport = base
			f.denied.Store(false)
			f.setActiveLimit(false)
			found := f.operationStatus(t, q)
			if reason == "already submitted" {
				if out.State != "unknown" || found.State != "completed" {
					t.Fatal("busy request concealed prior execution", out.State, found.State)
				}
				return
			}
			if out.State != "failed" || out.Error != reason || !found.ClaimFound || found.Error != reason {
				t.Fatal("unconfirmed refusal", out.State, out.Error, found.State, found.Error)
			}
			if retry := f.call(t, "send", q); retry.State != "failed" || retry.Error != reason {
				t.Fatal("same operation executed after refusal", retry.State, retry.Error)
			}
			if _, err := os.Stat(filepath.Join(f.dir, "calls")); !os.IsNotExist(err) {
				t.Fatal("unexpected native execution", err)
			}
		})
	}
}
