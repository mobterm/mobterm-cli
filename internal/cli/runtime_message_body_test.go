package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRuntimeNotificationBodyWireVector(t *testing.T) {
	var vector struct {
		Origin           string
		Request, Receipt runtimeBusinessEnvelope
		RequestPlaintext string `json:"request_plaintext"`
		ReceiptPlaintext string `json:"receipt_plaintext"`
	}
	raw, err := os.ReadFile(testdataDir + "/runtime-notification-body-v1.json")
	if err != nil || json.Unmarshal(raw, &vector) != nil {
		t.Fatal("body page vector unavailable", err)
	}
	var original struct {
		Key string `json:"key_base64"`
	}
	raw, err = os.ReadFile(testdataDir + "/message-body-v1.json")
	if err != nil || json.Unmarshal(raw, &original) != nil {
		t.Fatal("native key fixture unavailable", err)
	}
	key, err := decode64(original.Key, 32)
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range []struct {
		envelope  runtimeBusinessEnvelope
		plaintext string
	}{
		{vector.Request, vector.RequestPlaintext}, {vector.Receipt, vector.ReceiptPlaintext},
	} {
		plain, err := openRuntimeBusiness(key, vector.Origin, sample.envelope)
		if err != nil || string(plain) != sample.plaintext {
			t.Fatal("independent body wire vector mismatch", err)
		}
	}
}

func TestRuntimeNotificationBodyReadsOnlyBoundPages(t *testing.T) {
	fx := newReplyFixture(t)
	r := businessRuntimeFixture(t, fx, []string{runtimeBodyCapability})
	p := fx.pairs[0]
	text := strings.Repeat("x", runtimeBodyPageBytes-1) + "🙂\nend"
	body := newAssistantBody(text)
	delivery, err := enqueueBodyDelivery(t.Context(), fx.s, p, "turn_completed", "paged fixture", fx.l, "pi", "summary", nil, &body)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := decode64(p.EncryptionKey, 32)
	request := signedBodyFrame(t, p, *delivery.Envelope)
	now := time.Now().Unix()
	template := runtimeBusinessEnvelope{Type: "business_request", V: 1, RuntimeID: r.ID, InstallationID: r.Installation,
		PairID: p.PairID, CredentialGeneration: r.CredentialGeneration, GrantGeneration: r.Grants[p.PairID].Generation,
		RunEpoch: r.Epoch, StopGeneration: r.Generation, Capability: runtimeBodyCapability, Operation: "read", IssuedAt: now - 5, Deadline: now + 25}
	read := func(frame any, viaSocket bool) (runtimeBusinessReply, runtimeBodyPageResponse) {
		t.Helper()
		e := template
		e.RequestID = newRuntimeUUID()
		plain, err := json.Marshal(map[string]any{"capability": e.Capability, "operation": e.Operation, "frame": frame})
		if err != nil {
			t.Fatal(err)
		}
		e, err = sealRuntimeBusiness(key, r.APIURL, e, plain, nil)
		if err != nil {
			t.Fatal(err)
		}
		var receipt runtimeBusinessEnvelope
		if viaSocket {
			receipt = readBusinessWebSocket(t, fx, r, e)
		} else {
			answer, _, _ := callBusinessFixture(t, fx, r, e)
			receipt = *answer
		}
		if receipt.RequestID != e.RequestID {
			t.Fatal("receipt changed request identity")
		}
		raw, err := openRuntimeBusiness(key, r.APIURL, receipt)
		var response runtimeBusinessReply
		var page runtimeBodyPageResponse
		if err != nil || decodeQuickResultObject(raw, &response) != nil ||
			(response.OK && decodeQuickResultObject(response.Result, &page) != nil) {
			t.Fatal("invalid encrypted page receipt", err)
		}
		return response, page
	}
	var assembled []byte
	original := readTestBody(t, fx.s, request)
	for _, offset := range []int{0, runtimeBodyPageBytes} {
		request = signedBodyFrame(t, p, *delivery.Envelope)
		response, page := read(map[string]any{"request": request, "offset": offset}, true)
		b, err := base64.StdEncoding.DecodeString(page.Base64)
		if err != nil || !response.OK || page.Status != "available" || page.bodyIdentity != request.bodyIdentity ||
			page.Offset != offset || page.Bytes != len(text) || page.Digest != original.Digest || page.Expires != original.Expires ||
			!bytes.Equal(b, []byte(text)[offset:min(len(text), offset+runtimeBodyPageBytes)]) {
			t.Fatal("bound page differed from the native read", offset, page.Status, response.Error, err)
		}
		assembled = append(assembled, b...)
	}
	readPool, err := loadRuntimeBusinessJournal(fx.s, digest(r.APIURL), runtimeReadJournal, time.Now().Unix())
	if err != nil || len(readPool.Attempts) != 2 {
		t.Fatal("pages did not use their isolated read budget", err)
	}
	if string(assembled) != text || digest(string(assembled)) != original.Digest {
		t.Fatal("byte ranges changed multi-byte UTF-8")
	}
	for _, frame := range []any{
		map[string]any{"request": request}, map[string]any{"request": request, "offset": nil},
		map[string]any{"request": request, "offset": -1}, map[string]any{"request": request, "offset": len(text)},
		map[string]any{"request": request, "offset": 0, "path": "unbound"},
		map[string]any{"request": request, "offset": 0.5},
	} {
		if response, page := read(frame, false); response.OK || page.Base64 != "" {
			t.Fatal("invalid page frame returned content")
		}
	}
	invalidProof := request
	invalidProof.Nonce = randomID()
	if response, page := read(map[string]any{"request": invalidProof, "offset": 0}, false); !response.OK || page.Status != "denied" || page.Base64 != "" {
		t.Fatal("failed native proof returned content", page.Status)
	}
	changed := *delivery.Envelope
	changed.Ciphertext += "x"
	wrongEnvelope := signedBodyFrame(t, p, changed)
	if response, page := read(map[string]any{"request": wrongEnvelope, "offset": 0}, false); !response.OK || page.Status != "denied" || page.Base64 != "" {
		t.Fatal("unbound envelope returned content", page.Status)
	}
	expired := request
	expired.Expires = now - 1
	expired.Proof, _ = bodyMAC(key, expired)
	if response, _ := read(map[string]any{"request": expired, "offset": 0}, false); response.OK {
		t.Fatal("expired signed request accepted")
	}
	other := signedBodyFrame(t, fx.pairs[1], *delivery.Envelope)
	if response, _ := read(map[string]any{"request": other, "offset": 0}, false); response.OK {
		t.Fatal("mixed outer and inner Pair accepted")
	}
	base := fx.api.Client.Transport
	fx.api.Client.Transport = releaseTransport(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/grants/") {
			return &http.Response{StatusCode: http.StatusForbidden, Header: make(http.Header), Body: http.NoBody}, nil
		}
		return base.RoundTrip(req)
	})
	if response, _ := read(map[string]any{"request": request, "offset": 0}, false); response.OK || response.Error != "runtime_cloud_grant_unconfirmed" {
		t.Fatal("body read without a current cloud grant", response.Error)
	}
	grant := r.Grants[p.PairID]
	grant.Capabilities = []string{runtimeStatusCapability}
	r.Grants[p.PairID] = grant
	if err := saveRuntimeRecord(fx.s, digest(r.APIURL), r); err != nil {
		t.Fatal(err)
	}
	if response, _ := read(map[string]any{"request": request, "offset": 0}, false); response.OK || response.Error != "runtime_capability_not_authorized" {
		t.Fatal("body read without explicit local grant", response.Error)
	}
}
