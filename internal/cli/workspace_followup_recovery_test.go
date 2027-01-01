package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

type followupFixtureState struct {
	*workspaceFixture
	input    workspaceQueued
	w        workspaceSession
	question workspaceRequest
	job      *workspaceJob
}

func followupSession(t *testing.T, active bool) followupFixtureState {
	t.Helper()
	f := newWorkspaceFixture(t)
	input, session := f.completedSession(t)
	thread := newRuntimeUUID()
	path := filepath.Join(os.Getenv("CODEX_HOME"), "sessions/2026/03/03/rollout-2026-03-03T12-13-14-"+thread+".jsonl")
	providerFixtureFile(t, path, fmt.Sprintf(`{"type":"session_meta","payload":{"source":"cli","id":%q,"cwd":%q}}`+"\n", thread, f.dir))
	w, err := inspectWorkspaceFile("codex", path)
	if err != nil {
		t.Fatal(err)
	}
	w.ID, w.Source, w.State = session.ID, "managed", "idle"
	question, ok := codexFollowupRequest(w, newRuntimeUUID(), json.RawMessage(followupFixture))
	if !ok {
		t.Fatal("question unavailable")
	}
	idx, err := f.srv.loadWorkspace(input.q)
	if err != nil {
		t.Fatal(err)
	}
	row := idx.Rows[w.ID]
	job := &workspaceJob{op: input.q.Operation}
	if active {
		w.State = "working"
		row.Active, row.Epoch = job.op, f.srv.runtime.Epoch
		idx.Claims[job.op] = workspaceClaim{State: "working", SessionID: w.ID, Epoch: row.Epoch, Hash: runtimeWatchHash(input.q), Binding: accessBinding(input.gate.Pair), Created: time.Now().Unix()}
		f.srv.board.active = map[string]*workspaceJob{w.ID: job}
	}
	row.setNative(w)
	row.Followups = []workspaceFollowup{{Call: question.followupCall, Request: question}}
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	return followupFixtureState{f, input, w, question, job}
}

func (f followupFixtureState) answer(t *testing.T, action string) workspaceRequestFrame {
	t.Helper()
	page := f.call(t, "inspect", f.frame("history", &f.w))
	if page.Session == nil || len(page.Followups) != 1 {
		t.Fatal("missing card", page.Error)
	}
	q := f.frame(action, page.Session)
	q.RequestID = f.question.ID
	q.Answers = map[string]json.RawMessage{"q1": json.RawMessage(`"private-choice"`), "q2": json.RawMessage(`"private-reason"`)}
	return q
}

