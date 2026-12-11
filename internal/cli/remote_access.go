package cli

import (
	"context"
	"crypto/hmac"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
)

const accessPurpose = "mobterm/access/1"
const accessFile = "remote-access-v1.json"

// One committed row owns every action for a migrated Pair. Its activation
// token is private to the installation and changes on every new grant.
type localAccess struct {
	Binding    string `json:"binding"`
	Operation  string `json:"operation_id"`
	Expected   int64  `json:"expected_revision"`
	Revision   int64  `json:"revision"`
	Generation int64  `json:"policy_generation"`
	Enabled    bool   `json:"enabled"`
	PiGate     bool   `json:"pi_gate"`
	Token      string `json:"token,omitempty"`
}
type accessRows map[string]localAccess

const maxAccessGeneration = 1<<53 - 1

func readPairMap[T any](s Store, name string) (map[string]T, error) {
	m := map[string]T{}
	err := s.readJSON(name, &m)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("invalid_pair_configuration")
	}
	return m, nil
}
func readAccess(s Store) (accessRows, error) {
	m, err := readPairMap[localAccess](s, accessFile)
	if err != nil {
		return nil, err
	}
	if err := validateAccess(m); err != nil {
		return nil, err
	}
	return m, nil
}

func validateAccess(m accessRows) error {
	for id, r := range m {
		if !opaqueID.MatchString(id) || !bodyHashPattern.MatchString(r.Binding) || !opaqueID.MatchString(r.Operation) || r.Expected < 0 || r.Revision <= 0 || r.Revision > maxAccessGeneration || r.Revision-1 != r.Expected || r.Generation < 0 || r.Generation > maxAccessGeneration || r.Enabled && (!opaqueID.MatchString(r.Token) || r.Generation < 1) || !r.Enabled && (r.Token != "" || r.PiGate) {
			return errors.New("invalid_access_configuration")
		}
	}
	return nil
}

func accessBinding(p Pair) string {
	return digest(strings.Join([]string{strings.TrimSuffix(p.APIURL, "/"), p.InstallationID, p.PairID, p.SendToken, p.EncryptionKey}, "\x00"))
}

// Never copy effective unified rights into a file an older binary can read.
func legacyWriterAllowed(s Store, id string) error {
	m, err := readAccess(s)
	if err != nil {
		return err
	}
	if _, ok := m[id]; ok {
		return errors.New("unified_configuration_required")
	}
	return nil
}

// Callers hold Store.lock. Commit the deny before retiring identity or
// pruning legacy projection files; a crash cannot publish the old grant.
func invalidateAccessLocked(s Store, id string, retire bool) error {
	rows, err := readAccess(s)
	if err != nil {
		return err
	}
	r, ok := rows[id]
	if !ok {
		return nil
	}
	if r.Enabled {
		r.Expected, r.Revision = r.Revision, r.Revision+1
		r.Token, r.Enabled, r.PiGate, r.Operation = "", false, false, randomID()
		rows[id] = r
		if err := s.writeJSON(accessFile, rows); err != nil {
			return err
		}
	}
	if retire {
		if _, err := accessProjection(s, id, true); err != nil {
			return err
		}
		delete(rows, id)
		return s.writeJSON(accessFile, rows)
	}
	return nil
}

type accessCapability struct {
	id, agent, approval, interaction, reply string
	special                                 bool
}

var accessCatalog = []accessCapability{
	{"codex.approval", "codex", "codex", "", "", false},
	{"codex.async-question", "codex", "", "followupMessage", "", false},
	{"codex.append", "codex", "", "", appendScope, false},
	{"claude.approval", "claude", "claude", "", "", false},
	{"claude.question", "claude", "", "question", "", false},
	{"claude.elicitation", "claude", "", "elicitation", "", false},
	{"claude.reply", "claude", "", "", "claude", false},
	{"opencode.approval", "opencode", "opencode", "approval", "", false},
	{"opencode.form", "opencode", "", "form", "", false},
	{"opencode.reply", "opencode", "", "", "opencode", false},
	{"pi.reply", "pi", "", "", "pi", false},
	{"pi.tool-gate", "pi", "", "approval", "", true},
}

