package cli

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestWorkspaceFragmentIdentityAndBlockBoundaries(t *testing.T) {
	text := strings.Repeat("行", 5200)
	m := providerMsg("large", "assistant", 1, providerTextBlock("assistant", text), providerTextBlock("assistant", "separate"))
	parts := workspaceFragments(m)
	if len(parts) != 2 || parts[0].Part != 1 || parts[1].Part != 2 || parts[1].Parts != 2 ||
		parts[0].ID != m.ID || parts[1].SourceID != m.ID || parts[0].SourceID != m.ID || parts[1].ID == m.ID ||
		parts[0].Blocks[0].Continuation || !parts[1].Blocks[0].Continuation || parts[1].Blocks[1].Continuation ||
		parts[0].Blocks[0].Text+parts[1].Blocks[0].Text != text {
		t.Fatal("invalid grouping")
	}
	if workspaceFragments(providerMsg("small", "assistant", 1, providerTextBlock("assistant", "short")))[0].SourceID != "" {
		t.Fatal("small replies should remain unchanged")
	}
}

func TestWorkspaceLargeChangeAndSummary(t *testing.T) {
	_, store := workspaceProviderFixture(t)
	w := workspaceSession{ID: digest("one")}
	change := "--- a/file\n+++ b/file\n@@ -1 +1 @@\n--- a\n" + strings.Repeat("+note\n", 11000)
	child := workspaceBlock{Kind: "tool"}
	child.addSubagent(workspaceSubagent{ID: "child", Summary: strings.Repeat("开", 400)})
	m := providerMsg("large", "tool", 1, workspaceBlock{Kind: "diff", File: "file", Text: change}, child)
	if err := saveWorkspaceHistory(store, w.ID, []workspaceMessage{m}); err != nil {
		t.Fatal(err)
	}
	saved, err := loadWorkspaceHistory(store, w.ID)
	if err != nil || len(saved) != 1 {
		t.Fatal("saved history", err)
	}
	var timeline workspaceTimeline
	rows, err := timeline.project(store, w, saved)
	if err != nil || len(rows) != 2 {
		t.Fatal("projection", err, len(rows))
	}
	b := rows[0].Blocks[0]
	if b.BodyID == "" || b.Partial || b.TotalBytes != len(change) || b.TotalBytes == len(b.Text) || *b.Additions != 11000 || *b.Deletions != 1 {
		t.Fatal("missing patch metadata")
	}
	a := rows[1].Blocks[0].Subagents[0]
	if !a.Partial || a.ResultID == "" || len(a.Summary) > 384 {
		t.Fatal("missing child result")
	}
	for id, want := range map[string]string{a.ResultID: strings.Repeat("开", 400), b.BodyID: change} {
		blob, err := secureRead(workspaceBlobPath(store, w.ID, id), 1<<20)
		if err != nil || !strings.HasSuffix(string(blob), want) {
			t.Fatal("lost body", err)
		}
		if _, err := secureRead(workspaceBlobPath(store, digest("another"), id), 1<<20); err == nil {
			t.Fatal("cross session body")
		}
	}
	if len(m.Blocks[0].Text) != len(change) || m.Blocks[1].Subagents[0].ResultID != "" {
		t.Fatal("mutated source")
	}
	wire, _ := json.Marshal(rows)
	if strings.Contains(string(wire), change) {
		t.Fatal("body should be deferred")
	}
}

func TestWorkspaceTaskHistoryBodyAndWireBudget(t *testing.T) {
	body := strings.Repeat("原文", 4000)
	line, _ := json.Marshal(map[string]string{"type": "agentMessage", "text": body})
	var turn workspaceTurn
	for range 12 {
		turn.Items = append(turn.Items, line)
	}
	lines := codexTaskHistory([]workspaceTurn{turn})
	if len(lines) == 0 || len(lines) >= 12 {
		t.Fatal("unexpected excerpt size", len(lines))
	}
	size := 0
	for _, entry := range lines {
		if !entry.Partial || len(entry.Text) > 8192 || entry.body != body {
			t.Fatal("missing original")
		}
		entry.Partial = false
		entry.BodyID = digest(body)
		raw, _ := json.Marshal(entry)
		size += len(raw)
	}
	if size > 48<<10 {
		t.Fatal("exceeded history budget")
	}
}

func TestWorkspaceFragmentBoundsEscapedPaths(t *testing.T) {
	var m workspaceMessage
	for range 12 {
		path := strings.Repeat("<", 2048)
		m.Blocks = append(m.Blocks, workspaceBlock{Kind: "diff", File: path, MoveTo: path, Text: "+hello"})
	}
	for _, fragment := range workspaceFragments(m) {
		data, err := json.Marshal(fragment)
		if err != nil || len(data) >= workspaceFrameLimit {
			t.Fatal("oversized fragment")
		}
	}
}

