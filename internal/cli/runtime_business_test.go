package cli

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

func TestRuntimeBusinessRoutesAndJournalKinds(t *testing.T) {
	raw, err := os.ReadFile(testdataDir + "/runtime-routes-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var expected map[string]map[string]string
	if err = json.Unmarshal(raw, &expected); err != nil {
		t.Fatal(err)
	}
	if len(runtimeBusinessRoutes) != len(expected) {
		t.Fatal("business capability count differs from the route contract")
	}
	for capability, route := range runtimeBusinessRoutes {
		if len(route.operations) != len(expected[capability]) {
			t.Errorf("%s operations differ from the route contract", capability)
		}
		for _, operation := range route.operations {
			// The host splits relay queries between .queries and .reads.
			// Body pages share .reads locally and have their own relay pool.
			var pool string
			switch runtimeJournalFor(capability, operation) {
			case runtimeSendJournal:
				pool = "mutation"
			case runtimeOutputReads:
				pool = "output"
			case runtimeSessionWrites:
				pool = "session_send"
			case runtimeSessionReads:
				pool = "sessions"
			case runtimeDirectoryJournal:
				pool = "directory"
			case runtimeReadJournal:
				if capability == runtimeBodyCapability {
					pool = "body"
				} else {
					pool = "query"
				}
			case runtimeQueryJournal:
				pool = "query"
			}
			// Encrypted file frames use separate relay quotas but only need
			// the same short-lived replay fences on the host.
			if capability == runtimeAgentWorkspace && (operation == "upload" && pool == "session_send" || operation == "download" && pool == "sessions") {
				pool = operation
			}
			if want := expected[capability][operation]; pool == "" || pool != want {
				t.Errorf("%s %s uses %q, want %q", capability, operation, pool, want)
			}
			delete(expected[capability], operation)
		}
	}
}

func TestRuntimeBusinessIndependentWireVector(t *testing.T) {
	for _, file := range []string{"runtime-business-v1.json", "runtime-status-v1.json", "runtime-doctor-v1.json", "runtime-notification-source-v1.json", "runtime-agent-interaction-v3.json", "runtime-quick-execute-v1.json", "runtime-quick-submit-v2.json", "runtime-quick-page-v1.json", "runtime-notification-delivery-v1.json"} {
		t.Run(file, func(t *testing.T) { checkRuntimeBusinessVector(t, file) })
	}
}

func checkRuntimeBusinessVector(t *testing.T, file string) {
	t.Helper()
	raw, err := os.ReadFile(testdataDir + "/" + file)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Key              string `json:"key_base64"`
		Origin           string
		RequestPlaintext string `json:"request_plaintext"`
		ReceiptPlaintext string `json:"receipt_plaintext"`
		RequestAAD       string `json:"request_aad_base64"`
		ReceiptAAD       string `json:"receipt_aad_base64"`
		Request          runtimeBusinessEnvelope
		Receipt          runtimeBusinessEnvelope
	}
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if file != "runtime-business-v1.json" {
		original, err := os.ReadFile(testdataDir + "/runtime-business-v1.json")
		if err != nil {
			t.Fatal(err)
		}
		var base struct {
			Key string `json:"key_base64"`
		}
		if err := json.Unmarshal(original, &base); err != nil {
			t.Fatal(err)
		}
		v.Key = base.Key
	}
	key, err := decode64(v.Key, 32)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		e          runtimeBusinessEnvelope
		plain, aad string
	}{{v.Request, v.RequestPlaintext, v.RequestAAD}, {v.Receipt, v.ReceiptPlaintext, v.ReceiptAAD}} {
		opened, err := openRuntimeBusiness(key, v.Origin, tc.e)
		if err != nil || string(opened) != tc.plain {
			t.Fatal("independent AES-GCM vector mismatch", err)
		}
		nonce, _ := base64.RawURLEncoding.DecodeString(tc.e.Nonce)
		sealed, err := sealRuntimeBusiness(key, v.Origin, tc.e, []byte(tc.plain), nonce)
		if err != nil || sealed != tc.e {
			t.Fatal("ciphertext differs from independent implementation", err)
		}
		aad, _, err := tc.e.aad(v.Origin)
		if err != nil || base64.StdEncoding.EncodeToString(aad) != tc.aad {
			t.Fatal("AAD differs", err)
		}
	}
	for _, mutate := range []func(*runtimeBusinessEnvelope){
		func(e *runtimeBusinessEnvelope) { e.Type = "business_receipt" },
		func(e *runtimeBusinessEnvelope) { e.V++ },
		func(e *runtimeBusinessEnvelope) { e.PairID += "x" },
		func(e *runtimeBusinessEnvelope) { e.InstallationID += "x" },
		func(e *runtimeBusinessEnvelope) { e.RuntimeID = newRuntimeUUID() },
		func(e *runtimeBusinessEnvelope) { e.RequestID = newRuntimeUUID() },
		func(e *runtimeBusinessEnvelope) { e.RunEpoch = newRuntimeUUID() },
		func(e *runtimeBusinessEnvelope) { e.CredentialGeneration++ },
		func(e *runtimeBusinessEnvelope) { e.GrantGeneration++ },
		func(e *runtimeBusinessEnvelope) { e.StopGeneration++ },
		func(e *runtimeBusinessEnvelope) { e.Capability = "agent.append/v2" },
		func(e *runtimeBusinessEnvelope) { e.Operation = "inspect" },
		func(e *runtimeBusinessEnvelope) { e.IssuedAt-- },
		func(e *runtimeBusinessEnvelope) { e.Deadline-- },
		func(e *runtimeBusinessEnvelope) { e.Nonce = strings.Repeat("A", 16) },
		func(e *runtimeBusinessEnvelope) { e.Ciphertext += "=" },
	} {
		e := v.Request
		mutate(&e)
		if _, err := openRuntimeBusiness(key, v.Origin, e); err == nil {
			t.Fatal("modified routing identity accepted")
		}
	}
	if _, err = openRuntimeBusiness(key, "https://other.invalid", v.Request); err == nil {
		t.Fatal("cross-origin ciphertext accepted")
	}
}

func businessRuntimeFixture(t *testing.T, fx replyFixture, capabilities []string) runtimeRecord {
	t.Helper()
	p := fx.pairs[0]
	q := runtimeRequest{V: 1, APIURL: p.APIURL, InstallationID: p.InstallationID}
	if _, err := manageRuntime(t.Context(), fx.s, "status", q, false); err != nil {
		t.Fatal(err)
	}
	r, err := readRuntimeRecord(fx.s, digest(p.APIURL))
	if err != nil {
		t.Fatal(err)
	}
	r.Epoch = newRuntimeUUID()
	for _, p := range fx.pairs {
		r.Grants[p.PairID] = runtimeGrant{Generation: 1, OperationID: newRuntimeUUID(), KeyDigest: digest(p.EncryptionKey), Capabilities: capabilities}
	}
	if err = saveRuntimeRecord(fx.s, digest(p.APIURL), r); err != nil {
		t.Fatal(err)
	}
	base := fx.api.Client.Transport
	fx.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasPrefix(req.URL.Path, "/runtime/v1/connect/"+r.ID+"/grants/") {
			pair := strings.TrimPrefix(req.URL.Path, "/runtime/v1/connect/"+r.ID+"/grants/")
			if req.Header.Get("Authorization") != "Bearer "+r.Connector {
				t.Error("business grant check did not use connector authority")
			}
			grant := r.Grants[pair]
			raw, _ := json.Marshal(map[string]any{"pair_id": pair, "runtime_id": r.ID, "installation_id": r.Installation,
				"credential_generation": r.CredentialGeneration, "grant_generation": grant.Generation, "enabled": true, "capabilities": grant.Capabilities})
			return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(raw))}, nil
		}
		return base.RoundTrip(req)
	})
	return r
}

