package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func questionHook(async bool) codexAsyncHook {
	p := codexAsyncHook{
		SessionID: "01952e32-56c0-71ff-b65a-92ffbedd8417", TurnID: "01952e35-aa99-70a7-8712-6fe08998a7df",
		ToolUseID: "native-call", TranscriptPath: "/synthetic/thread.jsonl", HookEventName: "PreToolUse", ToolName: "request_user_input",
		ToolInput: json.RawMessage(`{"questions":[{"id":"choice","header":"Fixture","question":"Choose one","options":[{"label":"A","description":"First choice"},{"label":"B","description":"Second choice"}]}]}`),
	}
	if async {
		p.HookEventName, p.ToolName = "PostToolUse", "request_user_input_async"
		p.ToolInput = json.RawMessage(`{"questions":[{"title":"Choose one","options":["A","B"]}]}`)
		p.ToolResponse = json.RawMessage(`{"accepted":true}`)
	}
	return p
}

func TestCodexQuestionHooks(t *testing.T) {
	for _, async := range []bool{true, false} {
		p := questionHook(async)
		raw, _ := json.Marshal(p)
		_, spec, err := codexQuestionSpec(raw)
		if err != nil || !strings.Contains(spec.Message, "Choose one") || !strings.Contains(spec.Message, "- B") ||
			!async && (!strings.Contains(spec.Message, "First choice") || len(spec.SupportedActions) != 0) {
			t.Fatal("incomplete question", err)
		}
		for _, change := range []func(*codexAsyncHook){
			func(p *codexAsyncHook) { p.AgentID = "child" },
			func(p *codexAsyncHook) { p.TurnID = "not-a-native-turn" },
			func(p *codexAsyncHook) { p.ToolUseID = "" },
			func(p *codexAsyncHook) { p.TranscriptPath = "relative" },
			func(p *codexAsyncHook) { p.ToolInput = json.RawMessage(`{"questions":[]}`) },
			func(p *codexAsyncHook) { p.HookEventName = "Interrupt" },
		} {
			bad := p
			change(&bad)
			wire, _ := json.Marshal(bad)
			if _, _, err := codexQuestionSpec(wire); err == nil {
				t.Fatal("invalid native identity or schema accepted")
			}
		}
		if async {
			for _, bad := range []string{strings.Replace(string(raw), "PostToolUse", "PreToolUse", 1), strings.Replace(string(raw), `"accepted":true`, `"accepted":false`, 1)} {
				if _, _, err := codexQuestionSpec([]byte(bad)); err == nil {
					t.Fatal("unaccepted asynchronous call admitted")
				}
			}
		}
	}
}

func TestCodexQuestionNativeWait(t *testing.T) {
	p := questionHook(false)
	for _, mode := range []string{"starts-waiting", "answered", "new-turn", "child", "other-path", "already-complete"} {
		t.Run(mode, func(t *testing.T) {
			var reads atomic.Int32
			c := codexTestRPC(t, func(req map[string]json.RawMessage) (any, bool) {
				var args map[string]any
				if json.Unmarshal(req["params"], &args) != nil || args["threadId"] != p.SessionID {
					t.Error("wrong thread")
				}
				switch string(req["method"]) {
				case `"thread/read"`:
					if args["includeTurns"] != false {
						t.Error("requested transcript")
					}
					wait := reads.Add(1) > 1 && mode != "answered"
					flags := []string{}
					if wait {
						flags = append(flags, "waitingOnUserInput")
					}
					row := map[string]any{"id": p.SessionID, "sessionId": p.SessionID, "parentThreadId": nil, "source": "cli", "threadSource": "user", "originator": "codex-tui", "ephemeral": false, "path": p.TranscriptPath, "status": map[string]any{"type": "active", "activeFlags": flags}}
					if mode == "child" {
						row["parentThreadId"] = "another"
					}
					if mode == "other-path" {
						row["path"] = "/different"
					}
					return map[string]any{"thread": row}, true
				case `"thread/turns/list"`:
					if args["itemsView"] != "notLoaded" || args["sortDirection"] != "desc" || args["limit"] != float64(1) {
						t.Error("unexpected history read")
					}
					id, status := p.TurnID, "inProgress"
					if mode == "new-turn" {
						id = "new"
					}
					if mode == "already-complete" {
						status = "completed"
					}
					return map[string]any{"data": []any{map[string]string{"id": id, "status": status}}}, true
				default:
					t.Errorf("unexpected native call %s", req["method"])
					return nil, false
				}
			})
			if mode == "answered" {
				for i := 0; i < 2; i++ {
					if waiting, err := c.questionState(t.Context(), p); err != nil || waiting {
						t.Fatal("false wait", err)
					}
				}
				return
			}
			err := c.awaitQuestion(t.Context(), p)
			if (err == nil) != (mode == "starts-waiting") {
				t.Fatal("wrong admission", err)
			}
		})
	}
}

