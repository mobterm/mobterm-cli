package cli

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
)

const runtimeBusinessLimit = 256 << 10
const runtimeBusinessInnerLimit = 128 << 10

// Only v3 QuickCommand submissions carry up to a MiB of command text.
const runtimeQuickInnerLimit = 1536 << 10
const runtimeQuickWireLimit = 2112 << 10

const runtimeAgentWorkspace = "agent.workspace/v1"
const runtimeSessionCapability = "agent.session/v1"
const runtimeSourceCapability = "notification.source/v1"
const runtimeInteractionCapability = "agent.interaction/v1"
const runtimeInteractionV2 = "agent.interaction/v2"
const runtimeInteractionV3 = "agent.interaction/v3"
const runtimeDeliveryCapability = "notification.delivery/v1"
const runtimeIntegrationCapability = "management.integrations/v1"
const runtimeDoctorCapability = "management.doctor/v1"
const runtimeWorkspaceCapability = "workspace.directory/v1"
const runtimeInventoryCapability = "management.inventory/v1"
const runtimeStatusCapability = "runtime.status/v1"
const runtimeBodyCapability = "notification.body/v1"
const runtimeBodyPageBytes = 32 << 10

// Agent routes share the native verifier. Runtime status has its own
// parameterless schema and request/receipt key domains.
type runtimeBusinessRoute struct {
	version    int
	domain     string
	operations []string
	verify     func(string, replyFrame, Pair) error
}

var nativeOperations = []string{"inspect", "send", "status"}
var runtimeBusinessRoutes = map[string]runtimeBusinessRoute{
	runtimeAgentWorkspace:        {1, "agent-workspace", []string{"inspect", "send", "status", "upload", "download"}, nil},
	runtimeSessionCapability:     {1, "agent-session", nativeOperations, nil},
	runtimeAccessCapability:      {1, "access", []string{"inspect", "restrict"}, nil},
	runtimeJobCapability:         {1, "quick-result", []string{"read", "status", "cancel", "page"}, nil},
	runtimeSubmitCapability:      {1, "quick-submit", []string{"send"}, nil},
	runtimeSubmitV2:              {2, "quick-submit", []string{"send"}, nil},
	runtimeExecuteCapability:     {1, "quick-execute", []string{"send"}, nil},
	runtimeLifecycleCapability:   {1, "lifecycle", nativeOperations, nil},
	runtimeUpgradeCapability:     {1, "upgrade", nativeOperations, nil},
	runtimeSourceCapability:      {1, "notification-source", []string{"read"}, nil},
	runtimeInteractionCapability: {1, "agent-interaction", nativeOperations, nil},
	runtimeInteractionV2:         {2, "agent-interaction", nativeOperations, nil},
	runtimeInteractionV3:         {3, "agent-interaction", nativeOperations, nil},
	"agent.append/v2":            {2, "business", nativeOperations, verifyAppend},
	"agent.reply/v1":             {1, "business", nativeOperations, verifyReply},
	runtimeStatusCapability:      {1, "status", []string{"status"}, nil},
	runtimeBodyCapability:        {1, "notification-body", []string{"read"}, nil},
	runtimeDeliveryCapability:    {1, "notification-delivery", []string{"inspect", "send", "sync", "status"}, nil},
	runtimeDoctorCapability:      {1, "doctor", nativeOperations, nil},
	runtimeIntegrationCapability: {1, "integrations", nativeOperations, nil},
	runtimeInventoryCapability:   {1, "inventory", []string{"inspect"}, nil},
	runtimeWorkspaceCapability:   {1, "workspace-directory", []string{"read"}, nil},
}
var runtimeBusinessCapabilities = slices.Sorted(maps.Keys(runtimeBusinessRoutes))

func validRuntimeOperation(capability, op string) bool {
	route, ok := runtimeBusinessRoutes[capability]
	return ok && slices.Contains(route.operations, op)
}

// Only routing identity, capability and operation are public. Source, native
// target, decision, policy, activation and literal text remain in ciphertext.
type runtimeBusinessEnvelope struct {
	Type                 string `json:"type"`
	V                    int    `json:"v"`
	RuntimeID            string `json:"runtime_id"`
	InstallationID       string `json:"installation_id"`
	PairID               string `json:"pair_id"`
	RequestID            string `json:"request_id"`
	CredentialGeneration int64  `json:"credential_generation"`
	GrantGeneration      int64  `json:"grant_generation"`
	RunEpoch             string `json:"run_epoch"`
	StopGeneration       int64  `json:"stop_generation"`
	Capability           string `json:"capability"`
	Operation            string `json:"operation"`
	IssuedAt             int64  `json:"issued_at"`
	Deadline             int64  `json:"deadline"`
	Nonce                string `json:"nonce"`
	Ciphertext           string `json:"ciphertext"`
}

