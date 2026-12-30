package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

var version = "dev"
var commit = "unknown"

func printJSON(w io.Writer, v any) { _ = json.NewEncoder(w).Encode(v) }
func flags(name string, args []string, defs func(*flag.FlagSet)) (*flag.FlagSet, error) {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(io.Discard)
	defs(f)
	return f, f.Parse(args)
}
func installationStatus(id string) map[string]any {
	r := map[string]any{"v": 1, "installation_id": id, "version": version, "commit": commit, "interaction_protocols": []int{1}, "message_body_protocols": []int{1}, "reply_protocols": []int{1, 2}, "reply_modes": []string{appendMode}, "read_only_target_protocols": []int{1}, "uninstall_retirement_protocols": []int{1}, "uninstall_partial_protocols": []int{1}, "uninstall_cancel_protocols": []int{1}, "uninstall_protocols": []int{1}, "runtime_lifecycle_protocols": []int{1}, "runtime_supervision_protocols": []int{1}, "runtime_business_protocols": []int{1}, "runtime_capabilities": runtimeBusinessCapabilities}
	r["host_os"] = hostOS()
	r["runtime_persistent_service_protocols"] = []int{1}
	r["support_policy"] = agentSupportPolicy
	r["remote_access_protocols"] = []int{1}
	r["agent_session_protocols"] = []int{1, 2}
	r["agent_workspace_protocols"] = []int{1}
	r["approval_receipt_protocols"] = []int{1}
	addInstallGeneration(r)
	return r
}

func status(ctx context.Context, s Store, a API, pairID string, installationOnly bool) (result map[string]any, err error) {
	if pairID != "" && !opaqueID.MatchString(pairID) {
		return nil, pairingFailure("pair_status", "pair_status_failed", errors.New("invalid pair identity"))
	}
	id, err := s.installation()
	if err != nil {
		return nil, pairingFailure("installation", "local_config_failed", err)
	}
	result = installationStatus(id)
	if installationOnly {
		return result, nil
	}
	if pairID != "" {
		// Freeze the core result before auxiliary work consumes the remaining
		// command budget. Cancellation remains authoritative; auxiliary deadline
		// exhaustion only degrades its own diagnostic fields.
		defer func() {
			addStatusDiagnostics(ctx, s, pairID, result)
			if errors.Is(ctx.Err(), context.Canceled) {
				err = pairingFailure("pair_status", "cancelled", ctx.Err())
			}
		}()
	} else {
		addStatusDiagnostics(ctx, s, pairID, result)
	}
	pairs, err := s.pairs()
	if err != nil {
		return result, pairingFailure("pair_status", "local_config_failed", err)
	}
	if pairID != "" {
		p, ok := pairs[pairID]
		result["pair_id"] = pairID
		result["local_saved"] = ok
		if ok {
			result["local_status"] = p.Status
			p.pendingDetails(result)
			if p.Status == "review_required" {
				result["action"] = "reconcile_credentials"
			}
		}
		if !ok {
			result["status"] = "unpaired"
			return result, pairingFailure("pair_status", "pair_status_failed", errors.New("local pair missing"))
		}
		if p.InstallationID != id || p.PairID != pairID || p.SetupPacket.validate() != nil {
			return result, pairingFailure("pair_status", "installation_changed", errors.New("local pair identity changed"))
		}
		remote, err := a.pairQuery(ctx, s, p, "GET", "/v1/pairs/"+pairID, nil)
		if remote != nil {
			for k, v := range remote {
				result[k] = v
			}
		}
		if reason := confirmedPairRetirement(p, remote, err); reason != "" {
			result["status"] = reason
			s.refreshRetiredStatus(p, result)
		} else if err != nil {
			result["status"] = "api_unavailable"
		}
		if err != nil {
			return result, pairingFailure("pair_status", "pair_status_failed", err)
		}
		remoteInstallation, validInstallation := remote["installation_id"].(string)
		if !validInstallation || !opaqueID.MatchString(remoteInstallation) {
			return result, pairingFailure("pair_status", "pair_status_failed", errors.New("remote installation identity missing"))
		}
		if remoteInstallation != id {
			return result, pairingFailure("pair_status", "installation_changed", errors.New("remote installation identity changed"))
		}
		if remote["pair_id"] != pairID || remote["status"] != "active" {
			return result, pairingFailure("pair_status", "pair_status_failed", errors.New("pair status unconfirmed"))
		}
		if p.pending() {
			if err := s.transitionPair(ctx, p, "active"); err != nil {
				return result, pairingFailure("local_save", "local_save_failed", err)
			}
			result["local_status"] = "active"
			delete(result, "action")
			delete(result, "pending_since")
			delete(result, "quarantined_at")
		}
		return result, nil
	}
	list, err := allPairStatus(ctx, s, a, id, pairs)
	result["pairs"] = list
	if len(list) == 0 {
		result["status"] = "unpaired"
	}
	return result, err
}

