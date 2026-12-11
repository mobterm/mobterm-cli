package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"time"
)

type managementResult[T any] struct {
	V       int    `json:"v"`
	ID      string `json:"operation_id"`
	State   string `json:"state"`
	Receipt *T     `json:"receipt,omitempty"`
}

type managementEntry[T any] struct {
	Owner   string `json:"owner"`
	Digest  string `json:"digest"`
	Created int64  `json:"created_at"`
	Receipt *T     `json:"receipt,omitempty"`
}

const doctorJournalKind runtimeJournalKind = ".doctor"
const deliveryJournalKind runtimeJournalKind = ".delivery"
const managementOperationLimit = 1024

// Logical claims and receipts share the configuration lock with their native writers.
type managementJournal[T any] struct {
	V       int                           `json:"v"`
	Kind    runtimeJournalKind            `json:"kind"`
	Entries map[string]managementEntry[T] `json:"entries"`
}

func loadManagementOperations[T any](s Store, key string, kind runtimeJournalKind, now int64) (managementJournal[T], error) {
	var j managementJournal[T]
	err := doctorReadJSON(runtimeBusinessJournalPath(s, key, kind), 2<<20, &j)
	if errors.Is(err, os.ErrNotExist) {
		return managementJournal[T]{V: 1, Kind: kind, Entries: map[string]managementEntry[T]{}}, nil
	}
	if err != nil || j.Kind != kind || j.V != 1 || j.Entries == nil || len(j.Entries) > managementOperationLimit {
		return j, errors.New("runtime_operations_unavailable")
	}
	for id, op := range j.Entries {
		if !bodyHashPattern.MatchString(id) || !bodyHashPattern.MatchString(op.Digest) || !bodyHashPattern.MatchString(op.Owner) || op.Created <= 0 {
			return j, errors.New("runtime_operations_unavailable")
		}
		if op.Created+86400 <= now {
			delete(j.Entries, id)
		}
	}
	return j, nil
}

// The daemon's periodic timer runs under Store.lock. Expiry applies even
// when the Pair is offline and no new operations arrive.
func compactManagementJournal(s Store, key string, kind runtimeJournalKind, now int64) error {
	j, err := loadManagementOperations[json.RawMessage](s, key, kind, 0)
	if err != nil {
		return err
	}
	before := len(j.Entries)
	for id, e := range j.Entries {
		if e.Created+86400 <= now {
			delete(j.Entries, id)
		}
	}
	if len(j.Entries) == before {
		return nil
	}
	return j.save(s, key, kind)
}

func (j managementJournal[T]) save(s Store, key string, kind runtimeJournalKind) error {
	raw, err := json.Marshal(j)
	if err != nil || len(raw) > 2<<20 {
		return errors.New("runtime_operations_capacity")
	}
	return atomicWrite(runtimeBusinessJournalPath(s, key, kind), raw, 0600)
}

type managementClaim[T any] struct {
	kind                  runtimeJournalKind
	store                 Store
	api                   API
	key, id, owner, input string
	expires               int64
	acquired              bool
	err                   error
}

func newManagementClaim[T any](s Store, api API, p Pair, kind runtimeJournalKind, id string, expires int64, frame any) *managementClaim[T] {
	owner := digest(strings.Join([]string{p.APIURL, p.InstallationID, p.PairID, digest(p.EncryptionKey)}, "\n"))
	raw, _ := json.Marshal(frame)
	return &managementClaim[T]{kind: kind, store: s, api: api, key: digest(strings.TrimSuffix(p.APIURL, "/")), id: digest(owner + "\n" + id), owner: owner, input: digest(string(raw)), expires: expires}
}

func (c *managementClaim[T]) prepare(ctx context.Context) bool {
	c.err = refreshRuntimeBusinessGrant(ctx, c.store, c.api)
	return c.err == nil
}

