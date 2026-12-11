package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

func TestUninstallRetirementResumesEachOriginalRoute(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("requires an unprivileged installation")
	}
	s, bin := testUninstallInstall(t)
	ctx := t.Context()
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	if err := registerInstallScope(ctx, installMetadataDir(bin), s); err != nil {
		t.Fatal(err)
	}
	op := newRuntimeUUID()
	pair := testPair(id, "").PairID
	type peer struct {
		*httptest.Server
		prior     runtimeRecord
		posts     atomic.Int32
		available atomic.Bool
	}
	makePeer := func(available bool) *peer {
		p := &peer{}
		p.available.Store(available)
		p.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			saved, err := readRuntimeRecord(s, digest(p.URL))
			if err != nil || saved.Retirement == nil {
				t.Error("missing journal")
				w.WriteHeader(500)
				return
			}
			oldAuth := r.Header.Get("Authorization") == "Bearer "+p.prior.Connector
			successorAuth := r.Method == http.MethodGet && r.Header.Get("Authorization") == "Bearer "+saved.Retirement.Next
			if !oldAuth && !successorAuth {
				t.Error("wrong connector")
				w.WriteHeader(401)
				return
			}
			path := "/runtime/v1/connect/" + p.prior.ID + "/retire"
			if r.Method == http.MethodPost && r.URL.Path == path {
				var q struct {
					V            int    `json:"v"`
					Operation    string `json:"operation_id"`
					Installation string `json:"installation_id"`
					Generation   int    `json:"credential_generation"`
					NextHash     string `json:"next_connector_hash"`
				}
				saved, err := readRuntimeRecord(s, digest(p.URL))
				if json.NewDecoder(r.Body).Decode(&q) != nil || err != nil || saved.Retirement == nil ||
					q.V != 1 || q.Operation != op || q.Installation != id || q.Generation != 1 || q.NextHash != digest(saved.Retirement.Next) {
					t.Error("mutation did not use the persisted operation and replacement")
					w.WriteHeader(400)
					return
				}
				if p.posts.Add(1) != 1 {
					t.Error("recovery submitted another mutation after receipt became readable")
				}
			} else if r.Method != http.MethodGet || r.URL.Path != path+"/"+op {
				t.Error("unexpected route")
				w.WriteHeader(400)
				return
			}
			if !p.available.Load() || !available && !successorAuth {
				w.WriteHeader(404)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"v": 1, "runtime_id": p.prior.ID, "operation_id": op, "installation_id": id, "credential_generation": 1, "state": "retired"})
		}))
		t.Cleanup(p.Close)
		_, err := manageRuntime(ctx, s, "status", runtimeRequest{V: 1, APIURL: p.URL, InstallationID: id}, true)
		if err != nil {
			t.Fatal(err)
		}
		key := digest(p.URL)
		p.prior, err = readRuntimeRecord(s, key)
		if err != nil {
			t.Fatal(err)
		}
		p.prior.Grants[pair] = runtimeGrant{Confirmed: true, Generation: 1, KeyDigest: digest(randomID()), OperationID: newRuntimeUUID(), Capabilities: []string{runtimeStatusCapability}}
		if err := saveRuntimeRecord(s, key, p.prior); err != nil {
			t.Fatal(err)
		}
		return p
	}
	first, second := makePeer(true), makePeer(false)
	notificationPair := testPair(id, first.URL)
	if err := s.savePair(ctx, notificationPair); err != nil {
		t.Fatal(err)
	}
	_, err = manageRuntime(ctx, s, "status", runtimeRequest{V: 1, APIURL: "https://local-only.invalid", InstallationID: id}, true)
	if err != nil {
		t.Fatal(err)
	}
	q := uninstallConfirm{V: 1, Operation: op, Mode: "standard", RetireRoutes: true}
	preview := previewUninstallConfirmation(ctx, s, bin, q)
	if len(preview.Blockers) > 0 || len(preview.Retirements) != 2 || first.posts.Load()+second.posts.Load() != 0 {
		t.Fatal("preview must be local", preview.Blockers, preview.Retirements)
	}
	q = confirmUninstall(preview)
	legacy := q
	legacy.RetireRoutes = false
	if result := executeUninstallWithClient(ctx, s, bin, legacy, first.Client()); result.State != "plan_changed" {
		t.Fatal("changed scope accepted", result.State)
	}
	result := executeUninstallWithClient(ctx, s, bin, q, first.Client())
	if result.State != "partial" || !slices.Contains(result.Blockers, "runtime_retirement_unconfirmed") || first.posts.Load() != 1 || second.posts.Load() != 1 {
		t.Fatal("expected partial", result.Blockers, result.Steps, result.Retirements)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Fatal("lost executable before receipt", err)
	}
	if downgraded := previewUninstallConfirmation(ctx, s, bin, legacy); !slices.Contains(downgraded.Blockers, "runtime_retirement_changed") {
		t.Fatal("resumed without the original route scope")
	}
	resume := previewUninstallConfirmation(ctx, s, bin, q)
	if len(resume.Blockers) != 0 || resume.Operation != op || len(resume.Retirements) != 2 {
		t.Fatal("resume", resume.Blockers, resume.Retirements)
	}
	second.available.Store(true)
	result = executeUninstallWithClient(ctx, s, bin, confirmUninstall(resume), first.Client())
	if result.State != "standard_removed" || !slices.Contains(result.Steps, "runtime_routes_retired") {
		t.Fatal("unsettled", result.State, result.Blockers)
	}
	for _, p := range []*peer{first, second} {
		r, err := readRuntimeRecord(s, digest(p.URL))
		if err != nil || r.CredentialGeneration != 2 || r.Connector == p.prior.Connector || !r.ManualStop ||
			r.Grants[pair].Generation != 2 || r.Grants[pair].KeyDigest != "" || p.posts.Load() != 1 {
			t.Fatal("local withdrawal", err)
		}
		raw, err := os.ReadFile(result.Receipt)
		if err != nil || strings.Contains(string(raw), p.prior.Connector) || strings.Contains(string(raw), r.Connector) {
			t.Fatal("private credential in receipt")
		}
	}
	if retained, err := replyPair(s, pair); err != nil || retained.EncryptionKey != notificationPair.EncryptionKey {
		t.Fatal("lost notification pairing", err)
	}
	// A later indexed install has a new generation. Its first explicit enrollment
	// may use the retained Pair, without reviving the retired grant on its own.
	if err := os.WriteFile(bin, []byte("new installation"), 0700); err != nil {
		t.Fatal(err)
	}
	hash, err := runtimeBinaryDigest(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(installMetadataDir(bin), "image"), []byte(hash+" .mobterm-cli-install.fixture2 "+imageFileID(bin)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	key := digest(first.URL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manageRuntime(ctx, s, "rotate-connector", runtimeRequest{V: 1, APIURL: first.URL, InstallationID: id}, true); err == nil || err.Error() != "runtime_enrollment_required" {
		t.Fatal("retired route must first establish new consent", err)
	}
	enrollment := runtimeRequest{V: 1, APIURL: first.URL, InstallationID: id, RuntimeID: r.ID, OperationID: newRuntimeUUID(),
		Generation: &r.Generation, PairID: pair, GrantGeneration: 2, Capabilities: []string{runtimeStatusCapability}}
	if _, err := manageRuntime(ctx, s, "enroll", enrollment, false); err == nil {
		t.Fatal("reused retired grant generation")
	}
	enrollment.GrantGeneration++
	resultStatus, err := manageRuntime(ctx, s, "enroll", enrollment, false)
	if err != nil || resultStatus.GrantGeneration != 3 || !resultStatus.ManualStop {
		t.Fatal("explicit re-enrollment after reinstall", err)
	}
	renewed, err := readRuntimeRecord(s, key)
	if err != nil || renewed.Retirement != nil || renewed.Grants[pair].Confirmed || renewed.Grants[pair].KeyDigest != digest(notificationPair.EncryptionKey) {
		t.Fatal("new consent must await cloud confirmation", err)
	}
}
