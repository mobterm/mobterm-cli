package cli

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

func TestRuntimePairRecoveryRetirementProof(t *testing.T) {
	s, q, initial := runtimeFixture(t, recoveryOrigin)
	if initial.PairRetirement {
		t.Fatal("a stopped daemon advertised automatic cleanup")
	}
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	old := runtimeLive{ID: r.ID, Epoch: r.Epoch, Business: installedRuntimeBusiness()}
	if runtimeProjection(t.Context(), s, key, r, &old, false).PairRetirement {
		t.Fatal("the new CLI inferred support from an older running daemon")
	}
	p := testPair(q.InstallationID, q.APIURL+"/")
	if err := s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), pairRecoveryKey{}, &agentRecovery{store: s, runtime: r})
	for _, tc := range []struct {
		name  string
		code  int
		state string
	}{
		{"offline", 0, ""}, {"unauthorized", 401, "revoked"}, {"forbidden", 403, "revoked"},
		{"missing", 404, "expired"}, {"unscoped_gone", 410, "revoked"}, {"active", 200, "active"},
		{"other_pair", 200, "revoked"}, {"other_installation", 200, "expired"}, {"missing_installation", 200, "expired"},
		{"missing_pair", 200, "revoked"}, {"pending", 200, "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			api := pairRecoveryAPI(func(req *http.Request) (int, map[string]any) {
				calls++
				if req.Method != http.MethodGet || req.URL.String() != q.APIURL+"/v1/pairs/"+p.PairID || req.Header.Get("Authorization") != "Bearer "+p.SendToken {
					t.Fatal("wrong sender scope")
				}
				response := recoveryState(p, tc.state)
				switch tc.name {
				case "other_pair":
					response["pair_id"] = randomID()
				case "other_installation":
					response["installation_id"] = randomID()
				case "missing_installation":
					delete(response, "installation_id")
				case "missing_pair":
					delete(response, "pair_id")
				case "unscoped_gone":
					response = map[string]any{"error": "pair_revoked"}
				}
				return tc.code, response
			})
			new(runtimePairRetirement).reconcile(ctx, s, api, q.APIURL)
			if calls != 1 || recoveryPair(t, s, p) != p {
				t.Fatal("unconfirmed result changed local credentials")
			}
		})
	}
}

func TestRuntimePairRecoveryRetirementScopeAndGrant(t *testing.T) {
	s, q, _ := runtimeFixture(t, recoveryOrigin)
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	pair := func(installation, origin, status string) Pair {
		p := testPair(installation, origin)
		p.PairID, p.SendToken, p.Status = randomID(), randomID(), status
		if err := s.savePair(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	old := pair(q.InstallationID, q.APIURL+"/", "active")
	review := pair(q.InstallationID, q.APIURL, "review_required")
	other := pair(q.InstallationID, q.APIURL, "active")
	foreign := pair(q.InstallationID, "https://other.invalid", "active")
	stale := pair(randomID(), q.APIURL, "active")
	pending := pair(q.InstallationID, q.APIURL, "pending")
	for _, p := range []Pair{old, review, other} {
		r.Grants[p.PairID] = runtimeGrant{Confirmed: true, Generation: 2, OperationID: newRuntimeUUID(), KeyDigest: digest(p.EncryptionKey), Capabilities: []string{runtimeStatusCapability}}
	}
	if err = saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), pairRecoveryKey{}, &agentRecovery{store: s, runtime: r})
	calls := 0
	api := pairRecoveryAPI(func(req *http.Request) (int, map[string]any) {
		calls++
		for p, state := range map[Pair]string{old: "revoked", review: "expired", other: "active"} {
			if req.URL.String() == q.APIURL+"/v1/pairs/"+p.PairID && req.Header.Get("Authorization") == "Bearer "+p.SendToken {
				return 200, recoveryState(p, state)
			}
		}
		t.Fatal("used a pending, foreign or stale sender")
		return 0, nil
	})
	new(runtimePairRetirement).reconcile(ctx, s, api, q.APIURL)
	after, err := readRuntimeRecord(s, key)
	if err != nil || calls != 3 || after.Generation != r.Generation+2 || after.Connector != r.Connector || after.Epoch != r.Epoch || after.ManualStop {
		t.Fatal("changed the shared daemon", err)
	}
	c := doctorReadCatalog(s)
	for _, p := range []Pair{old, review} {
		if g := after.Grants[p.PairID]; g.KeyDigest != "" || g.Generation != 3 || g.Confirmed || len(g.Capabilities) != 0 || recoveryPair(t, s, p) != (Pair{}) || c.pendingRetirement(p) == "" {
			t.Fatal("missing retirement commit")
		}
	}
	if after.Grants[other.PairID].OperationID != r.Grants[other.PairID].OperationID || !after.Grants[other.PairID].Confirmed {
		t.Fatal("revoked another grant")
	}
	for _, p := range []Pair{other, stale, foreign, pending} {
		if recoveryPair(t, s, p) != p {
			t.Fatal("changed an unrelated Pair")
		}
	}
}

