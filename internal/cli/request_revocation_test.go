package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"
)

func waitForActivityDispatchOnCleanup(t *testing.T, s Store) {
	t.Helper()
	// Commands can launch an activity sender. Wait for
	// both the queued and active sender to finish before TempDir is removed.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*activityDispatchBudget)
		defer cancel()
		for _, name := range []string{".activity-pending-lock", ".activity-active-lock"} {
			unlock, err := lockFile(ctx, filepath.Join(s.Dir, name))
			if err != nil {
				t.Error(err)
				return
			}
			defer unlock()
		}
	})
}

// Exercise the user's framed configure entry point and verify its save receipt.
func revokeTestScope(t *testing.T, s Store, pair, agent, kind string) {
	t.Helper()
	t.Setenv("MOBTERM_CONFIG_DIR", s.Dir)
	waitForActivityDispatchOnCleanup(t, s)
	command := "approval"
	frame := map[string]any{"v": 2, "pair_id": pair, "agent": agent, "enabled": false}
	if kind != "" {
		command = "interaction"
		frame["v"], frame["kind"] = 1, kind
	}
	var out, diag bytes.Buffer
	if status := run([]string{command, "configure", "--stdin-frame"}, bytes.NewReader(framed(frame)), &out, &diag); status != 0 {
		t.Fatal(command, status, diag.String())
	}
	var result struct {
		Saved bool `json:"configuration_saved"`
	}
	if json.Unmarshal(out.Bytes(), &result) != nil || !result.Saved {
		t.Fatal("missing save receipt", out.String())
	}
}

func TestLegacyConfigurePreservesOriginalParticipants(t *testing.T) {
	for _, command := range []string{"approval", "interaction"} {
		for _, remaining := range []string{"original", "last-left", "stale-generation", "outside-cohort"} {
			t.Run(command+"/"+remaining, func(t *testing.T) {
				s, api, pairs, ir := interactionTestSetup(t)
				modern, legacy := pairs[0], pairs[1]
				grant := localAccess{Binding: accessBinding(modern), Operation: randomID(), Revision: 1, Generation: 3, Enabled: true, Token: randomID()}
				cohort := map[string]int64{modern.PairID: 3, legacy.PairID: 3}
				switch remaining {
				case "last-left":
					grant.Enabled, grant.Token = false, ""
				case "stale-generation":
					grant.Generation++
				case "outside-cohort":
					delete(cohort, modern.PairID)
				}
				if err := s.writeJSON(accessFile, accessRows{modern.PairID: grant}); err != nil {
					t.Fatal(err)
				}
				ar := ApprovalRequest{V: 3, RequestID: randomID(), Digest: digest("{}"), OperationJSON: "{}", Agent: "codex", Locator: ir.Locator, PID: ir.PID, Birth: ir.Birth, ParentPID: ir.ParentPID, ParentBirth: ir.ParentBirth, CreatedAt: ir.CreatedAt, ExpiresAt: ir.ExpiresAt, State: "pending", Pairs: cohort}
				ir.Pairs = cohort
				if command == "approval" {
					if err := s.writeJSON("approval-policy-v2.json", map[string]map[string]int64{legacy.PairID: {"codex": 1}}); err != nil {
						t.Fatal(err)
					}
					if err := s.writeJSON("approval-"+ar.RequestID+".json", ar); err != nil {
						t.Fatal(err)
					}
					revokeTestScope(t, s, legacy.PairID, ar.Agent, "")
				} else {
					if err := s.writeJSON("interaction-policy-v1.json", InteractionPolicy{legacy.PairID: {"claude": {"question": 1}}}); err != nil {
						t.Fatal(err)
					}
					if err := s.writeJSON("interaction-"+ir.RequestID+".json", ir); err != nil {
						t.Fatal(err)
					}
					revokeTestScope(t, s, legacy.PairID, ir.Agent, ir.Kind)
				}
				if rows, err := readAccess(s); err != nil || rows[modern.PairID] != grant {
					t.Fatal("changed another Pair's activation", err)
				}
				if command == "approval" {
					saved, err := approvalRead(s, ar.RequestID)
					if err != nil {
						t.Fatal(err)
					}
					if remaining != "original" {
						if saved.State != "released" || saved.OperationJSON != "" {
							t.Fatal("last approval grant retained", saved.State)
						}
						return
					}
					if !reflect.DeepEqual(ar, saved) {
						t.Fatal("altered the surviving original approval")
					}
				} else {
					saved, err := interactionRead(s, ir.RequestID)
					if err != nil {
						t.Fatal(err)
					}
					if remaining != "original" {
						if saved.State != "native_cancelled" || saved.RequestJSON != "" {
							t.Fatal("last interaction grant retained", saved.State)
						}
						return
					}
					if !reflect.DeepEqual(ir, saved) {
						t.Fatal("altered the surviving original interaction or its owner token")
					}
				}
				decide := func(p Pair) error {
					if command == "interaction" {
						f := interactionTestFrame(p, ir)
						_, err := interactionCommand(t.Context(), s, api, "respond", bytes.NewReader(framed(f)))
						return err
					}
					f := ApprovalFrame{V: 3, PairID: p.PairID, RequestID: ar.RequestID, Digest: ar.Digest, DecisionID: randomID(), Action: "allow_once", PolicyGeneration: 3, ExpiresAt: ar.ExpiresAt}
					key, _ := decode64(p.EncryptionKey, 32)
					f.Proof, _ = approvalMAC(key, f)
					_, err := approvalCommand(t.Context(), s, api, "decide", bytes.NewReader(framed(f)))
					return err
				}
				if decide(legacy) == nil {
					t.Fatal("revoked Pair still claimed the request")
				}
				if err := decide(modern); err != nil {
					t.Fatal("surviving original Pair lost its decision", err)
				}
				if decide(modern) == nil {
					t.Fatal("one request accepted a second decision")
				}
			})
		}
	}
}
