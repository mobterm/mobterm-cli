package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func externalTestEvent() externalEvent {
	return externalEvent{Agent: "codex", Session: newRuntimeUUID(), Run: newRuntimeUUID(), State: "turn_completed", At: time.Now().Unix()}
}

func TestExternalCompletionRouteAndRecovery(t *testing.T) {
	for _, mode := range []string{"normal", "hook-first", "opt-out", "muted", "revoked", "grant-replaced", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			api := f.interceptNotices(t)
			gates := f.srv.externalRecipients(f.ctx)
			if len(gates) != 2 {
				t.Fatal("workspace recipients", len(gates))
			}
			g := gates[0]
			p, s := g.Pair, f.srv.store
			e := externalTestEvent()
			hook := Activity{Agent: e.Agent, Session: e.Session, Instance: e.Session, Run: e.Run, State: e.State, Reminder: e.State, Occurrence: randomID(), CodexRoot: true}
			if mode == "hook-first" {
				if _, _, ok, err := applyActivity(f.ctx, s, Locator{InstallationID: p.InstallationID}, hook); err != nil || !ok {
					t.Fatal("hook", err)
				}
			}
			if mode == "muted" {
				q := f.frame("list", nil)
				idx, _ := f.srv.loadWorkspace(q)
				id := digest(e.Session)
				idx.Rows[id] = &workspaceRow{NativeID: e.Session, Logical: e.logical(), Session: workspaceSession{ID: id, Agent: e.Agent, Source: "external", Muted: true}}
				if err := idx.save(s); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "grant-replaced" {
				r := f.srv.runtime
				grant := r.Grants[p.PairID]
				grant.Generation++
				r.Grants[p.PairID] = grant
				if err := saveRuntimeRecord(s, digest(r.APIURL), r); err != nil {
					t.Fatal(err)
				}
			}
			wake := make(chan struct{}, 2)
			for range 2 {
				f.srv.sendExternal(f.ctx, f.api, g, e, e.logical(), wake)
			}
			if mode == "hook-first" || mode == "muted" || mode == "grant-replaced" {
				if len(wake) != 0 {
					t.Fatal("ineligible observer won")
				}
				return
			}
			if len(wake) != 1 {
				t.Fatal("must persist exactly once", len(wake))
			}
			if mode == "opt-out" {
				if err := setIntegrationOptOut(f.ctx, s, e.Agent, true); err != nil {
					t.Fatal(err)
				}
			}
			f.denied.Store(mode == "revoked")
			api.disabled = mode == "disabled"
			for range 2 {
				recoverAgentNotifications(f.ctx, s, f.srv.runtime, f.api)
			}
			if mode != "normal" {
				if len(api.posts) > 0 {
					t.Fatal("ineligible send")
				}
				return
			}
			if len(api.posts) != 1 || api.posts[0].Kind != "turn_completed" || api.posts[0].PairID != p.PairID {
				t.Fatal("wrong recipient or count", len(api.posts))
			}
			body := summaryPlaintext(t, p, api.posts[0])
			if body["session_id"] != audienceSession(p, e.logical()) || body["locator"] != nil || body["interaction"] != nil || body["summary"] != nil {
				t.Fatal("unexpected content or authority")
			}
			if _, _, _, err := applyActivity(f.ctx, s, Locator{InstallationID: p.InstallationID}, hook); err != nil {
				t.Fatal(err)
			}
			db, err := loadRuns(s)
			if err != nil || len(db.Intents) != 1 {
				t.Fatal("late hook should only reach the other Pair", len(db.Intents))
			}
			for _, i := range db.Intents {
				if i.PairID == p.PairID {
					t.Fatal("late hook doubled notification")
				}
				if body["sync_event_id"] != i.syncEventID(f.pair[1]) {
					t.Fatal("hook and observer identities do not match")
				}
			}
		})
	}
}

