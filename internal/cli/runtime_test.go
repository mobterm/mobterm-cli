package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func runtimeFixture(t *testing.T, origin string) (Store, runtimeRequest, runtimeStatus) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("runtime requires an unprivileged account")
	}
	s := testStore(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	q := runtimeRequest{V: 1, APIURL: origin, InstallationID: id}
	v, err := manageRuntime(t.Context(), s, "status", q, false)
	if err != nil {
		t.Fatal(err)
	}
	q.RuntimeID = v.ID
	return s, q, v
}
func TestRuntimePeerDisconnectBeforeIdentification(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://fixture.invalid")
	r, err := readRuntimeRecord(s, digest(q.APIURL))
	if err != nil {
		t.Fatal(err)
	}
	path := runtimeSocket(r)
	if err := ensureDir(filepath.Dir(path), true); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(filepath.Dir(path))
	for _, tc := range []struct {
		name          string
		first, second error
		uid, attempts int
		verified      bool
	}{
		{"closed", syscall.ENOTCONN, nil, os.Geteuid(), 2, true},
		{"still-closed", syscall.ENOTCONN, syscall.ENOTCONN, os.Geteuid(), 2, false},
		{"replacement-owner", syscall.ENOTCONN, nil, os.Geteuid() + 1, 2, false},
		{"foreign-owner", nil, nil, os.Geteuid() + 1, 1, false},
		{"unavailable", syscall.EACCES, nil, os.Geteuid(), 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			attempts := 0
			var previous *net.UnixConn
			c, pid, err := dialRuntimePeer(path, func(conn *net.UnixConn) (int, int, error) {
				attempts++
				if attempts == 1 {
					previous = conn
					return os.Getpid(), tc.uid, tc.first
				}
				if conn == previous || previous.SetDeadline(time.Now()) == nil {
					t.Fatal("first peer was not discarded")
				}
				return os.Getpid(), tc.uid, tc.second
			})
			if c != nil {
				c.Close()
			}
			if attempts != tc.attempts || (err == nil) != tc.verified || (c != nil) != tc.verified ||
				tc.verified && pid != os.Getpid() || !tc.verified && err.Error() != "runtime_peer_unverified" {
				t.Fatalf("attempts=%d pid=%d err=%v", attempts, pid, err)
			}
		})
	}
}

func TestRuntimeRejectsPeerMissingBusiness(t *testing.T) {
	s, q, initial := runtimeFixture(t, "https://fixture.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(runtimeSocket(r))
	if err := ensureDir(dir, true); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(dir) })
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: runtimeSocket(r), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	// The version string alone does not identify a valid status response.
	birth, err := processIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	live := runtimeLive{ID: r.ID, Epoch: r.Epoch, PID: os.Getpid(), Birth: birth, Version: version}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := listener.AcceptUnix()
			if err != nil {
				return
			}
			var greeting [1]byte
			_, _ = io.ReadFull(c, greeting[:])
			_ = json.NewEncoder(c).Encode(live)
			c.Close()
		}
	}()
	defer func() { listener.Close(); <-done }()
	release, err := lockFile(t.Context(), runtimeLockPath(s, key))
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	got, err := manageRuntime(t.Context(), s, "status", q, false)
	if err != nil || got.Health != "unresponsive" || got.RunningVersion != "" || len(got.RuntimeCapabilities) != 0 || got.ConfirmEnrollment {
		t.Fatal("invalid peer accepted", got, err)
	}
	q.PairID, q.OperationID, q.GrantGeneration, q.Generation = randomID(), randomID(), 1, &initial.Generation
	q.Capabilities = []string{runtimeBodyCapability, runtimeStatusCapability}
	if _, err := manageRuntime(t.Context(), s, "enroll", q, false); err == nil || err.Error() != "runtime_peer_unverified" {
		t.Fatal("invalid peer accepted new capability", err)
	}
	if got, err := readRuntimeRecord(s, key); err != nil || got.Generation != r.Generation || len(got.Grants) != 0 {
		t.Fatal("refused grant changed state", err)
	}
}

