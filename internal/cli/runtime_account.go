package cli

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"time"
)

const runtimeAccessCapability = "management.access/v1"
const runtimeJobCapability = "quick.result/v1"

type runtimeJobLookup struct {
	Identity  quickResultIdentity `json:"identity"`
	ResultKey string              `json:"result_key"`
}

func parseRuntimeAccountRequest(q *runtimeBusinessRequest, raw json.RawMessage, e runtimeBusinessEnvelope, p Pair) error {
	invalid := errors.New("runtime_business_request_invalid")
	if len(raw) > 8192 {
		return invalid
	}
	if q.Capability == runtimeJobCapability {
		var job runtimeJobLookup
		if decodeQuickResultObject(raw, &job) != nil || !job.Identity.valid() || job.Identity.InstallationID != e.InstallationID {
			return invalid
		}
		if _, err := decode64(job.ResultKey, 32); err != nil {
			return invalid
		}
		q.jobLookup = &job
	} else {
		var access accessFrame
		if decodeQuickResultObject(raw, &access) != nil || access.Pair != e.PairID || access.Installation != e.InstallationID ||
			access.Origin != p.APIURL || (q.Operation == "restrict" && (access.Enabled == nil || access.PiGate == nil || *access.PiGate)) {
			return invalid
		}
		q.access = &access
	}
	return nil
}

func inspectExistingJob(ctx context.Context, s Store, p Pair, operation string, job runtimeJobLookup) (any, error) {
	row, err := getQuickJob(s, job.Identity)
	if err != nil || row.PairID != "" && row.PairID != p.PairID || subtle.ConstantTimeCompare([]byte(row.KeyDigest), []byte(digest(job.ResultKey))) != 1 {
		return nil, errors.New("job_unavailable")
	}
	if err = checkFreshRuntimeBusinessGrant(ctx, s); err != nil {
		return nil, err
	}
	var result any
	switch operation {
	case "read":
		result, err = readQuickResult(ctx, s, bytes.NewReader(interactionFrameBytes(job.Identity)), time.Now)
	case "status", "cancel":
		result, err = quickStatus(ctx, s, job.Identity, operation == "cancel")
	default:
		return nil, errors.New("invalid_request")
	}
	// Preserve the original native error code for the client's typed result UI.
	reply := map[string]any{"v": 1, "server_time": time.Now().Unix()}
	if err != nil {
		reply["error"] = safeCode(err.Error())
	} else {
		reply["receipt"] = result
		if status, ok := result.(quickJobReply); ok && operation == "status" && status.State == "running" {
			if live, ok := readQuickProgress(ctx, row); ok && checkFreshRuntimeBusinessGrant(ctx, s) == nil {
				reply["live"] = live
				reply["server_time"] = time.Now().Unix()
			}
		}
	}
	return reply, nil
}
