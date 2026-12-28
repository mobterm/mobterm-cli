package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRuntimePersistentConnectorRecoversInterruptedRotation(t *testing.T) {
	var old, proposed string
	var posts atomic.Int32
	var lost atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/rotate") && token == old {
			var body struct {
				Hash string `json:"connector_hash"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			proposed = body.Hash
			posts.Add(1)
			w.WriteHeader(503)
			return
		}
		id := strings.Split(r.URL.Path, "/")[4]
		if token == old && proposed == "" {
			printJSON(w, map[string]any{"runtime_id": id, "credential_generation": 1})
			return
		}
		if !lost.Load() && digest(token) == proposed {
			printJSON(w, map[string]any{"runtime_id": id, "credential_generation": 2})
			return
		}
		w.WriteHeader(401)
	}))
	defer server.Close()
	s, _, _ := runtimeFixture(t, server.URL)
	key := digest(server.URL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	r.Executable, err = os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r.Epoch = newRuntimeUUID()
	pairID := randomID()
	grant := runtimeGrant{KeyDigest: digest("fixture"), Confirmed: true, Generation: 8, OperationID: newRuntimeUUID()}
	r.Grants[pairID] = grant
	old = r.Connector
	save := func() {
		t.Helper()
		if err := saveRuntimeRecord(s, key, r); err != nil {
			t.Fatal(err)
		}
	}
	recoverPending := func() error { return recoverRuntimeConnector(t.Context(), s, key, r, server.Client()) }
	r.ConnectorIssuedAt = 0
	save()
	if err := recoverPending(); err == nil || posts.Load() != 0 {
		t.Fatal("rotation accepted a missing issue time")
	}
	r.ConnectorIssuedAt = time.Now().Unix()
	save()
	if err = recoverPending(); err != nil || posts.Load() != 0 {
		t.Fatal("early rotation")
	}
	r.ConnectorIssuedAt = time.Now().Add(-10 * 365 * 24 * time.Hour).Unix()
	save()
	if err = recoverPending(); err != nil || posts.Load() != 0 {
		t.Fatal("age triggered a connector rotation")
	}
	lost.Store(true)
	if err = rotateRuntimeConnector(t.Context(), s, key, &r, server.Client()); err == nil {
		t.Fatal("unverified rotation")
	}
	disk, err := readRuntimeRecord(s, key)
	if err != nil || disk.PendingRotation == nil || disk.Connector != old || posts.Load() != 1 {
		t.Fatal("missing rotation intent")
	}
	lost.Store(false)
	if err = recoverPending(); err != nil {
		t.Fatal(err)
	}
	after, err := readRuntimeRecord(s, key)
	if err != nil || after.Generation != r.Generation || after.ID != r.ID || after.CredentialGeneration != 2 || after.Connector == old || after.PendingRotation != nil || after.Grants[pairID].OperationID != grant.OperationID || after.Grants[pairID].Generation != 8 || after.ConnectorIssuedAt <= r.ConnectorIssuedAt || posts.Load() != 1 {
		t.Fatal("rotation changed identity, replayed or lost consent")
	}
}

func TestRuntimeConnectorRotationDefersDuringMaintenance(t *testing.T) {
	s, _, _ := runtimeFixture(t, "https://relay.invalid")
	key := digest("https://relay.invalid")
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	active := runtimeGrant{KeyDigest: digest("fixture"), Confirmed: true}
	r.Grants[randomID()] = active
	if !rotationWindowOpen(s, key, r, now) {
		t.Fatal("idle connector did not become eligible")
	}
	r.ManualStop = true
	if !rotationWindowOpen(s, key, r, now) {
		t.Fatal("manual stop blocked local credential replacement")
	}
	r.ManualStop = false
	enrolling := randomID()
	r.Grants[enrolling] = runtimeGrant{KeyDigest: digest("enrolling")}
	if rotationWindowOpen(s, key, r, now) {
		t.Fatal("rotation during enrollment")
	}
	delete(r.Grants, enrolling)
	j, err := loadManagementOperations[lifecycleWork](s, key, lifecycleJournalKind, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"accepted", "executing", "completed"} {
		j.Entries[digest("request")] = managementEntry[lifecycleWork]{Owner: digest("owner"), Digest: digest("payload"), Created: now, Receipt: &lifecycleWork{Result: lifecycleResult{State: state}}}
		if err := j.save(s, key, lifecycleJournalKind); err != nil {
			t.Fatal(err)
		}
		if rotationWindowOpen(s, key, r, now) != (state == "completed") {
			t.Errorf("unexpected rotation eligibility during %s", state)
		}
	}
}

func TestRuntimeEnrollmentSerializesManualAndInterruptedConnectorRotation(t *testing.T) {
	s, q, status := runtimeFixture(t, "https://relay.invalid")
	key := digest(q.APIURL)
	read := func() runtimeRecord {
		t.Helper()
		r, err := readRuntimeRecord(s, key)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	initial := read()
	first := testPair(q.InstallationID, q.APIURL)
	if err := s.savePair(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	q.PairID, q.OperationID, q.Generation, q.GrantGeneration = first.PairID, newRuntimeUUID(), &status.Generation, 1
	if _, err := manageRuntime(t.Context(), s, "enroll", q, false); err != nil {
		t.Fatal(err)
	}
	if _, err := manageRuntime(t.Context(), s, "confirm-enrollment", q, false); err != nil {
		t.Fatal(err)
	}
	second := testPair(q.InstallationID, q.APIURL)
	second.PairID = randomID()
	if err := s.savePair(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	status.Generation = read().Generation
	q.PairID, q.OperationID = second.PairID, newRuntimeUUID()
	receipt, err := manageRuntime(t.Context(), s, "enroll", q, false)
	if err != nil {
		t.Fatal(err)
	}
	before := read()
	transport := http.DefaultTransport
	defer func() { http.DefaultTransport = transport }()
	var reads int
	next := randomID()
	committed := false
	http.DefaultTransport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != "/runtime/v1/connect/"+initial.ID+"/credential" {
			t.Fatal("unexpected rotation POST during enrollment")
		}
		reads++
		token, generation := initial.Connector, 1
		if committed {
			token, generation = next, 2
		}
		if req.Header.Get("Authorization") != "Bearer "+token {
			return releaseResponse(401, nil), nil
		}
		data, _ := json.Marshal(map[string]any{"runtime_id": initial.ID, "credential_generation": generation})
		return releaseResponse(200, data), nil
	})
	rotate := func() error {
		_, err := manageRuntime(t.Context(), s, "rotate-connector", runtimeRequest{V: 1, APIURL: q.APIURL, InstallationID: q.InstallationID}, true)
		return err
	}
	if err := rotate(); err == nil || err.Error() != "runtime_rotation_deferred" {
		t.Fatal("manual rotation ignored an unconfirmed Pair")
	}
	if after := read(); reads != 0 || after.PendingRotation != nil || after.Connector != initial.Connector || after.Generation != before.Generation {
		t.Fatal("a deferred rotation left side effects")
	}
	// Simulate an older CLI with both a durable proposal and an unconfirmed
	// grant. Only positive proof of the installed token permits its receipt.
	before.PendingRotation = &runtimeRotation{Token: next, Expected: 1}
	if err := saveRuntimeRecord(s, key, before); err != nil {
		t.Fatal(err)
	}
	if err := rotate(); err == nil || err.Error() != "runtime_rotation_deferred" || reads != 1 {
		t.Fatal("retried POST before enrollment confirmation")
	}
	if replay, err := manageRuntime(t.Context(), s, "enroll", q, false); err != nil || replay.ConnectorHash != receipt.ConnectorHash || reads != 2 {
		t.Fatal("cannot recover an enrollment with the verified original credential", err)
	}
	committed = true
	if _, err := manageRuntime(t.Context(), s, "enroll", q, false); err == nil || err.Error() != "runtime_rotation_unconfirmed" {
		t.Fatal("replayed an obsolete enrollment descriptor")
	}
	replacement := q
	replacement.PairID, replacement.OperationID, replacement.GrantGeneration, replacement.Generation = first.PairID, newRuntimeUUID(), 2, &before.Generation
	if _, err := manageRuntime(t.Context(), s, "enroll", replacement, false); err == nil || err.Error() != "runtime_rotation_unconfirmed" ||
		!read().Grants[first.PairID].Confirmed {
		t.Fatal("issued a new grant before verifying the pending credential")
	}
	if err := rotate(); err != nil {
		t.Fatal(err)
	}
	replay, err := manageRuntime(t.Context(), s, "enroll", q, false)
	if err != nil || replay.ConnectorHash != digest(next) || replay.CredentialGeneration != 2 ||
		replay.EnrollmentID != receipt.EnrollmentID || replay.GrantGeneration != receipt.GrantGeneration ||
		read().Grants[q.PairID].Confirmed {
		t.Fatal("rotation failed to preserve the pending enrollment identity", err)
	}
}

func TestRuntimeManualRotationPreservesExplicitStop(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://relay.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	p := testPair(q.InstallationID, q.APIURL)
	if err = s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	r.Grants[p.PairID] = runtimeGrant{Generation: 1, KeyDigest: digest(p.EncryptionKey), Confirmed: true}
	if err = saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	stopped, err := manageRuntime(t.Context(), s, "stop", q, true)
	if err != nil || !stopped.ManualStop {
		t.Fatal("could not stop fixture", err)
	}
	transport := http.DefaultTransport
	defer func() { http.DefaultTransport = transport }()
	var proposal string
	http.DefaultTransport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		switch {
		case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/rotate") && token == r.Connector && proposal == "":
			var change struct {
				Hash string `json:"connector_hash"`
			}
			if err := json.NewDecoder(req.Body).Decode(&change); err != nil {
				t.Fatal(err)
			}
			proposal = change.Hash
			return releaseResponse(200, nil), nil
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/credential") && digest(token) == proposal:
			data, _ := json.Marshal(map[string]any{"runtime_id": r.ID, "credential_generation": 2})
			return releaseResponse(200, data), nil
		default:
			t.Fatal("unexpected request while stopped")
			return nil, nil
		}
	})
	result, err := runtimeCommand(t.Context(), s, []string{"rotate-connector", "--origin", q.APIURL, "--json"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := result.(runtimeStatus)
	after, err := readRuntimeRecord(s, key)
	if err != nil || !got.ManualStop || got.State != "stopped" || got.Epoch != stopped.Epoch || got.CredentialGeneration != 2 ||
		!after.ManualStop || after.PendingRotation != nil || digest(after.Connector) != proposal || !after.Grants[p.PairID].Confirmed {
		t.Fatal("rotation changed stop state, lost consent or failed to adopt credential", err)
	}
}
