package cli

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Exercise the real daemon entry point. No relay enrollment or new Hook is
// available to rescue the event after the original HTTPS request fails.
func TestRuntimeAgentRecoveryWithoutRelay(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var posts atomic.Int32
	received := make(chan Envelope, 2)
	sender := testPair("", "")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// The independent retirement check may still be offline when
		// notification delivery recovers.
		if req.Method == "GET" && req.URL.Path == "/v1/pairs/"+sender.PairID && req.Header.Get("Authorization") == "Bearer "+sender.SendToken {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var e Envelope
		if req.Method != "POST" || json.NewDecoder(req.Body).Decode(&e) != nil {
			t.Error("unexpected request")
			w.WriteHeader(400)
			return
		}
		if posts.Add(1) == 1 {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(503)
			printJSON(w, map[string]string{"error": "unavailable"})
			return
		}
		received <- e
		printJSON(w, map[string]any{"event_id": e.EventID, "state": "accepted", "outbox_handoff": true})
	}))
	defer server.Close()
	s, q, _ := runtimeFixture(t, server.URL)
	cert := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", cert)
	t.Setenv("GODEBUG", "x509sslcertoverrideplatform=1")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	p := testPair(q.InstallationID, server.URL+"/")
	if err := s.savePair(ctx, p); err != nil {
		t.Fatal(err)
	}
	l := fixtureLocator()
	l.InstallationID = q.InstallationID
	d, err := enqueueDelivery(ctx, s, p, "turn_completed", "offline", l, "claude")
	if err != nil {
		t.Fatal(err)
	}
	api := API{server.Client()}
	if _, err := deliverOne(ctx, s, api, d); err == nil {
		t.Fatal("expected temporary failure")
	}
	r, err := readRuntimeRecord(s, digest(q.APIURL))
	if err != nil {
		t.Fatal(err)
	}
	recoverAgentNotifications(ctx, s, r, api)
	if posts.Load() != 1 {
		t.Fatal("recovery ignored Retry-After")
	}
	_, err = updateDelivery(ctx, s, d.PairID, d.EventID, func(current *delivery) error {
		if current.Next < time.Now().Unix()+110 {
			t.Fatal("cooldown missing")
		}
		current.Next = time.Now().Unix() - 1
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manageRuntime(ctx, s, "start", q, true); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := manageRuntime(stop, s, "stop", q, true); err != nil {
			t.Error(err)
		}
	}()
	select {
	case got := <-received:
		if got != *d.Envelope {
			t.Fatal("retry changed sealed event")
		}
	case <-ctx.Done():
		t.Fatal("idle daemon did not deliver due event")
	}
	for {
		sh, err := s.loadShard(deliveryKey(d.PairID, d.EventID))
		got := sh.Records[deliveryKey(d.PairID, d.EventID)]
		if err == nil && got.State == "handed_off" && got.Posts == 2 {
			break
		}
		if !sleepRuntime(ctx, 20*time.Millisecond) {
			t.Fatal("service handoff not saved")
		}
	}
}

