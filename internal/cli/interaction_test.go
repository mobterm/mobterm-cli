package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func interactionTestGrant(p Pair) InteractionCapabilities {
	m := map[string]map[string]bool{}
	for _, agent := range []string{"codex", "claude", "opencode", "pi"} {
		m[agent] = map[string]bool{}
		for _, kind := range []string{"approval", "question", "form", "elicitation", "planApproval", "followupMessage"} {
			m[agent][kind] = true
		}
	}
	return InteractionCapabilities{V: 1, PairID: p.PairID, InstallationID: p.InstallationID, Enabled: true, Protocols: []int{1}, PolicyGeneration: 3, CapabilityGeneration: 1, ExpiresAt: time.Now().Unix() + 60, Interactions: m}
}
func interactionTestSetup(t *testing.T) (Store, API, []Pair, InteractionRecord) {
	t.Helper()
	return interactionTestSetupWithServer(t, false)
}

func interactionTestSetupWithServer(t *testing.T, secure bool) (Store, API, []Pair, InteractionRecord) {
	t.Helper()
	claudeNotifyEnvironment(t)
	s := testStore(t)
	id, e := s.installation()
	if e != nil {
		t.Fatal(e)
	}
	// Target capture executes the fixture's tmux subprocess. Bound startup as
	// the CLI does, including when the host stalls before running its script.
	ctx, cancel := context.WithTimeout(t.Context(), commandTimeout([]string{"target", "verify"}))
	started := time.Now()
	l, e := captureTarget(ctx, id)
	cause := ctx.Err()
	cancel()
	if e != nil {
		t.Fatalf("capture fixture target after %s: %v (context %v)", time.Since(started), e, cause)
	}
	p := testPair(id, "")
	p2 := p
	p2.PairID = "pair_fixture_000000000000000002"
	pairs := []Pair{p, p2}
	serve := httptest.NewServer
	if secure {
		serve = httptest.NewTLSServer
	}
	server := serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pair := pairs[0]
		if strings.Contains(r.URL.Path, pairs[1].PairID) {
			pair = pairs[1]
		}
		if secure && r.URL.Path == "/v1/pairs/"+pair.PairID {
			printJSON(w, map[string]any{"status": "active", "pair_id": pair.PairID, "installation_id": pair.InstallationID})
			return
		}
		if strings.HasSuffix(r.URL.Path, "interaction-capabilities") {
			printJSON(w, interactionTestGrant(pair))
			return
		}
		printJSON(w, activityCaps(pair))
	}))
	t.Cleanup(server.Close)
	policy := InteractionPolicy{}
	for i := range pairs {
		pairs[i].APIURL = server.URL
		if e = s.savePair(context.Background(), pairs[i]); e != nil {
			t.Fatal(e)
		}
		policy[pairs[i].PairID] = map[string]map[string]int64{"claude": {"question": 3}}
	}
	if e = s.writeJSON("interaction-policy-v1.json", policy); e != nil {
		t.Fatal(e)
	}
	birth, _ := processIdentity(os.Getpid())
	parent, _ := processIdentity(os.Getppid())
	spec := InteractionSpec{V: 1, RequestID: randomID(), Kind: "question", Agent: "claude", Fields: []InteractionField{{ID: "q0", Type: "string", Label: "Question", Required: true}}, SupportedActions: []string{"answer"}}
	raw, _ := json.Marshal(spec)
	r := InteractionRecord{V: 1, RequestID: spec.RequestID, Digest: digest(string(raw)), Kind: "question", Agent: "claude", RequestJSON: string(raw), Locator: l, PID: os.Getpid(), Birth: birth, ParentPID: os.Getppid(), ParentBirth: parent, CreatedAt: time.Now().Unix(), ExpiresAt: time.Now().Unix() + 120, Revision: 1, State: "pending", Pairs: map[string]int64{pairs[0].PairID: 3, pairs[1].PairID: 3}, OwnerToken: randomID()}
	if e = s.writeJSON("interaction-"+r.RequestID+".json", r); e != nil {
		t.Fatal(e)
	}
	return s, API{server.Client()}, pairs, r
}
func interactionTestFrame(p Pair, r InteractionRecord) InteractionFrame {
	f := InteractionFrame{V: 1, PairID: p.PairID, RequestID: r.RequestID, Digest: r.Digest, Kind: r.Kind, Action: "answer", ResponseJSON: `{"answers":{"q0":"你好, world"}}`, DecisionID: randomID(), PolicyGeneration: 3, RequestRevision: 1, ExpiresAt: r.ExpiresAt}
	f.ResponseDigest = digest(f.ResponseJSON)
	key, _ := decode64(p.EncryptionKey, 32)
	f.Proof, _ = interactionMAC(key, f)
	return f
}
func TestInteractionFramesRejectAmbiguity(t *testing.T) {
	for _, raw := range []string{`{"v":1,"v":1}`, `{"answers":{"x":1,"x":2}}`, `{} {}`, `{"x":"\ud800"}`, `{"x":"\udfff"}`, "{\"x\":\"\xff\"}"} {
		var v any
		if interactionJSON([]byte(raw), &v) == nil {
			t.Fatalf("accepted ambiguous JSON %q", raw)
		}
	}
	for _, raw := range [][]byte{append(interactionFrameBytes(map[string]int{"v": 1}), 0), {0, 1, 0, 1}, {0, 0, 0, 5, '{'}} {
		var v any
		if readInteractionFrame(context.Background(), bytes.NewReader(raw), &v) == nil {
			t.Fatal("accepted invalid frame")
		}
	}
	var v any
	if readInteractionFrame(context.Background(), bytes.NewReader(interactionFrameBytes(map[string]int{"v": 1})), &v) != nil {
		t.Fatal("valid frame rejected")
	}
}
func TestInteractionTypedAnswers(t *testing.T) {
	min := 1
	spec := InteractionSpec{Kind: "form", SupportedActions: []string{"answer"}, Fields: []InteractionField{{ID: "on", Type: "boolean", Label: "On", Required: true}, {ID: "n", Type: "number", Label: "Number", Required: true}, {ID: "choices", Type: "multiselect", Label: "Choose", Options: []InteractionOption{{ID: "a", Label: "A,B"}}, MinItems: &min}, {ID: "detail", Type: "string", Label: "Detail", Required: true, When: []InteractionCondition{{FieldID: "choices", Op: "eq", Value: json.RawMessage(`"a"`)}}}}}
	if e := interactionSchema(spec.Fields); e != nil {
		t.Fatal(e)
	}
	for _, raw := range []string{`{"answers":{"on":false,"n":0}}`, `{"answers":{"on":true,"n":0.1,"choices":["a"],"detail":""}}`} {
		if e := interactionAnswers(spec, "answer", raw); e != nil {
			t.Fatal(raw, e)
		}
	}
	for _, raw := range []string{`{"answers":{"on":false,"n":null}}`, `{"answers":{"on":false,"n":9007199254740990.1}}`, `{"answers":{"on":false,"n":0,"choices":["a"]}}`, `{"answers":{"on":false,"n":0,"detail":"inactive"}}`, `{"answers":{"on":false,"n":0,"choices":[]}}`, `{"answers":{"on":false,"n":0,"extra":1}}`, `{"answers":{"on":false,"n":0,"n":1}}`} {
		if e := interactionAnswers(spec, "answer", raw); e == nil {
			t.Fatal("invalid answer accepted", raw)
		}
	}
	max := 1
	f := InteractionField{ID: "a", Type: "string", Label: "A", MaxLength: &max}
	if interactionFieldValue(f, "😀") != nil {
		t.Fatal("unicode scalar length")
	}
	f.LengthUnit = "utf16"
	if interactionFieldValue(f, "😀") == nil {
		t.Fatal("UTF16 native constraint ignored")
	}
}
func TestInteractionMACBindsEveryField(t *testing.T) {
	f := InteractionFrame{PairID: "pair_fixture_000000000000000001", RequestID: "request_fixture_00000000000001", Digest: strings.Repeat("a", 64), Kind: "question", Action: "answer", ResponseDigest: strings.Repeat("b", 64), DecisionID: "decision_fixture_0000000000001", PolicyGeneration: 3, RequestRevision: 1, ExpiresAt: 1234567890}
	key := bytes.Repeat([]byte{7}, 32)
	want, _ := interactionMAC(key, f)
	mutations := []func(*InteractionFrame){func(f *InteractionFrame) { f.PairID += "x" }, func(f *InteractionFrame) { f.RequestID += "x" }, func(f *InteractionFrame) { f.Digest += "x" }, func(f *InteractionFrame) { f.Kind = "form" }, func(f *InteractionFrame) { f.Action = "cancel" }, func(f *InteractionFrame) { f.ResponseDigest += "x" }, func(f *InteractionFrame) { f.DecisionID += "x" }, func(f *InteractionFrame) { f.PolicyGeneration++ }, func(f *InteractionFrame) { f.RequestRevision++ }, func(f *InteractionFrame) { f.ExpiresAt++ }}
	for _, mutate := range mutations {
		changed := f
		mutate(&changed)
		got, _ := interactionMAC(key, changed)
		if want == got {
			t.Fatal("unsigned field")
		}
	}
}
func TestInteractionCASRetryAndStatusPrivacy(t *testing.T) {
	s, api, pairs, r := interactionTestSetup(t)
	frames := []InteractionFrame{interactionTestFrame(pairs[0], r), interactionTestFrame(pairs[1], r)}
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i := range frames {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = interactionCommand(context.Background(), s, api, "respond", bytes.NewReader(interactionFrameBytes(frames[i])))
		}(i)
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatal("must have exactly one winner", errs)
	}
	winner := 0
	if errs[1] == nil {
		winner = 1
	}
	f := frames[winner]
	if _, e := interactionCommand(context.Background(), s, api, "respond", bytes.NewReader(interactionFrameBytes(f))); e != nil {
		t.Fatal("stable retry", e)
	}
	f.ResponseJSON = `{"answers":{"q0":"different"}}`
	f.ResponseDigest = digest(f.ResponseJSON)
	key, _ := decode64(pairs[winner].EncryptionKey, 32)
	f.Proof, _ = interactionMAC(key, f)
	if _, e := interactionCommand(context.Background(), s, api, "respond", bytes.NewReader(interactionFrameBytes(f))); e == nil {
		t.Fatal("same decision different body accepted")
	}
	saved, _ := interactionRead(s, r.RequestID)
	saved.State = "dispatching"
	saved.PID = 99999999
	s.writeJSON("interaction-"+r.RequestID+".json", saved)
	for i, p := range pairs {
		v, e := interactionCommand(context.Background(), s, api, "status", bytes.NewReader(interactionFrameBytes(InteractionFrame{V: 1, PairID: p.PairID, RequestID: r.RequestID})))
		if e != nil {
			t.Fatal("exited target receipt unavailable", e)
		}
		m := v.(map[string]any)
		if m["state"] != "delivery_unknown" || m["request_json"] != nil {
			t.Fatal("dishonest receipt", m)
		}
		if i != winner && m["decision_id"] != nil {
			t.Fatal("other pair receipt disclosure")
		}
	}
	release := frames[winner]
	release.DecisionID = randomID()
	release.Action = "release"
	release.ResponseJSON = "{}"
	release.ResponseDigest = digest("{}")
	release.Proof, _ = interactionMAC(key, release)
	if _, e := interactionCommand(context.Background(), s, api, "release", bytes.NewReader(interactionFrameBytes(release))); e == nil {
		t.Fatal("dispatching released")
	}
}
func TestInteractionDisableCancelsButPreservesReceipt(t *testing.T) {
	s, api, pairs, r := interactionTestSetup(t)
	f := interactionTestFrame(pairs[0], r)
	if _, e := interactionCommand(context.Background(), s, api, "respond", bytes.NewReader(interactionFrameBytes(f))); e != nil {
		t.Fatal(e)
	}
	config := map[string]any{"v": 1, "pair_id": pairs[0].PairID, "agent": "claude", "kind": "question", "enabled": false, "policy_generation": 3}
	if _, e := interactionCommand(context.Background(), s, api, "configure", bytes.NewReader(interactionFrameBytes(config))); e != nil {
		t.Fatal(e)
	}
	saved, e := interactionRead(s, r.RequestID)
	if e != nil || saved.State != "native_cancelled" || saved.RequestJSON != "" || saved.Frame.ResponseJSON != "" {
		t.Fatal("disable did not scrub/cancel", e)
	}
	if _, e = interactionCommand(context.Background(), s, api, "status", bytes.NewReader(interactionFrameBytes(InteractionFrame{V: 1, PairID: pairs[0].PairID, RequestID: r.RequestID}))); e != nil {
		t.Fatal("disable lost original receipt", e)
	}
}

