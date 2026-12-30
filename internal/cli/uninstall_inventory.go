package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// This projection is the complete machine receipt. Local secrets, notification
// content, commands, process environments and Agent documents stay off the wire.
type uninstallPlan struct {
	V                     int      `json:"v"`
	AllowPartial          bool     `json:"allow_partial,omitempty"`
	State                 string   `json:"state"`
	Mode                  string   `json:"mode"`
	Operation             string   `json:"operation_id"`
	Digest                string   `json:"plan_digest"`
	Binary                string   `json:"binary_path"`
	Receipt               string   `json:"receipt_path"`
	InstallGeneration     string   `json:"install_generation"`
	Image                 string   `json:"binary_identity"`
	Installations         []string `json:"installation_ids"`
	Configs               []string `json:"config_paths"`
	Pairs                 []string `json:"pair_ids"`
	Origins               []string `json:"origins"`
	Hooks                 []string `json:"hooks"`
	Runtimes              []string `json:"runtimes"`
	Running               []string `json:"running_runtimes"`
	ActiveJobs            []string `json:"active_jobs"`
	Services              []string `json:"services"`
	RequiresSystemRemoval bool     `json:"requires_system_service_removal,omitempty"`
	Blockers              []string `json:"blockers"`
	Retained              []string `json:"retained"`
	Steps                 []string `json:"steps"`

	RetireRoutes bool             `json:"retire_routes,omitempty"`
	Retirements  []uninstallRoute `json:"route_retirements,omitempty"`
}

func (p uninstallPlan) retainedInstallation() bool {
	return p.AllowPartial && p.State == "partial" && slices.Contains(p.Steps, "installation_retained")
}

type uninstallHook struct {
	dir, agent, path, executable string
	native                       bool
	input                        uninstallHookInput
}

// Fingerprint the exact ownership record and user files approved by the preview.
type uninstallHookInput struct {
	record, primary, secondary string
}

func hookInputDigest(value any) string {
	raw, _ := json.Marshal(value)
	return nativeDigest(raw)
}
func uninstallConfigStamp(f *hookFileChange) string {
	if f == nil {
		return ""
	}
	return hookInputDigest([]any{f.Path, f.Identity, f.BeforeExists, f.BeforeSHA, f.Mode})
}

func (expected *uninstallHookInput) verify(record any, primary, secondary *hookFileChange) error {
	if expected != nil && *expected != (uninstallHookInput{hookInputDigest(record), uninstallConfigStamp(primary), uninstallConfigStamp(secondary)}) {
		return errors.New("confirmed hook content or target changed")
	}
	return nil
}

type uninstallRuntime struct {
	s      Store
	key    string
	record runtimeRecord
}
type uninstallInventory struct {
	purge *purgeRecovery
	uninstallPlan
	stores        []Store
	hooks         []uninstallHook
	runtimes      []uninstallRuntime
	remove        map[string]string
	versions      []string
	releaseOnly   bool
	retainedHooks bool
	scopeDigest   string
}

