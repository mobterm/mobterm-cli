package cli

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

func runtimeEventCaller(t *testing.T, fx replyFixture, r runtimeRecord) func(string, string, any) runtimeBusinessReply {
	t.Helper()
	p := fx.pairs[0]
	key, _ := decode64(p.EncryptionKey, 32)
	return func(capability, op string, f any) runtimeBusinessReply {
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
}

func bindRuntimeInteraction(t *testing.T, s Store, p Pair, record InteractionRecord) (Envelope, delivery) {
	t.Helper()
	key, _ := decode64(p.EncryptionKey, 32)
	// An interaction hint is written only on a host-created encrypted activity.
	hint := InteractionHint{V: 1, RequestID: record.RequestID, Digest: record.Digest, Kind: record.Kind, ExpiresAt: record.ExpiresAt}
	now := time.Now().Unix()
	env := Envelope{V: 2, PairID: p.PairID, EventID: randomID(), StreamID: randomID(), Kind: "needs_input", CapabilityGeneration: 1, Revision: 1, ExpiresAt: now + 3600}
	content := RunPayload{V: 2, Locator: record.Locator, Agent: record.Agent, SessionID: "session", RunID: "run", StreamID: env.StreamID, Revision: 1, State: "waiting_question", OccurredAt: now, Interaction: &hint, Tools: []RunTool{}}
	if record.Kind == "approval" {
		content.State = "waiting_approval"
	}
	env, err := sealRun(key, env, content, nil)
	if err != nil {
		t.Fatal(err)
	}
	original, err := enqueueRunReminder(t.Context(), s, RunIntent{Payload: content, Envelope: &env})
	if err != nil {
		t.Fatal(err)
	}
	return env, original
}

func TestRuntimeReminderRequiresStoredEvidence(t *testing.T) {
	s, api, pairs, question := interactionTestSetupWithServer(t, true)
	p := pairs[0]
	env, original := bindRuntimeInteraction(t, s, p, question)
	d, err := updateDelivery(t.Context(), s, p.PairID, env.EventID, func(current *delivery) error {
		current.EnvelopeDigest = ""
		current.Interaction, current.InteractionChecked = nil, false
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := boundRuntimeEvent(s, p, env.EventID, original.EnvelopeDigest); err != errEventBinding {
		t.Fatal("restored a missing event binding from ciphertext", err)
	}
	result, err := deliverOne(t.Context(), s, api, d)
	if err != nil || result["state"] != "disabled" || result["error"] != "interaction_unverified" {
		t.Fatal("reminder without interaction evidence was not suppressed", result, err)
	}
}

func TestRuntimeBoundNotificationAndHumanQuestion(t *testing.T) {
	s, api, pairs, question := interactionTestSetupWithServer(t, true)
	p := pairs[0]
	fx := replyFixture{s: s, api: api, pairs: pairs}
	r := businessRuntimeFixture(t, fx, []string{runtimeInteractionCapability, runtimeSourceCapability})
	key, _ := decode64(p.EncryptionKey, 32)
	call := runtimeEventCaller(t, fx, r)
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

	env, original := bindRuntimeInteraction(t, s, p, question)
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
			for _, version := range []int{1, 2, 3} {
				if runtimeInteractionAction(version, InteractionRecord{Kind: kind, Agent: "pi"}, action) {
					t.Fatal("exposed native tool action", version, kind, action)
				}
			}
		}
	}
}

func TestRuntimeInteractionV2BoundResponses(t *testing.T) {
	for _, tc := range []struct{ agent, kind, action, body string }{
		{"claude", "elicitation", "accept", `{"answers":{"confirmed":false}}`},
		{"opencode", "approval", "deny", "{}"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			s, api, pairs, record := interactionTestSetupWithServer(t, true)
			p := pairs[0]
			key, _ := decode64(p.EncryptionKey, 32)
			record.Agent, record.Kind = tc.agent, tc.kind
			spec := InteractionSpec{V: 1, Agent: tc.agent, Kind: tc.kind, Locator: record.Locator, RequestID: record.RequestID,
				SessionID: "session", RunID: "run", ExpiresAt: record.ExpiresAt, SupportedActions: []string{tc.action, "release"}}
			if tc.agent == "claude" {
				spec.AgentVersion = "2.1.316"
				spec.Fields = []InteractionField{{ID: "confirmed", Label: "Confirm", Type: "boolean", Required: true}}
			} else {
				spec.V, spec.NativeID, spec.Cwd = 2, "per_one", "/fixture"
				spec.AgentVersion, spec.ToolName = "2.3.2", "permission"
				spec.NativeInput = json.RawMessage(`{"id":"per_one","sessionID":"session","action":"edit","resources":["file"]}`)
				spec.ToolInput = spec.NativeInput
				spec.DenyScope = &openCodeDenyScope{Kind: "unassociated", ServerVersion: "2.3.2", ServerPID: record.PID, ServerBirth: record.Birth,
					RouteID: spec.SessionID, Directory: spec.Cwd, PendingIDs: []string{spec.NativeID, "per_two"}}
				if !spec.openCodeDenyValid() {
					t.Fatal("invalid scope fixture")
				}
			}
			raw, err := json.Marshal(spec)
			if err != nil {
				t.Fatal(err)
			}
			record.RequestJSON, record.Digest = string(raw), digest(string(raw))
			if err = s.writeJSON("interaction-"+record.RequestID+".json", record); err != nil {
				t.Fatal(err)
			}
			if err = s.writeJSON("interaction-policy-v1.json", InteractionPolicy{p.PairID: {tc.agent: {tc.kind: 3}}}); err != nil {
				t.Fatal(err)
			}
			fx := replyFixture{s: s, api: api, pairs: pairs}
			r := businessRuntimeFixture(t, fx, []string{runtimeInteractionCapability, runtimeInteractionV2})
			call := runtimeEventCaller(t, fx, r)
			env, original := bindRuntimeInteraction(t, s, p, record)
			signed := interactionTestFrame(p, record)
			signed.Action, signed.ResponseJSON, signed.ResponseDigest = tc.action, tc.body, digest(tc.body)
			signed.Proof, _ = interactionMAC(key, signed)
			frame := runtimeEventFrame{V: 2, Family: "interaction", Command: "respond", Event: env.EventID, Envelope: original.EnvelopeDigest}
			frame.Request, _ = json.Marshal(signed)
			if call(runtimeInteractionCapability, "send", frame).OK {
				t.Fatal("v1 accepted a v2 frame")
			}
			frame.V = 1
			if call(runtimeInteractionCapability, "send", frame).OK {
				t.Fatal("v1 acquired expanded response")
			}
			if call(runtimeInteractionV2, "send", frame).OK {
				t.Fatal("v2 accepted a v1 frame")
			}
			frame.V = 2
			invalid := signed
			invalid.ResponseJSON = `{"answers":{"extra":true}}`
			invalid.ResponseDigest = digest(invalid.ResponseJSON)
			invalid.Proof, _ = interactionMAC(key, invalid)
			frame.Request, _ = json.Marshal(invalid)
			if call(runtimeInteractionV2, "send", frame).OK {
				t.Fatal("accepted unbound fields")
			}
			frame.Request, _ = json.Marshal(signed)
			if reply := call(runtimeInteractionV2, "send", frame); !reply.OK {
				t.Fatal("response refused", reply.Error)
			}
			saved, err := interactionRead(s, record.RequestID)
			if err != nil || saved.State != "decision_recorded" || saved.Frame == nil || saved.Frame.DecisionID != signed.DecisionID ||
				saved.Frame.Action != tc.action || saved.Frame.ResponseJSON != tc.body || saved.RuntimeSource == nil {
				t.Fatal("missing original response", err)
			}
			frame.Command = "status"
			frame.Request, _ = json.Marshal(InteractionFrame{V: 1, PairID: p.PairID, RequestID: record.RequestID})
			var receipt struct {
				Decision string `json:"decision_id"`
			}
			if reply := call(runtimeInteractionV2, "status", frame); !reply.OK || json.Unmarshal(reply.Result, &receipt) != nil || receipt.Decision != signed.DecisionID {
				t.Fatal("response not recoverable", reply.Error)
			}
		})
	}
}

