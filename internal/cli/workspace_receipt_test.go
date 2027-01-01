package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestAgentWorkspaceDirectoryRunningCountAndOutputClock(t *testing.T) {
	f := newWorkspaceFixture(t)
	list := f.frame("list", nil)
	list.Limit = 1
	idx, err := f.srv.loadWorkspace(list)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"working", "waiting", "archived"} {
		id := digest(state)
		w := workspaceSession{ID: id, Agent: "codex", Source: "managed", State: state, Updated: 102}
		if state == "archived" {
			w.State, w.Archived, w.Updated = "working", true, 103
		}
		idx.Rows[id] = &workspaceRow{Session: w}
	}
	active := idx.Rows[digest("working")]
	active.Active, active.Epoch, active.Session.Updated = newRuntimeUUID(), f.srv.runtime.Epoch, 100
	active.Followups = []workspaceFollowup{{Call: "call", Request: workspaceRequest{ID: "pending"}}}
	idx.Rows[digest("archived")].Followups = active.Followups
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	job := &workspaceJob{op: active.Active}
	f.srv.board.active = map[string]*workspaceJob{active.Session.ID: job}
	first := f.call(t, "inspect", list)
	if first.RunningCount == nil || *first.RunningCount != 1 || first.Next == "" || !first.Sessions[0].Archived {
		t.Fatal("running total must include later pages and exclude waiting and archived chats")
	}
	if first.AttentionCount == nil || *first.AttentionCount != 2 {
		t.Fatal("attention total must include read waiting and working chats, excluding archived chats")
	}
	more := list
	more.Cursor = first.Next
	tail := f.call(t, "inspect", more)
	if tail.RunningCount == nil || *tail.RunningCount != 1 || tail.DirectoryDigest != first.DirectoryDigest {
		t.Fatal("continuation lost the summary")
	}
	before := active.public(f.pair[0])
	f.srv.board.recordOutput(job, 115)
	live := f.call(t, "inspect", list)
	if len(live.Sessions) != 1 || live.Sessions[0].ID != before.ID || live.DirectoryDigest == first.DirectoryDigest {
		t.Fatal("recent output must move a running chat to the head")
	}
	after := live.Sessions[0]
	if !after.HasFollowups || after.State != "working" {
		t.Fatal("a nonblocking question must preserve running status")
	}
	if after.LastActivityAt != 115 || after.Updated != before.Updated || after.ReadRevision != before.ReadRevision ||
		after.Revision != before.Revision || after.ActivitySeq != before.ActivitySeq {
		t.Fatal("display clock changed a read or action target")
	}
	fingerprint := func() workspaceFingerprints { return watchWorkspaceDirectory(f.ctx, f.srv.store, "") }
	metadata, output := fingerprint(), job.output
	f.srv.board.recordOutput(job, 116)
	if job.output == output || job.lastActivity != 115 || fingerprint().directory != metadata.directory {
		t.Fatal("a token edit triggered directory discovery")
	}
	f.srv.board.recordOutput(job, 120)
	later := fingerprint()
	if job.lastActivity != 120 || later.directory == metadata.directory {
		t.Fatal("new minute did not advance the directory")
	}
	if metadata.historyHint("other") != later.historyHint("other") || metadata.structure != later.structure {
		t.Fatal("a display change invalidated other transcripts or native discovery")
	}
	job.op = newRuntimeUUID()
	idx, err = f.srv.loadWorkspace(list)
	if err != nil || idx.Rows[before.ID].public(f.pair[0]).LastActivityAt != 0 {
		t.Fatal("output leaked across turns")
	}
}