func questionReceipt(t *testing.T, p codexAsyncHook, source *codexRuntimeSource, pair Pair) (Activity, InteractionRecord) {
	t.Helper()
	a := codexQuestionActivity(p, source)
	wire, _ := json.Marshal(p)
	_, spec, err := codexQuestionSpec(wire)
	if err != nil {
		t.Fatal(err)
	}
	spec.RequestID, spec.InstallationID, spec.Agent, spec.V = randomID(), source.Installation, a.Agent, 1
	spec.SessionID, spec.RunID, spec.CreatedAt = a.Session, a.Run, time.Now().Unix()
	spec.ExpiresAt = spec.CreatedAt + 300
	spec.SupportedActions = []string{}
	spec.Fields = []InteractionField{}
	body, _ := json.Marshal(spec)
	reason := "interaction_disabled"
	if spec.Kind == "question" {
		reason = codexQuestionReason
	}
	r := InteractionRecord{V: 1, CodexRuntime: source, Kind: spec.Kind, Agent: a.Agent, RequestID: spec.RequestID, Digest: digest(string(body)), RequestJSON: string(body), CreatedAt: spec.CreatedAt, ExpiresAt: spec.ExpiresAt, State: "unavailable", Revision: 1, Pairs: map[string]int64{pair.PairID: 0}, UnavailableReason: reason}
	a.Interaction = &InteractionHint{V: 1, Kind: r.Kind, RequestID: r.RequestID, Digest: r.Digest, ExpiresAt: r.ExpiresAt, UnavailableReason: reason}
	return a, r
}

