package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkspaceProviderPiGateScope(t *testing.T) {
	f := newWorkspaceFixture(t)
	q := f.frame("create", nil)
	q.Agent, q.Text, q.Directory = "pi", "hi", f.dir
	p := newWorkspacePiRPC(f.srv.store, q, true)
	defer p.close()
	args, prompt, err := workspaceCLIInput(workspaceSession{Agent: "pi"}, q)
	if err != nil {
		t.Fatal(err)
	}
	args = p.args(args)
	if p.marker == "" || !strings.Contains(strings.Join(args, " "), "--tools read,bash") || !p.authorize() {
		t.Fatal("workspace permission did not isolate tool gate")
	}
	w := workspaceSession{Agent: "pi", ID: randomID(), Directory: f.dir, NativeID: newRuntimeUUID()}
	run, end, err := newWorkspaceRun(w)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	out := workspaceProviderResult{Session: w}
	state := &workspaceCLIStream{run: run, out: &out, operation: q.Operation}
	handshake := fmt.Sprintf(`{"type":"response","command":"get_state","success":true,"id":"%s/state","data":{"sessionId":"%s"}}`, q.Operation, w.NativeID)
	var control bytes.Buffer
	if err := p.receive(t.Context(), state, []byte(handshake), prompt, &control); !errors.Is(err, errWorkspacePiGate) || control.Len() != 0 {
		t.Fatal("prompt before gate installation")
	}
	encode := func(v any) []byte { b, _ := json.Marshal(v); return b }
	notification := map[string]any{"type": "extension_ui_request", "method": "notify", "message": p.marker + string(encode(map[string]string{"session": w.NativeID, "cwd": f.dir}))}
	if p.receive(t.Context(), state, encode(notification), prompt, &control) != nil || p.receive(t.Context(), state, []byte(handshake), prompt, &control) != nil || !bytes.Equal(control.Bytes(), prompt) {
		t.Fatal("gate handshake")
	}
	call := map[string]any{"tool": "bash", "session": w.NativeID, "id": "call_1", "cwd": f.dir, "input": map[string]string{"command": "echo fixture"}}
	req := map[string]any{"type": "extension_ui_request", "method": "confirm", "id": "dialog_1", "message": string(encode(call)), "title": p.marker, "timeout": 120000}
	if err := p.receive(t.Context(), state, encode(req), prompt, &control); err != nil {
		t.Fatal(err)
	}
	pending := liveWorkspaceRequests(w)
	if len(pending) != 1 || !bodyHashPattern.MatchString(pending[0].ID) || !strings.Contains(pending[0].Detail, "echo fixture") {
		t.Fatal("missing exact approval")
	}
	answer := f.frame("respond", nil)
	answer.RequestID, answer.Decision = pending[0].ID, "allow_once"
	sibling := answer
	sibling.Pair = f.pair[1].PairID
	if _, err = run.take(sibling); err == nil {
		t.Fatal("cross-pair approval")
	}
	grant := p.authorize
	p.authorize = func() bool { return false }
	if _, err = run.take(answer); err == nil {
		t.Fatal("revoked approval")
	}
	p.authorize = grant
	v, err := run.take(answer)
	if err != nil || !bytes.Contains(encode(v), []byte(`"confirmed":true`)) {
		t.Fatal("missing once-only confirmation")
	}
	if _, err = run.take(answer); err == nil {
		t.Fatal("replayed approval")
	}
	call["cwd"] = "/other"
	req["message"] = string(encode(call))
	if _, ok := p.request(w, q.Operation, encode(req)); ok {
		t.Fatal("wrong project")
	}
	req["message"] = "{\"tool\":\"bash\",\"tool\":\"read\"}"
	if _, ok := p.request(w, q.Operation, encode(req)); ok {
		t.Fatal("duplicate keys")
	}
	if err := p.receive(t.Context(), state, []byte(`{"type":"agent_end"}`), prompt, &control); err != nil || state.finished {
		t.Fatal("agent_end cannot terminate a retrying agent")
	}
	control.Reset()
	if p.interrupt(state, &control, func() {}) != nil || !strings.Contains(control.String(), `"type":"abort"`) {
		t.Fatal("missing RPC abort")
	}
	if err := p.receive(t.Context(), state, []byte(`{"type":"agent_settled","aborted":true}`), prompt, &control); !errors.Is(err, context.Canceled) {
		t.Fatal("aborted completion")
	}
}

