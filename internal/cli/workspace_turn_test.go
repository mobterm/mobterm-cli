package cli

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Run through the real launcher, monitor, queue, and journal. The child
// accepts a resumed turn too, so an accidental second submission is visible.
func codexTurnFixture(t *testing.T, f *workspaceFixture, status string, tools int) workspaceRequestFrame {
	t.Helper()
	home := os.Getenv("CODEX_HOME")
	if err := os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo 'codex-cli 0.180.0'; exit 0; fi
thread='{"id":"%[1]s","sessionId":"%[1]s","cwd":%[2]q,"source":"cli","status":{"type":"idle"}}'
while IFS= read -r request; do
  case "$request" in
    *'"method":"initialize"'*) echo '{"id":1,"result":{"userAgent":"codex/0.180.0","codexHome":%[3]q}}' ;;
    *'"method":"thread/start"'*|*'"method":"thread/read"'*) echo '{"id":2,"result":{"thread":'"$thread"'}}'; id=3 ;;
    *'"method":"thread/resume"'*) echo '{"id":3,"result":{"thread":'"$thread"'}}'; id=4 ;;
    *'"method":"turn/start"'*)
      echo start >> calls
      echo '{"id":'"$id"',"result":{"turn":{"id":"turn","status":"inProgress"}}}'
      while [ ! -f finish ]; do sleep 0.05; done
      i=0
      while [ "$i" -lt %[4]d ]; do
        echo '{"method":"item/completed","params":{"threadId":"%[1]s","turnId":"turn","item":{"type":"commandExecution","id":"tool-'"$i"'","status":"completed"}}}'
        i=$((i+1))
      done
      echo '{"method":"item/agentMessage/delta","params":{"threadId":"%[1]s","turnId":"turn","itemId":"reply","delta":"Draft"}}'
      echo '{"method":"item/completed","params":{"threadId":"%[1]s","turnId":"turn","item":{"type":"agentMessage","id":"reply","text":"Final answer"}}}'
      echo '{"method":"turn/completed","params":{"threadId":"%[1]s","turn":{"id":"turn","status":"%[5]s"}}}'
      exit 0 ;;
  esac
