package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

func TestOpenCodePermissionRequiresInteractionGrant(t *testing.T) {
	s, api, pairs, seed := interactionTestSetup(t)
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
	grant := localAccess{Binding: accessBinding(modern), Operation: randomID(), Revision: 1, Generation: 3, Enabled: true, Token: randomID()}
	if err := s.writeJSON(accessFile, accessRows{modern.PairID: grant}); err != nil {
		t.Fatal(err)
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
	if len(r.Pairs) != 1 || r.Pairs[modern.PairID] != 3 {
		t.Fatal("approval-only grant joined a native interaction")
	}
	if _, err := approvalRead(s, r.RequestID); !os.IsNotExist(err) {
		t.Fatal("unexpected approval projection", err)
	}
	if _, err := approvalCommand(ctx, s, api, "configure", bytes.NewReader(framed(ApprovalConfig{V: 2, PairID: legacy.PairID, Agent: "opencode", Enabled: true, PolicyGeneration: 3}))); err == nil || err.Error() != "invalid_approval_config" {
		t.Fatal("permission accepted through approval command", err)
	}
	mf := interactionTestFrame(modern, r)
	mf.Action = "allow_once"
	mf.ResponseJSON = "{}"
	mf.ResponseDigest = digest("{}")
	mk, _ := decode64(modern.EncryptionKey, 32)
	mf.Proof, _ = interactionMAC(mk, mf)
	if _, err := interactionCommand(ctx, s, api, "respond", bytes.NewReader(interactionFrameBytes(mf))); err != nil {
		t.Fatal(err)
	}
	<-done
	if waitErr != nil || decision == nil || decision.Action != "allow_once" {
		t.Fatalf("native dispatch failed: %v %v", decision, waitErr)
	}
	frame := map[string]any{"v": 1, "request_id": r.RequestID, "owner_token": decision.OwnerToken}
	ok, err := interactionAuthorize(ctx, s, api, bytes.NewReader(interactionFrameBytes(frame)))
	if err != nil || ok.(map[string]any)["allowed"] != true {
		t.Fatal("unexpected permission to dispatch the native action", ok, err)
	}
}
