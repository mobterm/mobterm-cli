package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func watchRequest(t *testing.T, r runtimeRecord, p Pair, capability, operation string, frame any) runtimeBusinessEnvelope {
	t.Helper()
	key, _ := decode64(p.EncryptionKey, 32)
	now := time.Now().Unix()
	e := runtimeBusinessEnvelope{Type: "business_request", V: 1, RuntimeID: r.ID, InstallationID: r.Installation, PairID: p.PairID,
		RequestID: newRuntimeUUID(), CredentialGeneration: r.CredentialGeneration, GrantGeneration: r.Grants[p.PairID].Generation, RunEpoch: r.Epoch,
		StopGeneration: r.Generation, Capability: capability, Operation: operation, IssuedAt: now, Deadline: now + 30}
	raw, _ := json.Marshal(map[string]any{"capability": capability, "operation": operation, "frame": frame})
	e, err := sealRuntimeBusiness(key, r.APIURL, e, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestRuntimeWatchNegotiatedTmuxWebSocket(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		if os.Getenv("MOBTERM_REQUIRE_TMUX") == "1" {
			t.Fatal(err)
		}
		t.Skip("tmux unavailable")
	}
	fx := newReplyFixture(t)
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeWorkspaceCapability})
	// The default macOS temp path plus the test name can exceed sun_path.
	root, err := os.MkdirTemp("/tmp", "mt-watch-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	socket := filepath.Join(root, "rt.sock")
	run := func(args ...string) {
		t.Helper()
		if out, err := exec.Command(tmux, append([]string{"-S", socket, "-f", "/dev/null"}, args...)...).CombinedOutput(); err != nil {
			t.Fatal("tmux", err, string(out))
		}
	}
	defer exec.Command(tmux, "-S", socket, "kill-server").Run()
	f := runtimeWorkspaceFrame{V: 1, Tool: "tmux", Socket: socket, Operation: "tmux.discovery"}
	if err := fx.s.writeJSON("workspace-tools.json", workspaceTools{Tmux: tmux, TmuxSockets: []string{socket}}); err != nil {
		t.Fatal(err)
	}
	empty := watchDirectory(t.Context(), fx.s, f)
	run("new-session", "-d", "-s", "original")
	created := watchDirectory(t.Context(), fx.s, f)
	if empty == "" || created == empty || created == "unavailable" {
		t.Fatal("missed session creation")
	}
	request := watchRequest(t, r, p, runtimeWorkspaceCapability, "read", f)
	next := watchConnector(t, fx, r, request, false)
	var receipt runtimeBusinessEnvelope
	if err = json.Unmarshal(next(), &receipt); err != nil {
		t.Fatal(err)
	}
	reply, _ := businessResultFixture(t, p, &receipt)
	var directory struct{ Data []byte }
	if !reply.OK || json.Unmarshal(reply.Result, &directory) != nil || len(directory.Data) == 0 {
		t.Fatal("missing directory", reply.Error)
	}
	run("rename-session", "-t", "original", "renamed")
	var event runtimeChange
	if decodeQuickResultObject(next(), &event) != nil || event != (runtimeChange{1, "changed", "workspace", p.PairID, 1}) {
		t.Fatal("wrong or overbroad change notification")
	}
	run("kill-session", "-t", "renamed")
	if got := watchDirectory(t.Context(), fx.s, f); got != empty {
		t.Fatal("session deletion not reflected")
	}
}

