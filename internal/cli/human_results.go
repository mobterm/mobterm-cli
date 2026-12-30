package cli

import (
	"fmt"
	"io"
	"strings"
)

// Human output selects displayable fields from the same receipts as JSON.
// An Agent probe, a hook configuration and a delivery receipt each describe
// a different observation.
type humanResult struct {
	out  io.Writer
	caps terminalCaps
}

func (r humanResult) line(role, text string) {
	fmt.Fprintln(r.out, r.caps.style(role, wrapCells(text, r.caps.Width)))
}

func writeHumanResult(w io.Writer, caps terminalCaps, args []string, value any) {
	switch result := value.(type) {
	case endpointReport:
		result.display(humanResult{w, caps})
		return
	case reconcileReceipt:
		result.display(humanResult{w, caps})
		return
	case integrationUpgrade:
		result.display(humanResult{w, caps})
		return
	}
	object, ok := value.(map[string]any)
	if !ok || object == nil || len(args) == 0 {
		return
	}
	r := humanResult{w, caps}
	switch args[0] {
	case "status":
		r.status(object)
	case "hooks":
		r.hooks(object)
	case "test":
		r.line("title", "Test notification")
		if list, multiple := object["results"].([]map[string]any); multiple {
			if len(list) == 0 {
				r.line("warning", "No delivery receipt.")
			}
			for _, item := range list {
				r.delivery(item)
			}
		} else {
			r.delivery(object)
		}
	}
}

func (r humanResult) status(result map[string]any) {
	r.line("title", "Pairing")
	review := false
	if pairs, ok := result["pairs"].([]map[string]any); ok {
		if len(pairs) == 0 {
			r.line("warning", "No saved pairs. Pair this host in MobTerm.")
		}
		for _, pair := range pairs {
			if r.pair(pair) {
				review = true
			}
		}
	} else if _, specific := result["pair_id"]; specific {
		review = r.pair(result)
	} else {
		r.line("warning", "Pairing status unavailable.")
	}
	if review {
		r.line("hint", "hint: Check the saved pairing with mobterm-cli pairs reconcile --help.")
	}

	if health, ok := result["health"].(map[string]agentHealth); ok {
		fmt.Fprintln(r.out)
		r.line("title", "Agent integrations")
		for _, spec := range agentAdapters {
			name := spec.name
			if h, found := health[name]; found {
				role := ""
				config := strings.ReplaceAll(h.ConfigurationState, "_", " ")
				status := name + "  Hooks on disk: " + config
				switch h.State {
				case "not_installed":
					status += " (Agent not found)"
				case "unsupported":
					capabilities, _ := result["capabilities"].(map[string]any)
					c, _ := capabilities[name].(map[string]any)
					actual, _ := c["actual_version"].(string)
					status += fmt.Sprintf(" (update %s to >=%s)", terminalText(actual), minimums[name])
				case "unknown":
					status += " (Agent status unknown)"
				}
				if h.State != "complete" && h.State != "not_installed" && h.State != "not_configured" {
					role = "warning"
				}
				r.line(role, status)
			}
		}
	}
	if box, ok := result["outbox"].(map[string]any); ok {
		fmt.Fprintln(r.out)
		r.line("title", "Notification outbox")
		if _, failed := box["error"]; failed {
			r.line("warning", "Outbox status unavailable.")
		} else {
			r.line("", fmt.Sprintf("%d pending, %d handed off, %d terminated", box["pending"], box["handed_off"], box["terminated"]))
		}
	}
}

func pairLabel(result map[string]any) string {
	if id, ok := result["pair_id"].(string); ok && opaqueID.MatchString(id) {
		return "Pair " + id
	}
	return "Pair"
}

func (r humanResult) pair(pair map[string]any) (needsReview bool) {
	label := pairLabel(pair)
	role, summary := "warning", "API status unconfirmed"
	switch pair["status"] {
	case "active":
		if pair["failure"] == nil {
			role, summary = "success", "active at API"
		}
	case "unpaired":
		summary = "no local pairing"
	case "revoked":
		summary = "revoked at API"
	case "expired":
		summary = "expired at API"
	case "credentials_review_required", "api_unavailable":
		failure, _ := pair["failure"].(*PairingFailure)
		if pair["quarantined_at"] != nil {
			summary = "pending attempt isolated for review"
		} else if pair["http_status"] == 401 || failure != nil && failure.HTTPStatus == 401 {
			summary = "credentials rejected (HTTP 401)"
		} else if pair["status"] == "api_unavailable" {
			summary = "API unavailable"
		} else {
			summary = "credentials need review"
		}
	}
	if local, ok := pair["local_status"].(string); ok && local != "" {
		summary += " (local: " + strings.ReplaceAll(safeCode(local), "_", " ") + ")"
	}
	r.line(role, label+"  "+summary)
	return pair["action"] == "reconcile_or_abandon_pending" || pair["action"] == "reconcile_credentials"
}

// Let the terminal soft-wrap the command so narrow panes can copy it intact.
func (r humanResult) installCommand(agent string) {
	if registeredAgent(agent) {
		fmt.Fprintln(r.out, "  mobterm-cli hooks install --agent "+agent)
	}
}

func (r humanResult) hooks(result map[string]any) {
	name, _ := result["agent"].(string)
	if _, known := agentCompatibilities[name]; !known {
		name = "Agent"
	}
	if result["ok"] != true {
		r.line("error", name+" hook configuration did not complete.")
		return
	}
	if result["action"] == "uninstall" {
		r.line("success", integrationChoices[name].label+" hook configuration removed.")
		r.line("hint", "Future batch installs skip this Agent. To enable it again, run")
		r.installCommand(name)
		return
	}
	if result["recovered"] == true {
		r.line("success", name+" pending hook installation finished.")
		return
	}
	r.line("success", name+" hooks configured on disk.")
	switch result["activation"] {
	case "native_review_required":
		r.line("hint", "hint: Restart Codex and review the native hooks in /hooks.")
	case "restart_required":
		r.line("hint", "hint: Restart "+name+" to load the hooks.")
	}
}

func (r humanResult) delivery(item map[string]any) {
	role, status := "warning", "No confirmed delivery state."
	switch item["state"] {
	case "accepted":
		role, status = "success", "Accepted by API. APNs acceptance unconfirmed."
	case "apns_accepted":
		role, status = "success", "Accepted by APNs. Check the phone for display."
	case "pending":
		status = "Pending in the local outbox."
	case "not_saved":
		role, status = "error", "Could not save to the local outbox."
	case "permanent_failed":
		role, status = "error", "Notification failed permanently."
	case "revoked":
		role, status = "error", "Pairing revoked."
	case "disabled":
		status = "Notifications disabled."
	}
	r.line(role, pairLabel(item)+"  "+status)
	if code, ok := item["error"].(string); ok && code != "" {
		r.line("warning", "Reason: "+strings.ReplaceAll(safeCode(code), "_", " "))
	}
}