func (p *uninstallInventory) block(code string) {
	if !slices.Contains(p.Blockers, code) {
		p.Blockers = append(p.Blockers, code)
	}
}
func uninstallImageIdentity(path string) (string, error) {
	if err := nativeRealParents(path); err != nil {
		return "", err
	}
	i, err := os.Lstat(path)
	if err != nil || !i.Mode().IsRegular() || i.Mode().Perm()&0111 == 0 {
		return "", errors.New("binary_unverified")
	}
	stat := i.Sys().(*syscall.Stat_t)
	if stat.Nlink != 1 {
		return "", errors.New("binary_shared")
	}
	hash, err := runtimeBinaryDigest(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%s:%d:%d", hash, stat.Dev, stat.Ino), nil
}

func inventoryUninstall(ctx context.Context, s Store, bin, mode, id string) uninstallInventory {
	return inventoryUninstallPlan(ctx, s, bin, mode, id, false)
}

func inventoryUninstallPlan(ctx context.Context, s Store, bin, mode, id string, allowPartial bool) uninstallInventory {
	empty := []string{}
	p := uninstallInventory{uninstallPlan: uninstallPlan{V: 1, AllowPartial: allowPartial, State: "preview", Mode: mode, Operation: id, Binary: bin,
		Receipt: filepath.Join(installMetadataDir(bin), uninstallReceipt), Installations: empty, Configs: empty, Pairs: empty, Origins: empty, Hooks: empty, Runtimes: empty, Running: empty, ActiveJobs: empty, Services: empty, Blockers: empty, Steps: empty,
		Retained: []string{"maintenance_receipt", "scope_index", "maintenance_fence"}}, remove: map[string]string{}}
	if mode == "standard" {
		p.Retained = append(p.Retained, "configuration_credentials_history_results")
	} else if mode == "purge" {
		p.Retained = append(p.Retained, "interruption_recovery_journal")
	}
	meta := installMetadataDir(bin)
	revoked, cancelErr := cancelledPlan(meta)
	if cancelErr != nil {
		p.block("plan_cancellation_unverified")
	} else if revoked.Epoch != "" {
		p.versions = append(p.versions, "admission:"+revoked.Epoch)
		if revoked.Receipt.Operation == id {
			p.block("plan_cancelled")
		}
	}
	provenance, err := readInstallProvenance(bin)
	if err != nil || !officialInstallPath(bin) || provenance.Generation == "untracked" {
		p.block("unmanaged_installation")
	} else {
		p.InstallGeneration = provenance.Generation
		p.Image, err = uninstallImageIdentity(bin)
		if err != nil || provenance.FileID == "" || !sameImageNode(provenance.FileID, imageFileID(bin)) || !strings.HasPrefix(p.Image, provenance.Hash+":") {
			p.block("binary_changed")
		}
	}
	owners, err := readScopeOwners(meta)
	if err != nil {
		p.block(err.Error())
	}
	dirs := make([]string, 0, len(owners)+1)
	for path, owner := range owners {
		dirs = append(dirs, path)
		cfg := Store{path}
		if !registeredScopeCurrent(cfg, owner) {
			// A standard preview can inspect the selected restored store.
			// scanConfig binds its current directory, installation and files
			// to the new confirmation. Never transfer purge authority.
			if mode == "standard" {
				if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
					continue
				}
				if path == s.Dir {
					if id, err := cfg.existingInstallation(); err == nil && id == owner.Installation {
						continue
					}
				}
			}
			p.block("scope_identity_changed")
		}
	}
	// A command-line override can name an unrelated pre-existing store.
	// Never adopt that directory just because it was supplied to uninstall.
	if !slices.ContainsFunc(dirs, func(dir string) bool { return sameInstallScope(s.Dir, dir) }) {
		if _, e := os.Lstat(s.Dir); !errors.Is(e, os.ErrNotExist) {
			p.block("unregistered_configuration")
		}
	}
	dirs = append(dirs, s.Dir)
	slices.Sort(dirs)
	for _, dir := range slices.Compact(dirs) {
		if !safeUninstallPath(dir) {
			p.block("unsafe_configuration")
			continue
		}
		p.Configs = append(p.Configs, dir)
		if slices.ContainsFunc(p.stores, func(cfg Store) bool { return sameInstallScope(cfg.Dir, dir) }) {
			continue
		}
		p.stores = append(p.stores, Store{dir})
		if err := p.scanConfig(ctx, Store{dir}); err != nil {
			p.block("configuration_unverified")
		}
	}
	var prior uninstallPlan
	priorErr := readInstallJSON(p.Receipt, 64<<10, &prior)
	if priorErr != nil && !errors.Is(priorErr, os.ErrNotExist) {
		p.block("receipt_unavailable")
	}
	sameGeneration := priorErr == nil && p.InstallGeneration != "" && prior.InstallGeneration == p.InstallGeneration
	resuming := sameGeneration && prior.Operation == id && !prior.retainedInstallation() &&
		slices.Contains([]string{"running", "partial", "ready_to_remove"}, prior.State)
	if sameGeneration && (prior.Operation != id || prior.Mode != mode || prior.Image != p.Image) && !prior.retainedInstallation() &&
		slices.Contains([]string{"running", "partial", "ready_to_remove"}, prior.State) {
		p.block("recovery_required")
	}
	if sameGeneration && prior.State == "partial" && slices.Contains(prior.Steps, "releasing_fences") {
		p.block("fence_release_required")
	}
	if p.retainedHooks {
		p.Retained = append(p.Retained, "binary", "required_configuration")
		if len(p.hooks) == 0 && len(p.Running) == 0 && len(p.Services) == 0 && !resuming {
			p.block("no_independent_cleanup")
		}
	}
	for _, list := range []*[]string{&p.Retained, &p.Installations, &p.Pairs, &p.Origins, &p.Hooks, &p.Runtimes, &p.Services, &p.Running, &p.ActiveJobs, &p.Blockers, &p.versions} {
		slices.Sort(*list)
		*list = slices.Compact(*list)
	}
	if len(p.remove) > 16384 {
		p.block("purge_manifest_capacity")
	}
	if len(p.Configs) > 32 || len(p.Pairs) > 128 || len(p.Runtimes) > 128 {
		p.block("inventory_capacity")
	}
	if p.exceedsReceiptBudget() {
		// Scope discovery failed the machine budget. Return a bounded preview
		// and no executable plan rather than truncating an executable scope.
		p.block("inventory_capacity")
		p.Hooks = []string{}
		p.Runtimes = []string{}
		p.Running = []string{}
		p.Services = []string{}
		p.ActiveJobs = []string{}
		p.Pairs = []string{}
		p.Origins = []string{}
		p.Configs = []string{}
		if p.AllowPartial {
			p.Retained = []string{"inventory_capacity"}
		}
	}
	data, _ := json.Marshal(struct {
		Plan     uninstallPlan
		Versions []string
		Remove   map[string]string
	}{p.uninstallPlan, p.versions, p.remove})
	p.scopeDigest = digest(string(data))
	p.Digest = p.scopeDigest
	if sameGeneration && prior.Operation == id && prior.retainedInstallation() {
		// A new confirmation after a settled partial attempt is distinct from
		// a delayed replay, even when a transient failure left all files intact.
		p.Digest = digest(p.scopeDigest + "\n" + prior.Digest)
	}
	return p
}

