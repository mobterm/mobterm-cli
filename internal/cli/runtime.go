package cli

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type runtimeRequest struct {
	V               int      `json:"v"`
	APIURL          string   `json:"api_url"`
	InstallationID  string   `json:"installation_id"`
	RuntimeID       string   `json:"runtime_id,omitempty"`
	OperationID     string   `json:"operation_id,omitempty"`
	Generation      *int64   `json:"stop_generation,omitempty"`
	PairID          string   `json:"pair_id,omitempty"`
	GrantGeneration int64    `json:"grant_generation,omitempty"`
	Capabilities    []string `json:"capabilities,omitempty"`
}

type runtimeGrant struct {
	Confirmed    bool     `json:"confirmed,omitempty"`
	Generation   int64    `json:"generation"`
	OperationID  string   `json:"operation_id"`
	KeyDigest    string   `json:"key_digest,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

type runtimeRotation struct {
	Token    string `json:"token"`
	Expected int64  `json:"expected_generation"`
}

type runtimeRecord struct {
	SystemInstallPending bool                      `json:"system_install_pending,omitempty"`
	PolicySource         string                    `json:"policy_source,omitempty"`
	Definition           *runtimeServiceDefinition `json:"service_definition,omitempty"`
	DisabledSystem       *runtimeServiceDefinition `json:"disabled_system_service,omitempty"`
	Retirement           *runtimeRetirement        `json:"retirement,omitempty"`
	RelayConfirmation    string                    `json:"relay_confirmation,omitempty"`
	SupervisionRevision  string                    `json:"supervision_revision,omitempty"`
	ServiceToken         string                    `json:"service_token,omitempty"`
	RetiredService       string                    `json:"retired_service,omitempty"`
	Recovery             runtimeRecovery           `json:"recovery,omitzero"`
	CredentialGeneration int64                     `json:"credential_generation,omitempty"`
	ConnectorIssuedAt    int64                     `json:"connector_issued_at,omitempty"`
	PendingRotation      *runtimeRotation          `json:"pending_rotation,omitempty"`
	V                    int                       `json:"v"`
	APIURL               string                    `json:"api_url"`
	Installation         string                    `json:"installation_id"`
	Owner                string                    `json:"owner"`
	Binding              string                    `json:"local_scope,omitempty"`
	ID                   string                    `json:"runtime_id"`
	Epoch                string                    `json:"run_epoch"`
	Generation           int64                     `json:"stop_generation"`
	ManualStop           bool                      `json:"manual_stop"`
	Connector            string                    `json:"connector"`
	Grants               map[string]runtimeGrant   `json:"grants"`
	LastOperation        string                    `json:"last_operation"`
	LastDigest           string                    `json:"last_digest"`
	Executable           string                    `json:"executable,omitempty"`
}

type runtimeStatus struct {
	Traffic                   *runtimeTrafficSnapshot   `json:"traffic,omitempty"`
	SystemSupervisionDisabled bool                      `json:"system_supervision_disabled,omitempty"`
	HostOS                    string                    `json:"host_os,omitempty"`
	SystemService             *runtimeSystemServicePlan `json:"system_service,omitempty"`
	PolicySource              string                    `json:"policy_source,omitempty"`
	ServiceLevel              string                    `json:"service_level,omitempty"`
	ServiceReason             string                    `json:"service_reason,omitempty"`
	CleanupPending            bool                      `json:"service_cleanup_pending,omitempty"`
	ConfirmEnrollment         bool                      `json:"confirm_enrollment,omitempty"`
	PairRetirement            bool                      `json:"pair_retirement,omitempty"`
	SupervisionMode           string                    `json:"supervision_mode,omitempty"`
	SupervisionBackend        string                    `json:"supervision_backend,omitempty"`
	Health                    string                    `json:"health,omitempty"`
	RelayReason               string                    `json:"relay_reason,omitempty"`
	RecoveryCount             int                       `json:"recovery_count,omitempty"`
	LastRecoveryAt            int64                     `json:"last_recovery_at,omitempty"`
	CooldownUntil             int64                     `json:"cooldown_until,omitempty"`
	RelayConnected            bool                      `json:"relay_connected,omitempty"`
	V                         int                       `json:"v"`
	APIURL                    string                    `json:"api_url"`
	Installation              string                    `json:"installation_id"`
	ID                        string                    `json:"runtime_id"`
	Epoch                     string                    `json:"run_epoch"`
	Generation                int64                     `json:"stop_generation"`
	ManualStop                bool                      `json:"manual_stop"`
	State                     string                    `json:"state"`
	InstalledVersion          string                    `json:"installed_version"`
	RunningVersion            string                    `json:"running_version,omitempty"`
	Reason                    string                    `json:"reason,omitempty"`
	ConnectorHash             string                    `json:"connector_hash,omitempty"`
	EnrollmentID              string                    `json:"enrollment_id,omitempty"`
	GrantGeneration           int64                     `json:"grant_generation,omitempty"`
	CredentialGeneration      int64                     `json:"credential_generation,omitempty"`
	BusinessProtocols         []int                     `json:"runtime_business_protocols,omitempty"`
	RuntimeCapabilities       []string                  `json:"runtime_capabilities,omitempty"`
	Capabilities              []string                  `json:"capabilities,omitempty"`
}

func newRuntimeUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func validRuntimeOrigin(origin string) bool {
	u, err := url.Parse(origin)
	return len(origin) <= 512 && err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && origin == "https://"+strings.ToLower(u.Host) && u.Port() != "443"
}

func runtimeOwner(s Store) (string, error) {
	gen, err := installationGeneration(s, installationFileVersion)
	if err != nil {
		return "", errors.New("runtime_store_unverified")
	}
	host, err := os.Hostname()
	if err != nil || host == "" {
		return "", errors.New("runtime_host_unverified")
	}
	return digest(fmt.Sprintf("%s\n%d\n%s", host, os.Geteuid(), gen)), nil
}

func runtimeStateFile(s Store, key string) string {
	return filepath.Join(s.Dir, "runtime-v1", key+".json")
}

func readRuntimeRecord(s Store, key string) (runtimeRecord, error) {
	var r runtimeRecord
	err := doctorReadJSON(runtimeStateFile(s, key), 64<<10, &r)
	if err != nil {
		return r, err
	}
	if j := r.Retirement; j != nil && (!runtimeBusinessUUID(j.Operation) || j.Generation < 1 ||
		j.Next != "" && (len(j.Next) != 43 || j.Generation != r.CredentialGeneration) ||
		j.Next == "" && j.Generation+1 != r.CredentialGeneration) {
		return r, errors.New("runtime_retirement_unverified")
	}
	if !validRuntimeSupervision(r) {
		return r, errors.New("runtime_supervision_unverified")
	}
	if r.V != 1 || !bodyHashPattern.MatchString(r.Owner) || !opaqueID.MatchString(r.Installation) || !validRuntimeOrigin(r.APIURL) || digest(r.APIURL) != key || !opaqueID.MatchString(r.ID) || len(r.Connector) != 43 || r.Grants == nil || r.Generation < 0 || r.CredentialGeneration < 1 || r.ConnectorIssuedAt <= 0 || r.PendingRotation != nil && (r.PendingRotation.Expected != r.CredentialGeneration || len(r.PendingRotation.Token) != 43) {
		return r, errors.New("runtime_identity_changed")
	}
	// Remove retired grants from persisted records before validation. Never
	// translate them into broader permissions or accept them on the wire.
	for pair, grant := range r.Grants {
		grant.Capabilities = slices.DeleteFunc(grant.Capabilities, func(c string) bool {
			return c == "agent.interaction/v1" || c == "agent.interaction/v2" || c == "quick.submit/v1"
		})
		r.Grants[pair] = grant
		if !validRuntimeCapabilities(grant.Capabilities) {
			return r, errors.New("runtime_grant_invalid")
		}
	}
	binding, err := runtimeBinding(s, r)
	if err != nil {
		return r, err
	}
	if r.Binding != binding {
		return r, errRuntimeOwnerChanged
	}
	return r, nil
}

func saveRuntimeRecord(s Store, key string, r runtimeRecord) error {
	b, err := json.Marshal(r)
	if err != nil || len(b) > 64<<10 {
		return errors.New("runtime_capacity")
	}
	return atomicWrite(runtimeStateFile(s, key), b, 0600)
}

// The Store lock serializes this with enrollment, presence signing and
// business claims. Keep a disabled generation: uninstall must still account
// for an exposed connector even after its last Pair was removed.
func (s Store) retireRuntimeGrantsLocked(key, installation string, refs map[string]bool) error {
	r, err := readRuntimeRecord(s, key)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if r.Installation != installation {
		return errors.New("runtime_identity_changed")
	}
	changed := false
	for id, grant := range r.Grants {
		if grant.KeyDigest == "" || !refs[digest(id)] {
			continue
		}
		r.Grants[id] = runtimeGrant{Generation: grant.Generation + 1, OperationID: newRuntimeUUID()}
		if r.LastOperation == grant.OperationID {
			r.LastOperation, r.LastDigest = "", ""
		}
		changed = true
	}
	if !changed {
		return nil
	}
	// Fence management writes prepared from the previous grant snapshot.
	r.Generation++
	return saveRuntimeRecord(s, key, r)
}

func runtimeCommand(ctx context.Context, s Store, args []string, in io.Reader) (any, error) {
	if len(args) < 1 {
		return nil, errors.New("invalid_runtime_operation")
	}
	op := args[0]
	if op == "maintenance-status" && len(args) == 3 && args[1] == "--stdin-frame" && args[2] == "--json" {
		raw, p, scope, err := pairedManagementFrame(ctx, s, runtimeLifecycleCapability, "status", in)
		if err != nil {
			return nil, err
		}
		f, err := parseLifecycleFrame("status", raw)
		if err != nil {
			return nil, err
		}
		return handleManagedLifecycle(scope, s, s.api(), p, "status", *f)
	}
	if op == "install-update" || op == "install-system-update" {
		return runtimeInstallerUpdate(ctx, s, args[1:], op == "install-system-update")
	}
	switch op {
	case "prepare-system", "adopt-install", "start", "stop", "restart", "status", "ensure", "enable-supervision", "disable-supervision", "enroll", "confirm-enrollment", "revoke", "rotate-connector":
	default:
		return nil, errors.New("invalid_runtime_operation")
	}
	var framed, asJSON, userService bool
	var origin string
	flags, err := flags("daemon", args[1:], func(f *flag.FlagSet) {
		if op == "adopt-install" {
			f.BoolVar(&userService, "user-service", false, "")
		}
		f.BoolVar(&framed, "stdin-frame", false, "")
		f.BoolVar(&asJSON, "json", false, "")
		f.StringVar(&origin, "origin", "", "")
	})
	if err != nil || flags.NArg() != 0 || !asJSON || framed == (origin != "") {
		return nil, errors.New("invalid_runtime_arguments")
	}
	var q runtimeRequest
	if framed {
		if op == "adopt-install" || op == "prepare-system" {
			return nil, errors.New("invalid_runtime_operation")
		}
		var frame json.RawMessage
		if readStrictFrame(ctx, in, &frame, 4096) != nil || decodeQuickResultObject(frame, &q) != nil {
			return nil, errors.New("invalid_runtime_frame")
		}
	} else {
		id, err := s.installation()
		if err != nil {
			return nil, errors.New("installation_unavailable")
		}
		q = runtimeRequest{V: 1, InstallationID: id, APIURL: origin}
	}
	if q.V != 1 || !validRuntimeOrigin(q.APIURL) || !opaqueID.MatchString(q.InstallationID) {
		return nil, errors.New("invalid_runtime_scope")
	}
	hasGrant := op == "enroll" || op == "revoke" || op == "confirm-enrollment"
	if hasGrant && (!opaqueID.MatchString(q.PairID) || q.GrantGeneration <= 0) || !hasGrant && (q.PairID != "" || q.GrantGeneration != 0) {
		return nil, errors.New("invalid_runtime_grant")
	}
	if !validRuntimeCapabilities(q.Capabilities) || op != "enroll" && op != "confirm-enrollment" && len(q.Capabilities) != 0 {
		return nil, errors.New("invalid_runtime_capability")
	}
	if framed && op != "status" && (!opaqueID.MatchString(q.OperationID) || !opaqueID.MatchString(q.RuntimeID) || q.Generation == nil || *q.Generation < 0) {
		return nil, errors.New("runtime_generation_required")
	}
	// Only a local installer may request privileged registration. Neither
	// framed requests nor ordinary lifecycle commands enter this path.
	if op == "adopt-install" && platformOS == "linux" && !userService {
		if _, err := os.Stat("/run/systemd/system"); err == nil {
			if os.Geteuid() == 0 {
				return nil, errSystemInstallRoot
			}
			op = "adopt-system"
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, errSystemManagerUnavailable
		}
	}
	result, err := manageRuntimeScope(ctx, s, op, q, !framed, true)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// Existing scopes are read under the lifecycle locks. The shared store lock
// is only needed to choose and publish the first identity for this origin.
func ensureRuntimeRecord(ctx context.Context, s Store, key string, q runtimeRequest) error {
	path := runtimeStateFile(s, key)
	dir := filepath.Dir(path)
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return err
		}
		return doctorDirectory(dir)
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ensureDir(dir, true); err != nil {
		return err
	}
	if err := doctorDirectory(dir); err != nil {
		return err
	}
	if _, err := readRuntimeRecord(s, key); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	owner, err := runtimeOwner(s)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) >= 160 {
		return errors.New("runtime_scope_capacity")
	}
	r := runtimeRecord{V: 1, APIURL: q.APIURL, Owner: owner, ID: newRuntimeUUID(), Installation: q.InstallationID, Connector: randomID(), CredentialGeneration: 1, ConnectorIssuedAt: time.Now().Unix(), Grants: map[string]runtimeGrant{}}
	r.Binding, err = runtimeBinding(s, r)
	if err != nil {
		return err
	}
	return saveRuntimeRecord(s, key, r)
}

func manageRuntime(ctx context.Context, s Store, op string, q runtimeRequest, interactive bool) (runtimeStatus, error) {
	return manageRuntimeScope(ctx, s, op, q, interactive, interactive)
}

func manageRuntimeScope(ctx context.Context, s Store, op string, q runtimeRequest, interactive, direct bool) (runtimeStatus, error) {
	var result runtimeStatus
	id, err := s.existingInstallation()
	if err != nil || id != q.InstallationID {
		return result, errors.New("installation_changed")
	}
	if os.Geteuid() == 0 && op != "stop" && op != "revoke" {
		return runtimeStatus{V: 1, HostOS: hostOS(), Installation: id, APIURL: q.APIURL, State: "unsupported", InstalledVersion: version, Reason: "privileged_user"}, nil
	}
	key := digest(q.APIURL)
	dir := filepath.Dir(runtimeStateFile(s, key))
	if err := ensureRuntimeRecord(ctx, s, key, q); err != nil {
		return result, err
	}
	binary, err := os.Executable()
	if err != nil {
		return result, err
	}
	_, releaseBinary, err := lockRuntimeRegistry(ctx, binary)
	if err != nil {
		return result, err
	}
	defer releaseBinary()
	control, err := lockFile(ctx, filepath.Join(dir, ".control"))
	if err != nil {
		return result, err
	}
	defer control()
	r, err := readRuntimeRecord(s, key)
	if direct && errors.Is(err, errRuntimeOwnerChanged) && r.Installation == id && (op == "status" || op == "stop") {
		return inspectDetachedIdentity(ctx, s, key, r, op, q, interactive)
	}
	if err != nil {
		return result, err
	}
	if r.Installation != id {
		return result, errors.New("runtime_identity_changed")
	}
	if j := r.Retirement; j != nil && j.Next != "" && op != "status" && op != "stop" && op != "revoke" {
		return result, errors.New("runtime_retirement_pending")
	}
	if op != "status" && op != "stop" && op != "revoke" && op != "disable-supervision" {
		if err := checkUninstallFence(s); err != nil {
			return result, err
		}
	}
	if op == "adopt-install" || op == "adopt-system" || op == "prepare-system" {
		// Only the installed executable in its verified slot may adopt a scope.
		if _, err := verifiedUpgradeImage(binary); err != nil || r.Executable != "" && r.Executable != binary {
			return result, errors.New("runtime_installation_unverified")
		}
	}
	userManager := newRuntimeUserManager(ctx)
	if op == "adopt-system" && userManager.preferBootService(ctx, r) {
		op = "adopt-install"
	}
	if op == "adopt-system" {
		status, err := adoptSystemRuntime(ctx, s, key, r, binary, runSystemInstallCommand)
		if err != errAdoptUserService {
			return status, err
		}
		// Only a preflight can select the normal user installation path.
		// Keep both lifecycle locks through selection and activation.
		op = "adopt-install"
	}
	if r.RetiredService != "" && op != "status" && op != "revoke" && op != "stop" && !(op == "ensure" && r.ManualStop) {
		if err := retireRuntimeService(ctx, s, key, &r); err != nil {
			return result, err
		}
	}
	if op == "prepare-system" {
		return prepareSystemRuntime(ctx, s, key, r, binary, newRuntimeUUID())
	}
	if interactive && op != "status" {
		g := r.Generation
		q.Generation = &g
		q.RuntimeID = r.ID
		q.OperationID = randomID()
	}
	live, err := observeRuntime(s, key, r)
	unresponsive := err != nil
	if unresponsive && op != "status" && op != "stop" && op != "disable-supervision" && !(op == "restart" && r.ServiceToken != "") && op != "revoke" {
		return result, err
	}
	// Keep action receipts and idempotent responses consistent with status.
	// Reuse the manager probe for policy decisions, but inspect registration
	// against the final record after starting or retiring a service.
	withService := func(status runtimeStatus) runtimeStatus {
		switch op {
		case "status", "adopt-install", "start", "stop", "restart", "ensure", "enable-supervision", "disable-supervision":
			setRuntimeServiceLevel(ctx, s, key, r, &status)
			if platformOS == "linux" && (r.DisabledSystem != nil || r.Definition != nil && r.Definition.System) {
				status.SupervisionBackend = "systemd"
			} else {
				status.SupervisionBackend = userManager.backend()
			}
		}
		return status
	}
	result = runtimeProjection(ctx, s, key, r, live, unresponsive)
	if op == "status" || op == "adopt-install" {
		result = withService(result)
		if op == "status" {
			return result, nil
		}
		retry, err := shouldAdoptInstalledService(ctx, s, key, r, result, live != nil)
		if err != nil || !retry {
			return result, err
		}
	}
	if op == "confirm-enrollment" && !result.ConfirmEnrollment {
		return runtimeStatus{}, errors.New("runtime_enrollment_confirmation_unavailable")
	}
	if op == "enroll" || op == "confirm-enrollment" {
		for _, capability := range q.Capabilities {
			if !slices.Contains(result.RuntimeCapabilities, capability) {
				return runtimeStatus{}, errors.New("runtime_capability_unavailable")
			}
		}
	}
	if op == "confirm-enrollment" {
		current, err := confirmRuntimeEnrollment(ctx, s, key, q)
		if err != nil {
			return runtimeStatus{}, err
		}
		if live != nil {
			confirmed, err := runtimeIPC(current)
			if err != nil {
				return runtimeStatus{}, err
			}
			result = runtimeProjection(ctx, s, key, current, confirmed, false)
		}
		return addRuntimeEnrollment(result, current, op, q), nil
	}
	var enrolling Pair
	var keyHash string
	if op == "enroll" {
		// A previous enrollment receipt is valid only while the same Pair
		// remains active, even if retirement stopped after writing its marker.
		enrolling, err = replyPair(s, q.PairID)
		if err != nil || enrolling.InstallationID != id || strings.TrimSuffix(enrolling.APIURL, "/") != r.APIURL {
			return runtimeStatus{}, errors.New("runtime_pair_unavailable")
		}
		// A lost rotation response may have made the old connector unusable.
		// Require positive proof before returning it in any enrollment receipt.
		// If the old credential still holds, a first Pair can enroll even when
		// the last Pair was removed before the pending POST could commit.
		if r.PendingRotation != nil && !runtimeCredentialMatches(ctx, runtimeHTTPClient(s), r, r.Connector, r.CredentialGeneration) {
			return runtimeStatus{}, errors.New("runtime_rotation_unconfirmed")
		}
		keyHash = digest(enrolling.EncryptionKey)
	}
	if op == "enroll" || op == "revoke" {
		g := r.Grants[q.PairID]
		if q.RuntimeID == r.ID && g.OperationID == q.OperationID && g.Generation == q.GrantGeneration && g.KeyDigest == keyHash && slices.Equal(g.Capabilities, q.Capabilities) {
			return addRuntimeEnrollment(result, r, op, q), nil
		}
	}
	raw, _ := json.Marshal(q)
	content := digest(op + "\n" + string(raw))
	if r.LastOperation == q.OperationID {
		if r.LastDigest != content || op == "enroll" || op == "revoke" {
			return runtimeStatus{}, errors.New("runtime_operation_conflict")
		}
		if op == "stop" && r.RetiredService != "" {
			if err := retireRuntimeService(ctx, s, key, &r); err != nil {
				return runtimeStatus{}, err
			}
			live, err = observeRuntime(s, key, r)
			return withService(runtimeProjection(ctx, s, key, r, live, err != nil)), nil
		}
		return withService(addRuntimeEnrollment(result, r, op, q)), nil
	}
	if q.RuntimeID == r.ID && op == "ensure" && (r.ManualStop || live != nil) {
		return withService(result), nil
	}
	if q.RuntimeID != r.ID || q.Generation == nil || *q.Generation != r.Generation {
		return runtimeStatus{}, errors.New("runtime_generation_changed")
	}
	if _, managed := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate); managed && op == "enable-supervision" && r.DisabledSystem == nil {
		return runtimeStatus{}, errors.New("runtime_lifecycle_scope_changed")
	}
	if systemLifecycleAction(r, op) {
		if err := manageSystemLifecycle(ctx, s, key, binary, op, q.OperationID, content, &r, live); err != nil {
			return runtimeStatus{}, err
		}
		live, err = observeRuntime(s, key, r)
		if err != nil {
			return runtimeStatus{}, err
		}
		return withService(runtimeProjection(ctx, s, key, r, live, false)), nil
	}
	if _, managed := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate); managed && op == "disable-supervision" && (live == nil || r.ManualStop || r.SupervisionRevision == "") {
		return runtimeStatus{}, errors.New("runtime_lifecycle_scope_changed")
	}
	old := r
	if d := serviceDefinition(r, r.ServiceToken); d != nil && (op == "stop" || op == "restart" || op == "start" && live == nil) {
		enabled, e := serviceEnabled(ctx, d)
		if e == nil && !enabled {
			r.PolicySource = "disabled"
			r.SupervisionRevision = ""
		} else if e != nil && op != "stop" {
			return result, e
		} else if enabled && !d.System {
			userManager.configHome = d.ConfigHome
		}
	}
	adopt := op == "adopt-install"
	if adopt {
		r.PolicySource = "install"
		if legacyDisabledSupervision(r) {
			r.PolicySource = "disabled"
		} else if !r.ManualStop && userManager.canRegister() {
			r.SupervisionRevision = newRuntimeUUID()
		} else if !r.ManualStop {
			r.SupervisionRevision = ""
		}
	}
	modeChange := adopt && r.SupervisionRevision != "" ||
		op == "enable-supervision" && r.SupervisionRevision == "" ||
		op == "disable-supervision" && r.SupervisionRevision != ""
	if op == "enable-supervision" {
		backend := userManager.backend()
		if backend == "unavailable" || officialInstallPath(binary) && !userManager.canRegister() {
			return result, errors.New("runtime_supervision_unavailable")
		}
	}
	restart := op == "restart" || modeChange && (live != nil || unresponsive) && !r.ManualStop
	wantStart := adopt && r.PolicySource != "disabled" && !r.ManualStop || op == "start" || restart || op == "ensure" && !r.ManualStop
	if op == "enable-supervision" {
		r.PolicySource = "explicit"
	}
	if op == "enable-supervision" && modeChange {
		r.SupervisionRevision = newRuntimeUUID()
	}
	if op == "disable-supervision" {
		r.PolicySource = "disabled"
		r.SupervisionRevision = ""
		r.Recovery.CooldownUntil = 0
	}
	if op == "ensure" && r.SupervisionRevision != "" && (r.ServiceToken != "" || r.Recovery.CooldownUntil > time.Now().Unix()) {
		// The session manager owns this attempt. An ensure must not reset its budget.
		return withService(result), nil
	}
	if wantStart && r.SupervisionRevision != "" && live == nil && r.Recovery.CooldownUntil > time.Now().Unix() {
		return result, errors.New("runtime_recovery_cooldown")
	}
	if wantStart && r.SupervisionRevision != "" && (live == nil || restart) && !adopt {
		backend := userManager.backend()
		if op == "start" && live == nil && r.PolicySource == "install" && r.Definition == nil {
			// A previous installer may have committed its intent before discovering
			// that the service directory was unavailable. Existing tokens still
			// go through the normal verified retirement before a detached launch.
			if !userManager.canRegister() {
				r.SupervisionRevision = ""
			}
		} else if backend == "unavailable" || r.Definition != nil && !r.Definition.System && !userManager.canRegister() {
			return result, errors.New("runtime_supervision_unavailable")
		}
	}
	switch {
	case op == "rotate-connector":
		if r.Retirement != nil {
			return runtimeStatus{}, errors.New("runtime_enrollment_required")
		}
		if err = rotateRuntimeConnector(ctx, s, key, &r, runtimeHTTPClient(s)); err != nil {
			return runtimeStatus{}, err
		}
	case op == "enroll" || op == "revoke":
		g := r.Grants[q.PairID]
		if op == "enroll" {
			r.Retirement = nil
		}
		// The owner can revoke through the service while this host is offline.
		if q.GrantGeneration <= g.Generation {
			return runtimeStatus{}, errors.New("runtime_grant_changed")
		}
		if g.Generation == 0 && len(r.Grants) >= 128 {
			return runtimeStatus{}, errors.New("runtime_grant_capacity")
		}
		r.Grants[q.PairID] = runtimeGrant{Generation: q.GrantGeneration, KeyDigest: keyHash, OperationID: q.OperationID, Capabilities: slices.Clone(q.Capabilities)}
	case op == "stop":
		r.ManualStop = true
	case wantStart:
		r.ManualStop = false
		if live == nil || restart {
			if r.DisabledSystem != nil && r.Executable != binary {
				return runtimeStatus{}, errors.New("runtime_installation_unverified")
			}
			r.Epoch = newRuntimeUUID()
			r.Executable, err = os.Executable()
			if err == nil {
				err = rememberRuntimeBinary(s, r.Executable)
				if err == nil {
					err = checkRuntimeInstallerGuard(r.Executable)
				}
			}
			if err != nil {
				return runtimeStatus{}, err
			}
		}
	}
	if op == "stop" || restart || wantStart && live == nil || modeChange && old.ServiceToken != "" {
		r.fenceService()
		if wantStart && r.SupervisionRevision != "" {
			r.ServiceToken = newRuntimeUUID()
			r.Recovery = runtimeRecovery{}
		}
	}
	r.Generation++
	r.LastOperation = q.OperationID
	r.LastDigest = content
	// A stop or local revocation and the signing of a presence receipt serialize
	// on the same store lock. Network and process waits are outside that lock.
	gate, managed := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate)
	if managed && gate.Capability == runtimeLifecycleCapability {
		if err := refreshRuntimeBusinessGrant(ctx, s, API{Client: runtimeHTTPClient(s)}); err != nil {
			return runtimeStatus{}, err
		}
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return runtimeStatus{}, err
	}
	if managed && gate.Capability == runtimeLifecycleCapability {
		if err := runtimeBusinessClaim(ctx, s); err != nil {
			unlock()
			return runtimeStatus{}, err
		}
	}
	latest, e := readRuntimeRecord(s, key)
	if e != nil || latest.Generation != old.Generation || latest.ServiceToken != old.ServiceToken {
		err = errors.New("runtime_generation_changed")
	} else if op == "enroll" {
		// Retiring a Pair before its first grant cannot advance the Runtime
		// generation. Recheck the original credentials under the commit lock.
		if current, e := replyPair(s, q.PairID); e != nil || current != enrolling {
			err = errors.New("runtime_pair_unavailable")
		}
	}
	if err == nil {
		err = saveRuntimeRecord(s, key, r)
	}
	unlock()
	if err != nil {
		return runtimeStatus{}, err
	}
	if r.RetiredService != "" && op != "revoke" {
		if err = retireRuntimeService(ctx, s, key, &r); err != nil {
			return runtimeStatus{}, err
		}
	}
	if op == "stop" || restart && (live != nil || unresponsive) {
		if err = waitRuntimeExit(ctx, s, key, old); err != nil {
			return runtimeStatus{}, err
		}
		live = nil
		unresponsive = false
	}
	if wantStart && live == nil {
		live, err = userManager.startDesiredRuntime(ctx, s, key, &r)
		if err != nil {
			return runtimeStatus{}, err
		}
	}
	if live != nil && (op == "enroll" || op == "revoke" || op == "rotate-connector") {
		// The grant is already durable. A missed wakeup reply must not carry
		// the previous connector's state into the new enrollment receipt.
		if updated, err := runtimeIPC(r); err == nil {
			live = updated
		} else {
			live.RelayReason, live.RelayConnected = "", false
		}
	}
	result = runtimeProjection(ctx, s, key, r, live, unresponsive)
	return withService(addRuntimeEnrollment(result, r, op, q)), nil
}

// A trusted SSH confirmation may wake the exact grant that was committed at
// the API. It cannot create a grant, undo a revocation or start the process.
func confirmRuntimeEnrollment(ctx context.Context, s Store, key string, q runtimeRequest) (runtimeRecord, error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return runtimeRecord{}, err
	}
	defer unlock()
	current, err := readRuntimeRecord(s, key)
	if err != nil {
		return runtimeRecord{}, err
	}
	grant := current.Grants[q.PairID]
	pair, err := replyPair(s, q.PairID)
	if err != nil || current.Installation != q.InstallationID || current.ID != q.RuntimeID ||
		pair.InstallationID != current.Installation || strings.TrimSuffix(pair.APIURL, "/") != current.APIURL ||
		grant.KeyDigest != digest(pair.EncryptionKey) || grant.Generation != q.GrantGeneration ||
		grant.OperationID != q.OperationID || !slices.Equal(grant.Capabilities, q.Capabilities) {
		return runtimeRecord{}, errors.New("runtime_grant_changed")
	}
	if grant.Confirmed {
		return current, nil
	}
	grant.Confirmed = true
	current.Grants[q.PairID] = grant
	current.RelayConfirmation = newRuntimeUUID()
	return current, saveRuntimeRecord(s, key, current)
}

func addRuntimeEnrollment(result runtimeStatus, r runtimeRecord, op string, q runtimeRequest) runtimeStatus {
	if op == "enroll" || op == "revoke" || op == "confirm-enrollment" {
		result.EnrollmentID = q.OperationID
		result.ConnectorHash = digest(r.Connector)
		result.CredentialGeneration = r.CredentialGeneration
		result.GrantGeneration = r.Grants[q.PairID].Generation
		result.Capabilities = slices.Clone(r.Grants[q.PairID].Capabilities)
	}
	return result
}

func runtimeProjection(ctx context.Context, s Store, key string, r runtimeRecord, live *runtimeLive, unresponsive bool) runtimeStatus {
	result := runtimeStatus{V: 1, APIURL: r.APIURL, Installation: r.Installation, ID: r.ID, Epoch: r.Epoch, Generation: r.Generation, ManualStop: r.ManualStop, State: "stopped", InstalledVersion: version, CredentialGeneration: r.CredentialGeneration}
	result.HostOS = hostOS()
	result.PolicySource = r.PolicySource
	result.SystemSupervisionDisabled = r.DisabledSystem != nil
	result.CleanupPending = r.ManualStop && r.RetiredService != ""
	result.SupervisionMode, result.Health = "detached", "stopped"
	business := installedRuntimeBusiness()
	if live != nil {
		business = live.Business
	}
	if !unresponsive && business != nil && business.Protocol == 1 {
		result.ConfirmEnrollment = business.ConfirmEnrollment
		// Only the authenticated daemon can confirm it runs the cleanup worker.
		result.PairRetirement = live != nil && !r.ManualStop && slices.Contains(business.Capabilities, runtimeIPCPairRetirement)
		result.BusinessProtocols = []int{1}
		for _, capability := range runtimeBusinessCapabilities {
			if slices.Contains(business.Capabilities, capability) {
				result.RuntimeCapabilities = append(result.RuntimeCapabilities, capability)
			}
		}
	}
	if r.SupervisionRevision != "" {
		result.SupervisionMode = "user_session"
	}
	if r.ServiceToken != "" && !r.ManualStop && live == nil && !unresponsive {
		switch {
		case r.Recovery.CooldownUntil == 0:
			// The token records intent before the session manager receives the
			// service. It can also outlive the manager's login session.
			probe, cancel := context.WithTimeout(ctx, 750*time.Millisecond)
			service, err := inspectRuntimeService(probe, s, key, r.ServiceToken)
			cancel()
			if err != nil {
				result.State, result.Health, result.Reason = "starting", "unresponsive", "runtime_service_unverified"
			} else if service.exists && !service.inactive {
				result.State, result.Health = "starting", "recovering"
			}
		case r.Recovery.CooldownUntil > time.Now().Unix():
			result.Health = "cooldown"
		}
	}
	result.RecoveryCount, result.LastRecoveryAt, result.CooldownUntil = r.Recovery.Count, r.Recovery.LastRecoveryAt, r.Recovery.CooldownUntil
	if unresponsive {
		result.State, result.Health, result.Reason = "starting", "unresponsive", "runtime_ipc_unconfirmed"
	} else if live != nil {
		result.Health, result.RelayReason = "ready", live.RelayReason
		result.Traffic = live.Traffic
		if live.WorkHealth == "stalled" || live.WorkHealth == "busy" {
			result.Health = live.WorkHealth
		}
		result.RunningVersion = live.Version
		result.RelayConnected = live.RelayConnected
		result.State = "running"
	}
	return result
}

func sleepRuntime(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
