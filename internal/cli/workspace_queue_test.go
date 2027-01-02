package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// Exercise both RPC acknowledgement and the separate turn terminal event.
// Resuming creates a second process which records and immediately completes
// its turn. Neither the first process nor a retry may submit that input twice.
func startControlTurn(t *testing.T, mode string) (*workspaceFixture, workspaceRequestFrame, *workspaceSession) {
	t.Helper()
	f := newWorkspaceFixture(t)
	create := codexTurnFixture(t, f, "completed", 0)
	turn := "turn"
	if mode == "changes" {
		turn = newRuntimeUUID()
	}
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo 'codex-cli 0.180.0'; exit 0; fi
thread='{"id":"%[1]s","sessionId":"%[1]s","cwd":%[2]q,"source":"cli","status":{"type":"idle"}}'
while IFS= read -r request; do
 id=$(echo "$request" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
 case "$request" in
  *'"method":"initialize"'*) echo '{"id":1,"result":{"userAgent":"codex/0.180.0","codexHome":%[3]q}}' ;;
  *'"method":"thread/start"'*|*'"method":"thread/read"'*|*'"method":"thread/resume"'*) echo '{"id":'"$id"',"result":{"thread":'"$thread"'}}' ;;
  *'"method":"turn/start"'*)
   echo "$request" >> calls
   echo '{"id":'"$id"',"result":{"turn":{"id":"%[5]s","status":"inProgress"}}}'
   if [ "$id" = "4" ]; then
    echo '{"method":"turn/completed","params":{"threadId":"%[1]s","turn":{"id":"%[5]s","status":"completed"}}}'
    exit 0
   elif [ "%[4]s" = "changes" ]; then
    echo '{"method":"item/completed","params":{"threadId":"%[1]s","turnId":"%[5]s","item":{"id":"first","type":"fileChange","changes":[{"path":"a","kind":{"type":"add"},"diff":"a"}]}}}'
    echo '{"method":"turn/diff/updated","params":{"threadId":"%[1]s","turnId":"%[5]s","diff":"+a"}}'
   fi ;;
  *'"method":"turn/steer"'*)
   case "$request" in *'"expectedTurnId":"%[5]s"'*) ;; *) exit 50 ;; esac
   echo '{"id":90,"result":{}}'
   echo '{"method":"item/agentMessage/delta","params":{"threadId":"%[1]s","turnId":"%[5]s","itemId":"reply","delta":"streaming"}}'
   echo '{"id":'"$id"',"result":{"turnId":"%[5]s"}}'
   if [ "%[4]s" = "changes" ]; then
    echo '{"method":"item/completed","params":{"threadId":"%[1]s","turnId":"%[5]s","item":{"id":"second","type":"fileChange","changes":[{"path":"b","kind":{"type":"add"},"diff":"b"}]}}}'
    printf '%%s\n' '{"method":"turn/diff/updated","params":{"threadId":"%[1]s","turnId":"%[5]s","diff":"+a\n+b"}}'
    echo '{"method":"turn/completed","params":{"threadId":"%[1]s","turn":{"id":"%[5]s","status":"completed"}}}'
    exit 0
   fi ;;
  *'"method":"turn/interrupt"'*)
   if [ "%[4]s" = "reject" ] && [ ! -f refused ]; then
    touch refused
    echo '{"id":'"$id"',"error":{"code":-32000,"message":"denied"}}'
    continue
   fi
   status=interrupted
   if [ "%[4]s" = "completed" ]; then status=completed; fi
   echo '{"method":"turn/completed","params":{"threadId":"%[1]s","turn":{"id":"%[5]s","status":"'"$status"'"}}}'
   if [ "%[4]s" = "lost_ack" ]; then exit 0; fi
   echo '{"id":'"$id"',"result":{}}'
   exit 0 ;;
 esac
