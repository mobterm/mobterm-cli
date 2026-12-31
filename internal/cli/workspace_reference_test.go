package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestAgentWorkspaceSessionReference(t *testing.T) {
	f := newWorkspaceFixture(t)
	path := f.claudeLog(t, []any{
		map[string]any{"type": "tool_use", "name": "Read", "input": "private tool input"},
		map[string]any{"type": "text", "text": "done"},
	})
	id := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	list := f.relay(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 1 {
		t.Fatal("missing chat", list.Error)
	}
	w := list.Sessions[0]
	history := f.call(t, "inspect", f.frame("history", &w))
	for _, page := range []workspaceReceipt{list, history} {
		raw, _ := json.Marshal(page)
		if page.State != "completed" || bytes.Contains(raw, []byte(id)) || bytes.Contains(raw, []byte("reference_")) {
			t.Fatal("ordinary reads disclosed reference fields")
		}
	}
	if !slices.Contains(w.Actions, "session_reference") || history.Session == nil || !slices.Contains(history.Session.Actions, "session_reference") {
		t.Fatal("list and history must advertise support before a client can request a reference")
	}
	q := f.frame("session_reference", &w)
	before, err := os.ReadFile(q.indexPath(f.srv.store))
	if err != nil {
		t.Fatal(err)
	}
	out := f.relay(t, "inspect", q)
	if out.State != "completed" || out.Session == nil || out.Session.ID != w.ID || out.Session.Agent != "claude" || out.NativeID != id ||
		out.ReferenceText != "prepare this project" || out.ReferenceRecent != "user: prepare this project\nassistant: done" {
		t.Fatal("incorrect reference", out.Error)
	}
	raw, _ := json.Marshal(out)
	if bytes.Count(raw, []byte(id)) != 1 || bytes.Contains(raw, []byte(path)) || bytes.Contains(raw, []byte("private tool input")) || len(out.Requests)+len(out.Messages) != 0 {
		t.Fatal("private fields escaped the dedicated receipt")
	}
	if after, err := os.ReadFile(q.indexPath(f.srv.store)); err != nil || !bytes.Equal(before, after) {
		t.Fatal("reference changed source session")
	}
	q.Operation, q.Revision = newRuntimeUUID(), digest("old revision")
	if got := f.call(t, "inspect", q); got.Error != "session_changed" || got.NativeID != "" || got.ReferenceText != "" {
		t.Fatal("stale revision released a reference")
	}
	q.Operation, q.Revision = newRuntimeUUID(), ""
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path + ".saved")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if got := f.call(t, "inspect", q); got.Error != "target_unverified" || got.NativeID != "" || got.ReferenceRecent != "" {
		t.Fatal("replaced file accepted")
	}
}

