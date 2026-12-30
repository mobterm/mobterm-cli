package cli

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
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

func echoRelayProtocols(t *testing.T, w http.ResponseWriter, req *http.Request) {
	t.Helper()
	for name, value := range map[string]string{
		"X-Mobterm-Heartbeat": "2", "X-Mobterm-Events": "3", "X-Mobterm-Business-Slots": strconv.Itoa(runtimeBusinessSlots),
		"X-Mobterm-Quick-Stream": "1", "X-Mobterm-Runtime-Watch": "1", "X-Mobterm-Runtime-Snapshot": "1",
	} {
		if req.Header.Get(name) != value {
			t.Errorf("missing connector protocol %s", name)
		}
		w.Header().Set(name, value)
	}
}

func TestRuntimeRelayRequiresCurrentProtocols(t *testing.T) {
	r := &http.Response{StatusCode: 101, Header: runtimeRelayProtocols.Clone()}
	if !runtimeRelayAccepted(r) {
		t.Fatal("rejected current connector")
	}
	for key, expected := range runtimeRelayProtocols {
		for _, invalid := range [][]string{nil, {"99"}, {expected[0], expected[0]}, {"1, 2"}} {
			r.Header[key] = invalid
			if runtimeRelayAccepted(r) {
				t.Fatal("accepted invalid connector protocol", key, invalid)
			}
		}
		r.Header[key] = expected
	}
	r.StatusCode = 200
	if runtimeRelayAccepted(r) {
		t.Fatal("accepted protocol headers without upgrade")
	}
}

func TestRuntimePresenceReaderDoesNotWaitForStore(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, nil)
	p := fx.pairs[0]
	key, _ := decode64(p.EncryptionKey, 32)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		unlock, err := fx.s.lock(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Hold a transaction for longer than the old one-second check.
		time.AfterFunc(1500*time.Millisecond, unlock)
		started := time.Now()
		ch := runtimePresenceChallenge{Type: "presence", InstallationID: r.Installation, PairID: p.PairID, RuntimeID: r.ID,
			Nonce: newRuntimeUUID(), IssuedAt: started.Unix(), Deadline: started.Unix() + 30,
			GrantGeneration: 1, CredentialGeneration: r.CredentialGeneration}
		ch.Proof, err = presenceProof(key, r.APIURL, ch, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(ch)
		server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			echoRelayProtocols(t, w, req)
			ws, err := websocket.Accept(w, req, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer ws.CloseNow()
			// An unbuffered pipe can only deliver the second frame if the
			// reader keeps draining while the first challenge awaits its lock.
			for _, frame := range [][]byte{raw, []byte(`{"type":"pong"}`)} {
				if err := ws.Write(ctx, websocket.MessageText, frame); err != nil {
					t.Error(err)
					return
				}
			}
			if time.Since(started) != 0 {
				t.Error("blocked reader while checking presence")
			}
			_, data, err := ws.Read(ctx)
			var reply runtimePresenceReceipt
			if err != nil || json.Unmarshal(data, &reply) != nil || reply.Nonce != ch.Nonce {
				t.Error("lost challenge while store was busy", err)
			}
		})}
		transport := &http.Transport{DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			client, peer := net.Pipe()
			go server.Serve(&runtimePipeListener{peer})
			return client, nil
		}}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport}
		seen := make(map[string]int64)
		runtimePresenceConnectionWithAPI(ctx, fx.s, digest(r.APIURL), r, client, seen, &runtimeRelayHealth{}, API{client})
		if len(seen) != 1 {
			t.Fatal("presence proof was not retained")
		}
	})
}

func TestRuntimeHeartbeatNegotiationAndTimeout(t *testing.T) {
	for _, tc := range []struct {
		name       string
		header     []string
		negotiated bool
	}{
		{"enabled", []string{"2"}, true},
		{"old relay", nil, false},
		{"ambiguous echo", []string{"2", "2"}, false},
		{"old heartbeat", []string{"1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 75*time.Second)
				defer cancel()
				started := time.Now()
				server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					echoRelayProtocols(t, w, req)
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
						if err != nil || kind != websocket.MessageText || string(b) != `{"type":"ping"}` || time.Since(started) != time.Duration(n)*15*time.Second {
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
				wake := make(chan struct{}, 1)
				health := &runtimeRelayHealth{deliveryWake: wake}
				client := &http.Client{Transport: transport}
				r := runtimeRecord{APIURL: "https://relay.invalid", ID: newRuntimeUUID(), Connector: randomID()}
				result := runtimePresenceConnectionWithAPI(ctx, Store{}, "", r, client, nil, health, API{client})
				if !tc.negotiated {
					if len(wake) != 0 || health.connected.Load() || result.refusal != "protocol_rejected" || time.Since(started) != 0 {
						t.Fatal("incompatible relay admitted", result)
					}
					return
				}
				if len(wake) != 1 {
					t.Fatal("successful upgrade did not wake pending deliveries")
				}
				want := 38 * time.Second
				if time.Since(started) != want || health.connected.Load() {
					t.Fatalf("connector ended after %s, want %s", time.Since(started), want)
				}
			})
		})
	}
}

