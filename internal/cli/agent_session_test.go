package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestAgentSessionRuntime(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		if os.Getenv("MOBTERM_REQUIRE_TMUX") == "1" {
			t.Fatal(err)
		}
		t.Skip("tmux required")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", home+":"+os.Getenv("PATH"))
	project := "demo project ' & $(ignored) #{socket_path}"
	dir := filepath.Join(home, project)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "codex"), []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> launched\nexec /bin/sleep 90\n"), 0700); err != nil {
		t.Fatal(err)
	}
	var p Pair
	var checks atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "GET" || req.URL.Path != "/v1/pairs/"+p.PairID || req.Header.Get("Authorization") != "Bearer "+p.SendToken {
			w.WriteHeader(400)
			t.Error("unexpected request")
			return
		}
		checks.Add(1)
		printJSON(w, map[string]string{"status": "active", "installation_id": p.InstallationID, "pair_id": p.PairID})
	}))
	defer server.Close()
	cert := filepath.Join(home, "ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSL_CERT_FILE", cert)
	t.Setenv("GODEBUG", "x509sslcertoverrideplatform=1")
	s, rt, _ := runtimeFixture(t, server.URL)
	t.Setenv("MOBTERM_CONFIG_DIR", s.Dir)
	p = testPair(rt.InstallationID, server.URL)
	if err := s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	start := agentSessionRequest{agentSessionID: agentSessionID{1, server.URL, p.InstallationID, p.PairID, newRuntimeUUID()}, Agent: "codex", Directory: "~/" + project}
	call := func(op string, q agentSessionRequest) agentSessionReceipt {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := run([]string{"agent-session", op, "--stdin-frame"}, bytes.NewReader(framed(q)), &stdout, &stderr)
		var result agentSessionReceipt
		if code != 0 || stderr.Len() != 0 || interactionJSON(stdout.Bytes(), &result) != nil || result.agentSessionID != q.agentSessionID {
			t.Fatalf("invalid %s response code %d and err %q", op, code, stderr.String())
		}
		return result
	}
	if r := call("start", start); r.State != "failed" || r.Error != "runtime_unavailable" {
		t.Fatal(r)
	}
	if _, err := manageRuntime(t.Context(), s, "start", rt, true); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := manageRuntime(ctx, s, "stop", rt, true); err != nil {
			t.Error(err)
		}
	}()
	// Separate each daemon's automatic Pair read from the session's own
	// authorization check, so replay still has to issue zero new requests.
	waitStartupRead := func(want int32) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
		defer cancel()
		for checks.Load() < want && sleepRuntime(ctx, 10*time.Millisecond) {
		}
		if checks.Load() != want {
			t.Fatal("unexpected startup Pair checks", checks.Load())
		}
	}
	waitStartupRead(1)
	status := agentSessionRequest{agentSessionID: start.agentSessionID}
	if r := call("status", status); r.State != "unknown" || r.Error != "operation_not_found" {
		t.Fatal(r)
	}
	data, err := readRuntimeRecord(s, digest(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(filepath.Dir(runtimeSocket(data)), "a-"+digest(start.Operation)[:20])
	defer os.Remove(socket)
	defer exec.Command("tmux", "-S", socket, "kill-server").Run()
	r := call("start", start)
	canonical, _ := filepath.EvalSymlinks(dir)
	if r.State != "running" || r.Agent != start.Agent || r.Start != start.Operation || r.Directory != canonical || r.Locator == nil || r.Locator.Namespace != socket || r.Locator.OccupantID == "" {
		t.Fatalf("start %+v", r)
	}
	if err := approvalTarget(t.Context(), s, *r.Locator); err != nil {
		t.Fatal(err)
	}
	if again := call("start", start); again.State != "running" || again.Locator == nil || *again.Locator != *r.Locator || checks.Load() != 2 {
		t.Fatal("replayed start", again)
	}
	mismatch := start
	mismatch.Directory = "~"
	if r := call("start", mismatch); r.Error != "operation_conflict" {
		t.Fatal(r)
	}
	// The shell creates this file before printf writes the argument.
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); {
		if info, err := os.Stat(filepath.Join(dir, "launched")); err == nil && info.Size() != 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if out, err := os.ReadFile(filepath.Join(dir, "launched")); err != nil || string(out) != "--no-daemon\n" {
		t.Fatal("expected exactly one launch in selected cwd", err)
	}
	if _, err := manageRuntime(t.Context(), s, "restart", rt, true); err != nil {
		t.Fatal(err)
	}
	waitStartupRead(3)
	if r := call("status", status); r.State != "running" {
		t.Fatal("lost receipt on restart", r)
	}
	closeReq := agentSessionRequest{agentSessionID: start.agentSessionID, Agent: "codex", Start: start.Operation}
	closeReq.Operation = newRuntimeUUID()
	bad := closeReq
	bad.Operation = newRuntimeUUID()
	bad.Agent = "pi"
	if r := call("close", bad); r.Error != "target_unverified" {
		t.Fatal(r)
	}
	bad = closeReq
	bad.Operation, bad.Event, bad.Envelope, bad.Session = newRuntimeUUID(), randomID(), digest("event"), digest("session")
	if r := call("close", bad); r.Error != "target_unverified" {
		t.Fatal(r)
	}
	if r := call("status", status); r.State != "running" {
		t.Fatal("foreign close affected session", r)
	}
	if r := call("close", closeReq); r.State != "closed" && r.State != "closing" {
		t.Fatal("close", r)
	}
	if r := call("status", status); r.State != "closed" || r.Start != start.Operation || r.Agent != start.Agent {
		t.Fatal("start status", r)
	}
	before := checks.Load()
	if r := call("close", closeReq); r.State != "closed" || checks.Load() != before {
		t.Fatal("duplicate close", r)
	}
	if r := call("start", start); r.State != "closed" || checks.Load() != before {
		t.Fatal("duplicate start reopened", r)
	}
	if info, err := os.Stat(filepath.Join(s.Dir, agentSessionsFile)); err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("receipt permissions")
	}
}

