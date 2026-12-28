package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

func TestStoreLockPathRejectsExpiredBudget(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".lock")
	ctx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()
	release, err := lockFile(ctx, path)
	if release != nil {
		release()
		t.Fatal("acquired a lock with an exhausted budget")
	}
	if err == nil || err.Error() != "command_budget_exhausted" {
		t.Fatalf("expected budget exhaustion before opening lock: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired lock attempt created a file: %v", err)
	}
}

func TestStoreCancellationReleasesWaitersWhileExternalLockHeld(t *testing.T) {
	s := Store{t.TempDir()}
	if err := os.Chmod(s.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Acquire the same kernel lock independently of the in-process store queue.
	unlock, err := lockFile(context.Background(), filepath.Join(s.Dir, ".lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	countFD := func() int {
		entries, err := os.ReadDir("/dev/fd")
		if err != nil {
			t.Fatal(err)
		}
		return len(entries)
	}
	synctest.Test(t, func(t *testing.T) {
		baseFD, baseG := countFD(), runtime.NumGoroutine()
		for i := 0; i < 32; i++ {
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				release, err := s.lock(ctx)
				if release != nil {
					release()
				}
				done <- err
			}()
			// No other caller owns the in-process queue or directory gate.
			// The waiter can only park once waitFlock hits the held data lock.
			synctest.Wait()
			cancel()
			if err := <-done; err == nil || err.Error() != "configuration busy" {
				t.Fatalf("expected cancellation while waiting for external lock: %v", err)
			}
		}
		synctest.Wait()
		storeQueues.Lock()
		_, queued := storeQueues.paths[filepath.Join(s.Dir, ".lock")]
		storeQueues.Unlock()
		fd, g := countFD(), runtime.NumGoroutine()
		t.Logf("32 canceled calls before external unlock: fd %d -> %d, goroutines %d -> %d", baseFD, fd, baseG, g)
		if queued || fd > baseFD+2 || g > baseG+2 {
			t.Fatal("canceled calls retained waiters")
		}
	})
}

func TestRuntimeWorkerDeadlineTracksAdmittedRequest(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	p := testPair(id, "https://watchdog.invalid")
	if err = s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	fx := replyFixture{s: s, pairs: []Pair{p}, api: API{&http.Client{}}}
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	key, _ := decode64(p.EncryptionKey, 32)
	base := fx.api.Client.Transport
	for _, tc := range []struct {
		capability string
		frame      any
	}{
		{runtimeDoctorCapability, runtimeDoctorFrame{V: 1, Scope: "agents"}},
		{runtimeIntegrationCapability, runtimeIntegrationFrame{V: 1, Agent: "codex", Action: "install"}},
		{runtimeDeliveryCapability, runtimeDeliveryFrame{V: 1}},
	} {
		health := &runtimeRelayHealth{}
		var observed atomic.Pointer[time.Time]
		fx.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
			// Sample the actual WSS worker during its cloud grant check.
			observed.Store(health.deadlines[0].Load())
			return base.RoundTrip(req)
		})
		start := time.Now()
		e := runtimeBusinessEnvelope{Type: "business_request", V: 1, RuntimeID: r.ID, InstallationID: id,
			PairID: p.PairID, RequestID: newRuntimeUUID(), CredentialGeneration: r.CredentialGeneration,
			GrantGeneration: r.Grants[p.PairID].Generation, RunEpoch: r.Epoch, StopGeneration: r.Generation,
			Capability: tc.capability, Operation: "inspect", IssuedAt: start.Unix() - 5, Deadline: start.Unix() + 25}
		body, _ := json.Marshal(map[string]any{"capability": e.Capability, "operation": e.Operation, "frame": tc.frame})
		e, err = sealRuntimeBusiness(key, r.APIURL, e, body, nil)
		if err != nil {
			t.Fatal(err)
		}
		bad := e
		bad.StopGeneration++
		wire, _ := json.Marshal(bad)
		_, err = admitRuntimeBusiness(t.Context(), s, digest(r.APIURL), r, fx.api, wire, false, func(time.Time) {
			t.Fatal("unauthenticated header changed the worker deadline")
		})
		if err == nil {
			t.Fatal("modified header accepted")
		}
		bad, err = sealRuntimeBusiness(key, r.APIURL, bad, body, nil)
		if err != nil {
			t.Fatal(err)
		}
		wire, _ = json.Marshal(bad)
		rejected, err := admitRuntimeBusiness(t.Context(), s, digest(r.APIURL), r, fx.api, wire, false, func(time.Time) {
			t.Fatal("stale signed request changed the worker deadline")
		})
		if err != nil {
			t.Fatal(err)
		}
		if denied, _ := businessResultFixture(t, p, rejected); denied.Error != "runtime_epoch_changed" {
			t.Fatal("stale stop generation accepted")
		}
		receipt := readBusinessWebSocketWithHealth(t, fx, r, health, 30*time.Second, e)
		out, _ := businessResultFixture(t, p, &receipt)
		cutoff := observed.Load()
		if !out.OK || cutoff == nil || health.deadlines[0].Load() != nil {
			t.Fatal("missing worker deadline or receipt", tc.capability, out.Error)
		}
		if tc.capability == runtimeDeliveryCapability {
			if cutoff.Before(start.Add(18*time.Second)) || cutoff.After(time.Now().Add(18*time.Second)) {
				t.Fatal("ordinary request exceeded its budget", cutoff.Sub(start))
			}
		} else if !cutoff.Equal(time.Unix(e.Deadline, 0).Add(8 * time.Second)) {
			t.Fatal("long probe lost its execution or receipt budget", tc.capability, cutoff.Sub(start))
		}
	}
}

