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
		if q.Operation == "page" {
			var page struct {
				Identity     json.RawMessage `json:"identity"`
				ResultKey    string          `json:"result_key"`
				Offset       *int64          `json:"offset"`
				MaxBytes     json.RawMessage `json:"max_bytes"`
				Tail         *bool           `json:"tail"`
				StreamFrames json.RawMessage `json:"stream_frames"`
			}
			page.Tail = new(bool)
			if decodeQuickResultObject(raw, &page) != nil || decodeQuickResultObject(page.Identity, &job.Identity) != nil ||
				page.Offset == nil || *page.Offset < 0 || *page.Offset > 1<<53-1 || page.Tail == nil {
				return invalid
			}
			limit := new(quickOutputPage)
			if page.MaxBytes != nil && (json.Unmarshal(page.MaxBytes, &limit) != nil || limit == nil || *limit < 0 || *limit > quickOutputPage) {
				return invalid
			}
			if *page.Tail && (page.MaxBytes == nil || *limit == 0) {
				return invalid
			}
			q.jobPage = quickPageRequest{offset: *page.Offset, maxBytes: *limit, tail: *page.Tail}
			if page.StreamFrames != nil {
				if !*page.Tail || json.Unmarshal(page.StreamFrames, &q.jobPage.streamFrames) != nil ||
					q.jobPage.streamFrames < 1 || q.jobPage.streamFrames > quickStreamMaxFrames {
					return invalid
				}
			}
			job.ResultKey = page.ResultKey
		} else if decodeQuickResultObject(raw, &job) != nil {
			return invalid
		}
		if !job.Identity.valid() || job.Identity.InstallationID != e.InstallationID {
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
	if err != nil || !row.permitsRuntimePair(p.PairID) || subtle.ConstantTimeCompare([]byte(row.KeyDigest), []byte(digest(job.ResultKey))) != 1 {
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

// The foreground tracking lease is deliberately shorter than a background
// job's timeout. Only authenticated reads of the original job can renew it.
// A stop or expiration cannot be reversed by a late page.
const foregroundLeaseSeconds = 60

func renewQuickLease(ctx context.Context, s Store, r quickJobRecord) error {
	now := time.Now().Unix()
	if r.LeaseUntil == 0 || r.LeaseUntil > now+foregroundLeaseSeconds-5 {
		return nil
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return errQuickProgress
	}
	defer unlock()
	current, err := getQuickJob(s, r.quickResultIdentity)
	now = time.Now().Unix()
	if err != nil || current.WorkerBirth != r.WorkerBirth || current.Worker != r.Worker || current.State != "running" || current.Stop || current.LeaseUntil <= now {
		return nil
	}
	if err := runtimeBusinessClaim(ctx, s); err != nil {
		return err
	}
	current.LeaseUntil = now + foregroundLeaseSeconds
	if current.save(s) != nil {
		return errQuickProgress
	}
	return nil
}

func readRuntimeOutput(ctx context.Context, s Store, p Pair, job runtimeJobLookup, request quickPageRequest) (any, error) {
	r, err := getQuickJob(s, job.Identity)
	key, keyErr := decode64(job.ResultKey, 32)
	if err != nil || keyErr != nil || r.SubmitProtocol != 3 || r.RuntimePairID != p.PairID || !r.permitsRuntimePair(p.PairID) ||
		subtle.ConstantTimeCompare([]byte(r.KeyDigest), []byte(digest(job.ResultKey))) != 1 {
		return nil, errors.New("job_unavailable")
	}
	defer clear(key)
	if err := checkFreshRuntimeBusinessGrant(ctx, s); err != nil {
		return nil, err
	}
	var page quickPage
	switch {
	case quickRunning(r.State) && !sameQuickProcess(r.Worker, r.WorkerBirth):
		// A stale record cannot keep an App polling a missing socket forever.
		err = errors.New("job_unavailable")
	case r.State == "running":
		// Sample before the page so later bytes still trigger a change.
		g, _ := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
		if _, watch := ctx.Value(runtimeWatchContextKey{}).(runtimeWatchSink); watch && g != nil && request.maxBytes > 0 {
			if live, ok := readQuickProgress(ctx, r); ok {
				g.watchDigest = "running:" + live.Nonce
			}
		}
		page, err = readQuickLiveOutput(ctx, r, key, request)
		if err == nil {
			err = renewQuickLease(ctx, s, r)
		}
	case r.State == "accepted":
		err = errQuickProgress
	case r.OccurredAt <= 0 || r.State == "unknown":
		err = errors.New("job_unavailable")
	case r.OccurredAt <= time.Now().Add(-quickResultLifetime).Unix():
		err = errors.New("job_expired")
	default:
		page, err = readQuickArchive(s, r, key, request)
	}
	if e := checkFreshRuntimeBusinessGrant(ctx, s); e != nil {
		return nil, e
	}
	reply := map[string]any{"v": 1, "server_time": time.Now().Unix()}
	if err != nil {
		reply["error"] = safeCode(err.Error())
		return reply, nil
	}
	reply["receipt"] = r.quickJobReply
	reply["offset"], reply["bytes_seen"] = page.Offset, page.Seen
	reply["output"], reply["stderr_mask"], reply["truncated"] = page.Output, page.Mask, page.Offset > request.offset
	return reply, nil
}