func TestRuntimeIPCSlowFirstStatus(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://fixture.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(runtimeSocket(r))
	if err := ensureDir(dir, true); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dir)
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: runtimeSocket(r), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	birth, err := processIdentity(os.Getpid())
	if err != nil {
		l.Close()
		t.Fatal(err)
	}
	done := make(chan struct{})
	defer func() { l.Close(); <-done }()
	go func() {
		defer close(done)
		for attempt := range 2 {
			c, err := l.AcceptUnix()
			if err != nil {
				return
			}
			c.SetDeadline(time.Now().Add(3 * time.Second))
			var hello [1]byte
			if _, err := io.ReadFull(c, hello[:]); err != nil || hello[0] != 1 {
				c.Close()
				return
			}
			if attempt == 0 {
				_, _ = io.Copy(io.Discard, c) // Wait for the client's deadline.
			} else {
				_ = json.NewEncoder(c).Encode(runtimeLive{ID: r.ID, Epoch: r.Epoch, PID: os.Getpid(), Birth: birth, Version: version, Business: installedRuntimeBusiness()})
			}
			c.Close()
		}
	}()
	if live, err := runtimeIPC(r); err != nil || live == nil || live.Epoch != r.Epoch {
		t.Fatalf("status retry: %+v, %v", live, err)
	}
}

func TestRuntimeLifecycleProcesses(t *testing.T) {
	s, q, v := runtimeFixture(t, "https://fixture.invalid")
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := manageRuntime(ctx, s, "stop", q, true); err != nil {
			t.Error(err)
		}
	})
	var wg sync.WaitGroup
	epochs := make(chan string, 2)
	for range 2 {
		wg.Go(func() {
			snapshot, err := manageRuntime(t.Context(), s, "ensure", q, true)
			if err != nil {
				t.Error(err)
				return
			}
			epochs <- snapshot.Epoch
		})
	}
	wg.Wait()
	close(epochs)
	var epoch string
	for x := range epochs {
		if x == "" || epoch != "" && epoch != x {
			t.Fatal("parallel ensure replaced the running process")
		}
		epoch = x
	}
	now, err := manageRuntime(t.Context(), s, "status", q, false)
	if err != nil || now.State != "running" {
		t.Fatal(now, err)
	}
	if !slices.Equal(now.RuntimeCapabilities, runtimeBusinessCapabilities) || !now.ConfirmEnrollment {
		t.Fatal("running capabilities missing", now)
	}
	record, err := readRuntimeRecord(s, digest(q.APIURL))
	if err != nil {
		t.Fatal(err)
	}
	peer, _, err := dialRuntimePeer(runtimeSocket(record), codexSocketPeer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := peer.Write([]byte{0}); err != nil {
		peer.Close()
		t.Fatal(err)
	}
	raw, err := io.ReadAll(peer)
	peer.Close()
	if err != nil || len(raw) != 0 {
		t.Fatal("unknown greeting received a response", err)
	}
	stale := q
	stale.Generation = &v.Generation
	stale.OperationID = randomID()
	if _, err := manageRuntime(t.Context(), s, "restart", stale, false); err == nil {
		t.Fatal("stale restart accepted")
	}
	stop := q
	stop.Generation = &now.Generation
	stop.OperationID = randomID()
	stopped, err := manageRuntime(t.Context(), s, "stop", stop, false)
	if err != nil || !stopped.ManualStop || stopped.State != "stopped" {
		t.Fatal(stopped, err)
	}
	again, err := manageRuntime(t.Context(), s, "stop", stop, false)
	if err != nil || again.Generation != stopped.Generation {
		t.Fatal(again, err)
	}
	suppressed, err := manageRuntime(t.Context(), s, "ensure", q, true)
	if err != nil || !suppressed.ManualStop || suppressed.State != "stopped" {
		t.Fatal(suppressed, err)
	}
	restarted, err := manageRuntime(t.Context(), s, "start", q, true)
	if err != nil || restarted.ManualStop || restarted.Epoch == epoch {
		t.Fatal(restarted, err)
	}
	for _, result := range []runtimeStatus{stopped, again, suppressed, restarted} {
		if result.ServiceLevel != "manual" || result.SupervisionBackend == "" || result.SupervisionBackend != now.SupervisionBackend {
			t.Fatalf("inconsistent service receipt for %s: %+v", result.State, result)
		}
	}
	if staleResult, err := manageRuntime(t.Context(), s, "stop", stop, false); err == nil {
		t.Fatal(staleResult)
	}
}