// A specific migrated Pair needs only its canonical record. For fan-out, a
// damaged legacy file may return verified migrated recipients alongside its
// error. No partially decoded legacy data can become authority.
func effectivePairMap[T any](s Store, filename, pairID string, project func(localAccess) T) (map[string]T, error) {
	var rows accessRows
	var err error
	if pairID != "" {
		rows, err = readAccess(s)
		if err != nil {
			return nil, err
		}
	}
	m := map[string]T{}
	var legacyErr error
	if _, migrated := rows[pairID]; !migrated {
		m, legacyErr = readPairMap[T](s, filename)
		if legacyErr != nil {
			m = map[string]T{}
		}
		// A tombstone may commit while reading the old file. Apply canonical
		// overrides after the legacy read, as on the locked mutation paths.
		rows, err = readAccess(s)
		if err != nil {
			return nil, err
		}
	}
	if len(rows) == 0 {
		return m, legacyErr
	}
	pairs, err := s.pairs()
	if err != nil {
		return nil, err
	}
	installation, err := s.existingInstallation()
	if err != nil {
		return nil, err
	}
	for id, r := range rows {
		delete(m, id)
		p := pairs[id]
		if (pairID == "" || pairID == id) && r.grants(p, id, installation) {
			m[id] = project(r)
		}
	}
	if legacyErr != nil && pairID == "" {
		for id, p := range pairs {
			if _, migrated := rows[id]; !migrated && p.Status == "active" && p.InstallationID == installation {
				return m, legacyErr
			}
		}
		return m, nil
	}
	return m, legacyErr
}

func (r localAccess) grants(p Pair, id, installation string) bool {
	return r.Enabled && p.Status == "active" && p.PairID == id && p.InstallationID == installation && accessBinding(p) == r.Binding
}

func localApprovals(s Store, pairID string) (map[string]map[string]int64, error) {
	return effectivePairMap(s, "approval-policy-v2.json", pairID, approvalScopes)
}

func approvalScopes(r localAccess) map[string]int64 {
	m := map[string]int64{}
	for _, c := range accessCatalog {
		if c.approval != "" {
			m[c.approval] = r.Generation
		}
	}
	return m
}
func localInteractions(s Store, pairID string) (InteractionPolicy, error) {
	return effectivePairMap(s, "interaction-policy-v1.json", pairID, interactionScopes)
}

func interactionScopes(r localAccess) map[string]map[string]int64 {
	m := map[string]map[string]int64{}
	for _, c := range accessCatalog {
		if c.interaction == "" || c.special && !r.PiGate {
			continue
		}
		if m[c.agent] == nil {
			m[c.agent] = map[string]int64{}
		}
		m[c.agent][c.interaction] = r.Generation
	}
	return m
}
func localReplyActivations(s Store, pairID string) (replyActivations, error) {
	return effectivePairMap(s, "reply-activations-v1.json", pairID, replyScopes)
}

func replyScopes(r localAccess) map[string]replyActivation {
	m := map[string]replyActivation{}
	for _, c := range accessCatalog {
		if c.reply != "" {
			m[c.reply] = replyActivation{Revision: r.Revision, Generation: r.Generation, Token: r.Token}
		}
	}
	return m
}

// Legacy per-kind generation values are activation markers. Unified requests
// freeze one authoritative cloud revision, including at the final local claim.
func accessGenerationCurrent(s Store, id string, generation int64) bool {
	rows, err := readAccess(s)
	r, ok := rows[id]
	return err == nil && (!ok || r.Enabled && r.Generation == generation)
}

func accessQuery(s Store, p Pair, path string) string {
	m, err := readAccess(s)
	r := m[p.PairID]
	if err == nil && r.Enabled && accessBinding(p) == r.Binding {
		installation, readErr := s.existingInstallation()
		if readErr != nil || installation != p.InstallationID || !interactionCurrentPair(s, p) {
			return path
		}
		return path + "?access_generation=" + strconv.FormatInt(r.Generation, 10)
	}
	return path
}

type accessFrame struct {
	V            int    `json:"v"`
	Origin       string `json:"api_url"`
	Installation string `json:"installation_id"`
	Pair         string `json:"pair_id"`
	Operation    string `json:"operation_id,omitempty"`
	Expected     *int64 `json:"expected_revision,omitempty"`
	Generation   *int64 `json:"policy_generation,omitempty"`
	Enabled      *bool  `json:"enabled,omitempty"`
	PiGate       *bool  `json:"pi_gate,omitempty"`
	Nonce        string `json:"nonce"`
	Expires      int64  `json:"expires_at"`
	Proof        string `json:"proof"`
}

