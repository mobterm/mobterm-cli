package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestRuntimeSnapshotVector(t *testing.T) {
	for name, domain := range map[string]string{
		"runtime-snapshot-v1.json":        "mobterm/runtime/lifecycle/1/snapshot",
		"runtime-status-snapshot-v1.json": "mobterm/runtime/status/1/snapshot",
	} {
		t.Run(name, func(t *testing.T) { checkRuntimeSnapshotVector(t, name, domain) })
	}
}

func checkRuntimeSnapshotVector(t *testing.T, name, wantDomain string) {
	var vector struct {
		Origin   string
		Snapshot runtimeBusinessEnvelope
		Plain    string `json:"snapshot_plaintext"`
		AAD      string `json:"snapshot_aad_base64"`
	}
	var base struct {
		Key string `json:"key_base64"`
	}
	for name, dest := range map[string]any{"runtime-business-v1.json": &base, name: &vector} {
		raw, err := os.ReadFile(filepath.Join(testdataDir, name))
		if err != nil || json.Unmarshal(raw, dest) != nil {
			t.Fatal(name, err)
		}
	}
	key, err := decode64(base.Key, 32)
	if err != nil {
		t.Fatal(err)
	}
	frame := vector.Snapshot
	aad, domain, err := frame.aad(vector.Origin)
	if err != nil || domain != wantDomain || base64.StdEncoding.EncodeToString(aad) != vector.AAD {
		t.Fatal("snapshot authentication domain", err)
	}
	nonce, _ := runtimeRawURL(frame.Nonce, 12)
	sealed, err := sealRuntimeBusiness(key, vector.Origin, frame, []byte(vector.Plain), nonce)
	if err != nil || sealed != frame {
		t.Fatal("independent snapshot vector", err)
	}
	for _, mutate := range []func(*runtimeBusinessEnvelope){
		func(e *runtimeBusinessEnvelope) { e.Type = "business_receipt"; e.Deadline = e.IssuedAt + 30 },
		func(e *runtimeBusinessEnvelope) { e.Type = "business_request"; e.Deadline = e.IssuedAt + 30 },
		func(e *runtimeBusinessEnvelope) { e.Capability = runtimeInventoryCapability },
		func(e *runtimeBusinessEnvelope) { e.Operation = "send" },
		func(e *runtimeBusinessEnvelope) { e.Deadline-- },
	} {
		changed := frame
		mutate(&changed)
		if _, err := openRuntimeBusiness(key, vector.Origin, changed); err == nil {
			t.Fatal("accepted a reclassified snapshot")
		}
		if changed.Type == "runtime_snapshot" {
			if _, _, err := changed.aad(vector.Origin); err == nil {
				t.Fatal("unexpected snapshot scope")
			}
		}
	}
	if _, err := sealRuntimeBusiness(key, vector.Origin, frame, make([]byte, 32768-15), nonce); err == nil {
		t.Fatal("oversize ciphertext")
	}
}

func TestRuntimeSnapshotRecipients(t *testing.T) {
	r := runtimeRecord{Grants: map[string]runtimeGrant{}}
	for range 34 {
		r.Grants[newRuntimeUUID()] = runtimeGrant{Confirmed: true, Generation: 1, KeyDigest: "set", Capabilities: []string{runtimeLifecycleCapability}}
	}
	r.Grants["000"] = runtimeGrant{Confirmed: true, Generation: 1, KeyDigest: "set", Capabilities: []string{runtimeStatusCapability}}
	ids, status := snapshotRecipients(r)
	again, _ := snapshotRecipients(r)
	if len(ids) != 32 || len(status) != 0 || !slices.Equal(again, ids) {
		t.Fatal("unbounded or unstable recipients")
	}
}

