package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type workspaceFixture struct {
	ctx    context.Context
	api    API
	srv    *agentSessionService
	dir    string
	pair   [2]Pair
	grants atomic.Int64
	denied atomic.Bool
}

func newWorkspaceFixture(t *testing.T) *workspaceFixture {
	return workspaceFixtureWithGrants(t, []string{runtimeAgentWorkspace})
}

func newWorkspaceFixtureWithDirectory(t *testing.T) *workspaceFixture {
	return workspaceFixtureWithGrants(t, []string{runtimeAgentWorkspace, runtimeWorkspaceCapability})
}

func workspaceFixtureWithGrants(t *testing.T, capabilities []string) *workspaceFixture {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("unprivileged runtime only")
	}
	s := testStore(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"HOME":                root,
		"CLAUDE_CONFIG_DIR":   filepath.Join(root, ".claude"),
		"CODEX_HOME":          filepath.Join(root, ".codex"),
		"PI_CODING_AGENT_DIR": filepath.Join(root, ".pi", "agent"),
		"XDG_DATA_HOME":       filepath.Join(root, ".local", "share"),
		"OPENCODE_DB":         filepath.Join(root, ".local", "share", "opencode", "opencode.db"),
		"PATH":                root + ":/usr/bin:/bin", "TMUX": "", "TMUX_PANE": "", "HERDR_PANE_ID": "",
	} {
		t.Setenv(k, v)
	}
	f := &workspaceFixture{dir: root}
	f.pair[0] = testPair(id, "https://api.example.org")
	f.pair[1] = f.pair[0]
	f.pair[1].PairID = randomID()
	for _, p := range f.pair {
		if err = s.savePair(t.Context(), p); err != nil {
			t.Fatal(err)
		}
	}
	f.api = API{Client: &http.Client{Transport: releaseTransport(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/capabilities") {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		return &http.Response{StatusCode: 404, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}}
	fx := replyFixture{s: s, api: f.api, pairs: f.pair[:]}
	r := businessRuntimeFixture(t, fx, capabilities)
	for _, p := range f.pair {
		g := r.Grants[p.PairID]
		g.Confirmed = true
		r.Grants[p.PairID] = g
	}
	if err = saveRuntimeRecord(s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	base := f.api.Client.Transport
	f.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/grants/") {
			if req.URL.Query().Get("purpose") != "agent-workspace" || req.Method != "GET" {
				t.Error("wrong workspace authority")
			}
			f.grants.Add(1)
			if f.denied.Load() {
				return &http.Response{StatusCode: 403, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("{}"))}, nil
			}
		}
		return base.RoundTrip(req)
	})
	ctx, cancel := context.WithCancel(t.Context())
	f.srv = &agentSessionService{ctx: ctx, store: s, runtime: r}
	f.ctx = context.WithValue(ctx, sessionServiceKey{}, f.srv)
	t.Cleanup(func() { cancel(); f.srv.jobs.Wait() })
	return f
}

func (f *workspaceFixture) frame(action string, session *workspaceSession) workspaceRequestFrame {
	p := f.pair[0]
	q := workspaceRequestFrame{agentSessionID: agentSessionID{1, p.APIURL, p.InstallationID, p.PairID, newRuntimeUUID()}, Action: action}
	if session != nil {
		q.SessionID, q.Revision = session.ID, session.Revision
	}
	return q
}

func (f *workspaceFixture) call(t *testing.T, op string, q workspaceRequestFrame) workspaceReceipt {
	t.Helper()
	b, _ := json.Marshal(q)
	frame, err := parseAgentWorkspace(b, op)
	if err != nil {
		t.Fatal(op, q.Action, err)
	}
	out, err := runAgentWorkspace(f.ctx, f.srv.store, f.api, op, frame)
	if err != nil {
		t.Fatal(op, q.Action, err)
	}
	if out.agentSessionID != q.agentSessionID {
		t.Fatal("receipt identity changed")
	}
	return out
}

