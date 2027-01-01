package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func fixtureReply(call string, index int, question, answer string) codexReply {
	item, _ := json.Marshal([]any{codexAsyncTool, call, index})
	return codexReply{Item: string(item), Question: question, Answer: answer}
}

func fixtureEnvelope(answers ...codexReply) string {
	raw, _ := json.Marshal(answers)
	return codexReplyStart + "\n" + string(raw) + "\n" + codexReplyEnd
}

func TestWorkspaceCodexAnswerProjection(t *testing.T) {
	raw := fixtureEnvelope(fixtureReply("synthetic", 0, "Pick\none", "B"), fixtureReply("synthetic", 1, "Details?", "line one\nline two"))
	msg := providerMsg("id", "user", 1, providerTextBlock("user", "before"), providerTextBlock("user", raw), workspaceBlock{Kind: "image", Name: "picture"})
	var timeline workspaceTimeline
	for _, agent := range []string{"codex", "claude"} {
		got, err := timeline.project(Store{}, workspaceSession{Agent: agent}, []workspaceMessage{msg})
		if err != nil || len(got) != 1 || got[0].ID != msg.ID {
			t.Fatal(err)
		}
		blocks := got[0].Blocks
		if agent == "claude" {
			if len(blocks) != 3 || blocks[1].Text != raw {
				t.Fatal("other provider changed")
			}
			continue
		}
		if len(blocks) != 4 || blocks[0].Text != "before" || blocks[1].Kind != "text" || blocks[1].Name != codexAsyncTool || blocks[1].Text != "Pick one\n\nB" ||
			blocks[2].Text != "Details?\n\nline one\nline two" || blocks[3].Kind != "image" {
			t.Fatal("lost answers or neighboring blocks")
		}
		wire, _ := json.Marshal(got)
		if strings.Contains(string(wire), "questionItemId") || strings.Contains(string(wire), "synthetic") {
			t.Fatal("provider identifiers in user text")
		}
	}
	for _, text := range []string{"quote " + raw, raw + " suffix", strings.Replace(raw, "questionItemId", "unknown", 1), strings.Replace(raw, `"answer":"B"`, `"answer":"B","answer":"C"`, 1), codexReplyStart + "[]" + codexReplyEnd} {
		if codexReplies(text) != nil {
			t.Fatal("matched invalid envelope")
		}
	}
	msg.Role = "assistant"
	if projectCodexReplies(msg).Blocks[1].Text != raw {
		t.Fatal("changed assistant example")
	}
	if codexPreview(raw) != "Pick\none" || codexPreview(raw[:70]) != "" {
		t.Fatal("directory leaked answer data")
	}
}

func TestWorkspaceCodexAnswerNativeFile(t *testing.T) {
	root, _ := workspaceProviderFixture(t)
	id := newRuntimeUUID()
	raw := fixtureEnvelope(fixtureReply("original", 0, "Which?", "B"))
	path := root + "/codex/sessions/2026/03/03/rollout-2026-03-03T12-13-14-" + id + ".jsonl"
	providerFixtureFile(t, path, fmt.Sprintf(`{"type":"session_meta","payload":{"source":"cli","id":%q,"cwd":%q}}
{"type":"event_msg","payload":{"type":"user_message","message":%q}}
{"type":"event_msg","payload":{"type":"item_completed","thread_id":%q,"turn_id":"turn","item":{"type":"UserMessage","id":"q","content":[{"type":"text","text":%q}]}}}
`, id, root+"/project", raw, id, fixtureEnvelope(fixtureReply("another", 0, "Next?", "C"))))
	row, err := inspectWorkspaceFile("codex", path)
	if err != nil || row.Summary != "Which?" || row.Title != "Which?" {
		t.Fatal("directory summary", err)
	}
	got, err := readWorkspaceFile(t.Context(), row)
	if err != nil || len(got) != 2 || got[0].Blocks[0].Text != "Which?\n\nB" || got[1].Blocks[0].Text != "Next?\n\nC" {
		t.Fatal("file projection", err)
	}
}

