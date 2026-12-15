package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"
)

type runtimeDoctorFrame struct {
	V           int                  `json:"v"`
	Scope       string               `json:"scope,omitempty"`
	Agent       string               `json:"agent,omitempty"`
	OperationID string               `json:"operation_id,omitempty"`
	Expires     int64                `json:"expires_at,omitempty"`
	Repair      *doctorRepairRequest `json:"repair,omitempty"`
}

func parseRuntimeDoctorFrame(op string, raw []byte) (*runtimeDoctorFrame, error) {
	var f runtimeDoctorFrame
	var fields map[string]json.RawMessage
	if len(raw) <= 4096 && decodeQuickResultObject(raw, &fields) == nil && decodeQuickResultObject(raw, &f) == nil && f.V == 1 {
		switch op {
		case "inspect":
			if len(fields) == 2 && (f.Scope == "all" || f.Scope == "integrations" || f.Scope == "agents" || f.Scope == "diagnostics") ||
				len(fields) == 3 && f.Scope == "agent" && interactionAgent(f.Agent) {
				return &f, nil
			}
		case "send", "status":
			if len(fields) == 4 && runtimeBusinessUUID(f.OperationID) && f.Expires > 0 && f.Expires <= 1<<53-1 {
				var repair doctorRepairRequest
				if decodeQuickResultObject(fields["repair"], &repair) == nil && repair.valid() {
					return &f, nil
				}
			}
		}
	}
	return nil, errors.New("runtime_doctor_frame_invalid")
}

type doctorClaim = managementClaim[doctorRepairReceipt]
type doctorOperationResult = managementResult[doctorRepairReceipt]

func handleRuntimeDoctor(ctx context.Context, s Store, api API, p Pair, op string, f runtimeDoctorFrame) (any, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, errors.New("runtime_executable_unavailable")
	}
	if err = refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
		return nil, err
	}
	if op == "inspect" {
		if err := checkFreshRuntimeBusinessGrant(ctx, s); err != nil {
			return nil, err
		}
		seedAgentWatch(ctx, s, f.Agent)
		var result any
		switch f.Scope {
		case "agents":
			result, err = discoverAgents(ctx, s)
			if err != nil {
				return nil, err
			}
		case "integrations":
			result = reconcile(ctx, s, exe, true)
		case "diagnostics":
			// The host settings button also shows outbox counts. The caller's Pair
			// is the only authorized outbox and the only pairing status it may read.
			state, err := status(ctx, s, api, p.PairID, false)
			if err != nil {
				return nil, errors.New("runtime_doctor_unavailable")
			}
			result = map[string]any{"v": 1, "version": version, "capabilities": state["capabilities"],
				"health": state["health"], "outbox": state["outbox"], "pairs": []map[string]any{
					{"pair_id": p.PairID, "status": state["status"], "local_status": state["local_status"]},
				}}
		default:
			r, err := diagnose(ctx, s, nil, api, exe, doctorOptions{Scope: f.Scope, Agent: f.Agent, Pair: p.PairID})
			if err != nil {
				return nil, errors.New("runtime_doctor_unavailable")
			}
			// Reserve the enclosing {"ok":true,"result":...} and its newline.
			r.LimitOutput(runtimeBusinessInnerLimit - 32)
			result = r
		}
		if err := refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
			return nil, err
		}
		return result, checkFreshRuntimeBusinessGrant(ctx, s)
	}
	c := newManagementClaim[doctorRepairReceipt](s, api, p, doctorJournalKind, f.OperationID, f.Expires, f)
	out, err := c.result(ctx, f.OperationID, nil)
	if err != nil || op == "status" || out.State != "not_seen" {
		return out, err
	}
	now := time.Now().Unix()
	if f.Expires <= now || f.Expires > now+30 {
		return nil, errors.New("runtime_request_expired")
	}
	path, err := runningInstallImage()
	if err != nil || !runtimeProcessImage(ctx, os.Getpid(), path) {
		return nil, errors.New("runtime_executable_changed")
	}
	receipt := doctorRepairWithClaim(ctx, s, exe, *f.Repair, c)
	if c.err != nil {
		return nil, c.err
	}
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), runtimeReceiptBudget)
	defer cancel()
	out, err = c.result(persist, f.OperationID, &receipt)
	if err != nil {
		return nil, err
	}
	if err = refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
		return nil, err
	}
	return out, checkFreshRuntimeBusinessGrant(ctx, s)
}

// Paired trusted SSH recovery carries the same frozen frame as WSS. Bind it
// to the local installation and verify the live cloud grant before a result or
// a write, even when the original request was submitted on another transport.
func doctorOperationFrame(ctx context.Context, s Store, api API, op string, in io.Reader) (any, error) {
	q, p, ctx, err := pairedManagementFrame(ctx, s, runtimeDoctorCapability, op, in)
	if err != nil {
		return nil, err
	}
	f, err := parseRuntimeDoctorFrame(op, q)
	if err != nil {
		return nil, err
	}
	return handleRuntimeDoctor(ctx, s, api, p, op, *f)
}
