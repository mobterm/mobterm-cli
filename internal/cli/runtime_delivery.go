package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

type runtimeDeliveryFrame struct {
	V       int    `json:"v"`
	Action  string `json:"action,omitempty"`
	ID      string `json:"operation_id,omitempty"`
	Expires int64  `json:"expires_at,omitempty"`
}

func parseRuntimeDeliveryFrame(op string, raw []byte) (*runtimeDeliveryFrame, error) {
	var f runtimeDeliveryFrame
	var fields map[string]json.RawMessage
	if len(raw) <= 4096 && decodeQuickResultObject(raw, &fields) == nil && decodeQuickResultObject(raw, &f) == nil && f.V == 1 {
		if op == "inspect" && len(fields) == 1 {
			return &f, nil
		}
		actionAllowed := op == "status" || op == "sync" && f.Action == "refresh" || op == "send" && f.Action != "refresh"
		if len(fields) == 4 && actionAllowed && runtimeBusinessUUID(f.ID) && f.Expires > 0 && f.Expires <= 1<<53-1 &&
			(f.Action == "test" || f.Action == "refresh" || f.Action == "flush") {
			return &f, nil
		}
	}
	return nil, errors.New("runtime_delivery_frame_invalid")
}

func deliveryGate(ctx context.Context) *runtimeBusinessGate {
	if gate, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate); ok && gate.Capability == runtimeDeliveryCapability {
		return gate
	}
	return nil
}

// Outbox workers may refresh grants concurrently. Each keeps its own
// freshness timestamp and checks it under the native event lock.
func deliveryGrantContext(ctx context.Context, s Store, api API) (context.Context, error) {
	if gate := deliveryGate(ctx); gate != nil {
		copy := *gate
		ctx = context.WithValue(ctx, runtimeBusinessContextKey{}, &copy)
		return ctx, refreshRuntimeBusinessGrant(ctx, s, api)
	}
	return ctx, nil
}

func checkDeliveryGrant(ctx context.Context, s Store) error {
	if deliveryGate(ctx) != nil {
		return runtimeBusinessClaim(ctx, s)
	}
	return nil
}

// Native eligibility checks can outlast the snapshot used to claim an
// event. Check again before contacting the Pair API, outside the claim lock.
func checkDeliveryRequest(ctx context.Context, s Store, api API) error {
	gate := deliveryGate(ctx)
	if gate == nil {
		return nil
	}
	if !gate.cloudGrantFresh() {
		var err error
		ctx, err = deliveryGrantContext(ctx, s, api)
		if err != nil {
			return err
		}
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return checkDeliveryGrant(ctx, s)
}

// All fields are produced locally by the existing outbox code. Only the
// selected Pair's event receipt or bounded summary is returned or journaled.
type managedDeliveryReceipt struct {
	Pair   string         `json:"pair_id"`
	Action string         `json:"action"`
	Event  map[string]any `json:"event,omitempty"`
	Outbox map[string]any `json:"outbox,omitempty"`
	Error  string         `json:"error,omitempty"`
}

func handleRuntimeDelivery(ctx context.Context, s Store, api API, p Pair, op string, f runtimeDeliveryFrame) (any, error) {
	if err := refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
		return nil, err
	}
	if op == "inspect" {
		if err := checkFreshRuntimeBusinessGrant(ctx, s); err != nil {
			return nil, err
		}
		out, err := outboxSummary(ctx, s, p.PairID)
		if err != nil {
			return nil, err
		}
		if err = refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
			return nil, err
		}
		return managedDeliveryReceipt{Pair: p.PairID, Action: "inspect", Outbox: out}, checkFreshRuntimeBusinessGrant(ctx, s)
	}
	c := newManagementClaim[managedDeliveryReceipt](s, api, p, deliveryJournalKind, f.ID, f.Expires, f)
	out, err := c.result(ctx, f.ID, nil)
	if err != nil || op == "status" || out.State != "not_seen" {
		return out, err
	}
	if f.Expires > time.Now().Unix()+30 {
		return nil, errors.New("runtime_request_expired")
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return nil, err
	}
	ok := c.acquire(ctx)
	unlock()
	if !ok {
		if c.err != nil {
			return nil, c.err
		}
		return c.result(ctx, f.ID, nil)
	}
	res := managedDeliveryReceipt{Pair: p.PairID, Action: f.Action}
	if f.Action == "test" {
		// The operation is also the native source identity. The normal outbox
		// freezes one event and one envelope for retries to the notification API.
		var d delivery
		d, err = enqueueDelivery(ctx, s, p, "test", f.ID, Locator{V: 1, InstallationID: p.InstallationID, Backend: "test"}, "")
		if err == nil {
			res.Event = deliveryResult(d)
			if d.State == "pending" {
				res.Event, err = deliverOne(ctx, s, api, d)
			}
		}
	} else {
		var result map[string]any
		result, err = flushOutbox(ctx, s, api, p.PairID, f.Action == "refresh")
		res.Outbox, _ = result["outbox"].(map[string]any)
	}
	if err != nil {
		res.Error = safeCode(err.Error())
	}
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), runtimeReceiptBudget)
	defer cancel()
	out, err = c.result(persist, f.ID, &res)
	if err != nil {
		return nil, err
	}
	if err = refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
		return nil, err
	}
	return out, checkFreshRuntimeBusinessGrant(ctx, s)
}

func deliveryOperationFrame(ctx context.Context, s Store, api API, op string, in io.Reader) (any, error) {
	q, p, ctx, err := pairedManagementFrame(ctx, s, runtimeDeliveryCapability, op, in)
	if err != nil {
		return nil, err
	}
	f, err := parseRuntimeDeliveryFrame(op, q)
	if err != nil {
		return nil, err
	}
	return handleRuntimeDelivery(ctx, s, api, p, op, *f)
}