func businessRequestFixture(t *testing.T, r runtimeRecord, p Pair, capability, operation string, f replyFrame) runtimeBusinessEnvelope {
	t.Helper()
	key, _ := decode64(p.EncryptionKey, 32)
	f.Proof, _ = replyMAC(key, operation, f)
	raw, err := json.Marshal(runtimeBusinessRequest{Capability: capability, Operation: operation, Frame: f})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	e := runtimeBusinessEnvelope{Type: "business_request", V: 1, RuntimeID: r.ID, InstallationID: r.Installation,
		PairID: p.PairID, RequestID: newRuntimeUUID(), CredentialGeneration: r.CredentialGeneration,
		GrantGeneration: r.Grants[p.PairID].Generation, RunEpoch: r.Epoch, StopGeneration: r.Generation,
		Capability: capability, Operation: operation, IssuedAt: now - 5, Deadline: now + 25}
	e, err = sealRuntimeBusiness(key, r.APIURL, e, raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func businessResultFixture(t *testing.T, p Pair, receipt *runtimeBusinessEnvelope) (runtimeBusinessReply, replyResult) {
	t.Helper()
	if receipt == nil {
		t.Fatal("missing authenticated receipt")
	}
	key, _ := decode64(p.EncryptionKey, 32)
	raw, err := openRuntimeBusiness(key, p.APIURL, *receipt)
	var result runtimeBusinessReply
	var block []byte
	if err == nil && receipt.Operation == "download" && len(raw) > 0 && raw[0] == 0 {
		raw, block, err = splitWorkspaceBinary(raw)
	}
	if err != nil || decodeQuickResultObject(raw, &result) != nil {
		t.Fatal("unreadable business receipt", err)
	}
	if receipt.Operation == "download" && result.OK {
		var r workspaceReceipt
		if json.Unmarshal(result.Result, &r) != nil || r.Data != "" || (r.State == "completed") != (len(block) > 0) {
			t.Fatal("invalid binary download")
		}
		r.Data = base64.StdEncoding.EncodeToString(block)
		result.Result, _ = json.Marshal(r)
	}
	var native replyResult
	if result.OK && json.Unmarshal(result.Result, &native) != nil {
		t.Fatal("invalid original native receipt")
	}
	return result, native
}

func callBusinessFixture(t *testing.T, fx replyFixture, r runtimeRecord, e runtimeBusinessEnvelope) (*runtimeBusinessEnvelope, runtimeBusinessReply, replyResult) {
	t.Helper()
	raw, _ := json.Marshal(e)
	receipt, err := handleRuntimeBusiness(t.Context(), fx.s, digest(r.APIURL), r, fx.api, raw)
	if err != nil {
		t.Fatal(err)
	}
	var p Pair
	for _, pair := range fx.pairs {
		if pair.PairID == e.PairID {
			p = pair
		}
	}
	result, native := businessResultFixture(t, p, receipt)
	return receipt, result, native
}

func TestRuntimeBusinessGrantAndTypedBoundary(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, nil)
	p := fx.pairs[0]
	e := businessRequestFixture(t, r, p, "agent.reply/v1", "inspect", fx.frames[0])
	_, result, _ := callBusinessFixture(t, fx, r, e)
	if result.OK || result.Error != "runtime_capability_not_authorized" {
		t.Fatal("presence grant became business permission", result)
	}
	g := r.Grants[p.PairID]
	g.Capabilities = []string{"agent.reply/v1"}
	r.Grants[p.PairID] = g
	if err := saveRuntimeRecord(fx.s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	_, result, native := callBusinessFixture(t, fx, r, e)
	if !result.OK || native.State != "eligible" {
		t.Fatal(result, native)
	}
	key, _ := decode64(p.EncryptionKey, 32)
	raw, _ := openRuntimeBusiness(key, p.APIURL, e)
	var q runtimeBusinessRequest
	_ = json.Unmarshal(raw, &q)
	for _, op := range []string{"configure", "reopen", "host", "navigation-confirm", "latest", "authorize"} {
		q.Operation = op
		body, _ := json.Marshal(q)
		if _, err := parseRuntimeBusinessRequest(body, e, p); err == nil {
			t.Fatal("exposed non-allowlisted operation", op)
		}
	}
	q.Operation = "inspect"
	q.Capability = "agent.append/v2"
	body, _ := json.Marshal(q)
	if _, err := parseRuntimeBusinessRequest(body, e, p); err == nil {
		t.Fatal("capability substitution accepted")
	}
	for _, invalid := range []string{
		strings.TrimSuffix(string(raw), "}") + `,"command":"arbitrary"}`,
		strings.TrimSuffix(string(raw), "}") + `,"operation":"send"}`,
		strings.Replace(string(raw), `"expires_at"`, `"Expires_At"`, 1),
	} {
		if _, err := parseRuntimeBusinessRequest([]byte(invalid), e, p); err == nil {
			t.Fatal("unknown or duplicate field accepted")
		}
	}
	outer, _ := json.Marshal(e)
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(outer, &fields)
	for _, value := range []json.RawMessage{nil, json.RawMessage("null")} {
		if value == nil {
			delete(fields, "stop_generation")
		} else {
			fields["stop_generation"] = value
		}
		malformed, _ := json.Marshal(fields)
		if _, err := handleRuntimeBusiness(t.Context(), fx.s, digest(r.APIURL), r, fx.api, malformed); err == nil {
			t.Fatal("missing or null required envelope field accepted")
		}
	}
}

func TestRuntimeBusinessEnrollmentRequiresIndependentGeneration(t *testing.T) {
	s, q, initial := runtimeFixture(t, "https://fixture.invalid")
	p := testPair(q.InstallationID, q.APIURL)
	if err := s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	q.PairID, q.OperationID, q.GrantGeneration, q.Generation = p.PairID, newRuntimeUUID(), 1, &initial.Generation
	enroll := func(q runtimeRequest) (runtimeStatus, error) {
		value, err := runtimeCommand(t.Context(), s, []string{"enroll", "--stdin-frame", "--json"}, bytes.NewReader(framed(q)))
		if err != nil {
			return runtimeStatus{}, err
		}
		return value.(runtimeStatus), nil
	}
	presence, err := enroll(q)
	if err != nil || len(presence.Capabilities) != 0 {
		t.Fatal("legacy enrollment acquired business capabilities", presence, err)
	}
	q.Capabilities = runtimeBusinessCapabilities
	if _, err = enroll(q); err == nil {
		t.Fatal("same enrollment silently expanded authorization")
	}
	q.GrantGeneration, q.OperationID, q.Generation = 2, newRuntimeUUID(), &presence.Generation
	business, err := enroll(q)
	if err != nil || !reflect.DeepEqual(business.Capabilities, runtimeBusinessCapabilities) {
		t.Fatal("explicit business enrollment failed", business, err)
	}
	retry, err := enroll(q)
	if err != nil || retry.Generation != business.Generation {
		t.Fatal("identical business enrollment was not idempotent", err)
	}
	q.Capabilities = nil
	q.GrantGeneration, q.OperationID, q.Generation = 3, newRuntimeUUID(), &business.Generation
	downgraded, err := enroll(q)
	r, readErr := readRuntimeRecord(s, digest(q.APIURL))
	if err != nil || readErr != nil || len(downgraded.Capabilities) != 0 || len(r.Grants[p.PairID].Capabilities) != 0 {
		t.Fatal("presence-only re-enrollment retained business rights", err, readErr)
	}
	for _, caps := range [][]string{{"agent.reply/v1", "agent.reply/v1"}, {"agent.reply/v1", "agent.append/v2"}, {"arbitrary.exec/v1"}} {
		q.Capabilities = caps
		q.GrantGeneration, q.OperationID, q.Generation = 4, newRuntimeUUID(), &downgraded.Generation
		if _, err = enroll(q); err == nil {
			t.Fatal("noncanonical or unknown capability accepted")
		}
	}
}

func TestRuntimeBusinessUpgradePreservesActiveAuthorization(t *testing.T) {
	scopes := []runtimeUpdateScope{{record: runtimeRecord{Grants: map[string]runtimeGrant{"fixture": {Generation: 1}}}}}
	if !runtimeBusinessUpgradeCompatible(scopes, nil, nil) {
		t.Fatal("presence-only scope lost legacy upgrade compatibility")
	}
	scopes[0].record.Grants["fixture"] = runtimeGrant{Generation: 2, Capabilities: runtimeBusinessCapabilities}
	if runtimeBusinessUpgradeCompatible(scopes, nil, runtimeBusinessCapabilities) ||
		runtimeBusinessUpgradeCompatible(scopes, []int{1}, []string{"agent.reply/v1"}) {
		t.Fatal("active business grant accepted an incompatible replacement")
	}
	if !runtimeBusinessUpgradeCompatible(scopes, []int{1}, runtimeBusinessCapabilities) {
		t.Fatal("compatible candidate was rejected")
	}
}

// The native owner has already been verified at this boundary. The independent
// Codex socket tests cover that I/O; this test covers the shared durable claim
// and an encrypted query of its authoritative receipt without opening a socket.
func TestRuntimeBusinessAppendClaimGateAndStatus(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	p := fx.pairs[0]
	ctx := t.Context()
	now := time.Now().Unix()
	rt := codexRuntimeSource{Installation: p.InstallationID, Home: t.TempDir(), Socket: "/fixture/socket", UID: os.Geteuid(), PeerPID: 22, PeerBirth: "birth"}
	source, err := registerAppendSource(fx.s, rt, appendThreadFixture, appendTurnFixture, now, now)
	if err != nil {
		t.Fatal(err)
	}
	db, err := loadAppendStore(fx.s)
	if err != nil {
		t.Fatal(err)
	}
	f := fx.frames[0]
	f.V, f.Agent, f.Mode, f.Expires = 2, "codex", appendMode, now+30
	db.Sources[source].Participants[p.PairID] = appendParticipant{Origin: p.APIURL, Event: f.Event, Envelope: f.Envelope}
	if err = db.save(fx.s); err != nil {
		t.Fatal(err)
	}
	cfg := replyTestConfig(p, 3, 0, true)
	cfg.V, cfg.Mode, cfg.Agent = 2, appendMode, "codex"
	key, _ := decode64(p.EncryptionKey, 32)
	cfg.Proof, _ = cfg.mac(key)
	if _, err = replyConfiguration(ctx, fx.s, fx.api, "configure", bytes.NewReader(interactionFrameBytes(cfg))); err != nil {
		t.Fatal(err)
	}
	unlock, err := fx.s.lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	inspected, _, err := prepareAppend(ctx, fx.s, p, "inspect", f, interactionTestGrant(p), rt, replyResult{SourceID: source})
	unlock()
	if err != nil || inspected.State != "eligible" {
		t.Fatal(inspected, err)
	}
	f.SourceID, f.Lease, f.PolicyGeneration, f.ActivationRevision = source, inspected.Lease, inspected.Generation, inspected.ActivationRevision
	f.Action, f.DecisionID, f.ClientID, f.Text = "send", randomID(), randomID(), "原样 Codex 🙂\n"
	f.ResponseDigest = digest(f.Text)
	e := businessRequestFixture(t, r, p, "agent.append/v2", "send", f)
	gate := &runtimeBusinessGate{Key: digest(p.APIURL), Envelope: e, Capability: e.Capability, Pair: p}
	runtimeCtx := context.WithValue(ctx, runtimeBusinessContextKey{}, gate)
	claim := func(want string) {
		t.Helper()
		unlock, err := fx.s.lock(ctx)
		if err != nil {
			t.Fatal(err)
		}
		_, claimed, err := prepareAppend(runtimeCtx, fx.s, p, "send", f, interactionTestGrant(p), rt, replyResult{SourceID: source})
		unlock()
		if err == nil || err.Error() != want || claimed {
			t.Fatal("invalid Runtime authorization crossed append claim", claimed, err)
		}
		db, err := loadAppendStore(fx.s)
		if err != nil || db.Sources[source].Decision != nil {
			t.Fatal("rejected Runtime request left a native claim", err)
		}
	}
	claim("runtime_cloud_grant_unconfirmed")
	if err = refreshRuntimeBusinessGrant(runtimeCtx, fx.s, fx.api); err != nil {
		t.Fatal(err)
	}
	stopped := r
	stopped.ManualStop = true
	if err = saveRuntimeRecord(fx.s, gate.Key, stopped); err != nil {
		t.Fatal(err)
	}
	claim("runtime_epoch_changed")
	if err = saveRuntimeRecord(fx.s, gate.Key, r); err != nil {
		t.Fatal(err)
	}
	gate.CloudChecked = time.Now().Add(-3 * time.Second)
	claim("runtime_cloud_grant_unconfirmed")
	if err = refreshRuntimeBusinessGrant(runtimeCtx, fx.s, fx.api); err != nil {
		t.Fatal(err)
	}
	unlock, err = fx.s.lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	native, claimed, err := prepareAppend(runtimeCtx, fx.s, p, "send", f, interactionTestGrant(p), rt, replyResult{SourceID: source})
	unlock()
	if err != nil || !claimed || native.State != "delivery_unknown" {
		t.Fatal("valid Runtime append did not share native durable claim", native, claimed, err)
	}
	// A native admission is persisted before the transport receives its result.
	// A fresh encrypted status must recover that same original Decision.
	f.Text = ""
	if _, err = updateAppendEvidence(ctx, fx.s, p, f, native, "admitted", "fixture-queue", "", true); err != nil {
		t.Fatal(err)
	}
	status := businessRequestFixture(t, r, p, "agent.append/v2", "status", f)
	_, reply, got := callBusinessFixture(t, fx, r, status)
	if !reply.OK || got.State != "admitted" || got.Decision != f.DecisionID || got.ClientID != f.ClientID || !got.AckConfirmed {
		t.Fatal("Runtime append status lost native receipt", reply, got)
	}
	ssh, err := replyRequest(ctx, fx.s, fx.api, p, "status", f)
	if err != nil || ssh.State != got.State || ssh.ClientID != got.ClientID || ssh.QueueID != got.QueueID {
		t.Fatal("framed SSH status lost the append receipt", ssh.State, err)
	}
	r.Epoch, r.Generation = newRuntimeUUID(), r.Generation+1
	if err := saveRuntimeRecord(fx.s, gate.Key, r); err != nil {
		t.Fatal(err)
	}
	f.Nonce = randomID()
	fresh := businessRequestFixture(t, r, p, "agent.append/v2", "status", f)
	receipt := readBusinessWebSocket(t, fx, r, fresh)
	reply, got = businessResultFixture(t, p, &receipt)
	if fresh.RequestID == status.RequestID || receipt.RequestID != fresh.RequestID || !reply.OK ||
		got.State != ssh.State || got.Decision != f.DecisionID || got.Digest != f.ResponseDigest ||
		got.ClientID != ssh.ClientID || got.QueueID != ssh.QueueID || !got.AckConfirmed {
		t.Fatal("new epoch's status query lost the original append decision", got.State, reply.Error)
	}
}

func TestRuntimeBusinessSharesSourceClaimAndRecoversLostReceipt(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	p := fx.pairs[0]
	f := replySendFrame(fx.frames[0], fx.record, "  原样回复🙂\n$(literal only)  ")
	e := businessRequestFixture(t, r, p, "agent.reply/v1", "send", f)
	first, result, native := callBusinessFixture(t, fx, r, e)
	if !result.OK || native.State != "decision_recorded" || native.Decision != f.DecisionID {
		t.Fatal(result, native)
	}
	// Pretend the WSS response was lost. The identical ciphertext is a cached
	// response, never a second handler dispatch or a new source claim.
	again, _, _ := callBusinessFixture(t, fx, r, e)
	if *again != *first {
		t.Fatal("duplicate request did not return the exact persisted ciphertext")
	}
	other := replySendFrame(fx.frames[1], fx.record, "competing SSH decision")
	ssh, err := replyRequest(t.Context(), fx.s, fx.api, fx.pairs[1], "send", other)
	if err != nil || ssh.State != "other_decision" || ssh.Decision != "" {
		t.Fatal("SSH did not share the cloud source claim", ssh, err)
	}
	f.Text = ""
	ssh, err = replyRequest(t.Context(), fx.s, fx.api, p, "status", f)
	if err != nil || ssh.State != "decision_recorded" || ssh.Decision != f.DecisionID {
		t.Fatal("lost cloud receipt not recoverable through SSH status", ssh, err)
	}
	saved, err := readReply(fx.s, fx.record.SourceID)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := fx.s.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out, err := claimReplyLocked(fx.s, saved, p, interactionTestGrant(p))
	unlock()
	if err != nil || out.(map[string]any)["text"] != "  原样回复🙂\n$(literal only)  " {
		t.Fatal("native handler changed bytes", err)
	}
	if _, err := claimReplyLocked(fx.s, saved, p, interactionTestGrant(p)); err == nil {
		t.Fatal("native claim was repeated")
	}
	journal, err := os.ReadFile(runtimeBusinessJournalPath(fx.s, digest(r.APIURL), runtimeSendJournal))
	if err != nil || bytes.Contains(journal, []byte("原样回复")) || bytes.Contains(journal, []byte(f.DecisionID)) {
		t.Fatal("transport journal contains business plaintext", err)
	}
}

func TestRuntimeBusinessConcurrentSSHClaim(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	f := replySendFrame(fx.frames[0], fx.record, "cloud")
	e := businessRequestFixture(t, r, fx.pairs[0], "agent.reply/v1", "send", f)
	// Both participants have seen the source unclaimed before either can
	// complete its policy read and take the native source lock.
	waiting := make(chan struct{}, 2)
	release := make(chan struct{})
	base := fx.api.Client.Transport
	fx.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/interaction-capabilities") {
			waiting <- struct{}{}
			select {
			case <-release:
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		}
		return base.RoundTrip(req)
	})
	var states [2]string
	var wg sync.WaitGroup
	wg.Go(func() {
		receipt := readBusinessWebSocket(t, fx, r, e)
		v, n := businessResultFixture(t, fx.pairs[0], &receipt)
		if !v.OK {
			t.Error(v)
		}
		states[0] = n.State
	})
	wg.Go(func() {
		q := replySendFrame(fx.frames[1], fx.record, "ssh")
		n, err := replyRequest(t.Context(), fx.s, fx.api, fx.pairs[1], "send", q)
		if err != nil {
			t.Error(err)
		}
		states[1] = n.State
	})
	timer := time.NewTimer(6 * time.Second)
	defer timer.Stop()
	for range 2 {
		select {
		case <-waiting:
		case <-timer.C:
			close(release)
			wg.Wait()
			t.Fatal("both transports did not reach the policy check")
		}
	}
	close(release)
	wg.Wait()
	if !reflect.DeepEqual(states[:], []string{"decision_recorded", "other_decision"}) &&
		!reflect.DeepEqual(states[:], []string{"other_decision", "decision_recorded"}) {
		t.Fatal("cross-transport source did not have exactly one winner", states)
	}
}

