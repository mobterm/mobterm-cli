package cli

import (
	"sync"
	"sync/atomic"
)

// One lane stays available for small control operations during transfers.
// Count bulk work separately so it can coexist with a control operation
// regardless of the order in which the socket delivers the requests.
func runtimeBulkOperation(capability, operation string) bool {
	switch capability {
	case runtimeAgentWorkspace:
		return operation == "inspect" || operation == "upload" || operation == "download"
	case runtimeWorkspaceCapability, runtimeBodyCapability:
		return true
	case runtimeJobCapability:
		return operation == "page"
	}
	return false
}

type runtimeLanes struct {
	mu         sync.Mutex
	used, bulk [runtimeBusinessSlots]bool
}

func (l *runtimeLanes) try(bulk bool) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	free, transfers := -1, 0
	for i, used := range l.used {
		if !used && free < 0 {
			free = i
		}
		if l.bulk[i] {
			transfers++
		}
	}
	if free < 0 || bulk && transfers >= runtimeBusinessSlots-1 {
		return -1
	}
	l.used[free], l.bulk[free] = true, bulk
	return free
}

func (l *runtimeLanes) release(lane int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.used[lane], l.bulk[lane] = false, false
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
