package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRichNotifyRecoversDurableOutbox(t *testing.T) {
	for _, failure := range []string{"503", "429", "lost_receipt", "json_503", "json_429", "json_lost_receipt"} {
		t.Run(failure, func(t *testing.T) {
			jsonHooks := strings.HasPrefix(failure, "json_")
			failure = strings.TrimPrefix(failure, "json_")
			claudeNotifyEnvironment(t)
			codexMetadataFixture(t, "s", nil)
			s := testStore(t)
			id, _ := s.installation()
			p := testPair(id, "")
			var posts []Envelope
			var mu sync.Mutex
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "capabilities") {
					printJSON(w, activityCaps(p))
					return
				}
				if r.Method == "PUT" {
					printJSON(w, map[string]any{"v": 2})
					return
				}
				var e Envelope
				json.NewDecoder(r.Body).Decode(&e)
				mu.Lock()
				posts = append(posts, e)
				count := len(posts)
				mu.Unlock()
				if count == 1 {
					if failure == "lost_receipt" {
						w.Write([]byte(`{"lost":true}`))
						return
					}
					status := 503
					if failure == "429" {
						status = 429
						w.Header().Set("Retry-After", "90")
					}
					w.WriteHeader(status)
					printJSON(w, map[string]any{"error": "try_later"})
					return
				}
				printJSON(w, map[string]any{"v": 2, "event_id": e.EventID, "state": "accepted", "outbox_handoff": true})
			}))
			defer server.Close()
			p.APIURL = server.URL
			s.savePair(context.Background(), p)
			api := API{server.Client()}
			owned := HookRecord{CodexNative: "fixture"}
			if jsonHooks {
				owned = HookRecord{CodexJSON: "fixture"}
			}
			if err := s.writeJSON("hooks-codex.json", owned); err != nil {
				t.Fatal(err)
			}
			input := func(event, run, id string) []byte {
				b, _ := json.Marshal(map[string]any{"type": "agent-turn-complete", "thread-id": "s", "turn-id": run})
				return b
			}
			_, err := notify(context.Background(), s, api, "codex", input("agent_settled", "r1", "done"), "", false)
			if err == nil && failure != "lost_receipt" {
				t.Fatal("failure hidden")
			}
			records, err := outboxRecords(context.Background(), s, "", false)
			if err != nil || len(records) != 1 || records[0].State != "pending" {
				t.Fatal("outbox missing", records, err)
			}
			next := records[0].Next
			if failure == "429" && next < time.Now().Unix()+85 {
				t.Fatal("Retry-After ignored")
			}
			notify(context.Background(), s, api, "codex", input("agent_settled", "r1", "same"), "", false)
			if len(posts) != 1 {
				t.Fatal("retry before due")
			}
			_, err = updateDelivery(context.Background(), s, p.PairID, records[0].EventID, func(d *delivery) error { d.Next = time.Now().Unix() - 1; return nil })
			if err != nil {
				t.Fatal(err)
			}
			_, err = notify(context.Background(), s, api, "codex", input("agent_settled", "r1", "same"), "", false)
			if err != nil {
				t.Fatal(err)
			}
			if len(posts) != 2 || posts[0] != posts[1] || posts[1].V != 2 {
				t.Fatal("identity mutated, downgrade, or recovery missing", len(posts))
			}
			records, _ = outboxRecords(context.Background(), s, "", false)
			if records[0].State != "handed_off" {
				t.Fatal(records)
			}
		})
	}
}

