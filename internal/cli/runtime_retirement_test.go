package cli

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestRuntimePairRetirementAndPurge(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged installation")
	}
	ctx := t.Context()
	s, bin := testUninstallInstall(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	if err := registerInstallScope(ctx, installMetadataDir(bin), s); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
		printJSON(w, map[string]string{"error": "pair_revoked"})
	}))
	defer server.Close()
	key := digest(server.URL)
	q := runtimeRequest{V: 1, APIURL: server.URL, InstallationID: id}
	state, err := manageRuntime(ctx, s, "status", q, false)
	if err != nil {
		t.Fatal(err)
	}
	q.RuntimeID, q.GrantGeneration, q.Capabilities = state.ID, 1, []string{runtimeStatusCapability}
	other := testPair(id, server.URL)
	old := other
	old.PairID = newRuntimeUUID()
	old.EncryptionKey = base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32))
	for _, p := range []Pair{other, old} {
		if err = s.savePair(ctx, p); err != nil {
			t.Fatal(err)
		}
		generation := state.Generation
		q.Generation, q.OperationID, q.PairID = &generation, newRuntimeUUID(), p.PairID
		if state, err = manageRuntime(ctx, s, "enroll", q, false); err != nil {
			t.Fatal(err)
		}
		if _, err := manageRuntime(ctx, s, "confirm-enrollment", q, false); err != nil {
			t.Fatal(err)
		}
	}
	before, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	before.Epoch = newRuntimeUUID()
	if err := saveRuntimeRecord(s, key, before); err != nil {
		t.Fatal(err)
	}
	packet := framed(RetirePacket{1, server.URL + "/", old.PairID, id})
	for _, status := range []string{"local_retired", "local_absent"} {
		out, err := retireLocalPair(ctx, s, bytes.NewReader(packet))
		if err != nil || out["status"] != status {
			t.Fatal(out, err)
		}
	}
	after, err := readRuntimeRecord(s, key)
	grant := after.Grants[old.PairID]
	if err != nil || grant.KeyDigest != "" || grant.Confirmed || len(grant.Capabilities) != 0 ||
		grant.Generation != 2 || grant.OperationID == q.OperationID || after.Generation != before.Generation+1 {
		t.Fatal("retirement did not revoke exactly once", err)
	}
	if !reflect.DeepEqual(after.Grants[other.PairID], before.Grants[other.PairID]) ||
		before.Connector != after.Connector || before.Epoch != after.Epoch || after.ManualStop {
		t.Fatal("retired another Pair or changed the shared runtime")
	}
	for _, op := range []string{"enroll", "confirm-enrollment"} {
		if _, err := manageRuntime(ctx, s, op, q, false); err == nil {
			t.Fatal("retired enrollment was acknowledged", op)
		}
	}
	for _, p := range []Pair{old, other} {
		now := time.Now().Unix()
		ch := runtimePresenceChallenge{Type: "presence", PairID: p.PairID, InstallationID: id, RuntimeID: state.ID,
			GrantGeneration: 1, CredentialGeneration: 1, Nonce: newRuntimeUUID(), IssuedAt: now, Deadline: now + 30}
		k, _ := decode64(p.EncryptionKey, 32)
		ch.Proof, err = presenceProof(k, server.URL, ch, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		rec, err := answerRuntimePresence(ctx, s, key, before, ch, map[string]int64{})
		if p == old && err == nil || p == other && (err != nil || rec.RunEpoch != before.Epoch || rec.StopGeneration != after.Generation) {
			t.Fatal("wrong presence after retiring one Pair", err)
		}
	}
	preview := func() uninstallInventory {
		return previewUninstallConfirmation(ctx, s, bin, uninstallConfirm{V: 1, Mode: "purge", Operation: newRuntimeUUID(), RetireRoutes: true})
	}
	if !slices.Contains(preview().Blockers, "pair_revocation_required") {
		t.Fatal("purge ignored the remaining Pair")
	}
	if _, err := reconcilePairs(ctx, s, API{server.Client()}, other.PairID); err != nil {
		t.Fatal(err)
	}
	if pairs, err := s.pairs(); err != nil || len(pairs) != 0 {
		t.Fatal("pair credentials remain", err)
	}
	if plan := preview(); len(plan.Blockers) != 0 || len(plan.Retirements) != 1 {
		t.Fatal("purge still blocked or omitted cloud route", plan.Blockers)
	}
}

