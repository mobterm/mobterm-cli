package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWorkspaceProviderLargeClaudeHeader(t *testing.T) {
	root, _ := workspaceProviderFixture(t)
	dir := root + "/project"
	id := newRuntimeUUID()
	path := root + "/claude/projects/demo/" + id + ".jsonl"
	prefix := fmt.Sprintf("{\"type\":\"queue-operation\",\"sessionId\":%q}\n", id)
	for _, size := range []int{100 << 10, 150 << 10, 1100 << 10} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			// The identity can follow the image and need not fit in the
			// prefix. Nested text must not become identity or a title.
			user := fmt.Sprintf(`{"type":"user","message":{"role":"user","content":[{"type":"text","text":"see attached"},{"type":"image","source":{"type":"base64","data":"%s","cwd":"/other"}}]},"sessionId":%q,"cwd":%q}`, strings.Repeat("A", size), id, dir)
			providerFixtureFile(t, path, prefix+user+"\n")
			rows := new(workspaceProviderScan).discoverWorkspaceFiles(t.Context(), "claude")
			if len(rows) != 1 || rows[0].NativeID != id || rows[0].Directory != dir || rows[0].Binding == "" {
				t.Fatal("large first record lost or bound to another session")
			}
			messages, err := readWorkspaceFile(t.Context(), rows[0])
			if err != nil || len(messages) != 1 || messages[0].Blocks[0].Text != "see attached" {
				t.Fatal("missing first message", err)
			}
		})
	}
}