func TestRuntimeBusinessStopBeforeClaim(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	f := replySendFrame(fx.frames[0], fx.record, "must not be claimed")
	e := businessRequestFixture(t, r, fx.pairs[0], "agent.reply/v1", "send", f)
	entered, release := make(chan struct{}), make(chan struct{})
	base := fx.api.Client.Transport
	var once sync.Once
	fx.api.Client = &http.Client{Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/interaction-capabilities") {
			once.Do(func() { close(entered) })
			<-release
		}
		return base.RoundTrip(req)
	})}
	raw, _ := json.Marshal(e)
	finished := make(chan *runtimeBusinessEnvelope, 1)
	go func() {
		out, err := handleRuntimeBusiness(t.Context(), fx.s, digest(r.APIURL), r, fx.api, raw)
		if err != nil {
			t.Error(err)
		}
		finished <- out
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("handler did not reach authorization request")
	}
	q := runtimeRequest{V: 1, APIURL: r.APIURL, InstallationID: r.Installation}
	if _, err := manageRuntime(t.Context(), fx.s, "stop", q, true); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	receipt := <-finished
	result, _ := businessResultFixture(t, fx.pairs[0], receipt)
	saved, err := readReply(fx.s, fx.record.SourceID)
	if err != nil || result.OK || result.Error != "runtime_epoch_changed" || saved.Frame != nil {
		t.Fatal("stop did not linearize before claim", result, err)
	}
}

