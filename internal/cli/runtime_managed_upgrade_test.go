package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

func TestRuntimeUpgradeRejectsUnverifiedScopeIndex(t *testing.T) {
	ctx := t.Context()
	previous := version
	version = "v1.0.0"
	t.Cleanup(func() { version = previous })
	s, bin := testUninstallInstall(t)
	meta := installMetadataDir(bin)
	if _, err := s.installation(); err != nil {
		t.Fatal(err)
	}
	locks, err := lockImageCommand(ctx, []string{"upgrade"}, bin)
	if err != nil {
		t.Fatal(err)
	}
	locks.release()
	if owners, err := readScopeOwners(meta); err != nil || len(owners) != 0 {
		t.Fatal("worker registered an unclaimed installation", err)
	}
	if err := registerInstallScope(ctx, meta, s); err != nil {
		t.Fatal(err)
	}
	image, err := readInstallProvenance(bin)
	if err != nil {
		t.Fatal(err)
	}
	key := digest("https://fixture.invalid")
	r := runtimeRecord{Executable: bin}
	if err := os.MkdirAll(filepath.Join(s.Dir, "runtime-v1"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	if err := eligibleRuntimeUpgrade(ctx, s, key, r, bin, image); err != nil {
		t.Fatal("verified exclusive installation rejected", err)
	}
	if err := os.Symlink("missing", filepath.Join(meta, "scopes.json")); err != nil {
		t.Fatal(err)
	}
	if err := eligibleRuntimeUpgrade(ctx, s, key, r, bin, image); err == nil || err.Error() != "runtime_shared_installation" {
		t.Fatal("unverified index allowed a paired upgrade", err)
	}
}

func TestRuntimeUpgradeScopeOwnership(t *testing.T) {
	ctx := t.Context()
	s, bin := testUninstallInstall(t)
	meta := installMetadataDir(bin)
	if err := registerInstallScope(ctx, meta, s); err != nil {
		t.Fatal(err)
	}
	id, err := s.existingInstallation()
	if err != nil {
		t.Fatal(err)
	}
	const origin = "https://managed.invalid"
	key := digest(origin)
	if err := ensureRuntimeRecord(ctx, s, key, runtimeRequest{APIURL: origin, InstallationID: id}); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		if exclusiveUpgradeScope(ctx, s, key, bin) != want {
			t.Fatalf("expected exclusive=%t", want)
		}
	}
	check(true)
	other := testStore(t)
	if err := registerInstallScope(ctx, meta, other); err != nil {
		t.Fatal(err)
	}
	check(false)
	removed := other.Dir + "-old"
	if err := os.Rename(other.Dir, removed); err != nil {
		t.Fatal(err)
	}
	check(true)
	if owners, err := readScopeOwners(meta); err != nil || len(owners) != 2 {
		t.Fatal("inspection changed the index", err)
	}
	if err := os.Symlink("missing", other.Dir); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := os.Remove(other.Dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(other.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	check(false)
	if err := os.Remove(other.Dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(removed, other.Dir); err != nil {
		t.Fatal(err)
	}
	check(false)
}

func TestRuntimeUpgradeUnusedOrigin(t *testing.T) {
	ctx := t.Context()
	s, bin := testUninstallInstall(t)
	if err := registerInstallScope(ctx, installMetadataDir(bin), s); err != nil {
		t.Fatal(err)
	}
	id, err := s.existingInstallation()
	if err != nil {
		t.Fatal(err)
	}
	const current, other = "https://active.invalid", "https://unused.invalid"
	key, extra := digest(current), digest(other)
	for _, origin := range []string{current, other} {
		if err := ensureRuntimeRecord(ctx, s, digest(origin), runtimeRequest{APIURL: origin, InstallationID: id}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.savePair(ctx, testPair(id, current)); err != nil {
		t.Fatal(err)
	}
	adopter := filepath.Join(t.TempDir(), "adopter")
	log := adopter + ".log"
	if err := os.WriteFile(adopter, []byte("#!/bin/sh\nprintf '%s\\n' \"$4\" >>\"$0.log\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	start, err := readRuntimeRecord(s, extra)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		change func(*runtimeRecord)
		want   bool
	}{
		{"unused", func(*runtimeRecord) {}, true},
		{"no_generation", func(r *runtimeRecord) { r.CredentialGeneration = 0 }, true},
		{"installed", func(r *runtimeRecord) { r.Executable = bin }, false},
		{"grant", func(r *runtimeRecord) { r.Grants[randomID()] = runtimeGrant{Generation: 1} }, false},
		{"run", func(r *runtimeRecord) { r.Epoch = newRuntimeUUID() }, false},
		{"stop", func(r *runtimeRecord) { r.ManualStop = true }, false},
		{"service", func(r *runtimeRecord) { r.ServiceToken = randomID() }, false},
		{"rotated", func(r *runtimeRecord) { r.CredentialGeneration++ }, false},
		{"rotation_pending", func(r *runtimeRecord) { r.PendingRotation = &runtimeRotation{} }, false},
		{"wrong_binding", func(r *runtimeRecord) { r.Binding = digest("changed") }, false},
		{"wrong_origin", func(r *runtimeRecord) { r.APIURL = current }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := start
			r.Grants = map[string]runtimeGrant{}
			tc.change(&r)
			if err := saveRuntimeRecord(s, extra, r); err != nil {
				t.Fatal(err)
			}
			if exclusiveUpgradeScope(ctx, s, key, bin) != tc.want {
				t.Fatalf("expected exclusive=%t", tc.want)
			}
			if tc.want {
				if report := doctorRuntime(ctx, s); report.Status != "pass" || report.Counts["scopes"] != 1 {
					t.Fatal("unused origin affected diagnostics", report.Reason)
				}
				if err := adoptUpgradedScopes(ctx, s, adopter); err != nil {
					t.Fatal(err)
				}
				if got, err := os.ReadFile(log); err != nil || string(got) != current+"\n" {
					t.Fatal("local upgrade must adopt only the paired origin", err)
				}
				if err := os.Remove(log); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "no_generation" {
				if _, err := readRuntimeRecord(s, extra); err == nil {
					t.Fatal("inspection must not reactivate an obsolete connector")
				}
			}
		})
	}
	if _, err := os.Lstat(runtimeLockPath(s, extra)); !os.IsNotExist(err) {
		t.Fatal("inspection created a lock file", err)
	}
	if err := saveRuntimeRecord(s, extra, start); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockFile(ctx, runtimeLockPath(s, extra))
	if err != nil {
		t.Fatal(err)
	}
	allowed := exclusiveUpgradeScope(ctx, s, key, bin)
	unlock()
	if allowed || !exclusiveUpgradeScope(ctx, s, key, bin) {
		t.Fatal("held and idle lifetime locks must be distinguished")
	}
	p := testPair(id, other)
	p.PairID, p.Status = randomID(), "pending"
	if err := s.savePair(ctx, p); err != nil {
		t.Fatal(err)
	}
	if exclusiveUpgradeScope(ctx, s, key, bin) {
		t.Fatal("other origin has a Pair")
	}
	start.CredentialGeneration = 0
	if err := saveRuntimeRecord(s, extra, start); err != nil {
		t.Fatal(err)
	}
	if report := doctorRuntime(ctx, s); report.Reason != "runtime_scope_unverified" {
		t.Fatal("an invalid paired origin must remain visible", report.Reason)
	}
	if err := adoptUpgradedScopes(ctx, s, adopter); err == nil {
		t.Fatal("adopted an invalid paired origin")
	}
}

func TestRuntimeUpgradeGrantRetry(t *testing.T) {
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeUpgradeCapability})
	grant := r.Grants[p.PairID]
	grant.Confirmed = true
	r.Grants[p.PairID] = grant
	key := digest(r.APIURL)
	if err := saveRuntimeRecord(fx.s, key, r); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		budget  time.Duration
		success bool
	}{
		{"fresh retry", 10 * time.Second, true},
		{"transfer deadline", 3 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				frame := lifecycleFrame{V: 1, Action: "upgrade", Epoch: r.Epoch, Generation: &r.Generation}
				e := watchRequest(t, r, p, runtimeUpgradeCapability, "send", frame)
				// The worker already claimed this operation before the download.
				time.Sleep(31*time.Second + 900*time.Millisecond)
				ctx, cancel := context.WithTimeout(t.Context(), tc.budget)
				defer cancel()
				calls := 0
				transport := releaseTransport(func(req *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						<-req.Context().Done()
						return nil, req.Context().Err()
					}
					select {
					case <-req.Context().Done():
						return nil, req.Context().Err()
					case <-time.After(1500 * time.Millisecond):
						return fx.api.Client.Transport.RoundTrip(req)
					}
				})
				u := managedUpgrade{api: API{Client: &http.Client{Transport: transport}},
					gate: runtimeBusinessGate{Key: key, Pair: p, Envelope: e, Capability: runtimeUpgradeCapability}}
				check, err := u.authorize(ctx, fx.s, r.Epoch, r.Generation)
				if calls != 2 || (err == nil) != tc.success || u.gate.Envelope != e {
					t.Fatalf("reads=%d, err=%v, original request changed=%t", calls, err, u.gate.Envelope != e)
				}
				if tc.success {
					time.Sleep(501 * time.Millisecond)
					if err := runtimeBusinessClaim(check, fx.s); err == nil || err.Error() != "runtime_cloud_grant_unconfirmed" {
						t.Fatalf("expected stale grant after two seconds, got %v", err)
					}
				} else if ctx.Err() != context.DeadlineExceeded {
					t.Fatal("failed before the transfer deadline")
				}
			})
		})
	}
}