func (p *uninstallInventory) exceedsReceiptBudget() bool {
	sized := p.uninstallPlan
	if p.AllowPartial {
		for _, h := range p.hooks {
			sized.Steps = append(sized.Steps, "removed "+h.agent+" "+h.path+": hook_cleanup_incomplete")
		}
	}
	wire, _ := json.Marshal(sized)
	return len(wire) > 44<<10
}

func sameInstallScope(a, b string) bool {
	if a == b {
		return true
	}
	if doctorDirectory(a) != nil || doctorDirectory(b) != nil {
		return false
	}
	x, e := os.Stat(a)
	y, f := os.Stat(b)
	return e == nil && f == nil && os.SameFile(x, y)
}

// Keep the fence and both lock inodes for processes that already loaded the
// removed binary. The preview and the frozen purge must agree on this set.
func retainedConfigFile(name string) bool {
	return name == ".lock" || name == endpointLock || name == uninstallFence
}

func (p *uninstallInventory) scanConfig(ctx context.Context, s Store) error {
	if _, err := os.Lstat(s.Dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	names, err := doctorRecordNames(ctx, s.Dir, 4096, func(string) bool { return true })
	if err != nil {
		return err
	}
	id, err := s.existingInstallation()
	if err == nil {
		p.Installations = append(p.Installations, id)
		gen, e := installationGeneration(s, installationFileVersion)
		if e != nil {
			return e
		}
		p.versions = append(p.versions, s.Dir+"="+id+"="+gen)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(s.Dir, name)
		_, isInteraction := interactionFileID(name)
		switch {
		case retainedConfigFile(name):
			if p.Mode == "purge" {
				if _, err := privateDataStamp(path); err != nil {
					return err
				}
			}
			continue
		case name == "runtime-v1":
			if err := p.scanRuntimes(ctx, s); err != nil {
				return err
			}
			continue
		case name == "outbox-v1":
			if doctorDirectory(path) != nil {
				return errors.New("outbox_unverified")
			}
			idx, e := s.outboxLoad(false)
			if e != nil {
				return e
			}
			if idx.Total.Pending > 0 || p.Mode == "purge" && idx.Total.HandedOff > 0 {
				p.block("outstanding_deliveries")
			}
			if p.Mode == "standard" && idx.Total.HandedOff > 0 && !slices.Contains(p.Retained, "handed_off_receipts") {
				p.Retained = append(p.Retained, "handed_off_receipts")
			}
			// Only the validated store's shard/index files are purge candidates.
			items, e := doctorRecordNames(ctx, path, 260, func(string) bool { return true })
			if e != nil {
				return e
			}
			for _, item := range items {
				if item != "index.json" {
					shard, jsonFile := strings.CutSuffix(item, ".json")
					if !jsonFile || len(shard) != 2 || strings.Trim(shard, "0123456789abcdef") != "" {
						if p.Mode == "purge" {
							p.block("unknown_data")
						}
						continue
					}
					if _, e := s.loadShard(shard); e != nil {
						return e
					}
				}
				if e := p.purgeCandidate(filepath.Join(path, item)); e != nil {
					return e
				}
			}
			continue
		case name == workspaceStoreDir:
			if err := p.scanWorkspace(ctx, s, id); err != nil {
				return err
			}
			continue
		case name == conversationFile:
			log, err := readConversations(s, id)
			if err != nil {
				return err
			}
			for _, r := range log {
				if (r.State == "working" || r.State == "closing") && !r.Target.gone() || r.State == "unknown" && r.Created > time.Now().Unix()-30 {
					p.block("outstanding_job")
					p.ActiveJobs = append(p.ActiveJobs, r.Operation)
				}
			}
		case name == agentSessionsFile:
			log, err := sessionLog(s, id)
			if err != nil {
				return err
			}
			for _, r := range log {
				if r.State == "running" && !r.Target.gone() || r.State == "unknown" && r.Created > time.Now().Unix()-30 {
					p.block("outstanding_job")
					p.ActiveJobs = append(p.ActiveJobs, r.Operation)
				}
			}
		case strings.HasPrefix(name, integrationPreferencePrefix):
			if disabled, err := integrationOptedOut(s, strings.TrimPrefix(name, integrationPreferencePrefix)); err != nil || !disabled {
				if p.Mode == "purge" {
					p.block("unknown_data")
				}
				continue
			}
		case name == accessFile:
			if _, err := readAccess(s); err != nil {
				return err
			}
		case name == "codex-hook-version.json" || name == "claude-hook-version.json" || name == "antigravity-hook-version.json":
			var cache classicVersionCache
			if err := doctorReadJSON(path, 4096, &cache); err != nil || id == "" || cache.Installation != id || !bodyHashPattern.MatchString(cache.Image) || !agentVersionToken.MatchString(cache.Version) {
				return errors.New("hook_version_cache_unverified")
			}
		case name == "reply-activations-v1.json":
			if _, e := readPairMap[map[string]replyActivation](s, name); e != nil {
				return e
			}
		case name == "pair-history.json":
			if c := doctorReadCatalog(s); c.pairsErr != nil {
				return c.pairsErr
			}
		case name == "message-bodies-v1":
			items, e := doctorRecordNames(ctx, path, 4096, func(string) bool { return true })
			if e != nil {
				return e
			}
			for _, item := range items {
				match := bodyNamePattern.FindStringSubmatch(item)
				if match == nil || match[2] != digest(id) {
					if p.Mode == "purge" {
						p.block("unknown_data")
					}
					continue
				}
				if e = p.purgeCandidate(filepath.Join(path, item)); e != nil {
					return e
				}
			}
			continue
		case quickArchiveName(name):
			f, err := doctorPrivateFile(path)
			if err != nil {
				return errors.New("result_unverified")
			}
			meta, err := quickArchiveMetadata(f)
			f.Close()
			if err != nil || meta.InstallationID != id {
				return errors.New("result_unverified")
			}
		case quickStoreName(name, "quick-result-"):
			var r quickResultReceipt
			if e := doctorReadJSON(path, quickResultTailLimit*3, &r); e != nil || !r.quickResultIdentity.valid() || r.InstallationID != id || name != "quick-result-"+r.JobID+".json" {
				return errors.New("result_unverified")
			}
		case name == endpointOrigins[0].file() || name == endpointOrigins[1].file():
			var cache endpointCache
			if doctorReadJSON(path, endpointCacheLimit, &cache) != nil || cache.Version != 1 {
				if p.Mode == "purge" {
					p.block("unknown_data")
				}
				continue
			}
		case name == "installation.json":
			if id == "" {
				return errors.New("installation_unverified")
			}
		case name == "pairs.json":
			pairs, err := s.pairs()
			if err != nil {
				return err
			}
			for pair, r := range pairs {
				if !opaqueID.MatchString(pair) || r.PairID != pair || r.InstallationID != id || !validRuntimeOrigin(strings.TrimSuffix(r.APIURL, "/")) {
					return errors.New("pair_unverified")
				}
				p.Pairs = append(p.Pairs, pair)
				p.Origins = append(p.Origins, strings.TrimSuffix(r.APIURL, "/"))
				if p.Mode == "purge" {
					p.block("pair_revocation_required")
				}
			}
		case quickStoreName(name, "quick-job-"):
			var r quickJobRecord
			if err := doctorReadJSON(path, quickRecordSize, &r); err != nil || !r.quickResultIdentity.valid() || r.filename() != name || r.InstallationID != id {
				return errors.New("job_unverified")
			}
			// Unqueued notifications still need this installation until their
			// original one-hour deadline. Frozen ones belong to the outbox.
			waitingForPolicy := r.OccurredAt > time.Now().Unix()-3600 && (r.Delivery == "pending" ||
				r.Notification != nil && (r.Delivery == "policy_unavailable" || r.Delivery == "outbox_unconfirmed"))
			if quickRunning(r.State) || r.State == "unknown" || waitingForPolicy {
				p.ActiveJobs = append(p.ActiveJobs, r.JobID)
				p.block("outstanding_job")
			}
		case strings.HasPrefix(name, "reply-source-") && strings.HasSuffix(name, ".json"):
			key := strings.TrimSuffix(strings.TrimPrefix(name, "reply-source-"), ".json")
			if !bodyHashPattern.MatchString(key) {
				return errors.New("source_unverified")
			}
			r, err := readReply(s, key)
			if err != nil {
				return err
			}
			if unresolvedDecision(r.State) || r.State == "pending" && r.Expires > time.Now().Unix() && r.alive(true) {
				p.block("outstanding_decision")
			}
		case name == "reply-append-v2.json":
			db, err := loadAppendStore(s)
			if err != nil {
				return err
			}
			for _, r := range db.Sources {
				if r.Decision != nil && (unresolvedDecision(r.State) || r.State == "queued" || r.State == "waiting") {
					p.block("outstanding_decision")
				}
			}
		case name == "runs-v2.json":
			runs, e := loadRuns(s)
			if e != nil {
				return e
			}
			if len(runs.Intents) > 0 {
				p.block("outstanding_deliveries")
			}
		case name == "approval-policy-v2.json":
			if _, e := readPairMap[map[string]int64](s, name); e != nil {
				return e
			}
		case name == interactionCursorFile:
			var cursor interactionCursor
			if err := s.readJSON(name, &cursor); err != nil || cursor.V != 1 {
				return errors.New("invalid_interaction_cursor")
			}
			for _, id := range cursor.Remaining {
				if !opaqueID.MatchString(id) {
					return errors.New("invalid_interaction_cursor")
				}
			}
		case name == "interaction-policy-v1.json":
			if _, e := readPairMap[map[string]map[string]int64](s, name); e != nil {
				return e
			}
		case isInteraction, stringsHasApproval(name):
			state, expires, err := uninstallDecision(s, name, id, isInteraction)
			if err != nil {
				if p.Mode == "purge" {
					p.block("decision_unverified")
				} else {
					p.block("unverified_responsibility")
				}
				continue
			}
			if unresolvedDecision(state) || state == "pending" && expires > time.Now().Unix() {
				p.block("outstanding_decision")
			}
		case strings.HasPrefix(name, "native-hooks-") || strings.HasPrefix(name, "hooks-"):
			if err := p.scanHook(s, name); err != nil {
				return err
			}
			continue
		default:
			// Preserve unrecognized/private user additions. Purge must never
			// delete by filename pattern alone.
			if p.Mode == "purge" {
				p.block("unknown_data")
			}
			continue
		}
		if err := p.purgeCandidate(path); err != nil {
			return err
		}
	}
	return nil
}
func uninstallDecision(s Store, name, installation string, interaction bool) (string, int64, error) {
	invalid := errors.New("decision_unverified")
	if interaction {
		id, ok := interactionFileID(name)
		if !ok {
			return "", 0, invalid
		}
		r, err := interactionRead(s, id)
		if err != nil || !interactionKind(r.Kind) || !interactionAgent(r.Agent) || r.installationID() != installation || r.CodexRuntime == nil && r.Locator.validate() != nil ||
			!bodyHashPattern.MatchString(r.Digest) || r.CreatedAt <= 0 || r.ExpiresAt <= 0 || !slices.Contains([]string{"pending", "decision_recorded", "dispatching", "delivery_unknown", "response_written", "expired", "released", "unavailable", "superseded", "native_confirmed", "native_cancelled", "native_rejected"}, r.State) {
			return "", 0, invalid
		}
		return r.State, r.ExpiresAt, nil
	}
	id := strings.TrimSuffix(strings.TrimPrefix(name, "approval-"), ".json")
	r, err := approvalRead(s, id)
	if err != nil || !opaqueID.MatchString(id) || !interactionAgent(r.Agent) || r.Locator.InstallationID != installation || r.Locator.validate() != nil ||
		!bodyHashPattern.MatchString(r.Digest) || r.CreatedAt <= 0 || r.ExpiresAt <= 0 ||
		!slices.Contains([]string{"pending", "decision_recorded", "consumed", "released", "expired", "cancelled"}, r.State) {
		return "", 0, invalid
	}
	return r.State, r.ExpiresAt, nil
}
func unresolvedDecision(state string) bool {
	switch state {
	case "decision_recorded", "dispatching", "delivery_unknown", "response_written":
		return true
	}
	return false
}
func (p *uninstallInventory) purgeCandidate(path string) error {
	if p.Mode != "purge" {
		return nil
	}
	stamp, e := privateDataStamp(path)
	if e == nil {
		p.remove[path] = stamp
	}
	return e
}
func privateDataStamp(path string) (string, error) {
	f, e := doctorPrivateFile(path)
	if e != nil {
		return "", e
	}
	defer f.Close()
	i, e := f.Stat()
	if e != nil {
		return "", e
	}
	st := i.Sys().(*syscall.Stat_t)
	if st.Nlink != 1 {
		return "", errors.New("data_linked")
	}
	return fmt.Sprintf("%d:%d:%d:%d", st.Dev, st.Ino, i.Size(), i.ModTime().UnixNano()), nil
}

func (p *uninstallInventory) scanHook(s Store, name string) error {
	native := strings.HasPrefix(name, "native-")
	prefix := "hooks-"
	if native {
		prefix = "native-hooks-"
	}
	agent := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".json")

	var path, executable string
	retain := func(code string) error {
		if !p.AllowPartial {
			p.block(code)
			return nil
		}
		p.retainedHooks = true
		target := path
		if target == "" {
			target = s.Dir
		}
		p.Retained = append(p.Retained, agent+" "+target+": "+code)
		return nil
	}
	if !registeredAgent(agent) {
		agent = "hooks"
		return retain("pending_hook_transaction")
	}
	var input uninstallHookInput
	var classic HookRecord
	var record nativeHookRecord
	if native {
		r := &record
		if s.readJSON(name, r) != nil || !sameInstallScope(s.Dir, r.Store) {
			return retain("hook_ownership_unverified")
		}
		s = Store{r.Store}
		if nativeValidateRecord(s, *r, agent) != nil || !sameInstalledPath(r.Executable, p.Binary) || r.Pending != "" {
			return retain("hook_ownership_unverified")
		}
		path = r.Path
		input.record = hookInputDigest(r)
		executable = r.Executable
		for asset, owned := range r.Files {
			raw, exists, _, err := nativeRead(asset)
			if err != nil || exists && nativeMigrationNode(asset) != nil {
				return retain("hook_asset_unverified")
			}
			if exists && nativeDigest(raw) != owned.SHA {
				return retain("hook_edited")
			}
			p.versions = append(p.versions, fmt.Sprintf("%s:%t", asset, exists))
		}
	} else {
		r := &classic
		if s.readJSON(name, r) != nil || r.Agent != agent || !safeUninstallPath(r.Path) {
			return retain("hook_ownership_unverified")
		}
		switch agent {
		case "codex":
			_, _, argv, e := rootNotify([]byte(r.Managed))
			if e != nil || len(argv) == 0 || !sameInstalledPath(argv[0], p.Binary) {
				return retain("hook_ownership_unverified")
			}
			executable = argv[0]
		case "claude", "antigravity":
			executable = recordedNotifierExecutable(r.Managed, agent)
			if !sameInstalledPath(executable, p.Binary) {
				return retain("hook_ownership_unverified")
			}
		default:
			return retain("hook_ownership_unverified")
		}
		path = r.Path
		input.record = hookInputDigest(r)
	}
	var raw []byte
	if !native || agent == "opencode" {
		content, snap, err := readHookFile(path)
		if err != nil {
			return retain("hook_config_unreadable")
		}
		input.primary = uninstallConfigStamp(&snap)
		raw = content
		if native {
			if _, err := editNativePlugin(raw, record.Reference, "uninstall", true, true); err != nil {
				return retain("hook_edited")
			}
		}
	}
	if !native {
		if agent == "codex" {
			_, _, other, e := editCodexLayout(raw, "uninstall", path, executable, classic)
			if e != nil {
				return retain("hook_edited")
			}
			if other != nil {
				input.secondary = uninstallConfigStamp(other)
			}
		} else if agent == "antigravity" {
			if _, _, e := editAntigravity(raw, "uninstall", path, executable, classic); e != nil {
				return retain("hook_edited")
			}
		} else if _, _, e := editClaude(raw, "uninstall", path, executable, classic); e != nil {
			return retain("hook_edited")
		}
	}
	p.versions = append(p.versions, path+":"+input.record+":"+input.primary+":"+input.secondary)
	p.Hooks = append(p.Hooks, agent+" "+path)
	p.hooks = append(p.hooks, uninstallHook{s.Dir, agent, path, executable, native, input})
	return nil
}