func TestExternalWaitLiveChecks(t *testing.T) {
	f := newWorkspaceFixture(t)
	g := f.srv.externalRecipients(f.ctx)[0]
	p := g.Pair
	api := f.interceptNotices(t)
	old := f.api.Client.Transport
	f.api.Client.Transport = releaseTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			caps := activityCaps(p)
			caps["workspace_requests_v1"] = true
			caps["policy"].(map[string]any)["needs_input"] = true
			data, _ := json.Marshal(caps)
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(data)))}, nil
		}
		return old.RoundTrip(r)
	})
	e := externalTestEvent()
	e.State = "waiting_input"
	hook := Activity{Agent: e.Agent, Session: e.Session, Instance: e.Session, Run: e.Run, State: "running", Occurrence: randomID(), CodexRoot: true}
	key := digest(hook.Run)
	initial, err := loadRuns(f.srv.store)
	if err != nil {
		t.Fatal(err)
	}
	initial.LastSourceOrder = 1
	initial.Runs[key] = StoredRun{Run: hook.Run, State: hook.State, LogicalSession: e.logical(), Revision: 1, SourceOrder: 1}
	if err = saveRuns(f.srv.store, initial); err != nil {
		t.Fatal(err)
	}
	check := 0
	e.Live = func(context.Context) bool { check++; return check != 2 }
	f.srv.sendExternal(f.ctx, f.api, g, e, e.logical(), nil)
	if len(api.posts) != 0 {
		t.Fatal("resolved wait notified")
	}
	for range 2 {
		f.srv.sendExternal(f.ctx, f.api, g, e, e.logical(), nil)
	}
	if len(api.posts) != 1 || api.posts[0].Kind != "needs_input" {
		t.Fatal("expected one active reminder", len(api.posts))
	}
	body := summaryPlaintext(t, p, api.posts[0])
	if body["sync_event_id"] != nil || body["workspace_request_id"] != audienceSession(p, e.logical()) || body["session_id"] != body["workspace_request_id"] || body["approval"] != nil || body["interaction"] != nil {
		t.Fatal("wait link must convey no authority")
	}
	db, err := loadRuns(f.srv.store)
	if db.Runs[key].SourceOrder != db.LastSourceOrder || db.LastSourceOrder <= 1 {
		t.Fatal("future completion would be older than observation")
	}
	hook.LogicalSession, hook.Reminder, hook.State = e.logical(), "needs_input", e.State
	if db.admitHook(p.PairID, hook, time.Now().Unix()) {
		t.Fatal("generic duplicate wait")
	}
	hook.Interaction = &InteractionHint{}
	if !db.admitHook(p.PairID, hook, time.Now().Unix()) {
		t.Fatal("late actionable request suppressed")
	}
	if err != nil || len(db.Intents) != 0 {
		t.Fatal("wait should not retry")
	}
}

func TestExternalWaitRetriesOnlyTheSameLiveNotification(t *testing.T) {
	for _, mode := range []string{"caps", "post", "resolved", "muted", "changed", "denied", "retry-after"} {
		t.Run(mode, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			g := f.srv.externalRecipients(f.ctx)[0]
			p := g.Pair
			api := f.interceptNotices(t)
			base := f.api.Client.Transport
			var reads int
			f.api.Client.Transport = releaseTransport(func(r *http.Request) (*http.Response, error) {
				if strings.HasSuffix(r.URL.Path, "/capabilities") {
					reads++
					if mode == "caps" && reads == 1 {
						return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("{}"))}, nil
					}
					c := activityCaps(p)
					c["workspace_requests_v1"] = true
					c["policy"].(map[string]any)["needs_input"] = mode != "muted" || reads == 1
					if mode == "changed" && reads > 1 {
						c["capability_generation"] = 2
					}
					data, _ := json.Marshal(c)
					return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
				}
				if strings.HasSuffix(r.URL.Path, "/events") && mode != "caps" {
					api.eventStatus = 200
					if len(api.posts) == 0 {
						api.eventStatus = 503
						f.denied.Store(mode == "denied")
					}
					res, err := base.RoundTrip(r)
					if mode == "retry-after" {
						res.Header.Set("Retry-After", "120")
					}
					return res, err
				}
				return base.RoundTrip(r)
			})
			e := externalTestEvent()
			e.State = "waiting_input"
			e.Live = func(context.Context) bool { return mode != "resolved" || len(api.posts) == 0 }
			f.srv.sendExternal(f.ctx, f.api, g, e, e.logical(), nil)
			want := 1
			if mode == "post" {
				want = 2
			}
			if len(api.posts) != want || want == 2 && api.posts[0] != api.posts[1] {
				t.Fatal("unexpected live notification attempts", len(api.posts))
			}
			db, err := loadRuns(f.srv.store)
			if err != nil || len(db.Intents) != 0 || db.LastSourceOrder != sourceOrderBase {
				t.Fatal("live retry created a second order or durable stale prompt", err)
			}
		})
	}
}

func TestExternalOpenCodeCorrelation(t *testing.T) {
	root, _ := workspaceProviderFixture(t)
	path := filepath.Join(root, "data/opencode/current.db")
	providerFixtureFile(t, path, "fixture")
	for _, state := range []string{"turn_completed", "waiting_approval", "waiting_input"} {
		var db RunStore
		e := externalEvent{Agent: "opencode", Session: "ses_test123", Storage: path, Run: "execution", State: state, EventID: "evt_123", RequestID: "req_123"}
		a := Activity{Agent: e.Agent, Run: "random-tui", LogicalSession: e.logical(), RequestID: e.RequestID, serverEvent: e.EventID, State: state, Reminder: "needs_input"}
		if !e.waiting() {
			a.Reminder = state
		}
		if !db.admitHook("pair", a, 100) {
			t.Fatal("hook rejected")
		}
		if e.waiting() {
			e.EventID = ""
		}
		if db.externalClaim("pair", e.identity(e.logical()), externalObserver, 3600, 101) {
			t.Fatal("duplicate", state)
		}
		e.EventID, e.RequestID = "evt_124", "req_124"
		if !db.externalClaim("pair", e.identity(e.logical()), externalObserver, 3600, 101) {
			t.Fatal("distinct occurrence lost", state)
		}
	}
}