func TestWorkspaceProviderPiDialogs(t *testing.T) {
	w := workspaceSession{Agent: "pi", NativeID: newRuntimeUUID()}
	p := newWorkspacePiRPC(Store{}, workspaceRequestFrame{}, false)
	for _, method := range []string{"input", "editor", "select", "confirm"} {
		t.Run(method, func(t *testing.T) {
			req := map[string]any{"type": "extension_ui_request", "id": "dia", "title": "Question", "method": method}
			switch method {
			case "select":
				req["options"] = []string{"One", "Two"}
			case "editor":
				req["prefill"] = "Existing"
			case "input":
				req["placeholder"] = "..."
			case "confirm":
				req["message"] = "Confirm"
			}
			raw, _ := json.Marshal(req)
			pending, ok := p.request(w, "turn", raw)
			if !ok {
				t.Fatal("dialog unsupported")
			}
			q := workspaceRequestFrame{RequestID: pending.request.ID, Decision: "cancel"}
			res, err := pending.response(q)
			if err != nil || res.(map[string]any)["cancelled"] != true {
				t.Fatal("cancel")
			}
			q.Decision = "answer"
			q.Answers = map[string]json.RawMessage{"value": json.RawMessage(`"Two"`)}
			if method == "confirm" {
				q.Decision = "deny"
				q.Answers = nil
			}
			res, err = pending.response(q)
			if err != nil || res.(map[string]any)["id"] != "dia" {
				t.Fatal("answer")
			}
			if method == "select" {
				q.Answers["value"] = json.RawMessage(`"Three"`)
				if _, err := pending.response(q); err == nil {
					t.Fatal("unknown option")
				}
			}
		})
	}
}