func TestRuntimeStopReplayRequiresExitEvidence(t *testing.T) {
	s, q, initial := runtimeFixture(t, "https://fixture.invalid")
	q.OperationID, q.Generation = randomID(), &initial.Generation
	// A durable stop intent alone cannot confirm exit while the lifetime lock
	// is held and the local process cannot be authenticated.
	release, err := lockFile(t.Context(), runtimeLockPath(s, digest(q.APIURL)))
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer release()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if _, err := manageRuntime(ctx, s, "stop", q, false); err == nil || err.Error() != "runtime_stop_unconfirmed" {
			t.Fatal("stop must wait for the lifetime lock", err)
		}
		replayed, err := manageRuntime(t.Context(), s, "stop", q, false)
		if err != nil || !replayed.ManualStop || replayed.Generation != initial.Generation+1 ||
			replayed.State != "starting" || replayed.Health != "unresponsive" || replayed.Reason != "runtime_ipc_unconfirmed" {
			t.Fatal(replayed, err)
		}
	}()
	stopped, err := manageRuntime(t.Context(), s, "stop", q, false)
	if err != nil || !stopped.ManualStop || stopped.State != "stopped" || stopped.Generation != initial.Generation+1 {
		t.Fatal(stopped, err)
	}
}

func TestRuntimeRelayStatusAcrossEnrollment(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	var registered atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !registered.Load() || strings.HasPrefix(req.URL.Path, "/v1/pairs/") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		echoRelayProtocols(t, w, req)
		conn, err := websocket.Accept(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		<-conn.CloseRead(req.Context()).Done()
	}))
	defer server.Close()
	s, q, _ := runtimeFixture(t, server.URL)
	cert := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", cert)
	t.Setenv("GODEBUG", "x509sslcertoverrideplatform=1")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	p := testPair(q.InstallationID, server.URL)
	if err := s.savePair(ctx, p); err != nil {
		t.Fatal(err)
	}
	started, err := manageRuntime(ctx, s, "start", q, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := manageRuntime(stop, s, "stop", q, true); err != nil {
			t.Error(err)
		}
	}()
	check := func(op string, request runtimeRequest, reason string) runtimeStatus {
		t.Helper()
		v, err := manageRuntime(ctx, s, op, request, false)
		if err != nil || v.State != "running" || v.Epoch != started.Epoch || v.RelayReason != reason || v.RelayConnected != (reason == "connected") {
			t.Fatalf("%s: state=%s relay=%s connected=%t, want running with %s, err=%v", op, v.State, v.RelayReason, v.RelayConnected, reason, err)
		}
		return v
	}
	await := func(reason string) {
		t.Helper()
		for {
			v, err := manageRuntime(ctx, s, "status", q, false)
			if err != nil || v.RelayConnected != (v.RelayReason == "connected") {
				t.Fatal("inconsistent relay status", err)
			}
			if v.RelayReason == reason {
				return
			}
			if !sleepRuntime(ctx, 25*time.Millisecond) {
				t.Fatalf("relay stayed %s, want %s", v.RelayReason, reason)
			}
		}
	}
	check("status", q, "offline")
	grant := q
	grant.Generation, grant.PairID, grant.OperationID, grant.GrantGeneration = &started.Generation, p.PairID, newRuntimeUUID(), 1
	enrolled := check("enroll", grant, "reconnecting")
	await("authorization_required")
	registered.Store(true)
	check("confirm-enrollment", grant, "reconnecting")
	await("connected")
	check("confirm-enrollment", grant, "connected")
	// Adding and retiring another Pair must leave the shared socket alone.
	peer := p
	peer.PairID = newRuntimeUUID()
	if err := s.savePair(ctx, peer); err != nil {
		t.Fatal(err)
	}
	other := grant
	other.Generation, other.PairID, other.OperationID = &enrolled.Generation, peer.PairID, newRuntimeUUID()
	shared := check("enroll", other, "connected")
	check("confirm-enrollment", other, "connected")
	other.Generation, other.OperationID, other.GrantGeneration = &shared.Generation, newRuntimeUUID(), 2
	remaining := check("revoke", other, "connected")
	grant.Generation, grant.OperationID, grant.GrantGeneration = &remaining.Generation, newRuntimeUUID(), 2
	check("revoke", grant, "offline")
	check("status", q, "offline")
}

