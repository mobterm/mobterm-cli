package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestQuickJobRecoversUnqueuedCompletion(t *testing.T) {
	for _, trigger := range []string{"flush", "runtime", "reopened", "legacy_submit_reopened"} {
		t.Run(trigger, func(t *testing.T) {
			s := testStore(t)
			t.Setenv("MOBTERM_CONFIG_DIR", s.Dir)
			id, err := s.installation()
			if err != nil {
				t.Fatal(err)
			}
			pair := testPair(id, "")
			var checks, posts, receiptReads atomic.Int32
			var online atomic.Bool
			received := make(chan Envelope, 2)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == "GET" && r.URL.Path == "/v2/pairs/"+pair.PairID+"/capabilities":
					first := checks.Add(1) == 1
					// An older submitter supplies no generations. Its compatible
					// worker snapshots the active policy before admitting the job.
					submitting := trigger == "legacy_submit_reopened" && first
					if !submitting && !online.Load() {
						http.Error(w, "gateway timeout", http.StatusGatewayTimeout)
						return
					}
					policy := quickCommandTestPolicy(QuickCommandCompletion{InstallationID: id, OccurredAt: time.Now().Unix()}, pair.PairID)
					if online.Load() && strings.HasSuffix(trigger, "reopened") {
						policy.PolicyGeneration++
					}
					printJSON(w, policy)
				case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/v1/pairs/"+pair.PairID+"/events/"):
					receiptReads.Add(1)
					printJSON(w, map[string]any{"event_id": path.Base(r.URL.Path), "state": "accepted", "outbox_handoff": true})
				case r.Method == "POST" && r.URL.Path == "/v2/pairs/"+pair.PairID+"/events":
					var e Envelope
					if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
						t.Error(err)
						return
					}
					posts.Add(1)
					received <- e
					printJSON(w, map[string]any{"event_id": e.EventID, "state": "accepted", "outbox_handoff": true})
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
			}))
			defer api.Close()
			pair.APIURL = api.URL
			if err := s.savePair(t.Context(), pair); err != nil {
				t.Fatal(err)
			}
			t.Chdir(t.TempDir())
			q := quickTestStart(pair, 302, "printf x >> count; printf original")
			startupReads := int32(1)
			if trigger == "legacy_submit_reopened" {
				startupReads++ // One verified submission read, then the completion timeout.
			} else {
				q.NotificationAuthority = &quickNotificationAuthority{api.URL, 1, 1}
				q.RequestDigest = q.digest()
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			if reply, err := handoffQuickJob(t.Context(), exe, q); err != nil || reply.State != "accepted" {
				t.Fatal(reply.State, err)
			}
			job := waitQuickJob(t, s, q)
			if job.Notification == nil || job.Delivery != "policy_unavailable" || checks.Load() != startupReads {
				t.Fatal("completion intent lost", job.Delivery, checks.Load())
			}
			records, err := outboxRecords(t.Context(), s, pair.PairID, false)
			if err != nil || len(records) != 0 {
				t.Fatal("unexpected early envelope", err)
			}
			online.Store(true)
			if status, err := quickStatus(t.Context(), s, q.quickResultIdentity, false); err != nil || status.State != "succeeded" || checks.Load() != startupReads {
				t.Fatal("status performed recovery", err)
			}
			outboxCommand := func(args ...string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), exe, append([]string{"outbox"}, args...)...)
				if raw, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("outbox %v: %v: %.500s", args, err, raw)
				}
			}
			if strings.HasSuffix(trigger, "reopened") {
				outboxCommand("flush", "--json", "--pair", pair.PairID)
				r, err := getQuickJob(s, q.quickResultIdentity)
				records, boxErr := outboxRecords(t.Context(), s, pair.PairID, false)
				if err != nil || boxErr != nil || r.Delivery != "disabled" || len(records) != 0 || posts.Load() != 0 || checks.Load() != startupReads+1 {
					t.Fatal("old grant survived a shared gate reopening", r.Delivery, err, boxErr)
				}
				return
			}
			if trigger == "flush" {
				for _, args := range [][]string{{"refresh", "--json"}, {"refresh", "--json", "--pair", pair.PairID}} {
					outboxCommand(args...)
					records, err := outboxRecords(t.Context(), s, pair.PairID, false)
					if err != nil || len(records) != 0 || checks.Load() != startupReads || posts.Load() != 0 {
						t.Fatal("receipt refresh started notification recovery", args, err)
					}
				}
				outboxCommand("flush", "--json", "--pair", "other_pair_fixture_00")
				outboxCommand("flush", "--json")
				for _, args := range [][]string{{"refresh", "--json", "--pair", pair.PairID}, {"refresh", "--json"}} {
					outboxCommand(args...)
				}
				if receiptReads.Load() != 2 {
					t.Fatal("did not refresh the handed-off receipt")
				}
			} else {
				for _, other := range []runtimeRecord{{APIURL: "https://other.invalid", Installation: id}, {APIURL: api.URL, Installation: "other_installation_00"}} {
					if err := recoverQuickJobs(t.Context(), s, API{api.Client()}, "", &other); err != nil || checks.Load() != 1 {
						t.Fatal("cross-scope recovery", err)
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() {
					defer close(done)
					runRuntimeQuickCompletions(ctx, s, runtimeRecord{APIURL: api.URL, Installation: id})
				}()
				defer func() { cancel(); <-done }()
				for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
					r, _ := getQuickJob(s, q.quickResultIdentity)
					if r.Delivery == "api_handoff" {
						break
					}
				}
			}
			records, err = outboxRecords(t.Context(), s, pair.PairID, false)
			if err != nil || len(records) != 1 || records[0].State != "handed_off" || posts.Load() != 1 || checks.Load() != 2 {
				t.Fatal("handoff", err, checks.Load(), posts.Load())
			}
			e := <-received
			if e.EventID != q.EventID || e.PairID != q.PairID || e.ExpiresAt != job.OccurredAt+3600 || e.QuickPolicyGeneration != 1 || e.QuickCapabilityGeneration != 1 {
				t.Fatal("different notification")
			}
			if b, err := os.ReadFile("count"); err != nil || string(b) != "x" {
				t.Fatal("command repeated")
			}
			out, err := readQuickResult(t.Context(), s, bytes.NewReader(interactionFrameBytes(q.quickResultIdentity)), time.Now)
			if err != nil || string(openQuickTestResult(t, q, out).Output) != "original" {
				t.Fatal("lost result", err)
			}
		})
	}
}

