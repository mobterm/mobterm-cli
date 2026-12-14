package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestRuntimeDeliverySlowRequestsAndGrantChanges(t *testing.T) {
	for _, tc := range []struct {
		name          string
		count         int
		denyAfter     string
		failPost      bool
		wantFlushErr  string
		wantUpdateErr string
	}{
		{name: "parallel flush and refresh", count: 4},
		{name: "handoff without summary", count: 1, denyAfter: "POST", wantFlushErr: "runtime_delivery_summary_unconfirmed"},
		{name: "item and summary failure", count: 1, denyAfter: "POST", failPost: true, wantFlushErr: "request_failed"},
		{name: "revoked before receipt update", count: 1, denyAfter: "GET", wantUpdateErr: "runtime_cloud_grant_unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := testStore(t)
				id, err := s.installation()
				if err != nil {
					t.Fatal(err)
				}
				p := testPair(id, "https://delivery.invalid")
				if err = s.savePair(t.Context(), p); err != nil {
					t.Fatal(err)
				}
				for range tc.count {
					if _, err = enqueueDelivery(t.Context(), s, p, "test", newRuntimeUUID(), Locator{V: 1, InstallationID: id, Backend: "test"}, ""); err != nil {
						t.Fatal(err)
					}
				}
				var posts, reads atomic.Int32
				var denyNext atomic.Bool
				api := API{&http.Client{Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
					time.Sleep(3 * time.Second) // outlive this worker's grant snapshot
					if req.Method == tc.denyAfter {
						denyNext.Store(true)
					}
					var env Envelope
					state := "accepted"
					path := "/v1/pairs/" + p.PairID + "/events"
					switch {
					case req.Method == "POST" && req.URL.Path == path:
						posts.Add(1)
						if tc.failPost {
							return &http.Response{StatusCode: 503, Body: http.NoBody, Header: make(http.Header)}, nil
						}
						if json.NewDecoder(req.Body).Decode(&env) != nil {
							t.Error("invalid event")
						}
					case req.Method == "GET" && strings.HasPrefix(req.URL.Path, path+"/"):
						reads.Add(1)
						env.EventID = strings.TrimPrefix(req.URL.Path, path+"/")
						state = "apns_accepted"
					default:
						t.Error("unexpected request")
					}
					raw, _ := json.Marshal(map[string]any{"event_id": env.EventID, "state": state, "outbox_handoff": true})
					return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(raw))}, nil
				})}}
				fx := replyFixture{s: s, api: api, pairs: []Pair{p}}
				businessRuntimeFixture(t, fx, []string{runtimeDeliveryCapability})
				base := api.Client.Transport
				api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
					if strings.Contains(req.URL.Path, "/grants/") && denyNext.Swap(false) {
						return &http.Response{StatusCode: 403, Body: http.NoBody, Header: make(http.Header)}, nil
					}
					return base.RoundTrip(req)
				})
				check := func(op, action, wantErr, wantCount string) {
					t.Helper()
					f := runtimeDeliveryFrame{V: 1, Action: action, ID: newRuntimeUUID(), Expires: time.Now().Unix() + 25}
					wire := framed(map[string]any{"v": 1, "pair_id": p.PairID, "frame": f})
					var first []byte
					for _, command := range []string{op, "status", op} {
						out, err := deliveryOperationFrame(t.Context(), s, api, command, bytes.NewReader(wire))
						if err != nil {
							t.Fatal(action, command, err)
						}
						result := out.(managementResult[managedDeliveryReceipt])
						if result.State != "completed" || result.Receipt == nil || result.Receipt.Error != wantErr {
							t.Fatal("unexpected operation result", string(resultBytes(t, result)))
						}
						if first == nil {
							first = resultBytes(t, result)
							if wantCount == "" && result.Receipt.Outbox != nil || wantCount != "" && result.Receipt.Outbox[wantCount] != tc.count {
								t.Fatal("unexpected summary", result.Receipt.Outbox)
							}
						} else if !bytes.Equal(first, resultBytes(t, result)) {
							t.Fatal("original receipt changed")
						}
					}
				}
				flushed := "handed_off"
				if tc.wantFlushErr != "" {
					flushed = ""
				}
				check("send", "flush", tc.wantFlushErr, flushed)
				final := "handed_off"
				if tc.failPost {
					final = "pending"
				} else if tc.wantFlushErr == "" {
					if tc.wantUpdateErr == "" {
						final = "terminated"
					}
					check("sync", "refresh", tc.wantUpdateErr, final)
					if int(reads.Load()) != tc.count {
						t.Fatal("unexpected receipt query count", reads.Load())
					}
				}
				summary, err := outboxSummary(t.Context(), s, p.PairID)
				if err != nil || int(posts.Load()) != tc.count || summary[final] != tc.count {
					t.Fatal("wrong settled state", posts.Load(), summary, err)
				}
			})
		})
	}
}