func TestWorkspaceProviderClaudeHeaderLimits(t *testing.T) {
	root, _ := workspaceProviderFixture(t)
	id := newRuntimeUUID()
	path := root + "/claude/projects/demo/" + id + ".jsonl"
	header := fmt.Sprintf(`"type":"user","sessionId":%q,"cwd":%q`, id, root+"/project")
	payload := `"message":{"content":"` + strings.Repeat("a", workspaceHeaderBytes+4096) + `"}`
	for name, line := range map[string]string{
		"truncated":  "{" + header + "," + payload,
		"duplicate":  fmt.Sprintf(`{"sessionId":"other",%s,"SessionID":%q,%s}`, header, id, payload),
		"wrong file": fmt.Sprintf(`{"sessionId":%q,"cwd":%q,%s}`, newRuntimeUUID(), root+"/project", payload),
		"nested":     `{"nested":{` + header + "}," + payload + "}",
		"sidechain":  "{" + header + "," + payload + `,"isSidechain":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			providerFixtureFile(t, path, line+"\n")
			if _, err := inspectWorkspaceFile("claude", path); err == nil {
				t.Fatal("invalid identity accepted")
			}
		})
	}
	// A scan exhausted by one large file cannot starve ordinary headers.
	extra := int64(64)
	providerFixtureFile(t, path, "{"+header+","+payload+"}\n")
	if _, err := inspectWorkspaceFileBudget(t.Context(), "claude", path, &extra); err == nil || extra != 0 {
		t.Fatal("partial line was accepted or read did not charge the budget")
	}
	providerFixtureFile(t, path, "{"+header+"}\n")
	if _, err := inspectWorkspaceFileBudget(t.Context(), "claude", path, &extra); err != nil || extra != 0 {
		t.Fatal("ordinary header needs additional budget")
	}
}

func workspaceContinuationFixture(t *testing.T) (*workspaceFixture, workspaceSession, workspaceSession, []workspaceMessage) {
	t.Helper()
	f := newWorkspaceFixture(t)
	path := f.claudeLog(t, "initial reply")
	w, err := inspectWorkspaceFile("claude", path)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := readWorkspaceFile(f.ctx, w)
	if err != nil || len(saved) != 2 {
		t.Fatal("bad source", err)
	}
	w.ID, w.Source, w.State = digest("mobile"), "managed", "idle"
	w.Muted, w.Pinned = true, true
	row := &workspaceRow{Project: conversationWorkspace(w.Directory)}
	row.setNative(w)
	q := f.frame("list", nil)
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	idx.Rows[w.ID] = row
	if err = idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	if err = saveWorkspaceHistory(f.srv.store, w.ID, saved); err != nil {
		t.Fatal(err)
	}
	list := f.call(t, "inspect", q)
	if len(list.Sessions) != 1 || list.Sessions[0].ID != w.ID {
		t.Fatal("managed discovery duplicated session")
	}
	before := list.Sessions[0]
	search := f.frame("list", nil)
	search.Query = "desktop"
	if out := f.call(t, "inspect", search); len(out.Sessions) != 0 || out.Error != "" {
		t.Fatal("unexpected initial result")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range []string{"user", "assistant"} {
		payload := map[string]any{"type": role, "uuid": newRuntimeUUID(), "cwd": w.Directory, "sessionId": w.NativeID, "message": map[string]any{"role": role, "content": "desktop " + role}}
		if err := json.NewEncoder(file).Encode(payload); err != nil {
			file.Close()
			t.Fatal(err)
		}
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	// The same second can contain both the initial turn and the append.
	search.Operation = newRuntimeUUID()
	refresh := f.call(t, "inspect", search)
	if len(refresh.Sessions) != 1 || refresh.Sessions[0].ID != w.ID || refresh.Sessions[0].Revision == before.Revision {
		t.Fatal("new native history did not invalidate cached search")
	}
	after := refresh.Sessions[0]
	if !after.Muted || !after.Pinned || after.Source != "managed" || after.NotificationSession != before.NotificationSession {
		t.Fatal("managed settings or identity overwritten by discovery")
	}
	return f, w, after, saved
}

func TestAgentWorkspaceManagedNativeContinuation(t *testing.T) {
	f, w, after, saved := workspaceContinuationFixture(t)
	path := w.Storage
	q := f.frame("list", nil)
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	_, logical := workspaceNativeOwner(w)
	if logical == "" || idx.Rows[w.ID].Logical != logical {
		t.Fatal("missing hook identity for muted managed session")
	}
	resolve := f.frame("resolve", nil)
	resolve.Agent, resolve.NotificationSession = w.Agent, audienceSession(f.pair[0], logical)
	opened := f.call(t, "inspect", resolve)
	if opened.Session == nil || opened.Session.ID != w.ID || opened.Session.NotificationSession != resolve.NotificationSession || !reflect.DeepEqual(opened.Session.Actions, after.Actions) {
		t.Fatal("native reminder cannot resolve its managed chat")
	}
	resolve.Operation, resolve.Pair = newRuntimeUUID(), f.pair[1].PairID
	if other := f.call(t, "inspect", resolve); other.Session != nil || other.Error != "session_unavailable" {
		t.Fatal("native route crossed pair boundary")
	}
	for range 2 {
		h := f.relay(t, "inspect", f.frame("history", &after))
		if len(h.Messages) != 4 || h.Messages[0].ID != saved[0].ID || h.Messages[2].Blocks[0].Text != "desktop user" || h.Messages[3].Blocks[0].Text != "desktop assistant" || len(h.Requests) != 0 {
			t.Fatal("desktop turn lost or duplicated", len(h.Messages), h.Error)
		}
	}
	stored, err := loadWorkspaceHistory(f.srv.store, w.ID)
	if err != nil || !reflect.DeepEqual(stored, saved) {
		t.Fatal("history read changed managed snapshot")
	}
	// Even a byte-for-byte replacement with the same session and project
	// is a different file. Never follow it or keep its search body cached.
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(path, path+".moved"); err != nil {
		t.Fatal(err)
	}
	providerFixtureFile(t, path, string(b))
	h := f.call(t, "inspect", f.frame("history", &after))
	if len(h.Messages) != len(saved) {
		t.Fatal("replaced transcript was merged")
	}
	search := f.frame("list", nil)
	search.Query = "desktop"
	replaced := f.call(t, "inspect", search)
	for _, r := range replaced.Sessions {
		if r.ID == w.ID {
			t.Fatal("stale search result from replaced file")
		}
	}
}

func TestAgentWorkspaceManagedClaudePreviewBoundary(t *testing.T) {
	for _, clipped := range []bool{false, true} {
		t.Run(fmt.Sprintf("clipped=%t", clipped), func(t *testing.T) {
			f, w, after, _ := workspaceContinuationFixture(t)
			raw, err := os.ReadFile(w.Storage)
			if err != nil {
				t.Fatal(err)
			}
			extra := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"uuid":"q3","message":{"role":"user","content":"other project"}}
`, w.NativeID, f.dir+"/other")
			if clipped {
				extra += `{"type":"progress","data":"` + strings.Repeat("x", workspacePreviewBytes) + "\"}\n"
			}
			extra += `{"type":"assistant","uuid":"a3","message":{"role":"assistant","content":"unrelated"}}
`
			providerFixtureFile(t, w.Storage, string(raw)+extra)
			stamp := time.Unix(after.Updated+1, 0)
			if err := os.Chtimes(w.Storage, stamp, stamp); err != nil {
				t.Fatal(err)
			}
			// Prime the provider cache. A standalone external row may still
			// show the last answer from the whole transcript.
			rows := new(workspaceProviderScan).discoverWorkspaceFiles(f.ctx, "claude")
			if len(rows) != 1 || rows[0].LastMessagePreview != "unrelated" {
				t.Fatal("missing external preview")
			}
			q := f.frame("list", nil)
			list := f.call(t, "inspect", q)
			want := "desktop assistant"
			if clipped {
				want = ""
			}
			if len(list.Sessions) != 1 || list.Sessions[0].ID != w.ID || list.Sessions[0].LastMessagePreview != want {
				t.Fatal("managed directory used an unverified project preview")
			}
			h := f.relay(t, "inspect", f.frame("history", &list.Sessions[0]))
			if h.Session == nil || h.Session.LastMessagePreview != "desktop assistant" || len(h.Messages) != 4 {
				t.Fatal("managed history crossed the project boundary")
			}
			if got := f.call(t, "inspect", q); len(got.Sessions) != 1 || got.Sessions[0].LastMessagePreview != h.Session.LastMessagePreview {
				t.Fatal("directory lost the reconciled preview")
			}
		})
	}
}

