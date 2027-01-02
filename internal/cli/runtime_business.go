package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	runtimeBusinessJournalLimit = 8 << 20
	runtimeBusinessBudget       = 10 * time.Second
	runtimeReceiptBudget        = 2 * time.Second
	runtimeGrantWindow          = 2 * time.Second
)

type runtimeJournalKind string

const (
	runtimeOutputReads      runtimeJournalKind = ".output"
	runtimeSessionWrites    runtimeJournalKind = ".session-send"
	runtimeSessionReads     runtimeJournalKind = ".sessions"
	runtimeSendJournal      runtimeJournalKind = ".business"
	runtimeQueryJournal     runtimeJournalKind = ".queries"
	runtimeReadJournal      runtimeJournalKind = ".reads"
	runtimeDirectoryJournal runtimeJournalKind = ".directory"
)

var runtimeJournals = []runtimeJournalKind{runtimeSendJournal, runtimeQueryJournal, runtimeReadJournal, runtimeDirectoryJournal, runtimeSessionReads, runtimeSessionWrites, runtimeOutputReads}

// The mutation fence and retention policy must agree for every admitted route.
func runtimeJournalFor(capability, operation string) runtimeJournalKind {
	switch {
	case capability == runtimeJobCapability && operation == "page":
		return runtimeOutputReads
	case capability == runtimeAgentWorkspace && (operation == "send" || operation == "upload"):
		return runtimeSessionWrites
	case slices.Contains([]string{"send", "sync", "cancel", "restrict"}, operation):
		return runtimeSendJournal
	case capability == runtimeAgentWorkspace && (operation == "inspect" || operation == "download"):
		return runtimeSessionReads
	case capability == runtimeWorkspaceCapability:
		return runtimeDirectoryJournal
	case capability == runtimeStatusCapability || operation == "read",
		operation == "inspect" && capability != runtimeLifecycleCapability && capability != runtimeUpgradeCapability && runtimeBusinessRoutes[capability].verify == nil:
		return runtimeReadJournal
	default:
		return runtimeQueryJournal
	}
}

// A mutation digest lives for a full day. Reserve a quarter of the rows
// for other Pairs even at the relay's default 12,000 mutations per Pair.
// Read receipts last ten minutes and digest-only transfers one minute.
func (k runtimeJournalKind) rowLimit() int {
	switch {
	case k == runtimeSendJournal:
		return 16384
	case k.retainsReceipts():
		return 2048
	default:
		return 1024
	}
}

func (k runtimeJournalKind) byteLimit() int {
	if !k.retainsReceipts() {
		return 4 << 20
	}
	// A 4 MiB directory encoded in 48 KiB pages uses <8 MiB of encrypted receipts.
	// At the daily mutation limit allow space for both digests and active replies.
	if k == runtimeDirectoryJournal || k == runtimeSendJournal {
		return 12 << 20
	}
	// At full concurrency, 24 outstanding replies alone reserve 6 MiB.
	return runtimeBusinessJournalLimit
}

func (k runtimeJournalKind) retainsReceipts() bool {
	return k != runtimeSessionReads && k != runtimeSessionWrites && k != runtimeOutputReads
}

func (k runtimeJournalKind) retention() int64 {
	if !k.retainsReceipts() {
		return 60
	}
	if k != runtimeSendJournal {
		return 600
	}
	return 86400
}

type runtimeBusinessAttempt struct {
	PairID   string                   `json:"pair_id,omitempty"`
	Digest   string                   `json:"digest"`
	Recorded int64                    `json:"recorded_at"`
	Receipt  *runtimeBusinessEnvelope `json:"receipt,omitempty"`
}

type runtimeBusinessJournal struct {
	V        int                               `json:"v"`
	Attempts map[string]runtimeBusinessAttempt `json:"attempts"`
}

// Leave one quarter of each journal for another Pair. Older retained entries
// without an owner still occupy the shared pool until their original expiry.
func (j runtimeBusinessJournal) hasRoom(pair string, kind runtimeJournalKind) bool {
	rows := kind.rowLimit()
	// Account for every outstanding receipt before reserving this one. A
	// recent digest can still be in flight (30s signed life plus persistence).
	// Old mutation tombstones and digest-only journals need no receipt space.
	const minimumReserve = 4*runtimeBusinessLimit + 4096
	pairLimit := kind.byteLimit() - minimumReserve - 4096
	pending := 1
	recent := time.Now().Unix() - 60
	if len(j.Attempts) >= rows {
		return false
	}
	totalBytes := len(`{"v":1,"attempts":{}}`)
	pairBytes, pairRows := 0, 0
	for id, attempt := range j.Attempts {
		raw, err := json.Marshal(attempt)
		if err != nil {
			return false
		}
		if attempt.Receipt == nil && attempt.Recorded > recent && kind.retainsReceipts() {
			pending++
		}
		size := len(id) + len(raw) + 4 // quotes, colon, comma (also reserved for first entry)
		totalBytes += size
		owner := attempt.PairID
		if owner == "" && attempt.Receipt != nil {
			owner = attempt.Receipt.PairID
		}
		if owner == pair {
			pairRows++
			pairBytes += size
		}
	}
	reserve := max(minimumReserve, min(pending, runtimeMaxSlots)*runtimeBusinessLimit+4096)
	return pairRows < rows*3/4 && pairBytes+minimumReserve <= pairLimit &&
		totalBytes+reserve <= kind.byteLimit()
}