done
`, newRuntimeUUID(), f.dir, os.Getenv("CODEX_HOME"), mode, turn)
	if err := os.WriteFile(filepath.Join(f.dir, "codex"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	start := f.call(t, "send", create)
	if start.State != "working" || start.Session == nil {
		t.Fatal("start", start.Error)
	}
	var w *workspaceSession
	f.until(t, func() bool {
		state := f.call(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID})
		if state.State != "working" {
			t.Fatal("unexpected terminal", state.State, state.Error)
		}
		w = state.Session
		return w != nil && slices.Contains(w.Actions, "steer")
	})
	return f, create, w
}

func TestWorkspaceCodexSteerChangesStayInTurn(t *testing.T) {
	f, create, w := startControlTurn(t, "changes")
	var first workspaceMessage
	f.until(t, func() bool {
		page := f.call(t, "inspect", f.frame("history", w))
		for _, m := range page.Messages {
			if m.Blocks[0].Category == "turn_diff" && m.Blocks[0].Text == "+a" {
				first = m
				return true
			}
		}
		return false
	})
	steer := f.frame("steer", w)
	steer.Text = "Also add b"
	if got := f.relay(t, "send", steer); got.State != "accepted" {
		t.Fatal("steer", got.State, got.Error)
	}
	f.srv.jobs.Wait()
	page := f.call(t, "inspect", f.frame("history", w))
	var prompts, files []string
	var totals int
	for _, m := range page.Messages {
		if m.TurnID != create.Operation {
			t.Fatal("steering split a single native turn")
		}
		if m.Role == "user" {
			prompts = append(prompts, m.ID)
			if slices.Contains(m.HistoryActions, "native_fork") != (m.ID == create.Operation) {
				t.Fatal("only the initiating message can anchor a native history action")
			}
		}
		for _, b := range m.Blocks {
			if b.Category == "turn_diff" {
				totals++
				if m.ID != first.ID || m.Position != first.Position || b.Text != "+a\n+b" {
					t.Fatal("turn aggregate was not revised in place")
				}
			} else if b.Kind == "diff" {
				files = append(files, b.File)
			}
		}
	}
	if !slices.Equal(prompts, []string{create.Operation, steer.Operation}) || !slices.Equal(files, []string{"a", "b"}) || totals != 1 {
		t.Fatal("missing prompt, steer, patches or aggregate", page.Error)
	}
	// A retained history window can begin after the original prompt.
	saved, err := loadWorkspaceHistory(f.srv.store, w.ID)
	if err != nil || len(saved) < 2 {
		t.Fatal("missing saved turn", err)
	}
	var timeline workspaceTimeline
	tail, err := timeline.project(f.srv.store, *page.Session, saved[1:])
	if err != nil || len(tail) != len(page.Messages)-1 || slices.ContainsFunc(tail, func(m workspaceMessage) bool { return m.TurnID != create.Operation }) {
		t.Fatal("clipped prompt split the steered turn", err)
	}
}

func TestWorkspaceQueueStopHoldRestart(t *testing.T) {
	f, create, w := startControlTurn(t, "reject")
	steer := f.frame("steer", w)
	steer.Text = "Direction"
	steered := f.relay(t, "send", steer)
	if steered.State != "accepted" {
		t.Fatal("steer", steered.State, steered.Error)
	}
	first := f.frame("queue", steered.Session)
	first.Text = "First pending"
	queued := f.call(t, "send", first)
	if queued.State != "queued" {
		t.Fatal("queue", queued.Error)
	}
	interrupt := f.frame("interrupt_hold", queued.Session)
	refused := f.relay(t, "send", interrupt)
	if refused.State != "failed" || refused.Session.State != "working" || refused.Session.Queued != 1 {
		t.Fatal("RPC error accepted", refused.State, refused.Error)
	}
	if retried := f.call(t, "send", interrupt); retried.State != "failed" {
		t.Fatal("replayed rejected interrupt")
	}
	second := f.frame("queue", refused.Session)
	second.Text = "Second pending"
	queued = f.call(t, "send", second)
	move := f.frame("queue_move", queued.Session)
	move.QueueID, move.QueueIndex = second.Operation, new(int)
	moved := f.call(t, "send", move)
	if moved.State != "completed" {
		t.Fatal("move", moved.Error)
	}
	edit := f.frame("queue_edit", moved.Session)
	edit.QueueID, edit.Text = second.Operation, "Edited pending"
	edited := f.relay(t, "send", edit)
	if edited.State != "completed" {
		t.Fatal("edit", edited.Error)
	}
	if stale := f.call(t, "send", f.frame("queue_pause", moved.Session)); stale.Error != "session_changed" {
		t.Fatal("stale revision accepted")
	}
	stop := f.relay(t, "send", f.frame("interrupt_hold", edited.Session))
	if stop.State != "accepted" {
		t.Fatal("stop", stop.State, stop.Error)
	}
	f.srv.jobs.Wait()
	status := f.call(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID})
	if status.Session == nil || status.Session.State != "stopped" || !status.Session.QueuePaused || status.Session.Queued != 2 {
		t.Fatal("queue not held", status.Session, status.Error)
	}
	raw, err := os.ReadFile(first.indexPath(f.srv.store))
	if err != nil || bytes.Contains(raw, []byte("pending")) {
		t.Fatal("queue content in plaintext index", err)
	}
	f.srv.runtime.Epoch = newRuntimeUUID()
	if err = saveRuntimeRecord(f.srv.store, digest(f.srv.runtime.APIURL), f.srv.runtime); err != nil {
		t.Fatal(err)
	}
	inspect := f.frame("queue_list", status.Session)
	inspect.Revision = ""
	page := f.call(t, "inspect", inspect)
	if len(page.QueueItems) != 2 || page.QueueItems[0].Text != "Edited pending" || page.QueueItems[1].ID != first.Operation {
		t.Fatal("restore", page.Error, len(page.QueueItems))
	}
	other := inspect
	other.Pair = f.pair[1].PairID
	if got := f.call(t, "inspect", other); got.State != "failed" || len(got.QueueItems) > 0 {
		t.Fatal("queue shared across pair")
	}
	remove := f.frame("queue_remove", page.Session)
	remove.QueueID = first.Operation
	removed := f.call(t, "send", remove)
	if removed.State != "completed" || removed.Session.Queued != 1 {
		t.Fatal("remove", removed.Error)
	}
	if canceled := f.call(t, "status", workspaceRequestFrame{agentSessionID: first.agentSessionID}); canceled.Error != "queue_cancelled" {
		t.Fatal("removed item still queued")
	}
	resume := f.frame("queue_resume", removed.Session)
	resumed := f.relay(t, "send", resume)
	if resumed.State != "completed" {
		t.Fatal("resume", resumed.Error)
	}
	f.srv.jobs.Wait()
	if replay := f.call(t, "send", resume); replay.State != "completed" {
		t.Fatal("resume replay", replay.Error)
	}
	f.srv.jobs.Wait()
	done := f.call(t, "status", workspaceRequestFrame{agentSessionID: second.agentSessionID})
	if done.State != "completed" || done.Session.QueuePaused || done.Session.Queued != 0 {
		t.Fatal("resume failed", done.Error)
	}
	calls, _ := os.ReadFile(filepath.Join(f.dir, "calls"))
	if bytes.Count(calls, []byte("\n")) != 2 || !bytes.Contains(calls, []byte("Edited pending")) {
		t.Fatal("wrong resumed calls")
	}
	history := f.call(t, "inspect", f.frame("history", done.Session))
	if !slices.ContainsFunc(history.Messages, func(m workspaceMessage) bool { return m.ID == steer.Operation && m.Role == "user" }) {
		t.Fatal("steer lost from timeline")
	}
}

func TestWorkspaceQueueInterruptSend(t *testing.T) {
	for _, mode := range []string{"interrupted", "completed", "queue_now"} {
		t.Run(mode, func(t *testing.T) {
			f, create, w := startControlTurn(t, mode)
			replacement := f.frame("interrupt_send", w)
			replacement.Text = "Redirect"
			operation := replacement.agentSessionID
			if mode == "queue_now" {
				replacement.Action = "queue"
				stored := f.call(t, "send", replacement)
				paused := f.call(t, "send", f.frame("queue_pause", stored.Session))
				if paused.State != "completed" || !paused.Session.QueuePaused {
					t.Fatal("pause", paused.Error)
				}
				replacement = f.frame("queue_now", paused.Session)
				replacement.QueueID = operation.Operation
			}
			sent := f.call(t, "send", replacement)
			if sent.Error != "" && mode != "completed" {
				t.Fatal("handoff", sent.Error)
			}
			f.srv.jobs.Wait()
			before := f.call(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID})
			after := f.call(t, "status", workspaceRequestFrame{agentSessionID: operation})
			calls, _ := os.ReadFile(filepath.Join(f.dir, "calls"))
			if mode == "completed" {
				if before.State != "completed" || before.Session.State != "idle" || after.State != "failed" || bytes.Count(calls, []byte("\n")) != 1 {
					t.Fatal("normal completion overwritten", before.State, after.State)
				}
			} else if before.Error != "turn_interrupted" || after.State != "completed" || !bytes.Contains(calls, []byte("Redirect")) || bytes.Count(calls, []byte("\n")) != 2 {
				t.Fatal("replacement", before.Error, after.State, after.Error)
			}
		})
	}
}

func TestWorkspaceQueueWire(t *testing.T) {
	f := newWorkspaceFixture(t)
	frame := f.frame("queue_move", &workspaceSession{ID: digest("id"), Revision: digest("rev")})
	frame.QueueID = newRuntimeUUID()
	for _, n := range []int{-1, 0, 7, 8} {
		frame.QueueIndex = &n
		raw, _ := json.Marshal(frame)
		if _, err := parseAgentWorkspace(raw, "send"); (err == nil) != (n >= 0 && n < 8) {
			t.Fatal("move bounds", n)
		}
	}
	for _, action := range []string{"steer", "interrupt_send", "queue_edit"} {
		q := f.frame(action, &workspaceSession{ID: frame.SessionID, Revision: frame.Revision})
		q.Text = strings.Repeat(" ", 4)
		if action == "queue_edit" {
			q.QueueID = frame.QueueID
		}
		raw, _ := json.Marshal(q)
		if _, err := parseAgentWorkspace(raw, "send"); err == nil {
			t.Fatal("empty input accepted", action)
		}
	}
}

func TestWorkspaceQueueStopAtNaturalCompletion(t *testing.T) {
	f, create, w := startControlTurn(t, "completed")
	queued := f.frame("queue", w)
	queued.Text = "Do not run"
	stored := f.call(t, "send", queued)
	stop := f.call(t, "send", f.frame("interrupt", stored.Session))
	if stop.State != "accepted" {
		t.Fatal("stop", stop.Error)
	}
	f.srv.jobs.Wait()
	finished := f.call(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID})
	canceled := f.call(t, "status", workspaceRequestFrame{agentSessionID: queued.agentSessionID})
	calls, _ := os.ReadFile(filepath.Join(f.dir, "calls"))
	if finished.State != "completed" || finished.Session.State != "idle" || canceled.Error != "queue_cancelled" || bytes.Count(calls, []byte("\n")) != 1 {
		t.Fatal("explicit stop lost to completion", finished.State, canceled.State)
	}
}

func TestWorkspaceQueueExpiredAttachment(t *testing.T) {
	f, _, w := startControlTurn(t, "interrupted")
	data := []byte("example")
	up := f.frame("upload", nil)
	up.AttachmentID, up.Name, up.MIME = newRuntimeUUID(), "sample.txt", "text/plain"
	up.SourceSHA256, up.Bytes, up.Data = nativeDigest(data), int64(len(data)), base64.StdEncoding.EncodeToString(data)
	if got := f.call(t, "upload", up); got.State != "completed" {
		t.Fatal("upload", got.Error)
	}
	queued := f.frame("queue", w)
	queued.Text, queued.Attachments = "Check document", []string{up.AttachmentID}
	stored := f.call(t, "send", queued)
	edit := f.frame("queue_edit", stored.Session)
	edit.QueueID, edit.Text = queued.Operation, "Read document"
	edited := f.call(t, "send", edit)
	paused := f.call(t, "send", f.frame("queue_pause", edited.Session))
	list := f.call(t, "inspect", f.frame("queue_list", paused.Session))
	if len(list.QueueItems) != 1 || list.QueueItems[0].AttachmentCount != 1 || list.QueueItems[0].Text != edit.Text {
		t.Fatal("lost file on edit", list.Error)
	}
	idx, err := f.srv.loadWorkspace(up)
	if err != nil {
		t.Fatal(err)
	}
	key := workspaceUploadKey(up, up.AttachmentID)
	u := idx.Uploads[key]
	u.Created -= 86401
	idx.Uploads[key] = u
	if err := idx.save(f.srv.store); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"queue_now", "queue_resume"} {
		q := f.frame(action, list.Session)
		if action == "queue_now" {
			q.QueueID = queued.Operation
		}
		refused := f.call(t, "send", q)
		if refused.Error != "attachment_unavailable" {
			t.Fatal(action, refused.State, refused.Error)
		}
		list = f.call(t, "inspect", f.frame("queue_list", paused.Session))
		if list.Session == nil || list.Session.State != "working" || len(list.QueueItems) != 1 {
			t.Fatal("queue interrupted or lost on attachment expiry", list.Error)
		}
	}
	stop := f.frame("interrupt", list.Session)
	if got := f.call(t, "send", stop); got.State != "accepted" {
		t.Fatal("stop", got.Error)
	}
	f.srv.jobs.Wait()
}

func TestWorkspaceQueueACPReplacement(t *testing.T) {
	for _, action := range []string{"queue_now", "interrupt_send"} {
		t.Run(action, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			t.Setenv("PI_CODING_AGENT_DIR", "")
			const script = `#!/bin/sh
