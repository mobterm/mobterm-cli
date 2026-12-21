package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAppendEmbeddedQueueIdentity(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "queue_1.sqlite")
	if embeddedQueue(t.Context(), home, os.Getpid()) != nil {
		t.Fatal("invented a native queue")
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if embeddedQueue(t.Context(), home, os.Getpid()) == nil || embeddedQueue(t.Context(), home, os.Getpid(), -1) != nil {
		t.Fatal("all participating processes must hold the queue")
	}
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if embeddedQueue(t.Context(), home, os.Getpid()) != nil {
		t.Fatal("followed a replacement queue")
	}
}

func TestAppendEmbeddedThreadProof(t *testing.T) {
	for _, which := range []string{"original", "loaded", "wrong-session", "non-cli", "relative-path", "changed-turn", "running", "expired", "ack-lost"} {
		t.Run(which, func(t *testing.T) {
			const thread, turn = appendThreadFixture, appendTurnFixture
			host := map[string]any{
				"id": thread, "sessionId": thread, "path": "/fixture/root.jsonl", "source": "cli",
				"threadSource": "user", "originator": "codex-tui", "parentThreadId": nil,
				"ephemeral": false, "status": map[string]any{"type": "notLoaded"},
			}
			last := codexLatestTurn{ID: turn, Status: "completed", CompletedAt: time.Now().Unix()}
			switch which {
			case "loaded":
				host["status"] = map[string]any{"type": "idle"}
				host["canAcceptDirectInput"] = true
			case "wrong-session":
				host["sessionId"] = newRuntimeUUID()
			case "non-cli":
				host["source"] = "exec"
			case "relative-path":
				host["path"] = "root.jsonl"
			case "changed-turn":
				last.ID = newRuntimeUUID()
			case "running":
				last.Status = "inProgress"
			case "expired":
				last.CompletedAt -= embeddedAppendTTL
			}
			var wire bytes.Buffer
			response := func(id int, result any) {
				t.Helper()
				if err := json.NewEncoder(&wire).Encode(map[string]any{"id": id, "result": result}); err != nil {
					t.Fatal(err)
				}
			}
			response(1, map[string]any{"thread": host})
			response(2, map[string]any{"data": []string{}, "nextCursor": nil})
			response(3, map[string]any{"data": []codexLatestTurn{last}})
			id, queueID, text := randomID(), randomID(), "  multiline\n中文  "
			if which != "ack-lost" {
				response(4, map[string]any{"queuedSubmission": appendQueueItem{ID: queueID, ClientID: id, Input: []appendTextInput{{Type: "text", Text: text}}}})
			}
			requests, input, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer requests.Close()
			defer input.Close()
			// Supply the bounded test responses in memory. A genuine pipe
			// provides the same deadline support as the private subprocess.
			client := codexRPC{stdio: &codexStdio{input: input, output: requests, turn: turn},
				reader: bufio.NewReader(&wire), frameLimit: 4096, remainingRead: 8192}
			state, err := client.appendThreadState(t.Context(), thread, true)
			sending := which == "original" || which == "ack-lost"
			if !sending {
				if err == nil || state != "" {
					t.Fatal("unverified embedded target accepted")
				}
			} else {
				if err != nil || state != "notLoaded" || client.stdio.path != host["path"] {
					t.Fatal("embedded TUI not identified", err)
				}
				state, ack, _ := client.appendOnce(t.Context(), thread, id, text)
				if which == "original" && (state != "queued" || ack != queueID) || which == "ack-lost" && state != "delivery_unknown" {
					t.Fatal("unexpected receipt", state)
				}
			}
			input.Close()
			raw, err := io.ReadAll(requests)
			if err != nil {
				t.Fatal(err)
			}
			mutations := 0
			for line := range bytes.Lines(raw) {
				var call struct {
					Method string
					Params struct{ ThreadID string }
				}
				if json.Unmarshal(line, &call) != nil || call.Params.ThreadID != thread {
					t.Fatal("request did not carry the exact thread ID")
				}
				switch call.Method {
				case "thread/read", "thread/queue/list", "thread/turns/list":
				case "thread/queue/add":
					mutations++
				default:
					t.Fatal("unexpected native operation", call.Method)
				}
			}
			if mutations > 1 || (mutations == 1) != sending {
				t.Fatal("wrong queue mutation count", mutations)
			}
		})
	}
}
