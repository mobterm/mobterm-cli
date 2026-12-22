package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type workspaceNoticeAPI struct {
	capabilityStatus, eventStatus                 int
	retryAfter                                    string
	disabled, grantUnavailable, capabilityChanged bool
	posts                                         []Envelope
	queries                                       int
}

func (f *workspaceFixture) interceptNotices(t *testing.T) *workspaceNoticeAPI {
	t.Helper()
	mock := &workspaceNoticeAPI{capabilityStatus: 200, eventStatus: 200}
	previous := f.api.Client.Transport
	f.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		var value any
		var status int
		header := make(http.Header)
		switch {
		case mock.grantUnavailable && strings.Contains(req.URL.Path, "/grants/"):
			status, value = 503, map[string]any{"error": "unavailable"}
		case strings.HasSuffix(req.URL.Path, "/capabilities"):
			mock.queries++
			p := f.pair[0]
			if strings.Contains(req.URL.Path, f.pair[1].PairID) {
				p = f.pair[1]
			}
			caps := activityCaps(p)
			caps["notifications_enabled"], caps["unbound_completions_v1"] = !mock.disabled, true
			if mock.capabilityChanged {
				caps["capability_generation"] = 2
			}
			status, value = mock.capabilityStatus, caps
			if status != 200 {
				value = map[string]any{"error": "unavailable"}
				if mock.retryAfter != "" {
					header.Set("Retry-After", mock.retryAfter)
				}
			}
		case strings.HasSuffix(req.URL.Path, "/events"):
			var e Envelope
			if req.Method != "POST" || json.NewDecoder(req.Body).Decode(&e) != nil {
				t.Error("invalid reminder")
			}
			mock.posts = append(mock.posts, e)
			status = mock.eventStatus
			value = map[string]any{"event_id": e.EventID, "state": "accepted", "outbox_handoff": true}
			if status == 503 {
				value = map[string]any{"error": "unavailable"}
			}
			if status == 410 {
				value = map[string]any{"event_id": e.EventID, "state": "permanent_failed", "error": "event_dismissed"}
			}
		default:
			return previous.RoundTrip(req)
		}
		data, _ := json.Marshal(value)
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(bytes.NewReader(data))}, nil
	})
	return mock
}

func (f *workspaceFixture) completedSession(t *testing.T) (workspaceQueued, workspaceSession) {
	t.Helper()
	q := f.frame("create", nil)
	ctx, err := f.srv.localWorkspaceGate(f.ctx, q, "send")
	if err != nil {
		t.Fatal(err)
	}
	input := workspaceQueued{q: q, gate: *ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)}
	row := &workspaceRow{Project: conversationWorkspace(f.dir), Session: workspaceSession{ID: digest("workspace-completion"), Agent: "codex", Source: "managed", State: "idle", Updated: time.Now().Unix(), Directory: f.dir, Title: "Test", Summary: "Finished"}}
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	idx.Rows[row.Session.ID] = row
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	return input, row.public(f.pair[0])
}

func (f *workspaceFixture) muteSession(t *testing.T, session workspaceSession) {
	t.Helper()
	q := f.frame("mute", &session)
	on := true
	q.Enabled = &on
	if out := f.call(t, "send", q); out.Session == nil || !out.Session.Muted {
		t.Fatal("mute failed", out.Error)
	}
}

func TestAgentWorkspaceCompletionRecoversCapabilityFailure(t *testing.T) {
	for _, change := range []string{"online", "muted", "disabled", "retry-after", "grant-lost", "grant-unavailable", "grant-changed", "no-decoder"} {
		t.Run(change, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			input, w := f.completedSession(t)
			api := f.interceptNotices(t)
			api.capabilityStatus = 503
			api.grantUnavailable = change == "grant-unavailable"
			if change == "retry-after" {
				api.retryAfter = "90"
			}
			f.srv.notifyWorkspaceTurn(f.api, input, w)
			event := digest(strings.Join([]string{"agent-workspace", input.q.Pair, input.q.Operation}, "\x00"))
			db, err := loadRuns(f.srv.store)
			intent, ok := db.Intents[event]
			if err != nil || !ok || len(api.posts) != 0 || intent.Envelope != nil || intent.Workspace == nil || intent.ExpiresAt != intent.Payload.OccurredAt+3600 || intent.Payload.Source == nil || intent.Payload.Source.Session != w.NotificationSession {
				t.Fatal("original intent missing or already posted", err)
			}
			api.capabilityStatus = 200
			switch change {
			case "grant-unavailable":
				if api.queries != 0 {
					t.Fatal("queried Pair capabilities without grant")
				}
				api.grantUnavailable = false
			case "grant-changed":
				r := f.srv.runtime
				grant := r.Grants[input.q.Pair]
				grant.Generation++
				r.Grants[input.q.Pair] = grant
				if err := saveRuntimeRecord(f.srv.store, digest(r.APIURL), r); err != nil {
					t.Fatal(err)
				}
			case "no-decoder":
				api.capabilityStatus = 404
			case "disabled":
				api.disabled = true
			case "muted":
				f.muteSession(t, w)
			case "grant-lost":
				f.denied.Store(true)
			}
			recoverAgentNotifications(f.ctx, f.srv.store, f.srv.runtime, f.api)
			recoverAgentNotifications(f.ctx, f.srv.store, f.srv.runtime, f.api)
			db, err = loadRuns(f.srv.store)
			if err != nil {
				t.Fatal(err)
			}
			if change == "retry-after" {
				if api.queries != 1 || len(api.posts) != 0 || db.Intents[event].RetryAt < time.Now().Unix()+80 {
					t.Fatal("retry-after ignored")
				}
				return
			}
			if len(db.Intents) != 0 {
				t.Fatal("delivery not settled")
			}
			if change != "online" && change != "grant-unavailable" {
				if len(api.posts) != 0 {
					t.Fatal("sent after eligibility was withdrawn")
				}
				return
			}
			if len(api.posts) != 1 || api.posts[0].EventID != event || api.posts[0].PairID != input.q.Pair || api.posts[0].StreamID != intent.Payload.StreamID || api.posts[0].ExpiresAt != intent.ExpiresAt {
				t.Fatal("recovery changed event identity or did not deliver exactly once")
			}
			payload := summaryPlaintext(t, f.pair[0], api.posts[0])
			if payload["summary"] != "Finished" || payload["run_id"] != input.q.Operation || payload["session_id"] != w.ID {
				t.Fatal("completion changed")
			}
		})
	}
}