if [ "$1" = --version ]; then echo omp/19.9.0; exit; fi
sid=01960ce1-2065-7e7d-815d-24f58ce5d81a
read_call() {
 IFS= read -r packet || exit 3
 case "$packet" in *"\"method\":\"$1\""*) ;; *) exit 4;; esac
 id=$(printf '%s' "$packet" | sed 's/^.*"id":"\([^"]*\)".*$/\1/')
}
result() { printf '{"jsonrpc":"2.0","id":"%s","result":%s}\n' "$id" "$1"; }
read_call initialize
result '{"protocolVersion":1,"agentInfo":{"name":"omp","version":"19.9.0"},"agentCapabilities":{"loadSession":true,"sessionCapabilities":{"resume":{}}}}'
if [ -e opened ]; then
 read_call session/resume
 case "$packet" in *"$sid"*) ;; *) exit 5;; esac
 result '{}'
 read_call session/prompt
 case "$packet" in *'"text":"Replacement"'*) ;; *) exit 6;; esac
 result '{"stopReason":"end_turn"}'
 cat >/dev/null
else
 read_call session/new
 touch opened
 result "{\"sessionId\":\"$sid\"}"
 read_call session/prompt
 touch ready
 IFS= read -r stop || exit 7
 case "$stop" in *'"method":"session/cancel"'*"$sid"*) ;; *) exit 8;; esac
 result '{"stopReason":"cancelled"}'
