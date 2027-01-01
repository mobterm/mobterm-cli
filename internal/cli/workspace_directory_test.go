package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAgentWorkspaceDirectoryDeltaAndActivity(t *testing.T) {
	f := newWorkspaceFixture(t)
	q := f.frame("list", nil)
	q.Limit, q.DirectoryWindow = 60, 60
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	key := func(i int) string { return digest(fmt.Sprint(i)) }
	for i := range 128 {
		w := workspaceSession{ID: key(i), Source: "managed", Agent: "codex", Updated: int64(1000 - i), State: "idle", Pinned: i == 126}
		idx.Rows[w.ID] = &workspaceRow{Session: w}
	}
	save := func() {
		t.Helper()
		if err := idx.save(f.srv.store); err != nil {
			t.Fatal(err)
		}
	}
	save()
	first := f.relay(t, "inspect", q)
	if first.DirectoryWindow == nil || *first.DirectoryWindow != 60 || first.DirectoryBase != "" || len(first.Sessions) != 60 ||
		first.Sessions[0].ID != key(126) || first.Next != key(58) || !bodyHashPattern.MatchString(first.ActivityDigest) {
		t.Fatal("missing full initial head or incorrect pin order", first.Error)
	}
	page := f.frame("list", nil)
	page.Cursor, page.Limit = first.Next, 60
	second := f.call(t, "inspect", page)
	if len(second.Sessions) != 60 || second.DirectoryDigest != first.DirectoryDigest || second.Next != key(118) || second.DirectoryWindow != nil {
		t.Fatal("continuation incompatible with initial digest")
	}
	activity := f.frame("activity_index", nil)
	index := f.relay(t, "inspect", activity)
	if index.ActivityDigest != first.ActivityDigest || index.Activities == nil || len(*index.Activities) != 100 || index.Next == "" {
		t.Fatal("initial activity index", index.Error)
	}
	activity.Cursor = index.Next
	tail := f.call(t, "inspect", activity)
	if tail.ActivityDigest != index.ActivityDigest || tail.Activities == nil || len(*tail.Activities) != 28 || tail.Next != "" ||
		(*tail.Activities)[0].ID <= index.Next || (*tail.Activities)[0].NotificationSession == "" {
		t.Fatal("wrong activity page or absent notification identity")
	}
	q.AfterDigest, q.DirectoryWindow, q.DirectoryMode = first.DirectoryDigest, 120, "ambient"
	unchanged := f.call(t, "inspect", q)
	if unchanged.DirectoryBase != q.AfterDigest || unchanged.ActivityBase != first.ActivityDigest || len(unchanged.Sessions) != 0 || *unchanged.DirectoryWindow != 120 || unchanged.Next != second.Next {
		t.Fatal("not a compact unchanged range", unchanged.Error)
	}
	q.Pair = f.pair[1].PairID
	if other := f.call(t, "inspect", q); other.DirectoryBase != "" || len(other.Sessions) != 60 || other.ActivityDigest == first.ActivityDigest {
		t.Fatal("a different Pair received another's baseline or notification route")
	}
	q.Pair, q.DirectoryMode = f.pair[0].PairID, "live"
	idx.Rows[key(120)].Session.Pinned = true
	idx.Rows[key(2)].Session.State = "working"
	idx.Rows[key(3)].Session.Archived = true
	idx.Rows[key(127)].Session.Unread = true // outside both windows
	save()
	delta := f.call(t, "inspect", q)
	if delta.DirectoryBase != first.DirectoryDigest || *delta.DirectoryWindow != 120 || len(delta.Sessions) != 3 || delta.Next != key(117) ||
		!slices.Equal(delta.RemovedIDs, []string{key(118)}) || *delta.RunningCount != 1 || delta.ActivityBase != index.ActivityDigest ||
		delta.Activities == nil || len(*delta.Activities) != 1 || (*delta.Activities)[0].ID != key(127) || !(*delta.Activities)[0].Unread ||
		!slices.Equal(delta.ActivityRemovedIDs, []string{key(3)}) {
		t.Fatal("delta omitted a move, archive or out-of-window activity change", delta.Error)
	}
	q.AfterDigest = digest("unknown")
	if reset := f.call(t, "inspect", q); reset.DirectoryBase != "" || len(reset.Sessions) != 60 || reset.DirectoryDigest != delta.DirectoryDigest || reset.ActivityDigest != delta.ActivityDigest {
		t.Fatal("missing snapshot fallback after eviction")
	}
}