// pairQuery may have finished retirement during this very status call.
// Do not suggest abandoning the attempt once its credentials are gone.
func (s Store) refreshRetiredStatus(p Pair, row map[string]any) {
	pairs, err := s.pairs()
	if _, present := pairs[p.PairID]; err == nil && !present {
		row["local_saved"] = false
		for _, key := range []string{"local_status", "action", "pending_since", "quarantined_at"} {
			delete(row, key)
		}
	}
}

func allPairStatus(ctx context.Context, s Store, a API, installation string, pairs map[string]Pair) ([]map[string]any, error) {
	list := make([]map[string]any, 0, len(pairs))
	verified := make(map[string]bool)
	type pendingRejection struct {
		origin string
		item   map[string]any
		err    error
	}
	var pending []pendingRejection
	var firstErr error
	for id, p := range pairs {
		origin := strings.TrimSuffix(p.APIURL, "/")
		current := p.InstallationID == installation && p.PairID == id && p.SetupPacket.validate() == nil
		if current && p.pending() && p.QuarantinedAt > 0 {
			row := map[string]any{"pair_id": id, "local_saved": true, "local_status": p.Status, "status": "credentials_review_required"}
			p.pendingDetails(row)
			list = append(list, row)
			continue
		}
		v, e := a.pairQuery(ctx, s, p, "GET", "/v1/pairs/"+id, nil)
		retirement := confirmedPairRetirement(p, v, e)
		if e == nil && v == nil {
			e = errors.New("invalid API response")
		}
		if e != nil {
			v = map[string]any{"pair_id": id, "status": "api_unavailable"}
			if retirement != "" {
				v["status"] = retirement
			}
			ae, ok := e.(*APIError)
			unauthorized := ok && ae.Status == 401 && ae.Code == "unauthorized"
			if unauthorized {
				v["http_status"] = ae.Status
			}
			if unauthorized && current && p.pending() {
				v["action"] = "reconcile_or_abandon_pending"
				pending = append(pending, pendingRejection{origin, v, e})
			} else if firstErr == nil {
				firstErr = e
			}
		} else if current && activePairResponse(p, v) {
			if p.pending() {
				if err := s.transitionPair(ctx, p, "active"); err == nil {
					p.Status = "active"
				} else if firstErr == nil {
					firstErr = err
				}
			}
			if p.Status == "active" {
				verified[origin] = true
			}
		}
		v["local_saved"] = true
		v["local_status"] = p.Status
		p.pendingDetails(v)
		if retirement != "" {
			s.refreshRetiredStatus(p, v)
		}
		list = append(list, v)
	}
	// A rejected pending claim says nothing about a different, verified Pair.
	// Decide after all reads so map order cannot change the outcome.
	for _, rejection := range pending {
		if verified[rejection.origin] {
			rejection.item["status"] = "credentials_review_required"
		} else if firstErr == nil {
			firstErr = rejection.err
		}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return list, ctx.Err()
	}
	return list, firstErr
}

func addStatusDiagnostics(ctx context.Context, s Store, pairID string, result map[string]any) {
	diagnostics := agentDiagnostics(ctx, s)
	// Legacy clients bound full status to four health rows. Keep that
	// shape on hosts without optional providers, but never hide an orphaned integration.
	// Dedicated --agents-json discovery always includes all providers.
	health := diagnostics["health"].(map[string]agentHealth)
	for _, spec := range agentAdapters {
		agent := spec.name
		if h := health[agent]; spec.optional && h.State == "not_installed" && h.ConfigurationState == "not_configured" {
			delete(health, agent)
			delete(diagnostics["hooks"].(map[string]bool), agent)
			delete(diagnostics["capabilities"].(map[string]any), agent)
		}
	}
	for key, value := range diagnostics {
		result[key] = value
	}
	summary, err := outboxSummary(ctx, s, pairID)
	if err != nil {
		result["outbox"] = map[string]any{"error": safeCode(err.Error())}
	} else {
		result["outbox"] = summary
	}
}