func TestCodexQuestionEnrollmentAndDelivery(t *testing.T) {
	for _, mode := range []string{"enabled", "old-api", "old-app", "v1", "muted", "policy-off", "completion-first"} {
		t.Run(mode, func(t *testing.T) {
			s := testStore(t)
			id, err := s.installation()
			if err != nil {
				t.Fatal(err)
			}
			p := testPair(id, "")
			source := &codexRuntimeSource{Installation: id, Home: "/private/fixture", PeerPID: 123}
			a, r := questionReceipt(t, questionHook(true), source, p)
			var messages, snapshots atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if strings.HasSuffix(req.URL.Path, "/capabilities") {
					c := activityCaps(p)
					c["policy_generation"] = 0
					c["enabled"] = mode != "v1"
					c["notifications_enabled"] = mode != "muted"
					if mode != "old-api" {
						c["codex_questions_v1"] = mode != "old-app"
					}
					c["policy"].(map[string]any)["needs_input"] = mode != "policy-off"
					printJSON(w, c)
					return
				}
				var e Envelope
				if json.NewDecoder(req.Body).Decode(&e) != nil || e.V != 2 {
					t.Error("unexpected payload or downgrade")
				}
				key, _ := decode64(p.EncryptionKey, 32)
				plain, err := authenticatePayload(key, e)
				var payload RunPayload
				if err != nil || json.Unmarshal(plain, &payload) != nil || payload.InstallationID != id || payload.Locator != (Locator{}) || bytes.Contains(plain, []byte("private/fixture")) {
					t.Error("unsafe unbound envelope", err)
				}
				wire, _ := json.Marshal(e)
				if bytes.Contains(wire, []byte("Choose one")) || bytes.Contains(plain, []byte("options")) ||
					e.Kind == "needs_input" && payload.QuestionPreview != "Choose one" ||
					e.Kind != "needs_input" && payload.QuestionPreview != "" {
					t.Error("question excerpt missing or outside encrypted reminder")
				}
				switch e.Kind {
				case "needs_input", "state":
					if !payload.validCodexQuestion(e.Kind) || payload.Interaction.Digest != r.Digest || e.ExpiresAt != r.ExpiresAt {
						t.Error("missing question binding")
					}
					if e.Kind == "state" {
						snapshots.Add(1)
						printJSON(w, map[string]any{"v": 2, "stream_id": e.StreamID, "revision": e.Revision})
						return
					}
					messages.Add(1)
				case "turn_completed":
					if mode != "completion-first" || payload.Interaction != nil {
						t.Error("question replaced a completion")
					}
				default:
					t.Error("unexpected kind")
				}
				printJSON(w, map[string]any{"v": 2, "event_id": e.EventID, "state": "apns_accepted"})
			}))
			defer server.Close()
			p.APIURL = server.URL
			ctx, api := t.Context(), API{server.Client()}
			if err := s.savePair(ctx, p); err != nil {
				t.Fatal(err)
			}
			if mode == "completion-first" {
				done := Activity{Agent: "codex", Session: a.Session, Run: a.Run, Instance: digest("root"), Occurrence: "completed", State: "turn_completed", Reminder: "turn_completed", CodexRuntime: source}
				if err := publishActivity(ctx, s, api, Locator{}, done); err != nil {
					t.Fatal(err)
				}
			}
			for i := 0; i < 2; i++ {
				next, rec := a, r
				if i > 0 {
					next, rec = questionReceipt(t, questionHook(true), source, p)
				}
				ok, e := registerInteractionWaitLocked(s, rec, next)
				if e != nil || ok != (i == 0) {
					t.Fatal("duplicate registration", ok, e)
				}
				if e = flushRunSnapshots(ctx, s, api); e != nil {
					t.Fatal(e)
				}
			}
			want := mode == "enabled" || mode == "completion-first"
			state := mode == "muted" || mode == "policy-off"
			if (messages.Load() == 1) != want || messages.Load() > 1 || (snapshots.Load() == 1) != state {
				t.Fatal(messages.Load(), snapshots.Load())
			}
			db, err := loadRuns(s)
			if err != nil || len(db.Intents) != 0 {
				t.Fatal("stranded work", err)
			}
			if !want {
				return
			}
			frame := interactionFrameBytes(InteractionFrame{V: 1, PairID: p.PairID, RequestID: r.RequestID})
			result, err := interactionCommand(ctx, s, api, "inspect", bytes.NewReader(frame))
			if err != nil {
				t.Fatal(err)
			}
			detail := result.(map[string]any)["request_json"].(string)
			if strings.Contains(detail, `"locator"`) || !strings.Contains(detail, "Choose one") || !strings.Contains(detail, id) || digest(detail) != r.Digest {
				t.Fatal("unbound detail mismatch")
			}
			if _, err := interactionCommand(ctx, s, api, "respond", bytes.NewReader(frame)); err == nil {
				t.Fatal("read-only question accepted response")
			}
			row := localAccess{Operation: randomID(), Binding: accessBinding(p), Revision: 1}
			if err := s.writeJSON(accessFile, accessRows{p.PairID: row}); err != nil {
				t.Fatal(err)
			}
			if _, err := interactionCommand(ctx, s, api, "inspect", bytes.NewReader(frame)); err == nil {
				t.Fatal("disabled remote access still disclosed the request")
			}
		})
	}
}