func TestRuntimeReconnectLostHeartbeatAndHalfOpenSocket(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
		defer cancel()
		start := time.Now()
		var calls atomic.Int32
		wake := make(chan struct{}, 1)
		health := &runtimeRelayHealth{deliveryWake: wake}
		server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			n := calls.Add(1)
			if n == 2 {
				if delay := time.Since(start); delay < 23500*time.Millisecond || delay > 24*time.Second {
					t.Error("unexpected first reconnect time", delay)
				}
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(409)
				return
			}
			if n == 3 {
				if delay := time.Since(start); delay < 28500*time.Millisecond || delay > 29*time.Second {
					t.Error("unexpected second reconnect time", delay)
				}
			}
			echoRelayProtocols(t, w, req)
			ws, err := websocket.Accept(w, req, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer ws.CloseNow()
			if _, b, err := ws.Read(ctx); err != nil || string(b) != `{"type":"ping"}` || health.Reason() != "connected" {
				t.Error("missing negotiated heartbeat")
			}
			select {
			case <-wake:
			default:
				t.Error("missing delivery wake")
			}
			if n == 1 {
				// Blackhole the first connection without returning a close frame.
				_, _, _ = ws.Read(ctx)
			} else {
				cancel()
			}
		})}
		http.DefaultTransport = &http.Transport{DialTLSContext: func(context.Context, string, string) (net.Conn, error) {
			client, peer := net.Pipe()
			go server.Serve(&runtimePipeListener{peer})
			return client, nil
		}}
		r := runtimeRecord{APIURL: "https://relay.invalid", ID: newRuntimeUUID(), Connector: randomID()}
		runRuntimePresence(ctx, Store{}, "", r, health)
		if calls.Load() != 3 || health.connected.Load() || ctx.Err() != context.Canceled {
			t.Fatal("did not recover after the previous socket expired")
		}
	})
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
		{"confirmed forbidden", 403, 0, 1},
		{"gateway unauthorized", 401, 1, 2},
		{"gateway forbidden", 403, 1, 2},
		{"gateway revoked", 403, 1, 1},
		{"gateway stopped", 403, 0, 1},
		{"gateway probe interrupted", 403, 2, 2},
		{"gateway probe blocked", 403, 2, 2},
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
			gateway := strings.HasPrefix(tc.name, "gateway")
			confirmed := strings.HasPrefix(tc.name, "confirmed") || gateway
			if confirmed {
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
						if tc.name == "stopped during delay" || tc.name == "gateway stopped" {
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
						if gateway && dials == 1 {
							_, _ = w.WriteString("<html>temporarily unavailable</html>")
						} else {
							_, _ = w.WriteString(`{"error":"unauthorized"}`)
						}
					case "/runtime/v1/connect/" + r.ID + "/grants/" + p.PairID:
						reads++
						if time.Since(start) != 13*time.Second+time.Duration(reads-1)*33*time.Second {
							t.Error("ignored Retry-After")
						}
						if reads == 1 && strings.HasPrefix(tc.name, "gateway probe") {
							w.Header().Set("Retry-After", "33")
							if tc.name == "gateway probe interrupted" {
								w.WriteHeader(503)
							} else {
								w.WriteHeader(403)
							}
							return w.Result(), nil
						}
						grant := runtimeCloudGrant{p.PairID, r.ID, r.Installation, r.CredentialGeneration, 1, true, q.Capabilities}
						switch tc.name {
						case "not committed", "gateway revoked":
							w.WriteHeader(401)
							_, _ = w.WriteString(`{"error":"unauthorized"}`)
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
			if err != nil || current.Grants[p.PairID].Confirmed != confirmed {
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
				if calls == 9 && delay != 45*time.Second || calls != 9 && delay != 5*time.Second {
					t.Errorf("attempt %d waited %s", calls, delay)
				}
			}
			last = time.Now()
			calls++
			if calls == 10 {
				cancel()
			}
			w := httptest.NewRecorder()
			w.Header().Set("Retry-After", "5")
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

func TestRuntimeReconnectSchedule(t *testing.T) {
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		last, calls := time.Now(), 0
		http.DefaultTransport = releaseTransport(func(req *http.Request) (*http.Response, error) {
			if calls > 0 {
				delay := time.Since(last)
				cap := min(20*time.Second, time.Second<<(calls-1))
				if calls == 8 {
					if delay != 80*time.Second {
						t.Fatalf("server delay shortened to %s", delay)
					}
				} else if delay < cap/2 || delay > cap {
					t.Fatalf("attempt %d waited %s", calls, delay)
				}
			}
			last = time.Now()
			calls++
			if calls == 10 {
				cancel()
			}
			w := httptest.NewRecorder()
			if calls == 8 {
				w.Header().Set("Retry-After", "80")
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return w.Result(), nil
		})
		r := runtimeRecord{APIURL: "https://relay.invalid", ID: newRuntimeUUID(), Connector: randomID()}
		runRuntimePresence(ctx, Store{}, "", r, &runtimeRelayHealth{})
		if calls != 10 {
			t.Fatal("stopped retrying after temporary errors")
		}
	})
}

func TestRuntimeReconnectNetworkReturn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		scans := 0
		addresses := func() ([]net.Addr, error) {
			scans++
			addrs := []net.Addr{&net.IPNet{IP: net.IPv4(127, 0, 0, 1)}}
			if scans >= 3 {
				addrs = append(addrs, &net.IPNet{IP: net.IPv4(192, 0, 2, 1)})
			}
			return addrs, nil
		}
		if !waitRuntimeReconnect(t.Context(), 20*time.Second, addresses) || time.Since(start) != 4*time.Second {
			t.Fatal("missed return of usable address")
		}
		start = time.Now()
		if !waitRuntimeReconnect(t.Context(), 11*time.Second, addresses) || time.Since(start) != 11*time.Second {
			t.Fatal("unchanged network must keep ordinary retry timer")
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if waitRuntimeReconnect(ctx, 20*time.Second, addresses) {
			t.Fatal("cancelled network wait resumed")
		}
	})
}
