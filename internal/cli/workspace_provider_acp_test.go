package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWorkspaceProviderACPSegmentOrder(t *testing.T) {
	for _, tc := range []struct{ name, first, second string }{
		{"same", "m", "m"}, {"distinct", "m", "n"}, {"missing", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := workspaceProviderResult{Session: workspaceSession{NativeID: "ses_test"}}
			var live []workspaceMessage
			turn := workspaceACPTurn{
				workspaceCLIStream: workspaceCLIStream{out: &out, operation: newRuntimeUUID(), emit: func(m workspaceMessage) {
					live = upsertWorkspaceMessage(live, m)
				}},
			}
			update := func(payload string) {
				t.Helper()
				turn.last = time.Time{} // Observe every preview without depending on wall time.
				if err := turn.update(json.RawMessage(`{"sessionId":"ses_test","update":` + payload + `}`)); err != nil {
					t.Fatal(err)
				}
			}
			chunk := func(id, text string) {
				update(fmt.Sprintf(`{"sessionUpdate":"agent_message_chunk","messageId":%q,"content":{"type":"text","text":%q}}`, id, text))
			}
			chunk(tc.first, "A")
			if len(live) != 1 {
				t.Fatal("missing initial preview")
			}
			first := live[0].ID
			update(`{"sessionUpdate":"tool_call","toolCallId":"call_1","name":"read","status":"pending","rawInput":{"path":"a.go"}}`)
			chunk(tc.second, "B")
			chunk(tc.second, "C")
			if len(live) != 3 || live[0].ID != first || live[0].Blocks[0].Text != "A" || live[2].Blocks[0].Text != "BC" {
				t.Fatal("a later preview replaced or displaced an earlier segment")
			}
			second := live[2].ID
			pending := live[1]
			update(`{"sessionUpdate":"tool_call_update","toolCallId":"call_1","content":[{"type":"content","content":{"type":"text","text":"first"}},{"type":"content","content":{"type":"text","text":"second"}}]}`)
			update(`{"sessionUpdate":"tool_call_update","toolCallId":"call_1","status":"completed"}`)
			if pending.Blocks[0].Text != "" || live[1].Blocks[0].ToolInput != `{"path":"a.go"}` || live[1].Blocks[0].Text != "first\nsecond" {
				t.Fatal("ACP dropped earlier tool data or mutated a previous event")
			}
			chunk(tc.second, "D")
			turn.flush()
			if len(live) != 4 || live[0].ID != first || live[2].ID != second || live[3].Blocks[0].Text != "D" ||
				live[1].Role != "tool" || live[1].Blocks[0].State != "completed" || live[1].Blocks[0].Name != "read" {
				t.Fatal("late tool update changed the order or dropped the continuation")
			}
			if !reflect.DeepEqual(live, out.Messages) || !reflect.DeepEqual(mergeWorkspaceTurn(live, out.Messages), out.Messages) {
				t.Fatal("live and committed ACP histories diverged")
			}
		})
	}
}

func TestWorkspaceProviderACPInterleavedMedia(t *testing.T) {
	out := workspaceProviderResult{Session: workspaceSession{NativeID: "ses_test"}}
	var previews []workspaceMessage
	turn := workspaceACPTurn{workspaceCLIStream: workspaceCLIStream{out: &out, operation: newRuntimeUUID(),
		emit: func(m workspaceMessage) { previews = append(previews, m) }}}
	for _, content := range []string{
		`{"type":"text","text":"before"}`,
		`{"type":"image","data":"` + providerFixturePNG + `"}`,
		`{"type":"text","text":"after"}`,
	} {
		turn.last = time.Time{}
		if err := turn.update(json.RawMessage(`{"sessionId":"ses_test","update":{"sessionUpdate":"agent_message_chunk","messageId":"m","content":` + content + `}}`)); err != nil {
			t.Fatal(err)
		}
	}
	turn.flush()
	if len(out.Messages) != 1 || len(previews) < 2 || len(previews[0].Blocks) != 1 || previews[0].Blocks[0].Text != "before" {
		t.Fatal("preview was mutated or split")
	}
	blocks := out.Messages[0].Blocks
	if len(blocks) != 3 || blocks[0].Text != "before" || blocks[1].Kind != "image" || blocks[2].Text != "after" || blocks[2].Partial ||
		!reflect.DeepEqual(blocks, previews[len(previews)-2].Blocks) {
		t.Fatal("streamed or committed content moved across inline media")
	}
}

