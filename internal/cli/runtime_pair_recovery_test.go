package cli

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

// An unanswered pending check must not delay daemon startup, IPC or
// retirement. There is no relay or new setup command to rescue either Pair.
func TestRuntimePairRecoveryWithoutRelay(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("runtime requires an unprivileged account")
	}
	t.Setenv("HOME", t.TempDir())
	s := testStore(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	want := testPair(id, "")
	retired := testPair(id, "")
	retired.PairID, retired.SendToken = randomID(), randomID()
	seen, resume := make(chan struct{}, 1), make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == "GET" && req.URL.Path == "/v1/pairs/"+retired.PairID && req.Header.Get("Authorization") == "Bearer "+retired.SendToken {
			printJSON(w, recoveryState(retired, "revoked"))
			return
		}
		if req.Method != "GET" || req.URL.Path != "/v1/pairs/"+want.PairID || req.Header.Get("Authorization") != "Bearer "+want.SendToken {
			t.Error("unexpected request")
			w.WriteHeader(400)
			return
		}
		select {
		case seen <- struct{}{}:
		case <-req.Context().Done():
			return
		}
		select {
		case <-resume:
			printJSON(w, map[string]string{"pair_id": want.PairID, "installation_id": id, "status": "active"})
		case <-req.Context().Done():
		}
	}))
	defer server.Close()
	cert := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", cert)
	t.Setenv("GODEBUG", "x509sslcertoverrideplatform=1")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	p := testPair(id, server.URL+"/")
	old := retired
	old.APIURL = server.URL
	if err = s.savePair(ctx, old); err != nil {
		t.Fatal(err)
	}
	p.Status, p.PendingSince = "pending", time.Now().Add(-20*time.Minute).Unix()
	if err = s.savePair(ctx, p); err != nil {
		t.Fatal(err)
	}
	q := runtimeRequest{V: 1, APIURL: server.URL, InstallationID: id}
	if _, err = manageRuntime(ctx, s, "start", q, true); err != nil {
		t.Fatal(err)
	}
	defer func() {
		stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := manageRuntime(stop, s, "stop", q, true); err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-seen:
	case <-ctx.Done():
		t.Fatal("no pending Pair query on startup")
	}
	raw, err := runtimeCommand(ctx, s, []string{"status", "--origin", server.URL, "--json"}, nil)
	status, ok := raw.(runtimeStatus)
	if err != nil || !ok || status.State != "running" || status.RelayConnected || status.Health != "ready" {
		t.Fatal("Pair lookup blocked the daemon", err)
	}
	var fields map[string]any
	doc, err := json.Marshal(status)
	if err != nil || json.Unmarshal(doc, &fields) != nil || fields["pair_retirement"] != true || slices.Contains(status.RuntimeCapabilities, runtimeIPCPairRetirement) {
		t.Fatal("authenticated daemon must advertise autonomous cleanup separately from grants")
	}
	for recoveryPair(t, s, old) != (Pair{}) {
		if !sleepRuntime(ctx, 20*time.Millisecond) {
			t.Fatal("unanswered pending lookup blocked active retirement")
		}
	}
	close(resume)
	for {
		pairs, err := s.pairs()
		if err == nil && pairs[p.PairID] == testPair(id, p.APIURL) {
			return
		}
		if !sleepRuntime(ctx, 20*time.Millisecond) {
			t.Fatal("pending Pair not recovered")
		}
	}
}

func TestRuntimePairRecoverySchedule(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://pairs.invalid")
	r, err := readRuntimeRecord(s, digest(q.APIURL))
	if err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		wake := make(chan struct{}, 1)
		attempts := make(chan context.Context, 4)
		calls := 0
		go runRuntimePairRecovery(ctx, s, r, wake, func(pass context.Context, store Store, api API, origin string) time.Duration {
			if store != s || origin != q.APIURL || api.Client == nil || !pairRecoveryCurrent(pass) {
				t.Error("incorrect recovery scope")
			}
			attempts <- pass
			calls++
			if calls != 2 {
				<-pass.Done()
			}
			return runtimePairInterval
		})
		synctest.Wait()
		if len(attempts) != 1 {
			t.Fatal("startup waited for a relay grant")
		}
		first := <-attempts
		wake <- struct{}{}
		time.Sleep(runtimePairBudget + runtimePairCooldown - time.Second)
		synctest.Wait()
		if len(attempts) != 0 || first.Err() != context.DeadlineExceeded {
			t.Fatal("overlapping or unbounded recovery")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if len(attempts) != 1 {
			t.Fatal("lost reconnect during an offline attempt")
		}
		<-attempts
		time.Sleep(runtimePairInterval)
		synctest.Wait()
		if len(attempts) != 1 {
			t.Fatal("missing periodic recovery without a relay")
		}
		cancel()
		synctest.Wait()
		if (<-attempts).Err() != context.Canceled {
			t.Fatal("worker outlived the daemon")
		}
	})
}

func TestRuntimePairRecoveryFences(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://pairs.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := s.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx := context.WithValue(t.Context(), pairRecoveryKey{}, &agentRecovery{store: s, runtime: r})
	if !pairRecoveryCurrent(ctx) {
		t.Fatal("valid recovery blocked under the Store lock")
	}
	for _, change := range []func(*runtimeRecord){
		func(r *runtimeRecord) { r.ManualStop = true },
		func(r *runtimeRecord) { r.Epoch = newRuntimeUUID() },
		func(r *runtimeRecord) { r.ID = newRuntimeUUID() },
	} {
		current := r
		change(&current)
		if err := saveRuntimeRecord(s, key, current); err != nil {
			t.Fatal(err)
		}
		if pairRecoveryCurrent(ctx) {
			t.Fatal("a stale daemon could commit a pending Pair")
		}
	}
	if err := saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir, uninstallFence), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if pairRecoveryCurrent(ctx) {
		t.Fatal("ignored uninstall fence")
	}
}

func TestRuntimePairRecoveryRelayWake(t *testing.T) {
	wake := make(chan struct{}, 1)
	retire := make(chan struct{}, 1)
	health := &runtimeRelayHealth{pairWake: wake, retireWake: retire}
	for _, accepted := range []bool{false, true, true} {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if accepted {
				echoRelayProtocols(t, w, req)
			}
			ws, err := websocket.Accept(w, req, nil)
			if err != nil {
				t.Error(err)
				return
			}
			ws.CloseNow()
		}))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		r := runtimeRecord{APIURL: server.URL, ID: newRuntimeUUID(), Connector: randomID()}
		runtimePresenceConnectionWithAPI(ctx, Store{}, "", r, server.Client(), nil, health, API{server.Client()})
		cancel()
		server.Close()
		if (len(wake) == 1) != accepted || (len(retire) == 1) != accepted {
			t.Fatal("wake requires a negotiated relay and must coalesce")
		}
	}
}
