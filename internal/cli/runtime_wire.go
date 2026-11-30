package cli

import (
	"crypto/hmac"
	"encoding/base64"
	"errors"
	"strconv"
)

type runtimePresenceChallenge struct {
	Type                 string `json:"type"`
	PairID               string `json:"pair_id"`
	RuntimeID            string `json:"runtime_id"`
	InstallationID       string `json:"installation_id"`
	Nonce                string `json:"nonce"`
	GrantGeneration      int64  `json:"grant_generation"`
	CredentialGeneration int64  `json:"credential_generation"`
	IssuedAt             int64  `json:"issued_at"`
	Deadline             int64  `json:"deadline"`
	Proof                string `json:"proof"`
}

type runtimePresenceReceipt struct {
	runtimePresenceChallenge
	RunEpoch       string `json:"run_epoch"`
	StopGeneration int64  `json:"stop_generation"`
}

func presenceProof(key []byte, origin string, f runtimePresenceChallenge, epoch string, stop int64) (string, error) {
	if !validRuntimeOrigin(origin) || len(key) != 32 || !opaqueID.MatchString(f.PairID) || !opaqueID.MatchString(f.RuntimeID) || !opaqueID.MatchString(f.InstallationID) ||
		!opaqueID.MatchString(f.Nonce) || f.GrantGeneration < 1 || f.CredentialGeneration < 1 || f.IssuedAt <= 0 ||
		f.Deadline <= f.IssuedAt || f.Deadline-f.IssuedAt != 30 {
		return "", errors.New("invalid runtime presence identity")
	}
	n := func(i int64) string { return strconv.FormatInt(i, 10) }
	fields := []string{"mobterm/runtime/presence/1/" + f.Type, origin, f.RuntimeID,
		f.InstallationID, f.PairID, f.Nonce, n(f.CredentialGeneration), n(f.GrantGeneration), n(f.IssuedAt), n(f.Deadline)}
	switch f.Type {
	case "presence":
		if epoch != "" || stop != 0 {
			return "", errors.New("invalid challenge")
		}
	case "presence_receipt":
		if !opaqueID.MatchString(epoch) || stop < 0 {
			return "", errors.New("invalid runtime epoch")
		}
		fields = append(fields, epoch, n(stop))
	default:
		return "", errors.New("unsupported runtime message")
	}
	// Use the same length-prefixed encoding and HKDF primitive as replyProof,
	// with a dedicated direction-specific purpose and URL-safe result.
	mac, err := replyProof(key, f.PairID, fields)
	if err != nil {
		return "", err
	}
	sum, err := base64.StdEncoding.DecodeString(mac)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(sum), nil
}

func verifyRuntimePresenceChallenge(key []byte, origin string, f runtimePresenceChallenge, now int64) bool {
	if f.Type != "presence" || now < f.IssuedAt || now >= f.Deadline {
		return false
	}
	expected, err := presenceProof(key, origin, f, "", 0)
	return err == nil && hmac.Equal([]byte(expected), []byte(f.Proof))
}

func signRuntimePresenceReceipt(key []byte, origin string, f runtimePresenceChallenge, runEpoch string, stopGeneration, now int64) (runtimePresenceReceipt, error) {
	if !verifyRuntimePresenceChallenge(key, origin, f, now) {
		return runtimePresenceReceipt{}, errors.New("invalid runtime presence challenge")
	}
	f.Type = "presence_receipt"
	proof, err := presenceProof(key, origin, f, runEpoch, stopGeneration)
	if err != nil {
		return runtimePresenceReceipt{}, err
	}
	f.Proof = proof
	return runtimePresenceReceipt{f, runEpoch, stopGeneration}, nil
}
