package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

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