func TestWorkspaceLiveToolSnapshots(t *testing.T) {
	_, store := workspaceProviderFixture(t)
	srv := &agentSessionService{store: store}
	w := workspaceSession{ID: digest("live"), Agent: "codex", State: "working"}
	timeline, release := srv.board.timelines.acquire(t.Context(), w.ID)
	defer release()
	d := workspaceCodexDelta{method: "item/commandExecution/outputDelta"}
	page := func(state string) string {
		t.Helper()
		m := d.message("one", 1)
		m.Blocks[0].State = state
		m.Blocks[0].ToolInput = "make"
		out := timeline.page(store, workspaceRequestFrame{Action: "history"}, w, []workspaceMessage{m}, nil)
		if len(out.Messages) != 1 || len(out.Messages[0].Blocks) != 1 || out.Messages[0].Blocks[0].ToolDataID == "" {
			t.Fatal("missing large tool", out.Error, d.bytes)
		}
		return out.Messages[0].Blocks[0].ToolDataID
	}
	if !workspaceMediaRoom(store, workspaceMediaLimit) {
		t.Fatal("fixture needs empty media storage")
	}
	// Begin a download, then publish enough immutable prefixes to force
	// eviction. The second chunk must still be from the original snapshot.
	for range 30 {
		d.append(strings.Repeat("x", 10<<10), 0)
		page("inProgress")
	}
	id := page("inProgress")
	q := workspaceRequestFrame{Action: "attachment", SessionID: w.ID, AttachmentID: id}
	first := srv.readWorkspaceAttachment(q)
	if first.State != "completed" || first.BlobHeader != "" || first.Bytes <= workspaceChunk {
		t.Fatal("missing first chunk", first.Error)
	}
	other := q
	other.SessionID = digest("other")
	if srv.readWorkspaceAttachment(other).State != "failed" {
		t.Fatal("download crossed sessions")
	}
	var latest string
	for range 90 {
		d.append(strings.Repeat("y", 2<<10), 0)
		latest = page("inProgress")
	}
	cache := &srv.board.timelines.live
	if cache.bytes > workspaceLiveBytes || len(cache.entries) >= 120 || !workspaceMediaRoom(store, workspaceMediaLimit) {
		t.Fatal("live snapshots exceeded memory or consumed shared media storage", cache.bytes, len(cache.entries))
	}
	q.Offset = workspaceChunk
	last := srv.readWorkspaceAttachment(q)
	raw1, err1 := base64.StdEncoding.DecodeString(first.Data)
	raw2, err2 := base64.StdEncoding.DecodeString(last.Data)
	header, err3 := base64.StdEncoding.DecodeString(last.BlobHeader)
	data := append(raw1, raw2...)
	var body struct{ Input, Output string }
	if err1 != nil || err2 != nil || err3 != nil || last.State != "completed" || last.Bytes != first.Bytes || int64(len(data)) != first.Bytes ||
		digest(string(header)+"\x00"+nativeDigest(data)) != id || json.Unmarshal(data, &body) != nil || body.Input != "make" || body.Output != strings.Repeat("x", 300<<10) {
		t.Fatal("an in-flight download was lost or mixed versions", last.Error)
	}
	// A completed command can precede the end of the turn. A daemon
	// restart must not affect that final attachment or change its ID.
	if final := page("completed"); final != latest || final == id {
		t.Fatal("unstable content ID at completion")
	}
	restarted := &agentSessionService{store: store}
	q.Offset = 0
	if restarted.readWorkspaceAttachment(q).State != "failed" {
		t.Fatal("obsolete running prefix persisted")
	}
	q.AttachmentID = latest
	if got := restarted.readWorkspaceAttachment(q); got.State != "completed" || got.Bytes <= last.Bytes {
		t.Fatal("missing persisted final output", got.Error)
	}
}

func TestWorkspaceLiveBodiesCountAndFinalization(t *testing.T) {
	_, store := workspaceProviderFixture(t)
	w := workspaceSession{ID: digest("pi"), Agent: "pi", State: "working"}
	var timeline workspaceTimeline
	for i := range workspaceLiveCount + 5 {
		tool := workspaceBlock{Kind: "tool", Name: "bash", State: "running", Text: strings.Repeat("p", workspaceInlineBody+i+1)}
		m := providerMsg("tool", "tool", 1, tool)
		if got, err := timeline.project(store, w, []workspaceMessage{m}); err != nil || len(got) != 1 || got[0].Blocks[0].ToolDataID == "" {
			t.Fatal("lost Pi update", i, err)
		}
	}
	if len(timeline.live.entries) != workspaceLiveCount || !workspaceMediaRoom(store, workspaceMediaLimit) {
		t.Fatal("unexpected live snapshot count or disk use")
	}
	diff := providerBody("diff", "turn_diff", strings.Repeat("+a\n", 12000), providerPatchLimit)
	diff.streaming = true
	child := workspaceBlock{Kind: "tool"}
	child.addSubagent(workspaceSubagent{ID: "sub", State: "working", Summary: strings.Repeat("a", 4096)})
	m := providerMsg("diff", "tool", 1, diff, child)
	before, err := timeline.project(store, w, []workspaceMessage{m})
	if err != nil || len(before) != 2 || before[0].Blocks[0].BodyID == "" || before[1].Blocks[0].Subagents[0].ResultID == "" || !workspaceMediaRoom(store, workspaceMediaLimit) {
		t.Fatal("did not isolate growing patch and summary", err)
	}
	w.State = "idle"
	after, err := timeline.project(store, w, []workspaceMessage{m})
	if err != nil || len(after) != 2 || after[0].Revision != before[0].Revision || after[1].Revision != before[1].Revision {
		t.Fatal("finalizing identical content changed its history", err)
	}
	for _, id := range []string{before[0].Blocks[0].BodyID, before[1].Blocks[0].Subagents[0].ResultID} {
		if _, err := secureRead(workspaceBlobPath(store, w.ID, id), 1<<20); err != nil {
			t.Fatal("missing final attachment", err)
		}
	}
}