// Opt-in only. The package must be an isolated npm install under /tmp.
// The child cannot read the account's home or contact a real model.
func TestWorkspaceProviderPiIsolatedFixture(t *testing.T) {
	path := os.Getenv("MOBTERM_PI_FIXTURE_CLI")
	if path == "" || runtime.GOOS != "darwin" {
		t.Skip("requires isolated Pi npm package on Darwin")
	}
	path, err := filepath.EvalSymlinks(path)
	node, nodeErr := exec.LookPath("node")
	if err != nil || nodeErr != nil || !strings.HasPrefix(path, "/private/tmp/") || !strings.HasSuffix(path, "/node_modules/@earendil-works/pi-coding-agent/dist/cli.js") || !filepath.IsAbs(node) {
		t.Fatal("requires temporary npm install and system Node")
	}
	manifest, err := os.ReadFile(filepath.Join(filepath.Dir(path), "..", "package.json"))
	var pkg struct{ Name, Version string }
	if err != nil || json.Unmarshal(manifest, &pkg) != nil || pkg.Name != "@earendil-works/pi-coding-agent" || pkg.Version != agentCompatibilities["pi"].reference {
		t.Fatalf("requires @earendil-works/pi-coding-agent %s", agentCompatibilities["pi"].reference)
	}
	f := newWorkspaceFixture(t)
	t.Setenv("PI_PACKAGE_DIR", "")
	var completed atomic.Int64
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
			Tools []json.RawMessage
		}
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&body) != nil || len(body.Messages) == 0 || len(body.Tools) != 7 {
			http.Error(w, "fixture mismatch", 400)
			return
		}
		last := body.Messages[len(body.Messages)-1]
		w.Header().Set("Content-Type", "text/event-stream")
		delta, finish := fmt.Sprintf(`{"role":"assistant","tool_calls":[{"id":"fixture_%d","index":0,"type":"function","function":{"name":"read","arguments":"{\"path\":\"sample.txt\"}"}}]}`, completed.Load()), "tool_calls"
		if last.Role == "tool" {
			count := completed.Add(1)
			if bytes.Contains(last.Content, []byte("fixture-data")) != (count == 1) {
				t.Error("tool decision did not control native read")
			}
			delta, finish = `{"role":"assistant","content":"fixture-result"}`, "stop"
		}
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":null}]}\n\n", delta)
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"%s\"}]}\n\ndata: [DONE]\n\n", finish)
	}))
	defer model.Close()
	addr, _ := url.Parse(model.URL)
	sandbox := fmt.Sprintf(`(version 1)(allow default)(deny file-read* file-write* (subpath "/Users"))(deny network-outbound)(allow network-outbound (remote ip "localhost:%s"))`, addr.Port())
	wrapper := "#!/bin/sh\nexport PI_OFFLINE=1 PI_SKIP_VERSION_CHECK=1\nexec /usr/bin/sandbox-exec -p " + shellQuote(sandbox) + " " + shellQuote(node) + " " + shellQuote(path) + " \"$@\"\n"
	providerFixtureFile(t, f.dir+"/pi", wrapper)
	if err := os.Chmod(f.dir+"/pi", 0700); err != nil {
		t.Fatal(err)
	}
	providerFixtureFile(t, f.dir+"/project/sample.txt", "fixture-data")
	providerFixtureFile(t, os.Getenv("PI_CODING_AGENT_DIR")+"/models.json", fmt.Sprintf(`{"providers":{"fake":{"api":"openai-completions","apiKey":"fixture","baseUrl":"%s/v1","models":[{"id":"fixture","reasoning":true}]}}}`, model.URL))
	providerFixtureFile(t, os.Getenv("PI_CODING_AGENT_DIR")+"/auth.json", "{}")
	ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
	defer cancel()
	choices, err := workspaceCLICatalog(ctx, f.srv.store, "pi")
	if err != nil || len(choices) != 1 || choices[0].ID != "fake/fixture" || !slices.Contains(choices[0].Efforts, "high") || completed.Load() != 0 {
		t.Fatalf("Pi model discovery: choices=%d err=%v", len(choices), err)
	}
	session := workspaceSession{ID: digest(newRuntimeUUID())}
	for round, decision := range []string{"allow_once", "deny", "interrupt"} {
		q := f.frame("create", nil)
		q.Agent, q.Model, q.Text, q.Directory = "pi", "fake/fixture", "read the example", f.dir+"/project"
		q.Options = &workspaceModelOptions{Effort: "high"}
		if round > 0 {
			q.Action = "reply"
		}
		done := make(chan error, 1)
		pending := make(chan workspaceRequest, 1)
		session.onRequest = func(req workspaceRequest) { pending <- req }
		go func(w workspaceSession) {
			select {
			case <-ctx.Done():
				done <- ctx.Err()
			case req := <-pending:
				reply := f.frame("respond", nil)
				reply.RequestID, reply.Decision = req.ID, decision
				if decision == "interrupt" {
					reply.Action = "interrupt"
				}
				_, err := actWorkspaceSession(ctx, f.srv.store, w, reply, nil)
				done <- err
			}
		}(session)
		out, err := actWorkspaceSession(ctx, f.srv.store, session, q, nil)
		if round == 2 {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("RPC cancel: %v", err)
			}
		} else if err != nil || out.State != "completed" || out.Session.Storage == "" || out.Session.Options == nil || out.Session.Options.Effort != "high" || len(out.Messages) == 0 || out.Messages[len(out.Messages)-1].Blocks[0].Text != "fixture-result" || round > 0 && out.Session.NativeID != session.NativeID {
			t.Fatalf("Pi round %d state=%q messages=%d storage=%t err=%v", round, out.State, len(out.Messages), out.Session.Storage != "", err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		session = out.Session
	}
	if completed.Load() != 2 {
		t.Fatal("wrong number of native tool completions")
	}
}
