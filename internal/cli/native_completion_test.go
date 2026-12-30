package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNativeCompletionNegotiation(t *testing.T) {
	for _, agent := range []string{"pi", "opencode", "claude"} {
		t.Run(agent, func(t *testing.T) {
			ctx := t.Context()
			s := testStore(t)
			id, err := s.installation()
			if err != nil {
				t.Fatal(err)
			}
			old, current := testPair(id, ""), testPair(id, "")
			current.PairID = randomID()
			var firstInboxReady atomic.Bool
			events := make(chan Envelope, 2)
			relay := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/capabilities") {
					caps := activityCaps(old)
					if strings.Contains(r.URL.Path, current.PairID) {
						caps = activityCaps(current)
						caps["unbound_completions_v1"] = firstInboxReady.Load()
						if !firstInboxReady.Load() {
							caps["enabled"], caps["inbox"], caps["states"] = false, false, false
							caps["capability_generation"] = 0
						}
					}
					printJSON(w, caps)
					return
				}
				var envelope Envelope
				if !strings.HasSuffix(r.URL.Path, "/events") || json.NewDecoder(r.Body).Decode(&envelope) != nil {
					t.Error("unexpected operation")
					http.NotFound(w, r)
					return
				}
				events <- envelope
				printJSON(w, map[string]any{"v": 2, "event_id": envelope.EventID, "state": "accepted", "outbox_handoff": true})
			}))
			defer relay.Close()
			old.APIURL, current.APIURL = relay.URL, relay.URL
			for _, pair := range []Pair{old, current} {
				if err := s.savePair(ctx, pair); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(t.TempDir(), "synthetic")
			if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			target := Locator{InstallationID: id}
			if target.validate() == nil {
				t.Fatal("installation is not a navigation target")
			}
			a := Activity{Agent: agent, Session: randomID(), Run: randomID(), Instance: randomID(), Occurrence: digest(randomID()), NativeStorage: path, State: "turn_completed", Reminder: "turn_completed"}
			if err := a.identifySession(); err != nil {
				t.Fatal(err)
			}
			input := activityInput{NotificationType: "idle_prompt", Event: map[string]string{"pi": "agent_settled", "opencode": "session.execution.succeeded"}[agent]}
			if err := observeNativeSession(ctx, s, API{relay.Client()}, target, a, input); err != nil {
				t.Fatal(err)
			}
			pending, err := loadRuns(s)
			if err != nil || len(pending.Intents) != 1 || len(events) != 0 {
				t.Fatal("only the Pair awaiting initial inbox enrollment should survive", err)
			}
			firstInboxReady.Store(true)
			if err := flushRunIntents(ctx, s, API{relay.Client()}, false); err != nil {
				t.Fatal(err)
			}
			if len(events) != 1 {
				t.Fatal("expected one opted-in Pair only", len(events))
			}
			event := <-events
			if event.PairID != current.PairID || event.V != 2 || event.Kind != "turn_completed" {
				t.Fatal("wrong delivery")
			}
			payload := summaryPlaintext(t, current, event)
			if payload["agent"] != agent || payload["locator"] != nil || payload["installation_id"] != id || payload["source"] == nil {
				t.Fatal("invalid completion payload")
			}
			records, err := outboxRecords(ctx, s, current.PairID, false)
			if err != nil || len(records) != 1 || records[0].Navigation != nil || records[0].Reply == nil || records[0].Reply.Agent != agent || records[0].Reply.Envelope != envelopeBodyDigest(event) {
				t.Fatal("incorrect native source", err)
			}
			original := replyRecord{LogicalSession: a.LogicalSession, Locator: target, Cursor: a.Occurrence}
			if replyCursorReason(s, original) != "" {
				t.Fatal("source never became current")
			}
			a.State, a.Reminder, a.Run, a.Occurrence = "starting", "", randomID(), digest(randomID())
			if err := observeNativeSession(ctx, s, API{}, target, a, activityInput{}); err != nil || replyCursorReason(s, original) != "source_changed" {
				t.Fatal("new input left a stale reply source", err)
			}
			db, err := loadRuns(s)
			if err != nil || len(db.Intents) != 0 {
				t.Fatal("unnegotiated event persisted", err)
			}
		})
	}
}