done
`, newRuntimeUUID(), f.dir, home, tools, status)
	if err := os.WriteFile(filepath.Join(f.dir, "codex"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	create := f.frame("create", nil)
	create.Agent, create.Directory, create.Text = "codex", f.dir, "First"
	return create
}

func TestAgentWorkspaceProviderInterruptCancelsQueue(t *testing.T) {
	f := newWorkspaceFixture(t)
	var completionChecks atomic.Int32
	previous := f.api.Client.Transport
	f.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/capabilities") {
			completionChecks.Add(1)
		}
		return previous.RoundTrip(req)
	})
	create := codexTurnFixture(t, f, "interrupted", 0)
	first := f.call(t, "send", create)
	if first.State != "working" || first.Session == nil {
		t.Fatal("create failed", first.Error)
	}
	f.until(t, func() bool {
		if _, err := os.Stat(filepath.Join(f.dir, "calls")); err == nil {
			return true
		}
		if got := f.call(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID}); got.State != "working" {
			t.Fatal("launcher failed", got.State, got.Error)
		}
		return false
	})
	queued := f.frame("queue", first.Session)
	queued.Text = "Second"
	if got := f.relay(t, "send", queued); got.State != "queued" {
		t.Fatal("enqueue", got.Error)
	}
	if err := os.WriteFile(filepath.Join(f.dir, "finish"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	f.srv.jobs.Wait()
	turn := f.relay(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID})
	if turn.State != "failed" || turn.Error != "turn_interrupted" || turn.Session == nil || turn.Session.State != "stopped" || turn.Session.Queued != 0 || !slices.Contains(turn.Session.Actions, "resume") {
		t.Fatal("interrupted turn", turn.State, turn.Error, turn.Session)
	}
	for _, got := range []workspaceReceipt{f.call(t, "status", workspaceRequestFrame{agentSessionID: queued.agentSessionID}), f.call(t, "send", queued)} {
		if got.State != "failed" || got.Error != "queue_cancelled" {
			t.Fatal("queued message survived", got.State, got.Error)
		}
	}
	calls, err := os.ReadFile(filepath.Join(f.dir, "calls"))
	if err != nil || string(calls) != "start\n" || completionChecks.Load() != 0 {
		t.Fatal("unexpected submission or completion notification", len(calls), completionChecks.Load(), err)
	}
}

func TestAgentWorkspaceLongCodexTurnRetainsFinalAnswer(t *testing.T) {
	for _, count := range []int{workspaceTurnLimit - 1, workspaceTurnLimit, 2 * workspaceTurnLimit} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			f := newWorkspaceFixture(t)
			create := codexTurnFixture(t, f, "completed", count)
			if err := os.WriteFile(filepath.Join(f.dir, "finish"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if first := f.call(t, "send", create); first.State != "working" {
				t.Fatal(first.Error)
			}
			f.srv.jobs.Wait()
			got := f.call(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID})
			if got.State != "completed" || got.Session == nil || got.Session.Summary != "Final answer" {
				t.Fatal(got.State, got.Error, got.Session)
			}
			history, err := loadWorkspaceHistory(f.srv.store, got.Session.ID)
			if err != nil || len(history) > workspaceTurnLimit+1 || len(history) < 3 || history[0].Role != "user" || history[len(history)-1].Blocks[0].Text != "Final answer" {
				t.Fatal("invalid retained history", len(history), err)
			}
			var notices int
			seen := map[string]bool{}
			for _, m := range history {
				if seen[m.ID] || m.Blocks[0].Text == "Draft" {
					t.Fatal("stale or duplicate item")
				}
				seen[m.ID] = true
				if m.Role == "system" && m.Blocks[0].State == "truncated" {
					notices++
				}
			}
			if (count < workspaceTurnLimit && notices != 0) || (count >= workspaceTurnLimit && notices != 1) {
				t.Fatal("missing or unexpected truncation marker", notices)
			}
			page := f.relay(t, "inspect", f.frame("history", got.Session))
			if len(page.Messages) == 0 || page.Messages[len(page.Messages)-1].Blocks[0].Text != "Final answer" {
				t.Fatal("last page lost reply", page.Error)
			}
		})
	}
}

func TestAgentWorkspaceStreamRetainsTextAcrossWindowChanges(t *testing.T) {
	for _, terminal := range []bool{false, true} {
		out := workspaceProviderResult{Session: workspaceSession{Agent: "claude", NativeID: newRuntimeUUID()}}
		s := workspaceCLIStream{out: &out, operation: newRuntimeUUID()}
		if !terminal {
			s.publish(providerMsg(s.key(), "assistant", 0, workspaceBlock{Kind: "tool", Name: "Read"}, providerTextBlock("assistant", "Final answer")))
		}
		for i := 0; i < 2*workspaceTurnLimit; i++ {
			key := s.key()
			s.publish(providerMsg(key, "tool", 0, workspaceBlock{Kind: "tool", State: "running"}))
			s.publish(providerMsg(key, "tool", 0, workspaceBlock{Kind: "tool", State: "completed"}))
		}
		result := fmt.Sprintf(`{"type":"result","subtype":"success","session_id":%q,"result":"Final answer"}`, out.Session.NativeID)
		if err := s.consume([]byte(result)); err != nil {
			t.Fatal(err)
		}
		out.summarizeReply()
		if out.Session.Summary != "Final answer" || len(out.Messages) > workspaceTurnLimit || len(s.positions) != len(out.Messages) || !turnTruncationNotice(out.Messages[0]) {
			t.Fatal("stream did not preserve its latest answer", terminal, len(out.Messages))
		}
		answers := 0
		for i, m := range out.Messages {
			if m.Role == "assistant" {
				answers++
			}
			if s.positions[m.ID] != i || m.Role == "tool" && m.Blocks[0].State != "completed" {
				t.Fatal("stale stream item", i)
			}
		}
		if answers != 1 {
			t.Fatal("duplicated terminal result", answers)
		}
	}
}

func TestAgentWorkspaceStreamWindowInvalidatesPreviousEpoch(t *testing.T) {
	f := newWorkspaceFixture(t)
	w := workspaceSession{ID: digest("window"), Agent: "codex", State: "working", Source: "managed"}
	q := f.frame("history", &w)
	q.Limit = 3
	prompt := providerMsg("prompt", "user", 1, providerTextBlock("user", "Test"))
	live := []workspaceMessage{prompt}
	out := workspaceProviderResult{}
	stream := workspaceCLIStream{out: &out, emit: func(m workspaceMessage) {
		live = trimWorkspaceTurn(upsertWorkspaceMessage(live, m))
	}}
	for i := 0; i < workspaceTurnLimit; i++ {
		stream.publish(providerMsg(stream.key(), "tool", 2, workspaceBlock{Kind: "tool", State: "completed"}))
	}
	var timeline workspaceTimeline
	page := func() workspaceReceipt {
		got := timeline.page(f.srv.store, q, w, live, nil)
		q.AfterEpoch, q.AfterSequence = got.Epoch, &got.Sequence
		return got
	}
	first := page()
	stream.publish(providerMsg("reply", "assistant", 3, providerTextBlock("assistant", "Draft")))
	next := page()
	if next.Delta || len(next.Messages) != 3 || next.Epoch == first.Epoch || next.Messages[1].ID != first.Messages[2].ID || !turnTruncationNotice(live[1]) {
		t.Fatal("a removed history prefix must invalidate the old delta")
	}
	stream.publish(providerMsg("reply", "assistant", 3, providerTextBlock("assistant", "Done")))
	live = mergeWorkspaceTurn(live, out.Messages)
	final := page()
	if !final.Delta || len(final.Messages) != 1 || final.Messages[0].ID != next.Messages[2].ID || final.Messages[0].Blocks[0].Text != "Done" || live[0].ID != prompt.ID || !turnTruncationNotice(live[1]) {
		t.Fatal("finishing the reply changed message identity or order")
	}
}

func TestAgentWorkspaceFinishingFailureRetiresWorker(t *testing.T) {
	for _, failure := range []string{"lock", "save"} {
		t.Run(failure, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			first := f.frame("create", nil)
			first.Agent, first.Directory, first.Text = "codex", f.dir, "Test"
			w := workspaceSession{ID: digest("working session"), Source: "managed", Agent: "codex", NativeID: newRuntimeUUID(), Directory: f.dir, State: "working", Title: "Test"}
			r := &workspaceRow{Active: first.Operation, Epoch: f.srv.runtime.Epoch, Stamp: first.Operation, Project: conversationWorkspace(f.dir)}
			r.setNative(w)
			idx, err := f.srv.loadWorkspace(first)
			if err != nil {
				t.Fatal(err)
			}
			idx.Rows[w.ID] = r
			idx.Claims[first.Operation] = workspaceClaim{Created: time.Now().Unix(), Binding: accessBinding(f.pair[0]), Hash: runtimeWatchHash(first), Epoch: r.Epoch, SessionID: w.ID, State: "working"}
			if err := idx.save(f.srv.store); err != nil {
				t.Fatal(err)
			}
			job := &workspaceJob{op: first.Operation}
			f.srv.board.active = map[string]*workspaceJob{w.ID: job}
			session := r.public(f.pair[0])
			next := f.frame("queue", &session)
			next.Text = "Next"
			job.finishing = true
			if got := f.call(t, "send", next); got.Error != "session_busy" {
				t.Fatal("accepted queue while worker was exiting", got.State, got.Error)
			}
			job.finishing = false
			if got := f.call(t, "send", next); got.State != "queued" {
				t.Fatal("enqueue", got.Error)
			}
			input := workspaceQueued{q: first, gate: runtimeBusinessGate{Pair: f.pair[0]}}
			unlock := func() {}
			if failure == "lock" {
				unlock, err = f.srv.store.lock(f.ctx)
				if err != nil {
					t.Fatal(err)
				}
			} else {
				w.Summary = strings.Repeat("s", workspaceIndexLimit)
			}
			_, advance, _, push := f.srv.finishWorkspaceTurn(w, input, job, workspaceProviderResult{State: "completed", Session: w}, nil)
			unlock()
			if advance || push || len(f.srv.board.active) != 0 {
				t.Fatal("failed worker retained its slot")
			}
			view := f.call(t, "inspect", f.frame("history", &session))
			if view.Session == nil || view.Session.State != "unknown" || view.Session.Queued != 0 || slices.Contains(view.Session.Actions, "queue") {
				t.Fatal("stale session", view.Error, view.Session)
			}
			if got := f.relay(t, "status", workspaceRequestFrame{agentSessionID: first.agentSessionID}); got.State != "unknown" || got.Error != "outcome_unknown" {
				t.Fatal("old turn stuck", got.State, got.Error)
			}
			if got := f.call(t, "status", workspaceRequestFrame{agentSessionID: next.agentSessionID}); got.State != "failed" || got.Error != "queue_cancelled" {
				t.Fatal("queued turn stuck", got.State, got.Error)
			}
			recovered, err := readWorkspaceIndex(f.srv.store, first)
			if err != nil || recovered.Rows[w.ID].Active != "" || recovered.Claims[first.Operation].Epoch != "" || recovered.Claims[next.Operation].Error != "queue_cancelled" || len(f.srv.board.abandoned) != 0 {
				t.Fatal("repair was not persisted", err)
			}
			more := f.frame("queue", view.Session)
			more.Text = "Do not enqueue"
			if got := f.call(t, "send", more); got.State == "queued" {
				t.Fatal("abandoned queue accepted new request")
			}
		})
	}
}

func TestAgentWorkspaceAbandonedAfterIndexRename(t *testing.T) {
	// A directory sync error can leave the replacement index visible even
	// though the worker never got permission to start its next provider.
	f := newWorkspaceFixture(t)
	first, next, control := f.frame("create", nil), f.frame("queue", nil), f.frame("respond", nil)
	idx, err := f.srv.loadWorkspace(first)
	if err != nil {
		t.Fatal(err)
	}
	id := digest("advanced worker")
	epoch := f.srv.runtime.Epoch
	idx.Rows[id] = &workspaceRow{Session: workspaceSession{ID: id, Agent: "codex", Source: "managed", State: "working"}, Active: next.Operation, Epoch: epoch}
	for _, q := range []workspaceRequestFrame{first, next, control} {
		a := workspaceClaim{Created: time.Now().Unix(), Hash: runtimeWatchHash(q), Binding: accessBinding(f.pair[0]), SessionID: id, Epoch: epoch}
		switch q.Action {
		case "create":
			a.State, a.Epoch = "completed", ""
		case "queue":
			a.State = "working"
		case "respond":
			a.State, a.Error = "unknown", "outcome_unknown"
		}
		idx.Claims[q.Operation] = a
	}
	if err = idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	f.srv.board.abandoned = map[string]workspaceAbandoned{first.Operation: {session: id}, next.Operation: {session: id, queued: true}}
	got := f.call(t, "status", workspaceRequestFrame{agentSessionID: next.agentSessionID})
	if got.State != "failed" || got.Error != "queue_cancelled" || got.Session == nil || got.Session.State != "unknown" {
		t.Fatal("resurrected unstarted message", got.State, got.Error)
	}
	recovered, err := readWorkspaceIndex(f.srv.store, first)
	if err != nil || recovered.Rows[id].Active != "" || recovered.Claims[first.Operation].State != "completed" || recovered.Claims[control.Operation].Epoch != epoch {
		t.Fatal("recovery changed another decision", err)
	}
}

func TestAgentWorkspaceFailedEnqueueLeavesOtherMessagesIntact(t *testing.T) {
	f := newWorkspaceFixture(t)
	first, waiting, lost := f.frame("create", nil), f.frame("queue", nil), f.frame("queue", nil)
	idx, err := f.srv.loadWorkspace(first)
	if err != nil {
		t.Fatal(err)
	}
	id := digest("enqueue")
	epoch := f.srv.runtime.Epoch
	idx.Rows[id] = &workspaceRow{Session: workspaceSession{ID: id, Agent: "codex", Source: "managed", State: "working", Queued: 2}, Active: first.Operation, Epoch: epoch}
	for _, q := range []workspaceRequestFrame{first, waiting, lost} {
		a := workspaceClaim{Created: time.Now().Unix(), Hash: runtimeWatchHash(q), Binding: accessBinding(f.pair[0]), SessionID: id, Epoch: epoch, State: "queued"}
		if q.Action == "create" {
			a.State = "working"
		}
		idx.Claims[q.Operation] = a
	}
	if err = idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	f.srv.board.mu.Lock()
	f.srv.board.markAbandoned(id, lost.Operation, true)
	f.srv.board.mu.Unlock()
	got := f.call(t, "status", workspaceRequestFrame{agentSessionID: lost.agentSessionID})
	if got.State != "failed" || got.Error != "queue_cancelled" || got.Session == nil || got.Session.Queued != 1 || got.Session.State != "working" {
		t.Fatal("cancelled the wrong queued message", got.State, got.Error)
	}
	recovered, err := readWorkspaceIndex(f.srv.store, first)
	if err != nil || recovered.Rows[id].Active != first.Operation || recovered.Claims[first.Operation].State != "working" || recovered.Claims[waiting.Operation].State != "queued" || recovered.Rows[id].Session.Queued != 1 {
		t.Fatal("unrelated worker or queued message changed", err)
	}
}

func TestAgentWorkspaceToolDuringAssistantPreview(t *testing.T) {
	for _, agent := range []string{"claude", "pi"} {
		t.Run(agent, func(t *testing.T) {
			out := workspaceProviderResult{Session: workspaceSession{Agent: agent, NativeID: newRuntimeUUID()}}
			var live []workspaceMessage
			stream := workspaceCLIStream{out: &out, operation: newRuntimeUUID(), emit: func(m workspaceMessage) {
				live = upsertWorkspaceMessage(live, m)
			}}
			stream.delta("Draft")
			id := live[0].ID
			if agent == "pi" {
				p := workspacePiRPC{started: true}
				for _, event := range []string{
					`{"type":"tool_execution_start","toolCallId":"read_1","toolName":"read"}`,
					`{"type":"message_end","message":{"role":"assistant","content":"Final"}}`,
				} {
					if err := p.receive(t.Context(), &stream, []byte(event), nil, nil); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				for _, event := range []string{
					`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","content":[{"type":"image","data":"` + providerFixturePNG + `"}]}]}}`,
					`{"type":"assistant","message":{"role":"assistant","content":"Final"}}`,
				} {
					if err := stream.consume([]byte(event)); err != nil {
						t.Fatal(err)
					}
				}
			}
			got := mergeWorkspaceTurn(live, out.Messages)
			if len(got) != 2 || got[0].ID != id || got[0].Blocks[0].Text != "Final" || got[1].Role != "tool" {
				t.Fatal("a tool consumed the preview ID or left a duplicate draft")
			}
		})
	}
}