func TestRuntimeUpgradeGrantScope(t *testing.T) {
	generation := int64(3)
	f := lifecycleFrame{V: 1, Action: "upgrade", ID: newRuntimeUUID(), Epoch: newRuntimeUUID(), Generation: &generation,
		Runtime: newRuntimeUUID(), Installation: randomID(), CurrentVersion: "v1.0.0", TargetVersion: "v1.2.3", InstallGeneration: ".mobterm-cli-install.fixture", ReleaseID: 74, Expires: time.Now().Unix() + 29, SelectedAgents: &[]string{}}
	raw, _ := json.Marshal(f)
	for _, op := range []string{"send", "status"} {
		if _, err := parseMaintenanceFrame(runtimeUpgradeCapability, op, raw); err != nil {
			t.Fatal(op, err)
		}
		if _, err := parseLifecycleFrame(op, raw); err == nil {
			t.Fatal("lifecycle accepted upgrade")
		}
	}
	for _, selected := range [][]string{{"claude"}, {"codex", "pi", "omp"}} {
		other := f
		other.SelectedAgents = &selected
		body, _ := json.Marshal(other)
		for _, op := range []string{"send", "status"} {
			if _, err := parseMaintenanceFrame(runtimeUpgradeCapability, op, body); err != nil {
				t.Fatal(op, err)
			}
		}
		claim := func(frame lifecycleFrame) *managementClaim[lifecycleWork] {
			return newManagementClaim[lifecycleWork](Store{}, API{}, Pair{}, lifecycleJournalKind, frame.ID, frame.Expires, frame)
		}
		if claim(f).input == claim(other).input {
			t.Fatal("selection not bound to original upgrade claim")
		}
	}
	for _, change := range []func(*lifecycleFrame){
		func(v *lifecycleFrame) { v.Action = "restart" },
		func(v *lifecycleFrame) { v.TargetVersion = v.CurrentVersion },
		func(v *lifecycleFrame) { v.TargetVersion = "v0.0.1" },
		func(v *lifecycleFrame) { v.TargetVersion = "v2.0.0-beta" },
		func(v *lifecycleFrame) { v.TargetVersion = "https://fixture.invalid/latest" },
		func(v *lifecycleFrame) { v.InstallGeneration = "untracked" },
		func(v *lifecycleFrame) { v.ReleaseID = 0 },
		func(v *lifecycleFrame) { v.ReleaseID = 1 << 53 },
		func(v *lifecycleFrame) { v.SelectedAgents = nil },
		func(v *lifecycleFrame) { v.SelectedAgents = new([]string) },
		func(v *lifecycleFrame) { v.SelectedAgents = &[]string{"all"} },
		func(v *lifecycleFrame) { v.SelectedAgents = &[]string{"codex", "codex"} },
		func(v *lifecycleFrame) { v.SelectedAgents = &[]string{"codex,claude"} },
		func(v *lifecycleFrame) { v.SelectedAgents = &[]string{"pi", "claude"} },
	} {
		other := f
		change(&other)
		body, _ := json.Marshal(other)
		if _, err := parseMaintenanceFrame(runtimeUpgradeCapability, "send", body); err == nil {
			t.Fatal("unsafe upgrade accepted")
		}
	}
	if _, err := parseMaintenanceFrame(runtimeUpgradeCapability, "inspect", []byte(`{"v":1,"action":"uninstall"}`)); err == nil {
		t.Fatal("upgrade grant inspected removal")
	}
}

