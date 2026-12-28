package cli

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// The upgrade advertises a ceiling, not the number of workers to keep busy.
// Requests spend much of their lifetime waiting for the provider or the relay.
const runtimeMaxSlots = 12

func runtimeHostCapacity(cpus int) int {
	return min(runtimeMaxSlots, 6+2*max(1, cpus))
}

var runtimeBusinessSlots = runtimeHostCapacity(runtime.GOMAXPROCS(0))

type runtimeWork uint8

const (
	runtimeControl runtimeWork = iota
	runtimeRead
	runtimeFile
)

func runtimeWorkFor(capability, operation string) runtimeWork {
	switch capability {
	case runtimeAgentWorkspace:
		switch operation {
		case "inspect":
			return runtimeRead
		case "upload", "download":
			return runtimeFile
		}
	case runtimeWorkspaceCapability, runtimeBodyCapability:
		return runtimeRead
	case runtimeJobCapability:
		if operation == "page" {
			return runtimeRead
		}
	}
	return runtimeControl
}

// Bound the number of live frames, including any waiting for the host.
// A file cannot take the last read slot, and a read cannot take the last
// control slot. Count classes separately so arrival order does not matter.
type runtimeLanes struct {
	mu   sync.Mutex
	used [runtimeMaxSlots]bool
	work [runtimeMaxSlots]runtimeWork
}

func (l *runtimeLanes) try(work runtimeWork) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	free, reads, files := -1, 0, 0
	for i, used := range l.used[:runtimeBusinessSlots] {
		if !used {
			if free < 0 {
				free = i
			}
			continue
		}
		if l.work[i] != runtimeControl {
			reads++
		}
		if l.work[i] == runtimeFile {
			files++
		}
	}
	if free < 0 || work != runtimeControl && reads >= runtimeBusinessSlots-1 ||
		work == runtimeFile && files >= runtimeBusinessSlots-2 {
		return -1
	}
	l.used[free], l.work[free] = true, work
	return free
}

func (l *runtimeLanes) release(lane int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.used[lane] = false
}

// SSH and the relay share the service-time feedback for reads and transfers.
// Only already bounded socket workers can wait here. Control, presence and the
// socket's read loop never wait for a slow transfer.
type runtimeLoad struct {
	mu                             sync.Mutex
	window, active, files, waiting int
	cooldown                       time.Time
	changed                        chan struct{}
}

func (l *runtimeLoad) acquire(ctx context.Context, work runtimeWork) (func(), error) {
	if work == runtimeControl {
		return func() {}, ctx.Err()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.window == 0 {
		l.window = 3
	}
	// Probe one more slot per tick when a slow provider delays feedback.
	// This prevents a simultaneous rush to the ceiling on the first tick.
	var probe *time.Ticker
	extra := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		limit := min(runtimeBusinessSlots-1, l.window+extra)
		if work == runtimeRead {
			// A window reduction must not let existing files block the
			// last interactive read until the next transfer finishes.
			limit = max(limit, l.files+1)
		}
		if l.active < limit && (work != runtimeFile || l.files < limit-1) {
			l.active++
			if work == runtimeFile {
				l.files++
			}
			start := time.Now()
			return func() { l.release(work, start) }, nil
		}
		if l.changed == nil {
			l.changed = make(chan struct{})
		}
		changed := l.changed
		if probe == nil {
			probe = time.NewTicker(150 * time.Millisecond)
			defer probe.Stop()
		}
		l.waiting++
		l.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-probe.C:
			extra++
		case <-changed:
		}
		l.mu.Lock()
		l.waiting--
	}
}

func (l *runtimeLoad) release(work runtimeWork, start time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
	if work == runtimeFile {
		l.files--
	}
	now := time.Now()
	elapsed := now.Sub(start)
	if !now.Before(l.cooldown) {
		switch {
		case elapsed >= 2*time.Second:
			// Shrink once per slow wave. No running operation is displaced.
			l.window = max(2, l.window/2)
			l.cooldown = now.Add(time.Second)
		case elapsed < time.Second && l.waiting > 0:
			l.window = min(runtimeBusinessSlots-1, l.window+1)
		}
	}
	if l.changed != nil {
		close(l.changed)
		l.changed = nil
	}
}

// Aggregate local diagnostics only. Do not record request, session or Pair IDs.
type runtimeTraffic struct {
	handled, handlingMicros, overload, dropped, receipts, streamFrames atomic.Uint64
}

type runtimeTrafficSnapshot struct {
	Handled        uint64 `json:"handled"`
	HandlingMicros uint64 `json:"handling_us"`
	Overload       uint64 `json:"busy"`
	Dropped        uint64 `json:"dropped"`
	Receipts       uint64 `json:"receipts"`
	StreamFrames   uint64 `json:"workspace_frames"`
}

func (t *runtimeTraffic) snapshot() *runtimeTrafficSnapshot {
	return &runtimeTrafficSnapshot{
		Handled:        t.handled.Load(),
		HandlingMicros: t.handlingMicros.Load(),
		Overload:       t.overload.Load(),
		Dropped:        t.dropped.Load(),
		Receipts:       t.receipts.Load(),
		StreamFrames:   t.streamFrames.Load(),
	}
}
