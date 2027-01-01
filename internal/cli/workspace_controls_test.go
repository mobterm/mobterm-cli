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
)

func TestWorkspaceTaskWire(t *testing.T) {
	f := newWorkspaceFixture(t)
	w := workspaceSession{ID: digest("session"), Revision: digest("current")}
	for _, name := range []string{"task_list", "task_history", "terminal_interrupt_target", "stop_task", "interrupt_terminal"} {
		q := f.frame(name, &w)
		op, other := "inspect", "send"
		if name == "stop_task" || name == "interrupt_terminal" {
			op, other = other, op
		}
		if name != "task_list" && name != "terminal_interrupt_target" {
			q.TaskID = digest("task")
		}
		data, _ := json.Marshal(q)
		if _, err := parseAgentWorkspace(data, op); err != nil {
			t.Fatal(name, err)
		}
		if _, err := parseAgentWorkspace(data, other); err == nil {
			t.Fatal("wrong channel accepted", name)
		}
		for _, extra := range []string{`"pane_id":"%1"`, `"process_id":"3"`, `"text":"anything"`, `"request_id":"old"`} {
			if _, err := parseAgentWorkspace(append(data[:len(data)-1:len(data)-1], ","+extra+"}"...), op); err == nil {
				t.Fatal(name, extra)
			}
		}
		q.Revision = ""
		data, _ = json.Marshal(q)
		if _, err := parseAgentWorkspace(data, op); err == nil {
			t.Fatal("accepted stale target", name)
		}
	}
}

func TestWorkspaceTaskMonitor(t *testing.T) {
	f := newWorkspaceFixture(t)
	create := codexTurnFixture(t, f, "completed", 0)
	parent, child, other := newRuntimeUUID(), newRuntimeUUID(), newRuntimeUUID()
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo 'codex-cli 0.180.0'; exit 0; fi
thread='{"id":"%[1]s","sessionId":"%[1]s","cwd":%[2]q,"source":"cli","status":{"type":"idle"}}'
while IFS= read -r request; do
 id=$(echo "$request" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
 case "$request" in
  *'"method":"initialize"'*) echo '{"id":1,"result":{"userAgent":"codex/0.180.0","codexHome":%[3]q}}' ;;
  *'"method":"thread/start"'*) echo '{"id":'"$id"',"result":{"thread":'"$thread"'}}' ;;
  *'"method":"turn/start"'*) echo '{"id":'"$id"',"result":{"turn":{"id":"main-turn","status":"inProgress"}}}' ;;
  *'"method":"thread/backgroundTerminals/list"'*)
   echo '{"id":'"$id"',"result":{"data":[{"processId":"112","itemId":"command","command":"sleep 5","cwd":%[2]q}]}}' ;;
  *'"method":"thread/list"'*)
   echo '{"id":'"$id"',"result":{"data":[{"id":"%[4]s","parentThreadId":"%[1]s","sessionId":"%[4]s","source":{"subAgent":{"thread_spawn":{"parent_thread_id":"%[1]s"}}},"cwd":%[2]q,"preview":"agent","status":{"type":"active"}},{"id":"%[5]s","parentThreadId":"%[1]s","sessionId":"%[5]s","cwd":%[2]q,"status":{"type":"active"}}]}}' ;;
  *'"method":"thread/read"'*)
   echo '{"id":'"$id"',"result":{"thread":{"id":"%[4]s","parentThreadId":"%[1]s","sessionId":"%[1]s","cwd":%[2]q,"preview":"agent","status":{"type":"active"}}}}' ;;
  *'"method":"thread/turns/list"'*)
   case "$request" in *'"threadId":"%[4]s"'*) ;; *) exit 15 ;; esac
   turn=child-turn
   if [ -f changed ]; then turn=next-turn; fi
   echo '{"id":'"$id"',"result":{"data":[{"id":"'"$turn"'","status":"inProgress","items":[{"type":"agentMessage","text":"Hello"},{"type":"commandExecution","text":"hidden"}]}]}}' ;;
  *'"method":"thread/backgroundTerminals/terminate"'*)
   echo "$request" >> calls
   echo '{"id":'"$id"',"result":{"terminated":true}}' ;;
  *'"method":"turn/interrupt"'*)
   echo "$request" >> calls
   echo '{"id":'"$id"',"result":{}}'
   case "$request" in *'"turnId":"main-turn"'*)
    echo '{"method":"turn/completed","params":{"threadId":"%[1]s","turn":{"id":"main-turn","status":"interrupted"}}}'
    exit 0 ;; esac ;;
 esac
