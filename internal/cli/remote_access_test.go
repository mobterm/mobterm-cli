package cli

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func testAccessFrame(p Pair, operation string, expected, generation int64, enabled, pi bool) accessFrame {
	f := accessFrame{V: 1, Origin: p.APIURL, Installation: p.InstallationID, Pair: p.PairID, Nonce: randomID(), Expires: time.Now().Unix() + 55}
	if operation != "" {
		f.Operation, f.Expected, f.Generation, f.Enabled, f.PiGate = operation, &expected, &generation, &enabled, &pi
	}
	return f
}
func testAccessCall(t *testing.T, s Store, api API, p Pair, f accessFrame) (map[string]any, error) {
	t.Helper()
	key, err := decode64(p.EncryptionKey, 32)
	if err != nil {
		t.Fatal(err)
	}
	op := "configuration"
	if f.Operation != "" {
		op = "apply"
	}
	f.Proof, err = f.proof(key, op)
	if err != nil {
		t.Fatal(err)
	}
	result, err := accessCommand(t.Context(), s, api, op, bytes.NewReader(framed(f)))
	m, _ := result.(map[string]any)
	return m, err
}
func TestRemoteAccessPairMigrationReplayAndDeny(t *testing.T) {
	s := testStore(t)
	installation, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	op := randomID()
	var pair Pair
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/pairs/"+pair.PairID+"/remote-access" || r.Header.Get("Authorization") != "Bearer "+pair.SendToken {
			t.Error("wrong Pair or credentials")
			w.WriteHeader(401)
			return
		}
		printJSON(w, map[string]any{"v": 1, "pair_id": pair.PairID, "installation_id": installation, "device_id": "device_fixture_00001", "mode": "unified", "profile": "standard-v1", "operation_id": op, "policy_generation": 3, "pi_gate": false, "notifications_enabled": true, "expires_at": time.Now().Unix() + 55})
	}))
	defer server.Close()
	pair = testPair(installation, server.URL)
	other := pair
	other.PairID = randomID()
	for _, p := range []Pair{pair, other} {
		if err = s.savePair(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	api := API{server.Client()}
	legacy := InteractionPolicy{pair.PairID: {"pi": {"approval": 2}}, other.PairID: {"pi": {"approval": 1}}}
	if err = s.writeJSON("interaction-policy-v1.json", legacy); err != nil {
		t.Fatal(err)
	}
	read := testAccessFrame(pair, "", 0, 0, false, false)
	before := providerSnapshot(t, s.Dir)
	state, err := testAccessCall(t, s, api, pair, read)
	if err != nil || state["mode"] != "legacy" || state["revision"] != int64(0) || !reflect.DeepEqual(state["legacy_interactions"], legacy[pair.PairID]) || !reflect.DeepEqual(before, providerSnapshot(t, s.Dir)) {
		t.Fatalf("legacy read changed state, err=%v", err)
	}
	start := testAccessFrame(pair, op, 0, 3, true, false)
	state, err = testAccessCall(t, s, api, pair, start)
	if err != nil || state["projection_complete"] != true || state["revision"] != int64(1) {
		t.Fatal(state, err)
	}
	m, err := localInteractions(s, "")
	if err != nil || m[pair.PairID]["pi"]["approval"] != 0 || m[pair.PairID]["claude"]["question"] != 3 || m[other.PairID]["pi"]["approval"] != 1 {
		t.Fatal(m, err)
	}
	a, err := localApprovals(s, "")
	if err != nil || a[pair.PairID]["codex"] != 3 || a[pair.PairID]["pi"] != 0 {
		t.Fatal(a, err)
	}
	replies, err := localReplyActivations(s, "")
	if err != nil || replies[pair.PairID][appendScope].Generation != 3 || replies[pair.PairID]["claude"].Token == "" {
		t.Fatal("missing activations", err)
	}
	snapshot := providerSnapshot(t, s.Dir)
	if _, err = testAccessCall(t, s, api, pair, start); err != nil || !reflect.DeepEqual(snapshot, providerSnapshot(t, s.Dir)) {
		t.Fatal("replay changed source tokens or local store", err)
	}
	if accessQuery(s, pair, "caps") != "caps?access_generation=3" || accessQuery(s, other, "caps") != "caps" {
		t.Fatal("incorrect generation negotiation")
	}
	// A writer for another legacy Pair must never serialize the migrated
	// positive rights into the legacy files.
	if _, err = interactionConfigure(t.Context(), s, api, bytes.NewReader(framed(map[string]any{"v": 1, "pair_id": other.PairID, "agent": "pi", "kind": "approval", "enabled": false}))); err != nil {
		t.Fatal(err)
	}
	raw, err := readPairMap[map[string]map[string]int64](s, "interaction-policy-v1.json")
	if err != nil || raw[pair.PairID] != nil {
		t.Fatal("legacy projection grants authority", err)
	}
	for _, command := range []string{"interaction", "approval", "reply"} {
		var err error
		switch command {
		case "interaction":
			_, err = interactionConfigure(t.Context(), s, api, bytes.NewReader(framed(map[string]any{"v": 1, "pair_id": pair.PairID, "agent": "pi", "kind": "approval", "enabled": false})))
		case "approval":
			_, err = approvalCommand(t.Context(), s, api, "configure", bytes.NewReader(framed(ApprovalConfig{V: 2, PairID: pair.PairID, Agent: "claude"})))
		case "reply":
			_, err = replyCommand(t.Context(), s, api, "configure", bytes.NewReader(framed(replyTestConfig(pair, 3, 0, false))))
		}
		if err == nil || err.Error() != "unified_configuration_required" {
			t.Fatal(command, err)
		}
	}
	deny := testAccessFrame(pair, randomID(), 1, 3, false, false)
	// The off transition has no dependency on API availability.
	if _, err = testAccessCall(t, s, API{}, pair, deny); err != nil {
		t.Fatal(err)
	}
	// An old setter trying to re-enable receives the upgrade fence even when
	// the network cannot be queried; its stale proposal is never sent.
	if _, err := interactionConfigure(t.Context(), s, API{}, bytes.NewReader(framed(map[string]any{"v": 1, "pair_id": pair.PairID, "agent": "pi", "kind": "approval", "enabled": true, "policy_generation": 3}))); err == nil || err.Error() != "unified_configuration_required" {
		t.Fatal("legacy enable bypassed the fence", err)
	}
	if accessQuery(s, pair, "caps") != "caps" || accessGenerationCurrent(s, pair.PairID, 3) {
		t.Fatal("local deny admitted a request")
	}
	m, err = localInteractions(s, "")
	if err != nil || len(m[pair.PairID]) != 0 {
		t.Fatal(m, err)
	}
	if _, err = testAccessCall(t, s, api, pair, start); err == nil {
		t.Fatal("late enable replaced deny")
	}
	conflict := testAccessFrame(pair, deny.Operation, 1, 4, false, false)
	if _, err = testAccessCall(t, s, api, pair, conflict); err == nil || err.Error() != "access_operation_conflict" {
		t.Fatal("same operation changed semantic payload", err)
	}
	start = testAccessFrame(pair, randomID(), 2, 4, true, false)
	if _, err = testAccessCall(t, s, api, pair, start); err == nil {
		t.Fatal("stale cloud receipt accepted")
	}
}
func TestRemoteAccessMutedPiReduction(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		unified, enabled, pi   bool
		requestPi, shouldApply bool
	}{
		{"legacy", false, false, false, false, false},
		{"locally-off", true, false, false, false, false},
		{"already-standard-new-operation", true, true, false, false, false},
		{"add-gate", true, true, false, true, false},
		{"remove-gate", true, true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t)
			id, err := s.installation()
			if err != nil {
				t.Fatal(err)
			}
			var p Pair
			op := randomID()
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				printJSON(w, map[string]any{"v": 1, "installation_id": id, "pair_id": p.PairID, "device_id": "device_fixture_00001", "mode": "unified", "profile": "standard-v1", "operation_id": op, "policy_generation": 2, "pi_gate": tc.requestPi, "notifications_enabled": false, "expires_at": time.Now().Unix() + 55})
			}))
			defer server.Close()
			p = testPair(id, server.URL)
			if err = s.savePair(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			var rev int64
			if tc.unified {
				rev = 1
				row := localAccess{Binding: accessBinding(p), Operation: randomID(), Revision: rev, Generation: 1, Enabled: tc.enabled, PiGate: tc.pi}
				if row.Enabled {
					row.Token = randomID()
				}
				if err = s.writeJSON(accessFile, accessRows{p.PairID: row}); err != nil {
					t.Fatal(err)
				}
			}
			frame := testAccessFrame(p, op, rev, 2, true, tc.requestPi)
			before := providerSnapshot(t, s.Dir)
			res, err := testAccessCall(t, s, API{server.Client()}, p, frame)
			if !tc.shouldApply {
				if err == nil || err.Error() != "access_grant_unconfirmed" || !reflect.DeepEqual(before, providerSnapshot(t, s.Dir)) {
					t.Fatal("muted Pair gained authority", res, err)
				}
				return
			}
			if err != nil || res["enabled"] != true || res["pi_gate"] != false || res["revision"] != rev+1 {
				t.Fatal("Pi revoke did not commit", res, err)
			}
			after := providerSnapshot(t, s.Dir)
			if _, err = testAccessCall(t, s, API{server.Client()}, p, frame); err != nil || !reflect.DeepEqual(after, providerSnapshot(t, s.Dir)) {
				t.Fatal("Pi revoke replay changed the committed state", err)
			}
		})
	}
}