func TestRuntimeOverloadAdmissionPreservesFirstOutcome(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	p := fx.pairs[0]
	key := digest(r.APIURL)
	q := businessRequestFixture(t, r, p, "agent.reply/v1", "inspect", fx.frames[0])
	raw, _ := json.Marshal(q)
	receipt, err := admitRuntimeBusiness(t.Context(), fx.s, key, r, fx.api, raw, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := businessResultFixture(t, p, receipt)
	if out.OK || out.Error != "runtime_busy" {
		t.Fatal("missing authenticated refusal", out.Error)
	}
	normal, _, _ := callBusinessFixture(t, fx, r, q)
	if *normal != *receipt {
		t.Fatal("accepted duplicate busy request")
	}

	q = businessRequestFixture(t, r, p, "agent.reply/v1", "inspect", fx.frames[0])
	raw, _ = json.Marshal(q)
	original, _, _ := callBusinessFixture(t, fx, r, q)
	receipt, err = admitRuntimeBusiness(t.Context(), fx.s, key, r, fx.api, raw, true, nil)
	if err != nil || receipt == nil || *receipt != *original {
		t.Fatal("lost accepted outcome", err)
	}

	id := digest(q.PairID + "\n" + q.RequestID)
	j, err := loadRuntimeBusinessJournal(fx.s, key, runtimeQueryJournal, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	entry := j.Attempts[id]
	entry.Receipt = nil
	j.Attempts[id] = entry
	if err := saveRuntimeBusinessJournal(fx.s, key, runtimeQueryJournal, j); err != nil {
		t.Fatal(err)
	}
	receipt, err = admitRuntimeBusiness(t.Context(), fx.s, key, r, fx.api, raw, true, nil)
	if err != nil || receipt != nil {
		t.Fatal("overload superseded a pending request", err)
	}
}

func TestRuntimeIdleJournalCleanupRemovesExpiredBytes(t *testing.T) {
	s := Store{t.TempDir()}
	if err := os.Chmod(s.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := ensureDir(filepath.Join(s.Dir, "runtime-v1"), true); err != nil {
		t.Fatal(err)
	}
	key, now := digest("journal"), time.Now().Unix()
	id := digest("request")
	j := runtimeBusinessJournal{V: 1, Attempts: map[string]runtimeBusinessAttempt{id: {
		Digest: digest("contents"), Recorded: now, Receipt: &runtimeBusinessEnvelope{Type: "business_receipt"},
	}}}
	if err := saveRuntimeBusinessJournal(s, key, runtimeSendJournal, j); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		elapsed int64
		entries int
		receipt bool
	}{{599, 1, true}, {600, 1, false}, {86400, 0, false}} {
		if _, err := compactRuntimeJournal(t.Context(), s, key, now+tc.elapsed); err != nil {
			t.Fatal(err)
		}
		var disk runtimeBusinessJournal
		if err := doctorReadJSON(runtimeBusinessJournalPath(s, key, runtimeSendJournal), runtimeBusinessJournalLimit, &disk); err != nil {
			t.Fatal(err)
		}
		if len(disk.Attempts) != tc.entries || (disk.Attempts[id].Receipt != nil) != tc.receipt {
			t.Fatal("physical retention", tc)
		}
	}
}

func TestRuntimeReconnectDrainsSocketAndBusinessWorkers(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	p := fx.pairs[0]
	e := businessRequestFixture(t, r, p, "agent.reply/v1", "inspect", fx.frames[0])
	raw, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var rounds atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		echoRelayProtocols(t, w, req)
		ws, err := websocket.Accept(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		ctx, cancel := context.WithTimeout(req.Context(), 3*time.Second)
		defer cancel()
		for range runtimeBusinessSlots {
			if err := ws.Write(ctx, websocket.MessageText, raw); err != nil {
				t.Error(err)
				return
			}
		}
		if rounds.Add(1)%2 == 0 {
			if _, _, err := ws.Read(ctx); err != nil {
				t.Error(err)
			}
		}
	}))
	defer server.Close()
	endpoint, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	dialClient := &http.Client{Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		cloned.URL.Host = endpoint.Host
		return server.Client().Transport.RoundTrip(cloned)
	})}
	health := &runtimeRelayHealth{}
	for cycle := 0; cycle < 3; cycle++ {
		for n := 0; n < 4; n++ {
			runtimePresenceConnectionWithAPI(t.Context(), fx.s, digest(r.APIURL), r, dialClient, map[string]int64{}, health, fx.api)
			if health.connected.Load() || health.WorkHealth() != "ready" {
				t.Fatal("workers survived disconnect")
			}
			for i := range health.deadlines {
				if health.deadlines[i].Load() != nil {
					t.Fatal("undrained native lane")
				}
			}
		}
		fd, err := os.ReadDir("/dev/fd")
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("drained connections %d: fds %d, goroutines %d", rounds.Load(), len(fd), runtime.NumGoroutine())
	}
	if rounds.Load() != 12 {
		t.Fatal("incomplete reconnect rounds")
	}
}