func (f *workspaceFixture) relay(t *testing.T, op string, q workspaceRequestFrame) workspaceReceipt {
	t.Helper()
	p := f.pair[0]
	if p.PairID != q.Pair {
		p = f.pair[1]
	}
	r := f.srv.runtime
	req := watchRequest(t, r, p, runtimeAgentWorkspace, op, q)
	raw, _ := json.Marshal(req)
	ctx := f.ctx
	if hub, ok := ctx.Value(workspaceStreamKey{}).(*workspaceStreams); ok && op == "inspect" {
		var finish func(bool)
		ctx, finish = hub.begin(ctx, req.PairID)
		defer finish(true)
	}
	receipt, err := handleRuntimeBusiness(ctx, f.srv.store, digest(r.APIURL), r, f.api, raw)
	if err != nil {
		t.Fatal(op, q.Action, err)
	}
	result, _ := businessResultFixture(t, p, receipt)
	var out workspaceReceipt
	if !result.OK || json.Unmarshal(result.Result, &out) != nil || out.agentSessionID != q.agentSessionID {
		t.Fatal("invalid workspace receipt", result.Error)
	}
	return out
}

func (f *workspaceFixture) claudeLog(t *testing.T, content any) string {
	t.Helper()
	dir := filepath.Join(f.dir, ".claude", "projects", "demo")
	if os.MkdirAll(dir, 0700) != nil {
		t.Fatal("cannot create fixture directory")
	}
	id := newRuntimeUUID()
	var lines bytes.Buffer
	for _, v := range []struct {
		role    string
		content any
	}{{"user", "prepare this project"}, {"assistant", content}} {
		if e := json.NewEncoder(&lines).Encode(map[string]any{"sessionId": id, "cwd": f.dir, "type": v.role, "uuid": newRuntimeUUID(), "message": map[string]any{"role": v.role, "content": v.content}}); e != nil {
			t.Fatal(e)
		}
	}
	path := filepath.Join(dir, id+".jsonl")
	if os.WriteFile(path, lines.Bytes(), 0600) != nil {
		t.Fatal("cannot write fixture")
	}
	return path
}