// These routes exist only in test binaries installed by the fixture. Every
// non-loopback request must match an offline fixture in the temporary HOME.
func configureUpgradeFixture() {
	if len(os.Args) < 3 || os.Args[1] != "daemon" || filepath.Base(os.Args[0]) != "mobterm-cli" {
		return
	}
	root := filepath.Join(os.Getenv("MOBTERM_CONFIG_DIR"), "test-release")
	if _, err := os.Stat(filepath.Join(root, "manifest")); err != nil {
		return
	}
	// Make only the worker lose sudo between a successful inspection and
	// execution. The real system unit keeps its original account and policy.
	if platformOS == "linux" && os.Args[2] == "maintenance-worker" && os.Getenv("MOBTERM_TEST_NO_PRIVS") == "" {
		if _, err := os.Stat(filepath.Join(root, "no-privileges")); err == nil {
			const setpriv = "/usr/bin/setpriv"
			_ = syscall.Exec(setpriv, append([]string{setpriv, "--no-new-privs", "--"}, os.Args...), append(os.Environ(), "MOBTERM_TEST_NO_PRIVS=1"))
			os.Exit(1)
		}
	}
	version = "v1.0.0"
	transport := http.DefaultTransport
	http.DefaultTransport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Hostname() == "127.0.0.1" {
			return transport.RoundTrip(req)
		}
		const repo = repositoryAPI + "example-org/renamed-cli"
		var file string
		switch req.URL.String() {
		case repositoryAPI + releaseRepo, repo:
			file = "repo"
		case repo + "/releases/tags/v1.2.3":
			file = "manifest"
		default:
			if !strings.HasPrefix(req.URL.String(), repo+"/releases/assets/") {
				return releaseResponse(404, nil), nil
			}
			file = filepath.Base(req.URL.Path)
		}
		body, err := os.ReadFile(filepath.Join(root, file))
		if err != nil {
			return releaseResponse(404, nil), nil
		}
		return releaseResponse(200, body), nil
	})
}

