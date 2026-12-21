package cli

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

type sessionServiceKey struct{}

func validSessionFields(raw []byte) bool {
	var fields map[string]json.RawMessage
	if len(raw) > maxFrame || json.Unmarshal(raw, &fields) != nil || len(fields) == 0 {
		return false
	}
	for _, v := range fields {
		if string(v) == "null" || string(v) == `""` {
			return false
		}
	}
	return true
}

func parseRuntimeSession(raw []byte, e runtimeBusinessEnvelope, p Pair) (*agentSessionIPC, error) {
	var frame struct {
		Operation string          `json:"operation"`
		Request   json.RawMessage `json:"request"`
	}
	var q agentSessionRequest
	invalid := errors.New("runtime_business_request_invalid")
	if decodeQuickResultObject(raw, &frame) != nil || !validSessionFields(frame.Request) ||
		decodeQuickResultObject(frame.Request, &q) != nil || !q.valid(frame.Operation) ||
		q.Pair != e.PairID || q.Installation != e.InstallationID || q.Pair != p.PairID ||
		q.Installation != p.InstallationID || q.Origin != strings.TrimSuffix(p.APIURL, "/") {
		return nil, invalid
	}
	required := "send"
	switch frame.Operation {
	case "inspect", "status":
		required = frame.Operation
	case "start":
		// Never create a legacy interactive TUI from the relay.
		if q.V != 2 {
			return nil, invalid
		}
	}
	if e.Operation != required {
		return nil, invalid
	}
	return &agentSessionIPC{frame.Operation, q}, nil
}

func runRuntimeSession(ctx context.Context, s Store, api API, f agentSessionIPC) (agentSessionReceipt, error) {
	srv, ok := ctx.Value(sessionServiceKey{}).(*agentSessionService)
	if !ok || srv.store.Dir != s.Dir || srv.ctx.Err() != nil {
		return agentSessionReceipt{}, errors.New("runtime_unavailable")
	}
	if f.Request.V == 1 {
		if err := refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
			return agentSessionReceipt{}, err
		}
	}
	return srv.execute(ctx, api, f.Operation, f.Request), nil
}