fi
`
			if err := os.WriteFile(f.dir+"/omp", []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			q := f.frame("create", nil)
			q.Text, q.Agent, q.Directory = "Primary", "omp", f.dir
			first := f.call(t, "send", q)
			if first.State != "working" {
				t.Fatal(first.Error)
			}
			defer closeWorkspaceACP(*first.Session)
			f.until(t, func() bool { _, err := os.Stat(f.dir + "/ready"); return err == nil })
			page := f.call(t, "status", workspaceRequestFrame{agentSessionID: q.agentSessionID})
			if !slices.Contains(page.Session.Actions, "interrupt_send") || slices.Contains(page.Session.Actions, "steer") {
				t.Fatal("ACP actions", page.Session.Actions)
			}
			replace := f.frame(action, page.Session)
			replace.Text = "Replacement"
			id := replace.agentSessionID
			if action == "queue_now" {
				replace.Action = "queue"
				stored := f.call(t, "send", replace)
				replace = f.frame(action, stored.Session)
				replace.QueueID = id.Operation
			}
			if got := f.call(t, "send", replace); got.State == "failed" {
				t.Fatal("replace", got.Error)
			}
			f.srv.jobs.Wait()
			before := f.call(t, "status", workspaceRequestFrame{agentSessionID: q.agentSessionID})
			after := f.call(t, "status", workspaceRequestFrame{agentSessionID: id})
			if before.Error != "turn_interrupted" || after.State != "completed" || after.Session.State != "idle" {
				t.Fatal("ACP cancellation", before.State, before.Error, after.State, after.Error)
			}
			page = f.call(t, "inspect", f.frame("history", after.Session))
			if len(page.Messages) != 2 || page.Messages[0].ID != q.Operation || page.Messages[1].ID != id.Operation ||
				page.Messages[1].Role != "user" || page.Messages[1].quotedText(true) != "Replacement" {
				t.Fatal("ACP replacement missing from history", page.Error)
			}
		})
	}
}

func waitNativeControlTurn(t *testing.T, f *workspaceFixture, root string, create workspaceRequestFrame) workspaceReceipt {
	t.Helper()
	var status workspaceReceipt
	// Cold starts on Darwin can include signature checks on the freshly
	// copied executable. Wait for actual model admission and a live reader.
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(filepath.Join(root, "queue-ready")); err == nil {
			status = f.call(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID})
			if status.Session != nil && slices.Contains(status.Session.Actions, "steer") {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if status.Session == nil {
		last := f.call(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID})
		t.Fatal("model request missing", last.State, last.Error)
	}
	if !slices.Contains(status.Session.Actions, "steer") {
		t.Fatal("missing live Codex controls", status.State, status.Error)
	}
	return status
}

// Called only by the sandboxed harness with a copied, pinned Codex build
// and a loopback fixture holding the initial Responses request open.
func testWorkspaceNativeQueue(t *testing.T, root, dir string) {
	path := os.Getenv("PATH")
	f := newWorkspaceFixture(t)
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "p"))
	t.Setenv("PATH", path)
	create := f.frame("create", nil)
	create.Agent, create.Directory, create.Text = "codex", dir, "mobile-probe-race-terminal"
	started := f.call(t, "send", create)
	if started.State != "working" || started.Session == nil {
		t.Fatal("start", started.State, started.Error)
	}
	status := waitNativeControlTurn(t, f, root, create)
	if tasks := f.call(t, "inspect", f.frame("task_list", status.Session)); tasks.State != "completed" || len(tasks.Tasks) != 0 {
		t.Fatal("unexpected live tasks", tasks.State, tasks.Error)
	}
	steer := f.frame("steer", status.Session)
	steer.Text = "fixture-queue-steer"
	directed := f.relay(t, "send", steer)
	if directed.State != "accepted" {
		t.Fatal("steer", directed.State, directed.Error)
	}
	next := f.frame("queue", directed.Session)
	next.Text = "fixture-queue-resume"
	admitted := f.call(t, "send", next)
	if admitted.State != "queued" || !slices.Contains(admitted.Session.Actions, "interrupt_hold") {
		t.Fatal("enqueue", admitted.State, admitted.Error)
	}
	stop := f.frame("interrupt_hold", admitted.Session)
	if receipt := f.relay(t, "send", stop); receipt.State != "accepted" {
		t.Fatal("interrupt", receipt.State, receipt.Error)
	}
	f.srv.jobs.Wait()
	stopped := f.call(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID})
	if stopped.Error != "turn_interrupted" || stopped.Session.State != "stopped" || !stopped.Session.QueuePaused || stopped.Session.Queued != 1 {
		t.Fatal("held", stopped.State, stopped.Error)
	}
	idx, err := f.srv.loadWorkspace(next)
	if err != nil {
		t.Fatal(err)
	}
	native := idx.Rows[next.SessionID].NativeID
	if native == "" {
		t.Fatal("missing native session")
	}
	f.srv.runtime.Epoch = newRuntimeUUID()
	if err = saveRuntimeRecord(f.srv.store, digest(f.srv.runtime.APIURL), f.srv.runtime); err != nil {
		t.Fatal(err)
	}
	pending := f.call(t, "inspect", f.frame("queue_list", stopped.Session))
	if len(pending.QueueItems) != 1 || pending.QueueItems[0].ID != next.Operation {
		t.Fatal("lost queue", pending.Error)
	}
	resume := f.frame("queue_resume", pending.Session)
	if got := f.call(t, "send", resume); got.State != "completed" {
		t.Fatal("resume", got.State, got.Error)
	}
	f.srv.jobs.Wait()
	done := f.call(t, "status", workspaceRequestFrame{agentSessionID: next.agentSessionID})
	if done.State != "completed" || done.Session.Queued != 0 || done.Session.QueuePaused {
		t.Fatal("terminal", done.State, done.Error)
	}
	idx, err = f.srv.loadWorkspace(next)
	if err != nil || idx.Rows[next.SessionID].NativeID != native {
		t.Fatal("changed native thread")
	}
	history := f.call(t, "inspect", f.frame("history", done.Session))
	for _, q := range []workspaceRequestFrame{steer, next} {
		if !slices.ContainsFunc(history.Messages, func(m workspaceMessage) bool {
			return m.ID == q.Operation && m.Role == "user" && m.quotedText(true) == q.Text
		}) {
			t.Fatal("missing native workspace message", q.Action)
		}
	}
}

func TestWorkspaceQueueHeldAnswerAndPagination(t *testing.T) {
	f := followupSession(t, true)
	answer := f.answer(t, "queue")
	receipt := f.relay(t, "send", answer)
	paused := f.call(t, "send", f.frame("queue_pause", receipt.Session))
	if paused.State != "completed" {
		t.Fatal("pause", paused.Error)
	}
	if raw, err := os.ReadFile(answer.indexPath(f.srv.store)); err != nil || bytes.Contains(raw, []byte("private-")) {
		t.Fatal("answer visible in private index")
	}
	list := f.call(t, "inspect", f.frame("queue_list", paused.Session))
	if len(list.QueueItems) != 1 || list.QueueItems[0].Editable || list.QueueItems[0].Text != "" {
		t.Fatal("editable or exposed provider answer")
	}
	edit := f.frame("queue_edit", list.Session)
	edit.QueueID, edit.Text = answer.Operation, "replacement"
	if got := f.call(t, "send", edit); got.State != "failed" {
		t.Fatal("answer editable")
	}
	w := list.Session
	for i := 1; i < workspaceQueueLimit; i++ {
		queued := f.frame("queue", w)
		queued.Text = strings.Repeat(string(rune('a'+i)), workspaceTextLimit)
		got := f.call(t, "send", queued)
		if got.State != "queued" || !got.Session.QueuePaused {
			t.Fatal("enqueue while paused", i, got.Error)
		}
		w = got.Session
	}
	overflow := f.frame("queue", w)
	overflow.Text = "overflow"
	if out := f.relay(t, "send", overflow); out.Error != "queue_full" || out.State != "failed" {
		t.Fatal("full queue", out.State, out.Error)
	}
	if out := f.call(t, "status", workspaceRequestFrame{agentSessionID: overflow.agentSessionID}); !out.ClaimFound || out.Error != "queue_full" {
		t.Fatal("missing overflow receipt", out.State, out.Error)
	}
	current := f.frame("queue_list", w)
	first := f.relay(t, "inspect", current)
	if len(first.QueueItems) < 1 || first.Next == "" {
		t.Fatal("missing page", first.Error)
	}
	second := f.frame("queue_list", w)
	second.Cursor = first.Next
	last := f.call(t, "inspect", second)
	if len(first.QueueItems)+len(last.QueueItems) != workspaceQueueLimit || last.Next != "" {
		t.Fatal("queue coverage")
	}
	remove := f.frame("queue_remove", w)
	remove.QueueID = answer.Operation
	removed := f.call(t, "send", remove)
	if removed.State != "completed" || !removed.Session.HasFollowups {
		t.Fatal("question not restored", removed.Error)
	}
	second.Revision = ""
	if got := f.call(t, "inspect", second); got.State != "failed" {
		t.Fatal("stale cursor accepted")
	}
	resume := f.frame("queue_resume", removed.Session)
	f.denied.Store(true)
	if got := f.call(t, "send", resume); got.State != "failed" || got.Error != "runtime_cloud_grant_unconfirmed" {
		t.Fatal("revoked grant resumed held queue")
	}
	f.denied.Store(false)
	if got := f.call(t, "inspect", f.frame("queue_list", removed.Session)); got.State != "completed" || !got.Session.QueuePaused {
		t.Fatal("grant denial changed queue")
	}
}

func TestWorkspaceQueueLostAcknowledgement(t *testing.T) {
	f, create, w := startControlTurn(t, "lost_ack")
	q := f.frame("queue", w)
	q.Text = "Retain for later"
	queue := f.call(t, "send", q)
	stop := f.frame("interrupt_hold", queue.Session)
	if got := f.call(t, "send", stop); got.State != "unknown" {
		t.Fatal("missing RPC acknowledgement treated as certain", got.State)
	}
	f.srv.jobs.Wait()
	if status := f.call(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID}); status.Error != "turn_interrupted" || !status.Session.QueuePaused || status.Session.Queued != 1 {
		t.Fatal("lost terminal event or hold", status.Error)
	}
	if duplicate := f.call(t, "send", stop); duplicate.State != "unknown" {
		t.Fatal("replayed ambiguous stop")
	}
}