func runtimeBusinessJournalPath(s Store, key string, kind runtimeJournalKind) string {
	return filepath.Join(s.Dir, "runtime-v1", key+string(kind))
}

func loadRuntimeBusinessJournal(s Store, key string, kind runtimeJournalKind, now int64) (runtimeBusinessJournal, error) {
	j, _, _, err := readRuntimeBusinessJournal(s, key, kind, now)
	return j, err
}

// All access is under Store.lock. For another journal the common case
// is a miss. Index only request IDs per connection and verify the exact
// file contents before trusting a miss, including after atomic replacement.
// A hit still goes through the full receipt and expiration checks.
type runtimeJournalIndexKey struct{}
type runtimeJournalIndex struct {
	scratch   bytes.Buffer
	snapshots map[runtimeJournalKind]runtimeJournalSnapshot
}
type runtimeJournalSnapshot struct {
	hash [sha256.Size]byte
	at   int64
	ids  map[string]struct{}
}

func (index *runtimeJournalIndex) lookup(s Store, key string, kind runtimeJournalKind, now int64, id string) (runtimeBusinessAttempt, bool, error) {
	if index == nil {
		j, err := loadRuntimeBusinessJournal(s, key, kind, now)
		attempt, exists := j.Attempts[id]
		return attempt, exists, err
	}
	file, err := doctorPrivateFile(runtimeBusinessJournalPath(s, key, kind))
	if errors.Is(err, os.ErrNotExist) {
		delete(index.snapshots, kind)
		return runtimeBusinessAttempt{}, false, nil
	}
	if err != nil {
		return runtimeBusinessAttempt{}, false, errors.New("runtime_journal_unavailable")
	}
	defer file.Close()
	index.scratch.Reset()
	n, err := index.scratch.ReadFrom(io.LimitReader(file, int64(kind.byteLimit()+1)))
	raw := index.scratch.Bytes()
	defer clear(raw)
	if err != nil || n > int64(kind.byteLimit()) {
		return runtimeBusinessAttempt{}, false, errors.New("runtime_journal_unavailable")
	}
	sum := sha256.Sum256(raw)
	prev, ok := index.snapshots[kind]
	if ok && prev.hash == sum && now >= prev.at {
		if _, exists := prev.ids[id]; !exists {
			return runtimeBusinessAttempt{}, false, nil
		}
	}
	var j runtimeBusinessJournal
	if json.Unmarshal(raw, &j) != nil {
		return runtimeBusinessAttempt{}, false, errors.New("runtime_journal_unavailable")
	}
	if _, _, _, err = j.validate(kind, now); err != nil {
		return runtimeBusinessAttempt{}, false, err
	}
	if index.snapshots == nil {
		index.snapshots = make(map[runtimeJournalKind]runtimeJournalSnapshot)
	}
	ids := make(map[string]struct{}, len(j.Attempts))
	for request := range j.Attempts {
		ids[request] = struct{}{}
	}
	index.snapshots[kind] = runtimeJournalSnapshot{sum, now, ids}
	attempt, exists := j.Attempts[id]
	return attempt, exists, nil
}

func readRuntimeBusinessJournal(s Store, key string, kind runtimeJournalKind, now int64) (runtimeBusinessJournal, bool, int64, error) {
	var j runtimeBusinessJournal
	err := doctorReadJSON(runtimeBusinessJournalPath(s, key, kind), int64(kind.byteLimit()), &j)
	if errors.Is(err, os.ErrNotExist) {
		j = runtimeBusinessJournal{V: 1, Attempts: make(map[string]runtimeBusinessAttempt)}
	} else if err != nil {
		return j, false, 0, errors.New("runtime_journal_unavailable")
	}
	return j.validate(kind, now)
}

func (j runtimeBusinessJournal) validate(kind runtimeJournalKind, now int64) (runtimeBusinessJournal, bool, int64, error) {
	if j.V != 1 || j.Attempts == nil || len(j.Attempts) > kind.rowLimit() {
		return j, false, 0, errors.New("runtime_journal_unavailable")
	}
	// A newly added receipt can expire ten minutes after this scan.
	next := now + 600
	changed := false
	for id, a := range j.Attempts {
		if !bodyHashPattern.MatchString(id) || !bodyHashPattern.MatchString(a.Digest) || a.Recorded <= 0 {
			return j, false, 0, errors.New("runtime_journal_invalid")
		}
		if a.Recorded+kind.retention() <= now {
			delete(j.Attempts, id)
			changed = true
			continue
		} else if a.Recorded+600 <= now && a.Receipt != nil {
			if a.PairID == "" {
				a.PairID = a.Receipt.PairID
			}
			a.Receipt = nil
			j.Attempts[id] = a
			changed = true
		}
		if a.Receipt != nil {
			next = min(next, a.Recorded+600)
		} else {
			next = min(next, a.Recorded+kind.retention())
		}
	}
	return j, changed, next, nil
}