func TestQuickCompletionBindsOriginalAuthorization(t *testing.T) {
	for _, mode := range []string{"disabled", "generation", "revoked", "expired", "missing_submission", "wrong_origin", "old_record"} {
		t.Run(mode, func(t *testing.T) {
			s := testStore(t)
			id, err := s.installation()
			if err != nil {
				t.Fatal(err)
			}
			p := testPair(id, "")
			var reads, posts atomic.Int32
			var restore atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || !strings.HasSuffix(r.URL.Path, "/capabilities") {
					posts.Add(1)
					w.WriteHeader(500)
					return
				}
				reads.Add(1)
				if !restore.Load() && mode == "revoked" {
					w.WriteHeader(410)
					printJSON(w, map[string]any{"error": "pair_revoked"})
					return
				}
				policy := quickCommandTestPolicy(QuickCommandCompletion{InstallationID: id, OccurredAt: time.Now().Unix()}, p.PairID)
				if !restore.Load() {
					switch mode {
					case "disabled", "missing_submission":
						policy.Completed = false
					case "generation":
						policy.CapabilityGeneration++
					}
				}
				printJSON(w, policy)
			}))
			defer server.Close()
			p.APIURL = server.URL
			api := API{server.Client()}
			if err := s.savePair(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			q := quickTestStart(p, 401, "echo hello")
			if mode != "missing_submission" {
				q.NotificationAuthority = &quickNotificationAuthority{p.APIURL, 1, 1}
				if mode == "wrong_origin" {
					q.NotificationAuthority.Origin = "https://other.invalid"
				}
				q.RequestDigest = q.digest()
			}
			n := submissionNotification(t.Context(), s, api, q)
			if mode == "old_record" {
				n = nil
			}
			code := 0
			r := quickJobRecord{Notification: n, PairID: p.PairID, EventID: q.EventID, Owner: os.Getuid(), CommandName: q.CommandName, Delivery: "pending",
				quickJobReply: quickJobReply{quickResultIdentity: q.quickResultIdentity, State: "succeeded", OccurredAt: time.Now().Unix(), ExitCode: &code}}
			if mode == "expired" {
				r.OccurredAt -= 3600
			}
			if err := r.save(s); err != nil {
				t.Fatal(err)
			}
			if err := recoverQuickJobs(t.Context(), s, api, "", nil); err != nil {
				t.Fatal(err)
			}
			before := reads.Load()
			restore.Store(true)
			if _, err := flushOutbox(t.Context(), s, api, p.PairID, false); err != nil {
				t.Fatal(err)
			}
			if posts.Load() != 0 || reads.Load() != before {
				t.Fatal("reopened a past grant", mode, before, reads.Load())
			}
			records, err := outboxRecords(t.Context(), s, p.PairID, false)
			if err != nil || len(records) != 0 {
				t.Fatal("froze unauthorized envelope", err)
			}
		})
	}
}

