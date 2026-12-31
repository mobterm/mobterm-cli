package cli

import "time"

// The provider's activity belongs to the conversation. No reader identity,
// read position or acknowledgement is written here. Keep the provider's
// finer clock and append evidence private to the index.
type workspaceActivity struct {
	Sequence int64 `json:"sequence,omitempty"`
	workspaceActivitySample
}

type workspaceActivitySample struct {
	Stamp int64 `json:"stamp,omitempty"`
	Size  int64 `json:"size,omitempty"`
}

const maxWorkspaceActivity = 1<<53 - 1

// Use a time-derived baseline so a fresh scan of an existing native session
// has the same position. Only compare positions within one session. Reserve
// room for increments when multiple observations share the provider's clock.
func workspaceActivityBase(seconds int64) int64 {
	if seconds <= 0 || seconds > maxWorkspaceActivity/1_000_000 {
		return 1
	}
	return seconds * 1_000_000
}

func (r *workspaceRow) activityPosition() int64 {
	if r.Activity.Sequence != 0 {
		return r.Activity.Sequence
	}
	// Existing v1 indexes predate activity tracking.
	return workspaceActivityBase(r.Session.Updated)
}

// Discovery and direct history reads can observe different versions of the
// same file. Older samples cannot rewind the cursor. A provider's write
// revision can change on process restart or an action change, so it is not
// used as evidence of content.
func (r *workspaceRow) observeActivity(w workspaceSession) {
	a := &r.Activity
	position := r.activityPosition()
	next := workspaceActivityBase(w.Updated)
	if s := w.sample; s != nil && s.Stamp > 0 && s.Stamp/1_000 <= maxWorkspaceActivity && s.Stamp >= a.Stamp {
		next = max(next, s.Stamp/1_000)
		if a.Stamp != 0 && (s.Stamp > a.Stamp || s.Size > a.Size) {
			next = max(next, position+1)
		}
		if s.Stamp > a.Stamp {
			a.workspaceActivitySample = *s
		} else {
			a.Size = max(a.Size, s.Size)
		}
	}
	a.Sequence = min(maxWorkspaceActivity, max(position, next))
}

// A committed result is new even when its timestamp equals the one already
// displayed or the host clock moved backwards. A later native scan will
// establish the baseline for the next continuation.
func (r *workspaceRow) recordResult(now time.Time) {
	r.Activity = workspaceActivity{Sequence: min(maxWorkspaceActivity, max(r.activityPosition()+1, now.UnixMicro()))}
}