func compactRuntimeJournal(ctx context.Context, s Store, key string, now int64) (int64, error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return 0, err
	}
	defer unlock()
	next := now + 600
	var failures []error
	for _, kind := range runtimeJournals {
		j, changed, due, err := readRuntimeBusinessJournal(s, key, kind, now)
		if err == nil && changed {
			err = saveRuntimeBusinessJournal(s, key, kind, j)
		}
		failures = append(failures, err)
		next = min(next, due)
	}
	for _, kind := range []runtimeJournalKind{doctorJournalKind, deliveryJournalKind, integrationJournalKind, lifecycleJournalKind} {
		failures = append(failures, compactManagementJournal(s, key, kind, now))
	}
	return next, errors.Join(failures...)
}

// One timer per running scope, independent of relay connectivity and grants.
func runRuntimeJournalCleanup(ctx context.Context, s Store, key string) {
	for ctx.Err() == nil {
		check, cancel := context.WithTimeout(ctx, time.Second)
		next, err := compactRuntimeJournal(check, s, key, time.Now().Unix())
		cancel()
		delay := time.Until(time.Unix(next, 0))
		if err != nil {
			delay = time.Minute
		}
		if !sleepRuntime(ctx, max(time.Second, delay)) {
			return
		}
	}
}

func saveRuntimeBusinessJournal(s Store, key string, kind runtimeJournalKind, j runtimeBusinessJournal) error {
	raw, err := json.Marshal(j)
	if err != nil || len(raw) > kind.byteLimit() {
		return errors.New("runtime_journal_capacity")
	}
	return atomicWrite(runtimeBusinessJournalPath(s, key, kind), raw, 0600)
}

// The authenticated process can report its own version without inspecting
// the installation or invoking a native Agent.
type runtimeVersionStatus struct {
	V              int    `json:"v"`
	State          string `json:"state"`
	RunningVersion string `json:"running_version"`
}

func runningRuntimeStatus() runtimeVersionStatus {
	return runtimeVersionStatus{1, "running", version}
}

// Only populated by the negotiated, authenticated connector. A grant belongs
// to the exact nested envelope, including the Pair, generations and ciphertext.
// Neither a controller POST nor a local IPC command can supply this context.
type runtimeReadGrantKey struct{}
type runtimeReadGrant struct {
	digest [sha256.Size]byte
	at     time.Time
}

// The relay samples its own clock after the host starts this dial. For a
// subsequent check, host elapsed time minus relay elapsed time therefore
// includes at least the check and transit, even if the host clock is slow.
// A legacy upgrade without a sample still accepts the wrapper and uses HTTPS.
type runtimeGrantClock struct {
	dialStarted, relayStarted time.Time
}

func (c runtimeGrantClock) parseRuntimeReadGrant(fields map[string]json.RawMessage, now time.Time) (runtimeReadGrant, bool) {
	var checked int64
	if len(fields) != 4 || string(fields["v"]) != "1" || len(fields["request"]) == 0 ||
		len(fields["request"]) > runtimeBusinessLimit || json.Unmarshal(fields["checked_at_ms"], &checked) != nil || checked <= 0 {
		return runtimeReadGrant{}, false
	}
	stamp := time.UnixMilli(checked)
	if c.dialStarted.IsZero() || c.relayStarted.IsZero() || stamp.Before(c.relayStarted) || stamp.After(now) {
		return runtimeReadGrant{}, true
	}
	// Count suspend time even on hosts whose monotonic clock stops asleep.
	// Allow for the millisecond rounding of the two relay samples.
	elapsed := max(now.Sub(c.dialStarted), now.Sub(c.dialStarted.Round(0)))
	upper := elapsed - stamp.Sub(c.relayStarted) + time.Millisecond
	age := max(now.Sub(stamp), upper)
	if upper < 0 || age >= runtimeGrantWindow {
		return runtimeReadGrant{}, true
	}
	// Keep charging elapsed queue time against the monotonic clock.
	return runtimeReadGrant{sha256.Sum256(fields["request"]), now.Add(-age)}, true
}

type runtimeBusinessGate struct {
	cloudDirectory bool // Only a direct grant response can authorize terminal candidates.
	TrustedLocal   bool
	readGrantAt    time.Time
	watchDigest    string
	watchHistory   workspaceHistoryHint
	Key            string
	Envelope       runtimeBusinessEnvelope
	Capability     string
	Pair           Pair
	CloudChecked   time.Time
}

func (g *runtimeBusinessGate) permits(capabilities []string) bool {
	return slices.Contains(capabilities, g.Capability) &&
		(!quickSubmissionCapability(g.Capability) || slices.Contains(capabilities, runtimeJobCapability))
}