func TestAgentWorkspaceCorrelatesLiveToolResults(t *testing.T) {
	for _, agent := range []string{"claude", "pi"} {
		t.Run(agent, func(t *testing.T) {
			out := workspaceProviderResult{Session: workspaceSession{Agent: agent, NativeID: newRuntimeUUID()}}
			var events []workspaceMessage
			stream := workspaceCLIStream{out: &out, operation: newRuntimeUUID(), emit: func(m workspaceMessage) { events = append(events, m) }}
			if agent == "pi" {
				pi := workspacePiRPC{started: true}
				for _, raw := range []string{
					`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"reply"},{"type":"toolCall","id":"a","name":"read","arguments":{"path":"a.txt"}},{"type":"toolCall","id":"b","name":"read","arguments":{"path":"b.txt"}}]}}`,
					`{"type":"tool_execution_start","toolCallId":"a","toolName":"read","args":{"path":"a.txt"}}`,
					`{"type":"tool_execution_end","toolCallId":"b","toolName":"read","isError":true,"result":{"content":[{"type":"text","text":"not found"}]}}`,
					`{"type":"tool_execution_end","toolCallId":"a","toolName":"read","result":{"content":[{"type":"text","text":"one"},{"type":"text","text":"two"}]}}`,
				} {
					if err := pi.receive(t.Context(), &stream, []byte(raw), nil, nil); err != nil {
						t.Fatal(err)
					}
				}
			} else {
				for _, raw := range []string{
					`{"type":"assistant","message":{"role":"assistant","content":[{"type":"text","text":"reply"},{"type":"tool_use","id":"a","name":"Read","input":{"path":"a.txt"}},{"type":"tool_use","id":"b","name":"Read","input":{"path":"b.txt"}}]}}`,
					`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"orphan","content":"hidden"},{"type":"tool_result","tool_use_id":"b","is_error":true,"content":"not found"},{"type":"tool_result","tool_use_id":"a","content":[{"type":"text","text":"one"},{"type":"thinking","text":"hidden"},{"type":"text","text":"two"}]}]}}`,
				} {
					if err := stream.consume([]byte(raw)); err != nil {
						t.Fatal(err)
					}
				}
			}
			out.summarizeReply()
			if len(out.Messages) != 1 || len(out.Messages[0].Blocks) != 3 || len(events) < 3 ||
				events[0].Blocks[1].Text != "" || events[0].ID != events[len(events)-1].ID || out.Session.Summary != "reply" {
				t.Fatal("tool updates displaced the message, mutated the original or affected the reply")
			}
			a, b := out.Messages[0].Blocks[1], out.Messages[0].Blocks[2]
			if a.ToolInput != `{"path":"a.txt"}` || b.ToolInput != `{"path":"b.txt"}` || a.Text != "one\ntwo" ||
				b.Text != "not found" || a.State != "completed" || b.State != "failed" {
				t.Fatal("missing or misattributed tool data")
			}
		})
	}
}

func TestAgentWorkspaceOpenCodeToolUpdates(t *testing.T) {
	out := workspaceProviderResult{Session: workspaceSession{Agent: "opencode", NativeID: "ses_abcd1234"}}
	stream := workspaceCLIStream{out: &out, operation: newRuntimeUUID()}
	for _, raw := range []string{
		`{"type":"tool_use","sessionID":"ses_abcd1234","part":{"type":"tool","id":"one","tool":"bash","state":{"status":"running","input":{"command":"make"}}}}`,
		`{"type":"tool_use","sessionID":"ses_abcd1234","part":{"type":"tool","id":"one","tool":"bash","state":{"status":"error","error":"no target"}}}`,
	} {
		if err := stream.consume([]byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	if len(out.Messages) != 1 || out.Messages[0].Blocks[0].ToolInput != `{"command":"make"}` || out.Messages[0].Blocks[0].Text != "no target" {
		t.Fatal("OpenCode failed to update its original tool event")
	}
}