func TestRuntimeWorkspaceStreamWindowAndHints(t *testing.T) {
	f := newWorkspaceFixture(t)
	path := f.claudeLog(t, "before")
	var frames []runtimeBusinessEnvelope
	h := newWorkspaceStreams(func(_ context.Context, raw []byte) error {
		var e runtimeBusinessEnvelope
		if err := json.Unmarshal(raw, &e); err != nil {
			return err
		}
		frames = append(frames, e)
		return nil
	}, &runtimeTraffic{})
	f.ctx = context.WithValue(f.ctx, workspaceStreamKey{}, h)
	q := f.frame("list", nil)
	q.DirectoryWindow, q.Stream, q.DirectoryMode = 60, true, "live"
	first := f.relay(t, "inspect", q)
	if !first.Stream || len(first.Sessions) != 1 || first.Sessions[0].LastMessagePreview != "before" {
		t.Fatal("initial stream", first.Error)
	}
	history := f.frame("history", &first.Sessions[0])
	history.Stream = true
	if !f.relay(t, "inspect", history).Stream {
		t.Fatal("no history stream")
	}
	slots := h.byPair[q.Pair]
	activity := f.frame("activity_index", nil)
	if got := f.relay(t, "inspect", activity); got.ActivityDigest != first.ActivityDigest || h.byPair[q.Pair] != slots {
		t.Fatal("activity disturbed a stream")
	}
	r := f.srv.runtime
	poll := func() map[runtimeChange]runtimeWatch {
		return runtimeWatches{}.poll(f.ctx, f.srv.store, digest(r.APIURL), r)
	}
	poll()
	f.appendStreamMessage(t, path, "after")
	old := slots.history.mark
	now := time.Now()
	h.clock = func() time.Time { return now }
	h.minute, h.count = now.Unix()/60, workspaceFramesPerMinute
	if changes := poll(); len(changes) != 1 || slots.history.mark != old || len(frames) != 0 {
		t.Fatal("throttled change was silent or advanced its watermark")
	}
	if len(poll()) != 0 {
		t.Fatal("repeated throttle hint")
	}
	h.count = 0
	poll()
	if len(frames) != 2 || frames[1].RequestID != slots.directory.envelope.RequestID {
		t.Fatal("recovery did not cover both subscriptions", len(frames))
	}
	body, _ := businessResultFixture(t, f.pair[0], &frames[1])
	var delta workspaceReceipt
	if !body.OK || json.Unmarshal(body.Result, &delta) != nil || delta.DirectoryBase != first.DirectoryDigest || delta.FrameSequence != 1 ||
		delta.ActivityBase != first.ActivityDigest || len(delta.Sessions) != 1 || delta.Sessions[0].LastMessagePreview != "after" || delta.Sessions[0].LastMessageRole != "assistant" {
		t.Fatal("stream did not deliver the complete directory delta")
	}
}