func (g *runtimeBusinessGate) requiresFreshGrant() bool {
	switch g.Capability {
	case runtimeStatusCapability:
		return false
	case "agent.append/v2", "agent.reply/v1":
		return g.Envelope.Operation == "send"
	default:
		return true
	}
}

type runtimeBusinessContextKey struct{}

// Caller holds Store.lock. This is also the final, linearized check immediately
// before the ordinary reply or append handler persists its original source claim.
// Installation maintenance fences the native claim on both SSH and Runtime.
func runtimeBusinessClaim(ctx context.Context, s Store) error {
	if err := checkUninstallFence(s); err != nil {
		return err
	}
	return checkFreshRuntimeBusinessGrant(ctx, s)
}

func checkFreshRuntimeBusinessGrant(ctx context.Context, s Store) error {
	g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok {
		return nil
	}
	if g.requiresFreshGrant() && !g.cloudGrantFresh() {
		return errors.New("runtime_cloud_grant_unconfirmed")
	}
	return runtimeBusinessLocalCheck(ctx, s)
}

func (g *runtimeBusinessGate) cloudGrantFresh() bool {
	return !g.CloudChecked.IsZero() && time.Since(g.CloudChecked) <= runtimeGrantWindow
}

func runtimeBusinessLocalCheck(ctx context.Context, s Store) error {
	g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok {
		return nil
	}
	if ctx.Err() != nil || time.Now().Unix() >= g.Envelope.Deadline {
		return errors.New("runtime_request_expired")
	}
	r, err := readRuntimeRecord(s, g.Key)
	if err != nil || r.ID != g.Envelope.RuntimeID || r.Installation != g.Envelope.InstallationID ||
		r.Epoch != g.Envelope.RunEpoch || r.Generation != g.Envelope.StopGeneration ||
		r.CredentialGeneration != g.Envelope.CredentialGeneration || r.ManualStop && !(g.TrustedLocal && g.Capability == runtimeLifecycleCapability && g.Envelope.Operation == "status") {
		return errors.New("runtime_epoch_changed")
	}
	p, err := replyPair(s, g.Pair.PairID)
	grant := r.Grants[g.Pair.PairID]
	if err != nil || p != g.Pair || grant.Generation != g.Envelope.GrantGeneration ||
		(g.Capability == runtimeUpgradeCapability || g.Capability == runtimeSessionCapability || g.Capability == runtimeAgentWorkspace || quickSubmissionCapability(g.Capability)) && !grant.Confirmed ||
		grant.KeyDigest != digest(p.EncryptionKey) || !g.permits(grant.Capabilities) {
		return errors.New("runtime_capability_not_authorized")
	}
	return nil
}

// Refresh immediately before taking the native source claim lock. This never
// holds a local lock while doing network I/O. Cloud revocation and native I/O
// are not one transaction; a fresh snapshot narrows that unavoidable boundary.
func refreshRuntimeBusinessGrant(ctx context.Context, s Store, api API) error {
	g, ok := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if !ok || !g.requiresFreshGrant() {
		return nil
	}
	g.CloudChecked = time.Time{}
	g.cloudDirectory = false
	if at := g.readGrantAt; !at.IsZero() {
		g.readGrantAt = time.Time{}
		if age := time.Since(at); age >= 0 && age < runtimeGrantWindow {
			if err := runtimeBusinessLocalCheck(ctx, s); err != nil {
				return err
			}
			g.CloudChecked = at
			return nil
		}
	}
	purpose := ""
	if g.Capability == runtimeDeliveryCapability && g.Envelope.Operation == "send" {
		purpose = "notification-send"
	} else if g.Capability == runtimeSessionCapability && g.Envelope.Operation != "status" {
		purpose = "agent-session"
	} else if g.Capability == runtimeAgentWorkspace {
		purpose = "agent-workspace"
	} else if g.Capability == runtimeJobCapability && g.Envelope.Operation == "page" {
		purpose = "quick-output"
	}
	for attempt := 0; ; attempt++ {
		r, err := readRuntimeRecord(s, g.Key)
		if err != nil {
			return errors.New("runtime_cloud_grant_unconfirmed")
		}
		// Only a new GET may establish a new snapshot. Charge all network
		// time against its two seconds and retain the outer operation deadline.
		checkedAt := time.Now()
		check, cancel := context.WithDeadline(ctx, checkedAt.Add(runtimeGrantWindow))
		grant, err := readRuntimeCloudGrant(check, api, r, g.Pair.PairID, purpose)
		cancel()
		if err == nil {
			if grant.RuntimeID != g.Envelope.RuntimeID || grant.InstallationID != g.Envelope.InstallationID ||
				grant.CredentialGeneration != g.Envelope.CredentialGeneration || grant.GrantGeneration != g.Envelope.GrantGeneration ||
				!g.permits(grant.Capabilities) {
				return errors.New("runtime_cloud_grant_unconfirmed")
			}
			if ctx.Err() == nil && time.Since(checkedAt) < runtimeGrantWindow {
				g.cloudDirectory = slices.Contains(grant.Capabilities, runtimeWorkspaceCapability)
				g.CloudChecked = checkedAt
				return nil
			}
			err = &runtimeReadFailure{code: "runtime_api_unavailable"}
		}
		var transient *runtimeReadFailure
		if !errors.As(err, &transient) || transient.opaqueAuth {
			return errors.New("runtime_cloud_grant_unconfirmed")
		}
		// Never re-enter the handler, reissue a mutation, or wait past a
		// short request budget. A longer Retry-After rules out this retry.
		delay := max(transient.after, 100*time.Millisecond+rand.N(150*time.Millisecond))
		end, bounded := ctx.Deadline()
		if attempt != 0 || delay > runtimeGrantWindow || bounded && time.Until(end) < delay+250*time.Millisecond ||
			!sleepRuntime(ctx, delay) {
			return &runtimeReadFailure{code: "runtime_cloud_grant_unavailable", after: transient.after}
		}
		if err := runtimeBusinessLocalCheck(ctx, s); err != nil {
			return err
		}
	}
}