func TestNativeCompletionRecoveryAfterInitialEnrollment(t *testing.T) {
	for _, mode := range []string{"ready-too-late", "replaced", "network-only"} {
		t.Run(mode, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			api := f.interceptNotices(t)
			api.enrolling = mode != "network-only"
			if !api.enrolling {
				api.capabilityStatus = 503
			}
			path := filepath.Join(f.dir, "native-session")
			if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
			a := Activity{Agent: "pi", Session: randomID(), Run: randomID(), Instance: randomID(),
				Occurrence: digest(randomID()), NativeStorage: path, State: "turn_completed", Reminder: "turn_completed"}
			if err := a.identifySession(); err != nil {
				t.Fatal(err)
			}
			s := f.srv.store
			target := Locator{InstallationID: f.pair[0].InstallationID}
			err := observeNativeSession(f.ctx, s, f.api, target, a, activityInput{Event: "agent_settled"})
			if (err != nil) != (mode == "network-only") {
				t.Fatal("unexpected first capability check", err)
			}
			db, err := loadRuns(s)
			if err != nil || len(db.Intents) != len(f.pair) || len(api.posts) != 0 {
				t.Fatal("expected pending native reminders", err)
			}
			if mode != "replaced" {
				for key, intent := range db.Intents {
					intent.Payload.OccurredAt -= 120
					intent.ExpiresAt -= 120
					db.Intents[key] = intent
				}
				if err := saveRuns(s, db); err != nil {
					t.Fatal(err)
				}
			}
			api.enrolling, api.capabilityStatus, api.capabilityChanged = false, 200, mode == "replaced"
			recoverAgentNotifications(f.ctx, s, f.srv.runtime, f.api)
			db, err = loadRuns(s)
			want := 0
			if mode == "network-only" {
				want = len(f.pair)
			}
			if err != nil || len(db.Intents) != 0 || len(api.posts) != want {
				t.Fatal("native enrollment recovery", err, len(db.Intents), len(api.posts))
			}
		})
	}
}

func TestNativeCompletionRequiresStrongSource(t *testing.T) {
	s := testStore(t)
	l := Locator{InstallationID: randomID()}
	f := replyWaitInput{Session: "s", Instance: "i", Version: "1.6.0", Run: "r", Event: "e", Expires: time.Now().Unix() + 15}
	if _, err := replyRegistration(s, "pi", f, l, true); err == nil || err.Error() != "reply_opportunity_unavailable" {
		t.Fatal("missing storage accepted", err)
	}
	f.Storage = filepath.Join(t.TempDir(), "session")
	if _, err := replyRegistration(s, "pi", f, l, false); err == nil || err.Error() != "reply_opportunity_unavailable" {
		t.Fatal("legacy waiter accepted", err)
	}
	if _, err := replyRegistration(s, "pi", f, l, true); err == nil || err.Error() != "native_storage_unconfirmed" {
		t.Fatal("invalid storage accepted", err)
	}
	for _, key := range []string{"TMUX", "TMUX_PANE", "HERDR_PANE_ID", "HERDR_SOCKET_PATH", "HERDR_SESSION"} {
		t.Setenv(key, "")
	}
	for _, key := range []string{"TMUX", "TMUX_PANE", "HERDR_PANE_ID", "HERDR_SOCKET_PATH", "HERDR_SESSION"} {
		t.Setenv(key, "invalid/context")
		if _, err := captureNativeContext(t.Context(), l.InstallationID, "pi"); err == nil {
			t.Fatal("invalid mux silently downgraded to shell", key)
		}
		t.Setenv(key, "")
	}
}