func TestAgentWorkspaceRelayDiscoveryHistoryAndMutations(t *testing.T) {
	f := newWorkspaceFixture(t)
	path := f.claudeLog(t, strings.Repeat("修复 <&> ", 13000)+"NeedleInsideHistory")
	out := f.relay(t, "inspect", f.frame("list", nil))
	if f.grants.Load() != 1 || out.State != "completed" || len(out.Sessions) != 1 {
		t.Fatal(out.State, out.Error, len(out.Sessions), f.grants.Load())
	}
	w := out.Sessions[0]
	if w.Source != "external" || w.Agent != "claude" || w.Directory != f.dir || !slices.Contains(w.Actions, "resume") || w.NotificationSession == "" {
		t.Fatal("invalid discovery", w)
	}
	resolve := f.frame("resolve", nil)
	resolve.Agent, resolve.NotificationSession = w.Agent, w.NotificationSession
	if opened := f.relay(t, "inspect", resolve); opened.Session == nil || opened.Session.ID != w.ID {
		t.Fatal("resolve failed", opened.Error)
	}
	resolve.Pair = f.pair[1].PairID
	if opened := f.call(t, "inspect", resolve); opened.Session != nil || opened.Error != "session_unavailable" {
		t.Fatal("cross-Pair notification resolution")
	}
	encoded, _ := json.Marshal(out)
	if bytes.Contains(encoded, []byte(filepath.Base(path))) || strings.Contains(string(encoded), "native_id") || strings.Contains(string(encoded), "storage") {
		t.Fatal("native identity exposed")
	}
	q := f.frame("list", nil)
	q.Query = "needleinsidehistory"
	if got := f.relay(t, "inspect", q); len(got.Sessions) != 1 {
		t.Fatal("history search failed", got.Error)
	}
	q.Query = "absent"
	if got := f.call(t, "inspect", q); len(got.Sessions) != 0 {
		t.Fatal("unexpected match")
	}
	q = f.frame("history", &w)
	q.Limit = 2
	var all []workspaceMessage
	for {
		page := f.relay(t, "inspect", q)
		if page.State != "completed" || len(page.Messages) > 2 || page.Session == nil {
			t.Fatal("bad page", page.State, page.Error)
		}
		all = append(page.Messages, all...)
		if page.Next == "" {
			break
		}
		if len(all) > 50 || page.Next == q.Cursor {
			t.Fatal("unstable pagination")
		}
		q.Cursor, q.Operation = page.Next, newRuntimeUUID()
	}
	var text strings.Builder
	for _, m := range all {
		if m.Role == "assistant" {
			for _, b := range m.Blocks {
				text.WriteString(b.Text)
			}
		}
	}
	if len(all) < 3 || all[0].Role != "user" || text.String() != strings.Repeat("修复 <&> ", 13000)+"NeedleInsideHistory" {
		t.Fatal("history lost data", len(all), text.Len())
	}
	rename := f.frame("rename", &w)
	rename.Title = "Continuous review"
	first := f.relay(t, "send", rename)
	if first.State != "completed" || first.Session == nil || first.Session.Title != rename.Title || first.Session.Revision == w.Revision {
		t.Fatal("rename", first.Error)
	}
	if retry := f.call(t, "send", rename); retry.State != "completed" || retry.Session.Revision != first.Session.Revision {
		t.Fatal("transport retry mutated state")
	}
	changed := rename
	changed.Title = "wrong"
	if got := f.call(t, "send", changed); got.Error != "operation_conflict" {
		t.Fatal("changed operation replay", got.Error)
	}
	if got := f.call(t, "send", f.frame("close", &w)); got.Error != "session_changed" {
		t.Fatal("stale revision accepted", got.Error)
	}
	recovery := workspaceRequestFrame{agentSessionID: rename.agentSessionID}
	if got := f.relay(t, "status", recovery); got.State != "completed" || got.Session.Title != rename.Title {
		t.Fatal("operation lost", got.Error)
	}
	recovery.Pair = f.pair[1].PairID
	if got := f.call(t, "status", recovery); got.Error != "operation_conflict" {
		t.Fatal("Pair crossed status boundary", got.Error)
	}
	read := f.frame("list", nil)
	read.Pair = f.pair[1].PairID
	if got := f.call(t, "inspect", read); len(got.Sessions) != 1 || got.Sessions[0].Title != rename.Title || got.Sessions[0].NotificationSession == w.NotificationSession {
		t.Fatal("cross-device sync failed", got.Error)
	}
}