func TestRuntimeInteractionV3Scope(t *testing.T) {
	daemon := InteractionRecord{Agent: "codex", Kind: "followupMessage", CodexRuntime: &codexRuntimeSource{},
		RequestJSON: `{"tool_name":"request_user_input_async"}`}
	for _, version := range []int{1, 2, 3} {
		if runtimeInteractionAction(version, daemon, "send_message") != (version == 3) ||
			runtimeInteractionAction(version, InteractionRecord{Agent: "claude", Kind: "elicitation"}, "accept") != (version >= 2) ||
			runtimeInteractionAction(version, InteractionRecord{Agent: "opencode", Kind: "approval"}, "deny") != (version >= 2) {
			t.Fatal("wrong version scope", version)
		}
	}
	daemon.RequestJSON = `{"tool_name":"request_user_input"}`
	if runtimeInteractionAction(3, daemon, "send_message") {
		t.Fatal("async message accepted for a blocking tool")
	}
	daemon.Kind = "question"
	if runtimeInteractionAction(3, daemon, "answer") || runtimeInteractionAction(3, daemon, "cancel") {
		t.Fatal("daemon question accepted a synchronous response")
	}
}

func TestRuntimeInteractionV3CodexFollowup(t *testing.T) {
	s, api, pairs, record := interactionTestSetupWithServer(t, true)
	p := pairs[0]
	key, _ := decode64(p.EncryptionKey, 32)
	raw, _ := json.Marshal(questionHook(true))
	hook, spec, err := codexFollowupSpec(raw)
	if err != nil {
		t.Fatal(err)
	}
	spec.V, spec.Agent, spec.SessionID, spec.RunID = 1, "codex", hook.SessionID, hook.TurnID
	spec.RequestID, spec.Locator, spec.ExpiresAt = record.RequestID, record.Locator, record.ExpiresAt
	body, _ := json.Marshal(spec)
	record.Agent, record.Kind = spec.Agent, spec.Kind
	record.RequestJSON, record.Digest = string(body), digest(string(body))
	if err = s.writeJSON("interaction-"+record.RequestID+".json", record); err != nil {
		t.Fatal(err)
	}

	fx := replyFixture{s: s, api: api, pairs: pairs}
	r := businessRuntimeFixture(t, fx, []string{runtimeInteractionCapability, runtimeInteractionV2, runtimeInteractionV3})
	call := runtimeEventCaller(t, fx, r)
	env, original := bindRuntimeInteraction(t, s, p, record)
	signed := interactionTestFrame(p, record)
	signed.Action, signed.ResponseJSON = "send_message", `{"answers":{"text":"Follow up"}}`
	signed.ResponseDigest = digest(signed.ResponseJSON)
	signed.Proof, _ = interactionMAC(key, signed)
	frame := runtimeEventFrame{V: 3, Family: "interaction", Command: "respond", Event: env.EventID, Envelope: original.EnvelopeDigest}
	frame.Request, _ = json.Marshal(signed)
	if call(runtimeInteractionV3, "send", frame).OK {
		t.Fatal("Runtime grant replaced missing native consent")
	}
	if err = s.writeJSON("interaction-policy-v1.json", InteractionPolicy{p.PairID: {"codex": {"followupMessage": 3}}}); err != nil {
		t.Fatal(err)
	}
	for i, capability := range []string{runtimeInteractionCapability, runtimeInteractionV2} {
		frame.V = i + 1
		if call(capability, "send", frame).OK || call(runtimeInteractionV3, "send", frame).OK {
			t.Fatal("old grant or frame accepted a follow-up", capability)
		}
	}
	frame.V = 3
	wrong := frame
	wrong.Envelope = digest("different reminder")
	if call(runtimeInteractionV3, "send", wrong).OK {
		t.Fatal("lost original reminder binding")
	}
	if reply := call(runtimeInteractionV3, "send", frame); !reply.OK {
		t.Fatal("follow-up refused", reply.Error)
	}
	second := signed
	second.DecisionID = randomID()
	second.Proof, _ = interactionMAC(key, second)
	frame.Request, _ = json.Marshal(second)
	if call(runtimeInteractionV3, "send", frame).OK {
		t.Fatal("second decision accepted")
	}
	saved, err := interactionRead(s, record.RequestID)
	if err != nil || saved.State != "decision_recorded" || saved.Frame == nil || saved.Frame.DecisionID != signed.DecisionID ||
		saved.Frame.ResponseJSON != signed.ResponseJSON || saved.RuntimeSource == nil || saved.RuntimeSource.Envelope != original.EnvelopeDigest {
		t.Fatal("original decision missing", err)
	}
	frame.Command = "status"
	frame.Request, _ = json.Marshal(InteractionFrame{V: 1, PairID: p.PairID, RequestID: record.RequestID})
	var status struct {
		Decision string `json:"decision_id"`
	}
	if reply := call(runtimeInteractionV3, "status", frame); !reply.OK || json.Unmarshal(reply.Result, &status) != nil || status.Decision != signed.DecisionID {
		t.Fatal("cannot recover original decision", reply.Error)
	}
}
