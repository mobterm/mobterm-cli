package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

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