type runtimeBusinessRequest struct {
	agentWorkspace *workspaceRequestFrame
	session        *agentSessionIPC
	access         *accessFrame
	jobLookup      *runtimeJobLookup
	jobPage        quickPageRequest
	jobSubmit      *quickStart
	source         *runtimeSourceFrame
	event          *runtimeEventFrame
	lifecycle      *lifecycleFrame
	workspace      []runtimeWorkspaceRead
	Capability     string     `json:"capability"`
	Operation      string     `json:"operation"`
	Frame          replyFrame `json:"frame"`
	bodyPage       *runtimeBodyPage
	doctorFrame    *runtimeDoctorFrame
	integration    *runtimeIntegrationFrame
	deliveryFrame  *runtimeDeliveryFrame
}

type runtimeBodyPage struct {
	request bodyRequest
	offset  int
}

type runtimeBodyPageResponse struct {
	bodyResponse
	Offset int `json:"offset"`
}

type runtimeBusinessReply struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

func runtimeBusinessUUID(s string) bool {
	return notificationUUID.MatchString(s) && s == strings.ToLower(s)
}

func (e runtimeBusinessEnvelope) aad(origin string) ([]byte, string, error) {
	const maxExact = int64(1<<53 - 1)
	lifetime := int64(30)
	if e.Type == "runtime_snapshot" {
		if !(e.Capability == runtimeLifecycleCapability && e.Operation == "inspect" || e.Capability == runtimeStatusCapability && e.Operation == "status") {
			return nil, "", errors.New("runtime_envelope_invalid")
		}
		lifetime = runtimeSnapshotLifetime
	}
	if e.V != 1 || !validRuntimeOrigin(origin) || !opaqueID.MatchString(e.PairID) ||
		!opaqueID.MatchString(e.InstallationID) || !runtimeBusinessUUID(e.RuntimeID) ||
		!runtimeBusinessUUID(e.RequestID) || !runtimeBusinessUUID(e.RunEpoch) ||
		e.CredentialGeneration < 1 || e.CredentialGeneration > maxExact ||
		e.GrantGeneration < 1 || e.GrantGeneration > maxExact || e.StopGeneration < 0 || e.StopGeneration > maxExact ||
		!validRuntimeOperation(e.Capability, e.Operation) ||
		e.IssuedAt <= 0 || e.IssuedAt > maxExact-lifetime || e.Deadline != e.IssuedAt+lifetime {
		return nil, "", errors.New("runtime_envelope_invalid")
	}
	route := runtimeBusinessRoutes[e.Capability]
	// The legacy append v2 frame still uses the shared business/1 domain.
	version := 1
	if route.domain == "agent-interaction" || route.domain == "quick-submit" {
		version = route.version
	}
	domain := "mobterm/runtime/" + route.domain + "/" + strconv.Itoa(version) + "/"
	switch e.Type {
	case "business_request":
		domain += "request"
	case "business_receipt":
		domain += "receipt"
	case "workspace_stream":
		if e.Capability != runtimeAgentWorkspace || e.Operation != "inspect" {
			return nil, "", errors.New("runtime_message_unsupported")
		}
		domain += "stream"
	case "runtime_snapshot":
		domain += "snapshot"
	default:
		return nil, "", errors.New("runtime_message_unsupported")
	}
	n := func(v int64) string { return strconv.FormatInt(v, 10) }
	fields := []string{domain, origin, e.RuntimeID, e.InstallationID, e.PairID, e.RequestID,
		n(e.CredentialGeneration), n(e.GrantGeneration), e.RunEpoch, n(e.StopGeneration), e.Capability, e.Operation, n(e.IssuedAt), n(e.Deadline)}
	var out bytes.Buffer
	for _, field := range fields {
		_ = binary.Write(&out, binary.BigEndian, uint32(len(field)))
		out.WriteString(field)
	}
	return out.Bytes(), domain, nil
}