func TestAgentWorkspaceCompletionRechecksBeforeOutboxRetry(t *testing.T) {
	for _, change := range []string{"online", "muted", "disabled", "grant-lost", "dismissed", "capability-changed", "restart-before-post"} {
		t.Run(change, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			input, w := f.completedSession(t)
			api := f.interceptNotices(t)
			api.eventStatus = 503
			f.srv.notifyWorkspaceTurn(f.api, input, w)
			if len(api.posts) != 1 {
				t.Fatal("initial send missing")
			}
			e := api.posts[0]
			api.eventStatus = 200
			switch change {
			case "muted":
				f.muteSession(t, w)
			case "disabled", "restart-before-post":
				api.disabled = true
			case "capability-changed":
				api.capabilityChanged = true
			case "grant-lost":
				f.denied.Store(true)
			case "dismissed":
				api.eventStatus = 410
			}
			if _, err := updateDelivery(f.ctx, f.srv.store, e.PairID, e.EventID, func(d *delivery) error {
				d.Next = 0
				if change == "restart-before-post" {
					d.Posts = 0
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			recoverAgentNotifications(f.ctx, f.srv.store, f.srv.runtime, f.api)
			records, err := outboxRecords(f.ctx, f.srv.store, e.PairID, false)
			if err != nil || len(records) != 1 || records[0].Envelope != nil {
				t.Fatal("outbox did not settle", err)
			}
			if change == "online" || change == "dismissed" {
				if len(api.posts) != 2 || api.posts[1] != e {
					t.Fatal("retry did not preserve ciphertext")
				}
				if change == "dismissed" {
					if records[0].State != "permanent_failed" || records[0].Error != "event_dismissed" {
						t.Fatal("dismissed event still pending")
					}
					if _, err := replyPair(f.srv.store, e.PairID); err != nil {
						t.Fatal("event dismissal retired Pair")
					}
				}
			} else if len(api.posts) != 1 || records[0].State != "disabled" {
				t.Fatal("sent after authorization changed")
			}
		})
	}
}

func TestAgentWorkspaceExternalSessionMute(t *testing.T) {
	for _, phase := range []string{"admission", "sealed", "capabilities-unavailable"} {
		t.Run(phase, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			id := newRuntimeUUID()
			file := filepath.Join(f.dir, ".pi", "agent", "sessions", "demo", id+".jsonl")
			raw, _ := json.Marshal(map[string]any{"type": "session", "id": id, "cwd": f.dir})
			providerFixtureFile(t, file, string(raw)+"\n")
			l, a := f.registerHost(t, "pi", file, id)
			list := f.call(t, "inspect", f.frame("list", nil))
			if len(list.Sessions) != 1 || list.Sessions[0].NotificationSession != audienceSession(f.pair[0], a.LogicalSession) {
				t.Fatal("no exact workspace source")
			}
			api := f.interceptNotices(t)
			a.State, a.Reminder = "turn_completed", "turn_completed"
			if phase == "admission" {
				f.muteSession(t, list.Sessions[0])
			} else {
				api.eventStatus = 503
			}
			if phase == "capabilities-unavailable" {
				api.capabilityStatus = 404
			}
			err := publishActivity(f.ctx, f.srv.store, f.api, l, a)
			if phase == "admission" {
				if err != nil || len(api.posts) != 0 || api.queries != 0 {
					t.Fatal("admitted a muted event", err)
				}
				return
			}
			if phase == "capabilities-unavailable" {
				if err == nil || len(api.posts) != 0 {
					t.Fatal("sent without v2 capabilities", err)
				}
				f.muteSession(t, list.Sessions[0])
				api.capabilityStatus, api.eventStatus = 200, 200
				recoverAgentNotifications(f.ctx, f.srv.store, f.srv.runtime, f.api)
				if len(api.posts) != 0 {
					t.Fatal("sent a muted hook after capabilities recovered")
				}
				return
			}
			if len(api.posts) != 2 {
				t.Fatal("two active Pairs expected", len(api.posts), err)
			}
			for _, e := range api.posts {
				if _, err := updateDelivery(f.ctx, f.srv.store, e.PairID, e.EventID, func(d *delivery) error { d.Next = 0; return nil }); err != nil {
					t.Fatal(err)
				}
			}
			f.muteSession(t, list.Sessions[0])
			api.eventStatus = 200
			recoverAgentNotifications(f.ctx, f.srv.store, f.srv.runtime, f.api)
			records, err := outboxRecords(f.ctx, f.srv.store, "", false)
			if err != nil || len(api.posts) != 2 || len(records) != 2 {
				t.Fatal("retried a muted hook", err)
			}
			for _, d := range records {
				if d.State != "disabled" || d.Envelope != nil {
					t.Fatal("muted hook still pending")
				}
			}
		})
	}
}