func TestRuntimePresenceConnectionAndGrant(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runtime requires an unprivileged account")
	}
	in := make(chan runtimePresenceChallenge, 1)
	out := make(chan runtimePresenceReceipt, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var wantToken string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+wantToken || r.URL.RawQuery != "" {
			http.Error(w, "unauthorized", 401)
			return
		}
		echoRelayProtocols(t, w, r)
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		q := <-in
		missing := q
		missing.PairID = "revoked_pair_fixture_0000001"
		invalid, _ := json.Marshal(missing)
		if err = c.Write(ctx, websocket.MessageText, invalid); err != nil {
			t.Error(err)
			return
		}
		raw, _ := json.Marshal(q)
		if err = c.Write(ctx, websocket.MessageText, raw); err != nil {
			t.Error(err)
			return
		}
		_, raw, err = c.Read(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		var rec runtimePresenceReceipt
		if err = json.Unmarshal(raw, &rec); err != nil {
			t.Error(err)
			return
		}
		out <- rec
	}))
	defer server.Close()
	s, q, initial := runtimeFixture(t, server.URL)
	p := testPair(q.InstallationID, server.URL)
	if err := s.savePair(ctx, p); err != nil {
		t.Fatal(err)
	}
	q.Generation = &initial.Generation
	q.PairID = p.PairID
	q.OperationID = newRuntimeUUID()
	q.GrantGeneration = 1
	enrolled, err := manageRuntime(ctx, s, "enroll", q, false)
	if err != nil || enrolled.EnrollmentID != q.OperationID || enrolled.ConnectorHash == "" {
		t.Fatal(enrolled, err)
	}
	r, err := readRuntimeRecord(s, digest(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	wantToken = r.Connector
	r.Grants["revoked_pair_fixture_0000001"] = runtimeGrant{Generation: 2}
	r.Epoch = newRuntimeUUID()
	if err = saveRuntimeRecord(s, digest(server.URL), r); err != nil {
		t.Fatal(err)
	}
	n := time.Now().Unix()
	ch := runtimePresenceChallenge{Type: "presence", InstallationID: q.InstallationID, PairID: p.PairID, RuntimeID: r.ID, Nonce: newRuntimeUUID(), IssuedAt: n, Deadline: n + 30, GrantGeneration: 1, CredentialGeneration: 1}
	k, _ := decode64(p.EncryptionKey, 32)
	ch.Proof, err = presenceProof(k, server.URL, ch, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	in <- ch
	seen := map[string]int64{}
	runtimePresenceConnectionWithAPI(ctx, s, digest(server.URL), r, server.Client(), seen, &runtimeRelayHealth{}, API{Client: server.Client()})
	select {
	case rec := <-out:
		if rec.RunEpoch != r.Epoch || rec.Type != "presence_receipt" {
			t.Fatal(rec)
		}
	case <-ctx.Done():
		t.Fatal("missing receipt")
	}
	if _, err = answerRuntimePresence(ctx, s, digest(server.URL), r, ch, seen); err == nil {
		t.Fatal("replayed presence accepted")
	}
	q.Generation = &enrolled.Generation
	replayed, err := manageRuntime(ctx, s, "enroll", q, false)
	if err != nil || replayed.ConnectorHash != enrolled.ConnectorHash || replayed.Generation != enrolled.Generation {
		t.Fatal(replayed, err)
	}
	confirmation := q
	mismatched := q
	mismatched.Capabilities = []string{runtimeStatusCapability}
	if _, err := manageRuntime(ctx, s, "confirm-enrollment", mismatched, false); err == nil {
		t.Fatal("confirmation accepted a different capability set")
	}
	confirmed, err := manageRuntime(ctx, s, "confirm-enrollment", confirmation, false)
	if err != nil || confirmed.ConnectorHash != enrolled.ConnectorHash || confirmed.Generation != enrolled.Generation ||
		confirmed.State != "stopped" || confirmed.EnrollmentID != confirmation.OperationID {
		t.Fatal(confirmed, err)
	}
	recorded, err := readRuntimeRecord(s, digest(server.URL))
	if err != nil || recorded.RelayConfirmation == "" {
		t.Fatal("first confirmation did not wake connector", err)
	}
	if _, err = manageRuntime(ctx, s, "confirm-enrollment", confirmation, false); err != nil {
		t.Fatal(err)
	}
	repeated, err := readRuntimeRecord(s, digest(server.URL))
	if err != nil || repeated.RelayConfirmation != recorded.RelayConfirmation {
		t.Fatal("duplicate confirmation reset connector", err)
	}
	q.OperationID = newRuntimeUUID()
	q.GrantGeneration = 2
	revoked, err := manageRuntime(ctx, s, "revoke", q, false)
	if err != nil || revoked.EnrollmentID != q.OperationID || revoked.ConnectorHash != enrolled.ConnectorHash {
		t.Fatal(revoked, err)
	}
	if _, err = manageRuntime(ctx, s, "confirm-enrollment", confirmation, false); err == nil {
		t.Fatal("confirmed a revoked enrollment")
	}
	if _, err = answerRuntimePresence(ctx, s, digest(server.URL), r, ch, map[string]int64{}); err == nil {
		t.Fatal("revoked challenge got a proof")
	}
}

func TestRuntimeFrameRequiresExpectedScopeAndGeneration(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://fixture.invalid")
	if _, err := runtimeCommand(t.Context(), s, []string{"start", "--stdin-frame", "--json"}, bytes.NewReader(framed(q))); err == nil {
		t.Fatal("unguarded start accepted")
	}
	if _, err := runtimeCommand(t.Context(), s, []string{"reply", "--stdin-frame", "--json"}, bytes.NewReader(framed(q))); err == nil {
		t.Fatal("unrecognized command accepted")
	}
	if err := os.Chmod(filepath.Dir(runtimeStateFile(s, digest(q.APIURL))), 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := manageRuntime(t.Context(), s, "status", q, false); err == nil {
		t.Fatal("shared state directory accepted")
	}
}

func TestRuntimeStopDrainsOnlyItsBinaryScopes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runtime requires an unprivileged account")
	}
	s, q, _ := runtimeFixture(t, "https://one.invalid")
	dest, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	v, err := manageRuntime(t.Context(), s, "start", q, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = manageRuntime(c, s, "stop", q, true)
	})
	// A different executable must not drain this scope. Inject a failing
	// write to the other path to also exercise the no-op recovery case.
	other := filepath.Join(t.TempDir(), "other")
	if err = os.Mkdir(other, 0700); err != nil {
		t.Fatal(err)
	}
	if err = replaceRuntimeBinary(t.Context(), s, other, []byte("other"), 0700, "dev", nil, installProvenance{}); err == nil {
		t.Fatal("replaced directory")
	}
	before, err := manageRuntime(t.Context(), s, "status", q, false)
	if err != nil || before.Epoch != v.Epoch || before.State != "running" {
		t.Fatal(before, err)
	}
	// An incompatible release image must be refused before the active image
	// changes on disk or the verified child is stopped.
	if err = replaceRuntimeBinary(t.Context(), s, dest, []byte("incompatible"), 0700, "v1.2.3", nil, installProvenance{}); err == nil {
		t.Fatal("invalid image accepted")
	}
	after, err := manageRuntime(t.Context(), s, "status", q, false)
	if err != nil || after.Epoch != v.Epoch || after.State != "running" {
		t.Fatal(after, err)
	}
}

