package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestAgentWorkspaceExternalHistoryBeforeFirstEmission(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.claudeLog(t, "latest")
	list := f.call(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 1 {
		t.Fatal("missing external session")
	}
	w := list.Sessions[0]
	idx, err := f.srv.loadWorkspace(f.frame("history", &w))
	if err != nil {
		t.Fatal(err)
	}
	r := idx.Rows[w.ID]
	r.Active = newRuntimeUUID()
	f.srv.board.active = map[string]*workspaceJob{w.ID: {op: r.Active}}
	for _, stale := range []bool{false, true} {
		if stale {
			old := providerMsg("old", "assistant", 1, providerTextBlock("assistant", "stale"))
			if err := saveWorkspaceHistory(f.srv.store, w.ID, []workspaceMessage{old}); err != nil {
				t.Fatal(err)
			}
		}
		got, _, err := f.srv.workspaceHistory(f.ctx, r, nil)
		if err != nil || len(got) != 2 || got[1].Blocks[0].Text != "latest" {
			t.Fatal("lost native prefix before the worker emitted", err)
		}
	}
}

func TestAgentWorkspaceReadAcrossTurnBoundary(t *testing.T) {
	f := newWorkspaceFixture(t)
	w := workspaceSession{ID: digest("managed"), Source: "managed"}
	prior := providerMsg("saved", "assistant", 1, providerTextBlock("assistant", "prior"))
	first := providerMsg("first", "user", 2, providerTextBlock("user", "First"))
	answer := providerMsg("answer", "assistant", 2, providerTextBlock("assistant", "Answer"))
	second := providerMsg("second", "user", 2, providerTextBlock("user", "Second"))
	row := &workspaceRow{Session: w, Active: first.ID}
	board := &f.srv.board
	job := &workspaceJob{op: first.ID, messages: []workspaceMessage{first}}
	board.active = map[string]*workspaceJob{w.ID: job}
	if err := saveWorkspaceHistory(f.srv.store, w.ID, []workspaceMessage{prior}); err != nil {
		t.Fatal(err)
	}
	started, err := board.historyStart(row)
	if err != nil {
		t.Fatal(err)
	}
	prefix, err := loadWorkspaceHistory(f.srv.store, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Force the worker's commit and queue promotion in between the two reads.
	if err := saveWorkspaceHistory(f.srv.store, w.ID, []workspaceMessage{prior, first, answer}); err != nil {
		t.Fatal(err)
	}
	job.op, job.messages = second.ID, []workspaceMessage{second}
	if mixed, err := board.withLiveHistory(row, started, prefix); !errors.Is(err, errWorkspaceAdvanced) || mixed != nil {
		t.Fatal("read combined the old prefix with a different operation")
	}
	row.Active = second.ID
	got, _, err := f.srv.workspaceHistory(f.ctx, row, nil)
	if err != nil || len(got) != 4 || got[1].ID != first.ID || got[2].ID != answer.ID || got[3].ID != second.ID {
		t.Fatal("retry lost a message or reordered turns", err)
	}
	if _, err := board.withLiveHistory(row, false, prefix); !errors.Is(err, errWorkspaceAdvanced) {
		t.Fatal("first emission crossed a continuation read")
	}
	delete(board.active, w.ID)
	if _, err := board.withLiveHistory(row, started, prefix); !errors.Is(err, errWorkspaceAdvanced) {
		t.Fatal("finished job disappeared during a read")
	}
}

func TestAgentWorkspaceTimelineResetsAndPaging(t *testing.T) {
	f := newWorkspaceFixture(t)
	w := workspaceSession{ID: digest("projection")}
	q := f.frame("history", &w)
	q.Limit = 2
	var timeline workspaceTimeline
	var messages []workspaceMessage
	read := func() workspaceReceipt { return timeline.page(f.srv.store, q, w, messages, nil) }
	empty := read()
	if empty.Sequence != 0 || empty.TailPosition != 0 || empty.Delta || !runtimeBusinessUUID(empty.Epoch) {
		t.Fatal("empty timeline missing baseline")
	}
	q.AfterEpoch, q.AfterSequence = empty.Epoch, &empty.Sequence
	for i, role := range []string{"user", "assistant", "user", "assistant"} {
		messages = append(messages, providerMsg(fmt.Sprint(i), role, 1, providerTextBlock(role, role)))
	}
	latest := read()
	if latest.Delta || latest.Next == "" || latest.TailPosition != 4 || len(latest.Messages) != 2 ||
		latest.Messages[1].TurnID != messages[2].ID || latest.Messages[0].Position != 3 {
		t.Fatal("excess replay did not become a complete tail page")
	}
	q.AfterEpoch, q.AfterSequence, q.Cursor = "", nil, latest.Next
	older := read()
	if len(older.Messages) != 2 || older.Messages[1].Position != 2 || older.Messages[1].TurnID != messages[0].ID ||
		older.Epoch != latest.Epoch || older.Sequence != latest.Sequence || older.Next != "" {
		t.Fatal("nonadjacent prefix")
	}
	messages[0], messages[1] = messages[1], messages[0]
	if expired := read(); expired.Error != "cursor_expired" {
		t.Fatal("old cursor crossed a rewrite")
	}
	q.Cursor, q.AfterEpoch, q.AfterSequence = "", latest.Epoch, &latest.Sequence
	reset := read()
	if reset.Delta || reset.Epoch == latest.Epoch || reset.TailPosition != 4 {
		t.Fatal("reordered prefix did not reset the epoch")
	}
	future := reset.Sequence + 1
	q.AfterEpoch, q.AfterSequence = reset.Epoch, &future
	if read().Delta {
		t.Fatal("accepted an impossible watermark")
	}
	q.AfterSequence = &reset.Sequence
	timeline = workspaceTimeline{}
	if restarted := read(); restarted.Delta || restarted.Epoch == reset.Epoch {
		t.Fatal("restart reused a client epoch")
	}
}

func TestAgentWorkspaceTimelineByteLimit(t *testing.T) {
	f := newWorkspaceFixture(t)
	w := workspaceSession{ID: digest("large")}
	q := f.frame("history", &w)
	var timeline workspaceTimeline
	baseline := timeline.page(f.srv.store, q, w, nil, nil)
	q.AfterEpoch, q.AfterSequence = baseline.Epoch, &baseline.Sequence
	body := strings.Repeat("x", 128<<10)
	full := timeline.page(f.srv.store, q, w, []workspaceMessage{providerMsg("long", "assistant", 1, providerTextBlock("assistant", body))}, nil)
	raw, err := json.Marshal(full)
	if err != nil || len(raw) >= workspaceFrameLimit || full.Next == "" || full.Delta || full.BaseSequence != nil ||
		len(full.Messages) == 0 || full.Messages[len(full.Messages)-1].Position != full.TailPosition {
		t.Fatal("oversized replay returned a partial delta")
	}
}

func TestAgentWorkspaceHistoryCursorValidation(t *testing.T) {
	f := newWorkspaceFixture(t)
	q := f.frame("history", &workspaceSession{ID: digest("protocol")})
	data, _ := json.Marshal(q)
	for _, fields := range []string{
		`"after_epoch":"bad","after_sequence":0`,
		`"after_epoch":"` + newRuntimeUUID() + `"`,
		`"after_sequence":0`,
		`"after_epoch":"` + newRuntimeUUID() + `","after_sequence":-1`,
		`"after_epoch":"` + newRuntimeUUID() + `","after_sequence":9007199254740992`,
		`"after_epoch":"` + newRuntimeUUID() + `","after_sequence":1,"cursor":"conflict"`,
		`"after_epoch":"` + newRuntimeUUID() + `","after_sequence":1,"request_cursor":"` + digest("approval") + `"`,
		`"after_id":"` + digest("old") + `","after_digest":"` + digest("old") + `"`,
	} {
		raw := string(data[:len(data)-1]) + "," + fields + "}"
		if _, err := parseAgentWorkspace([]byte(raw), "inspect"); err == nil {
			t.Fatal("invalid history cursor accepted", fields)
		}
	}
	zero := int64(0)
	q.AfterEpoch, q.AfterSequence = newRuntimeUUID(), &zero
	raw, _ := json.Marshal(q)
	if got, err := parseAgentWorkspace(raw, "inspect"); err != nil || got.AfterSequence == nil || *got.AfterSequence != 0 {
		t.Fatal("empty baseline rejected", err)
	}
}

func TestAgentWorkspaceTimelineReaderIsolation(t *testing.T) {
	var cache workspaceTimelines
	held, release := cache.acquire(t.Context(), "held")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if other, _ := cache.acquire(ctx, "held"); other != nil {
		t.Fatal("second reader acquired an active timeline")
	}
	for i := range 50 {
		other, done := cache.acquire(t.Context(), fmt.Sprint(i))
		if other == nil || other == held {
			t.Fatal("another session did not get an independent timeline")
		}
		done()
	}
	release()
	again, done := cache.acquire(t.Context(), "held")
	defer done()
	if held != again || len(cache.entries) > 32 {
		t.Fatal("active timeline evicted or cache unbounded")
	}
}