func TestWorkspaceProviderACPRequest(t *testing.T) {
	w := workspaceSession{Agent: "opencode", ID: randomID(), NativeID: "ses_test"}
	run, end, err := newWorkspaceRun(w)
	if err != nil {
		t.Fatal(err)
	}
	defer end()
	out := workspaceProviderResult{Session: w}
	turn := workspaceACPTurn{workspaceCLIStream: workspaceCLIStream{run: run, out: &out, operation: newRuntimeUUID()}, seen: map[string]bool{}, pair: "pair"}
	permission := json.RawMessage(`{"sessionId":"ses_test","toolCall":{"name":"read","toolCallId":"tool","rawInput":{"path":"sample.txt"}},"options":[{"optionId":"once","kind":"allow_once"},{"optionId":"always","kind":"allow_always"},{"optionId":"reject","kind":"reject_once"}]}`)
	if turn.request(json.RawMessage("0"), "session/request_permission", permission) != nil {
		t.Fatal("permission")
	}
	pending := liveWorkspaceRequests(w)
	if len(pending) != 1 || len(pending[0].Actions) != 2 || !strings.Contains(pending[0].Detail, "sample.txt") {
		t.Fatal("missing input")
	}
	q := workspaceRequestFrame{RequestID: pending[0].ID, Decision: "allow_always"}
	q.Pair = "pair"
	if _, err := run.take(q); err == nil {
		t.Fatal("permanent permission")
	}
	q.Decision = "allow_once"
	v, err := run.take(q)
	b, _ := json.Marshal(v)
	if err != nil || !bytes.Contains(b, []byte(`"optionId":"once"`)) {
		t.Fatal("single permission")
	}
	if turn.request(json.RawMessage("0"), "session/request_permission", permission) == nil {
		t.Fatal("duplicate id")
	}
	form := json.RawMessage(`{"mode":"form","sessionId":"ses_test","message":"Select","requestedSchema":{"type":"object","properties":{"q0":{"type":"string","title":"Letter","oneOf":[{"const":"A","title":"Alpha","description":"First"},{"const":"B","title":"Beta","description":"Second"}]},"q1":{"type":"array","items":{"anyOf":[{"const":"yes","title":"Yes"},{"const":"no","title":"No"}]}}},"required":["q0"]}}`)
	if err := turn.request(json.RawMessage("1"), "elicitation/create", form); err != nil {
		t.Fatal(err)
	}
	r := liveWorkspaceRequests(w)[0]
	if len(r.Fields) != 2 || r.Fields[1].Type != "multiselect" || !strings.Contains(r.Detail, "Beta") {
		t.Fatal("single and multiple choices")
	}
	q.RequestID, q.Decision = r.ID, "answer"
	q.Answers = map[string]json.RawMessage{"q0": json.RawMessage(`"missing"`)}
	if _, err := run.take(q); err == nil {
		t.Fatal("invalid answer")
	}
	q.Answers = map[string]json.RawMessage{"q0": json.RawMessage(`"B"`), "q1": json.RawMessage(`["yes"]`)}
	if _, err := run.take(q); err != nil {
		t.Fatal(err)
	}
	if err := turn.update(json.RawMessage(`{"sessionId":"ses_other","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"hidden"}}}`)); err == nil {
		t.Fatal("cross session stream")
	}
}