// Prove that a different process already queued for .lock cannot be overtaken
// by the process releasing it and immediately requesting its next transaction.
func TestStoreCrossProcessWaiterProgress(t *testing.T) {
	const childEnv = "MOBTERM_TEST_STORE_WAITER"
	const proof = "waiter-committed"
	if dir := os.Getenv(childEnv); dir != "" {
		s := Store{dir}
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		for i := range 12 {
			unlock, err := s.lock(ctx)
			if err != nil {
				t.Fatal(err)
			}
			err = os.WriteFile(filepath.Join(dir, proof), []byte{byte(i + 1)}, 0600)
			unlock()
			if err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	s := testStore(t)
	release, err := s.lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if release != nil {
			release()
		}
	}()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStoreCrossProcessWaiterProgress$")
	cmd.Env = append(os.Environ(), childEnv+"="+s.Dir)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	gate, err := os.Open(s.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	for {
		err = syscall.Flock(int(gate.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		if errors.Is(err, syscall.EWOULDBLOCK) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if err = syscall.Flock(int(gate.Fd()), syscall.LOCK_UN); err != nil {
			t.Fatal(err)
		}
		if !sleepRuntime(ctx, time.Millisecond) {
			t.Fatal("writer never reached the cross-process queue")
		}
	}
	release()
	release = nil
	for {
		unlock, err := s.lock(ctx)
		if err != nil {
			t.Fatal(err)
		}
		mark, err := os.ReadFile(filepath.Join(s.Dir, proof))
		unlock()
		if err != nil || len(mark) != 1 {
			t.Fatal("previous owner overtook queued process", err)
		}
		if mark[0] == 12 {
			break
		}
	}
	if err = cmd.Wait(); err != nil {
		t.Fatal(err)
	}
}