func TestAgentSessionSharedCodexRefusesCloseAndKeepsAppend(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("unprivileged runtime only")
	}
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	ctx := t.Context()
	srv := agentSessionService{ctx: ctx, store: fx.s, runtime: businessRuntimeFixture(t, fx, []string{runtimeSessionCapability})}
	source := codexRuntimeSource{Installation: p.InstallationID, Home: t.TempDir(), Socket: "/fixture/socket",
		UID: os.Geteuid(), PeerPID: 22, PeerBirth: "birth"}
	now := time.Now().Unix()
	a := Activity{Agent: "codex", Session: appendThreadFixture, Run: appendTurnFixture, Instance: digest("incarnation"),
		Occurrence: digest("occurrence"), State: "turn_completed", Reminder: "turn_completed", CodexRoot: true,
		CodexRuntime: &source, appendCreated: &now}
	if _, _, _, err := applyActivity(ctx, fx.s, Locator{}, a); err != nil {
		t.Fatal(err)
	}
	runs, err := loadRuns(fx.s)
	if err != nil {
		t.Fatal(err)
	}
	key := digest(p.PairID + "\x00" + a.Occurrence)
	intent, err := encodeRunIntent(ctx, fx.s, key, runs.Intents[key], RunCapabilities{CapabilityGeneration: 1}, p)
	if err != nil || intent.AppendSource == "" {
		t.Fatal("missing append target", err)
	}
	d, err := enqueueRunReminder(ctx, fx.s, intent)
	if err != nil {
		t.Fatal(err)
	}
	q := agentSessionRequest{agentSessionID: agentSessionID{1, p.APIURL, p.InstallationID, p.PairID, newRuntimeUUID()},
		Agent: "codex", Event: d.EventID, Envelope: envelopeBodyDigest(*intent.Envelope), Session: d.VisibleSession}
	if got := srv.execute(ctx, fx.api, "close", q); got.State != "failed" || got.Error != "shared_codex" {
		t.Fatal(got.State, got.Error)
	}
	db, err := loadAppendStore(fx.s)
	if err != nil {
		t.Fatal(err)
	}
	f := replyFrame{bodyIdentity: bodyIdentity{2, p.APIURL, p.InstallationID, p.PairID, q.Event, q.Envelope, randomID()}, Mode: appendMode, Agent: "codex"}
	if _, saved := db.source(f); saved == nil || saved.Runtime != source || saved.Thread != a.Session || saved.Turn != a.Run {
		t.Fatal("refusal changed the original thread or append target")
	}
}

