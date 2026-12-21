package cli

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A registered, live TUI can confirm a close even when no reply waiter was
// created. Never follow a restarted adapter or a subsequent input cursor.
func TestAgentSessionNativeShellTarget(t *testing.T) {
	for _, agent := range []string{"claude", "opencode", "pi"} {
		t.Run(agent, func(t *testing.T) {
			ctx, s := t.Context(), testStore(t)
			id, err := s.installation()
			if err != nil {
				t.Fatal(err)
			}
			p := testPair(id, "https://example.invalid")
			if err := s.savePair(ctx, p); err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "session")
			if err := os.WriteFile(file, nil, 0600); err != nil {
				t.Fatal(err)
			}
			l := Locator{InstallationID: id}
			a := Activity{Agent: agent, Session: newRuntimeUUID(), Instance: randomID(), Run: randomID(), Occurrence: digest(randomID()),
				NativeStorage: file, State: "turn_completed", Reminder: "turn_completed"}
			_, run, _, err := applyActivity(ctx, s, l, a)
			if err != nil || run.ShellOwner == nil {
				t.Fatal("no shell owner recorded", err)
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
			if err != nil || d.Navigation != nil || d.Reply == nil {
				t.Fatal("unexpected terminal navigation or missing source", err)
			}
			rec := nativeHookRecord{Agent: agent, HostToken: randomID(), Revision: nativeAdapterRevision}
			if err := s.writeJSON(nativeRecordName(agent), rec); err != nil {
				t.Fatal(err)
			}
			h := nativeHost{Agent: agent, PID: run.ShellOwner.PID, Birth: run.ShellOwner.Birth, Storage: nativeStorageKey(agent, file),
				Logical: run.LogicalSession, Credential: digest(rec.HostToken)}
			q := agentSessionRequest{agentSessionID: agentSessionID{1, p.APIURL, id, p.PairID, newRuntimeUUID()},
				Agent: agent, Event: d.EventID, Envelope: envelopeBodyDigest(*intent.Envelope), Session: d.VisibleSession}
			check := func(want bool, host nativeHost) {
				t.Helper()
				if err := s.writeJSON(nativeHostsFile, []nativeHost{host}); err != nil {
					t.Fatal(err)
				}
				if target, ok := closeTarget(s, p, q, nil); ok != want || ok && target.owner != *run.ShellOwner {
					t.Fatalf("close candidate = %v, want %v", ok, want)
				}
			}
			check(true, h)
			restarted := h
			restarted.PID = os.Getpid()
			restarted.Birth, _ = processIdentity(restarted.PID)
			check(false, restarted)
			a.Run, a.Occurrence, a.State, a.Reminder = randomID(), digest(randomID()), "starting", ""
			if err := a.identifySession(); err != nil {
				t.Fatal(err)
			}
			if err := observeNativeSession(ctx, s, API{}, l, a, activityInput{}); err != nil {
				t.Fatal(err)
			}
			check(false, h)
		})
	}
}

// Synthetic foreground process with a real controlling terminal and an open
// rollout. The private tmux server supplies only the PTY. The hook has no
// multiplexer environment and must never receive a navigation destination.
func TestAgentSessionCodexShellFixture(t *testing.T) {
	file := os.Getenv("MOBTERM_TEST_SHELL_ROLLOUT")
	if file == "" {
		t.Skip("fixture child only")
	}
	if os.Getenv("MOBTERM_TEST_SHELL_NOTIFY") == "1" {
		fixtureClassicHostVersion(t)
		payload, _ := json.Marshal(map[string]string{"type": "agent-turn-complete", "thread-id": revertedThread,
			"turn-id": revertRolloutID, "cwd": os.Getenv("HOME"), "last-assistant-message": "synthetic answer"})
		os.Args = []string{"mobterm-cli", "notify", "--source", "codex", string(payload)}
		if runReboundFixtureCLI(filepath.Join(os.Getenv("HOME"), "ca.pem")) != 0 {
			t.Fatal("notify failed")
		}
		return
	}
	fd, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer fd.Close()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	callback := exec.CommandContext(ctx, exe, "-test.run=^TestAgentSessionCodexShellFixture$")
	callback.Env = append(os.Environ(), "MOBTERM_TEST_SHELL_NOTIFY=1", "GODEBUG=x509usefallbackroots=1")
	callback.Stdout, callback.Stderr = os.Stdout, os.Stderr
	if err := callback.Run(); err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
}