func TestAgentWorkspaceReadRevisionTracksSameTurnOutput(t *testing.T) {
	f := newWorkspaceFixture(t)
	enabled := true
	thread := workspaceThread{ID: newRuntimeUUID(), Cwd: f.dir, UpdatedAt: 10, CanAcceptDirectInput: &enabled}
	thread.Status.Type = "active"
	turn := workspaceTurn{ID: "turn1", Status: "inProgress"}
	provider := &workspaceCodex{codexRPC: &codexRPC{peerBirth: "owner"}}
	row := &workspaceRow{}
	id := digest("active-codex")
	row.setExternal(id, thread.row(provider, turn))
	row.Session.Unread = true
	first := row.public(f.pair[0])
	if !first.TextOnly || !bodyHashPattern.MatchString(first.ReadRevision) || first.ReadRevision == first.Revision {
		t.Fatal("expected an independent read revision for the running turn")
	}
	thread.UpdatedAt++
	row.setExternal(id, thread.row(provider, turn))
	next := row.public(f.pair[0])
	if next.Revision != first.Revision || next.ReadRevision == first.ReadRevision {
		t.Fatal("same-turn output must invalidate only the read revision")
	}
	idx, err := f.srv.loadWorkspace(f.frame("list", nil))
	if err != nil {
		t.Fatal(err)
	}
	idx.Rows[id] = row
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}

	stale := f.frame("read", &first)
	stale.Enabled, stale.Revision = &enabled, first.ReadRevision
	if got := f.call(t, "send", stale); got.Error != "session_changed" {
		t.Fatal("accepted a stale read marker", got.Error)
	}
	pin := f.frame("pin", &next)
	pin.Enabled, pin.Revision = &enabled, next.ReadRevision
	if got := f.call(t, "send", pin); got.Error != "session_changed" {
		t.Fatal("accepted a read revision for a different action", got.Error)
	}
	read := f.frame("read", &next)
	read.Enabled, read.Revision = &enabled, next.ReadRevision
	receipt := f.relay(t, "send", read)
	if receipt.State != "completed" || receipt.Session == nil || receipt.Session.Unread ||
		!bodyHashPattern.MatchString(receipt.Session.ReadRevision) || receipt.Session.ReadRevision == next.ReadRevision {
		t.Fatal("read did not return a fresh marker", receipt.Error)
	}
	legacy := f.frame("read", receipt.Session)
	legacy.Enabled = new(false)
	if got := f.call(t, "send", legacy); got.State != "completed" || got.Session == nil || !got.Session.Unread {
		t.Fatal("legacy client could not mark unread", got.Error)
	}
}