func TestRuntimeSnapshotLocalAuthority(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, []string{runtimeLifecycleCapability})
	key := digest(r.APIURL)
	first, second := fx.pairs[0], fx.pairs[1]
	if full, minimal := snapshotRecipients(r); len(full)+len(minimal) != 0 {
		t.Fatal("unconfirmed enrollment selected")
	}
	for id, g := range r.Grants {
		g.Confirmed = true
		if id == second.PairID {
			g.Capabilities = []string{runtimeInventoryCapability, runtimeStatusCapability}
		}
		r.Grants[id] = g
	}
	if full, minimal := snapshotRecipients(r); !slices.Equal(full, []string{first.PairID}) || !slices.Equal(minimal, []string{second.PairID}) {
		t.Fatal("inventory permission suppressed status")
	}
	save := func(row runtimeRecord) {
		t.Helper()
		if err := saveRuntimeRecord(fx.s, key, row); err != nil {
			t.Fatal(err)
		}
	}
	save(r)
	seal := func(id string) (runtimeBusinessEnvelope, error) {
		return sealRuntimeSnapshot(t.Context(), fx.s, key, r, id, &lifecycleHost{}, time.Now().Unix())
	}
	a, err := seal(first.PairID)
	b, err2 := seal(first.PairID)
	if err != nil || err2 != nil || a.RequestID == b.RequestID || a.Nonce == b.Nonce || a.Ciphertext == b.Ciphertext {
		t.Fatal("missing or reused snapshot", err, err2)
	}
	if _, err := seal(second.PairID); err == nil {
		t.Fatal("inventory grant leaked lifecycle")
	}
	minimal, err := sealRuntimeSnapshot(t.Context(), fx.s, key, r, second.PairID, nil, time.Now().Unix())
	if err != nil || minimal.Capability != runtimeStatusCapability || minimal.Operation != "status" {
		t.Fatal("missing minimal status alongside inventory", err)
	}
	if snapshotCapability(runtimeGrant{Confirmed: true, KeyDigest: "confirmed", Capabilities: []string{runtimeInventoryCapability}}) != "" {
		t.Fatal("inventory alone enabled unsolicited status")
	}
	g := r.Grants[second.PairID]
	g.Capabilities = []string{runtimeStatusCapability}
	r.Grants[second.PairID] = g
	g = r.Grants[first.PairID]
	g.Capabilities = []string{runtimeLifecycleCapability, runtimeStatusCapability}
	r.Grants[first.PairID] = g
	save(r)
	if full, minimal := snapshotRecipients(r); !slices.Equal(full, []string{first.PairID}) || !slices.Equal(minimal, []string{second.PairID}) {
		t.Fatal("multiple snapshot scopes for a single Pair")
	}
	if _, err := seal(second.PairID); err == nil {
		t.Fatal("status grant leaked lifecycle details")
	}
	status, err := sealRuntimeSnapshot(t.Context(), fx.s, key, r, second.PairID, nil, time.Now().Unix())
	if err != nil || status.Operation != "status" || status.Capability != runtimeStatusCapability {
		t.Fatal("status grant", err)
	}
	reply, _ := businessResultFixture(t, second, &status)
	var row runtimeVersionStatus
	if !reply.OK || decodeQuickResultObject(reply.Result, &row) != nil || row != runningRuntimeStatus() {
		t.Fatal("overbroad version snapshot")
	}
	if _, err := sealRuntimeSnapshot(t.Context(), fx.s, key, r, first.PairID, nil, time.Now().Unix()); err == nil {
		t.Fatal("duplicate version snapshot authorized")
	}
	keyBytes, _ := decode64(first.EncryptionKey, 32)
	a.PairID = second.PairID
	if _, err := openRuntimeBusiness(keyBytes, r.APIURL, a); err == nil {
		t.Fatal("wrong target accepted")
	}
	for _, mutate := range []func(*runtimeRecord, *runtimeGrant){
		func(r *runtimeRecord, _ *runtimeGrant) { r.Generation++ },
		func(r *runtimeRecord, _ *runtimeGrant) { r.ManualStop = true },
		func(r *runtimeRecord, _ *runtimeGrant) { r.Epoch = newRuntimeUUID() },
		func(r *runtimeRecord, _ *runtimeGrant) { r.CredentialGeneration++ },
		func(_ *runtimeRecord, g *runtimeGrant) { g.Generation++ },
		func(_ *runtimeRecord, g *runtimeGrant) { g.Confirmed = false },
		func(_ *runtimeRecord, g *runtimeGrant) { g.Capabilities = nil },
		func(_ *runtimeRecord, g *runtimeGrant) { g.Capabilities = []string{runtimeStatusCapability} },
		func(_ *runtimeRecord, g *runtimeGrant) { g.KeyDigest = digest("changed") },
	} {
		current := r
		current.Grants = maps.Clone(r.Grants)
		grant := current.Grants[first.PairID]
		mutate(&current, &grant)
		current.Grants[first.PairID] = grant
		save(current)
		if _, err := seal(first.PairID); err == nil {
			t.Fatal("sealed after withdrawal or scope change")
		}
	}
}

func TestRuntimeSnapshotRenewalAndInstallChange(t *testing.T) {
	s, bin := testUninstallInstall(t)
	now := time.Now()
	ids := []string{"example"}
	r := runtimeRecord{Executable: bin}
	p := runtimeSnapshotPublisher{}
	full := snapshotSchedule{includeInstallation: true}
	minimal := snapshotSchedule{renew: now.Add(time.Minute)}
	minimal.digest, _ = p.due(r, ids, now, &minimal)
	dueForFull := func(r runtimeRecord, ids []string, now time.Time) (string, bool) { return p.due(r, ids, now, &full) }
	fingerprint, due := dueForFull(r, ids, now)
	if !due {
		t.Fatal("no initial snapshot")
	}
	full.digest, full.renew = fingerprint, now.Add(3*time.Minute)
	if _, due := dueForFull(r, ids, now.Add(179*time.Second)); due {
		t.Fatal("unnecessary renewal")
	}
	if _, due := dueForFull(r, ids, now.Add(180*time.Second)); !due {
		t.Fatal("missed renewal")
	}
	if _, due := dueForFull(r, append(ids, "another"), now); !due {
		t.Fatal("missed new device")
	}
	p.sent = 64
	if _, due := dueForFull(r, append(ids, "another"), now); due {
		t.Fatal("exceeded connector minute budget")
	}
	if _, due := dueForFull(r, append(ids, "another"), now.Add(time.Minute)); !due {
		t.Fatal("minute budget did not reset")
	}
	prov, err := verifiedUpgradeImage(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(filepath.Join(installMetadataDir(bin), "image"), []byte(prov.Hash+" .mobterm-cli-install.fixture2 "+prov.FileID+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, due := dueForFull(r, ids, now); !due {
		t.Fatal("missed install generation change")
	}
	if _, due := p.due(r, ids, now, &minimal); due {
		t.Fatal("installation change triggered a status-only report")
	}
	ctx := context.WithValue(t.Context(), runtimeStartedImageKey{}, "1:2:3:4")
	if _, err := inspectLifecycleStatus(ctx, s, r, bin, prov); err == nil || err.Error() != "runtime_installation_unverified" {
		t.Fatal("stale process described replaced image", err)
	}
}