func TestRunStorageOversizeLegacyRecoveryAndAtomicBudget(t *testing.T) {
	s := testStore(t)
	s.installation()
	db := RunStore{Runs: map[string]StoredRun{}, Current: map[string]string{}, Intents: map[string]RunIntent{}}
	for i := 0; i < 128; i++ {
		seen := []string{}
		for j := 0; j < 256; j++ {
			seen = append(seen, digest(fmt.Sprint(i, "/", j)))
		}
		db.Runs[fmt.Sprint(i)] = StoredRun{Seen: seen, State: "running", Updated: time.Now().Unix()}
	}
	raw, _ := json.MarshalIndent(db, "", "  ")
	if len(raw) <= 2*1024*1024 {
		t.Fatal("fixture does not reproduce former read limit")
	}
	if err := atomicWrite(filepath.Join(s.Dir, "runs-v2.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := loadRuns(s)
	if err != nil || len(loaded.Runs) != 128 {
		t.Fatal("legacy responsibilities lost", err)
	}
	if err = saveRuns(s, loaded); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(s.Dir, "runs-v2.json"))
	loaded.Runs["oversize"] = StoredRun{Session: strings.Repeat("x", runStoreLimit)}
	if saveRuns(s, loaded) == nil {
		t.Fatal("oversize write accepted")
	}
	after, _ := os.ReadFile(filepath.Join(s.Dir, "runs-v2.json"))
	if string(before) != string(after) {
		t.Fatal("last readable state overwritten")
	}
	if _, err = loadRuns(s); err != nil {
		t.Fatal(err)
	}
	legacy := append([]byte(strings.Repeat(" ", runStoreLimit)), []byte(`{"runs":{},"current":{},"intents":{}}`)...)
	if err := atomicWrite(filepath.Join(s.Dir, "runs-v2.json"), legacy, 0600); err != nil {
		t.Fatal(err)
	}
	recovered, err := loadRuns(s)
	if err != nil {
		t.Fatal("bounded legacy recovery", err)
	}
	if err := saveRuns(s, recovered); err != nil {
		t.Fatal("legacy compaction", err)
	}
	if s.writeJSON("bounded.json", strings.Repeat("x", 2*1024*1024)) == nil {
		t.Fatal("generic writer exceeded generic reader")
	}
}

func TestRunRetentionDoesNotLimitDailyBusiness(t *testing.T) {
	s := testStore(t)
	s.installation()
	ctx := context.Background()
	l := fixtureLocator()
	for i := 0; i < 160; i++ {
		a := Activity{Agent: "codex", Session: "s", Instance: "i", Run: fmt.Sprint(i), Occurrence: fmt.Sprint("done", i), State: "turn_completed", Reminder: "turn_completed"}
		if _, _, changed, err := applyActivity(ctx, s, l, a); err != nil || !changed {
			t.Fatal(i, changed, err)
		}
		if _, err := loadRuns(s); err != nil {
			t.Fatal(i, err)
		}
	}
	db, _ := loadRuns(s)
	if len(db.Runs) > 128 {
		t.Fatal("completed retention exceeded", len(db.Runs))
	}
	a := Activity{Agent: "codex", Session: "s", Instance: "i", Run: "0", Occurrence: "late", State: "running"}
	if _, _, changed, err := applyActivity(ctx, s, l, a); err != nil || changed {
		t.Fatal("evicted terminal resurrected", changed, err)
	}
}

func TestCriticalRunOverflowProtectsUnfinishedRuns(t *testing.T) {
	s := testStore(t)
	s.installation()
	ctx := context.Background()
	l := fixtureLocator()
	for i := 0; i < 128; i++ {
		_, _, _, err := applyActivity(ctx, s, l, Activity{Agent: "pi", Session: "s", Instance: "i", Run: fmt.Sprint(i), Occurrence: fmt.Sprint(i), State: "running"})
		if err != nil {
			t.Fatal(err)
		}
	}
	prior, _ := loadRuns(s)
	for key, run := range prior.Runs {
		run.Updated = time.Now().Unix() - 90000
		prior.Runs[key] = run
	}
	if err := saveRuns(s, prior); err != nil {
		t.Fatal(err)
	}
	_, _, changed, err := applyActivity(ctx, s, l, Activity{Agent: "pi", Session: "s", Instance: "i", Run: "critical", Occurrence: "done", State: "turn_completed", Reminder: "turn_completed"})
	if err != nil || !changed {
		t.Fatal("critical observation blocked by state slots", err)
	}
	db, _ := loadRuns(s)
	if len(db.Runs) != 129 {
		t.Fatal("unfinished run evicted")
	}
}

func TestCapabilityCacheAndStateClaimAcrossObservers(t *testing.T) {
	s := testStore(t)
	id, _ := s.installation()
	p := testPair(id, "")
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); printJSON(w, activityCaps(p)) }))
	defer server.Close()
	p.APIURL = server.URL
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := cachedRunCapabilities(context.Background(), s, API{server.Client()}, p); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if requests.Load() != 1 {
		t.Fatal("capability stampede", requests.Load())
	}
	if _, err := runCapabilities(context.Background(), testStore(t), API{server.Client()}, p); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 2 {
		t.Fatal("fresh authorization used observation cache")
	}
	var claims atomic.Int32
	var release func(time.Duration)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn, err := claimStateSend(context.Background(), s, p.PairID)
			if err != nil {
				t.Error(err)
			}
			if fn != nil {
				claims.Add(1)
				release = fn
			}
		}()
	}
	wg.Wait()
	if claims.Load() != 1 {
		t.Fatal("concurrent state sends", claims.Load())
	}
	release(90 * time.Second)
	fn, err := claimStateSend(context.Background(), s, p.PairID)
	if err != nil || fn != nil {
		t.Fatal("Retry-After bypass", err)
	}
}