// Network commands allow two full API requests plus local persistence. Local-only
// discovery and hook installation allow a full Agent probe plus local cleanup.
func commandTimeout(args []string) time.Duration {
	if len(args) == 0 {
		return 10 * time.Second
	}
	switch args[0] {
	case "endpoints":
		return 15 * time.Second
	case "daemon":
		if len(args) > 1 && (args[1] == "install-update" || args[1] == "install-system-update") {
			return 45 * time.Second
		}
		if len(args) > 1 && args[1] == "adopt-install" {
			return 30 * time.Second
		}
	case "job", "agent-session", "agent-workspace":
		return 20 * time.Second
	case "activity":
		if len(args) == 2 && args[1] == "dispatch" {
			return activityDispatchBudget
		}
		return 5 * time.Second
	case "observe":
		return 2 * time.Second
	case "approval":
		return 125 * time.Second
	case "reply":
		if len(args) > 1 && (args[1] == "reopen" || args[1] == "rebind") {
			return 61 * time.Second
		}
		if len(args) > 1 && args[1] == "wait" {
			return 301 * time.Second
		}
		return 10 * time.Second
	case "interaction":
		return 335 * time.Second
	case "upgrade":
		return 2*time.Minute + reconcileTimeout + 12*time.Second
	case "setup", "notify", "test":
		return networkCommandTimeout
	case "hooks":
		if len(args) > 1 && args[1] == "reconcile" {
			return reconcileTimeout
		}
		if len(args) > 1 && args[1] == "install" {
			return agentProbeTimeout + 5*time.Second
		}
	case "status":
		var installation, agents bool
		f, err := flags("status", args[1:], func(f *flag.FlagSet) {
			f.BoolVar(&installation, "installation-json", false, "")
			f.Bool("read-only", false, "")
			f.BoolVar(&agents, "agents-json", false, "")
			f.Bool("json", false, "")
			f.String("pair", "", "")
		})
		if err == nil && f.NArg() == 0 && (installation || agents) {
			if agents {
				return agentProbeTimeout + 5*time.Second
			}
			return 10 * time.Second
		}
		return networkCommandTimeout
	case "outbox":
		if len(args) > 1 && (args[1] == "flush" || args[1] == "refresh" || args[1] == "operation") {
			return networkCommandTimeout
		}
	case "pairs":
		if len(args) > 1 && args[1] == "reconcile" {
			return networkCommandTimeout
		}
	}
	return 10 * time.Second
}