type interactionBrokenWriter struct{}

func (interactionBrokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
func TestInteractionWriteCrashBoundaries(t *testing.T) {
	s, _, _, r := interactionTestSetup(t)
	// Pre-dispatch failure can terminate but never invent native delivery.
	if e := interactionComplete(s, r.RequestID, "response_written"); e == nil {
		t.Fatal("pending became written")
	}
	r.State = "dispatching"
	s.writeJSON("interaction-"+r.RequestID+".json", r)
	if e := writeInteractionOutput(interactionBrokenWriter{}, s, InteractionOutput{Value: map[string]string{"answer": "yes"}, RequestID: r.RequestID}); !errors.Is(e, io.ErrClosedPipe) {
		t.Fatal(e)
	}
	saved, _ := interactionRead(s, r.RequestID)
	if saved.State != "delivery_unknown" || saved.RequestJSON != "" {
		t.Fatal("failed stdout was reported delivered")
	}
	if e := interactionComplete(s, r.RequestID, "response_written"); e == nil {
		t.Fatal("unknown was replayed")
	}
}
func TestActivityReminderKeepsItsOwnRequest(t *testing.T) {
	s := testStore(t)
	id, _ := s.installation()
	p := testPair(id, "https://fixture.invalid")
	s.savePair(context.Background(), p)
	l := fixtureLocator()
	l.InstallationID = id
	for _, id := range []string{"z-first", "a-second"} {
		a := Activity{Agent: "claude", Session: "s", Run: "r", Instance: "i", Occurrence: id, RequestID: id, State: "waiting_input", Reminder: "needs_input", Interaction: &InteractionHint{V: 1, RequestID: id, Digest: strings.Repeat("a", 64), Kind: "question", ExpiresAt: time.Now().Unix() + 120}}
		if _, _, _, e := applyActivity(context.Background(), s, l, a); e != nil {
			t.Fatal(e)
		}
	}
	db, e := loadRuns(s)
	if e != nil {
		t.Fatal(e)
	}
	if len(db.Intents) != 2 {
		t.Fatal("requests coalesced")
	}
	for _, i := range db.Intents {
		if i.Payload.Interaction == nil || i.Payload.Interaction.RequestID != i.Occurrence {
			t.Fatal("reminder rebound to aggregate", i.Occurrence)
		}
	}
}

func TestInteractionCrossLanguageGolden(t *testing.T) {
	raw, err := os.ReadFile(testdataDir + "/interaction-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var vector struct {
		Key     string           `json:"key_base64"`
		Request string           `json:"request_json"`
		Frame   InteractionFrame `json:"frame"`
		Input   string           `json:"signature_input_base64"`
	}
	if err = interactionJSON(raw, &vector); err != nil {
		t.Fatal(err)
	}
	key, err := decode64(vector.Key, 32)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := interactionMAC(key, vector.Frame)
	if err != nil || proof != vector.Frame.Proof || digest(vector.Request) != vector.Frame.Digest || digest(vector.Frame.ResponseJSON) != vector.Frame.ResponseDigest {
		t.Fatal("independent Python/Go signature mismatch", err)
	}
	var spec InteractionSpec
	if err = interactionJSON([]byte(vector.Request), &spec); err != nil {
		t.Fatal(err)
	}
	if err = interactionAnswers(spec, vector.Frame.Action, vector.Frame.ResponseJSON); err != nil {
		t.Fatal(err)
	}
}

func TestInteractionHeldDispatchNeverReplays(t *testing.T) {
	testInteractionHeldDispatch(t, "")
}

func TestInteractionRecoversBeforeDispatch(t *testing.T) {
	testInteractionHeldDispatch(t, "retry")
}

func TestInteractionHeldSenderCleanup(t *testing.T) {
	for _, mode := range []string{"complete", "cancel"} {
		t.Run(mode, func(t *testing.T) { testInteractionHeldDispatch(t, mode) })
	}
}

func testInteractionHeldDispatch(t *testing.T, delayed string) {
	t.Helper()
	s, api, pairs, existing := interactionTestSetup(t)
	// Remove the unrelated seeded fixture, leaving a real held waiter to register.
	if e := os.Remove(s.Dir + "/interaction-" + existing.RequestID + ".json"); e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	ctx, waitSenders := withInteractionSenders(ctx)
	if delayed == "retry" {
		// Keep the unrelated notification sender at its gate so only the
		// consumer can encounter the injected failure.
		api = interruptPromptCheck(t, api, s, "interaction", false)
	}
	senderStarted, releaseSender, transportDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var gate sync.Once
	if delayed != "" {
		base := api.Client.Transport
		api.Client = &http.Client{Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
			held := false
			if strings.HasSuffix(req.URL.Path, "/capabilities") {
				gate.Do(func() {
					held = true
					close(senderStarted)
					// Hold the actual sender after its durable apply, independently
					// of cancellation, until the resource owner begins teardown.
					<-releaseSender
				})
			}
			if held {
				defer close(transportDone)
			}
			return base.RoundTrip(req)
		})}
	}
	spec := InteractionSpec{Kind: "question", NativeID: "native/question/one", AgentVersion: "2.1.317", Fields: []InteractionField{{ID: "q0", Type: "string", Label: "Q", Required: true}}, SupportedActions: []string{"answer", "release"}, TTL: 120 * time.Second}
	activity := Activity{Agent: "claude", Session: "session", Run: "turn", Instance: "runtime", State: "waiting_input", Reminder: "needs_input", Occurrence: "observed"}
	type result struct {
		d *InteractionDecision
		e error
	}
	done := make(chan result, 1)
	waiterDone := make(chan struct{})
	t.Cleanup(func() {
		if delayed != "complete" {
			cancel()
		}
		<-waiterDone
		close(releaseSender)
		waitSenders()
		cancel()
		// This runs before server.Close and TempDir cleanup, including on Fatal.
		if delayed != "" {
			select {
			case <-senderStarted:
				select {
				case <-transportDone:
				default:
					t.Error("sender join returned before transport settled")
				}
			default:
			}
		}
		if _, e := loadRuns(s); e != nil {
			t.Error("sender did not leave a readable store before cleanup", e)
		}
	})
	go func() {
		defer close(waiterDone)
		d, e := interactionNativeWait(ctx, s, api, existing.Locator, activity, spec)
		done <- result{d, e}
	}()
	var r InteractionRecord
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		entries, _ := os.ReadDir(s.Dir)
		for _, entry := range entries {
			if id, ok := interactionFileID(entry.Name()); ok {
				r, _ = interactionRead(s, id)
				break
			}
		}
		if r.RequestID != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if r.RequestID == "" {
		t.Fatal("no held request")
	}
	if delayed != "" {
		select {
		case <-senderStarted:
		case <-ctx.Done():
			t.Fatal("sender did not reach controlled transport gate")
		}
		db, e := loadRuns(s)
		if e != nil || len(db.Intents) == 0 {
			t.Fatal("blocked sender has no durable reminder responsibility", e)
		}
	}
	f := interactionTestFrame(pairs[0], r)
	if ack, e := interactionCommand(ctx, s, api, "respond", bytes.NewReader(interactionFrameBytes(f))); e != nil || ack.(map[string]any)["state"] != "decision_recorded" {
		t.Fatal(e)
	}
	var delivered *InteractionDecision
	select {
	case got := <-done:
		if got.e != nil || got.d == nil {
			t.Fatal(got.e)
		}
		delivered = got.d
	case <-ctx.Done():
		t.Fatal("waiter did not settle")
	}
	saved, _ := interactionRead(s, r.RequestID)
	if saved.State != "dispatching" || delivered.ResponseJSON != f.ResponseJSON {
		t.Fatal("dispatch not durably claimed")
	}
	// Model a crash after CAS, before native I/O: a re-enumerated native request
	// cannot earn a second dispatch permission, even with a fresh local UUID.
	if d, e := interactionNativeWait(ctx, s, api, existing.Locator, activity, spec); e == nil || d != nil {
		t.Fatal("native replay acquired another dispatch")
	}
	if _, e := interactionCommand(ctx, s, api, "respond", bytes.NewReader(interactionFrameBytes(f))); e != nil {
		t.Fatal("receipt retry should be safe", e)
	}
	if e := writeInteractionOutput(io.Discard, s, InteractionOutput{Value: map[string]any{"answer": "fixture"}, RequestID: r.RequestID}); e != nil {
		t.Fatal(e)
	}
	saved, _ = interactionRead(s, r.RequestID)
	if saved.State != "response_written" || saved.RequestJSON != "" || saved.Frame.ResponseJSON != "" {
		t.Fatal("delivery receipt/scrub missing")
	}
	if delayed != "" {
		select {
		case <-transportDone:
			t.Fatal("sender escaped its gate before native output and cleanup")
		default:
		}
	}
}