func TestExternalClaudeTransitions(t *testing.T) {
	root, s := workspaceProviderFixture(t)
	id := newRuntimeUUID()
	dir := filepath.Join(root, "project")
	file := filepath.Join(root, "claude", "projects", "test", id+".jsonl")
	now := time.Now()
	header := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"message":{"content":"test"}}`, id, dir) + "\n"
	final := fmt.Sprintf(`{"type":"assistant","sessionId":%q,"uuid":"final-id","timestamp":%q,"message":{"stop_reason":"end_turn"}}`, id, now.UTC().Format(time.RFC3339Nano)) + "\n"
	providerFixtureFile(t, file, header+final)
	v := claudeSessionStatus{Kind: "background", StartedAt: now.UnixMilli() - 10000, SessionID: id, Cwd: dir, State: "done"}
	var previous map[string]claudeObservation
	var events []externalEvent
	poll := func() {
		previous = claudeChanges(t.Context(), s, agentLaunch{}, previous, map[string]claudeSessionStatus{id: v}, now.Unix(), func(e externalEvent) { events = append(events, e) })
	}
	poll()
	if len(events) != 0 {
		t.Fatal("replayed old idle")
	}
	v.State = "working"
	poll()
	v.State = "done"
	poll()
	poll()
	if len(events) != 1 || events[0].Run != "final-id" || events[0].logical() == "" {
		t.Fatal("missing verified completion", len(events))
	}
	for _, bad := range []string{strings.Replace(final, "end_turn", "tool_use", 1), strings.TrimSpace(final), strings.Replace(final, `"type"`, `"isSidechain":true,"type"`, 1), final + header} {
		if err := os.WriteFile(file, []byte(header+bad), 0600); err != nil {
			t.Fatal(err)
		}
		if claudeFinalTurn(file, id, now.Unix()) != "" {
			t.Fatal("unfinished turn")
		}
	}
	v.Kind, v.PID, v.Status, v.WaitingFor = "interactive", 5, "waiting", "permission prompt"
	if v.phase() != "waiting_approval" {
		t.Fatal("approval")
	}
	v.WaitingFor = "dialog open"
	if v.phase() != "" {
		t.Fatal("ambiguous prompt")
	}
}

func TestExternalRuntimeEnvironment(t *testing.T) {
	f := newWorkspaceFixture(t)
	for raw, want := range map[string]string{"other.db": "other.db", ":memory:": ":memory:", "../other.db": ":memory:", "/private/test.db": "/private/test.db"} {
		t.Setenv("OPENCODE_DB", raw)
		if !slices.Contains(runtimeEnvironment(f.srv.store), "OPENCODE_DB="+want) {
			t.Error("wrong database selection", raw)
		}
	}
}

func TestExternalDaemonClaudeNoHooks(t *testing.T) {
	f := newWorkspaceFixture(t)
	t.Setenv("XDG_STATE_HOME", filepath.Join(f.dir, ".local/state"))
	t.Setenv("OPENCODE_CONFIG_DIR", filepath.Join(f.dir, ".config/opencode"))
	id := newRuntimeUUID()
	agent := filepath.Join(f.dir, ".local/bin/claude")
	providerFixtureFile(t, agent, fmt.Sprintf(`#!/bin/sh
case "$*" in
  --version) echo '2.1.358 (Claude Code)' ;;
  'agents --json --all')
    if test -f "$HOME/seen"; then
      state=done
    else
      state=working
      touch "$HOME/seen"
    fi
    printf '[{"sessionId":"%s","kind":"background","cwd":"%%s","state":"%%s","startedAt":1234567890000}]\n' "$HOME" "$state" ;;
  *) exit 3 ;;