type runtimeCloudGrant struct {
	PairID               string   `json:"pair_id"`
	RuntimeID            string   `json:"runtime_id"`
	InstallationID       string   `json:"installation_id"`
	CredentialGeneration int64    `json:"credential_generation"`
	GrantGeneration      int64    `json:"grant_generation"`
	Enabled              bool     `json:"enabled"`
	Capabilities         []string `json:"capabilities"`
}

func readRuntimeCloudGrant(ctx context.Context, api API, r runtimeRecord, pair, purpose string) (runtimeCloudGrant, error) {
	url := r.APIURL + "/runtime/v1/connect/" + r.ID + "/grants/" + pair
	if purpose != "" {
		url += "?purpose=" + purpose
	}
	raw, err := runtimeCredentialRequest(ctx, api.Client, http.MethodGet, url, r.Connector, nil)
	if err != nil {
		return runtimeCloudGrant{}, err
	}
	var grant runtimeCloudGrant
	if decodeQuickResultObject(raw, &grant) != nil || !grant.Enabled ||
		grant.PairID != pair || grant.RuntimeID != r.ID || grant.InstallationID != r.Installation ||
		grant.CredentialGeneration != r.CredentialGeneration || !validRuntimeCapabilities(grant.Capabilities) {
		return runtimeCloudGrant{}, errors.New("runtime_cloud_grant_unconfirmed")
	}
	return grant, nil
}