func TestRuntimeDeliveryChecksGrantAfterNativeEligibility(t *testing.T) {
	s, api, pairs, question := interactionTestSetupWithServer(t, false, true)
	p := pairs[0]
	fx := replyFixture{s: s, pairs: pairs, api: api}
	businessRuntimeFixture(t, fx, []string{runtimeDeliveryCapability})
	_, event := bindRuntimeInteraction(t, s, p, question)
	base := api.Client.Transport
	var denyNext atomic.Bool
	api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/interaction-capabilities"):
			// Simulate the worker's snapshot aging out during the native check.
			gate := deliveryGate(req.Context())
			gate.CloudChecked = gate.CloudChecked.Add(-3 * time.Second)
			denyNext.Store(true)
		case strings.Contains(req.URL.Path, "/grants/") && denyNext.Swap(false):
			return &http.Response{StatusCode: 403, Body: http.NoBody, Header: make(http.Header)}, nil
		case req.Method == "POST":
			t.Error("sent an event without a fresh delivery grant")
		}
		return base.RoundTrip(req)
	})
	f := runtimeDeliveryFrame{V: 1, Action: "flush", ID: newRuntimeUUID(), Expires: time.Now().Unix() + 25}
	wire := framed(map[string]any{"v": 1, "pair_id": p.PairID, "frame": f})
	out, err := deliveryOperationFrame(t.Context(), s, api, "send", bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	receipt := out.(managementResult[managedDeliveryReceipt]).Receipt
	if receipt == nil || receipt.Error != "runtime_cloud_grant_unconfirmed" {
		t.Fatal("missing failed delivery receipt", receipt)
	}
	records, err := outboxRecords(t.Context(), s, p.PairID, false)
	if err != nil || len(records) != 1 || records[0].EventID != event.EventID || records[0].State != "pending" ||
		records[0].Posts != 0 || records[0].Lease != 0 || records[0].Owner != "" {
		t.Fatal("grant refusal consumed a POST or left a lease", err)
	}
}

