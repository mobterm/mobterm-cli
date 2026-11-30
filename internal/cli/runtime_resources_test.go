package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"

	"github.com/coder/websocket"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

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
	baseFD, baseG := countFD(), runtime.NumGoroutine()
	for i := 0; i < 32; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Millisecond)
		release, err := s.lock(ctx)
		cancel()
		if err != nil && err.Error() != "configuration busy" {
			t.Fatal(err)
		}
		if err == nil {
			release()
			t.Fatal("acquired external lock")
		}
	}
	fd, g := countFD(), runtime.NumGoroutine()
	t.Logf("32 canceled calls before external unlock: fd %d -> %d, goroutines %d -> %d", baseFD, fd, baseG, g)
	if fd > baseFD+2 || g > baseG+2 {
		t.Fatal("canceled calls retained waiters")
	}
}

func TestRuntimeOverloadAdmissionPreservesFirstOutcome(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	p := fx.pairs[0]
	key := digest(r.APIURL)
	q := businessRequestFixture(t, r, p, "agent.reply/v1", "inspect", fx.frames[0])
	raw, _ := json.Marshal(q)
	receipt, err := admitRuntimeBusiness(t.Context(), fx.s, key, r, fx.api, raw, true)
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
	receipt, err = admitRuntimeBusiness(t.Context(), fx.s, key, r, fx.api, raw, true)
	if err != nil || receipt == nil || *receipt != *original {
		t.Fatal("lost accepted outcome", err)
	}

	id := digest(q.PairID + "\n" + q.RequestID)
	j, err := loadRuntimeBusinessJournal(fx.s, key, time.Now().Unix())
	if err != nil {
		t.Fatal(err)
	}
	entry := j.Attempts[id]
	entry.Receipt = nil
	j.Attempts[id] = entry
	if err := saveRuntimeBusinessJournal(fx.s, key, j); err != nil {
		t.Fatal(err)
	}
	receipt, err = admitRuntimeBusiness(t.Context(), fx.s, key, r, fx.api, raw, true)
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
	if err := saveRuntimeBusinessJournal(s, key, j); err != nil {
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
		if err := doctorReadJSON(runtimeBusinessJournalPath(s, key), runtimeBusinessJournalLimit, &disk); err != nil {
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
		ws, err := websocket.Accept(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.CloseNow()
		ctx, cancel := context.WithTimeout(req.Context(), 3*time.Second)
		defer cancel()
		for i := 0; i < 4; i++ {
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