func TestAgentWorkspaceStatusLookupRetainsOriginalClaim(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.claudeLog(t, "initial")
	list := f.call(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 1 || list.DirectoryDigest == "" {
		t.Fatal("missing initial snapshot")
	}
	q := f.frame("rename", &list.Sessions[0])
	q.Title = "New title"
	if got := f.relay(t, "send", q); got.State != "completed" || got.ClaimFound {
		t.Fatal(got.State, got.Error)
	}
	status := workspaceRequestFrame{agentSessionID: q.agentSessionID}
	file := q.indexPath(f.srv.store)
	if err := os.Rename(file, file+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(file, 0700); err != nil {
		t.Fatal(err)
	}
	if got := f.call(t, "status", status); got.State != "unknown" || got.ClaimFound || got.Error != "storage_unavailable" {
		t.Fatal("lookup failure reported an outcome", got.State, got.Error)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(file+".saved", file); err != nil {
		t.Fatal(err)
	}
	if got := f.relay(t, "status", status); got.ClaimFound || got.State != "completed" || got.Session.Title != q.Title {
		t.Fatal("recovery lost original receipt", got.State, got.Error)
	}
	latest := f.call(t, "inspect", f.frame("list", nil))
	if latest.DirectoryDigest == list.DirectoryDigest || latest.DirectoryDigest != f.call(t, "inspect", f.frame("list", nil)).DirectoryDigest {
		t.Fatal("directory snapshot does not identify a stable revision")
	}
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	claim := idx.Claims[q.Operation]
	claim.State, claim.Error = "failed", "storage_unavailable"
	idx.Claims[q.Operation] = claim
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	if got := f.call(t, "status", status); !got.ClaimFound || got.State != "failed" || got.Error != "storage_unavailable" {
		t.Fatal("journal failure not distinguished from a read failure")
	}
}

func TestAgentWorkspaceEarlierToolChangeReplaysInPlace(t *testing.T) {
	f := newWorkspaceFixture(t)
	w := workspaceSession{ID: digest("tools")}
	h := f.frame("history", &w)
	messages := []workspaceMessage{
		{ID: digest("a"), Role: "tool", Blocks: []workspaceBlock{{Kind: "tool", State: "running"}}},
		{ID: digest("b"), Role: "tool", Blocks: []workspaceBlock{{Kind: "tool", State: "running"}}},
	}
	var timeline workspaceTimeline
	read := func() workspaceReceipt { return timeline.page(f.srv.store, h, w, messages, nil) }
	initial := read()
	h.AfterEpoch, h.AfterSequence = initial.Epoch, &initial.Sequence
	messages[0].Blocks[0].State = "completed"
	changed := read()
	if !changed.Delta || len(changed.Messages) != 1 || changed.Messages[0].Blocks[0].State != "completed" ||
		changed.Messages[0].Position != 1 || changed.Messages[0].Revision <= initial.Sequence ||
		*changed.BaseSequence != initial.Sequence || changed.TailPosition != 2 {
		t.Fatal("earlier tool was hidden or moved")
	}
	h.AfterSequence = &changed.Sequence
	if stable := read(); !stable.Delta || len(stable.Messages) != 0 || stable.Sequence != changed.Sequence {
		t.Fatal("unchanged history was resent")
	}
	messages[1].Blocks[0].State = "completed"
	if last := read(); !last.Delta || len(last.Messages) != 1 || last.Messages[0].ID != messages[1].ID {
		t.Fatal("last item did not stream")
	}
	h.AfterSequence = &initial.Sequence
	messages[0].Blocks[0].State = "failed"
	replay := read()
	if !replay.Delta || len(replay.Messages) != 2 || replay.Messages[0].Revision <= replay.Messages[1].Revision ||
		replay.Messages[0].Position != 1 || replay.Messages[1].Position != 2 || replay.Messages[0].Blocks[0].State != "failed" {
		t.Fatal("replay must coalesce by identity and preserve position, not update order")
	}
}

func TestAgentWorkspaceRequestPagesTrackLiveSnapshot(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.claudeLog(t, "initial")
	w := f.call(t, "inspect", f.frame("list", nil)).Sessions[0]
	run, done, err := newWorkspaceRun(w)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var sources []workspacePending
	for range 2 {
		b, _ := json.Marshal(map[string]any{"type": "control_request", "request_id": newRuntimeUUID(), "request": map[string]any{"subtype": "can_use_tool", "tool_name": "Write", "input": map[string]string{"file_path": "sample.txt", "content": strings.Repeat("a", 23<<10)}}})
		req, ok := workspaceClaudeRequest(newRuntimeUUID(), newRuntimeUUID(), b)
		if !ok {
			t.Fatal("bad sample")
		}
		sources = append(sources, req)
		run.add(req)
	}
	first := f.call(t, "inspect", f.frame("history", &w))
	if len(first.Requests) != 1 || first.NextRequestCursor == "" || len(first.Messages) == 0 {
		t.Fatal("missing request cursor", first.Error)
	}
	h := f.frame("history", &w)
	h.RequestCursor = first.NextRequestCursor
	second := f.relay(t, "inspect", h)
	if len(second.Requests) != 1 || second.NextRequestCursor != "" || second.Requests[0].ID == first.Requests[0].ID || len(second.Messages) != 0 {
		t.Fatal("incorrect second page", second.Error)
	}
	for _, key := range []string{"cursor", "after_epoch", "limit"} {
		b, _ := json.Marshal(h)
		var obj map[string]any
		_ = json.Unmarshal(b, &obj)
		obj[key] = digest("extra")
		if key == "limit" {
			obj[key] = 1
		}
		b, _ = json.Marshal(obj)
		if _, err := parseAgentWorkspace(b, "inspect"); err == nil {
			t.Fatal("conflicting cursor", key)
		}
	}
	run.resolved(sources[0].rpcID)
	if stale := f.call(t, "inspect", h); stale.Error != "cursor_expired" || len(stale.Requests) > 0 {
		t.Fatal("stale page served")
	}
	remaining := f.call(t, "inspect", f.frame("history", &w))
	if len(remaining.Requests) != 1 || remaining.Requests[0].ID != sources[1].request.ID || remaining.NextRequestCursor != "" {
		t.Fatal("unresolved request lost")
	}
}
