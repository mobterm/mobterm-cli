package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func quickRelayFrame(t *testing.T, q quickStart) map[string]json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(q)
	var fields map[string]json.RawMessage
	if err != nil || json.Unmarshal(raw, &fields) != nil {
		t.Fatal(err)
	}
	delete(fields, "challenge")
	delete(fields, "submit_until")
	return fields
}

func quickBackgroundStart(p Pair, n int, command string) quickStart {
	q := quickV3(p, n, command, "background", "")
	q.PairID, q.EventID, q.NotificationAuthority = p.PairID, randomID(), &quickNotificationAuthority{p.APIURL, 1, 1}
	q.RequestDigest = q.digest()
	return q
}

func TestRuntimeQuickSubmitFrame(t *testing.T) {
	p := testPair("install_fixture_0000000000000001", "https://fixture.invalid")
	e := runtimeBusinessEnvelope{Capability: runtimeSubmitV2, PairID: p.PairID, InstallationID: p.InstallationID, RequestID: newRuntimeUUID(), Deadline: time.Now().Unix() + 30}
	q := quickBackgroundStart(p, 901, "true")
	raw, _ := json.Marshal(quickRelayFrame(t, q))
	got, err := parseRuntimeQuickStart(raw, e, p)
	if err != nil || got.Challenge != e.RequestID || got.SubmitUntil != e.Deadline || got.digest() != q.RequestDigest {
		t.Fatal("invalid relay preparation", err)
	}
	for _, alter := range []func(*quickStart){
		func(x *quickStart) { x.InstallationID = randomID() },
		func(x *quickStart) { x.PairID = randomID() },
		func(x *quickStart) { x.NotificationAuthority.Origin = "https://other.invalid" },
		func(x *quickStart) { x.SubmitProtocol = 1 },
	} {
		x := quickBackgroundStart(p, 902, "true")
		alter(&x)
		x.RequestDigest = x.digest()
		raw, _ = json.Marshal(quickRelayFrame(t, x))
		if _, err := parseRuntimeQuickStart(raw, e, p); err == nil {
			t.Fatal("wrong target or protocol")
		}
	}
	for _, field := range []string{"challenge", "submit_until", "runtime", "dir", "env", "shell"} {
		bad := quickRelayFrame(t, q)
		bad[field] = json.RawMessage("null")
		raw, _ = json.Marshal(bad)
		if _, err := parseRuntimeQuickStart(raw, e, p); err == nil {
			t.Fatal("accepted client control field", field)
		}
	}
	retired, _ := json.Marshal(quickRelayFrame(t, quickTestStart(p, 902, "true")))
	if _, err := parseRuntimeQuickStart(retired, e, p); err == nil {
		t.Fatal("accepted an SSH submission on the relay")
	}
	if validRuntimeCapabilities([]string{runtimeSubmitV2}) || validRuntimeOperation(runtimeJobCapability, "send") ||
		validRuntimeOperation(runtimeSubmitV2, "status") {
		t.Fatal("result and submission grants mixed")
	}
}

func TestRuntimeQuickSubmitWSS(t *testing.T) {
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeJobCapability, runtimeSubmitV2})
	call := runtimeEventCaller(t, fx, r)
	t.Setenv("MOBTERM_QC_PARENT_ONLY", "synthetic")
	file := filepath.Join(t.TempDir(), "ran")
	command := fmt.Sprintf(`test "$PWD" = "$HOME" && test -z "$MOBTERM_CONFIG_DIR$MOBTERM_QC_PARENT_ONLY" && printf x >> '%s'`, strings.ReplaceAll(file, "'", "'\\''"))
	q := quickBackgroundStart(p, 903, command)
	q.PairID, q.EventID, q.NotificationAuthority = "", "", nil
	q.RequestDigest = q.digest()
	frame := quickRelayFrame(t, q)
	if reply := call(runtimeSubmitV2, "send", frame); reply.OK || reply.Error != "runtime_capability_not_authorized" {
		t.Fatal("unconfirmed grant", reply.Error)
	}
	grant := r.Grants[p.PairID]
	grant.Confirmed = true
	r.Grants[p.PairID] = grant
	if err := saveRuntimeRecord(fx.s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	// Change only the cloud record after persisting the host grant.
	r.Grants[p.PairID] = runtimeGrant{Generation: 1, Capabilities: []string{runtimeJobCapability}}
	if reply := call(runtimeSubmitV2, "send", frame); reply.OK || reply.Error != "runtime_cloud_grant_unconfirmed" {
		t.Fatal("submit without cloud authority", reply.Error)
	}
	r.Grants[p.PairID] = grant
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unauthorized job ran")
	}
	for i := 0; i < 2; i++ {
		reply := call(runtimeSubmitV2, "send", frame)
		var ack struct {
			quickJobReply
			PageLimits bool `json:"page_limits"`
			PageTail   bool `json:"page_tail"`
			PageStream bool `json:"page_stream"`
		}
		if !reply.OK || decodeQuickResultObject(reply.Result, &ack) != nil || ack.State != "accepted" || ack.quickResultIdentity != q.quickResultIdentity || !ack.PageLimits || !ack.PageTail || !ack.PageStream {
			t.Fatal("missing native ACK", i, reply.Error, ack.State, ack.Error)
		}
	}
	job := waitQuickJob(t, fx.s, q)
	if job.RuntimePairID != p.PairID || job.PairID != "" || job.Notification != nil || job.State != "succeeded" {
		t.Fatal("unexpected worker outcome", job.State)
	}
	data, err := os.ReadFile(file)
	if err != nil || string(data) != "x" {
		t.Fatal("worker environment or dedup", err)
	}
	lookup := runtimeJobLookup{Identity: q.quickResultIdentity, ResultKey: q.ResultKey}
	for _, op := range []string{"status", "read"} {
		if reply := call(runtimeJobCapability, op, lookup); !reply.OK {
			t.Fatal("missing original job", op, reply.Error)
		}
	}
	foreign := p
	foreign.PairID = randomID()
	if _, err := inspectExistingJob(t.Context(), fx.s, foreign, "status", lookup); err == nil {
		t.Fatal("unrelated Pair queried a silent job")
	}
}

