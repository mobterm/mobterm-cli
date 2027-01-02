package cli

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

func TestRuntimeRelayWriterPrioritiesAndQueueExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		block := make(chan struct{})
		var frames string
		w := newRuntimeRelayWriter(ctx, func(write context.Context, raw []byte) error {
			frames += string(raw)
			if raw[0] == 'S' {
				select {
				case <-block:
				case <-write.Done():
					return write.Err()
				}
			}
			return nil
		})
		go w.run()
		send := func(c context.Context, priority runtimeWritePriority, raw string, want error) {
			if err := w.send(c, priority, []byte(raw)); err != want {
				t.Errorf("%s: got %v want %v", raw, err, want)
			}
		}
		sample, stop := context.WithTimeout(ctx, runtimeReceiptBudget)
		defer stop()
		go send(sample, runtimeOptionalWrite, "S", nil)
		synctest.Wait()
		go send(ctx, runtimeOptionalWrite, "O", nil)
		go send(sample, runtimeOptionalWrite, "X", context.DeadlineExceeded)
		go send(ctx, runtimeReplyWrite, "R", nil)
		go send(ctx, runtimeControlWrite, "C", nil)
		go send(ctx, runtimeHeartbeatWrite, "H", nil)
		time.Sleep(runtimeReceiptBudget + 500*time.Millisecond)
		synctest.Wait()
		if frames != "S" {
			t.Fatal("in-flight frame interrupted", frames)
		}
		close(block)
		synctest.Wait()
		if frames != "SHCRO" {
			t.Fatal("incorrect frame order", frames)
		}
	})
}

func TestRuntimeHeartbeatExcludesLocalQueueTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 26*time.Second)
		defer cancel()
		pong := make(chan struct{}, 1)
		w := newRuntimeRelayWriter(ctx, func(write context.Context, raw []byte) error {
			if string(raw) == "snapshot" {
				time.Sleep(5 * time.Second)
				return write.Err()
			}
			time.AfterFunc(5*time.Second, func() { pong <- struct{}{} })
			return nil
		})
		go w.run()
		time.AfterFunc(14*time.Second, func() {
			if err := w.optional(ctx, []byte("snapshot")); err != nil {
				t.Error(err)
			}
		})
		// Four seconds queued plus a five-second pong exceeds the old
		// combined budget. Only the five seconds belong to the relay.
		var observed int64
		runtimeKeepAlive(ctx, w, pong, func(ms int64) { observed = ms })
		if observed != 5000 {
			t.Fatal("queue delay affected heartbeat", observed)
		}
	})
}

func TestRuntimeSnapshotWriteBackpressure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		delay time.Duration
		want  int
	}{
		{"brief stall", 2500 * time.Millisecond, 2},
		{"wedged socket", runtimeRelayWriteBudget + time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := workspaceFixtureWithGrants(t, []string{runtimeStatusCapability})
			r := f.srv.runtime
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
				defer cancel()
				started := time.Now()
				observed := make(chan int, 1)
				server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					echoRelayProtocols(t, w, req)
					ws, err := websocket.Accept(w, req, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer ws.CloseNow()
					time.Sleep(tc.delay)
					seen := make(map[string]bool)
					for range f.pair {
						_, raw, err := ws.Read(ctx)
						if err != nil {
							break
						}
						var frame runtimeBusinessEnvelope
						if json.Unmarshal(raw, &frame) != nil || frame.Type != "runtime_snapshot" {
							t.Error("invalid snapshot")
							break
						}
						seen[frame.PairID] = true
					}
					observed <- len(seen)
				})}
				transport := &http.Transport{DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
					client, peer := net.Pipe()
					go server.Serve(&runtimePipeListener{peer})
					return client, nil
				}}
				defer transport.CloseIdleConnections()
				client := &http.Client{Transport: transport}
				runtimePresenceConnectionWithAPI(ctx, f.srv.store, digest(r.APIURL), r, client, nil, &runtimeRelayHealth{}, API{client})
				spent := time.Since(started)
				if got := <-observed; got != tc.want || spent != min(tc.delay, runtimeRelayWriteBudget) {
					t.Fatal("unexpected snapshot count or disconnect", got, spent)
				}
			})
		})
	}
}

func TestRuntimeSnapshotPartialBatchRepair(t *testing.T) {
	f := workspaceFixtureWithGrants(t, []string{runtimeStatusCapability})
	r := f.srv.runtime
	_, ids := snapshotRecipients(r)
	var p runtimeSnapshotPublisher
	var schedule snapshotSchedule
	start := time.Now()
	calls := 0
	p.report(f.ctx, f.srv.store, digest(r.APIURL), r, func(context.Context, []byte) error {
		calls++
		if calls == 2 {
			return context.DeadlineExceeded
		}
		return nil
	}, ids, &schedule)
	if calls != 2 || p.sent != 1 || schedule.renew.Before(start.Add(30*time.Second)) || schedule.renew.After(time.Now().Add(30*time.Second)) {
		t.Fatal("partial snapshot batch skipped repair", calls, p.sent, schedule.renew)
	}
}