func TestCodexQuestionPostCancelsOnlyOriginalCall(t *testing.T) {
	for _, postFirst := range []bool{false, true} {
		s := testStore(t)
		id, _ := s.installation()
		p := testPair(id, "")
		if err := s.savePair(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		source := &codexRuntimeSource{Installation: id, Home: "/fixture"}
		a, r := questionReceipt(t, questionHook(false), source, p)
		second := questionHook(false)
		second.ToolUseID = "second"
		other, r2 := questionReceipt(t, second, source, p)
		if ok, err := registerInteractionWaitLocked(s, r2, other); err != nil || !ok {
			t.Fatal(err)
		}
		if !postFirst {
			if ok, err := registerInteractionWaitLocked(s, r, a); err != nil || !ok {
				t.Fatal(err)
			}
		}
		if err := finishCodexQuestion(t.Context(), s, a); err != nil {
			t.Fatal(err)
		}
		if !postFirst {
			after, err := interactionRead(s, r.RequestID)
			if err != nil || after.State != "native_cancelled" || after.RequestJSON != "" {
				t.Fatal("stale detail", err)
			}
			if err := codexNoticeCurrent(t.Context(), s, p, a.Interaction); err == nil {
				t.Fatal("delayed retry survived Post")
			}
		}
		late, replay := questionReceipt(t, questionHook(false), source, p)
		if ok, err := registerInteractionWaitLocked(s, replay, late); err != nil || ok {
			t.Fatal("late worker reopened a resolved call", err)
		}
		db, err := loadRuns(s)
		if err != nil || len(db.Runs) != 1 || len(db.Intents) != 1 || db.Intents[digest(p.PairID+"\x00"+other.Occurrence)].Payload.Interaction.RequestID != r2.RequestID {
			t.Fatal("wrong cancellation scope", err)
		}
	}
}

func TestCodexQuestionMixedAudience(t *testing.T) {
	p := testPair(randomID(), "")
	a, r := questionReceipt(t, questionHook(true), &codexRuntimeSource{Installation: p.InstallationID}, p)
	r.State, r.UnavailableReason = "pending", ""
	r.PID, r.ParentPID = os.Getpid(), os.Getppid()
	r.Birth, _ = processIdentity(r.PID)
	r.ParentBirth, _ = processIdentity(r.ParentPID)
	other := randomID()
	r.Pairs[other] = 3
	var spec InteractionSpec
	if interactionJSON([]byte(r.RequestJSON), &spec) != nil {
		t.Fatal("malformed fixture")
	}
	spec.SupportedActions = []string{"send_message", "release"}
	raw, _ := json.Marshal(spec)
	r.RequestJSON, r.Digest = string(raw), digest(string(raw))
	r.CodexReadOnlyDigest = digest(r.codexReadOnlyJSON())
	ro, writer := r.forCodexPair(p.PairID), r.forCodexPair(other)
	if writer.Digest != r.Digest || writer.State != "pending" || writer.UnavailableReason != "" ||
		ro.Digest == r.Digest || ro.Digest != digest(ro.RequestJSON) || ro.State != "unavailable" || ro.UnavailableReason == "" ||
		!strings.Contains(ro.RequestJSON, "Choose one") || strings.Contains(ro.RequestJSON, "send_message") {
		t.Fatal("grant crossover")
	}
	r.RequestJSON, r.State = "", "response_written"
	receipt := r.forCodexPair(p.PairID)
	if receipt.Digest != ro.Digest || receipt.RequestJSON != "" {
		t.Fatal("lost read-only receipt binding")
	}
	a.Interaction.UnavailableReason = ""
	plain := RunPayload{V: 2, InstallationID: p.InstallationID, Source: &noticeSource{Session: digest("session"), RunOrder: 1}, State: "waiting_input", Agent: "codex", SessionID: a.Session, RunID: a.Run, StreamID: randomID(), Revision: 1, OccurredAt: r.CreatedAt, Interaction: a.Interaction}
	e := Envelope{V: 2, Kind: "needs_input", EventID: randomID(), PairID: p.PairID, StreamID: plain.StreamID, Revision: 1, CapabilityGeneration: 1}
	key, _ := decode64(p.EncryptionKey, 32)
	if _, err := sealRun(key, e, plain, nil); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*RunPayload){
		func(p *RunPayload) { p.Interaction = nil },
		func(p *RunPayload) { p.Interaction.Kind = "question" },
		func(p *RunPayload) { p.Interaction.Kind = "approval" },
		func(p *RunPayload) { p.Approval = &ApprovalHint{} },
		func(p *RunPayload) { p.Source = nil },
		func(p *RunPayload) { p.Locator = fixtureLocator() },
		func(p *RunPayload) { p.Summary = "private" },
		func(p *RunPayload) { p.Agent = "claude" },
	} {
		bad, h := plain, *plain.Interaction
		bad.Interaction = &h
		change(&bad)
		if _, err := sealRun(key, e, bad, nil); err == nil {
			t.Fatal("invalid unbound envelope accepted")
		}
	}
}

func TestCodexQuestionWorkerRequiresOriginalHook(t *testing.T) {
	s := testStore(t)
	t.Setenv("CODEX_HOME", t.TempDir())
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(questionHook(false))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := launchCodexWorker(ctx, s, codexFollowupStart{Hook: raw, Installation: id}); err == nil {
		t.Fatal("unowned worker acknowledged a Hook")
	}
	db, err := loadRuns(s)
	if err != nil || len(db.Intents) != 0 || len(db.Runs) != 0 {
		t.Fatal("unverified Hook reached delivery", err)
	}
}