func prepareUpgradeFixture(t *testing.T, s Store, target []byte) {
	t.Helper()
	root := filepath.Join(s.Dir, "test-release")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	save := func(name string, b []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	gz, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	archive := tar.NewWriter(gz)
	for name, b := range map[string][]byte{"mobterm-cli": target, "build-info.json": buildInfoFixture(t)} {
		if err := archive.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0755, Size: int64(len(b))}); err != nil {
			t.Fatal(err)
		}
		if _, err := archive.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	manifest := releaseFixture(t, "release-stable.json")
	save("manifest", []byte(manifest))
	save("repo", []byte(releaseFixture(t, "release-repository.json")))
	var release struct {
		Assets []struct {
			Name string
			ID   int
		}
	}
	if err := json.Unmarshal([]byte(manifest), &release); err != nil {
		t.Fatal(err)
	}
	platform, _ := releaseTarget(platformOS, platformArch)
	name := platform.archive("v1.2.3")
	for _, a := range release.Assets {
		switch a.Name {
		case name:
			save(fmt.Sprint(a.ID), buf.Bytes())
		case "checksums.txt":
			save(fmt.Sprint(a.ID), []byte(nativeDigest(buf.Bytes())+"  "+name+"\n"))
		}
	}
}

func TestRuntimeUpgradeInstalledService(t *testing.T) {
	path := os.Getenv("MOBTERM_UPGRADE_TEST_BINARY")
	if path == "" || os.Geteuid() == 0 {
		t.Skip("requires a native v1.2.3 fixture under a non-root account")
	}
	target, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"success", "skip-agents", "relay-unavailable"} {
		t.Run(scenario, func(t *testing.T) { testManagedUpgrade(t, target, false, scenario) })
	}
}

// Opt in only on a disposable Linux runner. The installed test binary uses
// the real manager and sudo, with all release and relay traffic kept local.
func TestRuntimeUpgradeSystemService(t *testing.T) {
	if os.Getenv("MOBTERM_TEST_SYSTEMD_INSTALL") != "1" {
		t.Skip("requires a disposable systemd host")
	}
	if platformOS != "linux" || os.Geteuid() == 0 {
		t.Fatal("requires a non-root Linux account")
	}
	target, err := os.ReadFile(os.Getenv("MOBTERM_UPGRADE_TEST_BINARY"))
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"success", "relay-unavailable", "grant-revoked"} {
		t.Run(scenario, func(t *testing.T) { testManagedUpgrade(t, target, true, scenario) })
	}
}