func TestRuntimePairRecoveryRetirementLateResults(t *testing.T) {
	for _, mode := range []string{"credential", "stop", "epoch", "uninstall", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			s, q, _ := runtimeFixture(t, recoveryOrigin)
			key := digest(q.APIURL)
			r, err := readRuntimeRecord(s, key)
			if err != nil {
				t.Fatal(err)
			}
			p := testPair(q.InstallationID, q.APIURL)
			if err := s.savePair(t.Context(), p); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.WithValue(t.Context(), pairRecoveryKey{}, &agentRecovery{store: s, runtime: r}))
			defer cancel()
			want := p
			called := false
			api := pairRecoveryAPI(func(*http.Request) (int, map[string]any) {
				called = true
				switch mode {
				case "credential":
					want.SendToken = randomID()
					err = s.writeJSON("pairs.json", map[string]Pair{p.PairID: want})
				case "stop":
					r.ManualStop = true
					err = saveRuntimeRecord(s, key, r)
				case "epoch":
					r.Epoch = newRuntimeUUID()
					err = saveRuntimeRecord(s, key, r)
				case "uninstall":
					err = os.WriteFile(filepath.Join(s.Dir, uninstallFence), []byte("{}"), 0600)
				case "cancel":
					cancel()
				}
				if err != nil {
					t.Fatal(err)
				}
				return 200, recoveryState(p, "revoked")
			})
			new(runtimePairRetirement).reconcile(ctx, s, api, q.APIURL)
			if !called || recoveryPair(t, s, p) != want || len(doctorReadCatalog(s).retired) != 0 {
				t.Fatal("late revocation crossed a local fence")
			}
		})
	}
}

func TestRuntimePairRecoveryRetirementWake(t *testing.T) {
	for _, code := range []int{401, 403, 1008} {
		retire := make(chan struct{}, 1)
		pending := make(chan struct{}, 1)
		health := &runtimeRelayHealth{retireWake: retire, pairWake: pending}
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if code != 1008 {
				w.WriteHeader(code)
				return
			}
			echoRelayProtocols(t, w, req)
			ws, err := websocket.Accept(w, req, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer ws.CloseNow()
			select {
			case <-retire:
			case <-time.After(2 * time.Second):
				t.Error("successful connection did not wake retirement")
				return
			}
			ws.Close(websocket.StatusPolicyViolation, "policy")
		}))
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
		r := runtimeRecord{APIURL: server.URL, ID: newRuntimeUUID(), Connector: randomID()}
		retry := runtimePresenceConnectionWithAPI(ctx, Store{}, "", r, server.Client(), nil, health, API{server.Client()})
		cancel()
		server.Close()
		if len(retire) != 1 || code == 1008 && (retry.after != time.Minute || len(pending) != 1) ||
			code != 1008 && (retry.status != code || len(pending) != 0) {
			t.Fatalf("relay %d did not wake retirement independently", code)
		}
	}
}