func TestCodexQuestionRuntimeReadOnly(t *testing.T) {
	s := testStore(t)
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	p := testPair(id, "")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/pairs/"+p.PairID {
			printJSON(w, map[string]any{"status": "active", "pair_id": p.PairID, "installation_id": id})
			return
		}
		c := activityCaps(p)
		c["codex_questions_v1"] = true
		printJSON(w, c)
	}))
	defer server.Close()
	p.APIURL = server.URL
	if err := s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	fx := replyFixture{s: s, api: API{server.Client()}, pairs: []Pair{p}}
	runtime := businessRuntimeFixture(t, fx, []string{runtimeInteractionCapability, runtimeInteractionV2, runtimeInteractionV3})
	call := runtimeEventCaller(t, fx, runtime)
	a, r := questionReceipt(t, questionHook(false), &codexRuntimeSource{Installation: id, Home: "/fixture"}, p)
	if ok, err := registerInteractionWaitLocked(s, r, a); !ok || err != nil {
		t.Fatal(err)
	}
	db, err := loadRuns(s)
	if err != nil {
		t.Fatal(err)
	}
	k := digest(p.PairID + "\x00" + a.Occurrence)
	intent, err := encodeRunIntent(t.Context(), s, k, db.Intents[k], RunCapabilities{V: 2, Enabled: true, Inbox: true, States: true, CodexQuestions: true, CapabilityGeneration: 1}, p)
	if err != nil {
		t.Fatal(err)
	}
	d, err := enqueueRunReminder(t.Context(), s, intent)
	if err != nil {
		t.Fatal(err)
	}
	query, _ := json.Marshal(InteractionFrame{V: 1, PairID: p.PairID, RequestID: r.RequestID})
	for index, capability := range []string{runtimeInteractionCapability, runtimeInteractionV2, runtimeInteractionV3} {
		frame := runtimeEventFrame{V: index + 1, Family: "interaction", Command: "inspect", Event: d.EventID, Envelope: d.EnvelopeDigest, Request: query}
		if reply := call(capability, "inspect", frame); !reply.OK || !bytes.Contains(reply.Result, []byte("Choose one")) {
			t.Fatal("missing bound question", reply.Error)
		}
		frame.Envelope = digest("wrong event")
		if reply := call(capability, "inspect", frame); reply.OK {
			t.Fatal("foreign event read a question")
		}
		frame.Envelope, frame.Command = d.EnvelopeDigest, "release"
		if reply := call(capability, "send", frame); reply.OK {
			t.Fatal("read-only event allowed a mutation")
		}
	}
}

func TestQuestionPreviewRequiresCurrentPairAndOriginalRequest(t *testing.T) {
	for _, async := range []bool{true, false} {
		s := testStore(t)
		id, err := s.installation()
		if err != nil {
			t.Fatal(err)
		}
		p := testPair(id, "")
		if err = s.savePair(t.Context(), p); err != nil {
			t.Fatal(err)
		}
		a, r := questionReceipt(t, questionHook(async), &codexRuntimeSource{Installation: id, Home: "/synthetic"}, p)
		if ok, err := registerInteractionWaitLocked(s, r, a); err != nil || !ok {
			t.Fatal("registration failed", err)
		}
		db, err := loadRuns(s)
		if err != nil {
			t.Fatal(err)
		}
		intent := db.Intents[digest(p.PairID+"\x00"+a.Occurrence)]
		caps := RunCapabilities{V: 2, Enabled: true, Inbox: true, States: true, CodexQuestions: true}
		preview := func(payload RunPayload) string { return notificationQuestionPreview(s, p, caps, payload) }
		if intent.Payload.QuestionPreview != "" || preview(intent.Payload) != "Choose one" {
			t.Fatal("missing or persisted prompt")
		}
		for _, change := range []func(*RunPayload){
			func(x *RunPayload) { x.Interaction = nil },
			func(x *RunPayload) { x.Interaction.Digest = digest("other") },
			func(x *RunPayload) { x.Interaction.ExpiresAt-- },
			func(x *RunPayload) { x.Agent = "pi" },
			func(x *RunPayload) { x.RunID = "other" },
			func(x *RunPayload) { x.SessionID = "other" },
			func(x *RunPayload) { x.State = "waiting_approval" },
		} {
			bad, h := intent.Payload, *a.Interaction
			bad.Interaction = &h
			change(&bad)
			if preview(bad) != "" {
				t.Fatal("prompt leaked into a different request")
			}
		}
		row := localAccess{Operation: randomID(), Binding: accessBinding(p), Revision: 1}
		if err = s.writeJSON(accessFile, accessRows{p.PairID: row}); err != nil {
			t.Fatal(err)
		}
		if preview(intent.Payload) != "" {
			t.Fatal("disabled access still disclosed prompt")
		}
	}
}