func TestRuntimeQuickSubmitStoppedBeforeClaim(t *testing.T) {
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeJobCapability, runtimeSubmitV2})
	grant := r.Grants[p.PairID]
	grant.Confirmed = true
	r.Grants[p.PairID] = grant
	if err := saveRuntimeRecord(fx.s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	transport := fx.api.Client.Transport
	fx.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(req)
		if err == nil && strings.Contains(req.URL.Path, "/grants/") {
			stopped := r
			stopped.ManualStop = true
			if err := saveRuntimeRecord(fx.s, digest(r.APIURL), stopped); err != nil {
				t.Error(err)
			}
		}
		return resp, err
	})
	q := quickBackgroundStart(p, 904, "true")
	call := runtimeEventCaller(t, fx, r)
	if reply := call(runtimeSubmitV2, "send", quickRelayFrame(t, q)); reply.OK || reply.Error != "runtime_epoch_changed" {
		t.Fatal("did not recheck stop generation", reply.Error)
	}
	if _, err := getQuickJob(fx.s, q.quickResultIdentity); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("stopped runtime started work", err)
	}
}

func TestRuntimeQuickSubmitCancelOriginal(t *testing.T) {
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeJobCapability, runtimeSubmitV2})
	grant := r.Grants[p.PairID]
	grant.Confirmed = true
	r.Grants[p.PairID] = grant
	if err := saveRuntimeRecord(fx.s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	q := quickBackgroundStart(p, 905, "exec sleep 30")
	q.TimeoutSeconds = 30
	q.PairID, q.EventID, q.NotificationAuthority = "", "", nil
	q.RequestDigest = q.digest()
	call := runtimeEventCaller(t, fx, r)
	if reply := call(runtimeSubmitV2, "send", quickRelayFrame(t, q)); !reply.OK {
		t.Fatal("submission failed", reply.Error)
	}
	lookup := runtimeJobLookup{Identity: q.quickResultIdentity, ResultKey: q.ResultKey}
	if reply := call(runtimeJobCapability, "cancel", lookup); !reply.OK {
		t.Fatal("cancellation failed", reply.Error)
	}
	if job := waitQuickJob(t, fx.s, q); job.State != "stopped" {
		t.Fatal("wrong terminal status", job.State)
	}
}

// The detached worker may wait for the installation lock after the daemon
// received a valid cloud grant. Expiry or a changed Pair must stop the claim.
func TestRuntimeQuickSubmitWorkerProof(t *testing.T) {
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeJobCapability, runtimeSubmitV2})
	grant := r.Grants[p.PairID]
	grant.Confirmed = true
	r.Grants[p.PairID] = grant
	if err := saveRuntimeRecord(fx.s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	q := quickBackgroundStart(p, 906, "true")
	q.Challenge, q.SubmitUntil = newRuntimeUUID(), time.Now().Unix()+30
	proof := runtimeQuickProof{Envelope: runtimeBusinessEnvelope{
		InstallationID: r.Installation, RuntimeID: r.ID, PairID: p.PairID, RunEpoch: r.Epoch,
		GrantGeneration: grant.Generation, CredentialGeneration: r.CredentialGeneration, StopGeneration: r.Generation,
		Operation: "send", Capability: runtimeSubmitV2, RequestID: q.Challenge, Deadline: q.SubmitUntil},
		PairBinding: accessBinding(p), CloudChecked: time.Now(), Deadline: time.Now().Add(10 * time.Second)}
	unlock, err := fx.s.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if err := proof.check(t.Context(), fx.s, q); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*runtimeQuickProof){
		func(x *runtimeQuickProof) { x.CloudChecked = time.Now().Add(-runtimeGrantWindow) },
		func(x *runtimeQuickProof) { x.Deadline = time.Now().Add(-time.Second) },
		func(x *runtimeQuickProof) { x.Envelope.StopGeneration++ },
		func(x *runtimeQuickProof) { x.Envelope.GrantGeneration++ },
		func(x *runtimeQuickProof) { x.PairBinding = digest("replaced") },
	} {
		bad := proof
		change(&bad)
		if bad.check(t.Context(), fx.s, q) == nil {
			t.Fatal("worker accepted stale handoff")
		}
	}
}