func TestRuntimeBusinessEnvelopeExpiryAndConflict(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	p := fx.pairs[0]
	e := businessRequestFixture(t, r, p, "agent.reply/v1", "inspect", fx.frames[0])
	key, _ := decode64(p.EncryptionKey, 32)
	plain, _ := openRuntimeBusiness(key, p.APIURL, e)
	for _, tc := range []struct {
		issued, deadline int64
		reason           string
	}{
		{time.Now().Unix() + 10, time.Now().Unix() + 40, "runtime_clock_skew"},
		{time.Now().Unix() - 30, time.Now().Unix(), "runtime_request_expired"},
	} {
		q := e
		q.IssuedAt, q.Deadline = tc.issued, tc.deadline
		q, _ = sealRuntimeBusiness(key, p.APIURL, q, plain, nil)
		_, result, _ := callBusinessFixture(t, fx, r, q)
		if result.Error != tc.reason {
			t.Fatal(tc.reason, result)
		}
	}
	_, result, _ := callBusinessFixture(t, fx, r, e)
	if !result.OK {
		t.Fatal(result)
	}
	changed, _ := sealRuntimeBusiness(key, p.APIURL, e, plain, nil)
	_, result, _ = callBusinessFixture(t, fx, r, changed)
	if result.Error != "runtime_request_conflict" {
		t.Fatal("request ID allowed new ciphertext", result)
	}
}

func TestRuntimeBusinessGrantReadRecovery(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	p := fx.pairs[0]
	e := businessRequestFixture(t, r, p, "agent.reply/v1", "send", fx.frames[0])
	for _, tc := range []struct {
		name      string
		wantCalls int
		wantError string
	}{
		{"timeout then fresh", 2, ""},
		{"rate limited", 2, ""},
		{"long cooldown", 1, "runtime_cloud_grant_unavailable"},
		{"repeated timeout", 2, "runtime_cloud_grant_unavailable"},
		{"revoked during retry", 2, "runtime_cloud_grant_unconfirmed"},
		{"stopped before retry", 1, "runtime_epoch_changed"},
		{"denied", 1, "runtime_cloud_grant_unconfirmed"},
		{"invalid grant", 1, "runtime_cloud_grant_unconfirmed"},
		{"cancelled", 1, "runtime_cloud_grant_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "stopped before retry" {
				t.Cleanup(func() {
					if err := saveRuntimeRecord(fx.s, digest(p.APIURL), r); err != nil {
						t.Fatal(err)
					}
				})
			}
			synctest.Test(t, func(t *testing.T) {
				gate := &runtimeBusinessGate{Key: digest(p.APIURL), Envelope: e, Capability: e.Capability, Pair: p, CloudChecked: time.Now()}
				ctx, cancel := context.WithTimeout(context.WithValue(t.Context(), runtimeBusinessContextKey{}, gate), 10*time.Second)
				defer cancel()
				start, calls := time.Now(), 0
				var last time.Time
				transport := releaseTransport(func(req *http.Request) (*http.Response, error) {
					calls++
					last = time.Now()
					if req.Method != "GET" || req.URL.Path != "/runtime/v1/connect/"+r.ID+"/grants/"+p.PairID || req.Header.Get("Authorization") != "Bearer "+r.Connector {
						t.Fatal("retry changed original scope")
					}
					if calls == 2 && tc.name != "repeated timeout" && tc.name != "revoked during retry" {
						if tc.name == "rate limited" && time.Since(start) != time.Second {
							t.Fatal("ignored Retry-After")
						}
						time.Sleep(1500 * time.Millisecond)
						return fx.api.Client.Transport.RoundTrip(req)
					}
					w := httptest.NewRecorder()
					switch tc.name {
					case "timeout then fresh", "repeated timeout":
						<-req.Context().Done()
						return nil, req.Context().Err()
					case "rate limited", "long cooldown":
						w.Header().Set("Retry-After", "1")
						if tc.name == "long cooldown" {
							w.Header().Set("Retry-After", "60")
						}
						w.WriteHeader(429)
					case "denied", "revoked during retry":
						if tc.name == "revoked during retry" && calls == 1 {
							w.WriteHeader(503)
						} else {
							w.WriteHeader(403)
							_, _ = w.WriteString(`{"error":"unauthorized"}`)
						}
					case "invalid grant":
						_, _ = w.WriteString(`{}`)
					case "stopped before retry":
						stopped := r
						stopped.ManualStop = true
						if err := saveRuntimeRecord(fx.s, gate.Key, stopped); err != nil {
							t.Fatal(err)
						}
						w.WriteHeader(503)
					case "cancelled":
						cancel()
						return nil, context.Canceled
					}
					return w.Result(), nil
				})
				err := refreshRuntimeBusinessGrant(ctx, fx.s, API{&http.Client{Transport: transport}})
				if calls != tc.wantCalls || (err == nil) != (tc.wantError == "") || err != nil && err.Error() != tc.wantError {
					t.Fatalf("got %d reads, %v", calls, err)
				}
				if err != nil {
					if !gate.CloudChecked.IsZero() {
						t.Fatal("failed recheck kept previous snapshot")
					}
					return
				}
				if !gate.CloudChecked.Equal(last) || !gate.cloudGrantFresh() {
					t.Fatal("grant must date from the successful GET start")
				}
				time.Sleep(501 * time.Millisecond)
				if gate.cloudGrantFresh() {
					t.Fatal("grant window extended past two seconds")
				}
			})
		})
	}
}