func TestInteractionNativeEvidenceCannotInventConsumption(t *testing.T) {
	s, _, _, r := interactionTestSetup(t)
	r.State = "dispatching"
	s.writeJSON("interaction-"+r.RequestID+".json", r)
	expected := `{"Question":"chosen"}`
	if e := interactionSetExpected(s, r.RequestID, "session", "native/call", digest(expected)); e != nil {
		t.Fatal(e)
	}
	if e := interactionConfirmClaude(s, "other-session", "native/call", json.RawMessage(expected), r.Locator); e != nil {
		t.Fatal(e)
	}
	saved, _ := interactionRead(s, r.RequestID)
	if saved.State != "dispatching" {
		t.Fatal("wrong session confirmed")
	}
	if e := interactionConfirmClaude(s, "session", "native/call", json.RawMessage(expected), r.Locator); e != nil {
		t.Fatal(e)
	}
	if e := interactionComplete(s, r.RequestID, "response_written"); e != nil {
		t.Fatal(e)
	}
	saved, _ = interactionRead(s, r.RequestID)
	if saved.State != "native_confirmed" || saved.RequestJSON != "" {
		t.Fatal("late stdout receipt downgraded native evidence")
	}
}

func TestInteractionNamedReadIsolatedFromBadHistory(t *testing.T) {
	s, api, pairs, r := interactionTestSetup(t)
	badID := randomID()
	badPath := filepath.Join(s.Dir, "interaction-"+badID+".json")
	if err := os.WriteFile(badPath, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	read := func(id string) error {
		_, err := interactionCommand(t.Context(), s, api, "status", bytes.NewReader(interactionFrameBytes(InteractionFrame{V: 1, PairID: pairs[0].PairID, RequestID: id})))
		return err
	}
	if err := read(r.RequestID); err != nil {
		t.Fatal("unrelated history blocked original status", err)
	}
	// A new, unrelated expired record remains untouched while the maintenance
	// interval is still fresh. Explicit access to that record scrubs it.
	aged := r
	aged.RequestID, aged.ExpiresAt, aged.State = randomID(), time.Now().Unix()-1, "unavailable"
	path := "interaction-" + aged.RequestID + ".json"
	if err := s.writeJSON(path, aged); err != nil {
		t.Fatal(err)
	}
	if err := read(r.RequestID); err != nil {
		t.Fatal(err)
	}
	stored, err := interactionRead(s, aged.RequestID)
	if err != nil || stored.RequestJSON == "" {
		t.Fatal("named read swept unrelated history", err)
	}
	if err := read(aged.RequestID); err != nil {
		t.Fatal(err)
	}
	stored, err = interactionRead(s, aged.RequestID)
	if err != nil || stored.RequestJSON != "" || stored.State != "expired" {
		t.Fatal("target expiry", err)
	}
	if err := read(badID); err == nil {
		t.Fatal("unverified target readable")
	}
	if raw, err := os.ReadFile(badPath); err != nil || string(raw) != "{" {
		t.Fatal("damaged evidence overwritten", err)
	}
}

func TestInteractionStatusRebuildsDamagedExpiryCursor(t *testing.T) {
	for name, damaged := range map[string]string{
		"truncated":       `{"v":1,"remaining":[`,
		"invalid_version": `{"v":2,"remaining":["invalid-request-id"]}`,
	} {
		t.Run(name, func(t *testing.T) {
			s, api, pairs, live := interactionTestSetup(t)
			var expired []InteractionRecord
			for range 18 {
				r := live
				r.RequestID = randomID()
				r.State, r.ExpiresAt = "dispatching", time.Now().Unix()-60
				f := interactionTestFrame(pairs[0], r)
				r.Frame = &f
				if err := s.writeJSON("interaction-"+r.RequestID+".json", r); err != nil {
					t.Fatal(err)
				}
				expired = append(expired, r)
			}
			path := filepath.Join(s.Dir, interactionCursorFile)
			if err := os.WriteFile(path, []byte(damaged), 0600); err != nil {
				t.Fatal(err)
			}
			for turn := 1; turn <= 2; turn++ {
				query := InteractionFrame{V: 1, PairID: pairs[0].PairID, RequestID: live.RequestID}
				if _, err := interactionCommand(t.Context(), s, api, "status", bytes.NewReader(interactionFrameBytes(query))); err != nil {
					t.Fatal("live request failed", err)
				}
				var cursor interactionCursor
				if err := s.readJSON(interactionCursorFile, &cursor); err != nil || cursor.V != 1 {
					t.Fatal("cursor was not rebuilt", err)
				}
				if turn == 1 && len(cursor.Remaining) != 3 || turn == 2 && len(cursor.Remaining) != 0 {
					t.Fatalf("turn %d: %d records left", turn, len(cursor.Remaining))
				}
				if turn == 1 {
					due := time.Now().Add(-time.Second)
					if err := os.Chtimes(path, due, due); err != nil {
						t.Fatal(err)
					}
				}
			}
			for _, original := range expired {
				r, err := interactionRead(s, original.RequestID)
				if err != nil || r.State != "delivery_unknown" || r.RequestJSON != "" || r.Frame == nil || r.Frame.ResponseJSON != "" ||
					r.Digest != original.Digest || r.Frame.DecisionID != original.Frame.DecisionID {
					t.Fatal("expired record lost its original identity or kept its content", err)
				}
			}
		})
	}
}

func TestInteractionReadOnlyContextAndExpiryCleanup(t *testing.T) {
	s, api, pairs, r := interactionTestSetup(t)
	r.State = "unavailable"
	r.Pairs[pairs[0].PairID] = 0
	r.UnavailableReason = "native_owner_unavailable"
	s.writeJSON("interaction-"+r.RequestID+".json", r)
	v, e := interactionCommand(context.Background(), s, api, "inspect", bytes.NewReader(interactionFrameBytes(InteractionFrame{V: 1, PairID: pairs[0].PairID, RequestID: r.RequestID})))
	if e != nil {
		t.Fatal(e)
	}
	m := v.(map[string]any)
	if m["request_json"] != r.RequestJSON || m["unavailable_reason"] != r.UnavailableReason {
		t.Fatal("read-only context missing")
	}
	r.State = "dispatching"
	r.ExpiresAt = time.Now().Unix() - 1
	r.Frame = &InteractionFrame{ResponseJSON: `{"answers":{"secret":"erase"}}`}
	s.writeJSON("interaction-"+r.RequestID+".json", r)
	if _, e = interactionCommand(context.Background(), s, api, "status", bytes.NewReader(interactionFrameBytes(InteractionFrame{V: 1, PairID: pairs[0].PairID, RequestID: r.RequestID}))); e != nil {
		t.Fatal(e)
	}
	saved, e := interactionRead(s, r.RequestID)
	if e != nil || saved.State != "delivery_unknown" || saved.RequestJSON != "" || saved.Frame.ResponseJSON != "" || saved.Digest == "" {
		t.Fatal("expiry scrub lost tombstone or retained secret", e)
	}
}
func TestInteractionPluginAuthorizeCannotAllocateDispatch(t *testing.T) {
	s, api, pairs, r := interactionTestSetup(t)
	input := map[string]any{"v": 1, "request_id": r.RequestID, "owner_token": r.OwnerToken}
	v, e := interactionCommand(context.Background(), s, api, "authorize", bytes.NewReader(interactionFrameBytes(input)))
	if e != nil || v.(map[string]any)["allowed"] != false {
		t.Fatal("pending native caller allocated dispatch", e)
	}
	r.State = "dispatching"
	f := interactionTestFrame(pairs[0], r)
	r.Frame = &f
	s.writeJSON("interaction-"+r.RequestID+".json", r)
	v, e = interactionCommand(context.Background(), s, api, "authorize", bytes.NewReader(interactionFrameBytes(input)))
	if e != nil || v.(map[string]any)["allowed"] != true {
		t.Fatal("valid plugin grant failed", e)
	}
	s.writeJSON("interaction-policy-v1.json", InteractionPolicy{})
	v, e = interactionCommand(context.Background(), s, api, "authorize", bytes.NewReader(interactionFrameBytes(input)))
	if e != nil || v.(map[string]any)["allowed"] != false {
		t.Fatal("disabled plugin could deliver", e)
	}
	input["owner_token"] = "forged"
	if _, e = interactionCommand(context.Background(), s, api, "authorize", bytes.NewReader(interactionFrameBytes(input))); e == nil {
		t.Fatal("plugin owner forgery")
	}
}

func TestPiGateRevokedDuringNativeWait(t *testing.T) {
	s, api, pairs, existing := interactionTestSetup(t)
	owner := pairs[0]
	row := localAccess{Enabled: true, PiGate: true, Binding: accessBinding(owner), Operation: randomID(), Revision: 1, Generation: 3, Token: randomID()}
	if err := s.writeJSON(accessFile, accessRows{owner.PairID: row}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	ctx, join := withInteractionSenders(ctx)
	done := make(chan struct{})
	var value any
	var err error
	go func() {
		defer close(done)
		value, err = interactionObserve(ctx, s, api, "pi", []byte(`{"adapter_revision":2,"runtime_version":"1.5.1","event":"tool_gate","session_id":"session","run_id":"run","instance_id":"pi-extension","event_id":"observed","tool_use_id":"request","request_id":"request","tool_name":"bash","tool_input":{"command":"echo fixture"},"cwd":"/fixture"}`))
	}()
	defer func() { cancel(); <-done; join() }()
	var pending InteractionRecord
	for pending.RequestID == "" {
		files, readErr := os.ReadDir(s.Dir)
		if readErr != nil {
			t.Fatal(readErr)
		}
		for _, file := range files {
			if id, ok := interactionFileID(file.Name()); ok && id != existing.RequestID {
				pending, readErr = interactionRead(s, id)
				if readErr != nil {
					t.Fatal(readErr)
				}
				break
			}
		}
		if pending.RequestID == "" {
			select {
			case <-done:
				t.Fatal("Pi waiter exited before registration", value, err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	if pending.State != "pending" || pending.Pairs[owner.PairID] != row.Generation {
		t.Fatal("missing original Pi participant")
	}
	row.PiGate = false
	if err := s.writeJSON(accessFile, accessRows{owner.PairID: row}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	decision, ok := value.(map[string]any)
	saved, readErr := interactionRead(s, pending.RequestID)
	if err != nil || !ok || decision["action"] != "deny" || readErr != nil || saved.State != "native_cancelled" {
		t.Fatal("revoked Pi gate did not cancel its held request", value, err, saved.State, readErr)
	}
}

func TestPiReleasedConfirmationRequiresOriginalGrant(t *testing.T) {
	s, api, pairs, r := interactionTestSetup(t)
	owner := pairs[0]
	row := localAccess{Enabled: true, PiGate: true, Binding: accessBinding(owner), Operation: randomID(), Revision: 1, Generation: 3, Token: randomID()}
	save := func(name string, value any) {
		t.Helper()
		if err := s.writeJSON(name, value); err != nil {
			t.Fatal(err)
		}
	}
	save(accessFile, accessRows{owner.PairID: row})
	save("interaction-policy-v1.json", InteractionPolicy{pairs[1].PairID: {"pi": {"approval": 3}}})
	r.Agent, r.Kind, r.State, r.RequestJSON = "pi", "approval", "released", ""
	frame := interactionTestFrame(owner, r)
	frame.Action = "release"
	r.Frame = &frame
	save("interaction-"+r.RequestID+".json", r)
	input := interactionFrameBytes(map[string]any{"v": 1, "owner_token": r.OwnerToken, "request_id": r.RequestID})
	check := func(want bool) {
		t.Helper()
		v, err := interactionCommand(t.Context(), s, api, "authorize", bytes.NewReader(input))
		if err != nil || v.(map[string]any)["allowed"] != want {
			t.Fatalf("released Pi authorization = %v, %v; want %t", v, err, want)
		}
	}
	check(true)
	row.PiGate = false
	save(accessFile, accessRows{owner.PairID: row})
	check(false) // Separate consent was revoked while the confirmation was open.
	row.PiGate, row.Generation = true, 4
	save(accessFile, accessRows{owner.PairID: row})
	check(false) // Another Pair or a later generation cannot complete this release.
}

func TestInteractionNativeOwnerMustMatchBirth(t *testing.T) {
	s, api, _, r := interactionTestSetup(t)
	spec := InteractionSpec{Kind: "question", Fields: []InteractionField{{ID: "q0", Type: "string", Label: "Q", Required: true}}, SupportedActions: []string{"answer"}, OwnerPID: os.Getppid(), OwnerBirth: "different-runtime"}
	a := Activity{Agent: "claude", Session: "s", Run: "r", Instance: "i"}
	if _, e := interactionNativeWait(context.Background(), s, api, r.Locator, a, spec); e == nil || e.Error() != "interaction_owner_mismatch" {
		t.Fatal("untrusted native owner accepted", e)
	}
}

func TestInteractionNewGrantDoesNotLoseHintToOldCapabilityCache(t *testing.T) {
	testFreshInteractionHint(t, "")
}

func TestInteractionFirstFlushRetainsHintAfterTemporaryFailure(t *testing.T) {
	testFreshInteractionHint(t, "recover")
}

func TestInteractionFirstFlushDoesNotAlertAfterResolution(t *testing.T) {
	testFreshInteractionHint(t, "resolved")
}

// Run the native waiter without a Runtime or another flush. Only its own
// sender can recover the unsealed reminder while the terminal is blocked.
func TestInteractionNativeWaitRetriesReminderReads(t *testing.T) {
	for _, failure := range []string{"policy", "grant", "resolved"} {
		t.Run(failure, func(t *testing.T) {
			claudeNotifyEnvironment(t)
			s := testStore(t)
			id, err := s.installation()
			if err != nil {
				t.Fatal(err)
			}
			l, err := captureTarget(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			ctx, join := withInteractionSenders(ctx)
			p := testPair(id, "")
			var mu sync.Mutex
			var grants, policies, reminders int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.HasSuffix(r.URL.Path, "/interaction-capabilities"):
					grants++
					if grants == 2 && failure != "policy" {
						if failure == "resolved" {
							entries, _ := os.ReadDir(s.Dir)
							for _, entry := range entries {
								if request, ok := interactionFileID(entry.Name()); ok {
									if err := interactionComplete(s, request, "native_cancelled"); err != nil {
										t.Error(err)
									}
								}
							}
						}
						w.WriteHeader(http.StatusServiceUnavailable)
						printJSON(w, map[string]any{"error": "unavailable"})
						return
					}
					printJSON(w, interactionTestGrant(p))
				case strings.HasSuffix(r.URL.Path, "/capabilities"):
					policies++
					if policies == 1 && failure == "policy" {
						w.WriteHeader(http.StatusServiceUnavailable)
						printJSON(w, map[string]any{"error": "unavailable"})
						return
					}
					c := activityCaps(p)
					c["policy"].(map[string]any)["needs_input"] = true
					printJSON(w, c)
				default:
					var event Envelope
					if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
						t.Error(err)
					}
					if event.Kind == "needs_input" {
						reminders++
						key := deliveryKey(p.PairID, event.EventID)
						shard, err := s.loadShard(key)
						if err != nil || shard.Records[key].Interaction == nil {
							t.Error("lost interactive action during retry", err)
						}
						cancel()
					}
					printJSON(w, map[string]any{"v": 2, "event_id": event.EventID, "state": "accepted", "outbox_handoff": true})
				}
			}))
			defer server.Close()
			p.APIURL = server.URL
			if err := s.savePair(ctx, p); err != nil {
				t.Fatal(err)
			}
			if err := s.writeJSON("interaction-policy-v1.json", InteractionPolicy{p.PairID: {"claude": {"question": 3}}}); err != nil {
				t.Fatal(err)
			}
			spec := InteractionSpec{Kind: "question", NativeID: "native/question/one", AgentVersion: "2.1.317", Fields: []InteractionField{{ID: "q0", Type: "string", Label: "Q", Required: true}}, SupportedActions: []string{"answer", "release"}}
			a := Activity{Agent: "claude", Session: "session", Run: "turn", Instance: "runtime", State: "waiting_input", Reminder: "needs_input", Occurrence: "observed"}
			_, err = interactionNativeWait(ctx, s, API{server.Client()}, l, a, spec)
			join()
			mu.Lock()
			defer mu.Unlock()
			if failure == "resolved" {
				if reminders != 0 || grants != 2 {
					t.Fatal("retried after completion", grants, reminders, err)
				}
			} else if reminders != 1 || failure == "grant" && grants < 3 || failure == "policy" && policies < 2 {
				t.Fatal("missing or duplicated live reminder", grants, policies, reminders, err)
			}
		})
	}
}

func testFreshInteractionHint(t *testing.T, mode string) {
	t.Helper()
	s := testStore(t)
	id, _ := s.installation()
	p := testPair(id, "")
	posts := 0
	var grantChecks int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "interaction-capabilities") {
			grantChecks++
			if mode != "" && grantChecks == 1 {
				w.WriteHeader(503)
				printJSON(w, map[string]any{"error": "unavailable"})
				return
			}
			printJSON(w, interactionTestGrant(p))
			return
		}
		if strings.HasSuffix(r.URL.Path, "capabilities") {
			caps := activityCaps(p)
			caps["policy"].(map[string]any)["needs_input"] = mode == "resolved"
			printJSON(w, caps)
			return
		}
		var event Envelope
		if json.NewDecoder(r.Body).Decode(&event) != nil {
			t.Error("bad envelope")
		}
		if event.Kind == "needs_input" {
			posts++
		}
		printJSON(w, map[string]any{"v": 2, "event_id": event.EventID, "state": "accepted", "outbox_handoff": true})
	}))
	defer server.Close()
	p.APIURL = server.URL
	s.savePair(context.Background(), p)
	stale := RunCapabilities{V: 2, Enabled: true, States: true, Inbox: true, PolicyGeneration: 2, CapabilityGeneration: 1, ExpiresAt: time.Now().Unix() + 60, Approvals: map[string]bool{}}
	cacheKey := digest(p.APIURL + "\x00" + p.PairID + "\x00" + p.InstallationID + "\x00" + p.SendToken)
	s.writeJSON("capabilities-cache-v2.json", map[string]capabilityCacheEntry{cacheKey: {Value: stale, Until: time.Now().Unix() + 60}})
	l := fixtureLocator()
	l.InstallationID = id
	r := InteractionRecord{V: 1, RequestID: randomID(), Digest: digest("{}"), Kind: "question", Agent: "claude", RequestJSON: "{}", Locator: l, State: "pending", ExpiresAt: time.Now().Unix() + 120, Pairs: map[string]int64{p.PairID: 3}}
	// A fresh actionable reminder requires its actual local grant and live waiter.
	r.PID, r.ParentPID = os.Getpid(), os.Getppid()
	r.Birth, _ = processIdentity(r.PID)
	r.ParentBirth, _ = processIdentity(r.ParentPID)
	if err := s.writeJSON("interaction-policy-v1.json", InteractionPolicy{p.PairID: {"claude": {"question": 3}}}); err != nil {
		t.Fatal(err)
	}
	s.writeJSON("interaction-"+r.RequestID+".json", r)
	a := Activity{Agent: "claude", Session: "s", Run: "r", Instance: "i", Occurrence: "fresh-grant", RequestID: "native-one", State: "waiting_input", Reminder: "needs_input", Interaction: &InteractionHint{V: 1, RequestID: r.RequestID, Digest: r.Digest, Kind: r.Kind, ExpiresAt: r.ExpiresAt}}
	e := publishActivity(context.Background(), s, API{server.Client()}, l, a)
	if mode != "" {
		db, err := loadRuns(s)
		if e == nil || err != nil || len(db.Intents) == 0 || posts != 0 {
			t.Fatal("temporary failure did not preserve the actionable intent", e, err)
		}
		if mode == "resolved" {
			if err := interactionComplete(s, r.RequestID, "native_cancelled"); err != nil {
				t.Fatal(err)
			}
		}
		e = flushRunSnapshots(context.Background(), s, API{server.Client()})
	}
	if e != nil {
		t.Fatal(e)
	}
	if mode == "resolved" {
		if posts != 0 {
			t.Fatal("a resolved question became a stale generic alert")
		}
	} else if posts != 1 {
		t.Fatal("fresh interaction grant was downgraded by stale observation cache", posts)
	}
}

func TestInteractionNumericConditionUsesNativeValueEquality(t *testing.T) {
	spec := InteractionSpec{Kind: "form", SupportedActions: []string{"answer"}, Fields: []InteractionField{{ID: "n", Type: "number", Label: "N", Required: true}, {ID: "text", Type: "string", Label: "Text", Required: true, When: []InteractionCondition{{FieldID: "n", Op: "eq", Value: json.RawMessage(`1.0`)}}}}}
	if e := interactionAnswers(spec, "answer", `{"answers":{"n":1,"text":"active"}}`); e != nil {
		t.Fatal(e)
	}
	if e := interactionAnswers(spec, "answer", `{"answers":{"n":1}}`); e == nil {
		t.Fatal("numeric lexical difference hid a required field")
	}
}
