package cli

import (
	"encoding/json"
	"os"
	"testing"
)

func TestRuntimePresenceWire(t *testing.T) {
	data, err := os.ReadFile("../../testdata/runtime-presence-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Key       []byte `json:"key_bytes"`
		Origin    string
		Challenge runtimePresenceChallenge
		Receipt   runtimePresenceReceipt
	}
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	key := v.Key
	now := v.Challenge.IssuedAt
	r, err := signRuntimePresenceReceipt(key, v.Origin, v.Challenge, v.Receipt.RunEpoch, v.Receipt.StopGeneration, now)
	if err != nil || r != v.Receipt {
		t.Fatalf("receipt does not match vector: %v", err)
	}
	for _, mutate := range []func(*runtimePresenceChallenge){
		func(c *runtimePresenceChallenge) { c.Type = "presence_receipt" },
		func(c *runtimePresenceChallenge) { c.PairID = c.RuntimeID },
		func(c *runtimePresenceChallenge) { c.InstallationID = c.RuntimeID },
		func(c *runtimePresenceChallenge) { c.GrantGeneration++ },
		func(c *runtimePresenceChallenge) { c.CredentialGeneration++ },
		func(c *runtimePresenceChallenge) { c.Nonce = c.PairID },
		func(c *runtimePresenceChallenge) { c.Deadline++ },
		func(c *runtimePresenceChallenge) { c.Proof = r.Proof },
	} {
		c := v.Challenge
		mutate(&c)
		if verifyRuntimePresenceChallenge(key, v.Origin, c, now) {
			t.Fatal("accepted modified challenge")
		}
	}
	if verifyRuntimePresenceChallenge(key, "https://other.invalid", v.Challenge, now) ||
		verifyRuntimePresenceChallenge(key, v.Origin, v.Challenge, v.Challenge.Deadline) ||
		verifyRuntimePresenceChallenge(key, v.Origin, v.Challenge, now-1) {
		t.Fatal("scope or freshness bypass")
	}
}