func TestRuntimeBusinessCloudRevocationBeforeLocalSync(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	p := fx.pairs[0]
	f := replySendFrame(fx.frames[0], fx.record, "must remain unclaimed after cloud revoke")
	e := businessRequestFixture(t, r, p, "agent.reply/v1", "send", f)
	base := fx.api.Client.Transport
	fx.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/grants/") {
			// Local grant is intentionally still enabled: the App revoked at
			// the relay first while its SSH reconciliation is unavailable.
			return &http.Response{StatusCode: 403, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		}
		return base.RoundTrip(req)
	})
	_, result, _ := callBusinessFixture(t, fx, r, e)
	saved, err := readReply(fx.s, fx.record.SourceID)
	if err != nil || result.OK || result.Error != "runtime_cloud_grant_unconfirmed" || saved.Frame != nil {
		t.Fatal("cloud revocation was bypassed by stale local consent", result, err)
	}
}

func TestRuntimeQueryCapacityLeavesSendResponsibilityAvailable(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	key, now := digest(r.APIURL), time.Now().Unix()
	p := fx.pairs[0]
	query := businessRequestFixture(t, r, p, "agent.reply/v1", "inspect", fx.frames[0])
	_, result, _ := callBusinessFixture(t, fx, r, query)
	if !result.OK {
		t.Fatal(result)
	}
	j, err := loadRuntimeBusinessJournal(fx.s, key, runtimeQueryJournal, now)
	if err != nil || len(j.Attempts) != 1 {
		t.Fatal("missing short-term query", err)
	}
	for i := 1; i < runtimeQueryJournal.rowLimit(); i++ {
		j.Attempts[digest(strconv.Itoa(i))] = runtimeBusinessAttempt{Digest: digest("query"), Recorded: now}
	}
	if err := saveRuntimeBusinessJournal(fx.s, key, runtimeQueryJournal, j); err != nil {
		t.Fatal(err)
	}
	query = businessRequestFixture(t, r, p, "agent.reply/v1", "inspect", fx.frames[0])
	_, result, _ = callBusinessFixture(t, fx, r, query)
	if result.OK || result.Error != "runtime_journal_capacity" {
		t.Fatal(result)
	}
	f := replySendFrame(fx.frames[0], fx.record, "fresh send")
	send := businessRequestFixture(t, r, p, "agent.reply/v1", "send", f)
	first, result, _ := callBusinessFixture(t, fx, r, send)
	if !result.OK {
		t.Fatal(result)
	}
	expires := time.Now().Unix() + 600
	if _, err := compactRuntimeJournal(t.Context(), fx.s, key, expires); err != nil {
		t.Fatal(err)
	}
	j, err = loadRuntimeBusinessJournal(fx.s, key, runtimeQueryJournal, expires)
	if err != nil || len(j.Attempts) != 0 {
		t.Fatal("query capacity not reclaimed", err)
	}
	j, err = loadRuntimeBusinessJournal(fx.s, key, runtimeSendJournal, expires)
	if err != nil || len(j.Attempts) != 1 {
		t.Fatal("send claim not retained", err)
	}
	// A fresh handler reads the on-disk tombstone even after its receipt expired.
	_, result, _ = callBusinessFixture(t, fx, r, send)
	if first == nil || result.Error != "runtime_delivery_unknown" {
		t.Fatal(result)
	}
}

