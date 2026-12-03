package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

type quickNotificationAuthority struct {
	Origin               string `json:"origin"`
	CapabilityGeneration int64  `json:"capability_generation"`
	PolicyGeneration     int64  `json:"policy_generation"`
}

func (a quickNotificationAuthority) valid() bool {
	const max = 1<<53 - 1
	return a.Origin != "" && len(a.Origin) <= 512 && !strings.ContainsAny(a.Origin, "\r\n") && a.CapabilityGeneration > 0 && a.CapabilityGeneration <= max && a.PolicyGeneration > 0 && a.PolicyGeneration <= max
}

// The authenticated SSH submitter may bind its verified generations. Older
// submitters have no such fields: snapshot the sender's receipt before exec.
// Failure to establish a notification grant never changes command execution.
func submissionNotification(ctx context.Context, s Store, api API, q quickStart) *quickNotificationAuthority {
	if a := q.NotificationAuthority; a != nil {
		binding := *a
		binding.Origin = strings.TrimSuffix(binding.Origin, "/")
		return &binding
	}
	if q.SubmitProtocol == 2 {
		return nil
	}
	if _, err := getQuickJob(s, q.quickResultIdentity); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	pairs, err := s.pairs()
	p, ok := pairs[q.PairID]
	if err != nil || !ok || p.Status != "active" || p.InstallationID != q.InstallationID {
		return nil
	}
	policy, stage := quickCompletionPolicy(ctx, s, api, p)
	if stage != "" {
		return nil
	}
	return &quickNotificationAuthority{strings.TrimSuffix(p.APIURL, "/"), policy.CapabilityGeneration, policy.PolicyGeneration}
}

func quickCompletionPolicy(ctx context.Context, s Store, api API, pair Pair) (quickCommandPolicy, string) {
	var policy quickCommandPolicy
	response, err := api.pairQuery(ctx, s, pair, "GET", "/v2/pairs/"+pair.PairID+"/capabilities", nil)
	if err != nil {
		var remote *APIError
		if errors.As(err, &remote) && (remote.Status == 410 && (remote.Code == "pair_revoked" || remote.Code == "pair_expired") || remote.Status == 409 && remote.Code == "pair_not_active" || remote.Status == 401 && remote.Code == "unauthorized") {
			return policy, "pair_unavailable"
		}
		return policy, "policy_unavailable"
	}
	b, err := json.Marshal(response)
	now := time.Now().Unix()
	if err != nil || json.Unmarshal(b, &policy) != nil || policy.V != 2 || policy.PairID != pair.PairID ||
		policy.InstallationID != pair.InstallationID || policy.ExpiresAt <= now || policy.ExpiresAt > now+61 {
		return policy, "policy_unavailable"
	}
	for _, key := range []string{"enabled", "inbox", "notifications_enabled", "quick_command_v3", "quick_command_completed"} {
		if enabled, ok := response[key].(bool); ok && !enabled {
			return policy, "disabled"
		} else if !ok {
			return policy, "policy_unavailable"
		}
	}
	if !(quickNotificationAuthority{pair.APIURL, policy.CapabilityGeneration, policy.PolicyGeneration}).valid() {
		return policy, "policy_unavailable"
	}
	return policy, ""
}

func (r quickJobRecord) completion() QuickCommandCompletion {
	return QuickCommandCompletion{1, r.InstallationID, r.JobID, r.CommandID, r.CommandName, r.State, r.ExitCode, r.Signal, r.OccurredAt}
}

func (r quickJobRecord) recoverable(send bool, now int64) bool {
	if r.DeliveryCheck > now || !r.completion().valid() {
		return false
	}
	// Pre-upgrade jobs can only resume an existing frozen envelope.
	if r.Notification == nil {
		return send && (r.Delivery == "pending" || r.Delivery == "outbox_unconfirmed" || r.Delivery == "outbox_saved")
	}
	if !r.Notification.valid() {
		return false
	}
	switch r.Delivery {
	case "pending", "policy_unavailable", "outbox_unconfirmed":
		return true
	case "outbox_saved":
		return send
	}
	return false
}