func TestResolvedRequestPreservesOtherWaitsAndTools(t *testing.T) {
	s := testStore(t)
	s.installation()
	ctx := context.Background()
	l := fixtureLocator()
	a := Activity{Agent: "opencode", Session: "s", Instance: "i", Run: "r"}
	apply := func(occ, state, request string, resolved bool) StoredRun {
		a.Occurrence = occ
		a.State = state
		a.RequestID = request
		a.ResolveRequest = resolved
		_, r, _, err := applyActivity(ctx, s, l, a)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	apply("p1", "waiting_approval", "p1", false)
	apply("f1", "waiting_input", "f1", false)
	if r := apply("p1done", "running", "p1", true); r.State != "waiting_input" || r.Approval != nil {
		t.Fatal(r)
	}
	a.ToolID = "t1"
	a.ToolStatus = "running"
	a.ToolCategory = "shell"
	apply("tool", "tool_running", "", false)
	a.ToolID = ""
	if r := apply("f1done", "running", "f1", true); r.State != "tool_running" || len(r.Requests) != 0 {
		t.Fatal(r)
	}
	apply("done", "turn_completed", "", false)
	if r := apply("late", "running", "f1", true); r.State != "turn_completed" {
		t.Fatal("late resolution revived terminal")
	}
}

func TestCapabilitiesRetryAfterPersistsAcrossCalls(t *testing.T) {
	for _, status := range []int{429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			s := testStore(t)
			id, _ := s.installation()
			p := testPair(id, "")
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(status)
				printJSON(w, map[string]any{"error": "try_later"})
			}))
			defer server.Close()
			p.APIURL = server.URL
			for range 3 {
				_, err := cachedRunCapabilities(t.Context(), s, API{server.Client()}, p)
				if ae, ok := err.(*APIError); !ok || ae.Status != status || ae.RetryAfter <= 0 {
					t.Fatal("retry status lost", err)
				}
			}
			if requests.Load() != 1 {
				t.Fatal("Retry-After not persisted", requests.Load())
			}
		})
	}
}