func TestRuntimeDeliveryUsesOriginalPairEventAndOperation(t *testing.T) {
	s := testStore(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	var p Pair
	var posts atomic.Int32
	var lastEvent atomic.Value
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer "+p.SendToken {
			t.Error("incorrect sender credential")
			return
		}
		if req.Method == http.MethodPost && req.URL.Path == "/v1/pairs/"+p.PairID+"/events" {
			var env Envelope
			if json.NewDecoder(req.Body).Decode(&env) != nil || env.PairID != p.PairID || env.Kind != "test" {
				t.Error("invalid test event")
				return
			}
			posts.Add(1)
			lastEvent.Store(env.EventID)
			printJSON(w, map[string]any{"event_id": env.EventID, "state": "accepted", "outbox_handoff": true})
			return
		}
		event, _ := lastEvent.Load().(string)
		if req.Method == http.MethodGet && event != "" && req.URL.Path == "/v1/pairs/"+p.PairID+"/events/"+event {
			printJSON(w, map[string]any{"event_id": event, "state": "apns_accepted"})
			return
		}
		t.Error("unexpected delivery request")
		http.NotFound(w, req)
	}))
	defer server.Close()
	p = testPair(id, server.URL)
	if err = s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	other := p
	other.PairID = randomID()
	if err = s.savePair(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	fx := replyFixture{s: s, api: API{server.Client()}, pairs: []Pair{p, other}}
	r := businessRuntimeFixture(t, fx, []string{runtimeDeliveryCapability})
	// A pending event on another Pair stays out of this Pair's flush.
	if _, err = enqueueDelivery(t.Context(), s, other, "test", "other", Locator{V: 1, InstallationID: id, Backend: "test"}, ""); err != nil {
		t.Fatal(err)
	}
	var pushEnabled atomic.Bool
	var pushChecks atomic.Int32
	pushEnabled.Store(true)
	base := fx.api.Client.Transport
	fx.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/grants/") && req.URL.Query().Get("purpose") == "notification-send" {
			pushChecks.Add(1)
			if !pushEnabled.Load() {
				return &http.Response{StatusCode: 403, Body: http.NoBody, Header: make(http.Header)}, nil
			}
		}
		return base.RoundTrip(req)
	})
	f := runtimeDeliveryFrame{V: 1, Action: "test", ID: newRuntimeUUID(), Expires: time.Now().Unix() + 25}
	key, _ := decode64(p.EncryptionKey, 32)
	call := func(op string, frame runtimeDeliveryFrame) runtimeBusinessReply {
		t.Helper()
		now := time.Now().Unix()
		e := runtimeBusinessEnvelope{Type: "business_request", V: 1, RuntimeID: r.ID, InstallationID: id, PairID: p.PairID, RequestID: newRuntimeUUID(),
			CredentialGeneration: r.CredentialGeneration, GrantGeneration: r.Grants[p.PairID].Generation, RunEpoch: r.Epoch, StopGeneration: r.Generation,
			Capability: runtimeDeliveryCapability, Operation: op, IssuedAt: now, Deadline: now + 30}
		raw, _ := json.Marshal(map[string]any{"capability": e.Capability, "operation": op, "frame": frame})
		e, err = sealRuntimeBusiness(key, r.APIURL, e, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		got := readBusinessWebSocket(t, fx, r, e)
		plain, err := openRuntimeBusiness(key, r.APIURL, got)
		var reply runtimeBusinessReply
		if err != nil || json.Unmarshal(plain, &reply) != nil {
			t.Fatal("invalid delivery receipt", err)
		}
		return reply
	}
	done := call("send", f)
	var result managementResult[managedDeliveryReceipt]
	if !done.OK || json.Unmarshal(done.Result, &result) != nil || result.State != "completed" || result.Receipt == nil ||
		result.Receipt.Event["event_id"] != digest(f.ID+"\x00"+p.PairID) || result.Receipt.Event["state"] != "accepted" || posts.Load() != 1 || pushChecks.Load() == 0 {
		t.Fatal("missing native event", done.Error, string(done.Result))
	}
	// Cross-transport recovery returns precisely the same event and never posts twice.
	wire := framed(map[string]any{"v": 1, "pair_id": p.PairID, "frame": f})
	for _, op := range []string{"status", "send"} {
		recovered, err := deliveryOperationFrame(t.Context(), s, fx.api, op, bytes.NewReader(wire))
		if err != nil || recovered.(managementResult[managedDeliveryReceipt]).Receipt.Event["event_id"] != result.Receipt.Event["event_id"] || posts.Load() != 1 {
			t.Fatal("recovery replayed test", err)
		}
	}
	for _, action := range []string{"refresh", "flush"} {
		q := runtimeDeliveryFrame{V: 1, Action: action, ID: newRuntimeUUID(), Expires: time.Now().Unix() + 25}
		op := "send"
		if action == "refresh" {
			op = "sync"
			pushEnabled.Store(false)
		}
		reply := call(op, q)
		pushEnabled.Store(true)
		if !reply.OK || json.Unmarshal(reply.Result, &result) != nil || result.Receipt == nil || result.Receipt.Error != "" || result.Receipt.Outbox["terminated"] != float64(1) {
			t.Fatal("wrong Pair summary", reply.Error, string(reply.Result))
		}
	}
	otherSummary, err := outboxSummary(t.Context(), s, other.PairID)
	if err != nil || otherSummary["pending"] != 1 || posts.Load() != 1 {
		t.Fatal("flushed other Pair", err, otherSummary)
	}
	pushEnabled.Store(false)
	f.ID = newRuntimeUUID()
	if x := call("send", f); x.OK || x.Error != "runtime_cloud_grant_unconfirmed" || posts.Load() != 1 {
		t.Fatal("muted Pair acquired send", x.Error)
	}
	f.Expires = time.Now().Unix() - 1
	x := call("status", f)
	if !x.OK || json.Unmarshal(x.Result, &result) != nil || result.State != "expired" {
		t.Fatal("expired absent claim lacks terminal status", x.Error, string(x.Result))
	}
}