func TestAgentWorkspaceIncompleteDiscoveryRetainsPreview(t *testing.T) {
	f := newWorkspaceFixture(t)
	path := f.claudeLog(t, "Visible")
	q := f.frame("list", nil)
	first := f.call(t, "inspect", q).Sessions[0]
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	missing := f.call(t, "inspect", q)
	if len(missing.Sessions) != 1 || missing.Sessions[0].State != "unknown" || len(missing.Sessions[0].Actions) > 0 ||
		missing.Sessions[0].ID != first.ID || missing.Sessions[0].LastMessagePreview != "Visible" {
		t.Fatal("transient read removed or authorized a stale row")
	}
	action := f.frame("resume", &first)
	action.Text = "hello"
	if got := f.call(t, "send", action); got.State != "failed" {
		t.Fatal("accepted stale action")
	}
	if err = os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	recovered := f.call(t, "inspect", q)
	if len(recovered.Sessions) != 1 || recovered.Sessions[0].ID != first.ID || !slices.Contains(recovered.Sessions[0].Actions, "resume") {
		t.Fatal("row did not recover")
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := f.call(t, "inspect", q); len(got.Sessions) != 0 {
		t.Fatal("confirmed deletion retained")
	}
}

func TestAgentWorkspaceIncompleteDiscoveryIsScoped(t *testing.T) {
	f := newWorkspaceFixture(t)
	deleted := f.claudeLog(t, "removed")
	hidden := f.claudeLog(t, "kept")
	project := filepath.Join(filepath.Dir(filepath.Dir(hidden)), "unavailable")
	if err := os.Mkdir(project, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(hidden, filepath.Join(project, filepath.Base(hidden))); err != nil {
		t.Fatal(err)
	}
	q := f.frame("list", nil)
	if got := f.call(t, "inspect", q); len(got.Sessions) != 2 {
		t.Fatal("missing initial projects")
	}
	if err := os.Remove(deleted); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(project, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(project, 0700) })
	missing := f.call(t, "inspect", q)
	if len(missing.Sessions) != 1 || missing.Sessions[0].LastMessagePreview != "kept" ||
		missing.Sessions[0].State != "unknown" || len(missing.Sessions[0].Actions) != 0 {
		t.Fatal("unreadable project hid a confirmed deletion in another directory")
	}
	if err := os.Chmod(project, 0700); err != nil {
		t.Fatal(err)
	}
	got := f.call(t, "inspect", q)
	if len(got.Sessions) != 1 || got.Sessions[0].ID != missing.Sessions[0].ID || !slices.Contains(got.Sessions[0].Actions, "resume") {
		t.Fatal("repaired project did not recover")
	}
}

func TestAgentWorkspacePendingDiscoveryCapacity(t *testing.T) {
	idx := directoryIndexFixture(workspaceSessionCount)
	row := func(i int) *workspaceRow { return idx.Rows[digest(fmt.Sprint(i))] }
	// Each additional scan of a large store can displace an older log
	// from discovery. Keep only the most recent uncustomized pending rows.
	n := workspaceDiscoveryLimit
	for i := range n + 6 {
		row(i).Session.Source = "external"
		row(i).DiscoveryPending = true
	}
	row(n + 1).Name = "custom"
	row(n + 2).Session.Pinned = true
	row(n + 3).Session.Archived = true
	row(n + 4).Session.Muted = true
	row(n + 5).Active = "running"
	if !idx.trimPending(0) || len(idx.Rows) != workspaceSessionCount-1 || row(n) != nil {
		t.Fatal("pending discovery window kept an older row or lost user state")
	}
	if !idx.trimPending(2) || len(idx.Rows) != workspaceSessionCount-2 || row(n-1) != nil || row(n-2) == nil {
		t.Fatal("new conversations could not reclaim the oldest pending row")
	}
	if idx.trimPending(n+2) || len(idx.Rows) != workspaceSessionCount-n-1 {
		t.Fatal("reclaimed managed, customized or active sessions")
	}
}

func TestAgentWorkspaceFullIndexAdmitsNewDiscovery(t *testing.T) {
	f := newWorkspaceFixture(t)
	q := f.frame("list", nil)
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	idx.Rows = directoryIndexFixture(workspaceSessionCount).Rows
	pending := idx.Rows[digest("0")]
	pending.Session.Source, pending.Session.Agent = "external", "pi"
	pending.Session.State, pending.DiscoveryPending = "unknown", true
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	f.claudeLog(t, "new discovery")
	if got := f.call(t, "inspect", q); got.State != "completed" {
		t.Fatal("could not refresh a full directory", got.Error)
	}
	idx, err = f.srv.loadWorkspace(q)
	if err != nil || len(idx.Rows) != workspaceSessionCount || idx.Rows[pending.Session.ID] != nil {
		t.Fatal("pending row blocked fresh discovery", err)
	}
	for _, r := range idx.Rows {
		if r.Session.Source == "external" && r.Session.LastMessagePreview == "new discovery" {
			return
		}
	}
	t.Fatal("new discovery not admitted in the same scan")
}

func TestAgentWorkspaceDirectoryWireFields(t *testing.T) {
	f := newWorkspaceFixture(t)
	for _, suffix := range []string{
		`"action":"list","directory_window":0`,
		`"action":"list","directory_window":2049`,
		`"action":"list","after_digest":"` + digest("d") + `"`,
		`"action":"list","directory_window":60,"after_digest":"bad"`,
		`"action":"list","directory_window":60,"query":"term"`,
		`"action":"list","directory_window":60,"directory_mode":"picker"`,
		`"action":"list","directory_window":60,"cursor":"page"`,
		`"action":"activity_index","stream":true`,
		`"action":"activity_index","cursor":"bad"`,
	} {
		id, _ := json.Marshal(f.frame("list", nil).agentSessionID)
		if _, err := parseAgentWorkspace([]byte(strings.TrimSuffix(string(id), "}")+","+suffix+"}"), "inspect"); err == nil {
			t.Fatal("accepted", suffix)
		}
	}
}

func TestRuntimeWorkspaceStreamReceiptFence(t *testing.T) {
	h := newWorkspaceStreams(nil, &runtimeTraffic{})
	q := workspaceRequestFrame{Action: "list", Stream: true, DirectoryMode: "live"}
	q.Pair = "pair"
	for _, delivered := range []bool{false, true} {
		ctx, finish := h.begin(t.Context(), q.Pair)
		gate := &runtimeBusinessGate{Envelope: runtimeBusinessEnvelope{
			RequestID: newRuntimeUUID(), PairID: q.Pair, Capability: runtimeAgentWorkspace, Operation: "inspect",
		}, watchDigest: "snapshot"}
		ctx = context.WithValue(ctx, runtimeBusinessContextKey{}, gate)
		if !h.subscribe(ctx, q, workspaceReceipt{State: "completed", DirectoryDigest: digest("head")}) {
			t.Fatal("failed to admit stream")
		}
		h.poll(ctx, Store{}, "", runtimeRecord{}, func() workspaceFingerprints {
			t.Fatal("sampled before receipt write")
			return workspaceFingerprints{}
		})
		if !h.active() {
			t.Fatal("consumed pending lease")
		}
		finish(delivered)
		if h.active() != delivered || delivered && h.byPair[q.Pair].directory.starting {
			t.Fatal("wrong lease state after receipt write")
		}
	}
}

func TestRuntimeWorkspaceStreamFairBudget(t *testing.T) {
	f := newWorkspaceFixture(t)
	path := f.claudeLog(t, "ready")
	row := f.call(t, "inspect", f.frame("list", nil)).Sessions[0]
	var pairs []string
	h := newWorkspaceStreams(func(_ context.Context, raw []byte) error {
		var e runtimeBusinessEnvelope
		if err := json.Unmarshal(raw, &e); err != nil {
			return err
		}
		pairs = append(pairs, e.PairID)
		return nil
	}, &runtimeTraffic{})
	now := time.Unix(59, 0)
	h.clock = func() time.Time { return now }
	f.ctx = context.WithValue(f.ctx, workspaceStreamKey{}, h)
	for _, p := range f.pair {
		history := f.frame("history", &row)
		history.Stream, history.Pair = true, p.PairID
		if !f.relay(t, "inspect", history).Stream {
			t.Fatal("no history stream")
		}
	}
	r := f.srv.runtime
	poll := func() map[runtimeChange]runtimeWatch {
		return runtimeWatches{}.poll(f.ctx, f.srv.store, digest(r.APIURL), r)
	}
	poll()
	h.count = 108
	if h.available(now, false) || !h.available(now, true) {
		t.Fatal("important frame budget is not reserved")
	}
	for i := range 2 {
		h.count = workspaceFramesPerMinute - 1
		for _, slots := range h.byPair {
			slots.history.important = "previous role"
		}
		f.appendStreamMessage(t, path, fmt.Sprint("new text ", i))
		changes := poll()
		if len(pairs) != i+1 || h.count != workspaceFramesPerMinute || i == 0 && len(changes) != 1 {
			t.Fatal("incorrect frame or fallback hint budget", len(pairs), len(changes))
		}
	}
	if pairs[0] == pairs[1] {
		t.Fatal("one device starved the other")
	}
	now = now.Add(time.Second)
	if !h.available(now, false) || h.count != 0 {
		t.Fatal("budget did not reset")
	}
	h.count = 6
	if h.available(now, false) || !h.available(now, true) {
		t.Fatal("unbounded initial burst")
	}
}

func directoryIndexFixture(n int) workspaceIndex {
	idx := workspaceIndex{Rows: make(map[string]*workspaceRow, n)}
	for i := range n {
		id := digest(fmt.Sprint(i))
		w := workspaceSession{ID: id, Source: "managed", Agent: "claude", Updated: int64(1800000000 - i), State: "idle", Title: "Review pull request", Directory: "/project"}
		w.setPreview(workspacePreview{"The local checks passed.", "assistant", w.Updated})
		idx.Rows[id] = &workspaceRow{Session: w}
	}
	return idx
}

func TestAgentWorkspaceDirectoryOverflowAndRetention(t *testing.T) {
	f := newWorkspaceFixture(t)
	idx := directoryIndexFixture(1000)
	q := f.frame("list", nil)
	q.DirectoryWindow, q.Limit = 60, 60
	page := func() workspaceReceipt { return f.srv.workspaceSessionPage(f.ctx, idx, f.pair[0], q) }
	first := page()
	q.AfterDigest = first.DirectoryDigest
	for _, row := range idx.Rows {
		row.Session.Unread = true
	}
	for i := range 3 {
		// A stream may sample without delivering if the minute allowance is spent.
		idx.Rows[digest("0")].Session.Title = fmt.Sprint(i)
		out := page()
		if out.DirectoryBase != q.AfterDigest || out.ActivityBase != "" || out.ActivityDigest == first.ActivityDigest || out.Activities != nil {
			t.Fatal("oversized activity update displaced the directory base")
		}
	}
	q.DirectoryWindow = len(idx.Rows)
	if out := page(); out.DirectoryBase != "" || out.Next == "" || out.DirectoryWindow == nil || *out.DirectoryWindow != 60 {
		t.Fatal("oversized directory update did not reset to a complete first page")
	}
}

func TestAgentWorkspaceDirectoryPreviewFiltering(t *testing.T) {
	safe := "first paragraph"
	messages := []workspaceMessage{
		providerMsg("1", "user", 1, providerTextBlock("user", "earlier")),
		providerMsg("2", "assistant", 2, workspaceBlock{Kind: "text", Category: "reasoning", Text: "hidden"}, providerTextBlock("assistant", "\x1b[31m"+safe+"\x1b[0m\n\nnext")),
		providerMsg("3", "tool", 3, providerTextBlock("tool", "secret")),
	}
	if preview := latestWorkspacePreview("claude", messages); preview.text != safe || preview.role != "assistant" || preview.at != 2 {
		t.Fatal("tool, metadata or terminal controls reached a preview")
	}
	messages = append(messages, providerMsg("4", "assistant", 4, providerTextBlock("assistant", "<think>secret</think>")))
	if latestWorkspacePreview("claude", messages).text != "" {
		t.Fatal("selected private reasoning or stale text")
	}
	messages = append(messages, providerMsg("5", "user", 5, providerTextBlock("user", strings.Repeat("🙂", 500))))
	if text := latestWorkspacePreview("claude", messages).text; len([]rune(text)) != 120 || len(text) > 512 {
		t.Fatal("unbounded text")
	}
}

// One host tick projects one changed session for two independently paired
// devices. Measure public projection and JSON, excluding native I/O and WSS.
func BenchmarkWorkspaceDirectoryDelta(b *testing.B) {
	for _, n := range []int{100, 500, 2000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			idx := directoryIndexFixture(n)
			srv := &agentSessionService{}
			pairs := [2]Pair{testPair("installation", "https://api.example.org"), testPair("installation", "https://api.example.org")}
			pairs[1].PairID = randomID()
			var queries [2]workspaceRequestFrame
			var fullBytes, deltaBytes int
			for i, p := range pairs {
				q := workspaceRequestFrame{Action: "list", Limit: 60, DirectoryWindow: 60}
				q.agentSessionID = agentSessionID{1, p.APIURL, p.InstallationID, p.PairID, newRuntimeUUID()}
				head := srv.workspaceSessionPage(b.Context(), idx, p, q)
				raw, _ := json.Marshal(head)
				fullBytes += len(raw)
				q.AfterDigest = head.DirectoryDigest
				queries[i] = q
			}
			b.ReportAllocs()
			row := idx.Rows[digest("0")]
			for b.Loop() {
				row.Session.Updated++
				deltaBytes = 0
				for i, p := range pairs {
					q := queries[i]
					page := srv.workspaceSessionPage(b.Context(), idx, p, q)
					if page.DirectoryBase != q.AfterDigest || len(page.Sessions) != 1 || page.Activities == nil || len(*page.Activities) != 1 {
						b.Fatal("not incremental")
					}
					queries[i].AfterDigest = page.DirectoryDigest
					raw, _ := json.Marshal(page)
					deltaBytes += len(raw)
				}
			}
			b.ReportMetric(float64(fullBytes)/2, "head-B/pair")
			b.ReportMetric(float64(deltaBytes)/2, "delta-B/pair")
		})
	}
}
func TestRuntimeWorkspaceStreamUnrelatedTranscript(t *testing.T) {
	f := newWorkspaceFixture(t)
	chosen := f.claudeLog(t, "chosen")
	other := f.claudeLog(t, "other")
	h := newWorkspaceStreams(func(context.Context, []byte) error { return nil }, &runtimeTraffic{})
	f.ctx = context.WithValue(f.ctx, workspaceStreamKey{}, h)
	dir := f.frame("list", nil)
	dir.DirectoryWindow, dir.Stream = 60, true
	head := f.relay(t, "inspect", dir)
	idx := slices.IndexFunc(head.Sessions, func(w workspaceSession) bool { return w.LastMessagePreview == "chosen" })
	if idx < 0 {
		t.Fatal("missing preview")
	}
	history := f.frame("history", &head.Sessions[idx])
	history.Stream = true
	if !f.relay(t, "inspect", history).Stream {
		t.Fatal("missing history stream")
	}
	r := f.srv.runtime
	poll := func() { runtimeWatches{}.poll(f.ctx, f.srv.store, digest(r.APIURL), r) }
	poll()
	poll()
	before := f.srv.board.timelines.clock
	f.appendStreamMessage(t, other, "unrelated update")
	poll()
	poll()
	if before != f.srv.board.timelines.clock || h.byPair[dir.Pair].directory.frames != 1 {
		t.Fatal("unrelated file invalidated selected timeline or missed directory", before, f.srv.board.timelines.clock, h.byPair[dir.Pair].directory.frames)
	}
	f.appendStreamMessage(t, chosen, "selected update")
	poll()
	if before == f.srv.board.timelines.clock || h.byPair[dir.Pair].history.frames != 1 {
		t.Fatal("selected transcript update missed")
	}
}
func TestRuntimeWorkspaceStreamExtendedWindow(t *testing.T) {
	f := newWorkspaceFixture(t)
	q := f.frame("list", nil)
	q.DirectoryWindow, q.Limit, q.Stream, q.DirectoryMode = 120, 60, true, "ambient"
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	idx.Rows = directoryIndexFixture(150).Rows
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	var frames []runtimeBusinessEnvelope
	h := newWorkspaceStreams(func(_ context.Context, raw []byte) error {
		var e runtimeBusinessEnvelope
		if err := json.Unmarshal(raw, &e); err != nil {
			return err
		}
		frames = append(frames, e)
		return nil
	}, &runtimeTraffic{})
	f.ctx = context.WithValue(f.ctx, workspaceStreamKey{}, h)
	first := f.relay(t, "inspect", q)
	if first.Stream || len(first.Sessions) != 60 || first.Next == "" {
		t.Fatal("stream registered with an incomplete base")
	}
	page := f.frame("list", nil)
	page.DirectoryMode, page.Limit, page.Cursor = "ambient", 60, first.Next
	second := f.relay(t, "inspect", page)
	if len(second.Sessions) != 60 || second.DirectoryDigest != first.DirectoryDigest {
		t.Fatal("inconsistent continuation")
	}
	q.AfterDigest, q.Operation = first.DirectoryDigest, newRuntimeUUID()
	lease := f.relay(t, "inspect", q)
	if !lease.Stream || lease.DirectoryBase != first.DirectoryDigest || *lease.DirectoryWindow != 120 || lease.Next != second.Next {
		t.Fatal("could not extend an ambient subscription")
	}
	q.Operation, q.DirectoryMode = newRuntimeUUID(), "live"
	sub := f.relay(t, "inspect", q)
	if !sub.Stream || sub.DirectoryBase != q.AfterDigest || *sub.DirectoryWindow != 120 {
		t.Fatal("could not switch to live mode")
	}
	r := f.srv.runtime
	poll := func() { runtimeWatches{}.poll(f.ctx, f.srv.store, digest(r.APIURL), r) }
	poll()
	row := idx.Rows[digest("90")]
	row.Session.Unread = true
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	f.srv.board.generation.Add(1)
	poll()
	if len(frames) != 1 {
		t.Fatal("missing extended-window update", len(frames))
	}
	reply, _ := businessResultFixture(t, f.pair[0], &frames[0])
	var delta workspaceReceipt
	if !reply.OK || json.Unmarshal(reply.Result, &delta) != nil || delta.DirectoryBase != sub.DirectoryDigest || len(delta.Sessions) != 1 || delta.Sessions[0].ID != row.Session.ID || *delta.DirectoryWindow != 120 {
		t.Fatal("stream update omitted a row on the second page")
	}
	f.srv.board.directories.versions = nil // Eviction ends the lease at the next change.
	f.srv.board.generation.Add(1)
	poll()
	if len(frames) != 2 || h.active() {
		t.Fatal("invalid baseline retained")
	}
	reset, _ := businessResultFixture(t, f.pair[0], &frames[1])
	if reset.OK || reset.Error != "refresh_required" {
		t.Fatal("sent a truncated stream after eviction")
	}
}