func TestRetainedTerminalCapacityWithPairsKeepsCriticalDelivery(t *testing.T) {
	s := testStore(t)
	id, _ := s.installation()
	ctx := context.Background()
	l := fixtureLocator()
	l.InstallationID = id
	db := RunStore{Runs: map[string]StoredRun{}, Current: map[string]string{}, Intents: map[string]RunIntent{}}
	for i := 0; i < 128; i++ {
		db.Runs[fmt.Sprint(i)] = StoredRun{State: "turn_completed", Updated: time.Now().Unix(), Seen: []string{digest(fmt.Sprint(i))}}
	}
	// More than the former arbitrary retired-count threshold must not gate admission.
	db.Retired = map[string]int64{}
	for i := 0; i < 4200; i++ {
		db.Retired[digest(fmt.Sprint("retired", i))] = time.Now().Unix() + 86400
	}
	if err := saveRuns(s, db); err != nil {
		t.Fatal(err)
	}
	p := testPair(id, "")
	q := p
	q.PairID = "pair_fixture_000000000000000002"
	posts := map[string]Envelope{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pair := p
		if strings.Contains(r.URL.Path, q.PairID) {
			pair = q
		}
		if strings.HasSuffix(r.URL.Path, "capabilities") {
			printJSON(w, activityCaps(pair))
			return
		}
		var e Envelope
		json.NewDecoder(r.Body).Decode(&e)
		posts[e.PairID] = e
		printJSON(w, map[string]any{"v": 2, "event_id": e.EventID, "state": "accepted", "outbox_handoff": true})
	}))
	defer server.Close()
	p.APIURL = server.URL
	q.APIURL = server.URL
	s.savePair(ctx, p)
	s.savePair(ctx, q)
	a := Activity{Agent: "codex", Session: "s", Instance: "i", Run: "129", Occurrence: "done129", State: "turn_completed", Reminder: "turn_completed"}
	if err := publishActivity(ctx, s, API{server.Client()}, l, a); err != nil {
		t.Fatal(err)
	}
	if len(posts) != 2 {
		t.Fatal("critical multi-Pair delivery lost", len(posts))
	}
	if err := publishActivity(ctx, s, API{server.Client()}, l, a); err != nil {
		t.Fatal(err)
	}
	records, err := outboxRecords(ctx, s, "", false)
	if err != nil || len(records) != 2 {
		t.Fatal(records, err)
	}
	for _, d := range records {
		if d.State != "handed_off" {
			t.Fatal(d.State)
		}
	}
	db, err = loadRuns(s)
	if err != nil || len(db.Runs) != 128 {
		t.Fatal(len(db.Runs), err)
	}
}

func TestRunConcurrentPersistenceReadable(t *testing.T) {
	s := testStore(t)
	s.installation()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, _, err := applyActivity(context.Background(), s, fixtureLocator(), Activity{Agent: "pi", Session: "s", Instance: "i", Run: fmt.Sprint(i), Occurrence: fmt.Sprint(i), State: "running"})
			if err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	db, err := loadRuns(s)
	if err != nil || len(db.Runs) != 16 {
		t.Fatal(len(db.Runs), err)
	}
}

func TestRunIntentPairRotationSurvivesRestart(t *testing.T) {
	s := testStore(t)
	s.installation()
	db := RunStore{Runs: map[string]StoredRun{}, Current: map[string]string{}, Intents: map[string]RunIntent{}}
	for pair := 0; pair < 6; pair++ {
		for n := 0; n < 8; n++ {
			key := fmt.Sprint(pair, "/", n)
			db.Intents[key] = RunIntent{PairID: fmt.Sprint(pair), Kind: "turn_completed", Payload: RunPayload{OccurredAt: int64(n)}}
		}
	}
	first := scheduleRunIntents(&db, false)
	if len(first) != 4 {
		t.Fatal(first)
	}
	owners := map[string]bool{}
	for _, key := range first {
		owners[db.Intents[key].PairID] = true
	}
	if len(owners) != 4 {
		t.Fatal("one Pair occupied all slots")
	}
	if err := saveRuns(s, db); err != nil {
		t.Fatal(err)
	}
	db, err := loadRuns(s)
	if err != nil {
		t.Fatal(err)
	}
	second := scheduleRunIntents(&db, false)
	if db.Intents[second[0]].PairID != "4" || db.Intents[second[1]].PairID != "5" {
		t.Fatal("failed earlier requests starved later Pair", second)
	}
}