func TestRuntimeUpgradeRestoresAllScopesBeforeWaitingForRelay(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var drained []runtimeUpdateScope
	for _, origin := range []string{"https://one.invalid", "https://two.invalid"} {
		s, q, _ := runtimeFixture(t, origin)
		key := digest(origin)
		r, err := readRuntimeRecord(s, key)
		if err != nil {
			t.Fatal(err)
		}
		r.Executable, r.Epoch = bin, newRuntimeUUID()
		r.Generation++
		if err := saveRuntimeRecord(s, key, r); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := manageRuntime(ctx, s, "stop", q, true); err != nil {
				t.Error(err)
			}
		})
		drained = append(drained, runtimeUpdateScope{store: s, key: key, record: r, version: version})
	}
	// Simulate a relay that was connected before the drain. Neither replacement
	// has a grant, so both serve real local IPC without contacting a network.
	drained[0].relayConnected = true
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var report runtimeUpdateReport
	err = restoreRuntimeScopes(ctx, drained, version, &report)
	if err == nil || err.Error() != "runtime_relay_unconfirmed" {
		t.Errorf("expected only a relay failure, got %v", err)
	}
	if len(report.Scopes) != len(drained) {
		t.Fatal("missing restored scopes", report)
	}
	for i, scope := range drained {
		live, err := observeRuntime(scope.store, scope.key, scope.record)
		if err != nil || live == nil || live.Version != version {
			t.Errorf("scope %d did not resume: %+v, %v", i, live, err)
		}
		want := runtimeVersionCheck{ID: scope.record.ID, IPC: true, RunningVersion: version, Relay: []string{"unconfirmed", "not_observed"}[i]}
		if got := report.Scopes[i]; got != want {
			t.Errorf("scope %d: got %+v, want %+v", i, got, want)
		}
	}
}