func parseRuntimeBusinessRequest(raw []byte, e runtimeBusinessEnvelope, p Pair) (runtimeBusinessRequest, error) {
	var q runtimeBusinessRequest
	var wire struct {
		Capability string          `json:"capability"`
		Operation  string          `json:"operation"`
		Frame      json.RawMessage `json:"frame"`
	}
	var block []byte
	if e.Capability == runtimeAgentWorkspace && e.Operation == "upload" {
		var err error
		raw, block, err = splitWorkspaceBinary(raw)
		if err != nil {
			return q, err
		}
	}
	if len(raw) > e.ciphertextLimit()-16 || decodeQuickResultObject(raw, &wire) != nil ||
		wire.Capability != e.Capability || wire.Operation != e.Operation || !validRuntimeOperation(wire.Capability, wire.Operation) {
		return q, errors.New("runtime_business_request_invalid")
	}
	q.Capability, q.Operation = wire.Capability, wire.Operation
	route := runtimeBusinessRoutes[q.Capability]
	if quickSubmissionCapability(q.Capability) {
		start, err := parseRuntimeQuickStart(wire.Frame, e, p)
		q.jobSubmit = start
		return q, err
	}
	if q.Capability == runtimeAccessCapability || q.Capability == runtimeJobCapability {
		err := parseRuntimeAccountRequest(&q, wire.Frame, e, p)
		return q, err
	}
	if q.Capability == runtimeAgentWorkspace {
		if block != nil {
			// Reconstruct the native frame so SSH and relay use the same
			// strict schema and operation digest.
			var fields map[string]json.RawMessage
			if decodeQuickResultObject(wire.Frame, &fields) != nil || fields["data"] != nil {
				return q, errors.New("invalid_workspace_block")
			}
			fields["data"], _ = json.Marshal(base64.StdEncoding.EncodeToString(block))
			wire.Frame, _ = json.Marshal(fields)
		}
		f, err := parseAgentWorkspace(wire.Frame, q.Operation)
		if err != nil || f.Pair != e.PairID || f.Installation != e.InstallationID || f.Origin != strings.TrimSuffix(p.APIURL, "/") || f.Pair != p.PairID || f.Installation != p.InstallationID {
			return q, errors.New("runtime_business_request_invalid")
		}
		q.agentWorkspace = &f
		return q, nil
	}
	if q.Capability == runtimeSessionCapability {
		frame, err := parseRuntimeSession(wire.Frame, e, p)
		q.session = frame
		return q, err
	}
	if q.Capability == runtimeSourceCapability {
		f, err := parseRuntimeSource(wire.Frame, p)
		q.source = f
		return q, err
	}
	if route.domain == "agent-interaction" {
		f, err := parseRuntimeEvent(q.Operation, wire.Frame, p)
		q.event = f
		return q, err
	}
	if q.Capability == runtimeLifecycleCapability || q.Capability == runtimeUpgradeCapability {
		f, err := parseMaintenanceFrame(q.Capability, q.Operation, wire.Frame)
		q.lifecycle = f
		return q, err
	}
	if q.Capability == runtimeDeliveryCapability {
		frame, err := parseRuntimeDeliveryFrame(q.Operation, wire.Frame)
		q.deliveryFrame = frame
		return q, err
	}
	if q.Capability == runtimeWorkspaceCapability {
		frame, err := parseWorkspaceFrame(wire.Frame)
		q.workspace = frame
		return q, err
	}
	if q.Capability == runtimeIntegrationCapability {
		frame, err := parseIntegrationFrame(q.Operation, wire.Frame)
		q.integration = frame
		return q, err
	}
	if q.Capability == runtimeDoctorCapability {
		frame, err := parseRuntimeDoctorFrame(q.Operation, wire.Frame)
		q.doctorFrame = frame
		return q, err
	}
	if q.Capability == runtimeBodyCapability {
		var page struct {
			Request json.RawMessage `json:"request"`
			Offset  *int            `json:"offset"`
		}
		var f bodyRequest
		if decodeQuickResultObject(wire.Frame, &page) != nil || page.Offset == nil ||
			decodeQuickResultObject(page.Request, &f) != nil || !f.valid(time.Now().Unix()) ||
			f.Pair != e.PairID || f.Installation != e.InstallationID || f.Origin != strings.TrimSuffix(p.APIURL, "/") {
			return q, errors.New("runtime_business_request_invalid")
		}
		if *page.Offset < 0 || *page.Offset >= bodyLimit {
			return q, errors.New("runtime_body_offset_invalid")
		}
		q.bodyPage = &runtimeBodyPage{request: f, offset: *page.Offset}
		return q, nil
	}
	if q.Capability == runtimeStatusCapability || q.Capability == runtimeInventoryCapability {
		var status struct {
			V int `json:"v"`
		}
		if decodeQuickResultObject(wire.Frame, &status) != nil || status.V != route.version {
			return q, errors.New("runtime_business_request_invalid")
		}
		return q, nil
	}
	if decodeQuickResultObject(wire.Frame, &q.Frame) != nil || q.Frame.Origin != strings.TrimSuffix(p.APIURL, "/") ||
		q.Frame.Pair != e.PairID || q.Frame.Installation != e.InstallationID {
		return q, errors.New("runtime_business_request_invalid")
	}
	if q.Frame.V != route.version {
		return q, errors.New("runtime_capability_mismatch")
	}
	return q, route.verify(q.Operation, q.Frame, p)
}

// One transport request can invoke a native handler at most once. The native
// handler independently arbitrates source/Decision claims with every SSH caller.
// A disconnected controller, unknown result or daemon crash never causes replay.
func handleRuntimeBusiness(ctx context.Context, s Store, key string, connected runtimeRecord, api API, raw []byte) (*runtimeBusinessEnvelope, error) {
	return admitRuntimeBusiness(ctx, s, key, connected, api, raw, false, nil)
}

