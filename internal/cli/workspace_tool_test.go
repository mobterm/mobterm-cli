package cli

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestAgentWorkspaceToolDetailRoundTrip(t *testing.T) {
	f := newWorkspaceFixture(t)
	input := strings.Repeat("好", 4000) + "\nEND"
	output := strings.Repeat("line\t<&>\n", 35000) + "final line"
	path := f.claudeLog(t, []any{map[string]any{"type": "tool_use", "name": "exec", "id": "one", "input": input}})
	out, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	err = json.NewEncoder(out).Encode(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{
		map[string]any{"type": "tool_result", "tool_use_id": "one", "content": output},
	}}})
	out.Close()
	if err != nil {
		t.Fatal(err)
	}
	list := f.relay(t, "inspect", f.frame("list", nil))
	if len(list.Sessions) != 1 {
		t.Fatal("missing workspace")
	}
	w := list.Sessions[0]
	page := f.relay(t, "inspect", f.frame("history", &w))
	if len(page.Messages) != 2 || len(page.Messages[1].Blocks) != 1 {
		t.Fatal("one tool call was split", page.Error)
	}
	b := page.Messages[1].Blocks[0]
	if b.ToolDataID == "" || b.Text != "" || len(b.ToolInput) == 0 || !strings.HasPrefix(input, b.ToolInput) || !utf8.ValidString(b.ToolInput) {
		t.Fatal("invalid tool reference")
	}
	q := f.frame("attachment", &w)
	q.AttachmentID = b.ToolDataID
	var received []byte
	for {
		q.Operation, q.Offset = newRuntimeUUID(), int64(len(received))
		got := f.relay(t, "download", q)
		chunk, err := base64.StdEncoding.DecodeString(got.Data)
		if err != nil || len(chunk) == 0 || got.State != "completed" {
			t.Fatal("failed tool download", got.Error)
		}
		received = append(received, chunk...)
		if got.BlobHeader != "" {
			break
		}
	}
	var detail struct{ Input, Output string }
	if json.Unmarshal(received, &detail) != nil || detail.Input != input || detail.Output != output {
		t.Fatal("tool data changed in transit")
	}
	h := f.frame("history", &w)
	h.AfterEpoch, h.AfterSequence = page.Epoch, &page.Sequence
	if delta := f.relay(t, "inspect", h); !delta.Delta || len(delta.Messages) != 0 {
		t.Fatal("reading a tool changed history")
	}
}

func TestWorkspaceToolCompletionRetainsOriginalInput(t *testing.T) {
	stream := workspaceCLIStream{out: &workspaceProviderResult{}}
	stream.publish(providerMsg("cmd", "tool", 1, workspaceBlock{Kind: "tool", Name: "exec", ToolInput: "git diff", State: "running"}))
	stream.publish(providerMsg("cmd", "tool", 1, workspaceBlock{Kind: "tool", Name: "exec", Text: "changes", State: "completed"}))
	if len(stream.out.Messages) != 1 || stream.out.Messages[0].Blocks[0].ToolInput != "git diff" || stream.out.Messages[0].Blocks[0].Text != "changes" {
		t.Fatal("completion lost the original command")
	}
}

func TestWorkspaceToolOverflowKeepsManagedHistory(t *testing.T) {
	_, store := workspaceProviderFixture(t)
	id := digest("oversized")
	messages := []workspaceMessage{
		providerMsg("prompt", "user", 1, providerTextBlock("user", "run tests")),
		providerMsg("call", "tool", 2, workspaceBlock{Kind: "tool", ToolInput: "make test", Text: strings.Repeat("x", workspaceHistoryLimit)}),
		providerMsg("reply", "assistant", 3, providerTextBlock("assistant", "finished")),
	}
	if err := saveWorkspaceHistory(store, id, messages); err != nil {
		t.Fatal(err)
	}
	saved, err := loadWorkspaceHistory(store, id)
	if err != nil || len(saved) != 3 || saved[1].Blocks[0].ToolDataID == "" || len(messages[1].Blocks[0].Text) != workspaceHistoryLimit {
		t.Fatal("large tool displaced history or changed the live transcript", err)
	}
}