func runtimeBusinessAEAD(key []byte, pair, purpose string) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, errors.New("runtime_key_invalid")
	}
	k, err := hkdf.Key(sha256.New, key, []byte(pair), purpose, 32)
	if err != nil {
		return nil, errors.New("runtime_key_invalid")
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func runtimeRawURL(s string, limit int) ([]byte, error) {
	if len(s) > base64.RawURLEncoding.EncodedLen(limit) {
		return nil, errors.New("runtime_envelope_too_large")
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || len(b) > limit || base64.RawURLEncoding.EncodeToString(b) != s {
		return nil, errors.New("runtime_encoding_invalid")
	}
	return b, nil
}

func openRuntimeBusiness(key []byte, origin string, e runtimeBusinessEnvelope) ([]byte, error) {
	aad, purpose, err := e.aad(origin)
	if err != nil {
		return nil, err
	}
	nonce, err := runtimeRawURL(e.Nonce, 12)
	if err != nil || len(nonce) != 12 {
		return nil, errors.New("runtime_nonce_invalid")
	}
	sealed, err := runtimeRawURL(e.Ciphertext, e.ciphertextLimit())
	if err != nil || len(sealed) < 16 {
		return nil, errors.New("runtime_ciphertext_invalid")
	}
	aead, err := runtimeBusinessAEAD(key, e.PairID, purpose)
	if err != nil {
		return nil, err
	}
	raw, err := aead.Open(nil, nonce, sealed, aad)
	if err != nil {
		return nil, errors.New("runtime_authentication_failed")
	}
	return raw, nil
}

func (e runtimeBusinessEnvelope) ciphertextLimit() int {
	if e.Type == "runtime_snapshot" {
		return 32 << 10
	}
	if e.Type == "business_request" && modernQuickCapability(e.Capability) && e.Operation == "send" {
		return runtimeQuickInnerLimit + 16
	}
	if e.Capability == runtimeAgentWorkspace && (e.Type == "business_request" && e.Operation == "upload" || e.Type == "business_receipt" && e.Operation == "download") {
		return (400 << 10) + 16
	}
	return runtimeBusinessInnerLimit + 16
}

func sealRuntimeBusiness(key []byte, origin string, e runtimeBusinessEnvelope, raw, nonce []byte) (runtimeBusinessEnvelope, error) {
	aad, purpose, err := e.aad(origin)
	if err != nil || len(raw) > e.ciphertextLimit()-16 {
		return runtimeBusinessEnvelope{}, errors.New("runtime_envelope_invalid")
	}
	aead, err := runtimeBusinessAEAD(key, e.PairID, purpose)
	if err != nil {
		return runtimeBusinessEnvelope{}, err
	}
	if nonce == nil {
		nonce = make([]byte, aead.NonceSize())
		if _, err = rand.Read(nonce); err != nil {
			return runtimeBusinessEnvelope{}, err
		}
	}
	if len(nonce) != aead.NonceSize() {
		return runtimeBusinessEnvelope{}, errors.New("runtime_nonce_invalid")
	}
	e.Nonce = base64.RawURLEncoding.EncodeToString(nonce)
	e.Ciphertext = base64.RawURLEncoding.EncodeToString(aead.Seal(nil, nonce, raw, aad))
	return e, nil
}

// The outer operation and direction select this framing. Both the metadata
// length and bytes are protected by the regular business envelope AEAD.
func workspaceBinaryFrame(metadata, block []byte) ([]byte, error) {
	if len(metadata) == 0 || len(metadata) > 8192 || len(block) == 0 || len(block) > workspaceChunk {
		return nil, errors.New("invalid_workspace_block")
	}
	out := make([]byte, 4, 4+len(metadata)+len(block))
	binary.BigEndian.PutUint32(out, uint32(len(metadata)))
	return append(append(out, metadata...), block...), nil
}

func splitWorkspaceBinary(raw []byte) ([]byte, []byte, error) {
	if len(raw) >= 4 {
		n := binary.BigEndian.Uint32(raw)
		if n > 0 && n <= 8192 && int(n)+4 < len(raw) && len(raw)-4-int(n) <= workspaceChunk {
			return raw[4 : 4+n], raw[4+n:], nil
		}
	}
	return nil, nil, errors.New("invalid_workspace_block")
}

func runtimeBusinessReceipt(key []byte, origin string, e runtimeBusinessEnvelope, result any, failure error) (runtimeBusinessEnvelope, error) {
	var reply runtimeBusinessReply
	var block []byte
	if failure != nil {
		reply.Error = safeCode(failure.Error())
	} else {
		var err error
		if e.Capability == runtimeAgentWorkspace && e.Operation == "download" {
			if receipt, ok := result.(workspaceReceipt); ok && receipt.State == "completed" {
				block, err = base64.StdEncoding.Strict().DecodeString(receipt.Data)
				if err != nil || len(block) == 0 {
					return runtimeBusinessEnvelope{}, errors.New("invalid_workspace_block")
				}
				receipt.Data = ""
				result = receipt
			}
		}
		reply.Result, err = json.Marshal(result)
		if err != nil {
			return runtimeBusinessEnvelope{}, errors.New("runtime_result_invalid")
		}
		reply.OK = true
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		return runtimeBusinessEnvelope{}, err
	}
	if block != nil {
		raw, err = workspaceBinaryFrame(raw, block)
		if err != nil {
			return runtimeBusinessEnvelope{}, err
		}
	}
	e.Type = "business_receipt"
	return sealRuntimeBusiness(key, origin, e, raw, nil)
}

func validRuntimeCapabilities(values []string) bool {
	if len(values) > len(runtimeBusinessCapabilities) || slices.ContainsFunc(values, quickSubmissionCapability) && !slices.Contains(values, runtimeJobCapability) {
		return false
	}
	last := ""
	for _, value := range values {
		if _, ok := runtimeBusinessRoutes[value]; !ok || value <= last {
			return false
		}
		last = value
	}
	return true
}