func TestAgentWorkspaceManagedClaudePreviewClippedHistory(t *testing.T) {
	f, w, after, _ := workspaceContinuationFixture(t)
	tail, err := os.ReadFile(w.Storage)
	if err != nil {
		t.Fatal(err)
	}
	// The retained window contains recognizable turns in the original
	// project. A project switch before that window is no longer visible.
	file, err := os.OpenFile(w.Storage, os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	write := func(s string) {
		t.Helper()
		if _, err := file.WriteString(s); err != nil {
			t.Fatal(err)
		}
	}
	write(fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"uuid":"old","message":{"role":"user","content":"before"}}
{"type":"user","sessionId":%q,"cwd":%q,"uuid":"switch","message":{"role":"user","content":"other project"}}
{"type":"progress","data":"`, w.NativeID, w.Directory, w.NativeID, f.dir+"/other"))
	block := strings.Repeat("x", 64<<10)
	for range workspaceHistoryTailBytes / len(block) {
		write(block)
	}
	write("\"}\n" + string(tail))
	h := f.call(t, "inspect", f.frame("history", &after))
	if h.Session == nil || len(h.Messages) != 4 || h.Messages[3].Blocks[0].Text != "desktop assistant" {
		t.Fatal("clipped history lost its aligned continuation", h.Error)
	}
	if h.Session.preview() != (workspacePreview{}) {
		t.Fatal("unverified clipped history supplied a preview")
	}
	idx, err := f.srv.loadWorkspace(f.frame("list", nil))
	if err != nil || idx.Rows[w.ID].Session.preview() != (workspacePreview{}) {
		t.Fatal("unverified clipped preview was persisted", err)
	}
}

func TestAgentWorkspaceManagedPreviewHistoryFirst(t *testing.T) {
	f, w, after, _ := workspaceContinuationFixture(t)
	// Force a clipped discovery tail, then two append samples in one
	// second. History and directory leases normally poll in this order.
	f.appendStreamMessage(t, w.Storage, strings.Repeat("x", workspacePreviewBytes))
	for i, answer := range []string{"first sample", "second sample"} {
		f.appendStreamMessage(t, w.Storage, answer)
		stamp := time.Unix(after.Updated+1, int64(i+1)*100_000_000)
		if err := os.Chtimes(w.Storage, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		h := f.call(t, "inspect", f.frame("history", &after))
		if h.Session == nil || h.Session.LastMessagePreview != answer {
			t.Fatal("missing newest history sample", h.Error)
		}
		list := f.call(t, "inspect", f.frame("list", nil))
		if len(list.Sessions) != 1 || list.Sessions[0].LastMessagePreview != answer ||
			list.Sessions[0].LastMessageRole != "assistant" || list.Sessions[0].ActivitySeq != h.Session.ActivitySeq {
			t.Fatal("discovery lost the history preview or double-counted activity", i)
		}
	}
}

func TestWorkspaceProviderMergeManagedTurns(t *testing.T) {
	msg := func(id, role, text string) workspaceMessage {
		return providerMsg(id, role, 1, providerTextBlock(role, text))
	}
	var native []workspaceMessage
	for _, name := range []string{"first", "desktop", "last", "first"} {
		base := fmt.Sprint(len(native))
		native = append(native, msg(base+"/q", "user", name), msg(base+"/a", "assistant", "reply to "+name))
	}
	saved := []workspaceMessage{
		msg("agent/q", "user", "first"),
		providerMsg("agent/tool", "tool", 1, workspaceBlock{Kind: "diff", Text: "managed patch"}),
		msg("agent/a", "assistant", "reply to first"),
		msg("other/q", "user", "last"),
		msg("other/a", "assistant", "reply to last"),
	}
	saved[2].Usage = &workspaceUsage{Input: 21}
	saved[2].Blocks = append(saved[2].Blocks, workspaceBlock{Kind: "image", Attachment: digest("media")})
	want := append([]workspaceMessage{}, saved[:3]...)
	want = append(want, native[2:4]...)
	want = append(want, saved[3:]...)
	want = append(want, native[6:]...)
	if got := mergeWorkspaceTurns(saved, native); !reflect.DeepEqual(got, want) {
		t.Fatal("failed to preserve original rich IDs and interleaved or repeated desktop turns")
	}
	if got := mergeWorkspaceTurns(saved, native[2:4]); !reflect.DeepEqual(got, saved) {
		t.Fatal("unrelated or truncated history was merged")
	}
	if got := mergeWorkspaceTurns(saved, native[4:]); !reflect.DeepEqual(got, append(saved, native[6:]...)) {
		t.Fatal("partial native window lost last turn")
	}
}

func TestWorkspaceProviderRepeatedTurnAlignment(t *testing.T) {
	turns := func(source string, prompts ...string) []workspaceMessage {
		var messages []workspaceMessage
		for i, prompt := range prompts {
			key := fmt.Sprintf("%s/%d", source, i)
			messages = append(messages,
				providerMsg(key+"/q", "user", 1, providerTextBlock("user", prompt)),
				providerMsg(key+"/a", "assistant", 1, providerTextBlock("assistant", "done")))
		}
		return messages
	}
	saved := turns("mobile", "again", "check", "again")
	next := turns("desktop", "next")
	want := append(append([]workspaceMessage{}, saved...), next...)
	t.Run("truncated repeat has no identity", func(t *testing.T) {
		native := append(turns("native", "again"), next...)
		if got := mergeWorkspaceTurns(saved, native); !reflect.DeepEqual(got, saved) {
			t.Fatal("ambiguous clipped text imported a continuation")
		}
		native[1].ID = saved[5].ID
		if got := mergeWorkspaceTurns(saved, native); !reflect.DeepEqual(got, want) {
			t.Fatal("shared assistant identity did not disambiguate a clipped repeat")
		}
	})
	t.Run("neighboring turn identifies the suffix", func(t *testing.T) {
		native := append(turns("native", "check", "again"), next...)
		if got := mergeWorkspaceTurns(saved, native); !reflect.DeepEqual(got, want) {
			t.Fatal("unique ordered overlap lost the continuation")
		}
	})
	t.Run("native repeat cannot duplicate a managed turn", func(t *testing.T) {
		native := append(turns("native", "again", "other", "again"), next...)
		if got := mergeWorkspaceTurns(saved[:2], native); !reflect.DeepEqual(got, saved[:2]) {
			t.Fatal("chose the first matching text and duplicated a managed turn")
		}
		native[4].ID = saved[0].ID
		if got := mergeWorkspaceTurns(saved[:2], native); !reflect.DeepEqual(got, append(saved[:2:2], next...)) {
			t.Fatal("earlier identical text overrode the native ID")
		}
	})
	t.Run("ambiguous interior leaves the exact tail intact", func(t *testing.T) {
		native := append(turns("native", "again", "check", "check", "again"), next...)
		native[0].ID, native[6].ID = saved[0].ID, saved[4].ID
		if got := mergeWorkspaceTurns(saved, native); !reflect.DeepEqual(got, want) {
			t.Fatal("ambiguous interior introduced a duplicate or hid a verified suffix")
		}
	})
	t.Run("crossing identities", func(t *testing.T) {
		native := append(turns("native", "again", "again"), next...)
		native[0].ID, native[2].ID = saved[4].ID, saved[0].ID
		if got := mergeWorkspaceTurns(saved, native); !reflect.DeepEqual(got, saved) {
			t.Fatal("reordered stable identities")
		}
	})
	t.Run("partial managed prefix", func(t *testing.T) {
		native := append(append([]workspaceMessage{}, saved...), next...)
		if got := mergeWorkspaceTurns(saved[1:], native); !reflect.DeepEqual(got, want[1:]) {
			t.Fatal("clipped prompt suppressed a verified continuation")
		}
		native = append(append([]workspaceMessage{}, saved[2:]...), next...)
		native[len(native)-1].ID = saved[1].ID
		if got := mergeWorkspaceTurns(saved[1:], native); !reflect.DeepEqual(got, saved[1:]) {
			t.Fatal("reimported an ID from a clipped prefix")
		}
	})
}

func TestAgentWorkspaceReplyKeepsNativeContinuation(t *testing.T) {
	f, w, after, _ := workspaceContinuationFixture(t)
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo '2.1.326 (Claude Code)'; exit 0; fi
IFS= read -r prompt || exit 20
echo '{"type":"system","subtype":"init","session_id":"%s","model":"fixture"}'
echo '{"type":"control_request","request_id":"request1","request":{"subtype":"can_use_tool","tool_name":"Read","input":{"file_path":"README.md"}}}'
IFS= read -r answer || exit 21
echo '{"type":"result","subtype":"success","session_id":"%s","result":"last answer"}'
`, w.NativeID, w.NativeID)
	if err := os.WriteFile(f.dir+"/claude", []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	q := f.frame("reply", &after)
	q.Text = "continue"
	started := f.call(t, "send", q)
	if started.State != "working" || started.Session == nil {
		t.Fatal("failed to start", started.Error)
	}
	var page workspaceReceipt
	f.until(t, func() bool {
		page = f.call(t, "inspect", f.frame("history", started.Session))
		if page.Session != nil && page.Session.State == "failed" {
			t.Fatal("reply failed", f.call(t, "status", workspaceRequestFrame{agentSessionID: q.agentSessionID}).Error)
		}
		return len(page.Requests) > 0
	})
	if len(page.Messages) != 5 || page.Messages[3].Blocks[0].Text != "desktop assistant" || page.Messages[4].Blocks[0].Text != "continue" {
		t.Fatal("native turn missing in active stream", len(page.Messages))
	}
	respond := f.frame("respond", page.Session)
	respond.RequestID, respond.Decision = page.Requests[0].ID, "allow_once"
	if response := f.call(t, "send", respond); response.State != "accepted" {
		t.Fatal("response not accepted", response.Error)
	}
	f.srv.jobs.Wait()
	complete := f.call(t, "inspect", f.frame("history", started.Session))
	if len(complete.Messages) != 6 || complete.Messages[3].ID != page.Messages[3].ID || complete.Messages[5].Blocks[0].Text != "last answer" {
		t.Fatal("native turn lost or duplicated after reply")
	}
}

func TestAgentWorkspaceStaleContinuationPreservesNewCommit(t *testing.T) {
	f, w, after, saved := workspaceContinuationFixture(t)
	q := f.frame("reply", &after)
	q.Text = "continue"
	ctx, err := f.srv.localWorkspaceGate(f.ctx, q, "send")
	if err != nil {
		t.Fatal(err)
	}
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	row := idx.Rows[w.ID]
	row.Active, row.Epoch = q.Operation, f.srv.runtime.Epoch
	idx.Claims[q.Operation] = workspaceClaim{SessionID: w.ID, Epoch: row.Epoch, State: "working", Binding: accessBinding(f.pair[0]), Hash: runtimeWatchHash(q), Created: after.Updated}
	if err = idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	w.Revision = row.NativeRevision
	merged := row.reconcileHistory(ctx, saved)
	if len(merged) != 4 {
		t.Fatal("missing continuation")
	}

	// A newer durable result lands between the read and the lock.
	newer := append(saved, providerMsg("later", "assistant", 1, providerTextBlock("assistant", "newer committed result")))
	if err := saveWorkspaceHistory(f.srv.store, w.ID, newer); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.commitWorkspaceContinuation(ctx, q, w, saved, merged); err != errProviderChanged {
		t.Fatal("stale continuation accepted", err)
	}
	if got, err := loadWorkspaceHistory(f.srv.store, w.ID); err != nil || !reflect.DeepEqual(got, newer) {
		t.Fatal("new result overwritten", err)
	}
	if err := saveWorkspaceHistory(f.srv.store, w.ID, saved); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.commitWorkspaceContinuation(ctx, q, w, saved, merged); err != nil {
		t.Fatal("unchanged snapshot rejected", err)
	}
}

func TestWorkspaceProviderClaudeContinuationProjectBoundary(t *testing.T) {
	root, _ := workspaceProviderFixture(t)
	id := newRuntimeUUID()
	path := root + "/claude/projects/demo/" + id + ".jsonl"
	initial := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"uuid":"u","message":{"role":"user","content":[{"type":"text","text":"first"}]}}
{"type":"assistant","uuid":"a","message":{"role":"assistant","content":"done"}}
`, id, root+"/project")
	providerFixtureFile(t, path, initial+`{"type":"us`)
	w, err := inspectWorkspaceFile("claude", path)
	if err != nil {
		t.Fatal("incomplete tail hid an identified session", err)
	}
	w.Source = "managed"
	r := workspaceRow{Project: conversationWorkspace(w.Directory)}
	r.setNative(w)
	saved, err := readWorkspaceFile(t.Context(), w)
	if err != nil || len(saved) != 2 {
		t.Fatal("missing initial turn", err)
	}
	more := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"uuid":"q2","message":{"role":"user","content":"next"}}
{"type":"assistant","uuid":"a2","message":{"role":"assistant","content":"reply"}}
{"type":"user","sessionId":%q,"cwd":%q,"uuid":"q3","message":{"role":"user","content":"other project"}}
{"type":"assistant","uuid":"a3","message":{"role":"assistant","content":"unrelated"}}
`, id, w.Directory, id, root)
	providerFixtureFile(t, path, initial+more)
	got := r.reconcileHistory(t.Context(), saved)
	if len(got) != 4 || got[3].Blocks[0].Text != "reply" {
		t.Fatal("lost the verified continuation or crossed a project boundary")
	}
}