func TestAgentSessionCodexShell(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux required to allocate the test PTY")
	}
	root, err := os.MkdirTemp("/tmp", "mt-shell-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	home, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", home)
	rollout := writeCodexMetadata(t, home, revertedThread, map[string]any{"source": "cli", "thread_source": "user", "cwd": home})
	var p Pair
	events := make(chan Envelope, 2)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.URL.Path == "/v1/pairs/"+p.PairID:
			printJSON(w, map[string]string{"status": "active", "installation_id": p.InstallationID, "pair_id": p.PairID})
		case strings.HasSuffix(req.URL.Path, "/capabilities"):
			printJSON(w, activityCaps(p))
		case strings.HasSuffix(req.URL.Path, "/events"):
			var envelope Envelope
			if json.NewDecoder(req.Body).Decode(&envelope) != nil {
				t.Error("invalid envelope")
			}
			events <- envelope
			printJSON(w, map[string]any{"v": 2, "event_id": envelope.EventID, "state": "accepted", "outbox_handoff": true})
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	if err := os.WriteFile(filepath.Join(home, "ca.pem"), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	s, q, _ := runtimeFixture(t, server.URL)
	p = testPair(q.InstallationID, server.URL)
	ctx := t.Context()
	if err := s.savePair(ctx, p); err != nil {
		t.Fatal(err)
	}
	test, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(home, "codex")
	if err := exec.Command("cp", test, exe).Run(); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(home, "fixture.sock")
	cmd := exec.Command("tmux", "-u", "-S", socket, "-f", "/dev/null", "new-session", "-d", "-s", "fixture", "--",
		"/bin/sh", "-c", `set -m; unset TMUX TMUX_PANE; "$1" -test.run='^TestAgentSessionCodexShellFixture$'; exec /bin/sleep 30`, "fixture", exe)
	cmd.Env = append(runtimeEnvironment(s), "MOBTERM_TEST_SHELL_ROLLOUT="+rollout, "GORACE=atexit_sleep_ms=0")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	defer exec.Command("tmux", "-S", socket, "kill-server").Run()
	var event Envelope
	select {
	case event = <-events:
	case <-time.After(10 * time.Second):
		t.Fatal("missing shell completion")
	}
	payload := summaryPlaintext(t, p, event)
	if event.V != 2 || event.Kind != "turn_completed" || payload["agent"] != "codex" || payload["locator"] != nil ||
		payload["installation_id"] != p.InstallationID || payload["source"] == nil || payload["approval"] != nil || payload["interaction"] != nil {
		t.Fatal("unexpected unbound completion payload")
	}
	req := agentSessionRequest{agentSessionID: agentSessionID{1, p.APIURL, p.InstallationID, p.PairID, newRuntimeUUID()},
		Agent: "codex", Event: event.EventID, Envelope: envelopeBodyDigest(event), Session: payload["source"].(map[string]any)["session"].(string)}
	target, ok := closeTarget(s, p, req, nil)
	if !ok || !installationOnly(target.locator) || target.codexThread != revertedThread || !target.verify(ctx, s, p, req) {
		t.Fatal("unverified foreground Codex")
	}
	db, err := loadAppendStore(s)
	if err != nil {
		t.Fatal(err)
	}
	frame := replyFrame{bodyIdentity: bodyIdentity{2, p.APIURL, p.InstallationID, p.PairID, req.Event, req.Envelope, randomID()}, Mode: appendMode, Agent: "codex"}
	_, source := db.source(frame)
	if source == nil || !source.Runtime.Embedded || source.Runtime.Socket != "" || source.Runtime.PeerPID != target.process.PID ||
		source.Runtime.PeerBirth != target.process.Birth || source.Thread != revertedThread || source.Turn != revertRolloutID ||
		source.expiresAt() != event.ExpiresAt {
		t.Fatal("append did not retain the verified shell owner and completion")
	}
	// A changed PID or home cannot open a writer. The test TUI deliberately
	// has no queue file, so even its own image must never be started.
	for _, change := range []func(*codexRuntimeSource){
		func(r *codexRuntimeSource) { r.PeerPID = os.Getpid() },
		func(r *codexRuntimeSource) { r.Home = t.TempDir() },
		func(r *codexRuntimeSource) { r.Socket = socket },
		func(*codexRuntimeSource) {},
	} {
		candidate := *source
		change(&candidate.Runtime)
		if c, err := dialEmbeddedAppend(ctx, s, p, frame, &candidate); err != errEmbeddedSource || c != nil {
			t.Fatal("unverified owner accepted by embedded append")
		}
	}
	rt, err := readRuntimeRecord(s, digest(server.URL))
	if err != nil {
		t.Fatal(err)
	}
	srv := agentSessionService{store: s, runtime: rt}
	if r := srv.execute(ctx, API{server.Client()}, "close", req); r.State != "closed" || !target.process.gone() {
		t.Fatal("foreground process did not close", r.State, r.Error)
	}
	if c, err := dialEmbeddedAppend(ctx, s, p, frame, source); err != errEmbeddedSource || c != nil {
		t.Fatal("closed TUI retained write access")
	}
	if err := exec.Command("tmux", "-S", socket, "has-session", "-t", "fixture").Run(); err != nil {
		t.Fatal("the user's shell was terminated")
	}
}
