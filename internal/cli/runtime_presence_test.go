package cli

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

// net.Pipe keeps both sides of the WebSocket inside the virtual clock.
type runtimePipeListener struct{ net.Conn }

func (l *runtimePipeListener) Accept() (net.Conn, error) {
	if l.Conn == nil {
		return nil, net.ErrClosed
	}
	c := l.Conn
	l.Conn = nil
	return c, nil
}
func (l *runtimePipeListener) Addr() net.Addr { return &net.TCPAddr{} }
func (l *runtimePipeListener) Close() error   { return nil }

func TestRuntimeHeartbeatNegotiationAndTimeout(t *testing.T) {
	for _, tc := range []struct {
		name       string
		header     []string
		negotiated bool
	}{
		{"enabled", []string{"1"}, true},
		{"old relay", nil, false},
		{"ambiguous echo", []string{"1", "1"}, false},
		{"other version", []string{"2"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
				defer cancel()
				started := time.Now()
				server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.Header.Get("X-Mobterm-Heartbeat") != "1" {
						t.Error("heartbeat not offered")
					}
					w.Header()["X-Mobterm-Heartbeat"] = tc.header
					ws, err := websocket.Accept(w, req, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer ws.CloseNow()
					if !tc.negotiated {
						if _, _, err := ws.Read(ctx); err == nil {
							t.Error("application heartbeat without negotiation")
						}
						return
					}
					for n := 1; n <= 2; n++ {
						kind, b, err := ws.Read(ctx)
						if err != nil || kind != websocket.MessageText || string(b) != `{"type":"ping"}` || time.Since(started) != time.Duration(n)*30*time.Second {
							t.Error("missed expected text ping", n, err)
							return
						}
						if n == 1 {
							for range 2 {
								if err := ws.Write(ctx, websocket.MessageText, []byte(`{"type":"pong"}`)); err != nil {
									t.Error(err)
									return
								}
							}
						}
					}
					// Neither duplicate replies nor unrelated data may satisfy the second ping.
					_ = ws.Write(ctx, websocket.MessageBinary, []byte(`{"type":"pong"}`))
					_ = ws.Write(ctx, websocket.MessageText, []byte(`{"type":"pong","extra":1}`))
					_, _, _ = ws.Read(ctx)
				})}
				transport := &http.Transport{DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
					client, peer := net.Pipe()
					go server.Serve(&runtimePipeListener{peer})
					return client, nil
				}}
				defer transport.CloseIdleConnections()
				health := &runtimeRelayHealth{}
				client := &http.Client{Transport: transport}
				r := runtimeRecord{APIURL: "https://relay.invalid", ID: newRuntimeUUID(), Connector: randomID()}
				runtimePresenceConnectionWithAPI(ctx, Store{}, "", r, client, nil, health, API{client})
				want := 75 * time.Second
				if tc.negotiated {
					want = 68 * time.Second
				}
				if time.Since(started) != want || health.connected.Load() {
					t.Fatalf("connector ended after %s, want %s", time.Since(started), want)
				}
			})
		})
	}
}

func TestRuntimeEnrollmentBeforeBinding(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		status               int
		wantReads, wantDials int
	}{
		{"committed", 401, 1, 2},
		{"not committed", 401, 1, 1},
		{"confirmed", 401, 0, 1},
		{"wrong generation", 401, 1, 1},
		{"capabilities changed", 401, 1, 1},
		{"revoked during read", 401, 1, 1},
		{"stopped during delay", 401, 0, 1},
		{"forbidden", 403, 0, 1},
		{"protocol rejected", 426, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, q, v := runtimeFixture(t, "https://relay.invalid")
			p := testPair(q.InstallationID, q.APIURL)
			if err := s.savePair(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			q.PairID, q.Generation, q.GrantGeneration, q.OperationID = p.PairID, &v.Generation, 1, newRuntimeUUID()
			q.Capabilities = []string{runtimeStatusCapability}
			if _, err := manageRuntime(t.Context(), s, "enroll", q, false); err != nil {
				t.Fatal(err)
			}
			if tc.name == "confirmed" {
				if _, err := manageRuntime(t.Context(), s, "confirm-enrollment", q, false); err != nil {
					t.Fatal(err)
				}
			}
			key := digest(q.APIURL)
			r, err := readRuntimeRecord(s, key)
			if err != nil {
				t.Fatal(err)
			}
			old := http.DefaultTransport
			defer func() { http.DefaultTransport = old }()
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				reads, dials := 0, 0
				http.DefaultTransport = releaseTransport(func(req *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					if req.Method != "GET" || req.Header.Get("Authorization") != "Bearer "+r.Connector {
						t.Error("unexpected credential request")
					}
					switch req.URL.Path {
					case "/runtime/v1/connect/" + r.ID:
						dials++
						if tc.name == "stopped during delay" {
							time.AfterFunc(time.Second, func() {
								stop := r
								stop.ManualStop = true
								if err := saveRuntimeRecord(s, key, stop); err != nil {
									t.Error(err)
								}
							})
						}
						w.Header().Set("Retry-After", "13")
						w.WriteHeader(tc.status)
					case "/runtime/v1/connect/" + r.ID + "/grants/" + p.PairID:
						reads++
						if time.Since(start) != 13*time.Second {
							t.Error("ignored Retry-After")
						}
						grant := runtimeCloudGrant{p.PairID, r.ID, r.Installation, r.CredentialGeneration, 1, true, q.Capabilities}
						switch tc.name {
						case "not committed":
							w.WriteHeader(401)
							return w.Result(), nil
						case "wrong generation":
							grant.GrantGeneration++
						case "capabilities changed":
							grant.Capabilities = nil
						case "revoked during read":
							revoked := r
							revoked.Generation++
							revoked.Grants = map[string]runtimeGrant{p.PairID: {Generation: 2}}
							if err := saveRuntimeRecord(s, key, revoked); err != nil {
								t.Error(err)
							}
						}
						_ = json.NewEncoder(w).Encode(grant)
					default:
						t.Error("unexpected route")
					}
					return w.Result(), nil
				})
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				runRuntimePresence(ctx, s, key, r, &runtimeRelayHealth{})
				if reads != tc.wantReads || dials != tc.wantDials {
					t.Fatalf("%d reads %d dials", reads, dials)
				}
			})
			current, err := readRuntimeRecord(s, key)
			if err != nil || current.Grants[p.PairID].Confirmed != (tc.name == "confirmed") {
				t.Fatal("changed host confirmation", err)
			}
		})
	}
}

func TestRuntimeHeartbeatConflictBackoff(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		last := time.Now()
		calls := 0
		http.DefaultTransport = releaseTransport(func(req *http.Request) (*http.Response, error) {
			if calls > 0 {
				delay := time.Since(last)
				if calls == 9 && delay != 45*time.Second || calls != 9 && (delay < 15*time.Second || delay > 30*time.Second) {
					t.Errorf("attempt %d waited %s", calls, delay)
				}
			}
			last = time.Now()
			calls++
			if calls == 10 {
				cancel()
			}
			w := httptest.NewRecorder()
			w.Header().Set("Retry-After", "15")
			if calls == 9 {
				w.Header().Set("Retry-After", "45")
			}
			w.WriteHeader(http.StatusConflict)
			return w.Result(), nil
		})
		r := runtimeRecord{APIURL: "https://relay.invalid", ID: newRuntimeUUID(), Connector: randomID()}
		runRuntimePresence(ctx, Store{}, "", r, &runtimeRelayHealth{})
		if calls != 10 {
			t.Error("stopped before previous socket was released")
		}
	})
}