func TestRuntimeReadCapacityPreservesDecisionQueriesAndOldReceipts(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	key, now := digest(r.APIURL), time.Now().Unix()
	p := fx.pairs[0]
	query := businessRequestFixture(t, r, p, "agent.reply/v1", "inspect", fx.frames[0])
	typed := query
	typed.Capability, typed.Operation, typed.RequestID = runtimeStatusCapability, "status", newRuntimeUUID()
	pairKey, _ := decode64(p.EncryptionKey, 32)
	status := func(id string) runtimeBusinessEnvelope {
		t.Helper()
		typed.RequestID = id
		raw := []byte(`{"capability":"runtime.status/v1","operation":"status","frame":{"v":1}}`)
		e, err := sealRuntimeBusiness(pairKey, r.APIURL, typed, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	first := status(newRuntimeUUID())
	firstReceipt, result, _ := callBusinessFixture(t, fx, r, first)
	if !result.OK {
		t.Fatal(result)
	}
	reads, err := loadRuntimeBusinessJournal(fx.s, key, runtimeReadJournal, now)
	if err != nil || len(reads.Attempts) != 1 {
		t.Fatal("missing isolated read", err)
	}
	// Move the first receipt into the older shared query journal. Retrying
	// an earlier build's request must find its original ciphertext and nonce.
	if err = saveRuntimeBusinessJournal(fx.s, key, runtimeQueryJournal, reads); err != nil {
		t.Fatal(err)
	}
	reads.Attempts = map[string]runtimeBusinessAttempt{}
	for i := range runtimeReadJournal.rowLimit() {
		reads.Attempts[digest(strconv.Itoa(i))] = runtimeBusinessAttempt{Digest: digest("page"), Recorded: now}
	}
	if err = saveRuntimeBusinessJournal(fx.s, key, runtimeReadJournal, reads); err != nil {
		t.Fatal(err)
	}
	if got, res, _ := callBusinessFixture(t, fx, r, first); !res.OK || *got != *firstReceipt {
		t.Fatal("lost legacy receipt", res)
	}
	if _, res, _ := callBusinessFixture(t, fx, r, status(newRuntimeUUID())); res.Error != "runtime_journal_capacity" {
		t.Fatal("read budget bypass", res)
	}
	if _, res, _ := callBusinessFixture(t, fx, r, query); !res.OK {
		t.Fatal("read pressure blocked native inspect", res)
	}
	if _, res, _ := callBusinessFixture(t, fx, r, status(query.RequestID)); res.Error != "runtime_request_conflict" {
		t.Fatal("ID reused across pools", res)
	}
	if _, err := compactRuntimeJournal(t.Context(), fx.s, key, now+600); err != nil {
		t.Fatal(err)
	}
	reads, err = loadRuntimeBusinessJournal(fx.s, key, runtimeReadJournal, now)
	if err != nil || len(reads.Attempts) != 0 {
		t.Fatal("read pool not compacted", err)
	}
	plan := uninstallInventory{uninstallPlan: uninstallPlan{Mode: "purge"}, remove: map[string]string{}}
	if err := plan.scanRuntimes(t.Context(), fx.s); err != nil || !reflect.DeepEqual(plan.Blockers, []string{"pair_revocation_required"}) || plan.remove[runtimeBusinessJournalPath(fx.s, key, runtimeReadJournal)] == "" {
		t.Fatal("purge did not recognize the owned read journal", plan.Blockers, err)
	}
}

func TestRuntimeBusinessJournalBoundsAndRetention(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	key := digest(r.APIURL)
	now := time.Now().Unix()
	j := runtimeBusinessJournal{V: 1, Attempts: map[string]runtimeBusinessAttempt{
		digest("old"):  {Digest: digest("old-cipher"), Recorded: now - 86400},
		digest("keep"): {Digest: digest("keep-cipher"), Recorded: now - 600, Receipt: &runtimeBusinessEnvelope{Type: "business_receipt"}},
	}}
	if err := saveRuntimeBusinessJournal(fx.s, key, runtimeSendJournal, j); err != nil {
		t.Fatal(err)
	}
	got, err := loadRuntimeBusinessJournal(fx.s, key, runtimeSendJournal, now)
	if err != nil || len(got.Attempts) != 1 || got.Attempts[digest("keep")].Receipt != nil {
		t.Fatal("receipt TTL erased responsibility or retained ciphertext", got, err)
	}
	for i := range runtimeSendJournal.rowLimit() {
		got.Attempts[digest(string(rune(i+1)))] = runtimeBusinessAttempt{Digest: digest("cipher"), Recorded: now}
	}
	if err := saveRuntimeBusinessJournal(fx.s, key, runtimeSendJournal, got); err != nil {
		t.Fatal(err)
	}
	e := businessRequestFixture(t, r, fx.pairs[0], "agent.reply/v1", "inspect", fx.frames[0])
	_, result, _ := callBusinessFixture(t, fx, r, e)
	if result.OK || result.Error != "runtime_journal_unavailable" {
		t.Fatal("overflow did not fail closed", result)
	}
}

func TestRuntimeBusinessWebSocketAndOriginalHandler(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	p := fx.pairs[0]
	e := businessRequestFixture(t, r, p, "agent.reply/v1", "inspect", fx.frames[0])
	// An unknown operation must not terminate the connector for the valid one.
	bad := e
	bad.Operation = "configure"
	receipt := readBusinessWebSocket(t, fx, r, bad, e)
	result, native := businessResultFixture(t, p, &receipt)
	if !result.OK || native.State != "eligible" {
		t.Fatal(result, native)
	}
}

func TestRuntimeBusinessWebSocketRecoversSSHDecisionAfterRestart(t *testing.T) {
	fx := newReplyFixture(t)
	prior := businessRuntimeFixture(t, fx, runtimeBusinessCapabilities)
	p := fx.pairs[0]
	decision := replySendFrame(fx.frames[0], fx.record, "source-bound reply")
	// The framed SSH handler receives the only send. Discard its acknowledgement.
	if _, err := replyRequest(t.Context(), fx.s, fx.api, p, "send", decision); err != nil {
		t.Fatal(err)
	}
	q := runtimeRequest{V: 1, APIURL: p.APIURL, InstallationID: p.InstallationID}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := manageRuntime(ctx, fx.s, "stop", q, true); err != nil {
			t.Error(err)
		}
	})
	started, err := manageRuntime(t.Context(), fx.s, "restart", q, true)
	if err != nil || started.State != "running" || started.Epoch == prior.Epoch {
		t.Fatal(started, err)
	}
	current, err := readRuntimeRecord(fx.s, digest(p.APIURL))
	if err != nil {
		t.Fatal(err)
	}
	decision.Text, decision.Nonce = "", randomID()
	query := businessRequestFixture(t, current, p, "agent.reply/v1", "status", decision)
	raw, err := json.Marshal(query)
	if err != nil {
		t.Fatal(err)
	}
	stale, err := handleRuntimeBusiness(t.Context(), fx.s, digest(p.APIURL), prior, fx.api, raw)
	if err == nil || stale != nil {
		t.Fatal("previous connector issued a receipt for the replacement's epoch", err)
	}
	receipt := readBusinessWebSocket(t, fx, current, query)
	recovered, native := businessResultFixture(t, p, &receipt)
	if !recovered.OK || receipt.RequestID != query.RequestID || receipt.RunEpoch != started.Epoch ||
		native.State != "decision_recorded" || native.Decision != decision.DecisionID || native.Digest != decision.ResponseDigest {
		t.Fatal("new connector lost the original SSH Decision", native.State, recovered.Error)
	}
	journal, err := loadRuntimeBusinessJournal(fx.s, digest(p.APIURL), runtimeSendJournal, time.Now().Unix())
	if err != nil || len(journal.Attempts) != 0 {
		t.Fatal("receipt recovery submitted a relay mutation", err)
	}
}

func readBusinessWebSocket(t *testing.T, fx replyFixture, r runtimeRecord, requests ...runtimeBusinessEnvelope) runtimeBusinessEnvelope {
	t.Helper()
	return readBusinessWebSocketWithHealth(t, fx, r, &runtimeRelayHealth{}, 8*time.Second, requests...)
}

func readBusinessWebSocketWithHealth(t *testing.T, fx replyFixture, r runtimeRecord, health *runtimeRelayHealth, timeout time.Duration, requests ...runtimeBusinessEnvelope) runtimeBusinessEnvelope {
	t.Helper()
	return readBusinessWebSocketFrames(t, fx, r, health, timeout, nil, requests...)
}

type testConnectorGrant struct {
	age    time.Duration
	legacy bool
}

func readBusinessWebSocketFrames(t *testing.T, fx replyFixture, r runtimeRecord, health *runtimeRelayHealth, timeout time.Duration,
	grant *testConnectorGrant, requests ...runtimeBusinessEnvelope) runtimeBusinessEnvelope {
	t.Helper()
	results := make(chan runtimeBusinessEnvelope, 1)
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Header.Get("Authorization") != "Bearer "+r.Connector {
			t.Error("wrong WSS authority")
		}
		echoRelayProtocols(t, w, req)
		if grant != nil {
			if req.Header.Get("X-Mobterm-Read-Grant") != "1" {
				t.Error("missing read grant offer")
			}
			w.Header().Set("X-Mobterm-Read-Grant", "1")
			if !grant.legacy {
				w.Header().Set(runtimeReadGrantTimeHeader, strconv.FormatInt(time.Now().UnixMilli(), 10))
			}
		}
		c, err := websocket.Accept(w, req, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.CloseNow()
		c.SetReadLimit(runtimeBusinessLimit)
		for _, value := range requests {
			raw, _ := json.Marshal(value)
			if grant != nil {
				raw, _ = json.Marshal(map[string]any{"v": 1, "type": "authorized_read", "checked_at_ms": time.Now().Add(-grant.age).UnixMilli(), "request": value})
			}
			if err = c.Write(ctx, websocket.MessageText, raw); err != nil {
				t.Error(err)
				return
			}
		}
		_, raw, err := c.Read(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		var result runtimeBusinessEnvelope
		if err = json.Unmarshal(raw, &result); err != nil {
			t.Error(err)
			return
		}
		results <- result
		<-ctx.Done()
	}))
	defer server.Close()
	// The test HTTP transport sends only the connector route to this local TLS
	// peer; Pair/native identity remains the original fixture throughout.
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
		runtimePresenceConnectionWithAPI(ctx, fx.s, digest(r.APIURL), r, client, map[string]int64{}, health, fx.api)
	}()
	var receipt runtimeBusinessEnvelope
	select {
	case receipt = <-results:
	case <-ctx.Done():
		t.Fatal("business WSS handler did not reply")
	}
	cancel()
	<-done
	return receipt
}