// Claim only the notification responsibility. The worker has already released
// the shell and persisted the result. A crashed claimant's lease expires.
func recoverQuickCompletion(ctx context.Context, s Store, api API, candidate quickJobRecord, send bool) error {
	if !candidate.recoverable(send, time.Now().Unix()) {
		return nil
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	r, err := getQuickJob(s, candidate.quickResultIdentity)
	now := time.Now().Unix()
	if err != nil || !r.recoverable(send, now) {
		unlock()
		return err
	}
	r.DeliveryCheck = now + 40
	err = r.save(s)
	unlock()
	if err != nil {
		return err
	}

	check, cancel := context.WithTimeout(ctx, 35*time.Second)
	stage := attemptQuickCompletion(check, s, api, r, send)
	cancel()
	settle, end := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer end()
	unlock, err = s.lock(settle)
	if err != nil {
		return err
	}
	defer unlock()
	current, err := getQuickJob(s, r.quickResultIdentity)
	if err != nil || current.DeliveryCheck != r.DeliveryCheck {
		return err
	}
	current.Delivery, current.DeliveryCheck = stage, time.Now().Unix()
	return current.save(s)
}

func attemptQuickCompletion(ctx context.Context, s Store, api API, r quickJobRecord, send bool) string {
	// A crash between the outbox transaction and updating the job may leave
	// a frozen envelope even when the job still says pending.
	d, err := s.existingQuickCompletion(ctx, r)
	if err != nil {
		if r.Delivery == "outbox_saved" {
			return r.Delivery
		}
		return "outbox_unconfirmed"
	}
	if d.EventID == "" {
		// A job which already observed its frozen record cannot reseal it
		// following local data loss.
		if r.Delivery == "outbox_saved" {
			return "permanent_failed"
		}
		if r.Notification == nil {
			return "policy_unavailable"
		}
		if r.OccurredAt <= time.Now().Unix()-3600 {
			return "permanent_failed"
		}
		pairs, err := s.pairs()
		if err != nil {
			return "policy_unavailable"
		}
		p, ok := pairs[r.PairID]
		if !ok || p.Status != "active" || p.PairID != r.PairID || p.InstallationID != r.InstallationID ||
			strings.TrimSuffix(p.APIURL, "/") != r.Notification.Origin {
			return "pair_unavailable"
		}
		policy, stage := quickCompletionPolicy(ctx, s, api, p)
		if stage != "" {
			return stage
		}
		if policy.CapabilityGeneration != r.Notification.CapabilityGeneration || policy.PolicyGeneration != r.Notification.PolicyGeneration {
			return "disabled"
		}
		d, err = s.queueQuickJobCompletion(ctx, p, r.EventID, policy, r.completion())
		if err != nil {
			return "outbox_unconfirmed"
		}
	}
	if d.State == "handed_off" {
		return "api_handoff"
	}
	if terminalDelivery(d.State) {
		return d.State
	}
	if send && d.Next <= time.Now().Unix() && d.Lease <= time.Now().Unix() {
		result, _ := deliverOne(ctx, s, api, d)
		if result["outbox_handoff"] == true {
			return "api_handoff"
		}
		if state, ok := result["state"].(string); ok && terminalDelivery(state) {
			return state
		}
	}
	return "outbox_saved"
}

func (s Store) existingQuickCompletion(ctx context.Context, r quickJobRecord) (delivery, error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return delivery{}, err
	}
	defer unlock()
	if err := s.migrateOutbox(); err != nil {
		return delivery{}, err
	}
	key := deliveryKey(r.PairID, r.EventID)
	sh, err := s.loadShard(key)
	d := sh.Records[key]
	if err == nil && d.EventID != "" {
		raw, _ := json.Marshal(r.completion())
		if d.Kind != quickCommandCompleted || d.CompletionHash != digest(string(raw)) {
			return delivery{}, errors.New("event_identity_conflict")
		}
	}
	return d, err
}

