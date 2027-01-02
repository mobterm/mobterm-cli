package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAgentWorkspaceIPCGreetingRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, state, reason   string
		greetings, operations int
	}{
		{"busy then ready", "accepted", "", 2, 1},
		{"busy", "failed", "runtime_busy", 2, 0},
		{"agent session", "failed", "session_busy", 2, 0},
		{"conversation", "failed", "session_busy", 2, 0},
		{"closed before ack", "failed", "runtime_unavailable", 2, 0},
		{"lost response", "unknown", "outcome_unknown", 1, 1},
		{"incompatible", "failed", "runtime_upgrade_required", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newWorkspaceFixture(t)
			q := f.frame("create", nil)
			q.Agent, q.Directory, q.Text = "codex", f.dir, "private request"
			r := f.srv.runtime
			key := digest(r.APIURL)
			image, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			r.Executable, err = filepath.EvalSymlinks(image)
			if err != nil {
				t.Fatal(err)
			}
			if err = saveRuntimeRecord(f.srv.store, key, r); err != nil {
				t.Fatal(err)
			}
			release, err := lockFile(f.ctx, runtimeLockPath(f.srv.store, key))
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			dir := filepath.Dir(runtimeSocket(r))
			if err = ensureDir(dir, true); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(dir)
			birth, err := processIdentity(os.Getpid())
			if err != nil {
				t.Fatal(err)
			}
			live := runtimeLive{ID: r.ID, Epoch: r.Epoch, PID: os.Getpid(), Birth: birth, Version: version, Business: installedRuntimeBusiness()}
			if tc.name == "incompatible" {
				live.Business.Capabilities = []string{runtimeSessionCapability}
			}
			l, err := net.ListenUnix("unix", &net.UnixAddr{Name: runtimeSocket(r), Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			var greetings, operations int
			go func() {
				defer close(done)
				for {
					c, err := l.AcceptUnix()
					if err != nil {
						return
					}
					c.SetDeadline(time.Now().Add(3 * time.Second))
					var greeting [1]byte
					if _, err = io.ReadFull(c, greeting[:]); err != nil {
						c.Close()
						return
					}
					switch greeting[0] {
					case 1:
						_ = json.NewEncoder(c).Encode(live)
					case agentSessionGreeting, conversationGreeting, workspaceGreeting:
						greetings++
						if greeting[0] != workspaceGreeting || tc.name == "busy" || tc.name == "busy then ready" && greetings == 1 {
							// Use the daemon's real full-slot response.
							f.srv.accept(c, os.Getpid(), greeting[0])
							continue
						}
						if tc.name == "closed before ack" {
							c.Close()
							continue
						}
						_, _ = c.Write(greeting[:])
						var request workspaceIPC
						if readStrictFrame(f.ctx, c, &request, 6*workspaceFrameLimit+1024) == nil {
							operations++
							if tc.name != "lost response" {
								_ = json.NewEncoder(c).Encode(q.result("accepted", ""))
							}
						}
					}
					c.Close()
				}
			}()
			var got workspaceReceipt
			if tc.name == "agent session" || tc.name == "conversation" {
				legacy := agentSessionRequest{agentSessionID: q.agentSessionID, Agent: q.Agent, Directory: q.Directory}
				if tc.name == "conversation" {
					legacy.V, legacy.Text = 2, q.Text
				}
				var out agentSessionReceipt
				out, err = agentSessionCommand(f.ctx, f.srv.store, "start", bytes.NewReader(framed(legacy)))
				got.State, got.Error = out.State, out.Error
			} else {
				got, err = agentWorkspaceCommand(f.ctx, f.srv.store, "send", bytes.NewReader(framed(q)))
			}
			l.Close()
			<-done
			if err != nil || got.State != tc.state || got.Error != tc.reason || greetings != tc.greetings || operations != tc.operations {
				t.Fatal("unexpected greeting or replay", got.State, got.Error, greetings, operations, err)
			}
			if tc.name == "busy" {
				if out := f.operationStatus(t, q); !out.ClaimFound || out.Error != "runtime_busy" {
					t.Fatal("IPC refusal missing in relay journal", out.State, out.Error)
				}
			}
		})
	}
}