func TestRuntimeReadGrantClock(t *testing.T) {
	start := time.Now()
	for _, tc := range []struct {
		name                string
		skew, outbound, age time.Duration
		reuse               bool
	}{
		{"normal", 0, 100 * time.Millisecond, 250 * time.Millisecond, true},
		{"host behind", time.Second, 50 * time.Millisecond, 2500 * time.Millisecond, false},
		{"slow handshake", time.Second, 800 * time.Millisecond, 1300 * time.Millisecond, false},
		{"within budget", time.Second, 50 * time.Millisecond, 1200 * time.Millisecond, true},
		{"host ahead", -time.Second, 0, 1200 * time.Millisecond, false},
		{"future", time.Second, 0, 10 * time.Millisecond, false},
		{"expired", 0, 0, runtimeGrantWindow, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay := start.Add(tc.outbound + tc.skew)
			clock := runtimeGrantClock{dialStarted: start, relayStarted: time.UnixMilli(relay.UnixMilli())}
			now := start.Add(time.Minute)
			fields := map[string]json.RawMessage{"v": []byte("1"), "type": []byte(`"authorized_read"`), "request": []byte("{}"),
				"checked_at_ms": []byte(strconv.FormatInt(now.Add(tc.skew-tc.age).UnixMilli(), 10))}
			grant, ok := clock.parseRuntimeReadGrant(fields, now)
			if !ok || !grant.at.IsZero() != tc.reuse || tc.reuse && now.Sub(grant.at) < tc.age {
				t.Fatalf("reused=%v, estimated age=%v", !grant.at.IsZero(), now.Sub(grant.at))
			}
		})
	}
}

func TestRuntimeDirectoryReadGrantOnConnector(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, []string{runtimeWorkspaceCapability})
	p := fx.pairs[0]
	tools := listFixture(t)
	if err := fx.s.writeJSON("workspace-tools.json", tools); err != nil {
		t.Fatal(err)
	}
	original := fx.api.Client.Transport
	var calls int
	fx.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		return original.RoundTrip(req)
	})
	for i, tc := range []struct {
		grant *testConnectorGrant
		gets  int
	}{{&testConnectorGrant{}, 0}, {&testConnectorGrant{age: runtimeGrantWindow}, 1},
		{&testConnectorGrant{age: -time.Hour}, 1}, {&testConnectorGrant{legacy: true}, 1}, {nil, 1}} {
		calls = 0
		frame := listFrame("tmux", "herdr", true)
		req := watchRequest(t, r, p, runtimeWorkspaceCapability, "read", frame)
		receipt := readBusinessWebSocketFrames(t, fx, r, &runtimeRelayHealth{}, 8*time.Second, tc.grant, req)
		result, _ := businessResultFixture(t, p, &receipt)
		var page struct {
			Data []byte `json:"data"`
		}
		if !result.OK || json.Unmarshal(result.Result, &page) != nil || len(page.Data) == 0 || calls != tc.gets {
			t.Fatal("directory read", i, "grant GETs", calls, result.Error)
		}
	}

	// Keep the connector operational and time out only the separate HTTPS
	// grant lookup. Both the failure and the page must come back via WSS.
	fx.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		<-req.Context().Done()
		return nil, req.Context().Err()
	})
	for _, negotiated := range []bool{false, true} {
		calls = 0
		req := watchRequest(t, r, p, runtimeWorkspaceCapability, "read", listFrame("tmux", "herdr", true))
		var grant *testConnectorGrant
		if negotiated {
			grant = &testConnectorGrant{}
		}
		receipt := readBusinessWebSocketFrames(t, fx, r, &runtimeRelayHealth{}, 10*time.Second, grant, req)
		result, _ := businessResultFixture(t, p, &receipt)
		if !negotiated {
			if result.OK || result.Error != "runtime_cloud_grant_unavailable" || calls != 2 {
				t.Fatal("unexpected outcome on the legacy connector", result.Error, calls)
			}
		} else if !result.OK || len(result.Result) == 0 || calls != 0 {
			t.Fatal("directory read depended on a second HTTP lookup", result.Error, calls)
		}
	}
}

func TestRuntimeWorkspaceReadGrantScope(t *testing.T) {
	f := newWorkspaceFixture(t)
	r := f.srv.runtime
	f.claudeLog(t, "hello")
	run := func(p Pair, raw []byte, nested []byte) runtimeBusinessReply {
		t.Helper()
		wrapped, _ := json.Marshal(map[string]any{"v": 1, "type": "authorized_read", "request": json.RawMessage(nested),
			"checked_at_ms": time.Now().UnixMilli()})
		var fields map[string]json.RawMessage
		if err := interactionJSON(wrapped, &fields); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		clock := runtimeGrantClock{dialStarted: now.Add(-time.Second), relayStarted: time.UnixMilli(now.Add(-time.Second).UnixMilli())}
		grant, ok := clock.parseRuntimeReadGrant(fields, now)
		if !ok {
			t.Fatal("read grant rejected")
		}
		ctx := context.WithValue(f.ctx, runtimeReadGrantKey{}, grant)
		receipt, err := handleRuntimeBusiness(ctx, f.srv.store, digest(r.APIURL), r, f.api, raw)
		if err != nil {
			t.Fatal(err)
		}
		result, _ := businessResultFixture(t, p, receipt)
		return result
	}
	request := func(p Pair, op string, q workspaceRequestFrame) []byte {
		q.Pair = p.PairID
		req := watchRequest(t, r, p, runtimeAgentWorkspace, op, q)
		raw, _ := json.Marshal(req)
		return raw
	}
	p := f.pair[0]
	first := request(p, "inspect", f.frame("list", nil))
	out := run(p, first, first)
	var list workspaceReceipt
	if !out.OK || json.Unmarshal(out.Result, &list) != nil || len(list.Sessions) != 1 || f.grants.Load() != 0 {
		t.Fatal("read grant missed", out.Error)
	}
	f.denied.Store(true)
	for i, pair := range f.pair {
		other := request(pair, "inspect", f.frame("list", nil))
		if got := run(pair, other, first); got.Error != "runtime_cloud_grant_unconfirmed" || f.grants.Load() != int64(i+1) {
			t.Fatal("grant reused across requests", got.Error)
		}
	}
	write := request(p, "send", f.frame("close", &list.Sessions[0]))
	var refusal workspaceReceipt
	if got := run(p, write, write); !got.OK || json.Unmarshal(got.Result, &refusal) != nil || refusal.State != "failed" ||
		refusal.Error != "runtime_cloud_grant_unconfirmed" || refusal.Session != nil || f.grants.Load() != 3 {
		t.Fatal("write skipped independent grant check", got.Error)
	}
	stopped := r
	stopped.ManualStop = true
	if err := saveRuntimeRecord(f.srv.store, digest(r.APIURL), stopped); err != nil {
		t.Fatal(err)
	}
	last := request(p, "inspect", f.frame("list", nil))
	if got := run(p, last, last); got.Error != "runtime_epoch_changed" {
		t.Fatal("read crossed a manual stop", got.Error)
	}
}

func TestRuntimeJournalReservesRoomForAnotherPair(t *testing.T) {
	const pair = "original-pair"
	j := runtimeBusinessJournal{V: 1, Attempts: map[string]runtimeBusinessAttempt{}}
	for i := range runtimeQueryJournal.rowLimit() * 3 / 4 {
		j.Attempts[digest(strconv.Itoa(i))] = runtimeBusinessAttempt{PairID: pair, Digest: digest("cipher"), Recorded: 1}
	}
	if j.hasRoom(pair, runtimeQueryJournal) || !j.hasRoom("second-pair", runtimeQueryJournal) {
		t.Fatal("row reservations do not isolate Pairs")
	}
	j.Attempts = map[string]runtimeBusinessAttempt{}
	for i := 0; i < 36; i++ {
		// Legacy records with a receipt still identify their owner.
		j.Attempts[digest(strconv.Itoa(i))] = runtimeBusinessAttempt{Digest: digest("cipher"), Recorded: 1,
			Receipt: &runtimeBusinessEnvelope{PairID: pair, Ciphertext: strings.Repeat("a", 175000)}}
	}
	if j.hasRoom(pair, runtimeQueryJournal) || !j.hasRoom("second-pair", runtimeQueryJournal) {
		t.Fatal("byte reservations do not isolate Pairs")
	}
}