func (f accessFrame) proof(key []byte, op string) (string, error) {
	parts := []string{accessPurpose, op, f.Origin, f.Installation, f.Pair, f.Operation, "", "", "", "", f.Nonce, strconv.FormatInt(f.Expires, 10)}
	switch op {
	case "configuration":
		if f.Operation != "" || f.Expected != nil || f.Generation != nil || f.Enabled != nil || f.PiGate != nil {
			return "", errors.New("invalid_access_configuration")
		}
	case "apply":
		if !opaqueID.MatchString(f.Operation) || f.Expected == nil || *f.Expected < 0 || *f.Expected >= maxAccessGeneration || f.Generation == nil || *f.Generation < 0 || *f.Generation > maxAccessGeneration || f.Enabled == nil || f.PiGate == nil || !*f.Enabled && *f.PiGate || *f.Enabled && *f.Generation < 1 {
			return "", errors.New("invalid_access_configuration")
		}
		parts[6], parts[7] = strconv.FormatInt(*f.Expected, 10), strconv.FormatInt(*f.Generation, 10)
		parts[8], parts[9] = strconv.FormatBool(*f.Enabled), strconv.FormatBool(*f.PiGate)
	default:
		return "", errors.New("invalid_access_command")
	}
	return replyProof(key, f.Pair, parts)
}

type accessHead struct {
	notifications bool
	expires       int64
}

func accessCloudGrant(ctx context.Context, s Store, api API, p Pair, f accessFrame) (accessHead, error) {
	m, err := api.pairQuery(ctx, s, p, "GET", "/v2/pairs/"+p.PairID+"/remote-access", nil)
	if err != nil {
		return accessHead{}, err
	}
	now := time.Now().Unix()
	expires, ok := m["expires_at"].(float64)
	device, _ := m["device_id"].(string)
	notifications, hasNotifications := m["notifications_enabled"].(bool)
	if !ok || !hasNotifications || expires != float64(int64(expires)) || expires <= float64(now) || expires > float64(now+61) || m["v"] != float64(1) || m["pair_id"] != p.PairID || m["installation_id"] != p.InstallationID || !opaqueID.MatchString(device) || m["mode"] != "unified" || m["profile"] != "standard-v1" || m["operation_id"] != f.Operation || m["pi_gate"] != *f.PiGate || m["policy_generation"] != float64(*f.Generation) {
		return accessHead{}, errors.New("access_grant_unconfirmed")
	}
	return accessHead{notifications: notifications, expires: int64(expires)}, nil
}
func pruneLegacyEntry[T any](s Store, name, id string, write bool) (bool, error) {
	m, err := readPairMap[T](s, name)
	if err != nil {
		return false, err
	}
	if _, ok := m[id]; !ok {
		return true, nil
	}
	if !write {
		return false, nil
	}
	delete(m, id)
	err = s.writeJSON(name, m)
	return err == nil, err
}
func accessProjection(s Store, id string, write bool) (bool, error) {
	// Positive grants exist only in the canonical record. The old files carry
	// no fallback rights when this CLI is downgraded.
	a, err := pruneLegacyEntry[map[string]int64](s, "approval-policy-v2.json", id, write)
	if err != nil {
		return false, err
	}
	i, err := pruneLegacyEntry[map[string]map[string]int64](s, "interaction-policy-v1.json", id, write)
	if err != nil {
		return false, err
	}
	r, err := pruneLegacyEntry[map[string]replyActivation](s, "reply-activations-v1.json", id, write)
	return a && i && r, err
}