func (p *uninstallInventory) scanRuntimes(ctx context.Context, s Store) error {
	dir := filepath.Join(s.Dir, "runtime-v1")
	names, err := doctorRecordNames(ctx, dir, 512, func(string) bool { return true })
	if err != nil {
		return err
	}
	ownedServiceFiles := map[string]bool{}
	for _, name := range names {
		key, ok := strings.CutSuffix(name, ".json")
		if !ok || !bodyHashPattern.MatchString(key) {
			continue
		}
		r, e := readRuntimeRecord(s, key)
		if e != nil {
			return e
		}
		for _, token := range []string{r.ServiceToken, r.RetiredService} {
			if token != "" {
				ownedServiceFiles[filepath.Base(runtimePlist(s, key, token))] = true
			}
		}
	}
	for _, name := range names {
		if name == ".control" || ownedServiceFiles[name] {
			continue
		}
		for _, ext := range []string{".lifetime", string(runtimeSendJournal), string(runtimeQueryJournal), string(runtimeReadJournal), string(runtimeDirectoryJournal), string(runtimeSessionReads), string(runtimeSessionWrites), string(runtimeOutputReads), string(doctorJournalKind), string(deliveryJournalKind), string(integrationJournalKind), string(lifecycleJournalKind)} {
			key, ok := strings.CutSuffix(name, ext)
			if !ok || !bodyHashPattern.MatchString(key) {
				continue
			}
			if _, e := readRuntimeRecord(s, key); e != nil {
				return e
			}
			if ext == string(lifecycleJournalKind) {
				ops, err := loadManagementOperations[lifecycleWork](s, key, lifecycleJournalKind, time.Now().Unix())
				if err != nil {
					return err
				}
				for _, a := range ops.Entries {
					w := a.Receipt
					if w == nil {
						p.block("outstanding_decision")
						continue
					}
					if (w.Result.State == "accepted" || w.Result.State == "executing") && w.Frame.ID != p.Operation && w.Frame.Expires > time.Now().Unix() {
						p.block("outstanding_decision")
					}
				}
			} else if ext == string(doctorJournalKind) || ext == string(deliveryJournalKind) || ext == string(integrationJournalKind) {
				j, err := loadManagementOperations[json.RawMessage](s, key, runtimeJournalKind(ext), time.Now().Unix())
				if err != nil {
					return err
				}
				for _, entry := range j.Entries {
					if entry.Receipt == nil && entry.Created+600 > time.Now().Unix() {
						p.block("outstanding_decision")
					}
				}
			} else if ext != ".lifetime" {
				j, e := loadRuntimeBusinessJournal(s, key, runtimeJournalKind(ext), time.Now().Unix())
				if e != nil {
					return e
				}
				for _, a := range j.Attempts {
					if ext == string(runtimeSendJournal) && a.Receipt == nil && a.Recorded+600 > time.Now().Unix() {
						p.block("outstanding_decision")
					}
				}
			} else if i, e := os.Lstat(filepath.Join(dir, name)); e != nil || i.Size() != 0 {
				return errors.New("runtime_lock_unverified")
			}
			if e := p.purgeCandidate(filepath.Join(dir, name)); e != nil {
				return e
			}
			ownedServiceFiles[name] = true
		}
		if ownedServiceFiles[name] {
			continue
		}
		key, ok := strings.CutSuffix(name, ".json")
		if !ok || !bodyHashPattern.MatchString(key) {
			if p.Mode == "purge" && name != ".control" {
				p.block("runtime_data_retained")
			}
			continue
		}
		r, err := readRuntimeRecord(s, key)
		if err != nil {
			return err
		}
		if r.Executable != "" && !sameInstalledPath(r.Executable, p.Binary) {
			p.block("shared_runtime")
			continue
		}
		p.runtimes = append(p.runtimes, uninstallRuntime{s, key, r})
		p.Runtimes = append(p.Runtimes, r.ID)
		f, e := doctorPrivateFile(runtimeLockPath(s, key))
		if e == nil {
			e = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
			f.Close()
			if errors.Is(e, syscall.EWOULDBLOCK) {
				p.Running = append(p.Running, r.ID)
			} else if e != nil {
				return e
			}
		} else if !errors.Is(e, os.ErrNotExist) {
			return e
		}
		p.Origins = append(p.Origins, r.APIURL)
		p.versions = append(p.versions, fmt.Sprintf("%s:%d:%s", r.ID, r.Generation, r.Epoch))
		if r.ServiceToken != "" || r.RetiredService != "" || r.SupervisionRevision != "" || r.DisabledSystem != nil {
			p.Services = append(p.Services, r.ID)
		}
		tokens := []string{r.ServiceToken, r.RetiredService}
		if r.DisabledSystem != nil {
			tokens = append(tokens, r.DisabledSystem.Token)
		}
		for _, token := range tokens {
			if token == "" {
				continue
			}
			files, e := verifiedRuntimeServiceFiles(s, key, r, token)
			if e != nil {
				p.block("runtime_unverified")
				continue
			}
			if files.marker != "" {
				p.versions = append(p.versions, files.marker+"="+files.markerStamp)
			}
			if files.definition != "" {
				if d := serviceDefinition(r, token); d != nil && d.System {
					if platformOS == "linux" {
						p.RequiresSystemRemoval = true
					} else {
						p.block("runtime_service_administrator_required")
					}
				}
				p.versions = append(p.versions, files.definition+"="+files.definitionStamp)
			}
		}
		if p.Mode == "purge" {
			for _, g := range r.Grants {
				if g.KeyDigest != "" {
					p.block("pair_revocation_required")
				}
			}
		}
		if r.PendingRotation != nil {
			p.block("pending_rotation")
		}
		if err := p.purgeCandidate(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}
