package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRuntimeQuickStreamWSS(t *testing.T) {
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeExecuteCapability, runtimeJobCapability})
	grant := r.Grants[p.PairID]
	grant.Confirmed = true
	r.Grants[p.PairID] = grant
	if err := saveRuntimeRecord(fx.s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	q := quickV3(p, 937, `while [ ! -f emit ]; do sleep 0.05; done
 printf '%05000d' 77 >&2
 while [ ! -f finish ]; do sleep 0.05; done`, "foreground", dir)
	q.TimeoutSeconds = 40
	q.RequestDigest = q.digest()
	finish := func() {
		if err := os.WriteFile(filepath.Join(dir, "finish"), nil, 0600); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() {
		_ = os.WriteFile(filepath.Join(dir, "emit"), nil, 0600)
		finish()
	})
	connect := func(e runtimeBusinessEnvelope, dst any) func() []byte {
		t.Helper()
		next := watchConnectorWithStream(t, fx, r, e, true, 2)
		var response runtimeBusinessEnvelope
		if json.Unmarshal(next(), &response) != nil || response.RequestID != e.RequestID {
			t.Fatal("missing business receipt")
		}
		reply, _ := businessResultFixture(t, p, &response)
		if !reply.OK || json.Unmarshal(reply.Result, dst) != nil {
			t.Fatal("stream request failed", reply.Error)
		}
		return next
	}
	var ack struct {
		quickJobReply
		PageStream bool `json:"page_stream"`
	}
	connect(watchRequest(t, r, p, q.capability(), "send", quickRelayFrame(t, q)), &ack)
	if ack.State != "accepted" || !ack.PageStream {
		t.Fatal("stream negotiation absent")
	}
	frame := map[string]any{"identity": q.quickResultIdentity, "result_key": q.ResultKey, "offset": 0, "max_bytes": 4096, "tail": true, "stream_frames": 1}
	request := watchRequest(t, r, p, runtimeJobCapability, "page", frame)
	var page struct {
		Receipt quickJobReply `json:"receipt"`
		Error   string        `json:"error"`
	}
	next := connect(request, &page)
	if page.Receipt.State != "running" {
		t.Fatal("missing running result", page.Error)
	}
	if err := os.WriteFile(filepath.Join(dir, "emit"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	raw := next()
	var pushed quickStreamFrame
	if len(raw) > 12288 || decodeQuickResultObject(raw, &pushed) != nil || pushed.V != 1 || pushed.Type != "quick_stream" ||
		pushed.Pair != p.PairID || pushed.Generation != grant.Generation || pushed.RequestID != request.RequestID ||
		bytes.Contains(raw, []byte(q.JobID)) || bytes.Contains(raw, []byte(q.ResultKey)) {
		t.Fatal("unexpected stream frame")
	}
	sample := openQuickProgress(t, q, quickResultReceipt{q.quickResultIdentity, pushed.OccurredAt, pushed.Nonce, pushed.Ciphertext})
	if sample.BytesSeen != 5000 || !sample.Truncated || !bytes.HasSuffix(sample.Output, []byte("77")) ||
		!bytes.Equal(sample.StderrMask, bytes.Repeat([]byte{255}, 512)) {
		t.Fatal("invalid encrypted live tail")
	}
	finish()
	if end := waitQuickJob(t, fx.s, q); end.State != "succeeded" {
		t.Fatal("unexpected final state", end.State)
	}
}

func TestRuntimeQuickStreamTailFollowCancel(t *testing.T) {
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeExecuteCapability, runtimeJobCapability})
	grant := r.Grants[p.PairID]
	grant.Confirmed = true
	r.Grants[p.PairID] = grant
	if err := saveRuntimeRecord(fx.s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	log, err := os.OpenFile(filepath.Join(dir, "fixture.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	var expected []byte
	appendLog := func(chunk []byte) {
		t.Helper()
		if _, err := log.Write(chunk); err != nil {
			t.Fatal(err)
		}
		expected = append(expected, chunk...)
	}
	appendLog([]byte("ready\n"))
	// exec keeps the recorded child identity on the actual follower.
	q := quickV3(p, 939, "exec tail -f fixture.log", "foreground", dir)
	q.TimeoutSeconds = 45
	q.RequestDigest = q.digest()
	call := runtimeEventCaller(t, fx, r)
	if reply := call(q.capability(), "send", quickRelayFrame(t, q)); !reply.OK {
		t.Fatal("tail submission failed", reply.Error)
	}
	cancelSent := false
	defer func() {
		// Stop only this fixture's job if an assertion failed before cancel.
		if !cancelSent {
			_, _ = quickStatus(t.Context(), fx.s, q.quickResultIdentity, true)
		}
	}()
	original, err := getQuickJob(fx.s, q.quickResultIdentity)
	if err != nil || original.State != "running" || !sameQuickProcess(original.Child, original.ChildBirth) {
		t.Fatal("no original follower", err)
	}
	secret, _ := decode64(q.ResultKey, 32)
	waitForLog := func() {
		t.Helper()
		for until := time.Now().Add(4 * time.Second); time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
			if page, err := readQuickLivePage(t.Context(), original, secret, int64(len(expected))); err == nil && page.Seen == int64(len(expected)) {
				return
			}
		}
		t.Fatal("tail did not consume the fixture log")
	}
	waitForLog()
	frame := map[string]any{"identity": q.quickResultIdentity, "result_key": q.ResultKey, "offset": 0, "max_bytes": 4096, "tail": true, "stream_frames": 2}
	request := watchRequest(t, r, p, runtimeJobCapability, "page", frame)
	next := watchConnectorWithStream(t, fx, r, request, true, 4)
	var envelope runtimeBusinessEnvelope
	if json.Unmarshal(next(), &envelope) != nil || envelope.RequestID != request.RequestID {
		t.Fatal("missing stream page")
	}
	reply, _ := businessResultFixture(t, p, &envelope)
	var page struct {
		quickPage
		Receipt   quickJobReply `json:"receipt"`
		Truncated bool          `json:"truncated"`
	}
	if !reply.OK || json.Unmarshal(reply.Result, &page) != nil || page.Receipt.State != "running" || !bytes.Equal(page.Output, expected) {
		t.Fatal("wrong initial tail page", reply.Error)
	}
	var first time.Time
	for i := range 2 {
		appendLog(bytes.Repeat([]byte{byte('A' + i), ' ', 'x', '\n'}, 24<<10))
		raw := next()
		if i == 0 {
			first = time.Now()
		} else if time.Since(first) < 1500*time.Millisecond {
			t.Fatal("log bursts exceeded the two-second sampling cadence")
		}
		var frame quickStreamFrame
		if len(raw) > 12288 || decodeQuickResultObject(raw, &frame) != nil || frame.Type != "quick_stream" || frame.RequestID != request.RequestID {
			t.Fatal("unexpected follower event")
		}
		sample := openQuickProgress(t, q, quickResultReceipt{q.quickResultIdentity, frame.OccurredAt, frame.Nonce, frame.Ciphertext})
		if sample.BytesSeen != int64(len(expected)) || !sample.Truncated || !bytes.Equal(sample.Output, expected[len(expected)-4096:]) {
			t.Fatal("wrong rolling tail", sample.BytesSeen, len(expected))
		}
	}
	// Exhaust the two-frame subscription, then let another sample interval
	// pass. The final record must remain readable without a third push.
	appendLog([]byte("last line before cancellation\n"))
	waitForLog()
	time.Sleep(2200 * time.Millisecond)
	lookup := runtimeJobLookup{Identity: q.quickResultIdentity, ResultKey: q.ResultKey}
	cancelSent = true
	if reply := call(runtimeJobCapability, "cancel", lookup); !reply.OK {
		t.Fatal("cancel failed", reply.Error)
	}
	var event runtimeChange
	if decodeQuickResultObject(next(), &event) != nil || event != (runtimeChange{1, "changed", "jobs", p.PairID, grant.Generation}) {
		t.Fatal("unexpected frame after budget exhaustion")
	}
	end := waitQuickJob(t, fx.s, q)
	if end.State != "stopped" || end.LeaseUntil != 0 || !goneQuickProcess(original.Child, original.ChildBirth) {
		t.Fatal("original follower was not reaped", end.State)
	}
	status := call(runtimeJobCapability, "status", lookup)
	var verified struct {
		Receipt quickJobReply `json:"receipt"`
	}
	if !status.OK || json.Unmarshal(status.Result, &verified) != nil || verified.Receipt.State != "stopped" || verified.Receipt.quickResultIdentity != q.quickResultIdentity {
		t.Fatal("missing authenticated stop confirmation", status.Error)
	}
	delete(frame, "stream_frames")
	final := call(runtimeJobCapability, "page", frame)
	if !final.OK || json.Unmarshal(final.Result, &page) != nil || page.Receipt.State != "stopped" || !page.Truncated ||
		page.Seen != int64(len(expected)) || page.Offset != page.Seen-4096 || !bytes.Equal(page.Output, expected[len(expected)-4096:]) {
		t.Fatal("missing archived output after stop", final.Error)
	}
}

func TestRuntimeQuickStreamWatch(t *testing.T) {
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeJobCapability})
	key := digest(r.APIURL)
	q := quickV3(p, 938, "true", "foreground", "")
	birth, err := processIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	row := quickJobRecord{
		quickJobReply: quickJobReply{quickResultIdentity: q.quickResultIdentity, State: "running", StartedAt: time.Now().Unix()},
		Owner:         os.Getuid(), RuntimePairID: p.PairID, SubmitProtocol: 3, Worker: os.Getpid(), WorkerBirth: birth,
		KeyDigest: digest(q.ResultKey), LeaseUntil: time.Now().Unix() + 10,
	}
	if err := row.save(fx.s); err != nil {
		t.Fatal(err)
	}
	secret, _ := decode64(q.ResultKey, 32)
	tail := &quickOutputTail{history: new(quickHistory)}
	stop := serveQuickProgress(row, secret, tail)
	defer stop()
	out := quickStreamWriter{tail: tail}
	var frames []quickStreamFrame
	streams := &runtimeQuickStreams{write: func(_ context.Context, raw []byte) error {
		var frame quickStreamFrame
		if decodeQuickResultObject(raw, &frame) != nil {
			t.Fatal("invalid frame")
		}
		frames = append(frames, frame)
		return nil
	}}
	in := make(chan runtimeWatch, 1)
	ctx := context.WithValue(t.Context(), quickStreamContextKey{}, streams)
	ctx = context.WithValue(ctx, runtimeWatchContextKey{}, runtimeWatchSink(in))
	ws := runtimeWatches{}
	subscribe := func(limit, count int) runtimeWatch {
		t.Helper()
		live, ok := readQuickProgress(ctx, row)
		if !ok {
			t.Fatal("no current sample")
		}
		e := runtimeBusinessEnvelope{GrantGeneration: 1, RequestID: newRuntimeUUID(), StopGeneration: r.Generation}
		g := &runtimeBusinessGate{Pair: p, Envelope: e, watchDigest: "running:" + live.Nonce}
		req := runtimeBusinessRequest{Capability: runtimeJobCapability, Operation: "page",
			jobLookup: &runtimeJobLookup{q.quickResultIdentity, q.ResultKey},
			jobPage:   quickPageRequest{maxBytes: limit, tail: count > 0, streamFrames: count}}
		registerRuntimeWatch(context.WithValue(ctx, runtimeBusinessContextKey{}, g), req, map[string]any{"receipt": row.quickJobReply})
		w := <-in
		ws.add(w)
		return w
	}
	poll := func() int {
		for id, w := range ws {
			w.next = time.Time{}
			ws[id] = w
		}
		return len(ws.poll(ctx, fx.s, key, r))
	}
	first := subscribe(4096, 1)
	if poll() != 0 || len(frames) != 0 {
		t.Fatal("unchanged output pushed")
	}
	_, _ = out.Write([]byte("changed"))
	time.Sleep(300 * time.Millisecond)
	if poll() != 0 || len(frames) != 1 || frames[0].RequestID != first.streamRequest {
		t.Fatal("expected one push without a redundant hint")
	}
	if current, err := getQuickJob(fx.s, q.quickResultIdentity); err != nil || current.LeaseUntil != row.LeaseUntil {
		t.Fatal("push renewed execution lease")
	}
	_, _ = out.Write([]byte("another"))
	time.Sleep(300 * time.Millisecond)
	if poll() != 0 || len(frames) != 1 || streams.allowed(first, false) {
		t.Fatal("exhausted subscription still pushed")
	}
	second := subscribe(4096, 8)
	third := subscribe(4096, 2)
	if streams.allowed(second, false) || !streams.allowed(third, false) {
		t.Fatal("new subscription failed to replace old request")
	}
	lease := streams.active[q.quickResultIdentity]
	if lease.until.After(time.Now().Add(20 * time.Second)) {
		t.Fatal("stream lifetime too long")
	}
	lease.until = time.Now().Add(-time.Second)
	streams.active[q.quickResultIdentity] = lease
	if streams.allowed(third, false) || poll() != 0 || len(frames) != 1 {
		t.Fatal("expired stream pushed")
	}
	for _, limit := range []int{0, 1024} {
		prior := subscribe(4096, 1)
		replacement := subscribe(limit, 0)
		if streams.allowed(prior, false) || replacement.streamRequest != "" {
			t.Fatal("ordinary page failed to cancel subscription")
		}
	}
	w := subscribe(4096, 2)
	live, _ := readQuickProgress(ctx, row)
	grant := r.Grants[p.PairID]
	grant.Generation++
	r.Grants[p.PairID] = grant
	if err := saveRuntimeRecord(fx.s, key, r); err != nil {
		t.Fatal(err)
	}
	streams.push(ctx, fx.s, key, r, w, live)
	if len(frames) != 1 || poll() != 0 || len(ws) != 0 {
		t.Fatal("revoked grant retained a subscription")
	}
	grant.Generation--
	r.Grants[p.PairID] = grant
	if err := saveRuntimeRecord(fx.s, key, r); err != nil {
		t.Fatal(err)
	}
	subscribe(4096, 1)
	row.State = "succeeded"
	if err := row.save(fx.s); err != nil {
		t.Fatal(err)
	}
	if poll() != 1 || len(frames) != 1 || len(ws) != 0 {
		t.Fatal("terminal hint missing")
	}
}
