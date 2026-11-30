package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const runtimeBusinessJournalLimit = 4 << 20

type runtimeBusinessAttempt struct {
	Digest   string                   `json:"digest"`
	Recorded int64                    `json:"recorded_at"`
	Receipt  *runtimeBusinessEnvelope `json:"receipt,omitempty"`
}

type runtimeBusinessJournal struct {
	V        int                               `json:"v"`
	Attempts map[string]runtimeBusinessAttempt `json:"attempts"`
}

func runtimeBusinessJournalPath(s Store, key string) string {
	return filepath.Join(s.Dir, "runtime-v1", key+".business")
}

func loadRuntimeBusinessJournal(s Store, key string, now int64) (runtimeBusinessJournal, error) {
	j := runtimeBusinessJournal{V: 1, Attempts: make(map[string]runtimeBusinessAttempt)}
	err := doctorReadJSON(runtimeBusinessJournalPath(s, key), runtimeBusinessJournalLimit, &j)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil || j.V != 1 || j.Attempts == nil || len(j.Attempts) > 1024 {
		return j, errors.New("runtime_journal_unavailable")
	}
	for id, a := range j.Attempts {
		if !bodyHashPattern.MatchString(id) || !bodyHashPattern.MatchString(a.Digest) || a.Recorded <= 0 {
			return j, errors.New("runtime_journal_invalid")
		}
		if a.Recorded+86400 <= now {
			delete(j.Attempts, id)
		} else if a.Recorded+600 <= now && a.Receipt != nil {
			a.Receipt = nil
			j.Attempts[id] = a
		}
	}
	return j, nil
}

func saveRuntimeBusinessJournal(s Store, key string, j runtimeBusinessJournal) error {
	raw, err := json.Marshal(j)
	if err != nil || len(raw) > runtimeBusinessJournalLimit {
		return errors.New("runtime_journal_capacity")
	}
	return atomicWrite(runtimeBusinessJournalPath(s, key), raw, 0600)
}

type runtimeBusinessGate struct {
	Key          string
	Envelope     runtimeBusinessEnvelope
	Capability   string
	Pair         Pair
	CloudChecked time.Time
}

type runtimeBusinessContextKey struct{}

// Caller holds Store.lock. This is also the final, linearized check immediately
// before the ordinary reply or append handler persists its original source claim.
// Trusted SSH callers have no Runtime context and retain their existing behavior.
func runtimeBusinessClaim(ctx context.Context, s Store) error {
	g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok {
		return nil
	}
	if g.Envelope.Operation == "send" && (g.CloudChecked.IsZero() || time.Since(g.CloudChecked) > 2*time.Second) {
		return errors.New("runtime_cloud_grant_unconfirmed")
	}
	return runtimeBusinessLocalCheck(ctx, s)
}

func runtimeBusinessLocalCheck(ctx context.Context, s Store) error {
	g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok {
		return nil
	}
	if ctx.Err() != nil || time.Now().Unix() >= g.Envelope.Deadline {
		return errors.New("runtime_request_expired")
	}
	r, err := readRuntimeRecord(s, g.Key)
	if err != nil || r.ID != g.Envelope.RuntimeID || r.Installation != g.Envelope.InstallationID ||
		r.Epoch != g.Envelope.RunEpoch || r.Generation != g.Envelope.StopGeneration ||
		r.CredentialGeneration != g.Envelope.CredentialGeneration || r.ManualStop {
		return errors.New("runtime_epoch_changed")
	}
	p, err := replyPair(s, g.Pair.PairID)
	grant := r.Grants[g.Pair.PairID]
	if err != nil || p != g.Pair || grant.Generation != g.Envelope.GrantGeneration ||
		grant.KeyDigest != digest(p.EncryptionKey) || !slices.Contains(grant.Capabilities, g.Capability) {
		return errors.New("runtime_capability_not_authorized")
	}
	return nil
}

