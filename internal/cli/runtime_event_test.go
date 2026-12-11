package cli

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

func TestRuntimeBoundNotificationAndHumanQuestion(t *testing.T) {
	s, api, pairs, question := interactionTestSetupWithServer(t, false, true)
	p := pairs[0]
	fx := replyFixture{s: s, api: api, pairs: pairs}
	r := businessRuntimeFixture(t, fx, []string{runtimeInteractionCapability, runtimeSourceCapability})
	key, _ := decode64(p.EncryptionKey, 32)
	call := func(capability, op string, f any) runtimeBusinessReply {
		t.Helper()
		now := time.Now().Unix()
		e := runtimeBusinessEnvelope{V: 1, Type: "business_request", RuntimeID: r.ID, InstallationID: r.Installation, PairID: p.PairID, RequestID: newRuntimeUUID(),
			RunEpoch: r.Epoch, GrantGeneration: r.Grants[p.PairID].Generation, CredentialGeneration: r.CredentialGeneration, StopGeneration: r.Generation,
			Capability: capability, Operation: op, IssuedAt: now, Deadline: now + 30}
		raw, _ := json.Marshal(map[string]any{"capability": capability, "operation": op, "frame": f})
		e, err := sealRuntimeBusiness(key, r.APIURL, e, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		receipt := readBusinessWebSocket(t, fx, r, e)
		plain, err := openRuntimeBusiness(key, r.APIURL, receipt)
		var reply runtimeBusinessReply
		if err != nil || json.Unmarshal(plain, &reply) != nil {
			t.Fatal("receipt authentication", err)
		}
		return reply
	}
	testEvent := "bound_event_00000000000000000001"
	d, err := enqueueDelivery(t.Context(), s, p, "needs_input", testEvent, question.Locator, "")
	if err != nil {
		t.Fatal(err)
	}
	source := replyFrame{bodyIdentity: bodyIdentity{V: 1, Origin: p.APIURL, Installation: p.InstallationID, Pair: p.PairID, Event: d.EventID, Envelope: d.EnvelopeDigest, Nonce: randomID()}, Expires: time.Now().Unix() + 25}
	source.Proof, _ = replyMAC(key, "latest", source)
	q := runtimeSourceFrame{1, source, &question.Locator}
	if reply := call(runtimeSourceCapability, "read", q); !reply.OK {
		t.Fatal("bound source refused", reply.Error)
	}
	wrong := question.Locator
	wrong.PaneID = "%177"
	q.Locator = &wrong
	if reply := call(runtimeSourceCapability, "read", q); reply.OK || reply.Error != "notification_source_unconfirmed" {
		t.Fatal("wrong locator", reply.Error)
	}

	// An interaction hint is written only on a host-created encrypted activity.
	var hint = InteractionHint{V: 1, RequestID: question.RequestID, Digest: question.Digest, Kind: question.Kind, ExpiresAt: question.ExpiresAt}
	now := time.Now().Unix()
	env := Envelope{V: 2, PairID: p.PairID, EventID: randomID(), StreamID: randomID(), Kind: "needs_input", CapabilityGeneration: 1, Revision: 1, ExpiresAt: now + 3600}
	content := RunPayload{V: 2, Locator: question.Locator, Agent: question.Agent, SessionID: "session", RunID: "run", StreamID: env.StreamID, Revision: 1, State: "waiting_question", OccurredAt: now, Interaction: &hint, Tools: []RunTool{}}
	env, err = sealRun(key, env, content, nil)
	if err != nil {
		t.Fatal(err)
	}
	original, err := enqueueRunReminder(t.Context(), s, RunIntent{Payload: content, Envelope: &env})
	if err != nil {
		t.Fatal(err)
	}
	native := InteractionFrame{V: 1, PairID: p.PairID, RequestID: question.RequestID}
	frame := func(command string, native any) runtimeEventFrame {
		raw, _ := json.Marshal(native)
		return runtimeEventFrame{V: 1, Family: "interaction", Command: command, Event: env.EventID, Envelope: original.EnvelopeDigest, Request: raw}
	}
	inspect := frame("inspect", native)
	if reply := call(runtimeInteractionCapability, "inspect", inspect); !reply.OK {
		t.Fatal("inspect", reply.Error)
	}
	forged := inspect
	forged.Envelope = d.EnvelopeDigest
	if reply := call(runtimeInteractionCapability, "inspect", forged); reply.OK {
		t.Fatal("accepted unrelated notification")
	}
	signed := interactionTestFrame(p, question)
	if reply := call(runtimeInteractionCapability, "send", frame("respond", signed)); !reply.OK {
		t.Fatal("single answer refused", reply.Error)
	}
	saved, err := interactionRead(s, question.RequestID)
	if err != nil || saved.Frame == nil || saved.Frame.DecisionID != signed.DecisionID || saved.Frame.ResponseDigest != signed.ResponseDigest {
		t.Fatal("missing original Decision", err)
	}
	after, err := interactionCommand(t.Context(), s, api, "status", bytes.NewReader(interactionFrameBytes(native)))
	if err != nil || after.(map[string]any)["decision_id"] != signed.DecisionID {
		t.Fatal("missing native SSH status", err)
	}
	if reply := call(runtimeInteractionCapability, "status", frame("status", native)); !reply.OK {
		t.Fatal("missing WSS status", reply.Error)
	}
	if reply := call(runtimeInteractionCapability, "send", frame("respond", interactionTestFrame(p, question))); reply.OK {
		t.Fatal("duplicate responsibility accepted")
	}
	if reply := call(runtimeInteractionCapability, "send", frame("authorize", signed)); reply.OK {
		t.Fatal("native callback exposed")
	}
	// Losing the reminder's short-lived outbox row does not erase the original native Decision or grant a query for another source.
	unlock, err := s.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	k := deliveryKey(p.PairID, env.EventID)
	idx, err := s.outboxLoad(true)
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	sh, err := s.loadShard(k)
	if err != nil {
		unlock()
		t.Fatal(err)
	}
	old := cloneShard(sh)
	delete(sh.Records, k)
	err = s.saveShard(idx, k, old, sh)
	unlock()
	if err != nil {
		t.Fatal(err)
	}
	if reply := call(runtimeInteractionCapability, "status", frame("status", native)); !reply.OK {
		t.Fatal("eviction erased original Decision", reply.Error)
	}
	bad := frame("status", native)
	bad.Envelope = d.EnvelopeDigest
	if reply := call(runtimeInteractionCapability, "status", bad); reply.OK {
		t.Fatal("different envelope acquired the original Decision")
	}
	for _, kind := range []string{"approval", "planApproval", "followupMessage"} {
		for _, action := range []string{"allow_once", "send_message"} {
			if runtimeInteractionAction(InteractionRecord{Kind: kind, Agent: "pi"}, action) {
				t.Fatal("exposed native tool action", kind, action)
			}
		}
	}
}
