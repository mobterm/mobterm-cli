package cli

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestRuntimeLanesNegotiation(t *testing.T) {
	for cpus, want := range map[int]int{1: 8, 2: 10, 3: 12, 128: 12} {
		if got := runtimeHostCapacity(cpus); got != want {
			t.Fatalf("capacity for %d CPUs = %d, want %d", cpus, got, want)
		}
	}
	r := &http.Response{StatusCode: 101, Header: runtimeRelayProtocols.Clone()}
	key := "X-Mobterm-Business-Slots"
	offered := strconv.Itoa(runtimeBusinessSlots)
	if r.Header.Get(key) != offered || !runtimeRelayAccepted(r) {
		t.Fatal("missing capacity offer")
	}
	for _, echo := range [][]string{nil, {"4"}, {"13"}, {"0" + offered}, {offered, offered}, {strconv.Itoa(runtimeBusinessSlots - 1)}} {
		r.Header[key] = echo
		if runtimeRelayAccepted(r) {
			t.Fatal("accepted incompatible capacity", echo)
		}
	}
}

func TestRuntimeLanesReserveRecovery(t *testing.T) {
	var slots runtimeLanes
	var health runtimeRelayHealth
	for i := range runtimeBusinessSlots - 2 {
		op := []string{"upload", "download"}[i%2]
		if lane := slots.try(runtimeWorkFor(runtimeAgentWorkspace, op)); lane != i {
			t.Fatal("missing transfer capacity", op, lane)
		}
		health.watch(i, time.Now())
	}
	if slots.try(runtimeFile) != -1 {
		t.Fatal("file displaced a read")
	}
	read := slots.try(runtimeWorkFor(runtimeAgentWorkspace, "inspect"))
	if read != runtimeBusinessSlots-2 || slots.try(runtimeWorkFor(runtimeJobCapability, "page")) != -1 {
		t.Fatal("read reservation")
	}
	health.watch(read, time.Now())
	if health.WorkHealth() != "ready" {
		t.Fatal("control capacity hidden")
	}
	for _, cap := range []string{runtimeInteractionV3, runtimeAgentWorkspace} {
		lane := slots.try(runtimeWorkFor(cap, "send"))
		if lane != runtimeBusinessSlots-1 || slots.try(runtimeControl) != -1 {
			t.Fatal("blocked approval or exceeded negotiated ceiling")
		}
		health.watch(lane, time.Now())
		if health.WorkHealth() != "busy" {
			t.Fatal("all lanes occupied")
		}
		slots.release(lane)
	}
	slots.release(1)
	if slots.try(runtimeWorkFor(runtimeAgentWorkspace, "status")) < 0 || slots.try(runtimeFile) != runtimeBusinessSlots-1 {
		t.Fatal("control arriving first reduced available transfers")
	}
}

func TestRuntimeLanesGrowOnDemandAndBackOffUnderLoad(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var load runtimeLoad
		acquire := func(work runtimeWork) func() {
			release, err := load.acquire(t.Context(), work)
			if err != nil {
				t.Fatal(err)
			}
			return release
		}
		first, second := acquire(runtimeFile), acquire(runtimeFile)
		start := time.Now()
		waiting := make(chan func(), 1)
		go func() {
			release, _ := load.acquire(t.Context(), runtimeFile)
			waiting <- release
		}()
		synctest.Wait()
		if len(waiting) != 0 || load.waiting != 1 {
			t.Fatal("no backpressure")
		}
		read, control := acquire(runtimeRead), acquire(runtimeControl)
		if !time.Now().Equal(start) {
			t.Fatal("transfer blocked reads or commands")
		}
		first()
		third := <-waiting
		if load.window != 4 || load.active != 3 {
			t.Fatal("demand did not open capacity")
		}
		fourth := acquire(runtimeFile)
		if !time.Now().Equal(start) {
			t.Fatal("new capacity not used")
		}
		time.Sleep(2 * time.Second)
		second()
		third()
		fourth()
		read()
		control()
		if load.window != 2 || load.active != 0 || load.files != 0 {
			t.Fatal("slow load or release accounting")
		}
	})
}

func TestRuntimeLanesWaitOnlyWithinBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var load runtimeLoad
		for range 2 {
			release, err := load.acquire(t.Context(), runtimeFile)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if _, err := load.acquire(ctx, runtimeFile); err != context.DeadlineExceeded || load.waiting != 0 {
			t.Fatal("wait ignored deadline", err)
		}
		start := time.Now()
		overflow, err := load.acquire(t.Context(), runtimeFile)
		if err != nil || time.Since(start) != 150*time.Millisecond {
			t.Fatal("stalled admitted transfer", err)
		}
		defer overflow()
		start = time.Now()
		read, err := load.acquire(t.Context(), runtimeRead)
		if err != nil || !time.Now().Equal(start) {
			t.Fatal("burst displaced the interactive read", err)
		}
		defer read()
		ctx, cancel = context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { _, err := load.acquire(ctx, runtimeFile); done <- err }()
		synctest.Wait()
		cancel()
		if err := <-done; err != context.Canceled || load.waiting != 0 {
			t.Fatal("did not drain on disconnect")
		}
	})
}

func TestRuntimeLanesJournalReservations(t *testing.T) {
	j := runtimeBusinessJournal{V: 1, Attempts: map[string]runtimeBusinessAttempt{}}
	now := time.Now().Unix()
	for i := range 12 {
		j.Attempts[digest(strconv.Itoa(i))] = runtimeBusinessAttempt{Digest: digest("frame"), Recorded: now,
			Receipt: &runtimeBusinessEnvelope{PairID: "other", Ciphertext: strings.Repeat("a", 180000)}}
	}
	for i := range runtimeBusinessSlots - 1 {
		j.Attempts[digest("in-flight"+strconv.Itoa(i))] = runtimeBusinessAttempt{PairID: "next", Digest: digest("frame"), Recorded: now}
	}
	if j.hasRoom("next", runtimeQueryJournal) || !j.hasRoom("next", runtimeSessionReads) {
		t.Fatal("failed to distinguish outstanding responses from digest-only reads")
	}
}

func TestRuntimeLanesWorkspaceTransportsShareReadCapacity(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.claudeLog(t, "Ready")
	load := &f.srv.load
	for range 2 {
		release, err := load.acquire(t.Context(), runtimeFile)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	base := f.api.Client.Transport
	f.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		load.mu.Lock()
		if load.active != 3 || load.files != 2 {
			t.Error("workspace read bypassed the scheduler or entered twice", load.active, load.files)
		}
		load.mu.Unlock()
		return base.RoundTrip(req)
	})
	for _, call := range []func(*testing.T, string, workspaceRequestFrame) workspaceReceipt{f.call, f.relay} {
		before := f.grants.Load()
		list := call(t, "inspect", f.frame("list", nil))
		if len(list.Sessions) != 1 || before == f.grants.Load() {
			t.Fatal("no authenticated workspace read")
		}
		load.mu.Lock()
		if load.active != 2 || load.waiting != 0 {
			t.Error("read capacity leaked")
		}
		load.mu.Unlock()
	}
}