func TestRuntimeRetirementRetriesAfterMarker(t *testing.T) {
	s, q, state := runtimeFixture(t, "https://fixture.invalid")
	ctx := t.Context()
	p := testPair(q.InstallationID, q.APIURL)
	if err := s.savePair(ctx, p); err != nil {
		t.Fatal(err)
	}
	q.PairID, q.Generation, q.OperationID, q.GrantGeneration = p.PairID, &state.Generation, newRuntimeUUID(), 1
	if _, err := manageRuntime(ctx, s, "enroll", q, false); err != nil {
		t.Fatal(err)
	}
	key := digest(q.APIURL)
	record, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	conflict := record
	conflict.Installation = randomID()
	if err := saveRuntimeRecord(s, key, conflict); err != nil {
		t.Fatal(err)
	}
	packet := framed(RetirePacket{1, p.APIURL, p.PairID, p.InstallationID})
	if _, err := retireLocalPair(ctx, s, bytes.NewReader(packet)); err == nil {
		t.Fatal("acknowledged cleanup on a conflicting Runtime installation")
	}
	if _, err := readRuntimeRecord(s, key); err == nil {
		t.Fatal("conflicting Runtime identity admitted")
	}
	var got runtimeRecord
	if err := doctorReadJSON(runtimeStateFile(s, key), 64<<10, &got); err != nil || !reflect.DeepEqual(got, conflict) {
		t.Fatal("changed a conflicting Runtime", err)
	}
	if err := saveRuntimeRecord(s, key, record); err != nil {
		t.Fatal(err)
	}
	if _, err := manageRuntime(ctx, s, "enroll", q, false); err == nil {
		t.Fatal("replayed an enrollment after a durable retirement marker")
	}
	if out, err := retireLocalPair(ctx, s, bytes.NewReader(packet)); err != nil || out["status"] != "local_retired" {
		t.Fatal("could not resume after restoring the original scope", err)
	}
	if got, err := readRuntimeRecord(s, key); err != nil || got.Grants[p.PairID].KeyDigest != "" {
		t.Fatal("resumed retirement left a live grant", err)
	}
}

func TestRuntimeReconcileOldRetirements(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://fixture.invalid")
	ctx := t.Context()
	key := digest(q.APIURL)
	record, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	first, second, missing, otherOrigin, otherInstall, legacy := randomID(), randomID(), randomID(), randomID(), randomID(), randomID()
	for _, id := range []string{first, second, missing, otherOrigin, otherInstall, legacy} {
		record.Grants[id] = runtimeGrant{Generation: 7, KeyDigest: digest(randomID()), OperationID: newRuntimeUUID()}
	}
	if err := saveRuntimeRecord(s, key, record); err != nil {
		t.Fatal(err)
	}
	var history []retiredPair
	for _, id := range []string{first, second, otherOrigin, otherInstall, legacy} {
		h := retiredPair{PairRef: digest(id), Status: "revoked", RetiredAt: time.Now().Unix(), OriginRef: key, InstallationRef: digest(q.InstallationID)}
		switch id {
		case otherOrigin:
			h.OriginRef = digest("https://other.invalid")
		case otherInstall:
			h.InstallationRef = digest(randomID())
		case legacy:
			h.InstallationRef, h.OriginRef = "", ""
		}
		history = append(history, h)
	}
	if err := s.writeJSON("pair-history.json", history); err != nil {
		t.Fatal(err)
	}
	inventory := uninstallInventory{remove: map[string]string{}}
	inventory.Mode = "purge"
	if err := inventory.scanRuntimes(ctx, s); err != nil || !slices.Contains(inventory.Blockers, "pair_revocation_required") {
		t.Fatal("preview must retain the blocker", err)
	}
	if current, err := readRuntimeRecord(s, key); err != nil || !reflect.DeepEqual(current, record) {
		t.Fatal("preview mutated old state", err)
	}
	for i, filter := range []string{first, "", ""} {
		if _, err := reconcilePairs(ctx, s, API{}, filter); err != nil {
			t.Fatal(err)
		}
		got, err := readRuntimeRecord(s, key)
		if err != nil {
			t.Fatal(err)
		}
		for id, original := range record.Grants {
			g := got.Grants[id]
			if id == first || i > 0 && id == second {
				if g.KeyDigest != "" || g.Generation != original.Generation+1 {
					t.Fatal("old grant not retired exactly once")
				}
			} else if !reflect.DeepEqual(g, original) {
				t.Fatal("reconciled without exact retirement evidence")
			}
		}
	}
}

func TestRuntimeRetirementFencesFirstEnrollment(t *testing.T) {
	s, q, state := runtimeFixture(t, "https://fixture.invalid")
	ctx := t.Context()
	p := testPair(q.InstallationID, q.APIURL)
	if err := s.savePair(ctx, p); err != nil {
		t.Fatal(err)
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	q.PairID, q.Generation, q.OperationID, q.GrantGeneration = p.PairID, &state.Generation, newRuntimeUUID(), 1
	done := make(chan error, 1)
	go func() {
		_, err := manageRuntime(ctx, s, "enroll", q, false)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		storeQueues.Lock()
		queued := storeQueues.paths[filepath.Join(s.Dir, ".lock")].users > 1
		storeQueues.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			unlock()
			t.Fatal("enroll did not reach the commit lock")
		}
		time.Sleep(time.Millisecond)
	}
	// The Pair marker is committed but the credentials file has not been replaced yet.
	err = s.recordRetirementLocked(p.PairID, "local_retired", p.APIURL, p.InstallationID)
	unlock()
	if err != nil || <-done == nil {
		t.Fatal("first enrollment survived retirement", err)
	}
	if r, err := readRuntimeRecord(s, digest(q.APIURL)); err != nil || len(r.Grants) != 0 {
		t.Fatal("late grant persisted", err)
	}
}
