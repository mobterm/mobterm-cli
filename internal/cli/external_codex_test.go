package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func observedCodexFixture(t *testing.T, replies string) *workspaceCodex {
	t.Helper()
	file, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	return &workspaceCodex{codexRPC: &codexRPC{
		reader: bufio.NewReader(strings.NewReader(replies)), remainingRead: 1 << 20,
		stdio: &codexStdio{input: file, output: file}, home: embeddedCodexHome(),
	}}
}

func TestExternalCodexLiveCompletion(t *testing.T) {
	e := externalTestEvent()
	for _, test := range []struct {
		status string
		at     any
		want   bool
	}{
		{"completed", nil, true}, {"completed", e.At, true},
		{"completed", e.At - 10, false}, {"completed", e.At + 60, false},
		{"interrupted", e.At, false}, {"failed", e.At, false}, {"inProgress", nil, false},
	} {
		packet, err := json.Marshal(map[string]any{"threadId": e.Session, "turn": map[string]any{"id": e.Run, "status": test.status, "completedAt": test.at}})
		got, ok := observedCodexCompletion(packet, e.At-3, e.At)
		if err != nil || ok != test.want || ok && (got.At != e.At || got.State != e.State || got.identity(got.logical()) != e.identity(e.logical())) {
			t.Fatal("invalid live completion", test, err)
		}
	}
}

func TestExternalCodexIdleWaitsForTheSameTurnOnly(t *testing.T) {
	newWorkspaceFixture(t)
	e := externalTestEvent()
	for _, mode := range []string{"original", "replaced", "snapshot"} {
		t.Run(mode, func(t *testing.T) {
			latest := e.Run
			if mode == "replaced" {
				latest = newRuntimeUUID()
			}
			replies := fmt.Sprintf(`{"id":1,"result":{"thread":{"id":%[1]q,"sessionId":%[1]q,"parentThreadId":null,"threadSource":"user","source":"cli","originator":"codex-tui","ephemeral":false,"status":{"type":"idle"}}}}
{"id":2,"result":{"data":[{"id":%[2]q,"status":"inProgress"}]}}
{"id":3,"result":{"data":[{"id":%[2]q,"status":"completed","completedAt":null}]}}
{"id":4,"result":{"data":[{"id":%[3]q,"status":"completed","completedAt":%[4]d}]}}
`, e.Session, e.Run, latest, e.At)
			c := observedCodexFixture(t, replies)
			got, ok := c.externalCodexFact(t.Context(), e.Session, mode != "snapshot")
			if ok != (mode == "original") || ok && (got.Run != e.Run || got.At != e.At || got.State != "turn_completed") {
				t.Fatal("idle edge lost or rebound the original turn")
			}
			if mode == "snapshot" && c.next != 2 {
				t.Fatal("reconciliation waited on an old thread")
			}
		})
	}
}

func TestExternalCodexMonitoredWorkspaceCompletion(t *testing.T) {
	for _, mode := range []string{"completed", "muted", "queued", "wrong-turn", "observer-first"} {
		t.Run(mode, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			api := f.interceptNotices(t)
			input, _ := f.completedSession(t)
			p, s := input.gate.Pair, f.srv.store
			e := externalTestEvent()
			w := workspaceSession{ID: digest(e.Session), Source: "external", Agent: "codex", NativeID: e.Session,
				Directory: f.dir, State: "working", Title: "Test", Muted: mode == "muted", Binding: digest("verified")}
			input.q.Action, input.q.SessionID = "reply", w.ID
			op := input.q.Operation
			row := &workspaceRow{Active: op, Epoch: f.srv.runtime.Epoch, Logical: e.logical(), Project: conversationWorkspace(f.dir)}
			row.setNative(w)
			idx, err := f.srv.loadWorkspace(input.q)
			if err != nil {
				t.Fatal(err)
			}
			idx.Rows[w.ID] = row
			idx.Claims[op] = workspaceClaim{Created: time.Now().Unix(), Binding: accessBinding(p), Hash: runtimeWatchHash(input.q), Epoch: row.Epoch, SessionID: w.ID, State: "working"}
			if err := idx.save(s); err != nil {
				t.Fatal(err)
			}
			job := &workspaceJob{op: op}
			f.srv.board.active = map[string]*workspaceJob{w.ID: job}
			c := observedCodexFixture(t, fmt.Sprintf(`{"method":"turn/completed","params":{"threadId":%q,"turn":{"id":%q,"status":"completed"}}}
`, e.Session, e.Run))
			result, err := c.monitor(f.ctx, w, workspaceTurn{ID: e.Run}, op, func(workspaceMessage) {})
			if err != nil || result.nativeTurn != e.Run {
				t.Fatal("missing monitor result", err)
			}
			switch mode {
			case "queued":
				result.State = "queued"
			case "wrong-turn":
				result.nativeTurn = newRuntimeUUID()
			case "observer-first":
				f.srv.sendExternal(f.ctx, f.api, input.gate, e, e.logical(), nil)
			}
			_, _, updated, push := f.srv.finishWorkspaceTurn(w, input, job, result, nil)
			if mode != "completed" && mode != "observer-first" {
				if push {
					t.Fatal("ineligible completion")
				}
				return
			}
			if !push {
				t.Fatal("lost a confirmed external completion")
			}
			f.srv.notifyExternalCodexTurn(f.api, input, updated, result.nativeTurn)
			f.srv.sendExternal(f.ctx, f.api, input.gate, e, e.logical(), nil)
			if len(api.posts) != 1 || api.posts[0].PairID != p.PairID {
				t.Fatal("monitor and observer must deliver once", len(api.posts))
			}
			body := summaryPlaintext(t, p, api.posts[0])
			if body["session_id"] != audienceSession(p, e.logical()) || body["run_id"] == e.Run || body["locator"] != nil {
				t.Fatal("wrong session or exposed native authority")
			}
		})
	}
}
