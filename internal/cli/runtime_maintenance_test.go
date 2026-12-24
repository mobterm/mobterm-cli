package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Exercise the installed executable and its actual host service manager. The
// relay is local TLS and the only management grant belongs to this fixture.
func TestManagedDisableSupervisionRespectsAdministratorAndStoppedScopes(t *testing.T) {
	s, q, status := runtimeFixture(t, "https://fixture.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	r.ManualStop = true
	r.SupervisionRevision = newRuntimeUUID()
	r.PolicySource = "administrator"
	if err := saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	q.OperationID, q.Generation = newRuntimeUUID(), &status.Generation
	frame := lifecycleFrame{V: 1, ID: q.OperationID, Installation: q.InstallationID, Runtime: q.RuntimeID, Epoch: newRuntimeUUID(), Generation: q.Generation, Expires: time.Now().Unix() + 25}
	for _, action := range []string{"start", "prepare-system", "adopt-install"} {
		frame.Action = action
		raw, err := json.Marshal(frame)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseLifecycleFrame("send", raw); err == nil {
			t.Fatalf("remote %s accepted", action)
		}
	}
	managed := context.WithValue(t.Context(), runtimeBusinessContextKey{}, &runtimeBusinessGate{})
	if _, err := manageRuntime(managed, s, "enable-supervision", q, false); err == nil || err.Error() != "runtime_lifecycle_scope_changed" {
		t.Fatalf("online registration without a retained unit: %v", err)
	}
	if _, err := manageRuntime(managed, s, "disable-supervision", q, false); err == nil || err.Error() != "runtime_service_administrator_required" {
		t.Fatalf("administrator policy: %v", err)
	}
	unchanged, err := readRuntimeRecord(s, key)
	if err != nil || unchanged.Generation != r.Generation || unchanged.PolicySource != r.PolicySource || unchanged.SupervisionRevision != r.SupervisionRevision {
		t.Fatal("administrator policy changed", err)
	}
	r.PolicySource = "install"
	if err := saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	if _, err := manageRuntime(managed, s, "disable-supervision", q, false); err == nil || err.Error() != "runtime_lifecycle_scope_changed" {
		t.Fatalf("stopped managed scope: %v", err)
	}
	after, err := manageRuntime(t.Context(), s, "disable-supervision", q, false)
	if err != nil || after.Generation != r.Generation+1 || after.State != "stopped" || !after.ManualStop || after.SupervisionMode != "detached" || after.PolicySource != "disabled" {
		t.Fatal("trusted disable altered the manual stop", err)
	}
}

func TestRuntimeMaintenanceHelperSurvivesServiceExit(t *testing.T) {
	testRuntimeMaintenance(t, "")
}

// Only a disposable Linux runner may install a real system unit.
func TestRuntimeMaintenanceSystemService(t *testing.T) {
	if os.Getenv("MOBTERM_TEST_SYSTEMD_INSTALL") != "1" {
		t.Skip("requires a disposable systemd host")
	}
	if platformOS != "linux" || os.Geteuid() == 0 {
		t.Fatal("requires a non-root Linux account")
	}
	for _, variant := range []string{"enabled", "disabled"} {
		t.Run(variant, func(t *testing.T) { testRuntimeMaintenance(t, variant) })
	}
}

func testRuntimeMaintenance(t *testing.T, systemState string) {
	system := systemState != ""
	if os.Geteuid() == 0 {
		t.Skip("requires non-root installation account")
	}
	s, bin := testUninstallInstall(t)
	if platformOS == "linux" {
		// The real user manager searches its own HOME, not our temporary
		// HOME. Keep this fixture in the account's volatile unit path.
		dir := os.Getenv("XDG_RUNTIME_DIR")
		if dir == "" {
			dir = "/run/user/" + strconv.Itoa(os.Geteuid())
		}
		if doctorDirectory(dir) == nil {
			t.Setenv("XDG_CONFIG_HOME", dir)
		} else {
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(os.Getenv("HOME"), ".config"))
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if err = atomicWrite(bin, data, 0755); err != nil {
		t.Fatal(err)
	}
	if err = atomicWrite(filepath.Join(installMetadataDir(bin), "image"), []byte(nativeDigest(data)+" .mobterm-cli-install.fixture1 "+imageFileID(bin)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	encryptionKey := make([]byte, 32)
	if _, err := rand.Read(encryptionKey); err != nil {
		t.Fatal(err)
	}
	pair := Pair{SetupPacket: SetupPacket{V: 1, InstallationID: id, PairID: newRuntimeUUID(), EncryptionKey: base64.StdEncoding.EncodeToString(encryptionKey), SendToken: randomID()}, Status: "active"}
	streams := make(chan *websocket.Conn, 16)
	receipts := make(chan runtimeBusinessEnvelope, 16)
	snapshots := make(chan runtimeBusinessEnvelope, 16)
	var key string
	var retirements atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r, e := readRuntimeRecord(s, key)
		if e != nil || req.Header.Get("Authorization") != "Bearer "+r.Connector {
			w.WriteHeader(403)
			return
		}
		switch {
		case strings.HasSuffix(req.URL.Path, "/grants/"+pair.PairID):
			_ = json.NewEncoder(w).Encode(map[string]any{"runtime_id": r.ID, "installation_id": id, "pair_id": pair.PairID, "enabled": true, "credential_generation": r.CredentialGeneration, "grant_generation": 1, "capabilities": []string{runtimeLifecycleCapability}})
		case strings.HasSuffix(req.URL.Path, "/retire"):
			var q struct {
				Operation  string `json:"operation_id"`
				Generation int64  `json:"credential_generation"`
			}
			if req.Method != http.MethodPost || json.NewDecoder(req.Body).Decode(&q) != nil || r.Retirement == nil || q.Operation != r.Retirement.Operation || q.Generation != r.CredentialGeneration {
				w.WriteHeader(400)
				return
			}
			retirements.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"v": 1, "state": "retired", "installation_id": id, "runtime_id": r.ID, "operation_id": q.Operation, "credential_generation": q.Generation})
		case strings.HasSuffix(req.URL.Path, "/receipts"):
			var receipt runtimeBusinessEnvelope
			if req.Method != http.MethodPost || json.NewDecoder(req.Body).Decode(&receipt) != nil {
				w.WriteHeader(400)
				return
			}
			receipts <- receipt
			w.Write([]byte("{}"))
		default:
			echoRelayProtocols(t, w, req)
			c, e := websocket.Accept(w, req, nil)
			if e != nil {
				return
			}
			defer c.CloseNow()
			streams <- c
			for {
				_, raw, e := c.Read(req.Context())
				if e != nil {
					return
				}
				var out runtimeBusinessEnvelope
				if json.Unmarshal(raw, &out) == nil {
					switch out.Type {
					case "business_receipt":
						receipts <- out
					case "runtime_snapshot":
						snapshots <- out
					}
				}
			}
		}
	}))
	defer srv.Close()
	pair.APIURL = srv.URL
	key = digest(pair.APIURL)
	cert := filepath.Join(os.Getenv("HOME"), "ca.pem")
	if err = os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", cert)
	t.Setenv("GODEBUG", "x509sslcertoverrideplatform=1")
	t.Setenv("MOBTERM_CONFIG_DIR", s.Dir)
	if err = s.savePair(t.Context(), pair); err != nil {
		t.Fatal(err)
	}
	cli := func(action string) runtimeStatus {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), bin, "daemon", action, "--origin", pair.APIURL, "--json")
		if action == "adopt-install" {
			cmd.Env = append(cmd.Environ(), deferIntegrationEnv+"=1")
			cmd.Args = append(cmd.Args, "--user-service")
		}
		body, e := cmd.CombinedOutput()
		if e != nil {
			t.Fatalf("%s: %s %v", action, body, e)
		}
		var status runtimeStatus
		if e = json.Unmarshal(body, &status); e != nil {
			t.Fatal(e)
		}
		return status
	}
	// Simulate the on-disk policy of an installation originally admitted
	// without its session manager. A later explicit adoption promotes the live
	// fallback without granting any capability or changing installation identity.
	var initial runtimeStatus
	if system {
		defer func() {
			if _, err := os.Stat(bin); err == nil {
				cleanupUpgradeUnit(t, s, bin, srv.URL)
			}
		}()
		if err := startUpgradeSystemBaseline(t, bin, srv.URL); err != nil {
			t.Fatal("starting system service", err)
		}
		initial = cli("status")
	} else {
		detached := cli("start")
		record, err := readRuntimeRecord(s, key)
		if err != nil || record.ServiceToken != "" {
			t.Fatal("detached fixture", err)
		}
		record.PolicySource = "install"
		if err = saveRuntimeRecord(s, key, record); err != nil {
			t.Fatal(err)
		}
		initial = cli("adopt-install")
		if initial.SupervisionBackend != "unavailable" && (initial.Epoch == detached.Epoch || initial.SupervisionMode != "user_session") {
			t.Fatal("active install did not promote fallback")
		}
		t.Cleanup(func() { _ = exec.Command(bin, "daemon", "stop", "--origin", pair.APIURL, "--json").Run() })
	}
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	q := runtimeRequest{V: 1, APIURL: r.APIURL, InstallationID: r.Installation, RuntimeID: r.ID, OperationID: newRuntimeUUID(), Generation: &r.Generation, PairID: pair.PairID, GrantGeneration: 1, Capabilities: []string{runtimeLifecycleCapability}}
	for _, op := range []string{"enroll", "confirm-enrollment"} {
		cmd := exec.CommandContext(t.Context(), bin, "daemon", op, "--stdin-frame", "--json")
		cmd.Stdin = strings.NewReader(string(interactionFrameBytes(q)))
		if raw, e := cmd.CombinedOutput(); e != nil {
			t.Fatalf("%s: %s", op, raw)
		}
	}
	k, _ := decode64(pair.EncryptionKey, 32)
	nextConnection := func() *websocket.Conn {
		t.Helper()
		var conn *websocket.Conn
		select {
		case conn = <-streams:
		case <-time.After(10 * time.Second):
			t.Fatal("no authenticated service connection")
		}
		// Confirmation can replace an in-flight connection, so use the latest.
		for len(streams) > 0 {
			conn = <-streams
		}
		return conn
	}
	exchange := func(conn *websocket.Conn, status runtimeStatus, operation string, f lifecycleFrame) json.RawMessage {
		t.Helper()
		now := time.Now().Unix()
		e := runtimeBusinessEnvelope{Type: "business_request", V: 1, RuntimeID: r.ID, InstallationID: id, PairID: pair.PairID, RequestID: newRuntimeUUID(), CredentialGeneration: r.CredentialGeneration, GrantGeneration: 1, RunEpoch: status.Epoch, StopGeneration: status.Generation, Capability: runtimeLifecycleCapability, Operation: operation, IssuedAt: now, Deadline: now + 30}
		raw, _ := json.Marshal(map[string]any{"capability": e.Capability, "operation": operation, "frame": f})
		sealed, err := sealRuntimeBusiness(k, pair.APIURL, e, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		wire, _ := json.Marshal(sealed)
		ctx, cancel := context.WithTimeout(t.Context(), 29*time.Second)
		if err = conn.Write(ctx, websocket.MessageText, wire); err != nil {
			cancel()
			t.Fatal(err)
		}
		var out runtimeBusinessEnvelope
		select {
		case out = <-receipts:
		case <-ctx.Done():
			cancel()
			j, _ := loadManagementOperations[lifecycleWork](s, key, lifecycleJournalKind, time.Now().Unix())
			for _, a := range j.Entries {
				if a.Receipt != nil {
					t.Log(a.Receipt.Frame.Action, a.Receipt.Result.State, a.Receipt.Result.Error)
				}
			}
			t.Fatal("no terminal receipt", f.Action, cli("status").State)
		}
		cancel()
		plain, err := openRuntimeBusiness(k, pair.APIURL, out)
		if err != nil {
			t.Fatal(err)
		}
		var wrapped runtimeBusinessReply
		if out.RequestID != e.RequestID || json.Unmarshal(plain, &wrapped) != nil || !wrapped.OK {
			t.Fatalf("%s request failed: %s", f.Action, plain)
		}
		return wrapped.Result
	}
	uninstall := func(started runtimeStatus) {
		t.Helper()
		conn := nextConnection()
		// Installation-level retirement at the same origin can include a second
		// Pair, while its identity remains private in the first Pair's preview.
		other := pair
		other.PairID = newRuntimeUUID()
		if err := s.savePair(t.Context(), other); err != nil {
			t.Fatal(err)
		}
		var plan uninstallPlan
		preview := exchange(conn, started, "inspect", lifecycleFrame{V: 1, Action: "uninstall"})
		var impact struct {
			Count int `json:"affected_pair_count"`
		}
		if json.Unmarshal(preview, &impact) != nil || impact.Count != 2 || bytes.Contains(preview, []byte(other.PairID)) {
			t.Fatal("shared Pair exposure", impact.Count)
		}
		if err := json.Unmarshal(preview, &plan); err != nil || plan.State != "preview" || len(plan.Blockers) > 0 || !plan.RetireRoutes || len(plan.Retirements) != 1 {
			t.Fatal("preview", string(preview), err)
		}
		if plan.RequiresSystemRemoval != system || system && !slices.Contains(plan.Services, r.ID) {
			t.Fatal("service missing from confirmed plan")
		}
		if system {
			denied := exec.CommandContext(t.Context(), "/usr/bin/setpriv", "--no-new-privs", "--", bin, "uninstall", "--stdin-frame", "--json")
			denied.Stdin = bytes.NewReader(interactionFrameBytes(uninstallConfirm{V: 1, Mode: "standard", Operation: plan.Operation, Digest: plan.Digest, Confirm: true, AllowPartial: true, RetireRoutes: true}))
			raw, err := denied.CombinedOutput()
			var blocked uninstallPlan
			if err == nil || json.Unmarshal(raw, &blocked) != nil || blocked.State != "blocked" || !slices.Contains(blocked.Blockers, "runtime_service_administrator_required") {
				t.Fatalf("unexpected privilege preflight: %v %s", err, raw)
			}
			if _, err := os.Lstat(filepath.Join(installMetadataDir(bin), "maintenance")); !os.IsNotExist(err) || checkUninstallFence(s) != nil || cli("status").Epoch != started.Epoch {
				t.Fatal("denial changed service or blocked installation")
			}
		}
		f := lifecycleFrame{V: 1, Action: "uninstall", ID: plan.Operation, PlanDigest: plan.Digest, Installation: id, Runtime: r.ID, Epoch: started.Epoch, Generation: &started.Generation, Expires: time.Now().Unix() + 29}
		accepted := exchange(conn, started, "send", f)
		var received lifecycleResult
		if json.Unmarshal(accepted, &received) != nil || received.State != "accepted" || received.ID != f.ID {
			t.Fatal("handoff", string(accepted))
		}
		deadline := time.Now().Add(29 * time.Second)
		var final uninstallPlan
		for time.Now().Before(deadline) {
			body, _ := os.ReadFile(plan.Receipt)
			if json.Unmarshal(body, &final) == nil && final.State == "standard_removed" {
				j, _ := loadManagementOperations[lifecycleWork](s, key, lifecycleJournalKind, time.Now().Unix())
				op := newManagementClaim[lifecycleWork](s, API{}, pair, lifecycleJournalKind, f.ID, f.Expires, f)
				if last := j.Entries[op.id].Receipt; last != nil && last.Result.State == "completed" {
					break
				}
			}
			time.Sleep(80 * time.Millisecond)
		}
		if _, err := os.Lstat(bin); !os.IsNotExist(err) || final.State != "standard_removed" || final.Operation != f.ID || !slices.Contains(final.Steps, "runtime_routes_retired") || retirements.Load() != 1 {
			j, _ := loadManagementOperations[lifecycleWork](s, key, lifecycleJournalKind, time.Now().Unix())
			for _, a := range j.Entries {
				if a.Receipt != nil && a.Receipt.Frame.ID == f.ID {
					t.Log("worker", a.Receipt.Result.State, a.Receipt.Result.Error)
				}
			}
			t.Fatal("uninstall proof", final.State, final.Blockers, final.Steps, err)
		}
		if retained, err := replyPair(s, pair.PairID); err != nil || retained.EncryptionKey != pair.EncryptionKey {
			t.Fatal("notification pair not retained", err)
		}
		t.Log("standard uninstall verified", final.State)
		if system {
			if _, err := os.Lstat(r.Definition.Path); !os.IsNotExist(err) || !final.RequiresSystemRemoval {
				t.Fatal("registration not removed or receipt missing impact", err)
			}
		}
	}
	if system {
		check := func(expected string, stopped, disabled bool) runtimeStatus {
			t.Helper()
			current := cli("status")
			after, err := readRuntimeRecord(s, key)
			if err != nil || current.State != expected || current.ManualStop != stopped || current.SupervisionBackend != "systemd" ||
				current.SystemSupervisionDisabled != disabled || after.ID != r.ID || r.Definition == nil ||
				!disabled && (current.ServiceLevel != "boot" || current.PolicySource != "administrator" || after.Definition == nil || *after.Definition != *r.Definition) ||
				disabled && (current.ServiceLevel != "manual" || current.PolicySource != "disabled" || current.SupervisionMode != "detached" || after.DisabledSystem == nil || *after.DisabledSystem != *r.Definition) {
				t.Fatal(expected, "status", current.State, current.PolicySource, current.ServiceLevel, current.SupervisionBackend, current.ManualStop, current.SystemSupervisionDisabled, err)
			}
			return current
		}
		if systemState == "disabled" {
			_ = nextConnection()
			cli("disable-supervision")
			uninstall(check("running", false, true))
			return
		}
		orig := check("running", false, false)
		denied := exec.CommandContext(t.Context(), "/usr/bin/setpriv", "--no-new-privs", "--", bin, "daemon", "restart", "--origin", pair.APIURL, "--json")
		if raw, err := denied.CombinedOutput(); err == nil || !bytes.Contains(raw, []byte("runtime_service_administrator_required")) {
			t.Fatalf("unexpected privilege preflight: %v %s", err, raw)
		}
		if current := check("running", false, false); orig.Generation != current.Generation || orig.Epoch != current.Epoch {
			t.Fatal("denied restart changed service")
		}
		_ = nextConnection()
		if err := systemUnitCommand(t.Context(), runSystemInstallCommand, *r.Definition, "stop", false); err != nil {
			t.Fatal(err)
		}
		check("stopped", false, false)
		cli("start")
		for _, action := range []string{"restart", "disable-supervision", "enable-supervision", "stop"} {
			before := check("running", false, action == "enable-supervision")
			f := lifecycleFrame{V: 1, Action: action, ID: newRuntimeUUID(), Installation: id, Runtime: r.ID, Epoch: before.Epoch, Generation: &before.Generation, Expires: time.Now().Unix() + 29}
			result := exchange(nextConnection(), before, "send", f)
			var res lifecycleResult
			if json.Unmarshal(result, &res) != nil || res.State != "completed" || res.ID != f.ID || res.Status == nil || res.Status.Generation <= before.Generation {
				t.Fatal(action, "receipt", string(result))
			}
			t.Log(action, "completed")
			if action == "stop" {
				break
			}
			after := check("running", false, action == "disable-supervision")
			if after.Epoch == before.Epoch || after.Epoch != res.Status.Epoch {
				t.Fatal("stale service receipt")
			}
		}
		check("stopped", true, false)
		cli("disable-supervision")
		check("stopped", true, true)
		cli("enable-supervision")
		cli("ensure")
		stopped := check("stopped", true, false)
		request := runtimeRequest{V: 1, APIURL: r.APIURL, InstallationID: r.Installation, RuntimeID: r.ID, OperationID: newRuntimeUUID(), Generation: &stopped.Generation}
		start := func(reject bool) {
			t.Helper()
			cmd := exec.CommandContext(t.Context(), bin, "daemon", "start", "--stdin-frame", "--json")
			cmd.Stdin = strings.NewReader(string(interactionFrameBytes(request)))
			raw, err := cmd.CombinedOutput()
			if (err != nil) != reject || reject && !strings.Contains(string(raw), "runtime_generation_changed") {
				t.Fatalf("framed start: %s %v", raw, err)
			}
		}
		start(false)
		restarted := check("running", false, false)
		start(false)
		request.OperationID = newRuntimeUUID()
		start(true)
		if current := check("running", false, false); current.Generation <= stopped.Generation || current.Generation != restarted.Generation || restarted.Epoch != current.Epoch || current.Epoch == stopped.Epoch {
			t.Fatal("start, replay or stale operation changed identity")
		}
		uninstall(restarted)
		return
	}
	// An independently submitted job waits for this fixture to release it,
	// across managed service exits. No Runtime operation submits it.
	job := quickTestStart(pair, 91, `while [ ! -f "$HOME/release-job" ]; do sleep .1; done; printf survived`)
	job.TimeoutSeconds, job.NotificationAuthority, job.PairID, job.EventID = 60, nil, "", ""
	job.RequestDigest = job.digest()
	submit := exec.CommandContext(t.Context(), bin, "job", "submit", "--stdin-frame")
	input, err := submit.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := submit.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = submit.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(output)
	prepared, err := reader.ReadBytes('\n')
	var challenge struct {
		Challenge string `json:"challenge"`
		Expires   int64  `json:"submit_until"`
	}
	if err != nil || json.Unmarshal(prepared, &challenge) != nil || challenge.Challenge == "" {
		t.Fatal("local job preparation", err)
	}
	job.Challenge, job.SubmitUntil = challenge.Challenge, challenge.Expires
	_, err = input.Write(interactionFrameBytes(job))
	input.Close()
	acceptedJob, readErr := reader.ReadBytes('\n')
	var ack quickJobReply
	if err != nil || readErr != nil || json.Unmarshal(acceptedJob, &ack) != nil || ack.JobID != job.JobID || ack.State != "accepted" || submit.Wait() != nil {
		t.Fatal("local job handoff", err, readErr, string(acceptedJob))
	}
	actions := []string{"restart"}
	if initial.SupervisionMode == "user_session" {
		actions = append(actions, "disable-supervision")
	}
	for _, action := range append(actions, "stop") {
		status := cli("status")
		conn := nextConnection()
		// A new connector must publish without an inspect request. In particular
		// the replacement daemon must identify its own run after a restart.
		select {
		case snapshot := <-snapshots:
			reply, _ := businessResultFixture(t, pair, &snapshot)
			var host lifecycleHost
			if !reply.OK || snapshot.PairID != pair.PairID || snapshot.RunEpoch != status.Epoch ||
				snapshot.StopGeneration != status.Generation || snapshot.Deadline-snapshot.IssuedAt != 300 ||
				json.Unmarshal(reply.Result, &host) != nil || host.Status.Epoch != snapshot.RunEpoch ||
				status.HostOS != hostOS() || host.Status.HostOS != status.HostOS ||
				host.Status.ID != r.ID || host.Status.RunningVersion != status.RunningVersion ||
				host.Status.InstalledVersion != status.InstalledVersion || host.Generation != ".mobterm-cli-install.fixture1" ||
				!sameInstalledPath(host.Executable, bin) || host.Status.ServiceLevel == "" {
				t.Fatal("incorrect lifecycle snapshot", action)
			}
		case <-time.After(12 * time.Second):
			t.Fatal("missing proactive lifecycle snapshot", action)
		}
		now := time.Now().Unix()
		f := lifecycleFrame{V: 1, Action: action, ID: newRuntimeUUID(), Installation: id, Runtime: r.ID, Epoch: status.Epoch, Generation: &status.Generation, Expires: now + 29}
		result := exchange(conn, status, "send", f)
		var res lifecycleResult
		if json.Unmarshal(result, &res) != nil || res.State != "completed" || res.ID != f.ID || res.Status == nil {
			after, _ := readRuntimeRecord(s, key)
			t.Log("prior generation", status.Generation, "observed", after.Generation, "pending retirement", after.RetiredService != "")
			if after.RetiredService != "" {
				v, e := inspectRuntimeService(t.Context(), s, key, after.RetiredService)
				t.Log("local inspection", v, e)
			}
			t.Fatal(action, "receipt", string(result))
		}
		op := newManagementClaim[lifecycleWork](s, API{}, pair, lifecycleJournalKind, f.ID, f.Expires, f)
		if action == "disable-supervision" && platformOS == "linux" {
			// The receipt is uploaded before the worker exits. Verify the new
			// process only after systemd has completed the worker unit's stop.
			unit := "com.mobterm.maintenance." + op.id[:32] + ".service"
			wait, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			for {
				raw, err := runtimeManagerCommand(wait, "/usr/bin/systemctl", "--user", "show", unit, "--property=LoadState,ActiveState,MainPID").Output()
				fields := strings.Split(strings.TrimSpace(string(raw)), "\n")
				if slices.Contains(fields, "LoadState=not-found") || err == nil && slices.Contains(fields, "ActiveState=inactive") && slices.Contains(fields, "MainPID=0") {
					break
				}
				if !sleepRuntime(wait, 50*time.Millisecond) {
					cancel()
					t.Fatalf("maintenance unit did not exit: %s (%v)", strings.TrimSpace(string(raw)), err)
				}
			}
			cancel()
		}
		current := cli("status")
		if current.Generation != res.Status.Generation {
			t.Fatal(action, "generation changed")
		}
		if action == "restart" && (current.State != "running" || current.Epoch == initial.Epoch) {
			t.Fatal("original service remained")
		}
		if action == "disable-supervision" && (current.State != "running" || current.Epoch == status.Epoch || current.ManualStop || current.SupervisionMode != "detached" || current.PolicySource != "disabled") {
			t.Fatal("disabling recovery did not preserve a running detached daemon")
		}
		if action == "stop" && (!current.ManualStop || current.State != "stopped" || cli("ensure").State != "stopped") {
			t.Fatal("explicit stop not preserved")
		}
		// Verify the exact lost response on a trusted local CLI even when
		// the original daemon and its WSS route have stopped.
		query := func() lifecycleResult {
			t.Helper()
			cmd := exec.CommandContext(t.Context(), bin, "daemon", "maintenance-status", "--stdin-frame", "--json")
			cmd.Stdin = strings.NewReader(string(interactionFrameBytes(map[string]any{"v": 1, "pair_id": pair.PairID, "frame": f})))
			raw, err := cmd.CombinedOutput()
			var result lifecycleResult
			if err != nil || json.Unmarshal(raw, &result) != nil {
				t.Fatalf("recheck %v %s", err, raw)
			}
			return result
		}
		if result := query(); result.State != "completed" || result.ID != f.ID || result.Status.Generation != current.Generation {
			t.Fatal("local recovery", result.State)
		}
		// Simulate losing the worker immediately after the native operation
		// was persisted. The same lookup can prove its outcome without a write.
		j, _ := loadManagementOperations[lifecycleWork](s, key, lifecycleJournalKind, time.Now().Unix())
		claimed := j.Entries[op.id]
		claimed.Receipt.Result = lifecycleResult{V: 1, ID: f.ID, State: "executing"}
		j.Entries[op.id] = claimed
		if err := j.save(s, key, lifecycleJournalKind); err != nil {
			t.Fatal(err)
		}
		if result := query(); result.State != "completed" || result.Status.Generation != current.Generation {
			t.Fatal("post-crash proof", result.State)
		}
		// Restore the original terminal record for the unrelated uninstall.
		claimed.Receipt.Result = res
		j.Entries[op.id] = claimed
		if err := j.save(s, key, lifecycleJournalKind); err != nil {
			t.Fatal(err)
		}
		t.Log(action, "verified", initial.ServiceLevel)
	}

	liveJob, err := getQuickJob(s, job.quickResultIdentity)
	if err != nil || !quickRunning(liveJob.State) || !sameQuickProcess(liveJob.Worker, liveJob.WorkerBirth) {
		t.Fatal("original job lost across stop", err)
	}
	if err = os.WriteFile(filepath.Join(os.Getenv("HOME"), "release-job"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if waitQuickJob(t, s, job).State != "succeeded" {
		t.Fatal("independent job did not finish")
	}
	outputReceipt, err := readQuickResult(t.Context(), s, bytes.NewReader(interactionFrameBytes(job.quickResultIdentity)), time.Now)
	if err != nil || string(openQuickTestResult(t, job, outputReceipt).Output) != "survived" {
		t.Fatal("missing original job output", err)
	}
	t.Log("same locally admitted job continued across managed service exits and returned its encrypted output")
	uninstall(cli("start"))
}

func TestManagedUninstallScopeRejectsOtherOriginsAndInstallations(t *testing.T) {
	s := Store{t.TempDir()}
	g := runtimeBusinessGate{Pair: Pair{SetupPacket: SetupPacket{InstallationID: "one", PairID: "mine", APIURL: "https://local.invalid"}}, Envelope: runtimeBusinessEnvelope{RuntimeID: "runtime"}}
	p := uninstallInventory{uninstallPlan: uninstallPlan{Configs: []string{s.Dir}, Installations: []string{"one"}, Pairs: []string{"mine", "other"}, Origins: []string{g.Pair.APIURL}}, runtimes: []uninstallRuntime{{record: runtimeRecord{ID: "runtime"}}}}
	if !ownsUninstallScope(s, &g, p) {
		t.Fatal("same-origin installation-level grant rejected")
	}
	p.Origins = append(p.Origins, "https://other.invalid")
	if ownsUninstallScope(s, &g, p) {
		t.Fatal("accepted another origin")
	}
	p.Origins = p.Origins[:1]
	p.Installations = []string{"other"}
	if ownsUninstallScope(s, &g, p) {
		t.Fatal("accepted another installation")
	}
}
