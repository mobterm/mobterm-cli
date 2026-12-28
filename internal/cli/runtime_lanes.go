package cli

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
)

// The upgrade advertises a ceiling, not the number of workers to keep busy.
// Requests spend much of their lifetime waiting for the provider or the relay.
const runtimeMaxSlots = 24

func runtimeHostCapacity(cpus int) int {
	return min(runtimeMaxSlots, 8+4*max(1, cpus))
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

// The SSH and relay entry points have separate admission limits. Share a
// single read and transfer budget across both, keeping a read slot available
// during bulk transfers. Control and presence never wait behind file I/O.
type runtimeLoad struct {
	mu            sync.Mutex
	active, files int
	changed       chan struct{}
}

func (l *runtimeLoad) acquire(ctx context.Context, work runtimeWork) (func(), error) {
	if work == runtimeControl {
		return func() {}, ctx.Err()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if l.active < runtimeBusinessSlots-1 && (work != runtimeFile || l.files < runtimeBusinessSlots-2) {
			l.active++
			if work == runtimeFile {
				l.files++
			}
			return func() { l.release(work) }, nil
		}
		if l.changed == nil {
			l.changed = make(chan struct{})
		}
		changed := l.changed
		l.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-changed:
		}
		l.mu.Lock()
	}
}

func (l *runtimeLoad) release(work runtimeWork) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.active--
	if work == runtimeFile {
		l.files--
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
