package cli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mobterm/mobterm-cli/internal/doctor"
)

func TestRuntimeDoctorOperationRestoresOriginalAcrossTransports(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	installation, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	p := testPair(installation, "https://doctor.invalid")
	p2 := p
	p2.PairID = randomID()
	for _, pair := range []Pair{p, p2} {
		if err = s.savePair(t.Context(), pair); err != nil {
			t.Fatal(err)
		}
	}
	fx := replyFixture{s: s, pairs: []Pair{p, p2}, api: API{&http.Client{}}}
	r := businessRuntimeFixture(t, fx, []string{runtimeDoctorCapability})
	path, err := configPath("codex")
	if err != nil {
		t.Fatal(err)
	}
	if err = ensureDir(filepath.Dir(path), false); err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	old, owned, err := editCodex([]byte("model='keep'\n"), "install", path, exe, HookRecord{})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.writeJSON("hooks-codex.json", owned); err != nil {
		t.Fatal(err)
	}
	writeLayoutFile(t, path, old, 0600)
	key, _ := decode64(p.EncryptionKey, 32)
	call := func(op string, frame runtimeDoctorFrame) runtimeBusinessReply {
		t.Helper()
		now := time.Now().Unix()
		e := runtimeBusinessEnvelope{Type: "business_request", V: 1, RuntimeID: r.ID, InstallationID: installation, PairID: p.PairID,
			RequestID: newRuntimeUUID(), CredentialGeneration: r.CredentialGeneration, GrantGeneration: r.Grants[p.PairID].Generation,
			RunEpoch: r.Epoch, StopGeneration: r.Generation, Capability: runtimeDoctorCapability, Operation: op, IssuedAt: now, Deadline: now + 30}
		raw, err := json.Marshal(map[string]any{"capability": e.Capability, "operation": op, "frame": frame})
		if err != nil {
			t.Fatal(err)
		}
		e, err = sealRuntimeBusiness(key, p.APIURL, e, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		receipt := readBusinessWebSocket(t, fx, r, e)
		if receipt.RequestID != e.RequestID {
			t.Fatal("wrong request ID")
		}
		raw, err = openRuntimeBusiness(key, p.APIURL, receipt)
		var b runtimeBusinessReply
		if err != nil || json.Unmarshal(raw, &b) != nil {
			t.Fatal("unreadable receipt", err)
		}
		return b
	}
	inspect := runtimeDoctorFrame{V: 1, Scope: "agent", Agent: "codex"}
	result := call("inspect", inspect)
	var report doctor.Report
	if !result.OK || json.Unmarshal(result.Result, &report) != nil || len(report.Actions) != 1 {
		t.Fatal("diagnosis missing repair", result.Error)
	}
	action := report.Actions[0]
	f := runtimeDoctorFrame{V: 1, OperationID: newRuntimeUUID(), Expires: time.Now().Unix() + 25, Repair: &doctorRepairRequest{1, action.ID, action.Scope, report.Target, action.Plan}}
	var applied doctorOperationResult
	ws := call("send", f)
	if !ws.OK || json.Unmarshal(ws.Result, &applied) != nil || applied.State != "completed" || applied.Receipt == nil || applied.Receipt.Status != "manual_required" {
		t.Fatal("missing original repair", ws.Error, string(ws.Result))
	}
	pathNode, _ := doctorNode(path)
	checkSSH := func(pair, op string, frame runtimeDoctorFrame, want string) {
		t.Helper()
		value, err := doctorOperationFrame(t.Context(), s, fx.api, op, bytes.NewReader(framed(map[string]any{"v": 1, "pair_id": pair, "frame": frame})))
		if err != nil {
			t.Fatal(err)
		}
		res := value.(doctorOperationResult)
		if res.State != want || res.ID != f.OperationID || want == "completed" && (res.Receipt == nil || *res.Receipt != *applied.Receipt) {
			t.Fatal(res)
		}
	}
	checkSSH(p.PairID, "status", f, "completed")
	checkSSH(p.PairID, "send", f, "completed")
	checkSSH(p2.PairID, "status", f, "not_seen")
	if current, _ := doctorNode(path); current != pathNode {
		t.Fatal("replayed a completed repair")
	}
	ws = call("status", f)
	if !bytes.Equal(ws.Result, resultBytes(t, applied)) {
		t.Fatalf("original result changed: %s", ws.Result)
	}
	recheck := call("inspect", inspect)
	if !recheck.OK || json.Unmarshal(recheck.Result, &report) != nil || len(report.Actions) != 0 {
		t.Fatal("recheck still requires repair")
	}
	changed := *f.Repair
	changed.Plan = digest("other")
	f.Repair = &changed
	if b := call("send", f); b.Error != "runtime_operation_conflict" {
		t.Fatal("accepted changed input", b.Error)
	}
	clean := call("inspect", runtimeDoctorFrame{V: 1, Scope: "integrations"})
	var inv reconcileReceipt
	if !clean.OK || json.Unmarshal(clean.Result, &inv) != nil || inv.Operation != "check" || len(inv.Agents) != 4 {
		t.Fatal("invalid integration summary")
	}
	g := r.Grants[p.PairID]
	g.Capabilities = nil
	r.Grants[p.PairID] = g
	if err := saveRuntimeRecord(s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	check := call("status", f)
	if check.OK || check.Error != "runtime_capability_not_authorized" {
		t.Fatal("revoked lookup exposed result", check.Error)
	}
}

func resultBytes(t *testing.T, result any) []byte {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestRuntimeDoctorRejectsUnboundDispatch(t *testing.T) {
	for _, raw := range []string{`{"v":1,"scope":"agent","agent":"arbitrary"}`, `{"v":1,"scope":"all","command":"x"}`, `{"v":1,"scope":"agent","agent":"pi","agent":"codex"}`, `{"v":1,"scope":"all","operation_id":"x"}`, `{"v":1,"scope":"integrations","agent":"codex"}`, strings.Repeat(" ", 4097)} {
		if _, err := parseRuntimeDoctorFrame("inspect", []byte(raw)); err == nil {
			t.Fatal("accepted invalid Doctor selection")
		}
	}
}
