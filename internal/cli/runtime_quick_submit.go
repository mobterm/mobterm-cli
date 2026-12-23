package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"time"
)

const runtimeSubmitCapability = "quick.submit/v1"
const runtimeSubmitV2 = "quick.submit/v2"
const runtimeExecuteCapability = "quick.execute/v1"

func modernQuickCapability(capability string) bool {
	return capability == runtimeSubmitV2 || capability == runtimeExecuteCapability
}

func quickSubmissionCapability(capability string) bool {
	return capability == runtimeSubmitCapability || modernQuickCapability(capability)
}

func (q quickStart) capability() string {
	if q.SubmitProtocol == 2 {
		return runtimeSubmitCapability
	}
	if q.Mode == "foreground" {
		return runtimeExecuteCapability
	}
	return runtimeSubmitV2
}

func parseRuntimeQuickStart(raw json.RawMessage, e runtimeBusinessEnvelope, p Pair) (*quickStart, error) {
	var q quickStart
	var fields map[string]json.RawMessage
	invalid := errors.New("runtime_business_request_invalid")
	if decodeQuickResultObject(raw, &q) != nil || json.Unmarshal(raw, &fields) != nil ||
		fields["challenge"] != nil || fields["submit_until"] != nil || q.validate() != nil ||
		e.Capability != q.capability() || q.InstallationID != e.InstallationID || p.InstallationID != e.InstallationID || p.PairID != e.PairID {
		return nil, invalid
	}
	if q.SubmitProtocol == 2 {
		for _, field := range []string{"mode", "working_directory", "load_login_environment", "environment"} {
			if fields[field] != nil {
				return nil, invalid
			}
		}
	} else {
		var values map[string]*string
		if json.Unmarshal(fields["environment"], &values) != nil {
			return nil, invalid
		}
		for _, v := range values {
			if v == nil {
				return nil, invalid
			}
		}
	}
	if q.NotificationAuthority == nil {
		if fields["pair_id"] != nil || fields["event_id"] != nil || fields["notification_authority"] != nil {
			return nil, invalid
		}
	} else if q.PairID != p.PairID || q.NotificationAuthority.Origin != strings.TrimSuffix(p.APIURL, "/") ||
		decodeQuickResultObject(fields["notification_authority"], q.NotificationAuthority) != nil {
		return nil, invalid
	}
	q.Challenge, q.SubmitUntil = e.RequestID, e.Deadline
	return &q, nil
}

// Sent on the private worker pipe only. The worker rechecks the same grant
// and run under the native job lock without receiving any Pair credentials.
type runtimeQuickProof struct {
	Envelope     runtimeBusinessEnvelope
	PairBinding  string
	CloudChecked time.Time
	Deadline     time.Time
}

func (proof runtimeQuickProof) check(ctx context.Context, s Store, q quickStart) error {
	e := proof.Envelope
	p, err := replyPair(s, e.PairID)
	if err != nil || accessBinding(p) != proof.PairBinding || e.InstallationID != p.InstallationID ||
		e.Capability != q.capability() || e.Operation != "send" || e.RequestID != q.Challenge ||
		e.Deadline != q.SubmitUntil || time.Now().Before(proof.CloudChecked) || !time.Now().Before(proof.Deadline) {
		return errors.New("runtime_capability_not_authorized")
	}
	g := &runtimeBusinessGate{Key: digest(strings.TrimSuffix(p.APIURL, "/")), Capability: e.Capability,
		Envelope: e, Pair: p, CloudChecked: proof.CloudChecked}
	return runtimeBusinessClaim(context.WithValue(ctx, runtimeBusinessContextKey{}, g), s)
}

func submitRuntimeQuickJob(ctx context.Context, s Store, api API, q quickStart) (any, error) {
	g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	deadline, bounded := ctx.Deadline()
	if !ok || !bounded || g.Capability != q.capability() || g.TrustedLocal {
		return nil, errors.New("runtime_capability_not_authorized")
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, errors.New("worker_unavailable")
	}
	cmd := exec.Command(exe, "job", "worker")
	cmd.Dir = "/"
	cmd.Env = []string{"MOBTERM_CONFIG_DIR=" + s.Dir, "PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	if err := refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
		return nil, err
	}
	if err := checkFreshRuntimeBusinessGrant(ctx, s); err != nil {
		return nil, err
	}
	var launch *quickLaunch
	if q.SubmitProtocol == 3 {
		// The probe runs user startup code. Never do so before verifying the
		// grant, on an existing ID or while holding the shared store lock.
		if _, err := getQuickJob(s, q.quickResultIdentity); errors.Is(err, os.ErrNotExist) {
			launch, err = prepareQuickLaunch(ctx, q)
			if err != nil {
				return quickJobReply{quickResultIdentity: q.quickResultIdentity, State: "not_started", Error: safeCode(err.Error())}, nil
			}
			if err = refreshRuntimeBusinessGrant(ctx, s, api); err != nil {
				return nil, err
			}
			if err = checkFreshRuntimeBusinessGrant(ctx, s); err != nil {
				return nil, err
			}
		}
	}
	proof := runtimeQuickProof{Envelope: g.Envelope, PairBinding: accessBinding(g.Pair), CloudChecked: g.CloudChecked, Deadline: deadline}
	proof.Envelope.Ciphertext, proof.Envelope.Nonce = "", ""
	reply, err := handoffQuickWorker(ctx, cmd, quickWorkerPacket{quickStart: q, Runtime: &proof, Launch: launch})
	if err == nil && q.SubmitProtocol == 3 && reply.State == "accepted" {
		// This describes the daemon's page reader, not the persisted job.
		return struct {
			quickJobReply
			PageLimits bool `json:"page_limits"`
			PageTail   bool `json:"page_tail"`
			PageStream bool `json:"page_stream,omitempty"`
		}{reply, true, true, quickStreams(ctx) != nil}, nil
	}
	return reply, err
}