func TestRemoteAccessProjectionFailureAndRetirement(t *testing.T) {
	s := testStore(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	p := testPair(id, "https://example.invalid")
	if err = s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	// A projection repair can be retried with the original identity. The
	// canonical tombstone already excludes every new legacy configure.
	path := filepath.Join(s.Dir, "interaction-policy-v1.json")
	if err = os.WriteFile(path, []byte("bad"), 0600); err != nil {
		t.Fatal(err)
	}
	off := testAccessFrame(p, randomID(), 0, 0, false, false)
	res, err := testAccessCall(t, s, API{}, p, off)
	if err == nil || res["configuration_saved"] != true || res["projection_complete"] != false || legacyWriterAllowed(s, p.PairID) == nil {
		t.Fatal(res, err)
	}
	if err = s.writeJSON("interaction-policy-v1.json", InteractionPolicy{}); err != nil {
		t.Fatal(err)
	}
	res, err = testAccessCall(t, s, API{}, p, off)
	if err != nil || res["projection_complete"] != true || res["revision"] != int64(1) {
		t.Fatal(res, err)
	}
	bad := testAccessFrame(p, "", 0, 0, false, false)
	bad.Proof = strings.Repeat("a", 44)
	if _, err := accessCommand(t.Context(), s, API{}, "configuration", bytes.NewReader(framed(bad))); err == nil {
		t.Fatal("unsigned read accepted")
	}
	if err = s.retirePair(t.Context(), p.PairID, "revoked", false); err != nil {
		t.Fatal(err)
	}
	if _, err = testAccessCall(t, s, API{}, p, off); err == nil {
		t.Fatal("retired pair accepted stale configuration")
	}
	if rows, err := readAccess(s); err != nil || len(rows) != 0 {
		t.Fatal("retired authority retained", err)
	}
}

func TestRemoteAccessFrozenNotificationRevalidatesBeforePOST(t *testing.T) {
	s, _, pairs, r := interactionTestSetup(t)
	p := pairs[0]
	var posts, grants int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "interaction-capabilities") {
			grants++
			// The policy changes after local lease acquisition and while the
			// current cloud reply is in flight. Even a positive reply must lose.
			if err := s.writeJSON("interaction-policy-v1.json", InteractionPolicy{}); err != nil {
				t.Error(err)
			}
			printJSON(w, interactionTestGrant(p))
			return
		}
		if req.Method == "POST" {
			posts++
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	p.APIURL = server.URL
	if err := s.writeJSON("pairs.json", map[string]Pair{p.PairID: p}); err != nil {
		t.Fatal(err)
	}
	h := &InteractionHint{V: 1, RequestID: r.RequestID, Digest: r.Digest, Kind: r.Kind, ExpiresAt: r.ExpiresAt}
	now := time.Now().Unix()
	payload := RunPayload{V: 2, Agent: r.Agent, State: "waiting_input", OccurredAt: now, Locator: r.Locator, Revision: 1, StreamID: randomID(), Interaction: h}
	key, _ := decode64(p.EncryptionKey, 32)
	e, err := sealRun(key, Envelope{V: 2, PairID: p.PairID, EventID: randomID(), Kind: "needs_input", StreamID: payload.StreamID, Revision: 1, CapabilityGeneration: 1, ExpiresAt: now + 60}, payload, nil)
	if err != nil {
		t.Fatal(err)
	}
	d, err := enqueueRunReminder(t.Context(), s, RunIntent{Payload: payload, Envelope: &e})
	if err != nil {
		t.Fatal(err)
	}
	if d.Interaction == nil || !d.InteractionChecked {
		t.Fatal("frozen locally actionable hint missing")
	}
	// Simulate a queued record written by a pre-upgrade CLI.
	d, err = updateDelivery(t.Context(), s, p.PairID, e.EventID, func(d *delivery) error { d.Interaction = nil; d.InteractionChecked = false; return nil })
	if err != nil {
		t.Fatal(err)
	}
	res, _ := deliverAttempt(t.Context(), s, API{server.Client()}, d)
	if res["state"] != "disabled" || posts != 0 || grants != 1 {
		t.Fatalf("stale interaction posted: %v, posts %d, grants %d", res, posts, grants)
	}
}

func TestRemoteAccessIsolatesUnreadableLegacyGrants(t *testing.T) {
	s, api, pairs, r := interactionTestSetup(t)
	migrated, legacy := pairs[0], pairs[1]
	row := localAccess{Binding: accessBinding(migrated), Operation: randomID(), Revision: 1, Generation: 3, Enabled: true, Token: randomID()}
	if err := s.writeJSON(accessFile, accessRows{migrated.PairID: row}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"approval-policy-v2.json", "interaction-policy-v1.json", "reply-activations-v1.json"} {
		if err := os.WriteFile(filepath.Join(s.Dir, name), []byte("invalid"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	hint := ApprovalRequest{Locator: r.Locator, Agent: "codex"}
	if err := approvalEligible(t.Context(), s, api, migrated, hint, 3); err != nil {
		t.Fatal("migrated approval", err)
	}
	if err := interactionEligible(t.Context(), s, api, migrated, r, 3); err != nil {
		t.Fatal("migrated interaction", err)
	}
	grant := InteractionCapabilities{Enabled: true, PolicyGeneration: 3, Interactions: map[string]map[string]bool{"claude": {"followupMessage": true}}}
	reply := replyRecord{Agent: "claude", Pairs: map[string]string{migrated.PairID: row.Token, legacy.PairID: row.Token}}
	if reason := replyGrantReason(s, reply, migrated, grant); reason != "" {
		t.Fatal("migrated reply", reason)
	}
	if err := approvalEligible(t.Context(), s, api, legacy, hint, 3); err == nil {
		t.Fatal("legacy approval accepted")
	}
	if err := interactionEligible(t.Context(), s, api, legacy, r, 3); err == nil {
		t.Fatal("legacy interaction accepted")
	}
	if reason := replyGrantReason(s, reply, legacy, grant); reason != "policy_unconfirmed" {
		t.Fatal("legacy reply", reason)
	}
	if got := doctorInteractions(t.Context(), s, migrated, doctorOptions{}); got.Status != "pass" || got.Details["claude"] == "" {
		t.Fatal("migrated diagnostics", got)
	}
	if got := doctorInteractions(t.Context(), s, legacy, doctorOptions{}); got.Reason != "interaction_policy_invalid" {
		t.Fatal("legacy diagnostics", got)
	}
	recipients, err := localInteractions(s, "")
	if err == nil || len(recipients) != 1 || recipients[migrated.PairID]["claude"]["question"] != 3 || recipients[migrated.PairID]["pi"]["approval"] != 0 {
		t.Fatal("mixed audience lost verified scopes or discarded unreadable legacy status", recipients, err)
	}

	// An ineligible local binding or canonical damage must never restore
	// permissions left by an older writer.
	if err := s.writeJSON("approval-policy-v2.json", map[string]map[string]int64{migrated.PairID: {"codex": 3}}); err != nil {
		t.Fatal(err)
	}
	row.Binding = accessBinding(legacy)
	if err := s.writeJSON(accessFile, accessRows{migrated.PairID: row}); err != nil {
		t.Fatal(err)
	}
	if approvalLocalAuthority(s, migrated, "codex") {
		t.Fatal("replaced Pair binding admitted a stale approval")
	}
	if err := os.WriteFile(filepath.Join(s.Dir, accessFile), []byte("invalid"), 0600); err != nil {
		t.Fatal(err)
	}
	if approvalLocalAuthority(s, migrated, "codex") || doctorInteractions(t.Context(), s, migrated, doctorOptions{}).Reason != "interaction_policy_invalid" {
		t.Fatal("damaged canonical record admitted a legacy grant or skipped diagnosis")
	}
}