// Job admission bounds this inventory to 4096 records / 1 MiB. Rotation by
// last check prevents a repeatedly unavailable Pair from starving later jobs.
func recoverQuickJobs(ctx context.Context, s Store, api API, pair string, scope *runtimeRecord) error {
	files, err := os.ReadDir(s.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var pairs map[string]Pair
	if scope != nil {
		pairs, err = s.pairs()
		if err != nil {
			return err
		}
	}
	var jobs []quickJobRecord
	now := time.Now().Unix()
	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !quickStoreName(f.Name(), "quick-job-") {
			continue
		}
		var r quickJobRecord
		raw, err := secureRead(filepath.Join(s.Dir, f.Name()), quickRecordSize)
		if err != nil || json.Unmarshal(raw, &r) != nil || r.filename() != f.Name() || r.Owner != os.Getuid() ||
			!r.quickResultIdentity.valid() || !r.recoverable(scope != nil, now) || pair != "" && r.PairID != pair {
			continue
		}
		if scope != nil {
			origin := strings.TrimSuffix(pairs[r.PairID].APIURL, "/")
			if r.Notification != nil {
				origin = r.Notification.Origin
			}
			if r.InstallationID != scope.Installation || origin != scope.APIURL {
				continue
			}
		}
		jobs = append(jobs, r)
	}
	sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].DeliveryCheck < jobs[j].DeliveryCheck })
	for _, r := range jobs[:min(len(jobs), 8)] {
		if err := recoverQuickCompletion(ctx, s, api, r, scope != nil); err != nil {
			return err
		}
	}
	return nil
}

func runRuntimeQuickCompletions(ctx context.Context, s Store, scope runtimeRecord) {
	api, closeIdle := newOwnedAPI()
	defer closeIdle()
	for ctx.Err() == nil {
		check, cancel := context.WithTimeout(ctx, 10*time.Second)
		_ = recoverQuickJobs(check, s, api, "", &scope)
		cancel()
		if !sleepRuntime(ctx, 30*time.Second) {
			return
		}
	}
}

func (s Store) queueQuickJobCompletion(ctx context.Context, pair Pair, eventID string, policy quickCommandPolicy, completion QuickCommandCompletion) (delivery, error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return delivery{}, err
	}
	defer unlock()
	pairs, err := s.pairs()
	if err != nil || pairs[pair.PairID] != pair {
		return delivery{}, errors.New("quick_command_notification_unavailable")
	}
	if err := s.migrateOutbox(); err != nil {
		return delivery{}, err
	}
	key := deliveryKey(pair.PairID, eventID)
	sh, err := s.loadShard(key)
	if err != nil {
		return delivery{}, err
	}
	// The local fingerprint distinguishes attempted reuse of an event ID. No
	// command text, output, navigation locator, or agent grant enters the outbox.
	b, err := json.Marshal(completion)
	if err != nil {
		return delivery{}, err
	}
	fingerprint := digest(string(b))
	if d, ok := sh.Records[key]; ok {
		if d.Kind != quickCommandCompleted || d.CompletionHash != fingerprint {
			return delivery{}, errors.New("event_identity_conflict")
		}
		return d, nil
	}
	now := time.Now().Unix()
	envelope, err := sealQuickCommand(pair, pair.PairID, eventID, policy, completion, now, nil)
	if err != nil {
		return delivery{}, err
	}
	old := cloneShard(sh)
	pruneShard(&sh, now)
	d := delivery{PairID: pair.PairID, EventID: eventID, Kind: quickCommandCompleted,
		CompletionHash: fingerprint, Created: completion.OccurredAt, Expires: envelope.ExpiresAt, State: "pending", Envelope: &envelope}
	return s.insertDeliveryLocked(ctx, key, old, sh, d)
}
