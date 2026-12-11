package cli

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A management Pair can restrict native policy and inspect a job submitted by
// the existing trusted path only with that job's own result key.
func TestRuntimeAccountUsesSignedNativePolicyAndOriginalJob(t *testing.T) {
	fx := newReplyFixture(t)
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeAccessCapability, runtimeJobCapability})
	key, err := decode64(p.EncryptionKey, 32)
	if err != nil {
		t.Fatal(err)
	}
	call := func(capability, op string, frame any) runtimeBusinessReply {
		t.Helper()
		now := time.Now().Unix()
		e := runtimeBusinessEnvelope{Type: "business_request", V: 1, RuntimeID: r.ID, InstallationID: r.Installation, PairID: p.PairID,
			RequestID: newRuntimeUUID(), CredentialGeneration: r.CredentialGeneration, GrantGeneration: 1, RunEpoch: r.Epoch,
			StopGeneration: r.Generation, Capability: capability, Operation: op, IssuedAt: now, Deadline: now + 30}
		data, err := json.Marshal(map[string]any{"capability": capability, "operation": op, "frame": frame})
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := sealRuntimeBusiness(key, r.APIURL, e, data, nil)
		if err != nil {
			t.Fatal(err)
		}
		_, reply, _ := callBusinessFixture(t, fx, r, sealed)
		return reply
	}
	f := testAccessFrame(p, "", 0, 0, false, false)
	f.Proof, _ = f.proof(key, "configuration")
	if reply := call(runtimeAccessCapability, "inspect", f); !reply.OK {
		t.Fatal(reply.Error)
	}
	f = testAccessFrame(p, randomID(), 0, 0, false, false)
	f.Proof, _ = f.proof(key, "apply")
	if reply := call(runtimeAccessCapability, "restrict", f); !reply.OK {
		t.Fatal(reply.Error)
	}
	if reply := call(runtimeAccessCapability, "restrict", f); !reply.OK {
		t.Fatal(reply.Error)
	}
	t.Run("late uninstall fence preserves receipt and rejects another write", func(t *testing.T) {
		prior := f.Operation
		transport := fx.api.Client.Transport
		fence := filepath.Join(fx.s.Dir, uninstallFence)
		fx.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
			response, err := transport.RoundTrip(req)
			if err == nil && strings.Contains(req.URL.Path, "/grants/") {
				// Written after transport admission, while refreshing the cloud grant and before the native CAS.
				if err = os.WriteFile(fence, []byte("{}"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			return response, err
		})
		t.Cleanup(func() { fx.api.Client.Transport = transport; _ = os.Remove(fence) })
		candidate := testAccessFrame(p, randomID(), 1, 0, false, false)
		candidate.Proof, _ = candidate.proof(key, "apply")
		if reply := call(runtimeAccessCapability, "restrict", candidate); reply.OK || reply.Error != "uninstall_in_progress" {
			t.Fatalf("late fence failed: %+v", reply)
		}
		query := testAccessFrame(p, "", 0, 0, false, false)
		query.Proof, _ = query.proof(key, "configuration")
		response := call(runtimeAccessCapability, "inspect", query)
		var row struct {
			Operation string `json:"operation_id"`
		}
		if !response.OK || json.Unmarshal(response.Result, &row) != nil || row.Operation != prior {
			t.Fatalf("prior committed row unreadable: %s", response.Error)
		}
	})
	*f.Enabled = true
	f.Proof, _ = f.proof(key, "apply")
	if reply := call(runtimeAccessCapability, "restrict", f); reply.OK {
		t.Fatal("granted native authority through disable")
	}
	if validRuntimeOperation(runtimeJobCapability, "submit") {
		t.Fatal("job lookup accepted execution")
	}
	start := quickTestStart(p, 78, "true")
	row := quickJobRecord{quickJobReply: quickJobReply{quickResultIdentity: start.quickResultIdentity, State: "not_started", OccurredAt: time.Now().Unix()}, Owner: os.Getuid(), KeyDigest: digest(start.ResultKey), PairID: p.PairID}
	if err = row.save(fx.s); err != nil {
		t.Fatal(err)
	}
	lookup := runtimeJobLookup{Identity: start.quickResultIdentity, ResultKey: start.ResultKey}
	if reply := call(runtimeJobCapability, "status", lookup); !reply.OK {
		t.Fatal(reply.Error)
	}
	lookup.ResultKey = base64.StdEncoding.EncodeToString(make([]byte, 32))
	if reply := call(runtimeJobCapability, "cancel", lookup); reply.OK {
		t.Fatal("accepted a different job key")
	}
}

func TestRuntimeWorkspaceProjectsOnlyDirectoryFields(t *testing.T) {
	data := json.RawMessage(`{"version":"1.0.0","protocol":1,"workspaces":[],"tabs":[],"panes":[{"pane_id":"p","screen":"hidden"}],"agents":[],"history":"hidden"}`)
	result, err := directorySnapshot(data)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := result["history"]; ok {
		t.Fatal("returned history")
	}
	panes := result["panes"].([]map[string]json.RawMessage)
	if len(panes) != 1 || len(panes[0]) != 1 || string(panes[0]["pane_id"]) != "\"p\"" {
		t.Fatal("returned non-directory pane fields")
	}
	for _, raw := range []string{
		`{"protocol":{"data":"hidden"},"version":"1","workspaces":[],"tabs":[],"panes":[],"agents":[]}`,
		`{"protocol":1,"version":"1","workspaces":[],"tabs":[],"panes":[{"title":{"content":"hidden"}}],"agents":[]}`,
	} {
		if _, err := directorySnapshot(json.RawMessage(raw)); err == nil {
			t.Fatal("accepted nested opaque field")
		}
	}
}