// Refresh immediately before taking the native source claim lock. This never
// holds a local lock while doing network I/O. Cloud revocation and native I/O
// are not one transaction; a fresh snapshot narrows that unavoidable boundary.
func refreshRuntimeBusinessGrant(ctx context.Context, s Store, api API) error {
	g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok || g.Envelope.Operation != "send" {
		return nil
	}
	r, err := readRuntimeRecord(s, g.Key)
	if err != nil {
		return errors.New("runtime_cloud_grant_unconfirmed")
	}
	checkedAt := time.Now()
	g.CloudChecked = time.Time{}
	check, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	url := r.APIURL + "/runtime/v1/connect/" + r.ID + "/grants/" + g.Pair.PairID
	raw, err := runtimeCredentialRequest(check, api.Client, http.MethodGet, url, r.Connector, nil)
	var grant struct {
		PairID               string   `json:"pair_id"`
		RuntimeID            string   `json:"runtime_id"`
		InstallationID       string   `json:"installation_id"`
		CredentialGeneration int64    `json:"credential_generation"`
		GrantGeneration      int64    `json:"grant_generation"`
		Enabled              bool     `json:"enabled"`
		Capabilities         []string `json:"capabilities"`
	}
	if err != nil || decodeQuickResultObject(raw, &grant) != nil || !grant.Enabled ||
		grant.PairID != g.Pair.PairID || grant.RuntimeID != g.Envelope.RuntimeID ||
		grant.InstallationID != g.Envelope.InstallationID || grant.CredentialGeneration != g.Envelope.CredentialGeneration ||
		grant.GrantGeneration != g.Envelope.GrantGeneration || !validRuntimeCapabilities(grant.Capabilities) ||
		!slices.Contains(grant.Capabilities, g.Capability) {
		return errors.New("runtime_cloud_grant_unconfirmed")
	}
	// Charge network time against the snapshot's two-second claim budget.
	// A slow response must not create an additional authorization lease.
	g.CloudChecked = checkedAt
	return nil
}

func parseRuntimeBusinessRequest(raw []byte, e runtimeBusinessEnvelope, p Pair) (runtimeBusinessRequest, error) {
	var q runtimeBusinessRequest
	var wire struct {
		Capability string          `json:"capability"`
		Operation  string          `json:"operation"`
		Frame      json.RawMessage `json:"frame"`
	}
	if len(raw) > runtimeBusinessInnerLimit || decodeQuickResultObject(raw, &wire) != nil ||
		decodeQuickResultObject(wire.Frame, &q.Frame) != nil {
		return q, errors.New("runtime_business_request_invalid")
	}
	q.Capability, q.Operation = wire.Capability, wire.Operation
	if (q.Operation != "inspect" && q.Operation != "send" && q.Operation != "status") ||
		(q.Capability != "agent.reply/v1" && q.Capability != "agent.append/v2") ||
		q.Capability != e.Capability || q.Operation != e.Operation ||
		q.Frame.Origin != strings.TrimSuffix(p.APIURL, "/") || q.Frame.Pair != e.PairID || q.Frame.Installation != e.InstallationID {
		return q, errors.New("runtime_business_request_invalid")
	}
	if q.Capability == "agent.reply/v1" && q.Frame.V == 1 {
		return q, verifyReply(q.Operation, q.Frame, p)
	}
	if q.Capability == "agent.append/v2" && q.Frame.V == 2 {
		return q, verifyAppend(q.Operation, q.Frame, p)
	}
	return q, errors.New("runtime_capability_mismatch")
}