func watchConnector(t *testing.T, fx replyFixture, r runtimeRecord, request runtimeBusinessEnvelope, host bool) func() []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 16*time.Second)
	messages := make(chan []byte, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer "+r.Connector || req.Header.Get("X-Mobterm-Events") != "2" || req.Header.Get("X-Mobterm-Runtime-Watch") != "1" {
			t.Error("missing connector authority or negotiation")
			return
		}
		w.Header().Set("X-Mobterm-Events", "2")
		if host {
			w.Header().Set("X-Mobterm-Runtime-Watch", "1")
		}
		c, err := websocket.Accept(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		raw, _ := json.Marshal(request)
		if err = c.Write(ctx, websocket.MessageText, raw); err != nil {
			t.Error(err)
			return
		}
		for range 2 {
			kind, raw, err := c.Read(ctx)
			if err != nil || kind != websocket.MessageText {
				if ctx.Err() == nil {
					t.Error("unexpected connector message", err)
				}
				return
			}
			messages <- raw
		}
		<-ctx.Done()
	}))
	endpoint, _ := url.Parse(server.URL)
	transport := server.Client().Transport
	client := &http.Client{Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
		copy := req.Clone(req.Context())
		copy.URL.Host = endpoint.Host
		return transport.RoundTrip(copy)
	})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtimePresenceConnectionWithAPI(ctx, fx.s, digest(r.APIURL), r, client, map[string]int64{}, &runtimeRelayHealth{}, fx.api)
	}()
	t.Cleanup(func() { cancel(); <-done; server.Close() })
	return func() []byte {
		t.Helper()
		select {
		case raw := <-messages:
			return raw
		case <-ctx.Done():
			t.Fatal("missing connector reply")
			return nil
		}
	}
}

func TestRuntimeWatchNegotiatedHostWebSocket(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, []string{runtimeInventoryCapability})
	p := fx.pairs[0]
	request := watchRequest(t, r, p, runtimeInventoryCapability, "inspect", map[string]int{"v": 1})
	next := watchConnector(t, fx, r, request, true)
	var receipt runtimeBusinessEnvelope
	if err := json.Unmarshal(next(), &receipt); err != nil {
		t.Fatal(err)
	}
	reply, _ := businessResultFixture(t, p, &receipt)
	var inventory runtimeInventory
	if !reply.OK || json.Unmarshal(reply.Result, &inventory) != nil || inventory.PolicySource != "" || inventory.HostOS != hostOS() {
		t.Fatal("missing inventory", reply.Error)
	}
	r.PolicySource = "explicit"
	if err := saveRuntimeRecord(fx.s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	var event runtimeChange
	if decodeQuickResultObject(next(), &event) != nil || event != (runtimeChange{1, "changed", "runtime", p.PairID, 1}) {
		t.Fatal("wrong or overbroad runtime change notification")
	}
}

func TestRuntimeWatchHostNegotiation(t *testing.T) {
	for _, events := range [][]string{nil, {"1"}, {"2", "2"}, {"2, 1"}, {"2"}} {
		for _, host := range [][]string{nil, {"2"}, {"1", "1"}, {"1, 1"}, {"1"}} {
			r := &http.Response{StatusCode: 101, Header: http.Header{"X-Mobterm-Events": events, "X-Mobterm-Runtime-Watch": host}}
			want := len(events) == 1 && events[0] == "2" && len(host) == 1 && host[0] == "1"
			if runtimeHostWatchAccepted(r) != want {
				t.Fatal("bad runtime negotiation", events, host)
			}
			r.StatusCode = 200
			if runtimeHostWatchAccepted(r) {
				t.Fatal("accepted runtime watch without upgrade")
			}
		}
	}
}

