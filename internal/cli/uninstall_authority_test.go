package cli

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"
)

func TestUninstallRejectsChangedRuntimeServiceFiles(t *testing.T) {
	s, bin := testUninstallInstall(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	if err := registerInstallScope(t.Context(), installMetadataDir(bin), s); err != nil {
		t.Fatal(err)
	}
	const origin = "https://fixture.invalid"
	key := digest(origin)
	owner, err := runtimeOwner(s)
	if err != nil {
		t.Fatal(err)
	}
	r := runtimeRecord{V: 1, APIURL: origin, Installation: id, Owner: owner, ID: newRuntimeUUID(), Connector: randomID(), ConnectorIssuedAt: time.Now().Unix(), CredentialGeneration: 1,
		Grants: map[string]runtimeGrant{}, Executable: bin, SupervisionRevision: newRuntimeUUID(), ServiceToken: newRuntimeUUID()}
	r.Binding, err = runtimeBinding(s, r)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(runtimeStateFile(s, key)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	dir, unlock, err := lockRuntimeRegistry(t.Context(), bin)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	definition, err := servicePlist(s, key, r)
	if err != nil {
		t.Fatal(err)
	}
	path := runtimePlist(s, key, r.ServiceToken)
	if platformOS == "darwin" {
		if err := atomicWrite(path, definition, 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeRegistration := func(record runtimeRecord) {
		t.Helper()
		if err := sessionRegistration(s, key, record, r.ServiceToken, 0, "", digest(string(definition))); err != nil {
			t.Fatal(err)
		}
	}
	writeRegistration(r)
	for _, mode := range []string{"standard", "purge"} {
		p := inventoryUninstall(t.Context(), s, bin, mode, newRuntimeUUID())
		if len(p.Blockers) != 0 || !slices.Contains(p.Services, r.ID) {
			t.Fatal(p.uninstallPlan)
		}
		other := r
		other.ID = newRuntimeUUID()
		writeRegistration(other)
		assertBlocked := func() {
			t.Helper()
			if preview := inventoryUninstall(t.Context(), s, bin, mode, p.Operation); !slices.Contains(preview.Blockers, "runtime_unverified") {
				t.Fatal("preview accepted a changed service", preview.uninstallPlan)
			}
			got := executeUninstall(t.Context(), s, bin, confirmUninstall(p))
			if got.State != "blocked" || !slices.Contains(got.Blockers, "runtime_unverified") {
				t.Fatal(got)
			}
			if _, err := os.Stat(filepath.Join(s.Dir, uninstallFence)); !os.IsNotExist(err) {
				t.Fatal("uninstall fenced a changed service", err)
			}
		}
		assertBlocked()
		writeRegistration(r)
		if got := executeUninstall(t.Context(), s, bin, confirmUninstall(p)); got.State != "plan_changed" {
			t.Fatal("old confirmation accepted a replacement registration", got)
		}
		if platformOS == "darwin" {
			p = inventoryUninstall(t.Context(), s, bin, mode, newRuntimeUUID())
			edited := []byte("user edited service")
			if err := atomicWrite(path, edited, 0600); err != nil {
				t.Fatal(err)
			}
			assertBlocked()
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, edited) {
				t.Fatal("changed service definition lost", err)
			}
			if err := atomicWrite(path, definition, 0600); err != nil {
				t.Fatal(err)
			}
			replaced := executeUninstall(t.Context(), s, bin, confirmUninstall(p))
			if replaced.State != "plan_changed" || !slices.Contains(replaced.Blockers, "impact_changed") {
				t.Fatal("old confirmation accepted a replacement definition", replaced)
			}
		}
	}
}

func TestUninstallRejectsReplacedIdentitiesBeforePreview(t *testing.T) {
	for _, kind := range []string{"binary", "directory", "installation", "legacy"} {
		t.Run(kind, func(t *testing.T) {
			s, bin := testUninstallInstall(t)
			meta := installMetadataDir(bin)
			ctx := t.Context()
			if _, e := s.installation(); e != nil {
				t.Fatal(e)
			}
			if e := registerInstallScope(ctx, meta, s); e != nil {
				t.Fatal(e)
			}
			var want string
			switch kind {
			case "binary":
				data, _ := os.ReadFile(bin)
				if e := atomicWrite(bin, data, 0700); e != nil {
					t.Fatal(e)
				}
				want = "binary_changed"
			case "directory":
				if e := os.Rename(s.Dir, s.Dir+"-original"); e != nil {
					t.Fatal(e)
				}
				if _, e := s.installation(); e != nil {
					t.Fatal(e)
				}
				want = "scope_identity_changed"
			case "installation":
				if e := s.writeJSON("installation.json", storedInstallation{1, randomID()}); e != nil {
					t.Fatal(e)
				}
				want = "scope_identity_changed"
			case "legacy":
				if e := os.Remove(filepath.Join(meta, "scopes-v2.json")); e != nil {
					t.Fatal(e)
				}
				if e := (Store{meta}).writeJSON("scopes.json", []string{s.Dir}); e != nil {
					t.Fatal(e)
				}
				want = "scope_ownership_unverified"
			}
			plan := inventoryUninstall(ctx, s, bin, "purge", newRuntimeUUID())
			if !slices.Contains(plan.Blockers, want) {
				t.Fatal(plan.Blockers)
			}
			if r := executeUninstall(ctx, s, bin, confirmUninstall(plan)); r.State != "blocked" {
				t.Fatal(r.State)
			}
			if _, e := s.existingInstallation(); e != nil {
				t.Fatal(e)
			}
			if _, e := os.Stat(bin); e != nil {
				t.Fatal(e)
			}
			if kind == "directory" || kind == "installation" || kind == "legacy" {
				if e := registerInstallScope(ctx, meta, s); e == nil {
					t.Fatal("reassigned existing scope")
				}
			}
			if kind == "legacy" {
				if _, e := os.Lstat(filepath.Join(meta, "scopes-v2.json")); !os.IsNotExist(e) {
					t.Fatal("converted a path into ownership", e)
				}
			}
		})
	}
}

func TestUninstallRejectsMixedScopeIndexes(t *testing.T) {
	ctx := t.Context()
	s, bin := testUninstallInstall(t)
	meta := installMetadataDir(bin)
	if err := registerInstallScope(ctx, meta, s); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(meta, "scopes-v2.json"))
	if err != nil {
		t.Fatal(err)
	}
	if stamp, err := purgeIndexStamp(meta); err != nil || stamp != digest("absent/"+nativeDigest(raw)) {
		t.Fatal("changed the index fingerprint of an in-progress purge", err)
	}
	other := Store{filepath.Join(t.TempDir(), "untrusted")}
	if err := (Store{meta}).writeJSON("scopes.json", []string{other.Dir}); err != nil {
		t.Fatal(err)
	}
	if err := registerInstallScope(ctx, meta, other); err == nil {
		t.Fatal("registered an unverified directory")
	}
	for _, mode := range []string{"standard", "purge"} {
		p := inventoryUninstallPlan(ctx, s, bin, mode, newRuntimeUUID(), true)
		if !slices.Contains(p.Blockers, "scope_ownership_unverified") || slices.Contains(p.Configs, other.Dir) {
			t.Fatal("path-only entry reached the cleanup inventory", mode, p.Blockers)
		}
		if r := executeUninstall(ctx, s, bin, confirmUninstall(p)); r.State != "blocked" {
			t.Fatal("partial cleanup bypassed the ownership check", mode, r.State)
		}
	}
	if _, err := os.Lstat(other.Dir); !os.IsNotExist(err) {
		t.Fatal("initialized an unverified scope", err)
	}
	if _, err := purgeIndexStamp(meta); err == nil {
		t.Fatal("accepted a changed index during purge recovery")
	}
}

func TestUninstallPurgeVerifiesDecisionFiles(t *testing.T) {
	s, bin := testUninstallInstall(t)
	ctx := t.Context()
	if e := registerInstallScope(ctx, installMetadataDir(bin), s); e != nil {
		t.Fatal(e)
	}
	id, _ := s.existingInstallation()
	loc := fixtureLocator()
	loc.InstallationID = id
	a := ApprovalRequest{V: 3, RequestID: randomID(), Digest: digest("approved"), Agent: "claude", Locator: loc, CreatedAt: 1, ExpiresAt: 2, State: "expired"}
	i := InteractionRecord{V: 1, RequestID: randomID(), Digest: digest("answer"), Kind: "question", Agent: "claude", Locator: loc, CreatedAt: 1, ExpiresAt: 2, State: "expired"}
	if e := s.writeJSON("approval-"+a.RequestID+".json", a); e != nil {
		t.Fatal(e)
	}
	if e := s.writeJSON("interaction-"+i.RequestID+".json", i); e != nil {
		t.Fatal(e)
	}
	if p := inventoryUninstall(ctx, s, bin, "purge", newRuntimeUUID()); len(p.Blockers) != 0 {
		t.Fatal(p.Blockers)
	}
	for _, name := range []string{"approval-personal.json", "interaction-" + randomID() + ".json"} {
		if e := s.writeJSON(name, map[string]string{"request_id": randomID(), "state": "expired"}); e != nil {
			t.Fatal(e)
		}
		p := inventoryUninstall(ctx, s, bin, "purge", newRuntimeUUID())
		if !slices.Contains(p.Blockers, "decision_unverified") {
			t.Fatal(p.Blockers)
		}
		if _, ok := p.remove[filepath.Join(s.Dir, name)]; ok {
			t.Fatal("foreign deletion candidate")
		}
		if r := executeUninstall(ctx, s, bin, confirmUninstall(p)); r.State != "blocked" {
			t.Fatal(r.State)
		}
		if e := os.Remove(filepath.Join(s.Dir, name)); e != nil {
			t.Fatal(e)
		}
	}
}

func TestUninstallExplicitCancellationFencesLateFrame(t *testing.T) {
	s, bin := testUninstallInstall(t)
	ctx := t.Context()
	p := inventoryUninstall(ctx, s, bin, "standard", newRuntimeUUID())
	identity := pendingPlanIdentity{1, p.Operation, p.Digest, bin, p.InstallGeneration, p.Image, p.Mode}
	q := cancelPlanRequest{identity, false}
	if _, e := cancelUnstartedPlan(bin, q); e == nil {
		t.Fatal("read-only query fabricated a receipt")
	}
	lock, e := os.Open(installMetadataDir(bin))
	if e != nil {
		t.Fatal(e)
	}
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); e != nil {
		t.Fatal(e)
	}
	if r := executeUninstall(ctx, s, bin, confirmUninstall(p)); r.State != "blocked" {
		t.Fatal(r.State)
	}
	q.Confirm = true
	if _, e := cancelUnstartedPlan(bin, q); e == nil {
		t.Fatal("cancel succeeded while operation could be active")
	}
	lock.Close()
	var frame, out bytes.Buffer
	raw, _ := json.Marshal(q)
	if e := binary.Write(&frame, binary.BigEndian, uint32(len(raw))); e != nil {
		t.Fatal(e)
	}
	frame.Write(raw)
	if runPlanCancellation(ctx, bin, true, &frame, &out) != 0 {
		t.Fatal(out.String())
	}
	q.Confirm = false
	confirmed, e := cancelUnstartedPlan(bin, q)
	if e != nil || confirmed.pendingPlanIdentity != identity || confirmed.State != "cancelled_before_start" {
		t.Fatal(confirmed, e)
	}
	if r := executeUninstall(ctx, s, bin, confirmUninstall(p)); r.State != "blocked" && r.State != "plan_changed" {
		t.Fatal("late write admitted", r.State)
	}
	if _, e := os.Stat(bin); e != nil {
		t.Fatal(e)
	}
	other := inventoryUninstall(ctx, s, bin, "standard", newRuntimeUUID())
	if len(other.Blockers) != 0 {
		t.Fatal(other.Blockers)
	}
	if e := atomicWrite(filepath.Join(installMetadataDir(bin), "maintenance"), []byte(other.Operation+"\n"), 0600); e != nil {
		t.Fatal(e)
	}
	q.Operation = other.Operation
	q.Digest = other.Digest
	q.Confirm = true
	if _, e := cancelUnstartedPlan(bin, q); e == nil {
		t.Fatal("cleared active maintenance")
	}
}

func TestUninstallStandardRetainsHandedOffAndBlocksPending(t *testing.T) {
	for _, pending := range []bool{false, true} {
		s, bin := testUninstallInstall(t)
		ctx := t.Context()
		if e := registerInstallScope(ctx, installMetadataDir(bin), s); e != nil {
			t.Fatal(e)
		}
		if e := s.prepareOutbox(); e != nil {
			t.Fatal(e)
		}
		states := []string{"handed_off"}
		if pending {
			states = append(states, "pending")
		}
		for _, state := range states {
			d := delivery{PairID: randomID(), EventID: digest(state), Kind: "turn_completed", Created: time.Now().Unix(), Expires: time.Now().Unix() + 600, State: state}
			key := deliveryKey(d.PairID, d.EventID)
			old, e := s.loadShard(key)
			if e != nil {
				t.Fatal(e)
			}
			sh := cloneShard(old)
			sh.Records[key] = d
			idx, e := s.outboxLoad(true)
			if e != nil {
				t.Fatal(e)
			}
			if e = s.saveShard(idx, key[:2], old, sh); e != nil {
				t.Fatal(e)
			}
		}
		p := inventoryUninstall(ctx, s, bin, "standard", newRuntimeUUID())
		if !slices.Contains(p.Retained, "handed_off_receipts") || slices.Contains(p.Blockers, "outstanding_deliveries") != pending {
			t.Fatal(p.Blockers, p.Retained)
		}
		r := executeUninstall(ctx, s, bin, confirmUninstall(p))
		if pending && r.State != "blocked" || !pending && r.State != "standard_removed" {
			t.Fatal(r.State)
		}
		idx, e := s.outboxLoad(false)
		if e != nil || idx.Total.HandedOff != 1 {
			t.Fatal(idx.Total, e)
		}
	}
}
