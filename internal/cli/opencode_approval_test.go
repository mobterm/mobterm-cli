package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

func TestOpenCodeLegacyAndInteractionShareNativeDecision(t *testing.T) {
	for _, winner := range []string{"legacy", "interaction", "race", "legacy-release", "modern-after-legacy-off", "legacy-after-interaction-off", "last-legacy-off"} {
		t.Run(winner, func(t *testing.T) {
			s, api, pairs, seed := interactionTestSetupWithApprovals(t, true)
			waitForActivityDispatchOnCleanup(t, s)
			if err := os.Remove(s.Dir + "/interaction-" + seed.RequestID + ".json"); err != nil {
				t.Fatal(err)
			}
			modern, legacy := pairs[0], pairs[1]
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			ctx, join := withInteractionSenders(ctx)
			if err := s.writeJSON("approval-policy-v2.json", map[string]map[string]int64{legacy.PairID: {"opencode": 3}}); err != nil {
				t.Fatal(err)
			}
			if winner == "legacy-after-interaction-off" || winner == "last-legacy-off" {
				if err := s.writeJSON("interaction-policy-v1.json", InteractionPolicy{modern.PairID: {"opencode": {"approval": 1}}}); err != nil {
					t.Fatal(err)
				}
			} else {
				grant := localAccess{Binding: accessBinding(modern), Operation: randomID(), Revision: 1, Generation: 3, Enabled: true, Token: randomID()}
				if err := s.writeJSON(accessFile, accessRows{modern.PairID: grant}); err != nil {
					t.Fatal(err)
				}
			}
			raw := json.RawMessage(`{"id":"perm-1","sessionID":"session","action":"edit","resources":["file"]}`)
			spec := InteractionSpec{Kind: "approval", NativeID: "perm-1", AgentVersion: "2.2.5", ToolName: "permission", NativeInput: raw, ToolInput: raw, SupportedActions: []string{"allow_once", "release"}}
			a := Activity{Agent: "opencode", Session: "session", Run: "turn", Instance: "tui", State: "waiting_approval", Reminder: "needs_input", Occurrence: "observed"}
			done := make(chan struct{})
			var decision *InteractionDecision
			var waitErr error
			go func() {
				defer close(done)
				decision, waitErr = interactionNativeWait(ctx, s, api, seed.Locator, a, spec)
			}()
			defer func() { cancel(); <-done; join() }()
			var r InteractionRecord
			for r.RequestID == "" && ctx.Err() == nil {
				files, _ := os.ReadDir(s.Dir)
				for _, file := range files {
					if id, ok := interactionFileID(file.Name()); ok {
						r, _ = interactionRead(s, id)
					}
				}
				if r.RequestID == "" {
					select {
					case <-done:
						t.Fatal("waiter exited", waitErr)
					case <-time.After(10 * time.Millisecond):
					}
				}
			}
			if r.LegacyApproval == nil || r.LegacyApproval.Pairs[legacy.PairID] != 3 || len(r.LegacyApproval.Pairs) != 1 || len(r.Pairs) != 1 || r.Pairs[modern.PairID] != 3 {
				t.Fatal("incorrect audience")
			}
			view, err := approvalRead(s, r.RequestID)
			if err != nil {
				t.Fatal(err)
			}
			hint := RunPayload{Agent: "opencode", Interaction: &InteractionHint{Kind: "approval", RequestID: r.RequestID, Digest: r.Digest}}
			projectOpenCodeApproval(s, modern.PairID, &hint)
			if hint.Approval != nil {
				t.Fatal("modern Pair got duplicate prompts")
			}
			projectOpenCodeApproval(s, legacy.PairID, &hint)
			if hint.Interaction != nil || hint.Approval == nil || hint.Approval.Digest != view.Digest {
				t.Fatal("legacy Pair lost its original wire")
			}
			lf := ApprovalFrame{V: 3, PairID: legacy.PairID, RequestID: r.RequestID, Digest: view.Digest, PolicyGeneration: 3, ExpiresAt: r.ExpiresAt, DecisionID: randomID(), Action: "deny"}
			key, _ := decode64(legacy.EncryptionKey, 32)
			callLegacy := func(action string) error {
				command := "decide"
				if action == "release" {
					command = "release"
				}
				lf.Action = action
				lf.Proof, _ = approvalMAC(key, lf)
				_, e := approvalCommand(ctx, s, api, command, bytes.NewReader(framed(lf)))
				return e
			}
			if callLegacy("deny") == nil {
				t.Fatal("legacy audience gained deny")
			}
			mf := interactionTestFrame(modern, r)
			mf.Action = "allow_once"
			mf.ResponseJSON = "{}"
			mf.ResponseDigest = digest("{}")
			mk, _ := decode64(modern.EncryptionKey, 32)
			mf.Proof, _ = interactionMAC(mk, mf)
			callModern := func() error {
				_, e := interactionCommand(ctx, s, api, "respond", bytes.NewReader(interactionFrameBytes(mf)))
				return e
			}
			switch winner {
			case "modern-after-legacy-off":
				revokeTestScope(t, s, legacy.PairID, "opencode", "")
			case "legacy-after-interaction-off", "last-legacy-off":
				revokeTestScope(t, s, modern.PairID, "opencode", "approval")
				if winner == "last-legacy-off" {
					revokeTestScope(t, s, legacy.PairID, "opencode", "")
					final, err := interactionRead(s, r.RequestID)
					if err != nil || final.State != "native_cancelled" || final.OwnerToken != r.OwnerToken || final.Frame != nil || final.RequestJSON != "" {
						t.Fatal("last original OpenCode recipient did not cancel", final.State, err)
					}
					if callModern() == nil || callLegacy("allow_once") == nil {
						t.Fatal("revoked audience claimed the shared permission")
					}
					return
				}
			}
			want := "allow_once"
			switch winner {
			case "legacy", "legacy-release", "legacy-after-interaction-off":
				if winner == "legacy-release" {
					want = "release"
				}
				if e := callLegacy(want); e != nil {
					t.Fatal(e)
				}
				if callModern() == nil {
					t.Fatal("second protocol won")
				}
			case "interaction", "modern-after-legacy-off":
				if e := callModern(); e != nil {
					t.Fatal(e)
				}
				if callLegacy("allow_once") == nil {
					t.Fatal("second protocol won")
				}
			case "race":
				start, results := make(chan struct{}), make(chan error, 2)
				go func() { <-start; results <- callLegacy("allow_once") }()
				go func() { <-start; results <- callModern() }()
				close(start)
				first, second := <-results, <-results
				if (first == nil) == (second == nil) {
					t.Fatalf("expected one recorded decision, got %v, %v", first, second)
				}
			}
			<-done
			if waitErr != nil || decision == nil || decision.Action != want {
				t.Fatalf("native dispatch failed: %v %v", decision, waitErr)
			}
			frame := map[string]any{"v": 1, "request_id": r.RequestID, "owner_token": decision.OwnerToken}
			ok, err := interactionAuthorize(ctx, s, api, bytes.NewReader(interactionFrameBytes(frame)))
			if err != nil || ok.(map[string]any)["allowed"] != (want == "allow_once") {
				t.Fatal("unexpected permission to dispatch the native action", ok, err)
			}
		})
	}
}