func TestWorkspaceCodexAnswerWithdrawal(t *testing.T) {
	for _, mode := range []string{"complete", "pending", "partial", "different call", "different daemon", "different title", "decision recorded", "assistant", "duplicate", "unknown shape"} {
		t.Run(mode, func(t *testing.T) {
			s := testStore(t)
			id, _ := s.installation()
			p := testPair(id, "")
			if err := s.savePair(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			hook := questionHook(true)
			hook.ToolInput = json.RawMessage(`{"questions":[{"title":"One?"},{"title":"Two?"}]}`)
			source := codexRuntimeSource{Installation: id, Home: "/fixture", Transcript: hook.TranscriptPath, PeerPID: 123, PeerBirth: "before"}
			a, r := questionReceipt(t, hook, &source, p)
			if mode == "pending" {
				r.State = "pending"
				r.UnavailableReason = ""
			}
			if mode == "decision recorded" {
				r.State = "decision_recorded"
				r.Frame = &InteractionFrame{}
			}
			if ok, err := registerInteractionWaitLocked(s, r, a); err != nil || !ok {
				t.Fatal(err)
			}
			o := codexObservation{source: source, row: workspaceSession{NativeID: hook.SessionID}}
			role, call, title := "user", hook.ToolUseID, "One?"
			switch mode {
			case "different daemon":
				o.source.PeerBirth = "after"
			case "different call":
				call = "unknown"
			case "different title":
				title = "changed"
			case "assistant":
				role = "assistant"
			}
			answer := fixtureReply(call, 0, title, "A")
			if mode == "unknown shape" {
				answer.Item = "unknown"
			}
			observe := func(reply codexReply) {
				o.observe(providerMsg("id", role, 1, providerTextBlock(role, fixtureEnvelope(reply))))
			}
			observe(answer)
			if mode == "duplicate" {
				observe(answer)
			}
			if mode != "partial" {
				observe(fixtureReply(call, 1, "Two?", "B"))
			}
			if err := o.withdrawAnswered(s); err != nil {
				t.Fatal(err)
			}
			current, err := interactionRead(s, r.RequestID)
			if err != nil {
				t.Fatal(err)
			}
			db, err := loadRuns(s)
			if err != nil {
				t.Fatal(err)
			}
			if mode == "complete" || mode == "pending" {
				if current.State != "native_cancelled" || current.RequestJSON != "" || len(db.Intents) != 0 || len(db.Runs) != 0 {
					t.Fatal("stale prompt survived")
				}
			} else if current.State != r.State || current.RequestJSON != r.RequestJSON || len(db.Runs) != 1 {
				t.Fatal("withdrew an unrelated prompt")
			}
		})
	}
}

func TestWorkspaceCodexHistoryMetadata(t *testing.T) {
	f := newWorkspaceFixture(t)
	w := workspaceSession{ID: digest("chat"), NativeID: newRuntimeUUID(), Agent: "codex", Source: "external", Binding: digest("binding"), Directory: f.dir,
		Title: "name", State: "working", Updated: 1, Revision: digest("old"), Actions: []string{"interrupt"}, Pinned: true, Muted: true}
	q := f.frame("history", &w)
	ctx, err := f.srv.localWorkspaceGate(f.ctx, q, "inspect")
	if err != nil {
		t.Fatal(err)
	}
	idx, err := f.srv.loadWorkspace(q)
	if err != nil {
		t.Fatal(err)
	}
	prior := &workspaceRow{Name: "mine"}
	prior.setNative(w)
	idx.Rows[w.ID] = prior
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	w.Pinned, w.Muted = false, false
	w.Updated++
	progress, err := f.srv.currentHistoryRow(ctx, f.pair[0], q, prior, codexObservation{row: w}, w.preview())
	if err != nil || progress.Session.Updated != w.Updated || progress.Session.Revision != prior.Session.Revision {
		t.Fatal("same-turn output did not advance the directory timestamp", err)
	}
	prior = progress
	w.State, w.Revision, w.Updated, w.Actions = "idle", digest("new"), 3, []string{"reply"}
	obs := codexObservation{row: w}
	cur, err := f.srv.currentHistoryRow(ctx, f.pair[0], q, prior, obs, w.preview())
	if err != nil {
		t.Fatal(err)
	}
	shown := cur.public(f.pair[0])
	if shown.Title != "mine" || !shown.Pinned || !shown.Muted || !shown.Unread || shown.State != "idle" || shown.Actions[0] != "reply" || shown.Revision == prior.public(f.pair[0]).Revision {
		t.Fatal("stale action or lost local settings")
	}
	if _, err = f.srv.currentHistoryRow(ctx, f.pair[0], q, prior, obs, w.preview()); !errors.Is(err, errWorkspaceAdvanced) {
		t.Fatal("concurrent update overwritten", err)
	}
}

func TestWorkspaceCodexSharedAnswerHistory(t *testing.T) {
	root, _ := workspaceProviderFixture(t)
	id := newRuntimeUUID()
	reply := fixtureEnvelope(fixtureReply("original", 0, "Which?", "A"))
	thread := workspaceThread{ID: id, SessionID: id, Source: json.RawMessage(`"cli"`), Cwd: root + "/project", Preview: reply, UpdatedAt: 123}
	thread.Status.Type = "idle"
	rpc := codexTestRPC(t, func(req map[string]json.RawMessage) (any, bool) {
		switch string(req["method"]) {
		case `"thread/read"`:
			return map[string]any{"thread": thread}, true
		case `"thread/turns/list"`:
			return map[string]any{"data": []any{map[string]any{"id": "turn", "startedAt": 123, "items": []any{
				map[string]any{"id": "message", "type": "userMessage", "content": []any{map[string]string{"type": "text", "text": reply}}},
			}}}}, true
		}
		t.Error("unexpected RPC")
		return nil, false
	})
	c := &workspaceCodex{codexRPC: rpc}
	w := thread.row(c, workspaceTurn{})
	w.State = "working"
	var o codexObservation
	msgs, _, err := c.history(t.Context(), w, &o)
	if err != nil || len(msgs) != 1 || msgs[0].Blocks[0].Text != "Which?\n\nA" || o.questions["original"][0] != "Which?" ||
		o.row.Title != "Which?" || o.row.Summary != "Which?" || o.row.State != "idle" || o.source.PeerPID != rpc.peerPID {
		t.Fatal("lost reply or thread metadata", err)
	}
}