// Invoked only by TestActivityStorageAndTransportAcrossProcesses using this
// test binary and an isolated store. Ordinary suite execution is a no-op.
func TestActivityProcessWorker(t *testing.T) {
	worker := os.Getenv("MOBTERM_TEST_ACTIVITY_WORKER")
	if worker == "" {
		return
	}
	s := Store{Dir: os.Getenv("MOBTERM_TEST_ACTIVITY_STORE")}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	l := fixtureLocator()
	l.InstallationID = id
	for i := 0; i < 4; i++ {
		_, _, _, err := applyActivity(ctx, s, l, Activity{Agent: "pi", Session: "s", Instance: "i", Run: "shared", Occurrence: worker + fmt.Sprint(i), State: "running"})
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "ready-"+worker), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(s.Dir, "start-flush")); err == nil {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := flushRunSnapshots(ctx, s, newAPI()); err != nil && err.Error() != "activity_superseded" {
		t.Fatal(err)
	}
}

func TestActivityStorageAndTransportAcrossProcesses(t *testing.T) {
	s := testStore(t)
	id, _ := s.installation()
	p := testPair(id, "")
	var caps, states atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "capabilities") {
			caps.Add(1)
			printJSON(w, activityCaps(p))
			return
		}
		if r.Method != "PUT" {
			t.Error("unexpected reminder from state")
			w.WriteHeader(500)
			return
		}
		states.Add(1)
		time.Sleep(150 * time.Millisecond)
		printJSON(w, map[string]any{"v": 2})
	}))
	defer server.Close()
	p.APIURL = server.URL
	if err := s.savePair(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	commands := []*exec.Cmd{}
	outputs := []*bytes.Buffer{}
	for _, worker := range []string{"one", "two"} {
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestActivityProcessWorker$")
		cmd.Env = append(os.Environ(), "MOBTERM_TEST_ACTIVITY_WORKER="+worker, "MOBTERM_TEST_ACTIVITY_STORE="+s.Dir)
		output := &bytes.Buffer{}
		cmd.Stdout = output
		cmd.Stderr = output
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		commands = append(commands, cmd)
		outputs = append(outputs, output)
	}
	for {
		_, one := os.Stat(filepath.Join(s.Dir, "ready-one"))
		_, two := os.Stat(filepath.Join(s.Dir, "ready-two"))
		if one == nil && two == nil {
			break
		}
		select {
		case <-ctx.Done():
			for _, cmd := range commands {
				_ = cmd.Wait()
			}
			t.Fatal("workers did not reach flush barrier")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "start-flush"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for i, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("worker %d: %v %s", i, err, outputs[i].String())
		}
	}
	db, err := loadRuns(s)
	if err != nil || len(db.Runs) != 1 {
		t.Fatal(len(db.Runs), err)
	}
	for _, run := range db.Runs {
		if run.Revision != 8 || len(run.Seen) != 8 {
			t.Fatal("cross-process update lost", run.Revision, len(run.Seen))
		}
	}
	if caps.Load() != 1 || states.Load() != 1 {
		t.Fatal("cross-process cache or state claim duplicated transport", caps.Load(), states.Load())
	}
}

