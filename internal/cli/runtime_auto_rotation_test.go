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

func TestAutoConnectorRotationKeepsPairAndRecoversInterruptedAdoption(t *testing.T) {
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
	renew := func() error { return renewRuntimeConnector(t.Context(), s, key, r, server.Client()) }
	r.ConnectorIssuedAt = 0
	save()
	if err := renew(); err != nil {
		t.Fatal(err)
	}
	r, err = readRuntimeRecord(s, key)
	if err != nil || r.ConnectorIssuedAt == 0 || posts.Load() != 0 {
		t.Fatal("legacy record was not initialized locally")
	}
	if err = renew(); err != nil || posts.Load() != 0 {
		t.Fatal("early rotation")
	}
	r.ConnectorIssuedAt = time.Now().Add(-connectorLifetime).Unix()
	save()
	lost.Store(true)
	if err = renew(); err == nil {
		t.Fatal("unverified rotation")
	}
	disk, err := readRuntimeRecord(s, key)
	if err != nil || disk.PendingRotation == nil || disk.Connector != old || posts.Load() != 1 {
		t.Fatal("missing rotation intent")
	}
	lost.Store(false)
	if err = renew(); err != nil {
		t.Fatal(err)
	}
	after, err := readRuntimeRecord(s, key)
	if err != nil || after.Generation != r.Generation || after.ID != r.ID || after.CredentialGeneration != 2 || after.Connector == old || after.PendingRotation != nil || after.Grants[pairID].OperationID != grant.OperationID || after.Grants[pairID].Generation != 8 || after.ConnectorIssuedAt <= r.ConnectorIssuedAt || posts.Load() != 1 {
		t.Fatal("rotation changed identity, replayed or lost consent")
	}
}

func TestAutoConnectorRotationDefersDuringMaintenance(t *testing.T) {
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
	if rotationWindowOpen(s, key, r, now) {
		t.Fatal("manual stop ignored")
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