// One transport request can invoke a native handler at most once. The native
// handler independently arbitrates source/Decision claims with every SSH caller.
// A disconnected controller, unknown result or daemon crash never causes replay.
func handleRuntimeBusiness(ctx context.Context, s Store, key string, connected runtimeRecord, api API, raw []byte) (*runtimeBusinessEnvelope, error) {
	var e runtimeBusinessEnvelope
	var fields map[string]json.RawMessage
	if len(raw) > runtimeBusinessLimit || interactionJSON(raw, &fields) != nil || len(fields) != 16 ||
		bytes.Equal(bytes.TrimSpace(fields["stop_generation"]), []byte("null")) ||
		decodeQuickResultObject(raw, &e) != nil || e.Type != "business_request" ||
		e.RuntimeID != connected.ID || e.InstallationID != connected.Installation || e.CredentialGeneration != connected.CredentialGeneration {
		return nil, errors.New("runtime_envelope_invalid")
	}
	p, err := replyPair(s, e.PairID)
	if err != nil || p.InstallationID != e.InstallationID || strings.TrimSuffix(p.APIURL, "/") != connected.APIURL {
		return nil, errors.New("runtime_pair_unavailable")
	}
	keyBytes, err := decode64(p.EncryptionKey, 32)
	if err != nil {
		return nil, errors.New("runtime_key_invalid")
	}
	plain, err := openRuntimeBusiness(keyBytes, connected.APIURL, e)
	if err != nil {
		return nil, err
	}
	fail := func(failure error) (*runtimeBusinessEnvelope, error) {
		out, err := runtimeBusinessReceipt(keyBytes, connected.APIURL, e, nil, failure)
		return &out, err
	}
	now := time.Now().Unix()
	if now >= e.Deadline {
		return fail(errors.New("runtime_request_expired"))
	}
	if e.IssuedAt > now {
		return fail(errors.New("runtime_clock_skew"))
	}
	q, err := parseRuntimeBusinessRequest(plain, e, p)
	if err != nil {
		return fail(err)
	}
	deadline := time.Unix(min(e.Deadline, q.Frame.Expires), 0)
	if budget := time.Now().Add(10 * time.Second); budget.Before(deadline) {
		deadline = budget
	}
	requestCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	requestCtx = context.WithValue(requestCtx, runtimeBusinessContextKey{}, &runtimeBusinessGate{Key: key, Envelope: e, Capability: q.Capability, Pair: p})
	id := digest(e.PairID + "\n" + e.RequestID)
	canonical, _ := json.Marshal(e)
	requestDigest := digest(string(canonical))
	unlock, err := s.lock(requestCtx)
	if err != nil {
		return fail(errors.New("runtime_busy"))
	}
	if err = runtimeBusinessLocalCheck(requestCtx, s); err != nil {
		unlock()
		return fail(err)
	}
	j, err := loadRuntimeBusinessJournal(s, key, now)
	if err != nil {
		unlock()
		return fail(err)
	}
	if attempt, exists := j.Attempts[id]; exists {
		unlock()
		if attempt.Digest != requestDigest {
			return fail(errors.New("runtime_request_conflict"))
		}
		if attempt.Receipt != nil {
			return attempt.Receipt, nil
		}
		return fail(errors.New("runtime_delivery_unknown"))
	}
	if len(j.Attempts) >= 1024 {
		unlock()
		return fail(errors.New("runtime_journal_capacity"))
	}
	// Reserve room for a maximum-size encrypted response before admitting work.
	currentBytes, _ := json.Marshal(j)
	if len(currentBytes)+4*runtimeBusinessLimit+4096 > runtimeBusinessJournalLimit {
		unlock()
		return fail(errors.New("runtime_journal_capacity"))
	}
	j.Attempts[id] = runtimeBusinessAttempt{Digest: requestDigest, Recorded: now}
	err = saveRuntimeBusinessJournal(s, key, j)
	unlock()
	if err != nil {
		return fail(err)
	}
	// The dispatcher cannot reach configure, reopen, authorize, navigation,
	// arbitrary executables, or caller-selected native endpoints.
	result, operationErr := replyCommand(requestCtx, s, api, q.Operation, bytes.NewReader(interactionFrameBytes(q.Frame)))
	out, err := runtimeBusinessReceipt(keyBytes, connected.APIURL, e, result, operationErr)
	if err != nil {
		return nil, err
	}
	// Losing the connection or reaching a deadline does not erase the result.
	persist, done := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer done()
	unlock, err = s.lock(persist)
	if err != nil {
		return nil, errors.New("runtime_receipt_unconfirmed")
	}
	defer unlock()
	j, err = loadRuntimeBusinessJournal(s, key, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	a, exists := j.Attempts[id]
	if !exists || a.Digest != requestDigest {
		return nil, errors.New("runtime_request_conflict")
	}
	a.Receipt = &out
	j.Attempts[id] = a
	if err = saveRuntimeBusinessJournal(s, key, j); err != nil {
		return nil, errors.New("runtime_receipt_unconfirmed")
	}
	return &out, nil
}