func TestRuntimeRotationRecoversConfirmedNewToken(t *testing.T) {
	var old, proposed string
	var posts int
	var loseReads bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == "POST" && strings.HasSuffix(req.URL.Path, "/rotate"):
			if req.Header.Get("Authorization") != "Bearer "+old {
				http.Error(w, "invalid", 401)
				return
			}
			var change struct {
				Expected int64  `json:"expected_generation"`
				Hash     string `json:"connector_hash"`
			}
			if err := json.NewDecoder(req.Body).Decode(&change); err != nil || change.Expected != 1 {
				t.Error(change, err)
			}
			proposed = change.Hash
			posts++
			// Commit the proposed digest and deliberately withhold the ACK.
			http.Error(w, "interrupted", 503)
		case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/credential"):
			if loseReads || digest(strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")) != proposed {
				http.Error(w, "unconfirmed", 401)
				return
			}
			id := strings.Split(req.URL.Path, "/")[4]
			printJSON(w, map[string]any{"runtime_id": id, "credential_generation": 2})
		default:
			t.Error("unexpected credential route")
		}
	}))
	defer server.Close()
	s, q, v := runtimeFixture(t, server.URL)
	p := testPair(q.InstallationID, server.URL)
	if err := s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	q.PairID, q.OperationID, q.Generation, q.GrantGeneration = p.PairID, newRuntimeUUID(), &v.Generation, 1
	if _, err := manageRuntime(t.Context(), s, "enroll", q, false); err != nil {
		t.Fatal(err)
	}
	if _, err := manageRuntime(t.Context(), s, "confirm-enrollment", q, false); err != nil {
		t.Fatal(err)
	}
	key := digest(server.URL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	old = r.Connector
	loseReads = true
	if err = rotateRuntimeConnector(t.Context(), s, key, &r, server.Client()); err == nil {
		t.Fatal("unconfirmed rotation adopted")
	}
	// Removing the last Pair must preserve the installation and its pending
	// rotation. Recovery authenticates only the proposed connector.
	if err = s.retirePair(t.Context(), p.PairID, "revoked", false); err != nil {
		t.Fatal(err)
	}
	disk, err := readRuntimeRecord(s, key)
	if err != nil || disk.CredentialGeneration != 1 || disk.Connector != old || disk.PendingRotation == nil {
		t.Fatal("pending rotation journal missing", err)
	}
	loseReads = false
	if err = rotateRuntimeConnector(t.Context(), s, key, &disk, server.Client()); err != nil {
		t.Fatal(err)
	}
	if posts != 1 || disk.PendingRotation != nil || disk.CredentialGeneration != 2 || disk.Connector == old || digest(disk.Connector) != proposed || disk.ID != v.ID {
		t.Fatal("lost acknowledgment rotated again or changed runtime identity")
	}
	if g := disk.Grants[p.PairID]; g.Generation != 2 || g.KeyDigest != "" || g.Confirmed {
		t.Fatal("credential recovery changed the retired Pair grant")
	}
}