// With the native store lock held, compare the grant, frozen input and
// original operation and persist the claim before the first managed write.
func (c *managementClaim[T]) acquire(ctx context.Context) bool {
	if time.Now().Unix() >= c.expires {
		c.err = errors.New("runtime_request_expired")
		return false
	}
	c.err = runtimeBusinessClaim(ctx, c.store)
	if c.err != nil {
		return false
	}
	_, c.acquired, c.err = c.record(nil, true)
	return c.acquired && c.err == nil
}

// Under Store.lock, load or claim the original operation. Only its claimant
// may complete a pending write. A stale preflight can record a terminal
// result if nobody else already claimed the same operation.
func (c *managementClaim[T]) record(receipt *T, create bool) (managementEntry[T], bool, error) {
	now := time.Now().Unix()
	j, err := loadManagementOperations[T](c.store, c.key, c.kind, now)
	if err != nil {
		return managementEntry[T]{}, false, err
	}
	entry, exists := j.Entries[c.id]
	if exists {
		if entry.Digest != c.input || entry.Owner != c.owner {
			return entry, false, errors.New("runtime_operation_conflict")
		}
		if receipt == nil || !c.acquired || entry.Receipt != nil {
			return entry, false, nil
		}
	} else {
		if !create {
			return entry, false, nil
		}
		size := 0
		for _, other := range j.Entries {
			if other.Owner == c.owner {
				size++
			}
		}
		if len(j.Entries) >= managementOperationLimit || size >= managementOperationLimit*3/4 {
			return entry, false, errors.New("runtime_operations_capacity")
		}
		entry = managementEntry[T]{Owner: c.owner, Digest: c.input, Created: now}
	}
	entry.Receipt = receipt
	j.Entries[c.id] = entry
	err = j.save(c.store, c.key, c.kind)
	return entry, !exists && err == nil, err
}

func (c *managementClaim[T]) result(ctx context.Context, id string, receipt *T) (managementResult[T], error) {
	out := managementResult[T]{V: 1, ID: id, State: "not_seen"}
	unlock, err := c.store.lock(ctx)
	if err != nil {
		return out, err
	}
	defer unlock()
	// Record a completed mutation even when its original grant has since
	// expired. A subsequent lookup always checks current authority.
	if !c.acquired || receipt == nil {
		if err = runtimeBusinessClaim(ctx, c.store); err != nil {
			return out, err
		}
	}
	entry, _, err := c.record(receipt, receipt != nil)
	if entry.Digest == "" && time.Now().Unix() >= c.expires {
		out.State = "expired"
	}
	if entry.Digest != "" {
		out.State = "unknown"
		if entry.Receipt != nil {
			out.State, out.Receipt = "completed", entry.Receipt
		}
	}
	return out, err
}

func pairedManagementFrame(ctx context.Context, s Store, capability, op string, in io.Reader) (json.RawMessage, Pair, context.Context, error) {
	var q struct {
		V      int             `json:"v"`
		PairID string          `json:"pair_id"`
		Frame  json.RawMessage `json:"frame"`
	}
	if readStrictFrame(ctx, in, &q, 8192) != nil || q.V != 1 || !opaqueID.MatchString(q.PairID) {
		return nil, Pair{}, ctx, errors.New("runtime_management_frame_invalid")
	}
	p, err := replyPair(s, q.PairID)
	if err != nil {
		return nil, Pair{}, ctx, err
	}
	key := digest(strings.TrimSuffix(p.APIURL, "/"))
	r, err := readRuntimeRecord(s, key)
	if err != nil || r.Installation != p.InstallationID {
		return nil, Pair{}, ctx, errors.New("runtime_capability_not_authorized")
	}
	e := runtimeBusinessEnvelope{RuntimeID: r.ID, InstallationID: p.InstallationID, PairID: p.PairID,
		CredentialGeneration: r.CredentialGeneration, GrantGeneration: r.Grants[p.PairID].Generation,
		RunEpoch: r.Epoch, StopGeneration: r.Generation, Operation: op, Deadline: time.Now().Unix() + 30}
	ctx = context.WithValue(ctx, runtimeBusinessContextKey{}, &runtimeBusinessGate{TrustedLocal: true, Key: key, Envelope: e, Capability: capability, Pair: p})
	return q.Frame, p, ctx, nil
}