func run(args []string, in io.Reader, out, diagnostic io.Writer) int {
	// FreeBSD lockf(1) holds an exclusive flock on the inherited directory
	// descriptor. Convert it before the regular shared admission below.
	if platformOS == "freebsd" && len(args) == 5 && args[0] == "daemon" && args[1] == "adopt-locked-install" {
		syscall.CloseOnExec(7)
		if err := syscall.Flock(7, syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
			return 1
		}
		args[1] = "adopt-install"
	}
	if len(args) == 2 && args[0] == "daemon" && args[1] == "upgrade-candidate" {
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
		defer cancel()
		if runUpgradeCandidate(ctx, in) != nil {
			return 1
		}
		return 0
	}
	if len(args) == 5 && args[0] == "daemon" && args[1] == "maintenance-worker" {
		// The initial claim is still limited to the original signed deadline.
		// A claimed upgrade can download, verify and recover a release.
		ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
		defer cancel()
		s := Store{Dir: args[2]}
		if !safeUninstallPath(s.Dir) {
			return 1
		}
		if err := runMaintenanceWorker(ctx, s, args[3], args[4], API{Client: runtimeHTTPClient(s)}); err != nil {
			return 1
		}
		return 0
	}
	if len(args) == 4 && args[0] == "daemon" && (args[1] == "supervised" || args[1] == "supervised-loop") {
		return runRuntimeService(args[1], args[2], args[3])
	}
	if code, handled := handleHelp(args, out, diagnostic); handled {
		return code
	}
	if args[0] == "version" || args[0] == "--version" {
		fmt.Fprintf(out, "mobterm-cli %s %s %s/%s\n", version, commit, platformOS, platformArch)
		return 0
	}
	args, display, candidate := resultOptions(args)
	if display.helpPath != nil && renderHelp(out, detectTerminal(out, display), display.helpPath) {
		return 0
	}

	if args[0] == "doctor" && !uninstallAdmissionRequired(args) {
		return runDoctor(args[1:], display, in, out, diagnostic)
	}
	var stdout terminalCaps
	if candidate {
		stdout = detectTerminal(out, display)
	}
	human := candidate && stdout.TTY
	s, err := defaultStore()
	if err != nil {
		fmt.Fprintln(diagnostic, "mobterm-cli: configuration unavailable")
		if !human && pairingCommand(args) {
			printJSON(out, map[string]any{"v": 1, "ok": false, "error": "operation_failed", "failure": pairingFailureMetadata(pairingFailure("configuration", "local_config_failed", err))})
		}
		return 1
	}
	if args[0] == "uninstall" {
		return runUninstall(s, args[1:], in, out, diagnostic)
	}
	// Wait for user input before taking an installation lock or starting
	// a command deadline. No pipe, CI run or JSON command can opt in by EOF.
	var upgradePlan upgradeRequest
	if args[0] == "upgrade" {
		upgradePlan, err = parseUpgrade(args[1:])
		if err == nil && human && upgradePlan.agents == nil && (upgradePlan.version == "" || releaseVersion.MatchString(upgradePlan.version)) {
			upgradePlan.agents = requestIntegrations(in, humanResult{out, stdout})
		}
	}
	if len(args) == 2 && args[0] == "hooks" && args[1] == "choose" {
		if !human {
			printJSON(out, map[string]any{"skipped": true, "agents": []string{}})
			return 0
		}
		selected := requestIntegrations(in, humanResult{out, stdout})
		if len(selected) == 0 {
			humanResult{out, stdout}.line("hint", skippedIntegrationHint)
			return 0
		}
		args = []string{"hooks", "reconcile", "--agents", strings.Join(selected, ",")}
	}
	admissionCtx, stopAdmission := context.WithTimeout(context.Background(), 2*time.Second)
	releaseAdmission, admissionErr := beginInstallCommand(admissionCtx, s, args)
	stopAdmission()
	if admissionErr != nil {
		fmt.Fprintln(diagnostic, "mobterm-cli: installation maintenance or configuration unavailable")
		code := "installation_unavailable"
		switch admissionErr.Error() {
		case "runtime_update_in_progress", "uninstall_in_progress", "installation_busy":
			code = admissionErr.Error()
		}
		printJSON(out, map[string]any{"v": 1, "ok": false, "error": code})
		return 1
	}
	defer releaseAdmission()
	if args[0] == "doctor" {
		return runDoctor(args[1:], display, in, out, diagnostic)
	}
	if len(args) == 2 && args[0] == "job" && args[1] == "worker" {
		if err := quickWorker(s, s.api()); err != nil {
			return 1
		}
		return 0
	}
	base, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if len(args) == 4 && args[0] == "daemon" && args[1] == "serve" {
		if runtimeServe(base, s, args[2], args[3]) != nil {
			return 1
		}
		return 0
	}
	ctx, cancel := context.WithTimeout(base, commandTimeout(args))
	defer cancel()
	ctx = withNetworkDiagnostics(ctx, diagnostic, os.Getenv("MOBTERM_NETWORK_DIAGNOSTICS") == "1")
	if args[0] == "notify" || args[0] == "test" || args[0] == "outbox" && len(args) > 1 && args[1] == "flush" {
		ctx = withDeliveryRetries(ctx)
	}
	a := s.api()
	exitCode := 0
	var value any
	var progress *upgradeProgress
	switch args[0] {
	case "endpoints":
		value, err = endpointsCommand(ctx, s, args[1:])
	case "daemon":
		value, err = runtimeCommand(ctx, s, args[1:], in)
		if err != nil {
			if len(args) > 1 && args[1] == "adopt-install" {
				systemInstallDiagnostic(diagnostic, err)
			}
			err = errors.New(safeCode(err.Error()))
		}
	case "capabilities":
		if len(args) != 2 || args[1] != "--json" {
			err = errors.New("invalid_request")
		} else {
			value, err = readCapabilities(s)
		}
	case "agent-workspace":
		if len(args) != 3 || args[2] != "--stdin-frame" {
			err = errors.New("invalid_request")
		} else {
			value, err = agentWorkspaceCommand(ctx, s, args[1], in)
		}
	case "agent-session":
		if len(args) != 3 || args[2] != "--stdin-frame" {
			err = errors.New("invalid_request")
		} else {
			value, err = agentSessionCommand(ctx, s, args[1], in)
		}
	case "job":
		if len(args) != 3 || args[2] != "--stdin-frame" {
			err = errors.New("invalid_request")
			break
		}
		switch args[1] {
		case "submit":
			value, err = submitQuickJob(ctx, s, in, out)
		case "status", "cancel":
			var id quickResultIdentity
			var raw json.RawMessage
			if readStrictFrame(ctx, in, &raw, maxFrame) != nil || decodeQuickResultObject(raw, &id) != nil || !id.valid() {
				err = errors.New("invalid_request")
				break
			}
			var reply quickJobReply
			reply, err = quickStatus(ctx, s, id, args[1] == "cancel")
			if err == nil {
				value = reply
			}
		case "output":
			var receipt quickResultReceipt
			receipt, err = readQuickResult(ctx, s, in, time.Now)
			if err == nil {
				value = receipt
			}
		default:
			err = errors.New("invalid_request")
		}
	case "discovery":
		if len(args) != 3 || args[2] != "--stdin-frame" {
			err = errors.New("invalid_request")
		} else {
			value, err = discoverWorkspace(ctx, args[1], in)
		}
	case "activity":
		if len(args) == 2 && args[1] == "dispatch" {
			if dispatchActivity(ctx, s, a, os.NewFile(3, "activity-pending-lock")) != nil {
				return 1
			}
			return 0
		}
		if len(args) != 2 || args[1] != "flush" {
			return 1
		}
		if flushRunSnapshots(ctx, s, a) != nil {
			return 1
		}
		return 0
	case "observe":
		var source string
		f, e := flags("observe", args[1:], func(f *flag.FlagSet) { f.StringVar(&source, "source", "", "") })
		if e != nil || f.NArg() != 0 {
			return 0
		}
		raw, e := readHook(in)
		if e != nil {
			return 0
		}
		value, err = observe(ctx, s, a, source, raw)
		if value != nil {
			_ = writeInteractionOutput(out, s, value)
		}
		return 0
	case "approval":
		if len(args) == 4 && args[1] == "wait" && args[2] == "--source" {
			raw, e := readHook(in)
			if e != nil {
				return 0
			}
			value, err = observe(ctx, s, a, args[3], raw)
			if value != nil {
				printJSON(out, value)
			}
			return 0
		}
		if len(args) != 3 || args[2] != "--stdin-frame" {
			err = errors.New("approval_requires_frame")
		} else {
			value, err = approvalCommand(ctx, s, a, args[1], in)
		}
	case "access":
		if (len(args) == 3 || len(args) == 4 && args[3] == "--json") && args[2] == "--stdin-frame" {
			value, err = accessCommand(ctx, s, a, args[1], in)
		} else {
			err = errors.New("access_requires_frame")
		}
	case "reply":
		if len(args) == 4 && args[1] == "wait" && args[2] == "--source" {
			value, err = replyWait(ctx, s, a, args[3], in)
		} else if (len(args) == 3 || len(args) == 4 && args[3] == "--json") && args[2] == "--stdin-frame" {
			value, err = replyCommand(ctx, s, a, args[1], in)
		} else {
			err = errors.New("reply_requires_frame")
		}
		if err != nil {
			err = errors.New(safeCode(err.Error()))
		}
	case "interaction":
		if len(args) == 2 && args[1] == "pi-gate" {
			var enabled bool
			enabled, err = piGateEnabled(s)
			if err == nil {
				value = map[string]bool{"gate_enabled": enabled}
			}
		} else if len(args) == 2 && args[1] == "codex-followup" {
			raw, e := readHook(in)
			if e != nil {
				return 1
			}
			value, err = interactionCodexFollowup(ctx, s, a, raw)
		} else if len(args) == 4 && args[1] == "wait" && args[2] == "--source" {
			raw, e := readHook(in)
			if e != nil {
				return 1
			}
			value, err = interactionObserve(ctx, s, a, args[3], raw)
		} else if len(args) == 3 && args[2] == "--stdin-frame" {
			value, err = interactionCommand(ctx, s, a, args[1], in)
		} else {
			err = errors.New("interaction_requires_frame")
		}
		if value != nil {
			if e := writeInteractionOutput(out, s, value); e != nil {
				return 1
			}
			value = nil
		}
	case "message":
		if len(args) != 3 || args[1] != "read" || args[2] != "--stdin-frame" {
			err = errors.New("message read requires --stdin-frame")
		} else {
			value, err = readMessageBody(ctx, s, in)
		}
	case "setup":
		var framed bool
		f, e := flags("setup", args[1:], func(f *flag.FlagSet) { f.BoolVar(&framed, "stdin-frame", false, "") })
		if e != nil || !framed || f.NArg() != 0 {
			err = pairingFailure("setup_frame", "invalid_frame", errors.New("setup requires --stdin-frame"))
		} else {
			value, err = setup(ctx, s, a, in)
		}
	case "target":
		if len(args) == 4 && args[1] == "resolve" && args[2] == "--stdin-frame" && args[3] == "--read-only" {
			value, err = checkTarget(ctx, s, in, targetResolveReadOnly)
		} else if len(args) != 3 || (args[1] != "verify" && args[1] != "resolve") || args[2] != "--stdin-frame" {
			err = errors.New("target verify requires --stdin-frame")
		} else {
			if args[1] == "resolve" {
				value, err = resolveTarget(ctx, s, in)
			} else {
				value, err = verifyTarget(ctx, s, in)
			}
		}
	case "status":
		var pair string
		var j, installation, agents, readOnly bool
		f, e := flags("status", args[1:], func(f *flag.FlagSet) {
			f.StringVar(&pair, "pair", "", "")
			f.BoolVar(&j, "json", false, "")
			f.BoolVar(&readOnly, "read-only", false, "")
			f.BoolVar(&installation, "installation-json", false, "")
			f.BoolVar(&agents, "agents-json", false, "")
		})
		// Presence (including =false) matters for exclusive modes. Reject repeated
		// flags before doing any probe or installation initialization.
		seen := map[string]bool{}
		invalid := false
		for _, argument := range args[1:] {
			name, _, _ := strings.Cut(strings.TrimLeft(argument, "-"), "=")
			if strings.HasPrefix(argument, "-") && (name == "read-only" || name == "agents-json" || name == "installation-json" || name == "json" || name == "pair") {
				invalid = invalid || seen[name]
				seen[name] = true
			}
		}
		invalid = invalid || seen["agents-json"] && (!agents || seen["installation-json"] || seen["json"] || seen["pair"])
		invalid = invalid || seen["read-only"] && (!readOnly || !installation || seen["json"] || seen["pair"] || seen["agents-json"])
		if e != nil || f.NArg() != 0 || invalid {
			err = errors.New("invalid status arguments")
		} else if readOnly {
			var id string
			id, err = s.existingInstallation()
			if err != nil {
				err = pairingFailure("installation", "local_config_failed", err)
			} else {
				value = installationStatus(id)
			}
		} else if agents {
			value, err = discoverAgents(ctx, s)
		} else {
			value, err = status(ctx, s, a, pair, installation)
		}
	case "outbox":
		if len(args) == 4 && args[1] == "operation" && (args[2] == "status" || args[2] == "send" || args[2] == "sync") && args[3] == "--stdin-frame" {
			human = false
			value, err = deliveryOperationFrame(ctx, s, a, args[2], in)
			break
		}
		if len(args) < 2 || (args[1] != "flush" && args[1] != "refresh" && args[1] != "status") {
			err = errors.New("outbox requires flush, refresh or status")
			break
		}
		var pair string
		var j bool
		f, e := flags("outbox", args[2:], func(f *flag.FlagSet) { f.StringVar(&pair, "pair", "", ""); f.BoolVar(&j, "json", false, "") })
		if e != nil || f.NArg() != 0 {
			err = errors.New("invalid outbox arguments")
		} else if args[1] == "status" {
			value, err = outboxSummary(ctx, s, pair)
		} else {
			unlock, cleanupErr := s.lock(ctx)
			if cleanupErr == nil {
				cleanupErr = s.pruneBodies("", "", time.Now().Unix(), 0, 0)
				unlock()
			}
			value, err = flushOutbox(ctx, s, a, pair, args[1] == "refresh")
			if err == nil {
				err = cleanupErr
			}
			if args[1] == "flush" && pair == "" {
				if activityErr := flushRunSnapshots(ctx, s, a); err == nil {
					err = activityErr
				}
			}
		}
	case "pairs":
		if len(args) >= 2 && args[1] == "retire" {
			var framed, j bool
			f, e := flags("pairs retire", args[2:], func(f *flag.FlagSet) { f.BoolVar(&framed, "stdin-frame", false, ""); f.BoolVar(&j, "json", false, "") })
			if e != nil || !framed || !j || f.NArg() != 0 {
				err = errors.New("pairs retire requires --stdin-frame --json")
			} else {
				value, err = retireLocalPair(ctx, s, in)
			}
			break
		}
		if len(args) < 2 || (args[1] != "reconcile" && args[1] != "abandon") {
			err = errors.New("pairs requires reconcile or abandon")
			break
		}
		var pair string
		var j bool
		f, e := flags("pairs", args[2:], func(f *flag.FlagSet) { f.StringVar(&pair, "pair", "", ""); f.BoolVar(&j, "json", false, "") })
		if e != nil || f.NArg() != 0 {
			err = errors.New("invalid pair arguments")
		} else if args[1] == "abandon" {
			err = s.retirePair(ctx, pair, "abandoned", true)
			value = map[string]any{"v": 1, "pair_id": pair, "status": "abandoned", "ok": err == nil}
		} else {
			value, err = reconcilePairs(ctx, s, a, pair)
		}
	case "test":
		var pair string
		var j bool
		f, e := flags("test", args[1:], func(f *flag.FlagSet) { f.StringVar(&pair, "pair", "", ""); f.BoolVar(&j, "json", false, "") })
		if e != nil || f.NArg() != 0 {
			err = errors.New("invalid test arguments")
		} else {
			var results []map[string]any
			results, err = notifyTest(ctx, s, a, pair)
			if pair != "" && len(results) == 1 {
				value = results[0]
			} else {
				value = map[string]any{"v": 1, "results": results}
			}
		}
	case "hooks":
		if len(args) == 4 && args[1] == "operation" && (args[2] == "inspect" || args[2] == "status" || args[2] == "send" || args[2] == "sync") && args[3] == "--stdin-frame" {
			human = false
			value, err = integrationOperationFrame(ctx, s, a, args[2], in)
			break
		}
		if len(args) < 2 {
			err = errors.New("hooks requires choose, install, uninstall or reconcile")
			break
		}
		if args[1] == "reconcile" {
			check, all, selected, valid := reconcileOptions(args[2:])
			if !valid {
				err = errors.New("invalid reconcile arguments")
				break
			}
			executable, e := os.Executable()
			if e != nil {
				err = e
				break
			}
			receipt := reconcileAgents(ctx, s, executable, check, all, selected)
			if receipt.Overall == "attention" {
				exitCode = 2
			}
			value = receipt
			break
		}
		var agent string
		var finishOnly bool
		f, e := flags("hooks", args[2:], func(f *flag.FlagSet) {
			f.StringVar(&agent, "agent", "", "")
			f.BoolVar(&finishOnly, "finish-pending", false, "")
			f.Bool("json", false, "")
		})
		if e != nil || f.NArg() != 0 || (args[1] != "install" && args[1] != "uninstall") || (finishOnly && args[1] != "install") {
			err = errors.New("invalid hook arguments")
			break
		}
		executable, e := os.Executable()
		if e != nil {
			err = e
			break
		}
		value, err = changeManagedHooks(ctx, s, agent, args[1], finishOnly, executable)
	case "notify":
		var source string
		var chain bool
		f, e := flags("notify", args[1:], func(f *flag.FlagSet) {
			f.StringVar(&source, "source", "", "")
			f.BoolVar(&chain, "mobterm-chain", false, "")
		})
		var payload []byte
		if e != nil {
			err = e
		} else if source == "codex" && f.NArg() == 1 {
			payload = []byte(f.Arg(0))
		} else if source == "antigravity" && !chain && f.NArg() == 0 {
			// agy can keep the input pipe open while it waits for the hook's
			// response. Read one JSON value, never wait for EOF or print policy.
			defer fmt.Fprintln(out, `{"decision":""}`)
			var message json.RawMessage
			if json.NewDecoder(io.LimitReader(in, 1<<20)).Decode(&message) != nil {
				err = errors.New("invalid_activity")
			}
			payload = message
		} else if (source == "claude" || source == "opencode" || source == "pi" || source == "omp") && f.NArg() == 0 {
			payload, err = readHook(in)
		} else {
			err = errors.New("invalid hook invocation")
		}
		if err == nil {
			err = notify(ctx, s, a, source, payload)
		}
		if errors.Is(err, errCodexPaneOwner) && source == "codex" {
			s.noteCodexTargetRefusal(ctx)
		}
		if err != nil {
			fmt.Fprintln(diagnostic, "mobterm-cli: notification unavailable (agent continues):", safeCode(err.Error()))
			if source == "opencode" || source == "pi" || source == "omp" {
				return 1
			}
		}
		if chain && source == "codex" && len(payload) > 0 {
			return runNotifyChain(s, string(payload))
		}
		return 0
	case "upgrade":
		if err != nil {
			break
		}
		target := upgradePlan.version
		withIntegrations := len(upgradePlan.agents) > 0
		dest, e := os.Executable()
		if e != nil {
			err = e
			break
		}
		if human {
			progress = newUpgradeProgress(diagnostic, func() terminalCaps { return detectTerminal(diagnostic, display) }, display.progress)
		}
		downloadCtx, stopDownload := context.WithTimeout(ctx, 2*time.Minute)
		var rtReport runtimeUpdateReport
		target, err = upgradeWithProgress(downloadCtx, target, dest, progress, &rtReport)
		stopDownload()
		upgraded := rtReport.InstalledVersion != ""
		if human && upgraded && err != nil {
			rtReport.displayPartialUpgrade(humanResult{diagnostic, detectTerminal(diagnostic, display)}, dest, withIntegrations, err)
			return 1
		}
		if err == nil && withIntegrations {
			result := upgradeSelectedIntegrations(ctx, dest, target, upgradePlan.agents)
			result.Upgraded = upgraded
			if len(rtReport.Scopes) > 0 {
				result.Runtime = &rtReport
			}
			if result.IntegrationState != "complete" {
				exitCode = 2
			}
			value = result
			break
		}
		if human {
			if err == nil {
				message := "Installed mobterm-cli " + target
				if !upgraded {
					message = "No update needed for mobterm-cli " + target
				}
				fmt.Fprintln(out, stdout.style("success", wrapCells(message, stdout.Width)))
				fmt.Fprintln(out, wrapCells("Path: "+terminalText(dest), stdout.Width))
				humanResult{out, stdout}.line("hint", skippedIntegrationHint)
			}
		} else {
			receipt := map[string]any{"version": target, "upgraded": upgraded}
			if err == nil {
				receipt["integration_state"] = "skipped"
			}
			if len(rtReport.Scopes) > 0 {
				receipt["runtime"] = rtReport
			}
			value = receipt
		}
	default:
		err = errors.New("unknown command")
	}
	if object, ok := value.(map[string]any); ok && object == nil {
		value = nil
	}
	if err != nil && pairingCommand(args) {
		if value == nil {
			value = map[string]any{"v": 1, "ok": false, "error": "operation_failed"}
		}
		if object, ok := value.(map[string]any); ok {
			object["failure"] = pairingFailureMetadata(err)
		}
	}
	if value != nil {
		if human {
			writeHumanResult(out, stdout, args, value)
		} else {
			printJSON(out, value)
		}
	}
	if err != nil {
		if human {
			caps := detectTerminal(diagnostic, display)
			writeHumanError(diagnostic, caps, args, progress, err)
			return 1
		}
		if pairingCommand(args) {
			fmt.Fprintln(diagnostic, "mobterm-cli:", pairingFailureMetadata(err))
		} else {
			fmt.Fprintln(diagnostic, "mobterm-cli:", commandErrorText(err))
		}
		if value == nil {
			code := "operation_failed"
			if args[0] == "discovery" || args[0] == "job" {
				code = safeCode(err.Error())
			}
			if args[0] == "target" {
				code = targetErrorCode(err)
			}
			if args[0] == "access" || args[0] == "interaction" || args[0] == "reply" || args[0] == "daemon" {
				code = safeCode(err.Error())
			}
			printJSON(out, map[string]any{"v": 1, "ok": false, "error": code})
		}
		return 1
	}
	return exitCode
}

// encoding/json includes Go package names in type errors. Keep the original
// executable's type names in diagnostics without changing the underlying error.
func commandErrorText(err error) string {
	message := err.Error()
	var mismatch *json.UnmarshalTypeError
	if errors.As(err, &mismatch) {
		name := mismatch.Type.String()
		if prefix, ok := strings.CutSuffix(message, " of type "+name); ok {
			return prefix + " of type " + strings.ReplaceAll(name, "cli.", "main.")
		}
	}
	return message
}

// Main starts the CLI with the version information supplied by the executable.
func Main(buildVersion, buildCommit string) {
	version, commit = buildVersion, buildCommit
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