func TestQuickRuntimeRecoversFrozenEnvelopeAfterCrash(t *testing.T) {
	s := testStore(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	p := testPair(id, "")
	received := make(chan Envelope, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("rechecked policy for an already frozen envelope")
			w.WriteHeader(503)
			return
		}
		var e Envelope
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
			t.Error(err)
			return
		}
		received <- e
		printJSON(w, map[string]any{"event_id": e.EventID, "state": "accepted", "outbox_handoff": true})
	}))
	defer server.Close()
	p.APIURL = server.URL + "/"
	if err := s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	q := quickTestStart(p, 450, "printf once")
	now := time.Now().Unix()
	zero := 0
	r := quickJobRecord{PairID: p.PairID, EventID: q.EventID, Owner: os.Getuid(), CommandName: q.CommandName, Delivery: "pending", DeliveryCheck: now + 40,
		quickJobReply: quickJobReply{quickResultIdentity: q.quickResultIdentity, State: "succeeded", OccurredAt: now, ExitCode: &zero}}
	if err := r.save(s); err != nil {
		t.Fatal(err)
	}
	c := r.completion()
	frozen, err := s.queueQuickJobCompletion(t.Context(), p, r.EventID, quickCommandTestPolicy(c, p.PairID), c)
	if err != nil {
		t.Fatal(err)
	}
	scope := runtimeRecord{APIURL: server.URL, Installation: id}
	api := API{server.Client()}
	if err := recoverQuickJobs(t.Context(), s, api, "", &scope); err != nil || len(received) != 0 {
		t.Fatal("took over live lease", err)
	}
	// A previous binary may have frozen an envelope and crashed before
	// settling its terminal job. No new submission grant can be inferred.
	r.DeliveryCheck = now - 1
	if err := r.save(s); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := recoverQuickJobs(t.Context(), s, api, "", &scope); err != nil {
			t.Fatal(err)
		}
	}
	if len(received) != 1 || <-received != *frozen.Envelope {
		t.Fatal("changed frozen event")
	}
	updated, err := getQuickJob(s, q.quickResultIdentity)
	if err != nil || updated.Delivery != "api_handoff" {
		t.Fatal("lost handoff", err, updated.Delivery)
	}
}
