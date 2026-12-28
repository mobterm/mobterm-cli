package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestWorkspaceUploadWindowAndResume(t *testing.T) {
	f := newWorkspaceFixture(t)
	data := bytes.Repeat([]byte{0xff}, 2*workspaceChunk+17)
	upload := f.frame("upload", nil)
	upload.Name, upload.MIME, upload.Bytes = "content.bin", "application/octet-stream", int64(len(data))
	upload.AttachmentID, upload.SourceSHA256 = newRuntimeUUID(), nativeDigest(data)
	chunk := func(offset int) workspaceRequestFrame {
		q := upload
		q.Operation = newRuntimeUUID()
		q.Offset = int64(offset)
		q.Data = base64.StdEncoding.EncodeToString(data[offset:min(len(data), offset+workspaceChunk)])
		return q
	}
	q := chunk(workspaceChunk)
	raw, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseAgentWorkspace(raw, "send"); err == nil {
		t.Fatal("upload accepted as ordinary send")
	}
	if got := f.relay(t, "upload", q); got.State != "completed" || got.Offset != 0 {
		t.Fatal("advanced past a gap", got.State, got.Offset)
	}
	status := f.frame("upload_status", nil)
	status.AttachmentID, status.SourceSHA256 = q.AttachmentID, q.SourceSHA256
	if got := f.call(t, "inspect", status); got.BufferedOffset != workspaceChunk || got.Offset != 0 || got.Bytes != upload.Bytes || got.SourceSHA256 != q.SourceSHA256 {
		t.Fatal("lost buffered range")
	}
	other := status
	other.Pair = f.pair[1].PairID
	if got := f.call(t, "inspect", other); got.Error != "upload_unavailable" {
		t.Fatal("cross-pair status")
	}
	other = status
	other.SourceSHA256 = digest("wrong")
	if got := f.call(t, "inspect", other); got.Error != "upload_unavailable" {
		t.Fatal("wrong source")
	}
	for _, offset := range []int{workspaceChunk, 2 * workspaceChunk} {
		if got := f.call(t, "upload", chunk(offset)); got.Error != "upload_mismatch" {
			t.Fatal("accepted overlapping or out-of-window data", offset)
		}
	}
	if got := f.relay(t, "upload", chunk(0)); got.Offset != 2*workspaceChunk {
		t.Fatal("missing cumulative receipt", got.Error, got.Offset)
	}
	lookup := workspaceRequestFrame{agentSessionID: q.agentSessionID}
	if got := f.call(t, "status", lookup); got.Offset != 0 || got.AttachmentID != q.AttachmentID {
		t.Fatal("original receipt changed")
	}
	if got := f.call(t, "inspect", status); got.Offset != 2*workspaceChunk || got.BufferedOffset != 0 {
		t.Fatal("resume changed offset")
	}
	if got := f.call(t, "upload", chunk(2*workspaceChunk)); got.Offset != upload.Bytes {
		t.Fatal("final hash or length mismatch", got.Error)
	}
	upload.AttachmentID = newRuntimeUUID()
	upload.SourceSHA256 = digest("other")
	upload.Bytes = 1
	upload.Data = "YQ=="
	if got := f.call(t, "upload", upload); got.Error != "upload_mismatch" {
		t.Fatal("bad content hash accepted")
	}
	if got := f.call(t, "upload", chunk(0)); got.Error != "invalid_upload" {
		t.Fatal("inconsistent extent")
	}
}

func TestWorkspaceFileEnvelopeBounds(t *testing.T) {
	for _, row := range []struct {
		op    string
		reply bool
		large bool
	}{
		{"upload", true, false}, {"upload", false, true}, {"download", true, true}, {"download", false, false},
		{"send", false, false}, {"inspect", true, false},
	} {
		e := runtimeBusinessEnvelope{Type: "business_request", Operation: row.op, Capability: runtimeAgentWorkspace}
		if row.reply {
			e.Type = "business_receipt"
		}
		if (e.ciphertextLimit() == (400<<10)+16) != row.large || (workspaceWireLimit(row.op, row.reply) == 384<<10) != row.large {
			t.Fatalf("incorrect bounds %v", row)
		}
	}
}

func TestWorkspaceBinaryFrameRejectsAmbiguity(t *testing.T) {
	e := runtimeBusinessEnvelope{Capability: runtimeAgentWorkspace, Operation: "upload", Type: "business_request"}
	for _, raw := range [][]byte{nil, {0, 0, 0, 0, 0}, {0, 0, 0, 1, 1}, {255, 255, 255, 255, 42}, append([]byte{0, 0, 0, 1, 1}, make([]byte, workspaceChunk+1)...)} {
		if _, _, err := splitWorkspaceBinary(raw); err == nil {
			t.Fatal("accepted invalid binary length")
		}
	}
	for _, meta := range []string{
		`{"capability":"agent.workspace/v1","operation":"upload","frame":{"data":"YQ=="}}`,
		`{"capability":"agent.workspace/v1","operation":"upload","frame":{"v":1,"v":1}}`,
	} {
		raw, err := workspaceBinaryFrame([]byte(meta), []byte("A"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseRuntimeBusinessRequest(raw, e, Pair{}); err == nil {
			t.Fatal("ambiguous metadata")
		}
	}
}