func TestRuntimeAgentRecoveryWakeAndScope(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var online atomic.Bool
	first := make(chan struct{}, 1)
	received := make(chan Envelope, 4)
	var p Pair
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !strings.Contains(req.URL.Path, "/"+p.PairID+"/") {
			t.Error("foreign pair request")
			w.WriteHeader(400)
			return
		}
		if req.Method == "GET" {
			if !online.Load() {
				w.WriteHeader(503)
				printJSON(w, map[string]string{"error": "offline"})
				select {
				case first <- struct{}{}:
				default:
				}
				return
			}
			printJSON(w, activityCaps(p))
			return
		}
		var e Envelope
		if json.NewDecoder(req.Body).Decode(&e) != nil || e.V != 2 || e.Kind == "test" {
			t.Error("unexpected notification")
			w.WriteHeader(400)
			return
		}
		received <- e
		printJSON(w, map[string]any{"v": 2, "event_id": e.EventID, "state": "accepted", "outbox_handoff": true})
	}))
	defer server.Close()
	s, q, _ := runtimeFixture(t, server.URL)
	r, err := readRuntimeRecord(s, digest(q.APIURL))
	if err != nil {
		t.Fatal(err)
	}
	p = testPair(q.InstallationID, server.URL)
	l := fixtureLocator()
	l.InstallationID = q.InstallationID
	foreign := testPair(q.InstallationID, "https://other.invalid")
	foreign.PairID = randomID()
	wrong := testPair(randomID(), server.URL)
	wrong.PairID = randomID()
	review := testPair(q.InstallationID, server.URL)
	review.PairID, review.Status = randomID(), "review_required"
	for _, pair := range []Pair{p, foreign, wrong, review} {
		if err := s.savePair(ctx, pair); err != nil {
			t.Fatal(err)
		}
		kind := "turn_completed"
		if pair == p {
			kind = "test"
		}
		if _, err := enqueueDelivery(ctx, s, pair, kind, randomID(), l, "claude"); err != nil {
			t.Fatal(err)
		}
	}
	for _, state := range []string{"running", "turn_completed"} {
		a := Activity{Agent: "codex", Session: "session", Instance: "instance", Run: state, Occurrence: state, State: state}
		if state == "turn_completed" {
			a.Reminder = state
		}
		if _, _, _, err := applyActivity(ctx, s, l, a); err != nil {
			t.Fatal(err)
		}
	}
	wake := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runRuntimeAgentRecovery(ctx, s, r, API{server.Client()}, wake)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-first:
		online.Store(true)
		wake <- struct{}{}
	case <-ctx.Done():
		t.Fatal("no capabilities request")
	}
	seen := map[string]bool{}
	for range 2 {
		select {
		case e := <-received:
			seen[e.Kind] = true
		case <-ctx.Done():
			t.Fatal("wake did not recover intent and snapshot")
		}
	}
	if !seen["turn_completed"] || !seen["state"] {
		t.Fatal("missing state or completion")
	}
	// Wait for the last state receipt to be persisted.
	for {
		db, err := loadRuns(s)
		if err == nil && len(db.Intents) == 2 {
			for _, intent := range db.Intents {
				if intent.PairID != foreign.PairID {
					t.Fatal("scope mismatch")
				}
			}
			break
		}
		if !sleepRuntime(ctx, 20*time.Millisecond) {
			t.Fatal("foreign intent consumed or local intent left pending")
		}
	}
	records, err := outboxRecords(ctx, s, "", false)
	if err != nil || len(records) != 5 {
		t.Fatal("unexpected outbox", len(records), err)
	}
	for _, d := range records {
		if d.PairID != p.PairID || d.Kind == "test" {
			if d.State != "pending" || d.Posts != 0 {
				t.Fatal("unrelated event claimed")
			}
		}
	}
}

func TestRuntimeAgentRecoveryStopDuringCapabilities(t *testing.T) {
	var s Store
	var r runtimeRecord
	var stopped atomic.Bool
	var gets, posts atomic.Int32
	var expiry atomic.Int64
	var p Pair
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "GET" {
			if gets.Add(1) == 1 {
				next := r
				next.ManualStop = true
				if err := saveRuntimeRecord(s, digest(r.APIURL), next); err != nil {
					t.Error(err)
				}
				stopped.Store(true)
			}
			printJSON(w, activityCaps(p))
			return
		}
		var e Envelope
		if json.NewDecoder(req.Body).Decode(&e) != nil || e.V != 2 || e.ExpiresAt != expiry.Load() {
			t.Error("recovery changed expiry")
		}
		posts.Add(1)
		printJSON(w, map[string]any{"event_id": e.EventID, "state": "apns_accepted"})
	}))
	defer server.Close()
	store, q, _ := runtimeFixture(t, server.URL)
	s = store
	original, err := readRuntimeRecord(s, digest(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	r = original
	p = testPair(q.InstallationID, server.URL)
	if err := s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	l := fixtureLocator()
	l.InstallationID = q.InstallationID
	a := Activity{Agent: "codex", Session: "session", Instance: "instance", Run: "run", Occurrence: "done", State: "turn_completed", Reminder: "turn_completed"}
	if _, _, _, err := applyActivity(t.Context(), s, l, a); err != nil {
		t.Fatal(err)
	}
	db, err := loadRuns(s)
	if err != nil || len(db.Intents) != 1 {
		t.Fatal("intent admission failed", err)
	}
	expiry.Store(time.Now().Unix() + 200)
	for key, intent := range db.Intents {
		intent.ExpiresAt = expiry.Load()
		db.Intents[key] = intent
	}
	if err := saveRuns(s, db); err != nil {
		t.Fatal(err)
	}
	api := API{server.Client()}
	recoverAgentNotifications(t.Context(), s, r, api)
	recoverAgentNotifications(t.Context(), s, r, api)
	db, err = loadRuns(s)
	if err != nil || len(db.Intents) != 1 || !stopped.Load() || posts.Load() != 0 || gets.Load() != 1 {
		t.Fatal("manual stop failed to fence previous pass", err)
	}
	restarted := r
	restarted.Epoch = newRuntimeUUID()
	if err := saveRuntimeRecord(s, digest(server.URL), restarted); err != nil {
		t.Fatal(err)
	}
	recoverAgentNotifications(t.Context(), s, r, api)
	if posts.Load() != 0 {
		t.Fatal("stale epoch resumed work")
	}
	recoverAgentNotifications(t.Context(), s, restarted, api)
	if posts.Load() != 1 {
		t.Fatal("current epoch failed to resume intent")
	}
}