func TestAgentSessionRequest(t *testing.T) {
	id := agentSessionID{1, "https://fixture.invalid", randomID(), randomID(), newRuntimeUUID()}
	q := agentSessionRequest{agentSessionID: id, Agent: "codex", Directory: "~"}
	for _, path := range []string{"~/folder", "/", "/a/hi #()/", "~", "/~"} {
		q.Directory = path
		if !q.valid("start") {
			t.Errorf("rejected %q", path)
		}
	}
	for _, path := range []string{"", "somewhere", "~guest", "~/../escape", "/./here", "/a/..", "~/a\nz", "~/a\u2028", "~/a\u202e", "/" + strings.Repeat("a", 4096)} {
		q.Directory = path
		if q.valid("start") {
			t.Errorf("accepted invalid directory")
		}
	}
	q.Directory = "~"
	q.Agent = "sh"
	if q.valid("start") {
		t.Error("accepted arbitrary executable")
	}
	q = agentSessionRequest{agentSessionID: id, Agent: "pi", Event: randomID(), Envelope: digest("event"), Session: digest("source")}
	if !q.valid("close") || q.valid("status") || q.valid("start") {
		t.Fatal("operation confusion")
	}
	q.Event = ""
	if q.valid("close") {
		t.Error("incomplete source")
	}
	q.Start = newRuntimeUUID()
	if q.valid("close") {
		t.Error("managed fallback for incomplete source")
	}
	q.Envelope, q.Session = "", ""
	if !q.valid("close") {
		t.Error("unbound managed launch")
	}
	if _, err := agentSessionCommand(t.Context(), testStore(t), "close", bytes.NewReader(append(framed(q), 0))); err == nil {
		t.Error("trailing bytes")
	}
	raw, _ := json.Marshal(q)
	if _, err := agentSessionCommand(t.Context(), testStore(t), "close", bytes.NewReader(framed(json.RawMessage(append([]byte(`{"AGENT":"pi",`), raw[1:]...))))); err == nil {
		t.Error("aliased duplicate field")
	}
	for _, prefix := range []string{`{"event_id":null,`, `{"source_session":"",`} {
		body := json.RawMessage(append([]byte(prefix), raw[1:]...))
		if r, err := agentSessionCommand(t.Context(), testStore(t), "close", bytes.NewReader(framed(body))); err != nil || r.Error != "invalid_request" {
			t.Error("empty source authorized launch-only close")
		}
	}
}

