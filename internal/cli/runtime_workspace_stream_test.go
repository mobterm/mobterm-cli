package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRuntimeLanesReserveRecovery(t *testing.T) {
	var slots runtimeLanes
	for i, op := range []string{"inspect", "upload", "download"} {
		if got := slots.try(runtimeBulkOperation(runtimeAgentWorkspace, op)); got != i {
			t.Fatal("missing transfer capacity", op, got)
		}
	}
	if slots.try(runtimeBulkOperation(runtimeJobCapability, "page")) != -1 ||
		slots.try(runtimeBulkOperation(runtimeAgentWorkspace, "status")) != 3 ||
		slots.try(false) != -1 {
		t.Fatal("lost the recovery reservation or exceeded the cap")
	}
	slots.release(1)
	if slots.try(true) != 1 {
		t.Fatal("freed lane unavailable")
	}
	slots.release(3)
	for _, capability := range []string{runtimeInteractionV3, runtimeAgentWorkspace} {
		if slots.try(runtimeBulkOperation(capability, "send")) != 3 {
			t.Fatal("blocked approval", capability)
		}
		slots.release(3)
	}
}

func (f *workspaceFixture) appendStreamMessage(t *testing.T, path, message string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := json.NewEncoder(file).Encode(map[string]any{
		"sessionId": strings.TrimSuffix(filepath.Base(path), ".jsonl"), "cwd": f.dir, "type": "assistant", "uuid": newRuntimeUUID(),
		"message": map[string]any{"role": "assistant", "content": message},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRuntimeWorkspaceStream(t *testing.T) {
	f := newWorkspaceFixture(t)
	path := f.claudeLog(t, "Ready")
	list := f.relay(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 1 {
		t.Fatal("missing session")
	}
	q := f.frame("history", &list.Sessions[0])
	q.Stream = true
	if f.call(t, "inspect", q).Stream {
		t.Fatal("SSH opened a relay stream")
	}

	var frames []runtimeBusinessEnvelope
	traffic := &runtimeTraffic{}
	hub := newWorkspaceStreams(func(ctx context.Context, raw []byte) error {
		var e runtimeBusinessEnvelope
		if bytes.Contains(raw, []byte(q.SessionID)) || bytes.Contains(raw, []byte("synthetic message")) ||
			decodeQuickResultObject(raw, &e) != nil || e.Type != "workspace_stream" {
			t.Fatal("bad workspace stream envelope")
		}
		frames = append(frames, e)
		return nil
	}, traffic)
	f.ctx = context.WithValue(f.ctx, workspaceStreamKey{}, hub)
	in := make(chan runtimeWatch, 1)
	f.ctx = context.WithValue(f.ctx, runtimeWatchContextKey{}, runtimeWatchSink(in))
	first := f.relay(t, "inspect", q)
	if !first.Stream || len(in) != 0 || first.WorkspaceWatermark == nil || !hub.active() {
		t.Fatal("missing subscription or broad hint")
	}
	lease := hub.byPair[q.Pair]
	if lease == nil || lease.envelope.Ciphertext != "" {
		t.Fatal("kept a request payload")
	}
	r := f.srv.runtime
	key := digest(r.APIURL)
	poll := func() { runtimeWatches{}.poll(f.ctx, f.srv.store, key, r) }
	poll()
	f.srv.board.generation.Add(1)
	poll()
	if len(frames) != 0 {
		t.Fatal("unrelated update caused a frame")
	}
	f.appendStreamMessage(t, path, "synthetic message")
	poll()
	if len(frames) != 1 || frames[0].RequestID != lease.envelope.RequestID || frames[0].IssuedAt != lease.envelope.IssuedAt {
		t.Fatal("missing targeted update", len(frames))
	}
	body, _ := businessResultFixture(t, f.pair[0], &frames[0])
	var delta workspaceReceipt
	if !body.OK || json.Unmarshal(body.Result, &delta) != nil || !delta.Delta || delta.FrameSequence != 1 ||
		delta.Operation != q.Operation || delta.BaseSequence == nil || *delta.BaseSequence != first.Sequence || len(delta.Messages) != 1 {
		t.Fatal("invalid first delta", body.Error)
	}
	bad := frames[0]
	bad.Type = "business_receipt"
	secret, _ := decode64(f.pair[0].EncryptionKey, 32)
	if _, err := openRuntimeBusiness(secret, r.APIURL, bad); err == nil {
		t.Fatal("stream replayed as a receipt")
	}
	f.appendStreamMessage(t, path, "synthetic message")
	poll()
	if len(frames) != 2 || frames[0].Nonce == frames[1].Nonce {
		t.Fatal("missing second encrypted frame")
	}
	body, _ = businessResultFixture(t, f.pair[0], &frames[1])
	if !body.OK || json.Unmarshal(body.Result, &delta) != nil || delta.FrameSequence != 2 || *delta.BaseSequence != first.Sequence+1 {
		t.Fatal("second delta does not resume from last emitted position")
	}
	lease.mark.Epoch = newRuntimeUUID()
	f.appendStreamMessage(t, path, "synthetic message")
	poll()
	if len(frames) != 3 || hub.active() || traffic.snapshot().StreamFrames != 3 {
		t.Fatal("epoch change did not terminate the lease")
	}
	body, _ = businessResultFixture(t, f.pair[0], &frames[2])
	if body.OK || body.Error != "refresh_required" {
		t.Fatal("missing resync instruction")
	}

	q.Operation = newRuntimeUUID()
	if !f.relay(t, "inspect", q).Stream {
		t.Fatal("could not resubscribe")
	}
	lease = hub.byPair[q.Pair]
	q.Operation = newRuntimeUUID()
	if !f.relay(t, "inspect", q).Stream || hub.current(lease, false) {
		t.Fatal("superseded subscription survived")
	}
	hub.byPair[q.Pair].watch.expires = time.Now().Add(-time.Second)
	poll()
	if hub.active() {
		t.Fatal("expired subscription survived")
	}
	q.Operation = newRuntimeUUID()
	if !f.relay(t, "inspect", q).Stream {
		t.Fatal("expired lease blocked new subscription")
	}
	r.ManualStop = true
	if err := saveRuntimeRecord(f.srv.store, key, r); err != nil {
		t.Fatal(err)
	}
	f.appendStreamMessage(t, path, "synthetic message")
	poll()
	if hub.active() || len(frames) != 3 {
		t.Fatal("stopped daemon emitted data")
	}
}

func TestRuntimeWorkspaceStreamRequestScope(t *testing.T) {
	f := newWorkspaceFixture(t)
	for _, action := range []string{"list", "history", "providers"} {
		q := f.frame(action, nil)
		q.Stream = true
		if action == "history" {
			q.SessionID, q.Cursor = digest("session"), digest("older")
		}
		raw, _ := json.Marshal(q)
		if _, err := parseAgentWorkspace(raw, "inspect"); err == nil {
			t.Fatal("subscribed non-latest request", action)
		}
	}
}

func TestRuntimeWorkspaceStreamRestoresHistoryWithoutList(t *testing.T) {
	f := newWorkspaceFixture(t)
	path := f.claudeLog(t, "Before restart")
	list := f.relay(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 1 {
		t.Fatal("missing session")
	}
	// Keep the persisted index, but not the daemon's discovery cache. A
	// restored phone view goes straight to history with its saved ID.
	f.srv.board.files = nil
	var frames []runtimeBusinessEnvelope
	hub := newWorkspaceStreams(func(_ context.Context, raw []byte) error {
		var e runtimeBusinessEnvelope
		if err := json.Unmarshal(raw, &e); err != nil {
			t.Fatal(err)
		}
		frames = append(frames, e)
		return nil
	}, &runtimeTraffic{})
	f.ctx = context.WithValue(f.ctx, workspaceStreamKey{}, hub)
	q := f.frame("history", &list.Sessions[0])
	q.Stream = true
	if !f.relay(t, "inspect", q).Stream {
		t.Fatal("missing subscription")
	}
	r := f.srv.runtime
	poll := func() { runtimeWatches{}.poll(f.ctx, f.srv.store, digest(r.APIURL), r) }
	poll()
	// A separate list refresh can also omit the selected file from its
	// bounded set of the most recent transcripts.
	f.srv.board.observeNativeFiles(nil)
	poll()
	if len(frames) != 0 {
		t.Fatal("metadata alone emitted history")
	}
	f.appendStreamMessage(t, path, "After restart")
	poll()
	if len(frames) != 1 {
		t.Fatal("restored view missed the next update", len(frames))
	}
	reply, _ := businessResultFixture(t, f.pair[0], &frames[0])
	var out workspaceReceipt
	if !reply.OK || json.Unmarshal(reply.Result, &out) != nil || !out.Delta || len(out.Messages) != 1 || len(out.Messages[0].Blocks) != 1 ||
		out.Messages[0].Blocks[0].Text != "After restart" {
		t.Fatal("missing history delta")
	}

	// A concurrent slow read exhausts the sample budget. The phone must
	// learn that updates stopped instead of waiting for the lease to expire.
	_, release := f.srv.board.timelines.acquire(f.ctx, q.SessionID)
	defer release()
	f.appendStreamMessage(t, path, "During another history read")
	poll()
	if hub.active() || len(frames) != 2 {
		t.Fatal("slow sample silently ended stream", len(frames))
	}
	reply, _ = businessResultFixture(t, f.pair[0], &frames[1])
	if reply.OK || reply.Error != "refresh_required" {
		t.Fatal("missing resync instruction after slow sample")
	}
}

func TestRuntimeDirectoryCacheScope(t *testing.T) {
	cache := &runtimeDirectoryCache{}
	defer cache.close()
	scope := runtimeDirectoryScope{pair: "pair", epoch: "epoch", digest: "snapshot", grant: 2, credential: 1,
		target: workspaceQuery{Executable: "/opt/tool"}}
	data := make([]byte, workspacePageBytes+1)
	cache.put(scope, data)
	if len(cache.get(scope)) != len(data) {
		t.Fatal("lost continuation")
	}
	for _, mutate := range []func(*runtimeDirectoryScope){
		func(k *runtimeDirectoryScope) { k.pair = "other" }, func(k *runtimeDirectoryScope) { k.epoch = "new" },
		func(k *runtimeDirectoryScope) { k.grant++ }, func(k *runtimeDirectoryScope) { k.credential++ },
		func(k *runtimeDirectoryScope) { k.target.Executable = "/other/tool" }, func(k *runtimeDirectoryScope) { k.digest = "changed" },
		func(k *runtimeDirectoryScope) { k.selector.Socket = "other" },
	} {
		changed := scope
		mutate(&changed)
		if cache.get(changed) != nil {
			t.Fatal("cache crossed identity or selector")
		}
	}
	for i := 0; i < 10; i++ {
		key := scope
		key.grant += int64(i)
		cache.put(key, data)
	}
	if len(cache.entries) != runtimeDirectoryEntries {
		t.Fatal("unbounded snapshot cache")
	}
	cache.close()
	if len(cache.entries) != 0 {
		t.Fatal("reconnect retained directory data")
	}
}

func TestRuntimeWorkspaceStreamRevocation(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.claudeLog(t, "Review")
	list := f.relay(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 1 {
		t.Fatal("missing session")
	}
	s, r := f.srv.store, f.srv.runtime
	key := digest(r.APIURL)
	hub := newWorkspaceStreams(func(context.Context, []byte) error {
		t.Fatal("sent a frame after authority changed")
		return nil
	}, &runtimeTraffic{})
	f.ctx = context.WithValue(f.ctx, workspaceStreamKey{}, hub)
	for _, change := range []string{"restart", "credential", "generation", "revoked", "denied"} {
		t.Run(change, func(t *testing.T) {
			if err := saveRuntimeRecord(s, key, r); err != nil {
				t.Fatal(err)
			}
			q := f.frame("history", &list.Sessions[0])
			q.Stream = true
			if !f.relay(t, "inspect", q).Stream {
				t.Fatal("no initial lease")
			}
			current := r
			current.Grants = maps.Clone(r.Grants)
			g := current.Grants[q.Pair]
			switch change {
			case "restart":
				current.Epoch = newRuntimeUUID()
			case "credential":
				current.CredentialGeneration++
			case "generation":
				g.Generation++
				current.Grants[q.Pair] = g
			case "revoked":
				delete(current.Grants, q.Pair)
			case "denied":
				rows := accessRows{q.Pair: {Binding: accessBinding(f.pair[0]), Operation: randomID(), Revision: 1}}
				if err := s.writeJSON(accessFile, rows); err != nil {
					t.Fatal(err)
				}
			}
			if err := saveRuntimeRecord(s, key, current); err != nil {
				t.Fatal(err)
			}
			hub.poll(f.ctx, s, key, r, func() string {
				t.Fatal("sampled after invalidation")
				return ""
			})
			if hub.active() {
				t.Fatal("stale lease retained")
			}
		})
	}
}

func TestRuntimeWorkspaceStreamConnector(t *testing.T) {
	f := newWorkspaceFixture(t)
	path := f.claudeLog(t, "First")
	list := f.relay(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 1 {
		t.Fatal("missing session")
	}
	q := f.frame("history", &list.Sessions[0])
	q.Stream = true
	r := f.srv.runtime
	request := watchRequest(t, r, f.pair[0], runtimeAgentWorkspace, "inspect", q)
	next := watchConnectorContext(t, f.ctx, replyFixture{s: f.srv.store, api: f.api, pairs: f.pair[:]}, r, request, false, 2)
	var frame runtimeBusinessEnvelope
	if decodeQuickResultObject(next(), &frame) != nil || frame.Type != "business_receipt" {
		t.Fatal("missing initial receipt")
	}
	initial, _ := businessResultFixture(t, f.pair[0], &frame)
	var out workspaceReceipt
	if !initial.OK || json.Unmarshal(initial.Result, &out) != nil || !out.Stream {
		t.Fatal("no initial stream echo")
	}
	f.appendStreamMessage(t, path, "Second")
	if decodeQuickResultObject(next(), &frame) != nil || frame.Type != "workspace_stream" || frame.RequestID != request.RequestID {
		t.Fatal("missing stream response on connector")
	}
	delta, _ := businessResultFixture(t, f.pair[0], &frame)
	if !delta.OK || json.Unmarshal(delta.Result, &out) != nil || !out.Delta || out.FrameSequence != 1 || len(out.Messages) != 1 {
		t.Fatal("stream response did not include the new row")
	}
}