done
`, parent, f.dir, os.Getenv("CODEX_HOME"), child, other)
	if err := os.WriteFile(filepath.Join(f.dir, "codex"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	start := f.call(t, "send", create)
	if start.State != "working" {
		t.Fatal(start.State, start.Error)
	}
	var w *workspaceSession
	f.until(t, func() bool {
		w = f.call(t, "status", workspaceRequestFrame{agentSessionID: create.agentSessionID}).Session
		return w != nil && slices.Contains(w.Actions, "task_list")
	})
	tasks := f.relay(t, "inspect", f.frame("task_list", w))
	if len(tasks.Tasks) != 2 || tasks.Tasks[0].Kind != "command" || tasks.Tasks[1].Kind != "child" {
		t.Fatal("list", tasks.Error, len(tasks.Tasks))
	}
	q := f.frame("task_history", w)
	q.TaskID = tasks.Tasks[1].ID
	history := f.call(t, "inspect", q)
	if len(history.Tasks) != 1 || len(history.Tasks[0].History) != 1 || history.Tasks[0].History[0].Text != "Hello" || history.Tasks[0].StopID == "" {
		t.Fatal("history", history.Error)
	}
	stop := f.frame("stop_task", w)
	stop.TaskID = history.Tasks[0].StopID
	if err := os.WriteFile(filepath.Join(f.dir, "changed"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	stale := f.relay(t, "send", stop)
	if stale.Error != "session_changed" {
		t.Fatal("stale stop", stale.Error)
	}
	q = f.frame("task_history", stale.Session)
	q.TaskID = tasks.Tasks[1].ID
	fresh := f.call(t, "inspect", q)
	if len(fresh.Tasks) != 1 {
		t.Fatal("refresh", fresh.Error)
	}
	stop = f.frame("stop_task", stale.Session)
	stop.TaskID = fresh.Tasks[0].StopID
	result := f.call(t, "send", stop)
	if result.State != "accepted" || result.Session.State != "working" {
		t.Fatal("child stop", result.Error)
	}
	if f.relay(t, "send", stop).State != "accepted" {
		t.Fatal("duplicate receipt")
	}
	stop = f.frame("stop_task", result.Session)
	stop.TaskID = tasks.Tasks[0].StopID
	result = f.relay(t, "send", stop)
	if result.State != "accepted" || result.Session.State != "working" {
		t.Fatal("command stop", result.Error)
	}
	data, err := os.ReadFile(filepath.Join(f.dir, "calls"))
	if err != nil || bytes.Count(data, []byte("\n")) != 2 || !strings.Contains(string(data), `"threadId":"`+child+`","turnId":"next-turn"`) ||
		!strings.Contains(string(data), `"processId":"112","threadId":"`+parent+`"`) {
		t.Fatal("incorrect targets", err)
	}
	if got := f.call(t, "send", f.frame("interrupt", result.Session)); got.State != "accepted" {
		t.Fatal("parent stop", got.Error)
	}
}

func TestWorkspaceTerminalInterruptTurn(t *testing.T) {
	start := []byte("{\"type\":\"event_msg\",\"payload\":{\"type\":\"task_started\",\"turn_id\":\"turn\"}}\n")
	if got := terminalCodexTurn(start, "thread"); got != "turn" {
		t.Fatal(got)
	}
	for _, kind := range []string{"turn_aborted", "task_complete", "shutdown_complete"} {
		done := append(slices.Clone(start), fmt.Sprintf("{\"type\":\"event_msg\",\"payload\":{\"type\":%q}}\n", kind)...)
		if terminalCodexTurn(done, "thread") != "" {
			t.Fatal("stale interrupt", kind)
		}
	}
	if terminalCodexTurn(start[:len(start)-1], "thread") != "" || terminalAgentCommand("codex", "zsh") {
		t.Fatal("unverified target")
	}
}

func TestWorkspaceTerminalInterruptNativeRun(t *testing.T) {
	s, target := testStore(t), fixtureLocator()
	path := filepath.Join(t.TempDir(), "session")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"pi", "claude", "opencode"} {
		w := workspaceSession{Agent: agent, Storage: path, NativeID: newRuntimeUUID()}
		a := Activity{Agent: agent, NativeStorage: path, Session: w.NativeID, Instance: "owner", Run: "turn", Occurrence: "input", State: "running"}
		if _, _, changed, err := applyActivity(t.Context(), s, target, a); err != nil || !changed {
			t.Fatal(agent, err)
		}
		if workspaceTerminalTurn(s, w, target) == "" {
			t.Fatal(agent, "missing active run")
		}
		changed := target
		changed.OccupantID = "replacement"
		if workspaceTerminalTurn(s, w, changed) != "" {
			t.Fatal(agent, "accepted a different terminal")
		}
		a.Occurrence, a.State = "stop", "interrupted"
		if _, _, changed, err := applyActivity(t.Context(), s, target, a); err != nil || !changed {
			t.Fatal(agent, err)
		}
		if workspaceTerminalTurn(s, w, target) != "" {
			t.Fatal(agent, "accepted a finished run")
		}
	}
}

// The isolated Darwin runner provides a pinned Codex executable and local
// loopback model. Both parent and child are held inside separate live turns.
func testWorkspaceNativeTasks(t *testing.T, root, dir string) {
	path := os.Getenv("PATH")
	f := newWorkspaceFixture(t)
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "p"))
	t.Setenv("PATH", path)
	create := f.frame("create", nil)
	create.Agent, create.Directory, create.Text = "codex", dir, "fixture-child-stop"
	start := f.call(t, "send", create)
	if start.State != "working" || start.Session == nil {
		t.Fatal("start", start.Error)
	}
	status := waitNativeControlTurn(t, f, root, create)
	var child workspaceTaskControl
	f.until(t, func() bool {
		list := f.call(t, "inspect", f.frame("task_list", status.Session))
		if list.Error != "" {
			t.Fatal("list", list.Error)
		}
		if len(list.Tasks) != 1 || list.Tasks[0].Kind != "child" {
			return false
		}
		history := f.frame("task_history", status.Session)
		history.TaskID = list.Tasks[0].ID
		result := f.call(t, "inspect", history)
		if result.Error != "" {
			t.Fatal("history", result.Error)
		}
		if len(result.Tasks) != 1 || result.Tasks[0].StopID == "" || len(result.Tasks[0].History) == 0 {
			return false
		}
		child = result.Tasks[0]
		return true
	})
	stop := f.frame("stop_task", status.Session)
	stop.TaskID = child.StopID
	stopped := f.relay(t, "send", stop)
	if stopped.State != "accepted" || stopped.Session == nil || stopped.Session.State != "working" {
		t.Fatal("child stop", stopped.State, stopped.Error)
	}
	history := f.frame("task_history", stopped.Session)
	history.TaskID = child.ID
	f.until(t, func() bool {
		history.Operation = newRuntimeUUID()
		result := f.call(t, "inspect", history)
		return len(result.Tasks) == 1 && result.Tasks[0].StopID == ""
	})
	if result := f.call(t, "send", f.frame("interrupt", stopped.Session)); result.State != "accepted" {
		t.Fatal("parent no longer running", result.State, result.Error)
	}
	f.srv.jobs.Wait()
}