func accessCommand(ctx context.Context, s Store, api API, op string, in io.Reader) (any, error) {
	var f accessFrame
	if err := readStrictFrame(ctx, in, &f, 8192); err != nil {
		return nil, err
	}
	if f.V != 1 || !opaqueID.MatchString(f.Pair) || !opaqueID.MatchString(f.Nonce) || !opaqueID.MatchString(f.Installation) {
		return nil, errors.New("invalid_access_identity")
	}
	p, err := replyPair(s, f.Pair)
	if err != nil {
		return nil, err
	}
	if f.Installation != p.InstallationID || f.Origin != strings.TrimSuffix(p.APIURL, "/") {
		return nil, errors.New("access_identity_changed")
	}
	now := time.Now().Unix()
	if f.Expires <= now || f.Expires > now+60 {
		return nil, errors.New("access_frame_expired")
	}
	key, err := decode64(p.EncryptionKey, 32)
	if err != nil {
		return nil, err
	}
	mac, err := f.proof(key, op)
	if err != nil || !hmac.Equal([]byte(mac), []byte(f.Proof)) {
		return nil, errors.New("invalid_access_proof")
	}
	var head accessHead
	if op == "apply" && *f.Enabled {
		head, err = accessCloudGrant(ctx, s, api, p, f)
		if err != nil {
			return nil, err
		}
	}
	lock := s.lockBodyRead
	checkAuthority := checkFreshRuntimeBusinessGrant
	if op == "apply" {
		lock = s.lock
		checkAuthority = runtimeBusinessClaim
	}
	unlock, err := lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := checkAuthority(ctx, s); err != nil {
		return nil, err
	}
	current, err := replyPair(s, f.Pair)
	if err != nil || current != p || f.Expires <= time.Now().Unix() {
		return nil, errors.New("access_identity_changed")
	}
	rows, err := readAccess(s)
	if err != nil {
		return nil, err
	}
	r, unified := rows[f.Pair]
	if unified && r.Binding != accessBinding(p) {
		return nil, errors.New("access_identity_changed")
	}
	if op == "apply" {
		if g, managed := ctx.Value(runtimeBusinessContextKey{}).(*runtimeBusinessGate); managed && *f.Enabled {
			// A management grant can remove the existing Pi gate. It cannot
			// activate a legacy or disabled native policy.
			if !unified || !r.Enabled || *f.PiGate || (!r.PiGate && r.Operation != f.Operation) {
				return nil, errors.New("access_grant_unconfirmed")
			}
			if g.Capability != runtimeAccessCapability {
				return nil, errors.New("runtime_capability_not_authorized")
			}
		}
		if *f.Enabled {
			// A muted Pair may remove its existing Pi gate or confirm an
			// already committed standard configuration without that gate.
			reducesPi := r.Enabled && !*f.PiGate && (r.PiGate || r.Operation == f.Operation)
			if head.expires <= time.Now().Unix() || !head.notifications && !reducesPi {
				return nil, errors.New("access_grant_unconfirmed")
			}
		}
		if *f.Enabled && !unified {
			if _, err := accessProjection(s, f.Pair, false); err != nil {
				return nil, err
			}
		}
		if r.Operation == f.Operation {
			if r.Enabled != *f.Enabled || r.PiGate != *f.PiGate || r.Expected != *f.Expected || r.Generation != *f.Generation {
				return nil, errors.New("access_operation_conflict")
			}
		} else {
			if r.Revision != *f.Expected || *f.Enabled && unified && *f.Generation <= r.Generation {
				return nil, errors.New("access_revision_changed")
			}
			if *f.Generation < r.Generation {
				return nil, errors.New("access_revision_changed")
			}
			r = localAccess{Binding: accessBinding(p), Operation: f.Operation, Expected: *f.Expected, Revision: *f.Expected + 1, Generation: *f.Generation, Enabled: *f.Enabled, PiGate: *f.PiGate}
			if r.Enabled {
				r.Token = randomID()
			}
			rows[f.Pair] = r
			if err := s.writeJSON(accessFile, rows); err != nil {
				return nil, err
			}
			unified = true
		}
		// Return evidence of the exact committed row over this same SSH exec.
		confirmed, readErr := readAccess(s)
		if readErr != nil {
			return nil, readErr
		}
		if confirmed[f.Pair] != r {
			return nil, errors.New("access_commit_unconfirmed")
		}
	}
	mode := "legacy"
	projected := false
	if unified {
		mode = "unified"
		projected, err = accessProjection(s, f.Pair, op == "apply")
	}
	ids := make([]string, 0, len(accessCatalog))
	for _, c := range accessCatalog {
		ids = append(ids, c.id)
	}
	res := map[string]any{"v": 1, "api_url": f.Origin, "installation_id": f.Installation, "pair_id": f.Pair, "nonce": f.Nonce, "mode": mode, "enabled": r.Enabled, "pi_gate": r.PiGate, "revision": r.Revision, "policy_generation": r.Generation, "operation_id": r.Operation, "configuration_saved": unified, "projection_complete": projected, "loaded": "unknown", "capabilities": ids}
	if !unified {
		// A malformed legacy diagnostic must not prevent an authenticated
		// off operation. Report incomplete evidence without inventing grants.
		err = legacyAccessSnapshot(s, f.Pair, res)
		res["legacy_configuration_known"] = err == nil
	}
	if op == "configuration" {
		return res, nil
	}

	return res, err
}

func legacyAccessSnapshot(s Store, id string, res map[string]any) error {
	a, err := readPairMap[map[string]int64](s, "approval-policy-v2.json")
	if err != nil {
		return err
	}
	i, err := readPairMap[map[string]map[string]int64](s, "interaction-policy-v1.json")
	if err != nil {
		return err
	}
	r, err := readPairMap[map[string]replyActivation](s, "reply-activations-v1.json")
	if err != nil {
		return err
	}
	replies := map[string]int64{}
	for scope, activation := range r[id] {
		if activation.Token == "" {
			continue
		}
		if scope == appendScope {
			scope = "codex.append"
		}
		replies[scope] = activation.Generation
	}
	if a[id] == nil {
		a[id] = map[string]int64{}
	}
	if i[id] == nil {
		i[id] = map[string]map[string]int64{}
	}
	res["legacy_approvals"], res["legacy_interactions"], res["legacy_replies"] = a[id], i[id], replies
	return nil
}