func TestLegacyOpenCodeResolvesOnlyRetainedRequest(t *testing.T) {
	ctx := context.Background()
	s := testStore(t)
	l := fixtureLocator()
	floor := minimums["opencode"].String()
	raw := func(event, request, occurrence, server string) []byte {
		t.Helper()
		payload := map[string]any{"adapter_revision": 2, "runtime_version": floor, "event": event,
			"session_id": "session", "event_id": occurrence, "instance_id": "instance", "run_id": "run", "request_id": request}
		if server != "" {
			payload["server_version"] = server
		}
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	permission := raw("permission.replied", "p1", "p1done", "")
	form := raw("form.cancelled", "f1", "f1done", "")
	if _, err := observe(ctx, s, API{}, "opencode", permission); !os.IsNotExist(err) {
		t.Fatalf("legacy close on fresh store: %v", err)
	}
	if _, err := os.Stat(s.Dir); !os.IsNotExist(err) {
		t.Fatal("legacy close initialized a store", err)
	}
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	l.InstallationID = id
	parse := func(raw []byte) Activity {
		t.Helper()
		a, _, err := parseActivity(ctx, s, "opencode", raw)
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	apply := func(loc Locator, a Activity, wantChanged bool) StoredRun {
		t.Helper()
		_, r, changed, err := applyActivity(ctx, s, loc, a)
		if err != nil || changed != wantChanged {
			t.Fatalf("event %s changed=%t want=%t err=%v", a.RequestID, changed, wantChanged, err)
		}
		return r
	}
	resolved := parse(permission)
	apply(l, resolved, false)
	apply(l, parse(raw("permission.asked", "p1", "p1waiting", floor)), true)
	apply(l, parse(raw("form.created", "f1", "f1waiting", floor)), true)
	apply(l, parse(raw("permission.replied", "missing", "otherid", "")), false)
	apply(l, parse(raw("form.replied", "p1", "wrongtype", "")), false)
	wrongRun := resolved
	wrongRun.Run = "other"
	apply(l, wrongRun, false)
	wrongLocator := l
	wrongLocator.PaneID = "%99"
	apply(wrongLocator, resolved, false)
	r := apply(l, resolved, true)
	if len(r.Requests) != 1 || r.Requests["f1"].State != "waiting_input" || r.State != "waiting_input" {
		t.Fatal("legacy permission close disturbed remaining form", r)
	}
	apply(l, resolved, false)
	r = apply(l, parse(form), true)
	if len(r.Requests) != 0 || r.State != "running" {
		t.Fatal("legacy form close", r)
	}
	db, err := loadRuns(s)
	if err != nil || len(db.Runs) != 1 {
		t.Fatal("legacy resolution created another run", err, len(db.Runs))
	}
}

func TestLegacyPiClosesOnlyItsExistingUIAndTurn(t *testing.T) {
	claudeNotifyEnvironment(t)
	ctx := t.Context()
	for _, aborted := range []bool{false, true} {
		t.Run(fmt.Sprintf("aborted=%t", aborted), func(t *testing.T) {
			s := testStore(t)
			input := activityInput{
				AdapterRevision: 2, RuntimeVersion: "1.5.0", SessionID: "session", RunID: "run", InstanceID: "pi-extension",
			}
			var api API
			send := func(event, occurrence string) error {
				t.Helper()
				input.Event, input.EventID = event, occurrence
				raw, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				if input.RuntimeVersion != "1.5.0" {
					// Seed the original reminder with the full dispatcher budget.
					_, err = observe(ctx, s, api, "pi", raw)
					return err
				}
				_, err = notify(ctx, s, api, "pi", raw, "", false)
				return err
			}
			check := func(event, occurrence string) {
				t.Helper()
				if err := send(event, occurrence); err != nil {
					t.Fatal(event, err)
				}
			}
			if err := send("ui_prompt_end", "end"); !os.IsNotExist(err) {
				t.Fatal("missing installation", err)
			}
			if _, err := os.Stat(s.Dir); !os.IsNotExist(err) {
				t.Fatal("old adapter initialized a store", err)
			}
			id, err := s.installation()
			if err != nil {
				t.Fatal(err)
			}
			check("ui_prompt_end", "end")
			input.Aborted = &aborted
			check("agent_settled", "run")
			if _, err := os.Stat(filepath.Join(s.Dir, "runs-v2.json")); !os.IsNotExist(err) {
				t.Fatal("old adapter initialized a run ledger", err)
			}
			input.Aborted = nil
			if err := send("ui_prompt_start", "start"); err == nil || err.Error() != "agent_host_version_below_minimum" {
				t.Fatal("new old-host UI wait accepted", err)
			}

			var snapshots, reminders atomic.Int32
			pair := testPair(id, "")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.Contains(r.URL.Path, pair.PairID) {
					t.Error("old host created a new destination", r.URL.Path)
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/capabilities"):
					caps := activityCaps(pair)
					caps["policy"].(map[string]any)["needs_input"] = true
					printJSON(w, caps)
				case r.Method == "PUT":
					snapshots.Add(1)
					printJSON(w, map[string]any{"v": 2})
				case r.Method == "POST":
					reminders.Add(1)
					var e Envelope
					json.NewDecoder(r.Body).Decode(&e)
					printJSON(w, map[string]any{"v": 2, "event_id": e.EventID, "state": "accepted", "outbox_handoff": true})
				default:
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			api = API{server.Client()}
			pair.APIURL = server.URL
			if err := s.savePair(ctx, pair); err != nil {
				t.Fatal(err)
			}
			// The previous CLI accepted this revision-2 start. The current
			// writer produces the same persisted UI wait via the normal entry.
			input.RuntimeVersion = minimums["pi"].String()
			check("ui_prompt_start", "start")
			input.RuntimeVersion = "1.5.0"
			readRun := func() (RunStore, StoredRun) {
				t.Helper()
				db, err := loadRuns(s)
				if err != nil || len(db.Runs) != 1 {
					t.Fatal("run count", len(db.Runs), err)
				}
				for _, run := range db.Runs {
					return db, run
				}
				panic("unreachable")
			}
			db, waiting := readRun()
			if waiting.State != "waiting_input" || waiting.Interaction == nil || len(waiting.Requests) != 0 || reminders.Load() != 1 {
				t.Fatalf("expected original unkeyed third-party UI wait: %+v reminders=%d", waiting, reminders.Load())
			}
			history := func() []byte {
				t.Helper()
				data, err := os.ReadFile(filepath.Join(s.Dir, "interaction-"+waiting.Interaction.RequestID+".json"))
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			original := history()
			newPair := pair
			newPair.PairID = "pair_fixture_000000000000000002"
			if err := s.savePair(ctx, newPair); err != nil {
				t.Fatal(err)
			}
			before := func() []byte {
				t.Helper()
				raw, err := os.ReadFile(filepath.Join(s.Dir, "runs-v2.json"))
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			unchanged := before()
			input.RequestID = "another"
			check("ui_prompt_end", "end")
			input.RequestID = ""
			for _, field := range []*string{&input.RunID, &input.SessionID, &input.InstanceID} {
				real := *field
				*field = "another"
				check("ui_prompt_end", "end")
				input.Aborted = &aborted
				check("agent_settled", "run")
				input.Aborted = nil
				*field = real
			}
			t.Setenv("FIXTURE_PANE_PID", fmt.Sprint(os.Getppid()))
			check("ui_prompt_end", "end")
			input.Aborted = &aborted
			check("agent_settled", "run")
			input.Aborted = nil
			t.Setenv("FIXTURE_PANE_PID", fmt.Sprint(os.Getpid()))
			// Capture succeeded in the original installation before the
			// replacement obtained the writer lock. The old run still exists.
			if err := s.writeJSON("installation.json", storedInstallation{V: 1, ID: randomID()}); err != nil {
				t.Fatal(err)
			}
			input.Event, input.EventID = "ui_prompt_end", "end"
			raw, _ := json.Marshal(input)
			closeUI, _, err := parseActivity(ctx, s, "pi", raw)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, changed, err := applyActivity(ctx, s, waiting.Locator, closeUI); changed || err != nil {
				t.Fatal("old installation closed retained state", changed, err)
			}
			if err := s.writeJSON("installation.json", storedInstallation{V: 1, ID: id}); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(unchanged, before()) {
				t.Fatal("mismatched old callback changed the ledger")
			}

			check("ui_prompt_end", "end")
			db, closed := readRun()
			if closed.State != "running" || closed.Revision != waiting.Revision+1 || closed.Interaction != nil || len(closed.Streams) != 1 || snapshots.Load() != 1 {
				t.Fatalf("UI close %+v, snapshots %d", closed, snapshots.Load())
			}
			unchanged = before()
			check("ui_prompt_end", "end")
			check("ui_prompt_end", "different-end")
			if !bytes.Equal(unchanged, before()) {
				t.Fatal("replayed close changed completed UI interval")
			}
			scope := replyScope(id, waiting.LogicalSession)
			head := db.ReplyHeads[scope]
			input.Aborted = &aborted
			if !aborted {
				input.CompletionBody = "Ym9keQ=="
				input.Summary = "new private completion"
			}
			check("agent_settled", "run")
			db, settled := readRun()
			expected := "turn_completed"
			if aborted {
				expected = "interrupted"
			}
			eventCursor := digest(waiting.LogicalSession + "\x00" + newReplyOccurrence("pi", "agent_settled", input.SessionID, "run", input.InstanceID))
			if settled.State != expected || settled.Revision != closed.Revision+1 || settled.Summary != waiting.Summary || len(settled.Streams) != 1 || settled.Streams[pair.PairID] != waiting.Streams[pair.PairID] ||
				len(db.ReplyHeads) != 1 || db.ReplyHeads[scope].Cursor == head.Cursor || db.ReplyHeads[scope].Cursor == eventCursor || db.ReplyHeads[scope].Request != "" {
				t.Fatalf("settlement revived an opportunity or changed history: %+v %+v", settled, db.ReplyHeads)
			}
			for _, intent := range db.Intents {
				if intent.Kind != "state" || intent.PairID != pair.PairID || intent.Reply != nil || intent.Body != nil {
					t.Fatal("settlement created a business intent", intent)
				}
			}
			if reminders.Load() != 1 || !bytes.Equal(original, history()) {
				t.Fatal("old host published a reminder or rewrote retained interaction history")
			}
			unchanged = before()
			check("agent_settled", "run")
			check("agent_settled", "replayed")
			if !bytes.Equal(unchanged, before()) {
				t.Fatal("terminal run changed on replay")
			}
		})
	}
}

func TestLegacyPiClosePreservesGateAndNewerRun(t *testing.T) {
	claudeNotifyEnvironment(t)
	s := testStore(t)
	ctx := t.Context()
	p := activityInput{AdapterRevision: 2, SessionID: "session", InstanceID: "pi-extension"}
	send := func(event, run, request, version string) {
		t.Helper()
		p.Event, p.EventID, p.RunID, p.RequestID, p.RuntimeVersion = event, event+"-"+run+"-"+request, run, request, version
		raw, err := json.Marshal(p)
		if err == nil {
			_, err = notify(ctx, s, API{}, "pi", raw, "", false)
		}
		if err != nil {
			t.Fatal(event, err)
		}
	}
	send("tool_gate", "first", "gate", minimums["pi"].String())
	send("ui_prompt_start", "first", "prompt", minimums["pi"].String())
	id, err := s.existingInstallation()
	if err != nil {
		t.Fatal(err)
	}
	l, err := captureHookTarget(ctx, id, "pi", true)
	if err != nil {
		t.Fatal(err)
	}
	logical, err := logicalSession("pi", p.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	instance := activityInstanceKey("pi", p.SessionID, p.InstanceID, logical, l)
	first := digest(instance + "\x00first")
	get := func() RunStore {
		t.Helper()
		db, err := loadRuns(s)
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	want := get().Runs[first].Revision
	send("ui_prompt_end", "first", "", "1.5.0")
	send("ui_prompt_end", "first", "gate", "1.5.0")
	if r := get().Runs[first]; r.Revision != want || len(r.Requests) != 2 {
		t.Fatal("anonymous UI or gate ID closed a keyed request", r)
	}
	send("ui_prompt_end", "first", "prompt", "1.5.0")
	if r := get().Runs[first]; r.Revision != want+1 || len(r.Requests) != 1 || r.Requests["gate"].State != "waiting_approval" {
		t.Fatal("closing a known UI request disturbed the tool gate", r)
	}
	send("agent_start", "newer", "", minimums["pi"].String())
	scope := replyScope(id, logical)
	head := get().ReplyHeads[scope]
	aborted := true
	p.Aborted = &aborted
	send("agent_settled", "first", "", "1.5.0")
	db := get()
	if db.Runs[first].State != "interrupted" || len(db.Runs) != 2 || head.Run != "newer" || db.ReplyHeads[scope] != head || db.Current[instance] != "newer" {
		t.Fatal("old settlement disturbed a later run", db)
	}
}