func TestRuntimeStatusRequiresExplicitLocalGrantAndEmptyParameters(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, []string{runtimeStatusCapability})
	pair := fx.pairs[0]
	pairKey, err := decode64(pair.EncryptionKey, 32)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	e := runtimeBusinessEnvelope{Type: "business_request", V: 1, RuntimeID: r.ID, InstallationID: r.Installation,
		PairID: pair.PairID, RequestID: newRuntimeUUID(), CredentialGeneration: r.CredentialGeneration,
		GrantGeneration: 1, RunEpoch: r.Epoch, StopGeneration: r.Generation, Capability: runtimeStatusCapability,
		Operation: "status", IssuedAt: now, Deadline: now + 30}
	run := func(frame string) runtimeBusinessReply {
		t.Helper()
		e.RequestID = newRuntimeUUID()
		plain := []byte(`{"capability":"runtime.status/v1","operation":"status","frame":` + frame + `}`)
		request, err := sealRuntimeBusiness(pairKey, r.APIURL, e, plain, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, result, _ := callBusinessFixture(t, fx, r, request)
		return result
	}
	result := run(`{"v":1}`)
	var status map[string]any
	if !result.OK || json.Unmarshal(result.Result, &status) != nil ||
		!reflect.DeepEqual(status, map[string]any{"v": float64(1), "state": "running", "running_version": version}) {
		t.Fatal("unexpected runtime status", result)
	}
	for _, invalid := range []string{`{}`, `{"v":0}`, `{"v":1,"path":"untrusted"}`, `{"v":1,"v":1}`, `{"V":1}`, `null`} {
		if result := run(invalid); result.OK || result.Error != "runtime_business_request_invalid" {
			t.Fatal(invalid, result)
		}
	}
	grant := r.Grants[pair.PairID]
	grant.Capabilities = nil
	r.Grants[pair.PairID] = grant
	if err = saveRuntimeRecord(fx.s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	if result := run(`{"v":1}`); result.OK || result.Error != "runtime_capability_not_authorized" {
		t.Fatal("presence-only Pair read host status", result)
	}
	e.Operation = "send"
	if _, _, err = e.aad(r.APIURL); err == nil {
		t.Fatal("runtime status accepted a mutation")
	}
}

func TestRuntimeRetiredGrantsAreFilteredOnlyOnDisk(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://relay.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	pair := randomID()
	for _, cap := range []string{"agent.interaction/v1", "agent.interaction/v2", "quick.submit/v1"} {
		caps := []string{cap, runtimeStatusCapability}
		if validRuntimeCapabilities(caps) || validRuntimeOperation(cap, "send") {
			t.Fatal("retired route accepted", cap)
		}
		r.Grants[pair] = runtimeGrant{Generation: 5, Capabilities: caps}
		if err := saveRuntimeRecord(s, key, r); err != nil {
			t.Fatal(err)
		}
		loaded, err := readRuntimeRecord(s, key)
		g := loaded.Grants[pair]
		if err != nil || g.Generation != 5 || len(g.Capabilities) != 1 || g.Capabilities[0] != runtimeStatusCapability || loaded.Connector != r.Connector {
			t.Fatal("lost persisted authority", cap, err)
		}
	}
}

func TestRuntimeRejectsRetiredWireVectors(t *testing.T) {
	for _, file := range []string{"runtime-agent-interaction-v1.json", "runtime-agent-interaction-v2.json", "runtime-quick-submit-v1.json"} {
		raw, err := os.ReadFile(testdataDir + "/" + file)
		var v struct {
			Origin  string
			Request runtimeBusinessEnvelope
			Receipt runtimeBusinessEnvelope
		}
		if err != nil || json.Unmarshal(raw, &v) != nil || v.Request.Capability == "" || v.Receipt.Capability != v.Request.Capability {
			t.Fatal("invalid negative vector", file, err)
		}
		for _, e := range []runtimeBusinessEnvelope{v.Request, v.Receipt} {
			if _, _, err := e.aad(v.Origin); err == nil {
				t.Fatal("accepted a retired route", file)
			}
		}
	}
}

func TestRuntimeJournalSustainedAdmissions(t *testing.T) {
	const pair = "fixture-pair"
	now := time.Now().Unix()
	for _, tc := range []struct {
		kind runtimeJournalKind
		rows int
		age  int64
	}{
		{runtimeSendJournal, 12000, 601},
		{runtimeReadJournal, 960, 0},
		{runtimeDirectoryJournal, 960, 0},
		{runtimeQueryJournal, 960, 0},
	} {
		j := runtimeBusinessJournal{V: 1, Attempts: map[string]runtimeBusinessAttempt{}}
		for i := range tc.rows - 1 {
			j.Attempts[digest(strconv.Itoa(i))] = runtimeBusinessAttempt{PairID: pair, Digest: digest("cipher"), Recorded: now - tc.age}
		}
		if !j.hasRoom(pair, tc.kind) {
			t.Errorf("%s refused attempt %d before the relay budget", tc.kind, tc.rows)
		}
	}
}

func TestRuntimeJournalIndexRechecksReplacementAndExpiration(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://relay.invalid")
	key, now := digest(q.APIURL), time.Now().Unix()
	id := digest("target")
	kind := runtimeSendJournal
	index := &runtimeJournalIndex{}
	j := runtimeBusinessJournal{V: 1, Attempts: map[string]runtimeBusinessAttempt{}}
	save := func() {
		t.Helper()
		if err := saveRuntimeBusinessJournal(s, key, kind, j); err != nil {
			t.Fatal(err)
		}
	}
	check := func(at int64, found, receipt bool) {
		t.Helper()
		a, exists, err := index.lookup(s, key, kind, at, id)
		if err != nil || exists != found || (a.Receipt != nil) != receipt {
			t.Fatal("stale cross-journal lookup", exists, err)
		}
	}
	entry := runtimeBusinessAttempt{Digest: digest("cipher"), Recorded: now, Receipt: &runtimeBusinessEnvelope{Type: "business_receipt"}}
	j.Attempts[digest("another")] = entry
	save()
	check(now, false, false)
	check(now, false, false)
	delete(j.Attempts, digest("another"))
	j.Attempts[id] = entry
	save()
	check(now, true, true)
	check(now+600, true, false)
	check(now+86400, false, false)
	check(now, true, true)
	if err := atomicWrite(runtimeBusinessJournalPath(s, key, kind), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := index.lookup(s, key, kind, now, id); err == nil {
		t.Fatal("cached miss hid invalid replacement")
	}
	if _, err := loadRuntimeBusinessJournal(s, key, kind, now); err == nil {
		t.Fatal("malformed journal treated as empty")
	}
}

func BenchmarkRuntimeCrossJournalMiss(b *testing.B) {
	s := Store{b.TempDir()}
	if err := os.Chmod(s.Dir, 0700); err != nil {
		b.Fatal(err)
	}
	key, id, now := digest("runtime"), digest("lookup"), time.Now().Unix()
	if err := os.Mkdir(filepath.Dir(runtimeBusinessJournalPath(s, key, runtimeSendJournal)), 0700); err != nil {
		b.Fatal(err)
	}
	j := runtimeBusinessJournal{V: 1, Attempts: map[string]runtimeBusinessAttempt{}}
	for i := range 12000 {
		j.Attempts[digest(strconv.Itoa(i))] = runtimeBusinessAttempt{PairID: "fixture-pair", Digest: digest("cipher"), Recorded: now - 601}
	}
	if err := saveRuntimeBusinessJournal(s, key, runtimeSendJournal, j); err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		index *runtimeJournalIndex
	}{{"decode", nil}, {"indexed", &runtimeJournalIndex{}}} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			lookup := func() {
				if _, ok, err := tc.index.lookup(s, key, runtimeSendJournal, now, id); err != nil || ok {
					b.Fatal("unexpected result", ok, err)
				}
			}
			lookup()
			for b.Loop() {
				lookup()
			}
		})
	}
}