func (f followupFixtureState) appendEvent(t *testing.T, kind, thread string, answer codexReply) {
	t.Helper()
	file, err := os.OpenFile(f.w.Storage, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if kind == "item_completed" {
		if _, err := fmt.Fprintf(file, `{"type":"event_msg","payload":{"type":"item_completed","thread_id":%q,"turn_id":"turn","item":{"type":"UserMessage","id":"msg","content":[{"type":"text","text":%q}]}}}`+"\n", thread, fixtureEnvelope(answer)); err != nil {
			t.Fatal(err)
		}
		return
	}
	if _, err := fmt.Fprintf(file, `{"type":"event_msg","payload":{"type":%q,"thread_id":%q,"message":%q}}`+"\n", kind, thread, fixtureEnvelope(answer)); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceFollowupRelease(t *testing.T) {
	for _, mode := range []string{"interrupted", "failed", "restarted", "abandoned", "before submission", "uncertain"} {
		t.Run(mode, func(t *testing.T) {
			f := followupSession(t, true)
			answer := f.answer(t, "queue")
			if got := f.relay(t, "send", answer); got.State != "queued" || got.Session == nil || got.Session.HasFollowups {
				t.Fatal("reservation", got.Error)
			}
			if raw, err := os.ReadFile(answer.indexPath(f.srv.store)); err != nil || bytes.Contains(raw, []byte("private-")) {
				t.Fatal("queued answers persisted")
			}
			if page := f.call(t, "inspect", f.frame("history", &f.w)); len(page.Followups) != 0 {
				t.Fatal("reserved question still visible")
			}
			switch mode {
			case "interrupted", "failed":
				if mode == "interrupted" {
					f.job.stop = "interrupt"
				}
				_, advance, _, _ := f.srv.finishWorkspaceTurn(f.w, f.input, f.job, workspaceProviderResult{Session: f.w}, errors.New("turn_failed"))
				if advance {
					t.Fatal("advanced cancelled answer")
				}
			case "abandoned":
				f.srv.board.markAbandoned(f.w.ID, answer.Operation, true)
			default:
				if mode != "restarted" {
					next, advance, w, _ := f.srv.finishWorkspaceTurn(f.w, f.input, f.job, workspaceProviderResult{State: "completed", Session: f.w}, nil)
					if !advance {
						t.Fatal("queue not advanced")
					}
					if mode == "uncertain" {
						ctx := withWorkspaceAPI(context.WithValue(f.ctx, runtimeBusinessContextKey{}, &next.gate), f.api)
						if err := f.srv.consumeFollowup(ctx, next.q, w, w.Storage); err != nil {
							t.Fatal(err)
						}
					}
				}
				f.srv.board.active = nil
				f.srv.runtime.Epoch = newRuntimeUUID()
				if err := saveRuntimeRecord(f.srv.store, digest(f.srv.runtime.APIURL), f.srv.runtime); err != nil {
					t.Fatal(err)
				}
			}
			status := f.call(t, "status", workspaceRequestFrame{agentSessionID: answer.agentSessionID})
			page := f.call(t, "inspect", f.frame("history", &f.w))
			if mode == "uncertain" {
				if status.State != "unknown" || len(page.Followups) != 0 {
					t.Fatal("uncertain delivery reopened a question", status.State, status.Error)
				}
				return
			}
			if status.State != "failed" || status.Error != "queue_cancelled" || len(page.Followups) != 1 || page.Followups[0].ID != answer.RequestID || !page.Session.HasFollowups {
				t.Fatal("lost cancelled question", status.State, status.Error, page.Error)
			}
			if got := f.call(t, "send", answer); got.Error != "queue_cancelled" {
				t.Fatal("old request replayed", got.State, got.Error)
			}
			if (mode == "interrupted" || mode == "before submission") && !slices.Contains(page.Session.Actions, "resume") {
				t.Fatal("interrupted question cannot be resumed")
			}
		})
	}
}

func TestWorkspaceFollowupDesktopAnswers(t *testing.T) {
	f := followupSession(t, false)
	old := f.answer(t, "reply")
	first := fixtureReply(f.question.followupCall, 0, "Pick a letter?", "A")
	f.appendEvent(t, "agent_message", f.w.NativeID, first)
	f.appendEvent(t, "user_message", newRuntimeUUID(), first)
	f.appendEvent(t, "user_message", f.w.NativeID, fixtureReply("foreign", 0, "Pick a letter?", "A"))
	f.appendEvent(t, "user_message", f.w.NativeID, fixtureReply(f.question.followupCall, 1, "wrong", "C"))
	if page := f.call(t, "inspect", f.frame("history", &f.w)); len(page.Followups) != 1 || len(page.Followups[0].Fields) != 2 {
		t.Fatal("unrelated observation retired a question")
	}
	f.appendEvent(t, "user_message", f.w.NativeID, first)
	f.appendEvent(t, "item_completed", f.w.NativeID, first)
	if receipt := f.call(t, "send", old); receipt.Error != "session_changed" {
		t.Fatal("stale answer accepted", receipt.State, receipt.Error)
	}
	page := f.call(t, "inspect", f.frame("history", &f.w))
	if len(page.Followups) != 1 || len(page.Followups[0].Fields) != 1 || page.Followups[0].Fields[0].ID != "q2" || page.Session.Revision == old.Revision {
		t.Fatal("partial retirement failed", page.Error)
	}
	idx, err := f.srv.loadWorkspace(old)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := idx.Rows[f.w.ID].Followups[0].answer(map[string]json.RawMessage{"q2": json.RawMessage(`"answer"`)})
	if err != nil || len(codexReplies(raw)) != 1 {
		t.Fatal("remaining answer", err)
	}
	if _, index, ok := codexReplies(raw)[0].identity(); !ok || index != 1 {
		t.Fatal("renumbered original question")
	}
}

func TestWorkspaceFollowupDesktopAnswerBeforeQueue(t *testing.T) {
	f := followupSession(t, true)
	answer := f.answer(t, "queue")
	f.appendEvent(t, "user_message", f.w.NativeID, fixtureReply(f.question.followupCall, 0, "Pick a letter?", "A"))
	if receipt := f.call(t, "send", answer); receipt.Error != "session_changed" || len(f.job.pending) != 0 {
		t.Fatal("stale reply queued", receipt.State, receipt.Error)
	}
}

func TestWorkspaceFollowupDirectoryAndSubmission(t *testing.T) {
	for _, mode := range []string{"directory", "queued", "replacement"} {
		t.Run(mode, func(t *testing.T) {
			f := followupSession(t, mode == "queued")
			var next workspaceQueued
			var w workspaceSession
			if mode == "queued" {
				answer := f.answer(t, "queue")
				if receipt := f.call(t, "send", answer); receipt.State != "queued" {
					t.Fatal(receipt.Error)
				}
				var advance bool
				next, advance, w, _ = f.srv.finishWorkspaceTurn(f.w, f.input, f.job, workspaceProviderResult{Session: f.w, State: "completed"}, nil)
				if !advance {
					t.Fatal("queue not advanced")
				}
			}
			if mode == "replacement" {
				raw, err := os.ReadFile(f.w.Storage)
				if err != nil || os.Rename(f.w.Storage, f.w.Storage+".original") != nil {
					t.Fatal("rollout fixture")
				}
				providerFixtureFile(t, f.w.Storage, string(raw))
			}
			for i, field := range f.question.Fields {
				f.appendEvent(t, "user_message", f.w.NativeID, fixtureReply(f.question.followupCall, i, field.Label, "answer"))
			}
			switch mode {
			case "replacement":
				page := f.call(t, "inspect", f.frame("history", &f.w))
				if len(page.Followups) != 1 {
					t.Fatal("unverified replacement retired a card")
				}
				if receipt := f.call(t, "send", f.answer(t, "reply")); receipt.Error != "target_unverified" {
					t.Fatal("replacement accepted", receipt.Error)
				}
				return
			case "queued":
				ctx := withWorkspaceAPI(context.WithValue(f.ctx, runtimeBusinessContextKey{}, &next.gate), f.api)
				if err := f.srv.consumeFollowup(ctx, next.q, w, w.Storage); !errors.Is(err, errProviderChanged) {
					t.Fatal("late answer not detected", err)
				}
				f.srv.finishWorkspaceTurn(w, next, f.job, workspaceProviderResult{Session: w}, errProviderChanged)
			case "directory":
				list := f.call(t, "inspect", f.frame("list", nil))
				if len(list.Sessions) != 1 || list.Sessions[0].HasFollowups || list.AttentionCount == nil || *list.AttentionCount != 0 {
					t.Fatal("stale directory", list.Error)
				}
			}
			page := f.call(t, "inspect", f.frame("history", &f.w))
			if page.Session == nil || page.Session.HasFollowups || len(page.Followups) != 0 {
				t.Fatal("card revived", page.Error)
			}
		})
	}
}

func TestWorkspaceFollowupDesktopSingleAnswer(t *testing.T) {
	f := followupSession(t, false)
	reply, err := json.Marshal(fixtureReply(f.question.followupCall, 1, "Why?", "Answer from IDE"))
	if err != nil {
		t.Fatal(err)
	}
	text := "# Context from my IDE setup:\nEditor\n## My request for Codex:\n" + codexReplyStart + string(reply) + codexReplyEnd
	if codexPreview(text) != "Why?" || codexReplies(text) != nil {
		t.Fatal("desktop format affected hook matching or preview")
	}
	file, err := os.OpenFile(f.w.Storage, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fmt.Fprintf(file, `{"type":"event_msg","payload":{"type":"user_message","message":%q}}`+"\n", text)
	if file.Close() != nil || err != nil {
		t.Fatal("write desktop event")
	}
	page := f.call(t, "inspect", f.frame("history", &f.w))
	if len(page.Followups) != 1 || len(page.Followups[0].Fields) != 1 || page.Followups[0].Fields[0].ID != "q1" ||
		len(page.Messages) != 1 || page.Messages[0].Blocks[0].Text != "Why?\n\nAnswer from IDE" {
		t.Fatal("single answer missing or duplicated", page.Error)
	}
}