esac
`, id))
	if err := os.Chmod(agent, 0700); err != nil {
		t.Fatal(err)
	}
	if l, ok := conversationLauncher(t.Context(), "claude"); !ok || l.executable != agent {
		t.Fatal("missing trusted launcher outside PATH")
	}
	path := filepath.Join(f.dir, ".claude/projects/test", id+".jsonl")
	header := fmt.Sprintf("{\"type\":\"user\",\"sessionId\":%q,\"cwd\":%q,\"message\":{\"content\":\"test\"}}\n", id, f.dir)
	providerFixtureFile(t, path, header)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	wake, done := make(chan struct{}, 4), make(chan struct{})
	go func() { defer close(done); f.srv.watchExternal(ctx, wake) }()
	defer func() { cancel(); <-done }()
	for {
		if _, err := os.Stat(filepath.Join(f.dir, "seen")); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("daemon did not poll inventory")
		case <-time.After(50 * time.Millisecond):
		}
	}
	final := fmt.Sprintf(`{"type":"assistant","sessionId":%q,"uuid":"final-id","timestamp":%q,"message":{"stop_reason":"end_turn"}}`, id, time.Now().UTC().Format(time.RFC3339Nano))
	providerFixtureFile(t, path, header+final+"\n")
	for range 2 {
		select {
		case <-ctx.Done():
			t.Fatal("missing completion")
		case <-wake:
		}
	}
	cancel()
	<-done
	db, err := loadRuns(f.srv.store)
	if err != nil || len(db.Intents) != 2 {
		t.Fatal("wrong audience", err, len(db.Intents))
	}
	seen := map[string]bool{}
	for _, i := range db.Intents {
		if i.Workspace == nil || i.Workspace.External != "claude" || i.Kind != "turn_completed" || seen[i.PairID] {
			t.Fatal("wrong source or duplicate recipient")
		}
		seen[i.PairID] = true
	}
}

func TestExternalClaudeIdleBackoff(t *testing.T) {
	f := newWorkspaceFixture(t)
	root := filepath.Join(f.dir, ".claude")
	if err := os.MkdirAll(filepath.Join(root, "projects"), 0700); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(f.dir, "claude")
	providerFixtureFile(t, bin, "#!/bin/sh\necho x >> \"$HOME/probes\"\necho '[]'\n")
	if err := os.Chmod(bin, 0700); err != nil {
		t.Fatal(err)
	}
	p := claudePoller{launcher: agentLaunch{executable: bin, path: os.Getenv("PATH")}, expires: time.Now().Add(time.Minute)}
	check := func(expected int) {
		t.Helper()
		p.poll(t.Context(), f.srv.store, func(externalEvent) { t.Fatal("metadata generated a reminder") })
		b, err := os.ReadFile(filepath.Join(f.dir, "probes"))
		if err != nil || len(b) != 2*expected || time.Until(p.next) < time.Minute {
			t.Fatal("unexpected idle probe count or delay", err, len(b))
		}
	}
	check(1)
	check(1)
	if err := os.Mkdir(filepath.Join(root, "sessions"), 0700); err != nil {
		t.Fatal(err)
	}
	check(2)
}

func TestExternalEligibility(t *testing.T) {
	f := newWorkspaceFixture(t)
	s, r := f.srv.store, f.srv.runtime
	for agent, data := range map[string]string{"codex": "[features]\nhooks=false\n", "claude": `{"disableAllHooks":true}`} {
		if !externalEnabled(s, agent) {
			t.Fatal("clean agent disabled", agent)
		}
		path, err := configPath(agent)
		if err != nil {
			t.Fatal(err)
		}
		providerFixtureFile(t, path, data)
		if externalEnabled(s, agent) {
			t.Fatal("ignored local policy", agent)
		}
	}
	if err := setIntegrationOptOut(t.Context(), s, "opencode", true); err != nil {
		t.Fatal(err)
	}
	if externalEnabled(s, "opencode") {
		t.Fatal("ignored explicit opt-out")
	}
	for id, grant := range r.Grants {
		grant.Confirmed = false
		r.Grants[id] = grant
	}
	if err := saveRuntimeRecord(s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	if len(f.srv.externalRecipients(f.ctx)) != 0 {
		t.Fatal("unconfirmed pairing enabled observers")
	}
}

func TestExternalClaudeSupersededPrompt(t *testing.T) {
	f := newWorkspaceFixture(t)
	s := f.srv.store
	e := externalEvent{Agent: "claude", State: "turn_completed", EventID: "hook-cycle", Session: newRuntimeUUID(), Run: randomID()}
	e.Storage = filepath.Join(f.dir, ".claude", "projects", "fixture", e.Session+".jsonl")
	providerFixtureFile(t, e.Storage, "{}\n")
	key, err := claudeCycleKey(e.Session, e.Storage)
	if err != nil {
		t.Fatal(err)
	}
	g := f.srv.externalRecipients(f.ctx)[0]
	wake := make(chan struct{}, 2)
	for i, cycle := range []string{randomID(), e.Run} {
		if err := saveClaudeCycles(s, map[string]claudeCycle{key: {Cycle: cycle, StopID: randomID(), Updated: time.Now().Unix()}}); err != nil {
			t.Fatal(err)
		}
		f.srv.sendExternal(f.ctx, f.api, g, e, e.logical(), wake)
		if len(wake) != i {
			t.Fatal("wrong cycle admitted", i, len(wake))
		}
	}
}
