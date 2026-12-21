package cli

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The ordinary CLI entry point, with only the test relay certificate trusted
// in this subprocess. No Keychain or global TLS configuration is modified.
func runReboundFixtureCLI(certPath string) int {
	raw, err := os.ReadFile(certPath)
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(raw) {
		return 1
	}
	x509.SetFallbackRoots(roots)
	// In the ordered case both server-side permissions already exist.
	// Let the first helper deliver its reminder before registering the
	// second one, so that neither loses eligibility before delivery.
	if os.Getenv("MOBTERM_TEST_ORDER_PERMISSIONS") == "1" &&
		slices.Equal(os.Args[1:], []string{"interaction", "wait", "--source", "opencode"}) {
		gate := filepath.Join(filepath.Dir(certPath), "first-request")
		if err := os.Mkdir(gate, 0700); err != nil {
			if !os.IsExist(err) {
				return 1
			}
			// Leave room for one expired outbox lease and its recovery.
			until := time.Now().Add(100 * time.Second)
			for {
				if _, err := os.Stat(filepath.Join(gate, "delivered")); err == nil {
					break
				}
				if time.Now().After(until) {
					return 1
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
	}
	return run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
}

func serveClaudeFixtureCompletion(w http.ResponseWriter, model string, stream bool) {
	message := map[string]any{"type": "message", "role": "assistant", "id": "msg_fixture_" + randomID(), "model": model, "content": []any{}, "usage": map[string]int{"input_tokens": 10, "output_tokens": 1}, "stop_reason": nil}
	if !stream {
		message["content"] = []map[string]string{{"type": "text", "text": "completed"}}
		message["stop_reason"] = "end_turn"
		printJSON(w, message)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(name string, fields map[string]any) {
		fields["type"] = name
		data, _ := json.Marshal(fields)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, data)
	}
	send("message_start", map[string]any{"message": message})
	send("content_block_start", map[string]any{"index": 0, "content_block": map[string]string{"type": "text", "text": ""}})
	send("content_block_delta", map[string]any{"index": 0, "delta": map[string]string{"type": "text_delta", "text": "completed"}})
	send("content_block_stop", map[string]any{"index": 0})
	send("message_delta", map[string]any{"delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 3}})
	send("message_stop", map[string]any{})
}

func TestLivePiReboundReply(t *testing.T) {
	testLiveAgentHost(t, "pi", os.Getenv("PI_BINARY"), "rebound")
}

func TestLivePiShellReply(t *testing.T) {
	testLiveAgentHost(t, "pi", os.Getenv("PI_BINARY"), "shell")
}

func TestLiveClaudeReboundReply(t *testing.T) {
	testLiveAgentHost(t, "claude", os.Getenv("CLAUDE_BINARY"), "rebound")
}

func TestLiveClaudeShellReply(t *testing.T) {
	testLiveAgentHost(t, "claude", os.Getenv("CLAUDE_BINARY"), "shell")
}

func TestLiveOpenCodeReboundReply(t *testing.T) {
	testLiveAgentHost(t, "opencode", os.Getenv("OPENCODE_BINARY"), "rebound")
}

func TestLiveOpenCodeShellReply(t *testing.T) {
	testLiveAgentHost(t, "opencode", os.Getenv("OPENCODE_BINARY"), "shell")
}

func TestLiveOpenCodePermissionScope(t *testing.T) {
	for _, mode := range []string{"ordered", "concurrent"} {
		t.Run(mode, func(t *testing.T) {
			testLiveAgentHost(t, "opencode", os.Getenv("OPENCODE_BINARY"), mode)
		})
	}
}

func testLiveAgentHost(t *testing.T, agent, binary, mode string) {
	t.Helper()
	permissionCase := mode == "ordered" || mode == "concurrent"
	shell := mode == "shell"
	if binary == "" {
		t.Skipf("set %s_BINARY for the interactive reply test", strings.ToUpper(agent))
	}
	root, err := os.MkdirTemp("/tmp", "mt-"+agent+"-reply-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	// The shell close also waits for the second Claude idle_prompt.
	budget := 150 * time.Second
	if agent == "claude" && shell {
		budget += 75 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	s := Store{filepath.Join(root, "store")}
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	p := testPair(id, "")
	events := make(chan Envelope, 8)
	relay := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/pairs/"+p.PairID:
			printJSON(w, map[string]string{"status": "active", "pair_id": p.PairID, "installation_id": id})
		case strings.HasSuffix(r.URL.Path, "/interaction-capabilities"):
			printJSON(w, interactionTestGrant(p))
		case strings.HasSuffix(r.URL.Path, "/capabilities"):
			caps := activityCaps(p)
			caps["unbound_completions_v1"] = true
			printJSON(w, caps)
		case strings.HasSuffix(r.URL.Path, "/events"), strings.Contains(r.URL.Path, "/snapshots/"):
			var envelope Envelope
			if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil {
				t.Errorf("invalid envelope: %v", err)
				return
			}
			if (envelope.Kind == "turn_completed" || permissionCase && envelope.Kind == "needs_input") && strings.HasSuffix(r.URL.Path, "/events") {
				events <- envelope
			}
			printJSON(w, map[string]any{"v": 2, "event_id": envelope.EventID, "state": "accepted", "outbox_handoff": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer relay.Close()
	p.APIURL = relay.URL
	if err = s.savePair(ctx, p); err != nil {
		t.Fatal(err)
	}
	api := API{relay.Client()}
	if permissionCase {
		if err := s.writeJSON("interaction-policy-v1.json", InteractionPolicy{p.PairID: {agent: {"approval": 3}}}); err != nil {
			t.Fatal(err)
		}
	} else {
		cfg := replyTestConfig(p, 3, 0, true)
		cfg.Agent = agent
		key, _ := decode64(p.EncryptionKey, 32)
		cfg.Proof, _ = cfg.mac(key)
		if _, err := replyCommand(ctx, s, api, "configure", bytes.NewReader(interactionFrameBytes(cfg))); err != nil {
			t.Fatal(err)
		}
	}

	const seed = "first fixture input"
	const text = "继续 🧪 second input"
	histories := make(chan []string, 4)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/count_tokens") {
			printJSON(w, map[string]int{"input_tokens": 10})
			return
		}
		var body struct {
			Stream   bool
			Model    string
			Tools    []json.RawMessage
			Messages []struct {
				Role    string
				Content json.RawMessage
			}
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		if permissionCase && len(body.Tools) > 0 {
			firstStep := true
			for _, message := range body.Messages {
				if message.Role == "tool" {
					firstStep = false
					break
				}
			}
			if firstStep {
				serveOpenCodeParallelReads(w)
				return
			}
		}
		var users []string
		for _, m := range body.Messages {
			if m.Role != "user" {
				continue
			}
			keep := func(value string) {
				if agent == "pi" || value == seed || value == text {
					users = append(users, value)
				}
			}
			var content string
			if json.Unmarshal(m.Content, &content) == nil {
				keep(content)
			} else {
				var parts []struct{ Type, Text string }
				if err := json.Unmarshal(m.Content, &parts); err != nil {
					t.Error(err)
					return
				}
				for _, part := range parts {
					if part.Type == "text" {
						keep(part.Text)
					}
				}
			}
		}
		if len(users) > 0 {
			histories <- users
		}
		if agent == "claude" {
			serveClaudeFixtureCompletion(w, body.Model, body.Stream)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"id":"fixture","model":"local","created":1,"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"completed"},"finish_reason":null}]}

data: {"id":"fixture","model":"local","created":1,"object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

data: [DONE]

`)
	}))
	defer model.Close()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(root, agent)
	bin := filepath.Join(root, "bin")
	home := filepath.Join(root, "home")
	for _, dir := range []string{config, bin, home} {
		check(os.Mkdir(dir, 0700))
	}
	check(os.Symlink(binary, filepath.Join(bin, agent)))
	if agent == "pi" {
		check(os.WriteFile(filepath.Join(config, "models.json"), []byte(fmt.Sprintf(`{"providers":{"fixture":{"baseUrl":%q,"api":"openai-completions","apiKey":"synthetic-local","models":[{"id":"local"}]}}}`, model.URL+"/v1")), 0600))
	} else if agent == "opencode" {
		permission := ""
		if permissionCase {
			permission = `"permissions":[{"action":"read","resource":"*","effect":"ask"}],`
			for _, name := range []string{"first.txt", "second.txt"} {
				check(os.WriteFile(filepath.Join(root, name), []byte("fixture"), 0600))
			}
		}
		configJSON := fmt.Sprintf(`{"model":"fixture/local","update":"disable",%s"providers":{"fixture":{"package":"@opencode/ai/providers/openai-compatible","env":["MOBTERM_FIXTURE_KEY"],"settings":{"baseURL":%q},"models":{"local":{"name":"Fixture","capabilities":{"tools":true,"input":["text"],"output":["text"]},"limit":{"context":32000,"output":1024}}}}}}`, permission, model.URL+"/v1")
		check(os.WriteFile(filepath.Join(config, "opencode.json"), []byte(configJSON), 0600))
	} else {
		configJSON := fmt.Sprintf(`{"hasCompletedOnboarding":true,"theme":"dark","projects":{%q:{"hasTrustDialogAccepted":true}},"customApiKeyResponses":{"approved":["offline-fixture"]}}`, root)
		check(os.WriteFile(filepath.Join(config, ".claude.json"), []byte(configJSON), 0600))
	}
	cert := filepath.Join(root, "relay.pem")
	check(os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: relay.Certificate().Raw}), 0600))
	env := []string{
		"HOME=" + home, "PATH=" + bin + ":" + os.Getenv("PATH"), "TERM=xterm-256color",
		"PI_OFFLINE=1", "PI_SKIP_VERSION_CHECK=1", "PI_CODING_AGENT_DIR=" + config,
		"MOBTERM_CONFIG_DIR=" + s.Dir, "MOBTERM_TEST_RELAY_CERT=" + cert,
		"GODEBUG=x509usefallbackroots=1", "NO_PROXY=127.0.0.1,localhost",
		// Race-instrumented helpers must still exit within the native protocol deadlines.
		"GORACE=atexit_sleep_ms=0",
	}
	if mode == "ordered" {
		env = append(env, "MOBTERM_TEST_ORDER_PERMISSIONS=1")
	}
	if agent == "claude" {
		env = append(env, "CLAUDE_CONFIG_DIR="+config, "DISABLE_AUTOUPDATER=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "ANTHROPIC_API_KEY=offline-fixture", "ANTHROPIC_BASE_URL="+model.URL)
	}
	if agent == "opencode" {
		env = append(env, "HTTP_PROXY=http://127.0.0.1:1", "HTTPS_PROXY=http://127.0.0.1:1", "OPENCODE_CONFIG_DIR="+config, "OPENCODE_DISABLE_AUTOUPDATE=1", "MOBTERM_FIXTURE_KEY=synthetic", "XDG_CONFIG_HOME="+filepath.Join(root, "xdg-config"), "XDG_DATA_HOME="+filepath.Join(root, "data"), "XDG_STATE_HOME="+filepath.Join(root, "state"), "XDG_CACHE_HOME="+filepath.Join(root, "cache"))
	}
	command := func(cmd string, args ...string) string {
		t.Helper()
		c := exec.CommandContext(ctx, cmd, args...)
		c.Dir, c.Env = root, env
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", filepath.Base(cmd), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	cli, err := os.Executable()
	check(err)
	if agent == "pi" && !runtimeVersionSupported("pi", command(binary, "--version")) {
		t.Skip("native Pi version is below the ordinary reply minimum")
	}
	command(cli, "hooks", "install", "--agent", agent, "--json")
	socket := filepath.Join(root, "tmux.sock")
	tmux := func(args ...string) string {
		t.Helper()
		return command("tmux", append([]string{"-u", "-f", "/dev/null", "-S", socket}, args...)...)
	}
	file := filepath.Join(root, "session.jsonl")
	launch := "exec " + shellQuote(binary) + " --provider fixture --model local --session " + shellQuote(file)
	if agent == "claude" {
		launch = "exec " + shellQuote(binary) + " --model sonnet"
	}
	originalLaunch := launch + " " + shellQuote(seed)
	if agent == "opencode" {
		launch = "exec " + shellQuote(binary) + " --standalone"
		originalLaunch = launch
	}
	if shell {
		// Allocate a controlling PTY without advertising any multiplexer.
		originalLaunch = "exec /usr/bin/env -u TMUX -u TMUX_PANE " + strings.TrimPrefix(originalLaunch, "exec ")
	}
	pane := tmux("new-session", "-d", "-P", "-F", "#{pane_id}", "-x", "120", "-y", "35", "-c", root, originalLaunch)
	defer exec.Command("tmux", "-S", socket, "kill-server").Run()
	if agent == "opencode" {
		// --prompt can run before OpenCode selects the loopback model. Only
		// enter the synthetic first prompt in this test-owned PTY after the
		// fixture appears. Every follow-up must arrive through the native API.
		until := time.Now().Add(45 * time.Second)
		for !strings.Contains(tmux("capture-pane", "-p", "-t", pane), "Fixture") {
			if time.Now().After(until) {
				t.Fatal("OpenCode did not select the isolated fixture model")
			}
			time.Sleep(200 * time.Millisecond)
		}
		tmux("send-keys", "-t", pane, "-l", seed)
		time.Sleep(250 * time.Millisecond)
		tmux("send-keys", "-t", pane, "Enter")
	}
	// A short native sender can leave a durable notification for normal outbox recovery.
	flushDue := func(kind string) {
		records, e := outboxRecords(ctx, s, p.PairID, false)
		if e == nil {
			now := time.Now().Unix()
			for _, d := range records {
				if d.Kind == kind && d.State == "pending" && d.Lease <= now && d.Next <= now {
					t.Log("recovering the pending source notification with outbox flush")
					command(cli, "outbox", "flush", "--json")
					return
				}
			}
		}
	}
	if permissionCase {
		// Standalone TUI and server share the selected official binary.
		banner := command(binary, "--version")
		policy := agentCompatibilities["opencode"]
		if policy.evaluate(banner) != "" {
			t.Fatal("unsupported OpenCode test version")
		}
		verifyLivePermissionScope(t, ctx, s, api, p, events, flushDue, strings.TrimPrefix(banner, policy.prefix), mode == "ordered")
		return
	}
	var envelope Envelope
	recoverDelivery := time.NewTicker(5 * time.Second)
	defer recoverDelivery.Stop()
	for envelope.EventID == "" {
		select {
		case envelope = <-events:
		case <-recoverDelivery.C:
			flushDue("turn_completed")
		case <-ctx.Done():
			t.Fatal("original completion did not reach relay")
		}
	}
	f := replyFrame{bodyIdentity: bodyIdentity{1, p.APIURL, id, p.PairID, envelope.EventID, envelopeBodyDigest(envelope), randomID()}}
	var original replyRecord
	for ctx.Err() == nil {
		records, e := outboxRecords(ctx, s, p.PairID, false)
		check(e)
		for _, d := range records {
			if d.EventID != envelope.EventID || d.Reply == nil {
				continue
			}
			original, e = readReply(s, d.Reply.SourceID)
			if e == nil && original.NativeTurn != "" && original.NativeStorage != "" {
				break
			}
		}
		if original.NativeTurn != "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if original.NativeTurn == "" || original.NativeStorage == "" {
		t.Fatal("real source did not register a stable storage and assistant entry")
	}
	newPane := pane
	if shell {
		payload := summaryPlaintext(t, p, envelope)
		if payload["locator"] != nil || payload["installation_id"] != id || payload["agent"] != agent || !installationOnly(original.Locator) {
			t.Fatal("shell completion leaked or fabricated a locator")
		}
	} else {
		tmux("respawn-pane", "-k", "-t", pane, "exec /bin/sleep 120")
		if agent == "claude" {
			launch += " --resume " + shellQuote(original.Session)
			// Keep a real interactive PTY for Claude, while this new host has no
			// multiplexer namespace through which the adapter can prove a locator.
			launch = "exec /usr/bin/env -u TMUX -u TMUX_PANE " + strings.TrimPrefix(launch, "exec ")
		}
		if agent == "opencode" {
			launch += " --session " + shellQuote(original.Session)
		}
		newPane = tmux("new-window", "-d", "-P", "-F", "#{pane_id}", "-c", root, launch)
		if newPane == pane {
			t.Fatal("expected a different pane")
		}
		for ctx.Err() == nil {
			host, e := currentNativeHost(s, original.NativeStorage, func(h nativeHost) bool { return h.Logical == original.LogicalSession })
			if e == nil && host.PID != original.ParentPID {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	f.Expires = time.Now().Unix() + 30
	latest, e := replyRequest(ctx, s, api, p, "latest", f)
	check(e)
	if agent == "claude" || shell {
		if latest.State != "unavailable" || latest.Reason != "navigation_binding_unconfirmed" || latest.Locator != nil {
			t.Fatalf("unmapped PTY produced a navigation target: %s %s", latest.State, latest.Reason)
		}
	} else if latest.State != "current" || latest.Locator == nil || latest.Locator.PaneID != newPane || latest.Locator.OccupantID == "" || latest.Locator.OccupantID == original.Locator.OccupantID {
		t.Fatalf("restored host did not prove its own strong pane: %s %s", latest.State, latest.Reason)
	}
	eligible, err := replyRequest(ctx, s, api, p, "inspect", f)
	check(err)
	if eligible.State != "eligible" {
		t.Fatalf("restored inspect: %s %s", eligible.State, eligible.Reason)
	}
	current, err := readReply(s, original.SourceID)
	check(err)
	if shell {
		if current.ParentPID != original.ParentPID || current.ParentBirth != original.ParentBirth || current.OwnerToken != original.OwnerToken {
			t.Fatal("fresh shell reply changed its original owner")
		}
	} else if current.ParentPID == original.ParentPID || current.ParentBirth == original.ParentBirth || current.OwnerToken == original.OwnerToken || current.NativeTurn != original.NativeTurn || current.Locator != original.Locator {
		t.Fatal("rebind did not keep the exact source and transfer the live waiter")
	}
	decision := replySendFrame(f, current, text)
	decision.Expires = min(decision.Expires, eligible.Expires)
	sent, err := replyRequest(ctx, s, api, p, "send", decision)
	check(err)
	if sent.State != "decision_recorded" {
		t.Fatalf("send: %s %s", sent.State, sent.Reason)
	}
	for i, want := range [][]string{{seed}, {seed, text}} {
		select {
		case got := <-histories:
			if !slices.Equal(got, want) {
				t.Fatalf("model call %d received wrong user history %q", i, got)
			}
		case <-ctx.Done():
			t.Fatalf("missing model call %d", i)
		}
	}
	wantReceipt := "delivery_unknown"
	if agent == "opencode" {
		wantReceipt = "native_consumed"
	}
	if agent == "claude" {
		wantReceipt = "native_accepted"
	}
	decision.Text = ""
	for ctx.Err() == nil {
		decision.Expires = time.Now().Unix() + 30
		status, err := replyRequest(ctx, s, api, p, "status", decision)
		check(err)
		if status.State == wantReceipt {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	check(ctx.Err())
	if shell {
		// Only the second completion may close this original foreground TUI.
		var latest Envelope
		for latest.EventID == "" || latest.EventID == envelope.EventID {
			select {
			case latest = <-events:
			case <-recoverDelivery.C:
				flushDue("turn_completed")
			case <-ctx.Done():
				t.Fatal("missing completion after native reply")
			}
		}
		verifyLiveShellClose(t, ctx, s, api, p, agent, envelope, latest)
	} else {
		tmux("kill-pane", "-t", newPane)
	}
	decision.Expires = time.Now().Unix() + 30
	status, err := replyRequest(ctx, s, api, p, "status", decision)
	check(err)
	durable, err := readReply(s, original.SourceID)
	check(err)
	if status.State != wantReceipt || status.Decision != decision.DecisionID || durable.Frame == nil || durable.Frame.Text != "" || durable.Frame.DecisionID != decision.DecisionID {
		t.Fatal("original decision did not remain queryable without its body after native exit")
	}
}

func verifyLiveShellClose(t *testing.T, ctx context.Context, s Store, api API, p Pair, agent string, old, latest Envelope) {
	t.Helper()
	if _, err := manageRuntime(ctx, s, "status", runtimeRequest{V: 1, APIURL: p.APIURL, InstallationID: p.InstallationID}, false); err != nil {
		t.Fatal(err)
	}
	runtime, err := readRuntimeRecord(s, digest(p.APIURL))
	if err != nil {
		t.Fatal(err)
	}
	srv := agentSessionService{store: s, runtime: runtime}
	closeRequest := func(event Envelope) agentSessionRequest {
		source := summaryPlaintext(t, p, event)["source"].(map[string]any)
		return agentSessionRequest{agentSessionID: agentSessionID{1, p.APIURL, p.InstallationID, p.PairID, newRuntimeUUID()},
			Agent: agent, Event: event.EventID, Envelope: envelopeBodyDigest(event), Session: source["session"].(string)}
	}
	if r := srv.execute(ctx, api, "close", closeRequest(old)); r.State != "failed" || r.Error != "target_unverified" {
		t.Fatal("superseded close", r.State, r.Error)
	}
	current := closeRequest(latest)
	result := srv.execute(ctx, api, "close", current)
	for until := time.Now().Add(10 * time.Second); result.State == "closing" && time.Now().Before(until); {
		time.Sleep(150 * time.Millisecond)
		result = srv.execute(ctx, api, "status", agentSessionRequest{agentSessionID: current.agentSessionID})
	}
	if result.State != "closed" {
		t.Fatal("native shell close", result.State, result.Error)
	}
}

// Each tool gets its own native request with a shared assistant message.
func serveOpenCodeParallelReads(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream")
	for index, name := range []string{"first.txt", "second.txt"} {
		args, _ := json.Marshal(map[string]string{"path": name})
		call := map[string]any{"index": index, "id": fmt.Sprintf("call_%d", index), "type": "function", "function": map[string]string{"name": "read", "arguments": string(args)}}
		delta := map[string]any{"role": "assistant", "tool_calls": []any{call}}
		payload, _ := json.Marshal(map[string]any{"id": "fixture", "model": "local", "created": 1, "object": "chat.completion.chunk", "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}}})
		fmt.Fprintf(w, "data: %s\n\n", payload)
	}
	fmt.Fprint(w, `data: {"id":"fixture","model":"local","created":1,"object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

data: [DONE]

`)
}

func verifyLivePermissionScope(t *testing.T, ctx context.Context, s Store, api API, p Pair, events <-chan Envelope, flushDue func(string), serverVersion string, ordered bool) {
	t.Helper()
	// Only the latest native request can start a decision. Concurrent asks
	// can supersede the first reminder before delivery. Require the current
	// relay notification and both independently registered native waiters.
	recoverDelivery := time.NewTicker(5 * time.Second)
	defer recoverDelivery.Stop()
	notices := make(map[string]string)
	var requestID, staleID string
	var nativeIDs []string
	for requestID == "" {
		select {
		case e := <-events:
			if e.Kind != "needs_input" {
				continue
			}
			plain := summaryPlaintext(t, p, e)
			hint, _ := plain["interaction"].(map[string]any)
			id, _ := hint["request_id"].(string)
			if id == "" {
				t.Fatal("native reminder lacks interaction")
			}
			notices[id] = e.EventID
			if ordered && len(notices) == 1 {
				if err := os.WriteFile(filepath.Join(filepath.Dir(s.Dir), "first-request", "delivered"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				continue
			}
			db, err := loadRuns(s)
			if err != nil {
				t.Fatal(err)
			}
			for _, run := range db.Runs {
				if run.Agent != "opencode" || run.Streams[p.PairID] != e.StreamID || len(run.Requests) != 2 {
					continue
				}
				head := db.ReplyHeads[replyScope(p.InstallationID, run.LogicalSession)]
				if head.Request != id {
					continue
				}
				for nativeID, pending := range run.Requests {
					if pending.State != "waiting_approval" || pending.Interaction == nil {
						t.Fatal("missing native approval waiter")
					}
					if pending.Interaction.RequestID != id {
						staleID = pending.Interaction.RequestID
					}
					nativeIDs = append(nativeIDs, nativeID)
				}
				slices.Sort(nativeIDs)
				requestID = id
				break
			}
		case <-recoverDelivery.C:
			flushDue("needs_input")
		case <-ctx.Done():
			t.Fatal("missing current permission notification or one of the two native waiters")
		}
	}
	r, err := interactionRead(s, requestID)
	if err != nil {
		t.Fatal(err)
	}
	lookup := InteractionFrame{V: 1, PairID: p.PairID, RequestID: requestID}
	inspected, err := interactionCommand(ctx, s, api, "inspect", bytes.NewReader(interactionFrameBytes(lookup)))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := inspected.(map[string]any)["request_json"].(string)
	var spec InteractionSpec
	expectedScope := "message"
	if openCodeScopeVersion(serverVersion) == "session" {
		expectedScope = "session"
	}
	if interactionJSON([]byte(raw), &spec) != nil || !spec.openCodeDenyValid() || spec.DenyScope.Kind != expectedScope ||
		spec.DenyScope.ServerVersion != serverVersion || !slices.Equal(spec.DenyScope.PendingIDs, nativeIDs) || digest(raw) != r.Digest {
		t.Fatal("latest permission did not prove the original server and both pending tools")
	}
	stale, err := interactionRead(s, staleID)
	var earlier InteractionSpec
	if err != nil || interactionJSON([]byte(stale.RequestJSON), &earlier) != nil || !earlier.openCodeDenyValid() ||
		earlier.NativeID == spec.NativeID || !slices.Contains(nativeIDs, earlier.NativeID) ||
		earlier.Locator != spec.Locator || earlier.RunID != spec.RunID || earlier.SessionID != spec.SessionID ||
		earlier.DenyScope.ServerPID != spec.DenyScope.ServerPID || earlier.DenyScope.ServerVersion != serverVersion ||
		earlier.DenyScope.RouteID != spec.DenyScope.RouteID || earlier.DenyScope.MessageID != spec.DenyScope.MessageID {
		t.Fatal("parallel waiter did not belong to the original server and message")
	}
	if ordered && (len(notices) != 2 || notices[staleID] == "" || notices[staleID] == notices[requestID]) {
		t.Fatal("ordered reminders did not identify both native requests")
	}
	respond := func(frame InteractionFrame) (any, error) {
		return interactionCommand(ctx, s, api, "respond", bytes.NewReader(interactionFrameBytes(frame)))
	}
	if _, err := respond(reviewDecisionFrame(p, stale, "deny", "{}")); err == nil || err.Error() != "interaction_source_changed" {
		t.Fatalf("older request was not rejected as stale %v", err)
	}
	decision := reviewDecisionFrame(p, r, "deny", "{}")
	if _, err := respond(decision); err != nil {
		t.Fatal(err)
	}
	// The waiter exits after handing the dispatch to the TUI. Status can report
	// an indeterminate outcome until the separate receipt writer finishes.
	for ctx.Err() == nil {
		r, err := interactionRead(s, requestID)
		if err != nil {
			t.Fatal(err)
		}
		if r.State == "dispatching" || r.State == "decision_recorded" {
			time.Sleep(100 * time.Millisecond)
			continue
		}
		status, err := interactionCommand(ctx, s, api, "status", bytes.NewReader(interactionFrameBytes(lookup)))
		if err != nil {
			t.Fatal(err)
		}
		if state := status.(map[string]any)["state"]; state != "response_written" {
			t.Fatalf("unexpected deny receipt %v", state)
		}
		repeated, err := respond(decision)
		receipt, _ := repeated.(map[string]any)
		if err != nil || receipt["state"] != "response_written" || receipt["decision_id"] != decision.DecisionID {
			t.Fatal("repeated decision did not return the original receipt")
		}
		if _, err := respond(reviewDecisionFrame(p, r, "deny", "{}")); err == nil || err.Error() != "interaction_conflict" {
			t.Fatalf("a second decision was not rejected %v", err)
		}
		return
	}
	t.Fatal("no response to native deny")
}