func testManagedUpgrade(t *testing.T, target []byte, system bool, scenario string) {
	s, bin := testUninstallInstall(t)
	// A compatible, unselected launcher exposes accidental all-Agent setup.
	if !system {
		t.Setenv("PATH", filepath.Dir(bin)+":/usr/bin:/bin:/usr/sbin:/sbin")
		t.Setenv("CODEX_HOME", filepath.Join(os.Getenv("HOME"), ".codex"))
		t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(os.Getenv("HOME"), ".claude"))
		for _, name := range []string{"codex", "claude"} {
			banner := agentOutput(name, agentCompatibilities[name].reference)
			writeLayoutFile(t, filepath.Join(filepath.Dir(bin), name), []byte("#!/bin/sh\necho "+shellQuote(banner)+"\n"), 0700)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	old, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err = atomicWrite(bin, old, 0755); err != nil {
		t.Fatal(err)
	}
	generation := ".mobterm-cli-install.fixture1"
	oldID := imageFileID(bin)
	if err = atomicWrite(filepath.Join(installMetadataDir(bin), "image"), []byte(nativeDigest(old)+" "+generation+" "+imageFileID(bin)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	prepareUpgradeFixture(t, s, target)
	connections := make(chan *websocket.Conn, 8)
	receipts := make(chan runtimeBusinessEnvelope, 8)
	pair := testPair(id, "")
	caps := []string{runtimeUpgradeCapability}
	targetHash := nativeDigest(target)
	var deniedAfterStop atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r, err := readRuntimeRecord(s, digest("https://"+req.Host))
		if err != nil || req.Header.Get("Authorization") != "Bearer "+r.Connector {
			w.WriteHeader(403)
			return
		}
		switch {
		case strings.HasSuffix(req.URL.Path, "/grants/"+pair.PairID):
			if scenario == "grant-revoked" {
				if held, err := runtimeHeld(s, digest("https://"+req.Host)); err == nil && !held {
					deniedAfterStop.Store(true)
					w.WriteHeader(403)
					return
				}
			}
			printJSON(w, map[string]any{"pair_id": pair.PairID, "runtime_id": r.ID, "installation_id": id, "credential_generation": r.CredentialGeneration, "grant_generation": 1, "enabled": true, "capabilities": caps})
		case strings.HasSuffix(req.URL.Path, "/receipts"):
			var receipt runtimeBusinessEnvelope
			if json.NewDecoder(req.Body).Decode(&receipt) != nil {
				w.WriteHeader(400)
				return
			}
			receipts <- receipt
			w.Write([]byte("{}"))
		default:
			if installed, err := readInstallProvenance(bin); scenario == "relay-unavailable" && err == nil && installed.Hash == targetHash {
				w.WriteHeader(503)
				return
			}
			echoRelayProtocols(t, w, req)
			ws, err := websocket.Accept(w, req, nil)
			if err != nil {
				return
			}
			defer ws.CloseNow()
			connections <- ws
			for {
				_, raw, err := ws.Read(req.Context())
				if err != nil {
					return
				}
				var out runtimeBusinessEnvelope
				if json.Unmarshal(raw, &out) == nil && out.Type == "business_receipt" {
					receipts <- out
				}
			}
		}
	}))
	defer server.Close()
	pair.APIURL = server.URL
	t.Setenv("MOBTERM_CONFIG_DIR", s.Dir)
	cert := filepath.Join(os.Getenv("HOME"), "ca.pem")
	if err = os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", cert)
	t.Setenv("GODEBUG", "x509sslcertoverrideplatform=1")
	if err = s.savePair(t.Context(), pair); err != nil {
		t.Fatal(err)
	}
	cli := func(op string, f *runtimeRequest) runtimeStatus {
		t.Helper()
		args := []string{"daemon", op, "--origin", server.URL, "--json"}
		if f != nil {
			args = []string{"daemon", op, "--stdin-frame", "--json"}
		}
		cmd := exec.CommandContext(t.Context(), bin, args...)
		if f != nil {
			cmd.Stdin = bytes.NewReader(interactionFrameBytes(f))
		}
		raw, e := cmd.CombinedOutput()
		var status runtimeStatus
		if e != nil || json.Unmarshal(raw, &status) != nil {
			t.Fatal("fixture CLI failed", op, e)
		}
		return status
	}
	var before runtimeStatus
	if system {
		defer cleanupUpgradeUnit(t, s, bin, server.URL)
		if err := startUpgradeSystemBaseline(t, bin, server.URL); err != nil {
			t.Fatal("starting system service", err)
		}
		before = cli("status", nil)
	} else {
		before = cli("start", nil)
		defer exec.Command(bin, "daemon", "stop", "--origin", server.URL, "--json").Run()
	}
	q := runtimeRequest{V: 1, APIURL: server.URL, InstallationID: id, RuntimeID: before.ID, OperationID: newRuntimeUUID(), Generation: &before.Generation, PairID: pair.PairID, GrantGeneration: 1, Capabilities: caps}
	cli("enroll", &q)
	unconfirmed, err := readRuntimeRecord(s, digest(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	inspect := watchRequest(t, unconfirmed, pair, runtimeUpgradeCapability, "inspect", lifecycleFrame{V: 1, Action: "status"})
	check := context.WithValue(t.Context(), runtimeBusinessContextKey{}, &runtimeBusinessGate{
		Key: digest(server.URL), Pair: pair, Capability: runtimeUpgradeCapability, Envelope: inspect,
	})
	if err := runtimeBusinessLocalCheck(check, s); err == nil || err.Error() != "runtime_capability_not_authorized" {
		t.Fatal("unconfirmed upgrade grant was not rejected", err)
	}
	cli("confirm-enrollment", &q)
	if err := runtimeBusinessLocalCheck(check, s); err != nil {
		t.Fatal(err)
	}
	if scenario == "success" {
		// Repeat the normal inspect/send flow after a disposable configuration
		// was removed and an SSH client queried another, never started origin.
		temporary := testStore(t)
		if err := registerInstallScope(t.Context(), installMetadataDir(bin), temporary); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(temporary.Dir); err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), bin, "daemon", "status", "--origin", "https://unused.invalid", "--json")
		if err := cmd.Run(); err != nil {
			t.Fatal("unused origin status", err)
		}
	}
	next := func() *websocket.Conn {
		t.Helper()
		select {
		case conn := <-connections:
			return conn
		case <-time.After(12 * time.Second):
			t.Fatal("missing authenticated connection")
			return nil
		}
	}
	conn := next()
	load := func() runtimeRecord {
		t.Helper()
		r, err := readRuntimeRecord(s, digest(server.URL))
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	original := load()
	exchange := func(op string, frame lifecycleFrame) json.RawMessage {
		t.Helper()
		e := watchRequest(t, load(), pair, runtimeUpgradeCapability, op, frame)
		wire, _ := json.Marshal(e)
		ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
		defer cancel()
		if err := conn.Write(ctx, websocket.MessageText, wire); err != nil {
			t.Fatal(err)
		}
		select {
		case out := <-receipts:
			if out.RequestID != e.RequestID || out.Capability != runtimeUpgradeCapability {
				t.Fatal("receipt mismatch")
			}
			result, _ := businessResultFixture(t, pair, &out)
			if !result.OK {
				t.Fatal("rejected", op, result.Error)
			}
			return result.Result
		case <-ctx.Done():
			t.Fatal("no upgrade receipt", op)
			return nil
		}
	}
	var host lifecycleHost
	if json.Unmarshal(exchange("inspect", lifecycleFrame{V: 1, Action: "status"}), &host) != nil || host.Status.InstalledVersion != "v1.0.0" {
		t.Fatal("missing old installation")
	}
	checkBoot := func(status runtimeStatus) {
		t.Helper()
		if system && (status.PolicySource != "administrator" || status.ServiceLevel != "boot" || status.SupervisionBackend != "systemd" || status.State != "running") {
			t.Fatal("missing system service identity", status.PolicySource, status.ServiceLevel, status.SupervisionBackend, status.State)
		}
	}
	checkBoot(host.Status)
	f := lifecycleFrame{V: 1, Action: "upgrade", ID: newRuntimeUUID(), Installation: id, Runtime: original.ID, Epoch: original.Epoch, Generation: &original.Generation, Expires: time.Now().Unix() + 29, TargetVersion: "v1.2.3", CurrentVersion: "v1.0.0", InstallGeneration: generation, ReleaseID: 74, SelectedAgents: &[]string{}}
	if !system && scenario != "skip-agents" {
		f.SelectedAgents = &[]string{"codex"}
	}
	if scenario == "success" {
		mismatch := f
		mismatch.ID = newRuntimeUUID()
		mismatch.ReleaseID++
		var rejected lifecycleResult
		if json.Unmarshal(exchange("send", mismatch), &rejected) != nil || rejected.State != "failed" ||
			rejected.Error != "runtime_upgrade_release_unavailable" || load().Epoch != original.Epoch {
			t.Fatal("mismatched release replaced the installation")
		}
		if system {
			marker := filepath.Join(s.Dir, "test-release", "no-privileges")
			if err := os.WriteFile(marker, nil, 0600); err != nil {
				t.Fatal(err)
			}
			denied := f
			denied.ID = newRuntimeUUID()
			var refusal lifecycleResult
			if json.Unmarshal(exchange("send", denied), &refusal) != nil || refusal.State != "failed" ||
				refusal.Error != errUpgradeAdministrator.Error() || load().Epoch != original.Epoch || imageFileID(bin) != oldID {
				t.Fatal("lost sudo authorization disturbed a running service", refusal.State, refusal.Error)
			}
			if err := os.Remove(marker); err != nil {
				t.Fatal(err)
			}
		}
	}
	var result lifecycleResult
	if json.Unmarshal(exchange("send", f), &result) != nil || result.ID != f.ID {
		t.Fatal("malformed receipt")
	}
	want := "v1.2.3"
	if scenario != "success" && scenario != "skip-agents" {
		want = "v1.0.0"
		if result.State != "failed" || result.Error != "runtime_upgrade_rolled_back" {
			t.Fatal("missing rollback", result.State, result.Error)
		}
	} else if result.State != "completed" || result.Host == nil || result.Host.Status.RunningVersion != want || result.Host.Status.InstalledVersion != want || result.Host.Generation != generation || result.IntegrationState != "complete" {
		t.Fatal("missing upgrade", result.State, result.Error, result.IntegrationState)
	} else {
		checkBoot(result.Host.Status)
	}
	if !system {
		for _, name := range []string{"codex", "claude"} {
			expected := name == "codex" && scenario == "success"
			if found, err := reconcileCandidate(s, name, "hooks"); err != nil || found != expected {
				t.Fatal("unexpected hook ownership after upgrade", name, found, err)
			}
		}
	}
	conn = next()
	now := load()
	if now.ID != original.ID || now.Installation != original.Installation || now.Epoch == original.Epoch || now.Generation <= original.Generation ||
		!now.Grants[pair.PairID].Confirmed || now.Grants[pair.PairID].KeyDigest != original.Grants[pair.PairID].KeyDigest || now.Connector != original.Connector {
		t.Fatal("scope or enrollment changed")
	}
	after := cli("status", nil)
	checkBoot(after)
	if system {
		if now.Definition == nil || original.Definition == nil || *now.Definition != *original.Definition || now.ServiceToken != original.ServiceToken ||
			now.SupervisionRevision != original.SupervisionRevision || deniedAfterStop.Load() != (scenario == "grant-revoked") {
			t.Fatal("service ownership changed or missed the post-stop grant check")
		}
		image, err := verifiedUpgradeImage(bin)
		if err != nil || image.Generation != generation || !verifiedRuntimeManager(bin, image.Hash) ||
			scenario == "success" && image.Hash != targetHash || scenario != "success" && (image.FileID != oldID || image.Hash != nativeDigest(old)) {
			t.Fatal("unverified system service image", err)
		}
	}
	if after.InstalledVersion != want || after.RunningVersion != want || !after.RelayConnected {
		t.Fatal("wrong recovered version")
	}
	var recovered lifecycleResult
	if json.Unmarshal(exchange("status", f), &recovered) != nil || recovered.State != result.State || recovered.ID != f.ID || load().Epoch != now.Epoch {
		t.Fatal("status replayed or lost the operation")
	}
}

func TestRuntimeUpgradeHandoff(t *testing.T) {
	previous := version
	t.Cleanup(func() { version = previous })
	version = "v1.0.0"
	s := testStore(t)
	if err := os.MkdirAll(filepath.Join(s.Dir, "runtime-v1"), 0700); err != nil {
		t.Fatal(err)
	}
	key, id := digest("origin"), digest("worker")
	f := lifecycleFrame{V: 1, Action: "upgrade", ID: newRuntimeUUID(), CurrentVersion: version, TargetVersion: "v1.2.3", SelectedAgents: &[]string{}}
	work := lifecycleWork{
		Frame: f, Envelope: runtimeBusinessEnvelope{Operation: "send", Capability: runtimeUpgradeCapability},
		Image: "test-image", Result: lifecycleResult{V: 1, ID: f.ID, State: "executing"},
	}
	j := managementJournal[lifecycleWork]{V: 1, Kind: lifecycleJournalKind, Entries: map[string]managementEntry[lifecycleWork]{
		id: {Owner: digest("owner"), Digest: digest("request"), Created: time.Now().Unix(), Receipt: &work},
	}}
	if err := j.save(s, key, lifecycleJournalKind); err != nil {
		t.Fatal(err)
	}
	h := upgradeHandoff{V: 1, Key: key, ID: id, Nonce: randomID(), Prior: digest("prior"), Target: digest("target"),
		Request: upgradeRequestDigest(work), Deadline: time.Now().Add(time.Minute).UnixMilli()}
	if _, err := h.transfer(t.Context(), s, false); err != nil {
		t.Fatal(err)
	}
	if _, err := h.transfer(t.Context(), s, false); err == nil {
		t.Fatal("already issued")
	}
	if _, err := h.transfer(t.Context(), s, true); err == nil {
		t.Fatal("old image accepted the handoff")
	}
	version = f.TargetVersion
	for _, mutate := range []func(*upgradeHandoff){
		func(h *upgradeHandoff) { h.Prior = digest("changed source") },
		func(h *upgradeHandoff) { h.Target = digest("changed package") },
		func(h *upgradeHandoff) { h.Nonce = randomID() },
		func(h *upgradeHandoff) { h.Deadline++ },
		func(h *upgradeHandoff) {
			other := work
			other.Frame.SelectedAgents = &[]string{"codex"}
			h.Request = upgradeRequestDigest(other)
		},
	} {
		other := h
		mutate(&other)
		if _, err := other.transfer(t.Context(), s, true); err == nil {
			t.Fatal("accepted a changed handoff")
		}
	}
	won := make(chan bool, 2)
	for range 2 {
		go func() {
			_, err := h.transfer(t.Context(), s, true)
			won <- err == nil
		}()
	}
	if <-won == <-won {
		t.Fatal("exactly one candidate must consume the handoff")
	}
	if _, err := h.transfer(t.Context(), s, true); err == nil {
		t.Fatal("accepted a replay")
	}
}

func TestRuntimeUpgradeHandoffResult(t *testing.T) {
	s := testStore(t)
	if err := os.MkdirAll(filepath.Join(s.Dir, "runtime-v1"), 0700); err != nil {
		t.Fatal(err)
	}
	key, id := digest("origin"), digest("worker")
	f := lifecycleFrame{V: 1, Action: "upgrade", ID: newRuntimeUUID()}
	for _, tc := range []struct{ handoff, outcome, want, code string }{
		{digest("offered"), "", "failed", "runtime_upgrade_unavailable"},
		{"consumed", "", "partial", "runtime_upgrade_rollback_unconfirmed"},
		{"consumed", "completed", "completed", ""},
		{"consumed", "failed", "failed", "runtime_upgrade_rolled_back"},
	} {
		work := lifecycleWork{
			Frame: f, Envelope: runtimeBusinessEnvelope{Operation: "send", Capability: runtimeUpgradeCapability},
			Handoff: tc.handoff, Result: lifecycleResult{V: 1, ID: f.ID, State: "executing"},
		}
		j := managementJournal[lifecycleWork]{V: 1, Kind: lifecycleJournalKind, Entries: map[string]managementEntry[lifecycleWork]{
			id: {Owner: digest("owner"), Digest: digest("request"), Created: time.Now().Unix(), Receipt: &work},
		}}
		if err := j.save(s, key, lifecycleJournalKind); err != nil {
			t.Fatal(err)
		}
		if tc.outcome != "" {
			child := lifecycleResult{V: 1, ID: f.ID, State: tc.outcome, Error: tc.code}
			if err := finishMaintenanceWorker(t.Context(), s, key, id, work, &child); err != nil {
				t.Fatal(err)
			}
		}
		parent := work.Result
		if err := finishMaintenanceWorker(t.Context(), s, key, id, work, &parent); err != nil {
			t.Fatal(err)
		}
		if parent.State != tc.want || parent.Error != tc.code {
			t.Fatalf("got %s %s, want %s %s", parent.State, parent.Error, tc.want, tc.code)
		}
		stored, err := loadManagementOperations[lifecycleWork](s, key, lifecycleJournalKind, time.Now().Unix())
		if err != nil || stored.Entries[id].Receipt == nil || stored.Entries[id].Receipt.Handoff != "" || stored.Entries[id].Receipt.Result.State != tc.want {
			t.Fatal("missing terminal result", err)
		}
	}
}

func TestRuntimeUpgradeHandoffLocksSurviveWorkerExit(t *testing.T) {
	_, bin := testUninstallInstall(t)
	locks, err := lockImageCommand(t.Context(), []string{"upgrade"}, bin)
	if err != nil {
		t.Fatal(err)
	}
	defer locks.release()
	if len(locks) != 2 {
		t.Fatal("missing installation locks")
	}
	cmd := exec.CommandContext(t.Context(), "/bin/cat")
	cmd.ExtraFiles = locks
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	locks.release()
	meta := installMetadataDir(bin)
	for _, path := range []string{meta, filepath.Join(meta, ".upgrade-lock")} {
		file, err := os.Open(path)
		if err != nil {
			t.Error(err)
			continue
		}
		if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != syscall.EWOULDBLOCK {
			t.Error("candidate lost an inherited lock", err)
		}
		file.Close()
	}
	input.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	again, err := lockImageCommand(ctx, []string{"upgrade"}, bin)
	if err != nil {
		t.Fatal("lock survived both processes", err)
	}
	again.release()
}