func TestAgentWorkspaceMediaUploadDownload(t *testing.T) {
	f := newWorkspaceFixture(t)
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 52, 33))); err != nil {
		t.Fatal(err)
	}
	data.Write(bytes.Repeat([]byte("a"), workspaceChunk*2+32))
	imageData := data.Bytes()
	f.claudeLog(t, []any{map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": base64.StdEncoding.EncodeToString(imageData)}}})
	f.claudeLog(t, "second")
	list := f.call(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 2 {
		t.Fatal("discovery", len(list.Sessions), list.Error)
	}
	var w, other workspaceSession
	var imageBlock workspaceBlock
	for i, row := range list.Sessions {
		history := f.relay(t, "inspect", f.frame("history", &row))
		for _, m := range history.Messages {
			if m.Role == "assistant" && m.Blocks[0].Kind == "image" {
				imageBlock = m.Blocks[0]
				w, other = row, list.Sessions[1-i]
			}
		}
	}
	if imageBlock.Attachment == "" || imageBlock.Width != 52 || imageBlock.Height != 33 {
		t.Fatal("bad image metadata", imageBlock)
	}
	q := f.frame("attachment", &w)
	q.AttachmentID = imageBlock.Attachment
	var received []byte
	for len(received) < len(imageData) {
		q.Operation, q.Offset = newRuntimeUUID(), int64(len(received))
		got := f.relay(t, "download", q)
		chunk, e := base64.StdEncoding.DecodeString(got.Data)
		if got.State != "completed" || got.Offset != q.Offset || got.Bytes != int64(len(imageData)) || len(chunk) == 0 || len(chunk) > workspaceChunk || e != nil {
			t.Fatal("invalid chunk", got.State, got.Error)
		}
		received = append(received, chunk...)
		if len(received) == len(imageData) {
			header, err := base64.StdEncoding.DecodeString(got.BlobHeader)
			if err != nil || digest(string(header)+"\x00"+nativeDigest(received)) != q.AttachmentID {
				t.Fatal("download identity mismatch")
			}
		}
	}
	if !bytes.Equal(received, imageData) {
		t.Fatal("image changed in transit")
	}
	q.SessionID = other.ID
	if got := f.call(t, "download", q); got.Error != "attachment_unavailable" {
		t.Fatal("cross-session artifact leak")
	}
	up := f.frame("upload", nil)
	up.SourceSHA256 = nativeDigest(imageData)
	up.AttachmentID, up.Bytes, up.Name, up.MIME = newRuntimeUUID(), int64(len(imageData)), "test.png", "image/png"
	for up.Offset < up.Bytes {
		end := min(up.Offset+workspaceChunk, up.Bytes)
		up.Data = base64.StdEncoding.EncodeToString(imageData[up.Offset:end])
		up.Operation = newRuntimeUUID()
		got := f.relay(t, "upload", up)
		if got.State != "completed" || got.Offset != end || got.AttachmentID != up.AttachmentID {
			t.Fatal("upload", got.State, got.Error)
		}
		if retry := f.call(t, "upload", up); retry.Offset != end || retry.State != "completed" {
			t.Fatal("chunk replay", retry.Error)
		}
		up.Offset = end
	}
	send := f.frame("reply", &w)
	send.Attachments = []string{up.AttachmentID}
	idx, err := f.srv.loadWorkspace(send)
	if err != nil {
		t.Fatal(err)
	}
	paths, blocks, err := idx.resolveUploads(f.srv.store, w, send, accessBinding(f.pair[0]))
	if err != nil || len(paths) != 1 || !strings.HasSuffix(paths[0], ".png") || blocks[0].Attachment == "" {
		t.Fatal("cannot resolve upload", err)
	}
	send.Pair = f.pair[1].PairID
	if _, _, err = idx.resolveUploads(f.srv.store, w, send, accessBinding(f.pair[1])); err == nil {
		t.Fatal("another Pair reused private upload")
	}
}

func TestAgentWorkspaceGrantAndStrictFrame(t *testing.T) {
	f := newWorkspaceFixture(t)
	q := f.frame("list", nil)
	b, _ := json.Marshal(q)
	for _, invalid := range []string{strings.TrimSuffix(string(b), "}") + `,"operation_id":"changed"}`, strings.TrimSuffix(string(b), "}") + `,"text":"unexpected"}`, strings.Replace(string(b), `"v":1`, `"v":2`, 1)} {
		if _, err := parseAgentWorkspace([]byte(invalid), "inspect"); err == nil {
			t.Fatal("accepted invalid frame")
		}
	}
	if _, err := parseAgentWorkspace(b, "status"); err == nil {
		t.Fatal("status accepts extra fields")
	}
	f.denied.Store(true)
	if _, err := runAgentWorkspace(f.ctx, f.srv.store, f.api, "inspect", q); err == nil {
		t.Fatal("ignored server revocation")
	}
	f.denied.Store(false)
	r := f.srv.runtime
	grant := r.Grants[q.Pair]
	grant.Confirmed = false
	r.Grants[q.Pair] = grant
	if err := saveRuntimeRecord(f.srv.store, digest(q.Origin), r); err != nil {
		t.Fatal(err)
	}
	if _, err := runAgentWorkspace(f.ctx, f.srv.store, f.api, "inspect", q); err == nil {
		t.Fatal("unconfirmed grant accepted")
	}
	grant.Confirmed = true
	r.Grants[q.Pair] = grant
	if err := saveRuntimeRecord(f.srv.store, digest(q.Origin), r); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.store.writeJSON(accessFile, accessRows{q.Pair: {Binding: accessBinding(f.pair[0]), Operation: randomID(), Revision: 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := runAgentWorkspace(f.ctx, f.srv.store, f.api, "inspect", q); err == nil {
		t.Fatal("ignored local opt out")
	}
}

func (f *workspaceFixture) until(t *testing.T, test func() bool) {
	t.Helper()
	end := time.Now().Add(8 * time.Second)
	for time.Now().Before(end) {
		if test() {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("timed out waiting for daemon state")
}

func TestAgentWorkspaceManagedQueueApprovalAndPersistence(t *testing.T) {
	f := newWorkspaceFixture(t)
	f.srv.board.urgent = make(chan struct{}, 8)
	native := newRuntimeUUID()
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo '2.1.326 (Claude Code)'; exit 0; fi
IFS= read -r prompt || exit 20
echo turn >> calls
echo '{"type":"system","subtype":"init","session_id":"%s","model":"fixture"}'
case "$*" in
  *--resume*) ;;
  *)
    echo '{"type":"stream_event","event":{"delta":{"type":"text_delta","text":"Working"}}}'
    echo '{"type":"control_request","request_id":"request1","request":{"subtype":"can_use_tool","tool_name":"Read","input":{"file_path":"README.md"}}}'
    IFS= read -r answer || exit 21
    case "$answer" in *"allow"*) ;; *) exit 22 ;; esac ;;
esac
echo '{"type":"result","subtype":"success","session_id":"%s","result":"Done **now**","usage":{"input_tokens":8,"output_tokens":7},"total_cost_usd":0.004}'
`, native, native)
	if err := os.WriteFile(filepath.Join(f.dir, "claude"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	create := f.frame("create", nil)
	create.Agent, create.Directory, create.Text = "claude", f.dir, "Identify"
	out := f.relay(t, "send", create)
	if out.State != "working" || out.Session == nil || out.Session.Source != "managed" {
		t.Fatal(out.State, out.Error)
	}
	w := *out.Session
	if again := f.call(t, "send", create); again.Session == nil || again.Session.ID != w.ID {
		t.Fatal("duplicate create", again.Error)
	}
	var pending workspaceReceipt
	f.until(t, func() bool {
		pending = f.call(t, "inspect", f.frame("history", &w))
		if pending.Session != nil && pending.Session.State == "failed" {
			t.Fatal("start failed", f.call(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID}).Error)
		}
		return len(pending.Requests) > 0
	})
	if len(pending.Messages) != 2 || pending.Messages[1].Blocks[0].Text != "Working" || !slices.Contains(pending.Session.Actions, "respond") || !slices.Contains(pending.Session.Actions, "queue") {
		t.Fatal("missing prompt, stream or controls", len(pending.Messages), pending.Session.Actions)
	}
	live := f.call(t, "inspect", f.frame("list", nil))
	if len(live.Sessions) != 1 || live.Sessions[0].LastMessagePreview != "Working" || live.Sessions[0].LastMessageRole != "assistant" ||
		live.Sessions[0].LastMessageAt > max(live.Sessions[0].Updated, live.Sessions[0].LastActivityAt) || len(f.srv.board.urgent) < 2 {
		t.Fatal("first user or assistant text did not wake the observer and update the directory")
	}
	for len(f.srv.board.urgent) != 0 {
		<-f.srv.board.urgent
	}
	q := f.frame("queue", pending.Session)
	q.Text = "Next"
	enqueued := f.relay(t, "send", q)
	if enqueued.State != "queued" || enqueued.Session.Queued != 1 {
		t.Fatal("queue failed", enqueued.Error)
	}
	respond := f.frame("respond", enqueued.Session)
	respond.RequestID, respond.Decision = pending.Requests[0].ID, "allow_once"
	answered := f.relay(t, "send", respond)
	if answered.State != "accepted" {
		t.Fatal(answered.State, answered.Error)
	}
	f.srv.jobs.Wait()
	final := f.relay(t, "status", workspaceRequestFrame{agentSessionID: q.agentSessionID})
	if final.State != "completed" || final.Session.State != "idle" || final.Session.Usage == nil || final.Session.Usage.Input != 8 {
		t.Fatal("queue unresolved", final.State, final.Error)
	}
	if final.Session.LastMessagePreview != "Done **now**" || final.Session.LastMessageRole != "assistant" || len(f.srv.board.urgent) == 0 {
		t.Fatal("completion did not publish the durable final preview")
	}
	calls, _ := os.ReadFile(filepath.Join(f.dir, "calls"))
	if string(calls) != "turn\nturn\n" {
		t.Fatal("unexpected turn count", len(calls))
	}
	srv := &agentSessionService{ctx: f.srv.ctx, store: f.srv.store, runtime: f.srv.runtime}
	ctx := context.WithValue(f.ctx, sessionServiceKey{}, srv)
	hist, e := runAgentWorkspace(ctx, srv.store, f.api, "inspect", f.frame("history", final.Session))
	if e != nil || hist.State != "completed" || len(hist.Messages) != 4 || hist.Messages[1].Blocks[0].Text != "Done **now**" || hist.Messages[2].Blocks[0].Text != "Next" {
		t.Fatal("managed history unavailable", len(hist.Messages), hist.Error, e)
	}
	closeOut := f.call(t, "send", f.frame("close", hist.Session))
	if closeOut.Session == nil || closeOut.Session.State != "stopped" || slices.Contains(closeOut.Session.Actions, "reply") {
		t.Fatal("closed conversation remained writable")
	}
}

func TestAgentWorkspaceCompletionEntersTheSameConversation(t *testing.T) {
	f := newWorkspaceFixture(t)
	p := f.pair[0]
	var enabled bool
	var events []Envelope
	previous := f.api.Client.Transport
	f.api.Client.Transport = releaseTransport(func(r *http.Request) (*http.Response, error) {
		var value any
		switch r.URL.Path {
		case "/v2/pairs/" + p.PairID + "/capabilities":
			caps := activityCaps(p)
			caps["notifications_enabled"], caps["unbound_completions_v1"] = enabled, true
			value = caps
		case "/v2/pairs/" + p.PairID + "/events":
			var e Envelope
			if r.Method != "POST" || json.NewDecoder(r.Body).Decode(&e) != nil {
				t.Error("bad completion delivery")
			}
			events = append(events, e)
			value = map[string]any{"event_id": e.EventID, "state": "accepted", "outbox_handoff": true}
		default:
			return previous.RoundTrip(r)
		}
		body, _ := json.Marshal(value)
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
	})
	q := f.frame("create", nil)
	ctx, e := f.srv.localWorkspaceGate(f.ctx, q, "send")
	if e != nil {
		t.Fatal(e)
	}
	input := workspaceQueued{q: q, gate: *ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)}
	row := workspaceRow{Project: conversationWorkspace(f.dir), Session: workspaceSession{ID: digest("completed"), Source: "managed", Agent: "claude", State: "idle", Updated: time.Now().Unix(), Title: "Test", Summary: "Fixture", Directory: f.dir}}
	idx, e := f.srv.loadWorkspace(q)
	if e != nil {
		t.Fatal(e)
	}
	idx.Rows[row.Session.ID] = &row
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	f.srv.notifyWorkspaceTurn(f.api, input, row.Session, "", false)
	if len(events) != 0 {
		t.Fatal("notification disabled")
	}
	enabled = true
	f.srv.notifyWorkspaceTurn(f.api, input, row.Session, "", false)
	if len(events) != 1 || events[0].PairID != p.PairID || events[0].Kind != "turn_completed" {
		t.Fatal("wrong notification audience", len(events))
	}
	payload := summaryPlaintext(t, p, events[0])
	source, ok := payload["source"].(map[string]any)
	if !ok || source["session"] != row.public(p).NotificationSession || payload["agent"] != row.Session.Agent || payload["installation_id"] != p.InstallationID || payload["locator"] != nil {
		t.Fatal("unbound conversation source lost")
	}
	resolve := f.frame("resolve", nil)
	resolve.NotificationSession, resolve.Agent = source["session"].(string), row.Session.Agent
	if result := f.relay(t, "inspect", resolve); result.Session == nil || result.Session.ID != row.Session.ID {
		t.Fatal("notification did not resolve", result.Error)
	}
}