func TestAgentSessionCodexProcessProof(t *testing.T) {
	ctx := t.Context()
	s := testStore(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	p := testPair(id, "https://fixture.invalid")
	if err = s.savePair(ctx, p); err != nil {
		t.Fatal(err)
	}
	l := fixtureLocator()
	l.InstallationID, l.OccupantID = id, "tmux-proc-v1:"+digest("fixture occupant")
	path := codexMetadataFixture(t, revertedThread, nil)
	fd, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	holder := exec.CommandContext(ctx, "/bin/sleep", "30")
	holder.ExtraFiles = []*os.File{fd}
	if err = holder.Start(); err != nil {
		t.Fatal(err)
	}
	defer holder.Wait()
	defer holder.Process.Kill()
	writeCodexMetadata(t, os.Getenv("CODEX_HOME"), revertRolloutID, nil)
	if codexRolloutOrigin(ctx, revertRolloutID, holder.Process.Pid) != codexOriginUnknown {
		t.Fatal("closed rollout accepted")
	}
	if codexRolloutOrigin(ctx, revertedThread, holder.Process.Pid) != codexOriginRoot {
		t.Fatal("missing owner proof")
	}
	a := Activity{Agent: "codex", Session: revertedThread, Instance: revertedThread, Run: newRuntimeUUID(),
		Occurrence: digest("event"), CodexRoot: true, State: "turn_completed", Reminder: "turn_completed"}
	key, run, _, err := applyActivity(ctx, s, l, a)
	if err != nil || run.CodexTerminal == nil {
		t.Fatal("missing terminal binding", err)
	}
	db, err := loadRuns(s)
	if err != nil {
		t.Fatal(err)
	}
	ik := digest(p.PairID + "\x00" + a.Occurrence)
	intent, err := encodeRunIntent(ctx, s, ik, db.Intents[ik], RunCapabilities{CapabilityGeneration: 1}, p)
	if err != nil {
		t.Fatal(err)
	}
	d, err := enqueueRunReminder(ctx, s, intent)
	if err != nil {
		t.Fatal(err)
	}
	q := agentSessionRequest{agentSessionID: agentSessionID{1, p.APIURL, id, p.PairID, newRuntimeUUID()},
		Agent: "codex", Event: d.EventID, Envelope: envelopeBodyDigest(*intent.Envelope), Session: d.VisibleSession}
	assertTarget := func(want bool) {
		t.Helper()
		if _, ok := closeTarget(s, p, q, nil); ok != want {
			t.Fatalf("eligible close = %v, want %v", ok, want)
		}
	}
	assertTarget(true)
	db, err = loadRuns(s)
	if err != nil {
		t.Fatal(err)
	}
	shared := run
	shared.CodexRuntime = &codexRuntimeSource{}
	db.Runs[key] = shared
	if err := saveRuns(s, db); err != nil {
		t.Fatal(err)
	}
	assertTarget(false)
	db.Runs[key] = run
	db.Runs["next"] = StoredRun{Locator: l, LogicalSession: digest("different"), SourceOrder: run.SourceOrder + 1}
	if err := saveRuns(s, db); err != nil {
		t.Fatal(err)
	}
	assertTarget(false)
	delete(db.Runs, "next")
	if err := saveRuns(s, db); err != nil {
		t.Fatal(err)
	}
	other := l
	other.PaneID = "%4"
	if err := retireCodexTerminal(ctx, s, other, newRuntimeUUID(), false); err != nil {
		t.Fatal(err)
	}
	assertTarget(true)
	if err := retireCodexTerminal(ctx, s, l, newRuntimeUUID(), false); err != nil {
		t.Fatal(err)
	}
	assertTarget(false)
}

// A synthetic foreground Pi adapter launched manually by a job-control shell.
// Its observation and both challenge responses run through child CLI processes.
func TestAgentSessionFixtureHost(t *testing.T) {
	cert := os.Getenv("MOBTERM_SESSION_TEST_CERT")
	if cert == "" {
		t.Skip("fixture child only")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	s, err := defaultStore()
	if err != nil {
		t.Fatal(err)
	}
	storage := filepath.Join(os.Getenv("HOME"), "fixture.session")
	if err := os.WriteFile(storage, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	cli, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	rec := nativeHookRecord{Agent: "pi", HostToken: randomID(), Revision: nativeAdapterRevision}
	if err := s.writeJSON(nativeRecordName("pi"), rec); err != nil {
		t.Fatal(err)
	}
	session := "fixture-session"
	base, err := logicalSession("pi", session)
	if err != nil {
		t.Fatal(err)
	}
	birth, err := processIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	key := nativeStorageKey("pi", storage)
	holder := nativeHost{Agent: "pi", PID: os.Getpid(), Birth: birth, Storage: key, Logical: sessionWithStorage(base, key), Credential: digest(rec.HostToken)}
	if err := s.writeJSON(nativeHostsFile, []nativeHost{holder}); err != nil {
		t.Fatal(err)
	}
	call := func(data []byte, args ...string) {
		t.Helper()
		c := exec.CommandContext(ctx, cli, args...)
		c.Env = append(os.Environ(), "MOBTERM_TEST_RELAY_CERT="+cert, "GODEBUG=x509usefallbackroots=1")
		c.Stdin = bytes.NewReader(data)
		if err := c.Run(); err != nil {
			t.Fatal("fixture callback failed", err)
		}
	}
	emit := exec.CommandContext(ctx, cli, "-test.run", "^TestNavigationEventSource$")
	emit.Env = append(os.Environ(), "MOBTERM_NAV_FIXTURE_CHILD=1", "MOBTERM_NAV_FIXTURE_SESSION="+session, "MOBTERM_NAV_FIXTURE_FILE="+storage)
	if err := emit.Run(); err != nil {
		t.Fatal(err)
	}
	last := ""
	for sleepRuntime(ctx, 20*time.Millisecond) {
		var ch navigationChallenge
		if navigationRead(s, navigationRequestFile, &ch) != nil || ch.PID != os.Getpid() || ch.Nonce == last {
			continue
		}
		last = ch.Nonce
		data := framed(map[string]any{"agent": "pi", "v": 1, "session_id": session, "nonce": ch.Nonce, "storage": storage})
		call(data, "reply", "navigation-observe", "--stdin-frame")
		call(data, "reply", "navigation-confirm", "--stdin-frame")
	}
}

func TestAgentSessionManualForeground(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux required")
	}
	root, err := os.MkdirTemp("/tmp", "mt-session-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	home, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", home)
	var p Pair
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.URL.Path == "/v1/pairs/"+p.PairID:
			printJSON(w, map[string]string{"status": "active", "installation_id": p.InstallationID, "pair_id": p.PairID})
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	cert := filepath.Join(home, "ca.pem")
	if err := os.WriteFile(cert, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	s, q, _ := runtimeFixture(t, server.URL)
	p = testPair(q.InstallationID, server.URL)
	if err := s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	cli, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(home, "manual.sock")
	args := []string{"-u", "-S", socket, "-f", "/dev/null", "new-session", "-d", "-s", "manual", "--", "/bin/sh", "-c",
		`set -m; "$1" -test.run '^TestAgentSessionFixtureHost$'; exec /bin/sleep 60`, "fixture", cli}
	c := exec.Command("tmux", args...)
	c.Env = append(runtimeEnvironment(s), "MOBTERM_SESSION_TEST_CERT="+cert, "GORACE=atexit_sleep_ms=0")
	if err := c.Run(); err != nil {
		t.Fatal(err)
	}
	defer exec.Command("tmux", "-S", socket, "kill-server").Run()
	key := digest(p.PairID + "\x00fixture_event")
	var db RunStore
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		db, err = loadRuns(s)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := db.Intents[key]; ok {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if db.Intents[key].Navigation == nil {
		t.Fatal("manual adapter fixture didn't record a target")
	}
	intent, err := encodeRunIntent(t.Context(), s, key, db.Intents[key], RunCapabilities{CapabilityGeneration: 1}, p)
	if err != nil {
		t.Fatal(err)
	}
	d, err := enqueueRunReminder(t.Context(), s, intent)
	if err != nil {
		t.Fatal(err)
	}
	e := *intent.Envelope
	session := d.VisibleSession
	var run StoredRun
	for _, r := range db.Runs {
		run = r
	}
	if run.Agent != "pi" || run.Locator.Namespace != socket {
		t.Fatal("incorrect helper target")
	}
	hosts, err := loadNativeHosts(s)
	if err != nil || len(hosts) != 1 || !navigationForeground(t.Context(), hosts[0].PID) {
		t.Fatal("missing foreground fixture", err)
	}
	rt, err := readRuntimeRecord(s, digest(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	srv := agentSessionService{store: s, runtime: rt}
	req := agentSessionRequest{agentSessionID: agentSessionID{1, server.URL, p.InstallationID, p.PairID, newRuntimeUUID()}, Agent: "pi", Event: e.EventID, Envelope: envelopeBodyDigest(e), Session: session}
	original := hosts[0]
	hosts[0].Logical = digest("different")
	if err := s.writeJSON(nativeHostsFile, hosts); err != nil {
		t.Fatal(err)
	}
	if r := srv.execute(t.Context(), API{server.Client()}, "close", req); r.Error != "target_unverified" || !sameQuickProcess(original.PID, original.Birth) {
		t.Fatal("closed a changed session", r)
	}
	if err := s.writeJSON(nativeHostsFile, []nativeHost{original}); err != nil {
		t.Fatal(err)
	}
	req.Operation = newRuntimeUUID()
	if r := srv.execute(t.Context(), API{server.Client()}, "close", req); r.State != "closed" || !goneQuickProcess(original.PID, original.Birth) {
		t.Fatal("failed to close exact foreground fixture", r)
	}
	if err := approvalTarget(t.Context(), s, run.Locator); err != nil {
		t.Fatal("closing the agent destroyed the user's shell", err)
	}
}