func TestAgentWorkspaceReferenceManaged(t *testing.T) {
	f := newWorkspaceFixture(t)
	id := newRuntimeUUID()
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo '2.1.326 (Claude Code)'; exit 0; fi
IFS= read -r prompt || exit 3
echo '{"type":"result","subtype":"success","session_id":"%s","result":"Done"}'
`, id)
	if err := os.WriteFile(filepath.Join(f.dir, "claude"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	create := f.frame("create", nil)
	create.Agent, create.Directory, create.Text = "claude", f.dir, strings.Repeat("任务", 2400)
	w := f.call(t, "send", create).Session
	if w == nil {
		t.Fatal("missing session")
	}
	f.srv.jobs.Wait()
	q := f.frame("session_reference", nil)
	q.SessionID = w.ID
	out := f.relay(t, "inspect", q)
	if out.NativeID != id || out.Session == nil || out.Session.State != "idle" || len(out.ReferenceText) != 4095 || !utf8.ValidString(out.ReferenceText) ||
		len(out.ReferenceRecent) > 12<<10 || !strings.HasSuffix(out.ReferenceRecent, "assistant: Done") {
		t.Fatal("missing managed session or wrong excerpt bounds", out.Error)
	}
	later := []workspaceMessage{
		{ID: newRuntimeUUID(), Role: "user", Blocks: []workspaceBlock{{Kind: "text", Text: "later"}, {Kind: "text", Name: codexAsyncTool, Text: "private answer"}}},
		{ID: newRuntimeUUID(), Role: "assistant", Blocks: []workspaceBlock{{Kind: "tool", Text: "private result"}, {Kind: "image", Text: "private attachment"}}},
		{ID: newRuntimeUUID(), Role: "system", Blocks: []workspaceBlock{{Kind: "text", Text: "private system"}}},
	}
	if err := saveWorkspaceHistory(f.srv.store, w.ID, later); err != nil {
		t.Fatal(err)
	}
	q.Operation = newRuntimeUUID()
	if got := f.call(t, "inspect", q); got.ReferenceText != "" || got.ReferenceRecent != "user: later" || got.NativeID != id {
		t.Fatal("a clipped prefix was treated as the original task or non-chat data escaped")
	}
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	r := idx.Rows[w.ID]
	r.NativeID, r.Binding = "", ""
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	q.Operation = newRuntimeUUID()
	got := f.call(t, "inspect", q)
	raw, _ := json.Marshal(got)
	if got.State != "completed" || got.Session == nil || got.Session.ID != w.ID || bytes.Contains(raw, []byte("native_id")) {
		t.Fatal("missing native ID was replaced with an internal handle")
	}
}

func TestAgentWorkspaceReferenceLargeCodexTranscript(t *testing.T) {
	f := newWorkspaceFixture(t)
	id := newRuntimeUUID()
	path := filepath.Join(os.Getenv("CODEX_HOME"), "sessions", "2026/03/03", "rollout-2026-03-03T12-13-14-"+id+".jsonl")
	providerFixtureFile(t, path, fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q,"source":"cli"}}
{"type":"event_msg","payload":{"type":"user_message","message":"first"}}
`, id, f.dir))
	file, err := os.OpenFile(path, os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteAt([]byte(`
{"type":"event_msg","payload":{"type":"user_message","message":"later"}}
{"type":"event_msg","payload":{"type":"agent_message","message":"ready"}}
`), 33<<20)
	if file.Close() != nil || err != nil {
		t.Fatal("failed to create large rollout")
	}
	list := f.call(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 1 {
		t.Fatal("missing rollout", list.Error)
	}
	got := f.relay(t, "inspect", f.frame("session_reference", &list.Sessions[0]))
	if got.NativeID != id || got.ReferenceText != "first" || got.ReferenceRecent != "user: later\nassistant: ready" {
		t.Fatal("large transcript mixed up the opening task and recent messages", got.Error)
	}
}

func TestAgentWorkspaceReferenceGrantAndFrame(t *testing.T) {
	f := newWorkspaceFixture(t)
	q := f.frame("session_reference", nil)
	q.SessionID = digest("selected")
	raw, _ := json.Marshal(q)
	for _, op := range []string{"send", "status", "upload", "download"} {
		if _, err := parseAgentWorkspace(raw, op); err == nil {
			t.Fatal("accepted reference via", op)
		}
	}
	for _, extra := range []string{`"native_id":"other"`, `"stream":true`, `"agent":"claude"`, `"revision":"invalid"`, `"cursor":"cursor"`} {
		if _, err := parseAgentWorkspace([]byte(strings.TrimSuffix(string(raw), "}")+","+extra+"}"), "inspect"); err == nil {
			t.Fatal("unexpected input accepted", extra)
		}
	}
	if out := f.call(t, "inspect", q); out.Error != "session_unavailable" || out.Session != nil {
		t.Fatal("missing session was retargeted")
	}
	f.denied.Store(true)
	q.Operation = newRuntimeUUID()
	if _, err := runAgentWorkspace(f.ctx, f.srv.store, f.api, "inspect", q); err == nil {
		t.Fatal("ignored grant revocation")
	}
}

func TestAgentWorkspaceReferenceCodexAnswers(t *testing.T) {
	f := newWorkspaceFixture(t)
	id := newRuntimeUUID()
	long := strings.Repeat("答", 3100)
	raw := fixtureEnvelope(fixtureReply("long", 0, "Details?", long), fixtureReply("short", 0, "Pick?", "B"))
	path := filepath.Join(os.Getenv("CODEX_HOME"), "sessions", "2026/03/03", "rollout-2026-03-03T12-13-14-"+id+".jsonl")
	providerFixtureFile(t, path, fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":%q,"source":"cli"}}
{"type":"event_msg","payload":{"type":"user_message","message":%q}}
{"type":"event_msg","payload":{"type":"user_message","message":"follow-up"}}
`, id, f.dir, raw))
	list := f.call(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 1 {
		t.Fatal("missing rollout", list.Error)
	}
	session := list.Sessions[0]
	got := f.relay(t, "inspect", f.frame("session_reference", &session))
	if got.NativeID != id || got.ReferenceText != "" || got.ReferenceRecent != "user: follow-up" {
		t.Fatal("answer leaked into the opening or recent excerpt", got.Error)
	}
	page := f.call(t, "inspect", f.frame("history", &session))
	var fragments strings.Builder
	var cards []string
	for _, msg := range page.Messages {
		for _, b := range msg.Blocks {
			if b.Name == codexAsyncTool {
				cards = append(cards, b.Text)
			} else {
				fragments.WriteString(b.Text)
			}
		}
	}
	if fragments.String() != "Details?\n\n"+long+"follow-up" || !slices.Equal(cards, []string{"Pick?\n\nB"}) {
		t.Fatal("history should split a long answer into ordinary text and preserve short answer cards")
	}

	// A managed snapshot can contain both the raw envelope and projected
	// native continuation. Both forms must stay out of the reference.
	q := f.frame("session_reference", nil)
	operation := newRuntimeUUID()
	q.SessionID = workspaceCreatedID(q.Origin, q.Installation, operation)
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	idx.Rows[q.SessionID] = &workspaceRow{Project: conversationWorkspace(f.dir), Session: workspaceSession{
		ID: q.SessionID, Directory: f.dir, Agent: "codex", Source: "managed", State: "idle",
	}}
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	saved := []workspaceMessage{
		{ID: operation, Role: "user", Blocks: []workspaceBlock{providerTextBlock("user", raw)}},
		projectCodexReplies(providerMsg("native", "user", 1, providerTextBlock("user", raw), providerTextBlock("user", "keep"))),
		providerMsg("quote", "assistant", 1, providerTextBlock("assistant", "example")),
	}
	if err := saveWorkspaceHistory(f.srv.store, q.SessionID, saved); err != nil {
		t.Fatal(err)
	}
	if result := f.call(t, "inspect", q); result.State != "completed" || result.ReferenceText != "" || result.ReferenceRecent != "user: keep\nassistant: example" {
		t.Fatal("saved answer included or neighboring text lost", result.Error)
	}
	stored, err := loadWorkspaceHistory(f.srv.store, q.SessionID)
	if err != nil || !strings.Contains(workspaceTransferText(stored, "next"), long) {
		t.Fatal("fork and handoff must retain answers", err)
	}
}

func TestAgentWorkspaceReferenceAntigravityChunks(t *testing.T) {
	const preface = `{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"preface"}`
	const opening = `{"source":"USER","type":"REQUEST","content":"start"}`
	const request = `{"source":"USER","type":"REQUEST","content":"question"}`
	for _, tc := range []struct {
		name, first, next, want string
	}{
		{"unpartitioned", "", "transcript.jsonl", "question"},
		{"first", "", "chunks/transcript/00000001.jsonl", "question"},
		{"missing first", "", "chunks/transcript/00000002.jsonl", ""},
		{"contiguous", preface, "chunks/transcript/chunk_2.jsonl", "question"},
		{"gap before request", preface, "chunks/transcript/chunk_3.jsonl", ""},
		{"gap after request", opening, "chunks/transcript/chunk_3.jsonl", "start"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			id := newRuntimeUUID()
			root := f.dir + "/.gemini/antigravity-cli"
			logs := root + "/brain/" + id + "/.system_generated/logs/"
			if tc.first != "" {
				providerFixtureFile(t, logs+"chunks/transcript/chunk_1.jsonl", tc.first)
			}
			providerFixtureFile(t, logs+tc.next, request)
			workspaceFixtureSQLite(t, f.dir, root+"/conversation_summaries.db", fmt.Sprintf(`
 CREATE TABLE conversation_summaries(conversation_id TEXT PRIMARY KEY, title TEXT, workspace_uris TEXT, parent_conversation_id TEXT, non_top_level NUMERIC, last_modified_time DATETIME);
 INSERT INTO conversation_summaries VALUES('%s','Split','["file://%s"]','',0,1);`, id, strings.ReplaceAll(f.dir, "'", "''")))
			list := f.call(t, "inspect", f.frame("list", nil))
			if len(list.Sessions) != 1 {
				t.Fatal("missing conversation", list.Error)
			}
			got := f.call(t, "inspect", f.frame("session_reference", &list.Sessions[0]))
			recent := "user: question"
			if tc.first == opening {
				recent = "user: start\n" + recent
			}
			if got.NativeID != id || got.ReferenceText != tc.want || got.ReferenceRecent != recent {
				t.Fatal("incorrect opening or recent excerpt", got.Error)
			}
		})
	}
}