func TestRuntimePairRecoveryRetirementBudget(t *testing.T) {
	s, q, _ := runtimeFixture(t, recoveryOrigin)
	r, err := readRuntimeRecord(s, digest(q.APIURL))
	if err != nil {
		t.Fatal(err)
	}
	senders := map[string]Pair{}
	for len(senders) < runtimeRetirementBatch+2 {
		p := testPair(q.InstallationID, q.APIURL)
		p.PairID, p.SendToken = randomID(), randomID()
		if err := s.savePair(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		senders["/v1/pairs/"+p.PairID] = p
	}
	synctest.Test(t, func(t *testing.T) {
		ctx := context.WithValue(t.Context(), pairRecoveryKey{}, &agentRecovery{store: s, runtime: r})
		var worker runtimePairRetirement
		seen := map[string]bool{}
		api := pairRecoveryAPI(func(req *http.Request) (int, map[string]any) {
			path := req.URL.Path
			if seen[path] || req.Header.Get("Authorization") != "Bearer "+senders[path].SendToken {
				t.Fatal("sweep restarted before checking all credentials")
			}
			seen[path] = true
			if len(seen) == 1 {
				return 429, nil
			}
			return 200, recoveryState(senders[path], "active")
		})
		if worker.reconcile(ctx, s, api, q.APIURL) != 2*time.Minute || len(seen) != 1 {
			t.Fatal("ignored rate limiting")
		}
		time.Sleep(time.Minute)
		if worker.reconcile(ctx, s, api, q.APIURL) != time.Minute || len(seen) != 1 {
			t.Fatal("reconnect bypassed Retry-After")
		}
		time.Sleep(time.Minute)
		if worker.reconcile(ctx, s, api, q.APIURL) != runtimePairCooldown || len(seen) != 1+runtimeRetirementBatch {
			t.Fatal("unbounded pass")
		}
		time.Sleep(runtimePairCooldown)
		if worker.reconcile(ctx, s, api, q.APIURL) != runtimePairInterval || len(seen) != len(senders) {
			t.Fatal("a sender was starved")
		}
		offline := pairRecoveryAPI(func(*http.Request) (int, map[string]any) { return 0, nil })
		for _, want := range []time.Duration{runtimePairCooldown, 2 * runtimePairCooldown, 4 * runtimePairCooldown} {
			if worker.reconcile(ctx, s, offline, q.APIURL) != want {
				t.Fatal("missing offline backoff")
			}
			time.Sleep(want)
		}
	})
}

func TestRuntimePairRecoveryRetirementAmbiguous(t *testing.T) {
	s, q, _ := runtimeFixture(t, recoveryOrigin)
	r, err := readRuntimeRecord(s, digest(q.APIURL))
	if err != nil {
		t.Fatal(err)
	}
	p := testPair(q.InstallationID, q.APIURL)
	if err := s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), pairRecoveryKey{}, &agentRecovery{store: s, runtime: r})
	doc := `{"pair_id":"` + p.PairID + `","installation_id":"` + q.InstallationID + `","status":"active","status":"revoked"}`
	api := API{&http.Client{Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(doc))}, nil
	})}}
	new(runtimePairRetirement).reconcile(ctx, s, api, q.APIURL)
	if recoveryPair(t, s, p) != p {
		t.Fatal("retired from an ambiguous document")
	}
}

func TestRuntimePairRecoveryRetirementCrash(t *testing.T) {
	s, q, _ := runtimeFixture(t, recoveryOrigin)
	key := digest(q.APIURL)
	record, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	other := q
	other.APIURL, other.RuntimeID = "https://another.invalid", ""
	if _, err := manageRuntime(t.Context(), s, "status", other, false); err != nil {
		t.Fatal(err)
	}
	otherKey := digest(other.APIURL)
	foreign, err := readRuntimeRecord(s, otherKey)
	if err != nil {
		t.Fatal(err)
	}
	left := testPair(q.InstallationID, q.APIURL)
	if err := s.savePair(t.Context(), left); err != nil {
		t.Fatal(err)
	}
	orphan, unrelated := randomID(), randomID()
	var history []retiredPair
	for id, origin := range map[string]string{left.PairID: key, orphan: key, unrelated: otherKey} {
		history = append(history, retiredPair{PairRef: digest(id), OriginRef: origin, InstallationRef: digest(q.InstallationID), Status: "revoked", RetiredAt: time.Now().Unix()})
		grant := runtimeGrant{Generation: 3, OperationID: newRuntimeUUID(), KeyDigest: digest(randomID())}
		if origin == key {
			record.Grants[id] = grant
		} else {
			foreign.Grants[id] = grant
		}
	}
	if err := saveRuntimeRecord(s, key, record); err != nil {
		t.Fatal(err)
	}
	if err := saveRuntimeRecord(s, otherKey, foreign); err != nil {
		t.Fatal(err)
	}
	if err := s.writeJSON("pair-history.json", history); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), pairRecoveryKey{}, &agentRecovery{store: s, runtime: record})
	api := pairRecoveryAPI(func(*http.Request) (int, map[string]any) {
		t.Fatal("queried a retired credential")
		return 0, nil
	})
	for range 2 {
		new(runtimePairRetirement).reconcile(ctx, s, api, q.APIURL)
	}
	got, err := readRuntimeRecord(s, key)
	if err != nil || recoveryPair(t, s, left) != (Pair{}) {
		t.Fatal("did not finish local credential removal", err)
	}
	for _, id := range []string{left.PairID, orphan} {
		if grant := got.Grants[id]; grant.Generation != 4 || grant.KeyDigest != "" {
			t.Fatal("did not retire interrupted grants exactly once")
		}
	}
	if got, err := readRuntimeRecord(s, otherKey); err != nil || got.Generation != foreign.Generation || got.Grants[unrelated].KeyDigest == "" {
		t.Fatal("touched another origin's grant", err)
	}
}