// Run only against the npm 2.7.0 fixture. The service uses an isolated home,
// a synthetic OpenAI-compatible model and a private ephemeral loopback port.
func TestWorkspaceProviderACPIsolatedFixture(t *testing.T) {
	binary := os.Getenv("MOBTERM_ACP_FIXTURE_CLI")
	if binary == "" || runtime.GOOS != "darwin" {
		t.Skip("requires isolated OpenCode fixture")
	}
	binary, err := filepath.EvalSymlinks(binary)
	if err != nil || !strings.HasPrefix(binary, "/private/tmp/") {
		t.Fatal("OpenCode fixture must be under /tmp")
	}
	file, err := os.Open(binary)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	file.Close()
	if err != nil || hex.EncodeToString(hash.Sum(nil)) != "7e155f26d0e3878dd5e8c6936db25e50c433758b8ee04d090d310babfd75c5bb" {
		t.Fatal("requires @opencode/cli-darwin-x64 2.7.0")
	}
	f := newWorkspaceFixture(t)
	t.Setenv("XDG_CONFIG_HOME", f.dir+"/config")
	t.Setenv("OPENCODE_CONFIG_DIR", f.dir+"/config/opencode")
	var completed atomic.Int64
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
			Tools []json.RawMessage
		}
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&body) != nil || len(body.Messages) == 0 {
			http.Error(w, "invalid", 400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		last := body.Messages[len(body.Messages)-1]
		delta, finish := `{"role":"assistant","content":"fixture-result"}`, "stop"
		if len(body.Tools) > 0 {
			if last.Role == "tool" {
				count := completed.Add(1)
				if count == 1 && !bytes.Contains(last.Content, []byte("fixture-data")) || count == 2 && !bytes.Contains(last.Content, []byte("Beta")) {
					t.Error("wrong native tool result")
				}
			} else {
				tool, input := "read", `{"path":"sample.txt"}`
				if completed.Load() == 1 {
					tool, input = "question", `{"questions":[{"question":"Pick a letter","header":"Letter","options":[{"label":"Alpha","description":"First"},{"label":"Beta","description":"Second"}]}]}`
				}
				delta, finish = fmt.Sprintf(`{"role":"assistant","tool_calls":[{"id":"fixture_%d","index":0,"type":"function","function":{"name":"%s","arguments":%q}}]}`, completed.Load(), tool, input), "tool_calls"
			}
		}
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":%s,\"finish_reason\":null}]}\n\n", delta)
		fmt.Fprintf(w, "data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"fixture\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"%s\"}]}\n\ndata: [DONE]\n\n", finish)
	}))
	defer model.Close()
	sandbox := `(version 1)(allow default)(deny file-read* file-write* (subpath "/Users"))(deny network-outbound)(allow network-outbound (remote ip "localhost:*"))`
	wrapper := "#!/bin/sh\nexport OPENCODE_DISABLE_AUTOUPDATE=1 OPENCODE_DISABLE_MODELS_FETCH=1\nexec /usr/bin/sandbox-exec -p " + shellQuote(sandbox) + " " + shellQuote(binary) + " \"$@\"\n"
	providerFixtureFile(t, f.dir+"/opencode", wrapper)
	if err := os.Chmod(f.dir+"/opencode", 0700); err != nil {
		t.Fatal(err)
	}
	providerFixtureFile(t, f.dir+"/project/sample.txt", "fixture-data")
	providerFixtureFile(t, os.Getenv("OPENCODE_CONFIG_DIR")+"/opencode.json", fmt.Sprintf(`{"model":"fake/fixture","providers":{"fake":{"name":"Fixture","package":"@ai-sdk/openai-compatible","settings":{"apiKey":"fixture","baseURL":"%s/v1"},"models":{"fixture":{"name":"Fixture","capabilities":{"tools":true}}}}},"permissions":[{"action":"*","resource":"*","effect":"ask"}],"update":"disable"}`, model.URL))
	ctx, cancel := context.WithTimeout(f.ctx, 80*time.Second)
	defer cancel()
	query := f.frame("models", nil)
	query.Agent = "opencode"
	if page := f.call(t, "inspect", query); !slices.ContainsFunc(page.Catalog, func(m workspaceModelChoice) bool { return m.ID == "fake/fixture" }) {
		t.Fatalf("missing isolated OpenCode model: %s %s, count=%d", page.State, page.Error, len(page.Catalog))
	}
	session := workspaceSession{ID: digest(newRuntimeUUID())}
	var prior *workspaceACP
	defer closeWorkspaceACP(session)
	for round := range 3 {
		q := f.frame("create", nil)
		q.Agent, q.Model, q.Text, q.Directory = "opencode", "fake/fixture", "example", f.dir+"/project"
		if round > 0 {
			q.Action = "reply"
			q.Options = &workspaceModelOptions{Effort: "high", Mode: "default"}
		}
		done := make(chan error, 1)
		pending := make(chan workspaceRequest, 4)
		session.onRequest = func(req workspaceRequest) { pending <- req }
		go func(w workspaceSession) {
			for {
				select {
				case <-ctx.Done():
					done <- ctx.Err()
					return
				case req := <-pending:
					reply := f.frame("respond", nil)
					reply.RequestID, reply.Decision = req.ID, "allow_once"
					if req.Kind == "elicitation" {
						reply.Decision, reply.Answers = "answer", map[string]json.RawMessage{"q0": json.RawMessage(`"Beta"`)}
					}
					if round == 2 {
						reply.Action = "interrupt"
					}
					_, err := actWorkspaceSession(ctx, f.srv.store, w, reply, nil)
					if err != nil || round != 1 || req.Kind == "elicitation" {
						done <- err
						return
					}
				}
			}
		}(session)
		out, err := actWorkspaceSession(ctx, f.srv.store, session, q, nil)
		if round == 2 {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("ACP cancel: %v", err)
			}
		} else if err != nil || out.State != "completed" || out.Session.Storage == "" || len(out.Messages) == 0 || out.Messages[len(out.Messages)-1].Blocks[0].Text != "fixture-result" || round > 0 && out.Session.NativeID != session.NativeID {
			t.Fatalf("ACP round %d state=%q messages=%d storage=%t err=%v", round, out.State, len(out.Messages), out.Session.Storage != "", err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		session = out.Session
		if session.Model != q.Model || len(session.Catalog) != 1 || !session.Catalog[0].Plan ||
			!slices.Contains(session.Catalog[0].Efforts, "high") || session.Options == nil ||
			round > 0 && *session.Options != *q.Options {
			t.Fatal("missing OpenCode model options or incorrect selected effort")
		}
		if round < 2 {
			idleWorkspaceACP.Lock()
			lease := idleWorkspaceACP.clients[session.ID]
			idleWorkspaceACP.Unlock()
			if lease == nil || prior != nil && lease.client != prior {
				t.Fatal("ACP child not retained")
			}
			prior = lease.client
			if round == 1 {
				records, err := readOpenCodeWorkspace(ctx, session)
				if err != nil || len(records) < 4 {
					t.Fatalf("native history: %d, %v", len(records), err)
				}
				closeWorkspaceACP(session)
			}
		}
	}
	if completed.Load() != 2 {
		t.Fatal("wrong native turn count")
	}
}