func TestRuntimeWatchOptInAndStructuralDigest(t *testing.T) {
	for _, values := range [][]string{nil, {"1"}, {"2", "2"}, {"2, 1"}, {"2"}} {
		r := &http.Response{StatusCode: 101, Header: http.Header{"X-Mobterm-Events": values}}
		if runtimeEventsAccepted(r) != (len(values) == 1 && values[0] == "2") {
			t.Fatal("bad events negotiation", values)
		}
		r.StatusCode = 200
		if runtimeEventsAccepted(r) {
			t.Fatal("accepted events without upgrade")
		}
	}
	panes := []discoveryPane{{SessionID: "$0", SessionName: "alpha", PaneID: "%0"}, {SessionID: "$1", SessionName: "beta", PaneID: "%1"}}
	tree := map[string]any{"panes": panes}
	initial := runtimeDirectoryDigest(tree)
	panes[0].HistorySize, panes[0].WindowActive, panes[0].PaneActive = 100, true, true
	panes[0], panes[1] = panes[1], panes[0]
	if runtimeDirectoryDigest(tree) != initial {
		t.Fatal("activity or reordering triggered a change")
	}
	panes[1].SessionName = "renamed"
	if runtimeDirectoryDigest(tree) == initial {
		t.Fatal("missed tmux rename")
	}
	snapshot, err := directorySnapshot(json.RawMessage(`{"version":"1","protocol":1,"workspaces":[{"workspace_id":"1","label":"a"}],"tabs":[],"panes":[{"pane_id":"p","revision":1}],"agents":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	tree = map[string]any{"snapshot": snapshot}
	initial = runtimeDirectoryDigest(tree)
	pane := snapshot["panes"].([]map[string]json.RawMessage)[0]
	pane["title"], pane["revision"], pane["agent_status"] = json.RawMessage(`"dynamic"`), json.RawMessage("2"), json.RawMessage(`"busy"`)
	if runtimeDirectoryDigest(tree) != initial {
		t.Fatal("Herdr activity triggered a change")
	}
	snapshot["workspaces"].([]map[string]json.RawMessage)[0]["label"] = json.RawMessage(`"renamed"`)
	if runtimeDirectoryDigest(tree) == initial {
		t.Fatal("missed Herdr workspace rename")
	}
}

func readWithWatches(t *testing.T, fx replyFixture, r runtimeRecord, in chan runtimeWatch, e runtimeBusinessEnvelope) runtimeBusinessReply {
	t.Helper()
	return readWithWatchSink(t, fx, r, runtimeWatchSink{in: in, host: true}, e)
}

func readWithWatchSink(t *testing.T, fx replyFixture, r runtimeRecord, sink runtimeWatchSink, e runtimeBusinessEnvelope) runtimeBusinessReply {
	t.Helper()
	ctx := context.WithValue(t.Context(), runtimeWatchContextKey{}, sink)
	raw, _ := json.Marshal(e)
	out, err := handleRuntimeBusiness(ctx, fx.s, digest(r.APIURL), r, fx.api, raw)
	if err != nil {
		t.Fatal(err)
	}
	result, _ := businessResultFixture(t, fx.pairs[0], out)
	return result
}

func pollNow(t *testing.T, s Store, r runtimeRecord, ws runtimeWatches) map[runtimeChange]runtimeWatch {
	t.Helper()
	for id, w := range ws {
		w.next = time.Time{}
		ws[id] = w
	}
	return ws.poll(t.Context(), s, digest(r.APIURL), r)
}

func TestRuntimeWatchHostScopeAndRevocation(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, []string{runtimeInventoryCapability, runtimeLifecycleCapability, runtimeStatusCapability})
	p := fx.pairs[0]
	in := make(chan runtimeWatch, 4)
	frame := map[string]int{"v": 1}
	inventory := func() runtimeBusinessEnvelope {
		return watchRequest(t, r, p, runtimeInventoryCapability, "inspect", frame)
	}
	if !readWithWatchSink(t, fx, r, runtimeWatchSink{in: in}, inventory()).OK || len(in) != 0 {
		t.Fatal("legacy connection changed behavior")
	}
	status := watchRequest(t, r, p, runtimeStatusCapability, "status", frame)
	if !readWithWatches(t, fx, r, in, status).OK || len(in) != 0 {
		t.Fatal("version-only read started a watch")
	}
	unverified := watchRequest(t, r, p, runtimeLifecycleCapability, "inspect", lifecycleFrame{V: 1, Action: "status"})
	if readWithWatches(t, fx, r, in, unverified).OK || len(in) != 0 {
		t.Fatal("failed lifecycle inspection started a watch")
	}
	query := inventory()
	if !readWithWatches(t, fx, r, in, query).OK || len(in) != 1 {
		t.Fatal("missing inventory watch")
	}
	ws := runtimeWatches{}
	ws.add(<-in)
	if !readWithWatches(t, fx, r, in, query).OK || len(in) != 0 {
		t.Fatal("cached read renewed a watch")
	}
	expect := func(changed bool) {
		t.Helper()
		if err := saveRuntimeRecord(fx.s, digest(r.APIURL), r); err != nil {
			t.Fatal(err)
		}
		events := pollNow(t, fx.s, r, ws)
		_, seen := events[runtimeChange{1, "changed", "runtime", p.PairID, 1}]
		if seen != changed || len(events) > 1 || !changed && len(events) > 0 {
			t.Fatal("unexpected runtime hints", len(events))
		}
	}
	r.SupervisionRevision, r.Recovery.Count = newRuntimeUUID(), 1
	expect(false) // Neither field is part of inventory.

	// Model a successful lifecycle read without installing the test binary.
	g := &runtimeBusinessGate{Pair: p, Capability: runtimeLifecycleCapability, Envelope: unverified}
	ctx := context.WithValue(t.Context(), runtimeBusinessContextKey{}, g)
	ctx = context.WithValue(ctx, runtimeWatchContextKey{}, runtimeWatchSink{in: in, host: true})
	seedRuntimeHostWatch(ctx, r)
	q := runtimeBusinessRequest{Capability: g.Capability, Operation: "inspect", lifecycle: &lifecycleFrame{V: 1, Action: "uninstall"}}
	registerRuntimeWatch(ctx, q, nil)
	if len(in) != 0 {
		t.Fatal("uninstall preview registered a watch")
	}
	q.lifecycle.Action = "status"
	registerRuntimeWatch(ctx, q, nil)
	if len(in) != 1 {
		t.Fatal("missing lifecycle watch")
	}
	ws.add(<-in)
	if len(ws) != 2 {
		t.Fatal("one capability overwrote the other")
	}
	r.Recovery.LastRecoveryAt, r.Recovery.StartedAt = 100, 200
	r.SupervisionRevision = newRuntimeUUID()
	expect(false)
	r.Recovery.Count++
	expect(true)
	r.SupervisionRevision = ""
	expect(true)
	r.PolicySource = "disabled"
	expect(true)
	expect(false)
	grant := r.Grants[p.PairID]
	grant.Capabilities = []string{runtimeStatusCapability}
	r.Grants[p.PairID] = grant
	r.PolicySource = "install"
	expect(false)
	if len(ws) != 0 {
		t.Fatal("retained watches after revocation")
	}
}

func TestRuntimeWatchHostInstallGeneration(t *testing.T) {
	_, bin := testUninstallInstall(t)
	r := runtimeRecord{Executable: bin}
	initial := runtimeHostDigest(r, runtimeInventoryCapability)
	now := time.Now().Add(-time.Hour)
	if err := os.Chtimes(bin, now, now); err != nil {
		t.Fatal(err)
	}
	if runtimeHostDigest(r, runtimeInventoryCapability) != initial {
		t.Fatal("timestamp-only update triggered a hint")
	}
	p, err := readInstallProvenance(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicWrite(filepath.Join(installMetadataDir(bin), "image"), []byte(p.Hash+" .mobterm-cli-install.fixture2 "+imageFileID(bin)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if runtimeHostDigest(r, runtimeInventoryCapability) == initial {
		t.Fatal("missed installation generation")
	}
}

func TestRuntimeWatchAgentAndAccess(t *testing.T) {
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeAccessCapability, runtimeDoctorCapability})
	for _, name := range []string{"HOME", "CODEX_HOME", "CLAUDE_CONFIG_DIR", "OPENCODE_CONFIG_DIR", "PI_CODING_AGENT_DIR", "PATH"} {
		t.Setenv(name, t.TempDir())
	}
	in := make(chan runtimeWatch, 4)
	ws := runtimeWatches{}
	agentQuery := watchRequest(t, r, p, runtimeDoctorCapability, "inspect", runtimeDoctorFrame{V: 1, Scope: "agents"})
	key, _ := decode64(p.EncryptionKey, 32)
	access := testAccessFrame(p, "", 0, 0, false, false)
	access.Proof, _ = access.proof(key, "configuration")
	accessQuery := watchRequest(t, r, p, runtimeAccessCapability, "inspect", access)
	for _, q := range []runtimeBusinessEnvelope{agentQuery, accessQuery} {
		if result := readWithWatches(t, fx, r, in, q); !result.OK || len(in) != 1 {
			t.Fatal("no managed watch", result.Error)
		}
		ws.add(<-in)
		// A replay of the cached receipt is not fresh authority.
		if result := readWithWatches(t, fx, r, in, q); !result.OK || len(in) != 0 {
			t.Fatal("a replay renewed interest", result.Error)
		}
	}
	expect := func(topics ...string) {
		t.Helper()
		got := pollNow(t, fx.s, r, ws)
		if len(got) != len(topics) {
			t.Fatal("wrong number of changes", len(got), topics)
		}
		for _, topic := range topics {
			if _, ok := got[runtimeChange{1, "changed", topic, p.PairID, 1}]; !ok {
				t.Fatal("missing topic", topic)
			}
		}
	}
	expect()
	binary := filepath.Join(os.Getenv("PATH"), "codex")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\n: > \"$CODEX_HOME/must-not-run\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	expect("agents")
	expect()
	if _, err := os.Lstat(filepath.Join(os.Getenv("CODEX_HOME"), "must-not-run")); !os.IsNotExist(err) {
		t.Fatal("change detection executed the Agent")
	}
	if err := os.Rename(binary, binary+".disabled"); err != nil {
		t.Fatal(err)
	}
	peer := fx.pairs[1]
	rows := accessRows{peer.PairID: {Binding: accessBinding(peer), Revision: 1, Operation: randomID()}}
	if err := fx.s.writeJSON(accessFile, rows); err != nil {
		t.Fatal(err)
	}
	expect("agents") // A different Pair's policy must not wake this Pair.
	if err := os.WriteFile(filepath.Join(os.Getenv("CODEX_HOME"), "config.toml"), []byte("# updated"), 0600); err != nil {
		t.Fatal(err)
	}
	rows[p.PairID] = localAccess{Binding: accessBinding(p), Revision: 1, Operation: randomID()}
	if err := fx.s.writeJSON(accessFile, rows); err != nil {
		t.Fatal(err)
	}
	expect("agents", "access")
	expect()
	for id, w := range ws {
		if w.topic == "access" {
			w.expires = time.Now().Add(-time.Second)
			ws[id] = w
		}
	}
	g := r.Grants[p.PairID]
	g.Generation++
	r.Grants[p.PairID] = g
	if err := saveRuntimeRecord(fx.s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	expect()
	if len(ws) != 0 {
		t.Fatal("expired or revoked subscription retained")
	}
}

func TestRuntimeWatchRunningJob(t *testing.T) {
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeJobCapability})
	t.Setenv("MOBTERM_CONFIG_DIR", fx.s.Dir)
	t.Chdir(t.TempDir())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	q := quickTestStart(p, 5, "while [ ! -f emit ]; do sleep 0.05; done; printf output-live; while [ ! -f finish ]; do sleep 0.05; done")
	q.SubmitProtocol, q.PairID, q.EventID = 2, "", ""
	q.RequestDigest = q.digest()
	if ack, err := handoffQuickJob(t.Context(), exe, q); err != nil || ack.State != "accepted" {
		t.Fatal("failed to start", err)
	}
	in := make(chan runtimeWatch, 1)
	ws := runtimeWatches{}
	status := func() runtimeBusinessReply {
		return readWithWatches(t, fx, r, in, watchRequest(t, r, p, runtimeJobCapability, "status", runtimeJobLookup{q.quickResultIdentity, q.ResultKey}))
	}
	result := status()
	if !result.OK || len(in) != 1 {
		t.Fatal("no job watch", result.Error)
	}
	first := <-in
	ws.add(first)
	if err := os.WriteFile("emit", nil, 0600); err != nil {
		t.Fatal(err)
	}
	event := runtimeChange{1, "changed", "jobs", p.PairID, 1}
	for until := time.Now().Add(3 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(until) {
			t.Fatal("job output did not wake the subscriber")
		}
		if _, changed := pollNow(t, fx.s, r, ws)[event]; !changed {
			continue
		}
		result := status()
		// A hint and the subsequent status sample use separate socket reads.
		// A running receipt may omit live even after a successful poll.
		var reply struct {
			Live *quickResultReceipt `json:"live"`
		}
		if !result.OK || json.Unmarshal(result.Result, &reply) != nil || len(in) != 1 {
			t.Fatal("missing encrypted status", result.Error)
		}
		renewed := <-in
		if !renewed.expires.After(first.expires) {
			t.Fatal("status did not renew job watch")
		}
		ws.add(renewed)
		if reply.Live != nil && string(openQuickProgress(t, q, *reply.Live).Output) == "output-live" {
			break
		}
	}
	if changes := pollNow(t, fx.s, r, ws); len(changes) != 0 {
		t.Fatal("unchanged tail generated duplicate hint")
	}
	if err := os.WriteFile("finish", nil, 0600); err != nil {
		t.Fatal(err)
	}
	waitQuickJob(t, fx.s, q)
	if _, ok := pollNow(t, fx.s, r, ws)[event]; !ok || len(ws) != 0 {
		t.Fatal("missing final change or retained terminal watch")
	}
	if !status().OK || len(in) != 0 {
		t.Fatal("terminal status renewed a watch")
	}
}

func TestRuntimeWatchFullTailQueryBudget(t *testing.T) {
	// Simulate a full ten-minute window of five-second pulls, including
	// worst-case identity lengths and a full tail on every request.
	key := make([]byte, 32)
	const origin = "https://example.invalid"
	pair := strings.Repeat("p", 128)
	id := quickResultIdentity{1, strings.Repeat("i", 128), newRuntimeUUID(), newRuntimeUUID(), digest("request")}
	now := time.Now().Unix()
	status := quickJobReply{quickResultIdentity: id, State: "running", StartedAt: now}
	e := runtimeBusinessEnvelope{Type: "business_request", V: 1, RuntimeID: newRuntimeUUID(), InstallationID: id.InstallationID, PairID: pair, CredentialGeneration: 1, GrantGeneration: 1, RunEpoch: newRuntimeUUID(), Capability: runtimeJobCapability, Operation: "status"}
	j := runtimeBusinessJournal{V: 1, Attempts: map[string]runtimeBusinessAttempt{}}
	for i := range 120 {
		e.IssuedAt = now + int64(i)*5
		e.Deadline = e.IssuedAt + 30
		e.RequestID = newRuntimeUUID()
		plain := quickProgressPlain{"running", now, e.IssuedAt, true, make([]byte, 4096), make([]byte, 512), 1<<45 + int64(i)}
		live, err := sealQuickPayload(key, id, e.IssuedAt, id.progressAAD(), plain)
		if err != nil {
			t.Fatal(err)
		}
		receipt, err := runtimeBusinessReceipt(key, origin, e, map[string]any{"v": 1, "server_time": e.IssuedAt, "receipt": status, "live": live}, nil)
		if err != nil {
			t.Fatal(err)
		}
		j.Attempts[digest(e.RequestID)] = runtimeBusinessAttempt{PairID: pair, Digest: digest("request"), Recorded: e.IssuedAt, Receipt: &receipt}
	}
	raw, _ := json.Marshal(j)
	t.Logf("120 full live status replies occupy %d encrypted journal bytes", len(raw))
	if !j.hasRoom(pair, runtimeJournalFor(runtimeJobCapability, "status")) || !j.hasRoom(pair, runtimeQueryJournal) || len(raw) > 7<<18 {
		t.Fatal("five-second live reads exhausted other management operations")
	}
}

func TestRuntimeWatchCapacity(t *testing.T) {
	ws := runtimeWatches{}
	for _, pair := range []string{"a", "b", "c"} {
		for range runtimeWatchLimit {
			ws.add(runtimeWatch{runtimeWatchID: runtimeWatchID{pair: pair, topic: "jobs", job: quickResultIdentity{JobID: newRuntimeUUID()}}})
		}
	}
	count := map[string]int{}
	for _, w := range ws {
		count[w.pair]++
	}
	if count["a"] != runtimeWatchLimit/2 || count["b"] != runtimeWatchLimit/2 || len(ws) != runtimeWatchLimit {
		t.Fatal("unbounded or unfair observations", count)
	}
}