func admitRuntimeBusiness(ctx context.Context, s Store, key string, connected runtimeRecord, api API, raw []byte, rejectBusy bool, onAdmit func(time.Time)) (*runtimeBusinessEnvelope, error) {
	var e runtimeBusinessEnvelope
	var fields map[string]json.RawMessage
	if len(raw) > runtimeQuickWireLimit || interactionJSON(raw, &fields) != nil || len(fields) != 16 ||
		bytes.Equal(bytes.TrimSpace(fields["stop_generation"]), []byte("null")) ||
		decodeQuickResultObject(raw, &e) != nil || e.Type != "business_request" ||
		len(raw) > runtimeBusinessLimit && !quickSubmissionCapability(e.Capability) && !(e.Capability == runtimeAgentWorkspace && e.Operation == "upload" && len(raw) <= 576<<10) ||
		e.RuntimeID != connected.ID || e.InstallationID != connected.Installation || e.CredentialGeneration != connected.CredentialGeneration ||
		e.RunEpoch != connected.Epoch {
		return nil, errors.New("runtime_envelope_invalid")
	}
	p, err := replyPair(s, e.PairID)
	if err != nil || p.InstallationID != e.InstallationID || strings.TrimSuffix(p.APIURL, "/") != connected.APIURL {
		return nil, errors.New("runtime_pair_unavailable")
	}
	keyBytes, err := decode64(p.EncryptionKey, 32)
	if err != nil {
		return nil, errors.New("runtime_key_invalid")
	}
	plain, err := openRuntimeBusiness(keyBytes, connected.APIURL, e)
	if err != nil {
		return nil, err
	}
	fail := func(failure error) (*runtimeBusinessEnvelope, error) {
		out, err := runtimeBusinessReceipt(keyBytes, connected.APIURL, e, nil, failure)
		return &out, err
	}
	now := time.Now().Unix()
	if now >= e.Deadline {
		return fail(errors.New("runtime_request_expired"))
	}
	if e.IssuedAt > now {
		return fail(errors.New("runtime_clock_skew"))
	}
	q, err := parseRuntimeBusinessRequest(plain, e, p)
	if err != nil {
		return fail(err)
	}
	deadline := time.Unix(e.Deadline, 0)
	if q.source != nil {
		deadline = time.Unix(min(e.Deadline, q.source.Request.Expires), 0)
	} else if q.bodyPage != nil {
		deadline = time.Unix(min(e.Deadline, q.bodyPage.request.Expires), 0)
	} else if runtimeBusinessRoutes[q.Capability].verify != nil {
		deadline = time.Unix(min(e.Deadline, q.Frame.Expires), 0)
	}
	if budget := time.Now().Add(runtimeBusinessBudget); q.integration == nil && q.doctorFrame == nil && budget.Before(deadline) {
		deadline = budget
	}
	requestCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	// The host may be serving the same installation over SSH. Spend queue
	// time within this authenticated deadline, before taking any Store lock.
	if srv, ok := ctx.Value(sessionServiceKey{}).(*agentSessionService); ok && !rejectBusy {
		release, err := srv.load.acquire(requestCtx, runtimeWorkFor(e.Capability, e.Operation))
		if err != nil {
			return fail(errors.New("runtime_request_expired"))
		}
		defer release()
	}
	gate := &runtimeBusinessGate{Key: key, Envelope: e, Capability: q.Capability, Pair: p}
	if grant, ok := ctx.Value(runtimeReadGrantKey{}).(runtimeReadGrant); ok && !grant.at.IsZero() &&
		(q.workspace != nil && q.Operation == "read" || q.agentWorkspace != nil && q.Operation == "inspect") &&
		grant.digest == sha256.Sum256(raw) {
		gate.readGrantAt = grant.at
	}
	requestCtx = context.WithValue(requestCtx, runtimeBusinessContextKey{}, gate)
	id := digest(e.PairID + "\n" + e.RequestID)
	canonical, _ := json.Marshal(e)
	requestDigest := digest(string(canonical))
	unlock, err := s.lock(requestCtx)
	if err != nil {
		return nil, errors.New("runtime_admission_unconfirmed")
	}
	kind := runtimeJournalFor(e.Capability, e.Operation)
	if kind == runtimeSendJournal || kind == runtimeSessionWrites {
		err = checkUninstallFence(s)
	}
	if err == nil {
		err = runtimeBusinessLocalCheck(requestCtx, s)
	}
	if err != nil {
		unlock()
		return fail(err)
	}
	j, err := loadRuntimeBusinessJournal(s, key, kind, now)
	attempt, exists := j.Attempts[id]
	// Retained IDs may predate an isolated pool. Preserve their original
	// receipt, lifetime and cross-operation ciphertext conflict checks.
	index, _ := ctx.Value(runtimeJournalIndexKey{}).(*runtimeJournalIndex)
	for _, other := range runtimeJournals {
		if err != nil || exists {
			break
		}
		if other != kind {
			attempt, exists, err = index.lookup(s, key, other, now, id)
		}
	}
	if err != nil {
		unlock()
		if rejectBusy {
			return nil, err
		}
		return fail(err)
	}
	if exists {
		unlock()
		if attempt.Digest != requestDigest {
			return fail(errors.New("runtime_request_conflict"))
		}
		if attempt.Receipt != nil {
			return attempt.Receipt, nil
		}
		if rejectBusy || (e.Capability == runtimeLifecycleCapability || e.Capability == runtimeUpgradeCapability) && e.Operation == "send" {
			return nil, nil
		}
		return fail(errors.New("runtime_delivery_unknown"))
	}
	if !j.hasRoom(e.PairID, kind) {
		unlock()
		if rejectBusy {
			return nil, errors.New("runtime_journal_capacity")
		}
		return fail(errors.New("runtime_journal_capacity"))
	}
	attempt = runtimeBusinessAttempt{PairID: e.PairID, Digest: requestDigest, Recorded: now}
	if rejectBusy {
		var receipt *runtimeBusinessEnvelope
		if q.agentWorkspace != nil && kind == runtimeSessionWrites {
			// The workspace journal is shared with SSH. A busy transport
			// can only report a definitive refusal after fencing that ID.
			out := refuseWorkspaceWriteLocked(requestCtx, s, *q.agentWorkspace, "runtime_busy")
			var sealed runtimeBusinessEnvelope
			sealed, err = runtimeBusinessReceipt(keyBytes, connected.APIURL, e, out, nil)
			receipt = &sealed
		} else {
			receipt, err = fail(errors.New("runtime_busy"))
		}
		if err != nil {
			unlock()
			return nil, err
		}
		attempt.Receipt = receipt
	}
	j.Attempts[id] = attempt
	err = saveRuntimeBusinessJournal(s, key, kind, j)
	unlock()
	if err != nil {
		return nil, err
	}
	if rejectBusy {
		return attempt.Receipt, nil
	}
	if onAdmit != nil {
		effective, _ := requestCtx.Deadline()
		onAdmit(effective)
	}
	// Only the independently authorized QuickCommand submit route can
	// provide a command. Native request handlers retain their own scopes.
	var result any
	var operationErr error
	if q.agentWorkspace != nil {
		result, operationErr = runAgentWorkspace(requestCtx, s, api, q.Operation, *q.agentWorkspace)
	} else if q.session != nil {
		result, operationErr = runRuntimeSession(requestCtx, s, api, *q.session)
	} else if q.source != nil {
		result, operationErr = readRuntimeSource(requestCtx, s, api, p, *q.source)
	} else if q.event != nil {
		result, operationErr = runRuntimeEvent(requestCtx, s, api, p, *q.event)
	} else if q.lifecycle != nil {
		result, operationErr = handleManagedLifecycle(requestCtx, s, api, p, q.Operation, *q.lifecycle)
		if errors.Is(operationErr, errMaintenanceDeferred) {
			return nil, nil
		}
	} else if q.deliveryFrame != nil {
		result, operationErr = handleRuntimeDelivery(requestCtx, s, api, p, q.Operation, *q.deliveryFrame)
	} else if q.integration != nil {
		result, operationErr = handleRuntimeIntegration(requestCtx, s, api, p, q.Operation, *q.integration)
	} else if q.doctorFrame != nil {
		result, operationErr = handleRuntimeDoctor(requestCtx, s, api, p, q.Operation, *q.doctorFrame)
	} else if page := q.bodyPage; page != nil {
		operationErr = refreshRuntimeBusinessGrant(requestCtx, s, api)
		if operationErr == nil {
			var body bodyResponse
			body, operationErr = readBoundMessageBody(requestCtx, s, page.request, page.offset, runtimeBodyPageBytes)
			result = runtimeBodyPageResponse{bodyResponse: body, Offset: page.offset}
		}
	} else if q.jobSubmit != nil {
		result, operationErr = submitRuntimeQuickJob(requestCtx, s, api, *q.jobSubmit)
	} else if q.access != nil || q.jobLookup != nil {
		operationErr = refreshRuntimeBusinessGrant(requestCtx, s, api)
		if operationErr == nil {
			if q.access != nil {
				op := "configuration"
				if q.Operation == "restrict" {
					op = "apply"
				}
				result, operationErr = accessCommand(requestCtx, s, api, op, bytes.NewReader(interactionFrameBytes(q.access)))
			} else if q.Operation == "page" {
				result, operationErr = readRuntimeOutput(requestCtx, s, p, *q.jobLookup, q.jobPage)
			} else {
				result, operationErr = inspectExistingJob(requestCtx, s, p, q.Operation, *q.jobLookup)
			}
		}
	} else if q.workspace != nil {
		operationErr = refreshRuntimeBusinessGrant(requestCtx, s, api)
		if operationErr == nil {
			result, operationErr = readWorkspacePage(requestCtx, s, q.workspace)
		}
	} else if q.Capability == runtimeInventoryCapability {
		result, operationErr = inspectRuntimeInventory(requestCtx, s, api, key)
	} else if q.Capability == runtimeStatusCapability {
		result = runningRuntimeStatus()
	} else {
		result, operationErr = replyCommand(requestCtx, s, api, q.Operation, bytes.NewReader(interactionFrameBytes(q.Frame)))
	}
	out, err := runtimeBusinessReceipt(keyBytes, connected.APIURL, e, result, operationErr)
	if err != nil {
		return nil, err
	}
	// Losing the connection or reaching a deadline does not erase the result.
	persist, done := context.WithTimeout(context.WithoutCancel(ctx), runtimeReceiptBudget)
	defer done()
	unlock, err = s.lock(persist)
	if err != nil {
		return nil, errors.New("runtime_receipt_unconfirmed")
	}
	defer unlock()
	j, err = loadRuntimeBusinessJournal(s, key, kind, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	a, exists := j.Attempts[id]
	if !exists || a.Digest != requestDigest {
		return nil, errors.New("runtime_request_conflict")
	}
	// High-volume history and attachment reads retain replay fences for the
	// entire envelope lifetime. Avoid copying conversation data or chunks into
	// the transport journal. A reader can always issue a fresh read.
	if kind.retainsReceipts() {
		a.Receipt = &out
		j.Attempts[id] = a
		if err = saveRuntimeBusinessJournal(s, key, kind, j); err != nil {
			return nil, errors.New("runtime_receipt_unconfirmed")
		}
	}
	if operationErr == nil {
		registerRuntimeWatch(requestCtx, q, result)
	}
	return &out, nil
}
