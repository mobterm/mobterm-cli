package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"
)

type uninstallRoute struct {
	APIURL       string `json:"api_url"`
	Installation string `json:"installation_id"`
	RuntimeID    string `json:"runtime_id"`
	Generation   int64  `json:"credential_generation"`
	State        string `json:"state"`
}

// The next connector is kept only in the private runtime record. An empty
// next value records that the local credential switch and grant withdrawal
// were committed together after receiving the authenticated API receipt.
type runtimeRetirement struct {
	Operation  string `json:"operation_id"`
	Generation int64  `json:"credential_generation"`
	Next       string `json:"next,omitempty"`
}

func previewUninstallConfirmation(ctx context.Context, s Store, bin string, q uninstallConfirm) uninstallInventory {
	p := previewUninstallPlan(ctx, s, bin, q.Mode, q.Operation, q.AllowPartial)
	if p.releaseOnly || p.purge != nil {
		if q.RetireRoutes != p.RetireRoutes {
			p.block("runtime_retirement_changed")
		}
		return p
	}
	var prior uninstallPlan
	resuming := readInstallJSON(p.Receipt, 64<<10, &prior) == nil && prior.Operation == q.Operation &&
		prior.InstallGeneration == p.InstallGeneration && !prior.retainedInstallation()
	if resuming && prior.RetireRoutes != q.RetireRoutes {
		p.block("runtime_retirement_changed")
		return p
	}
	if !q.RetireRoutes {
		return p
	}
	p.RetireRoutes = true
	for _, scope := range p.runtimes {
		r := scope.record
		next := uninstallRoute{r.APIURL, r.Installation, r.ID, r.CredentialGeneration, "pending"}
		switch {
		case r.Retirement != nil && r.Retirement.Operation == q.Operation:
			next.Generation = r.Retirement.Generation
			next.State = "unknown"
			if r.Retirement.Next == "" {
				next.State = "retired"
			}
		case r.Retirement != nil && r.Retirement.Next != "":
			p.block("runtime_retirement_changed")
		case r.PendingRotation != nil:
			p.block("runtime_connector_rotation_pending")
		case r.Retirement != nil || len(r.Grants) == 0 && r.CredentialGeneration == 1:
			// A scope created by a local status probe has never exposed its
			// connector. A completed retirement remains valid until enrollment.
			continue
		}
		if !runtimeBusinessUUID(r.ID) || slices.ContainsFunc(p.Retirements, func(prior uninstallRoute) bool {
			return prior.APIURL == r.APIURL && prior.RuntimeID == r.ID
		}) {
			p.block("runtime_retirement_changed")
		}
		p.Retirements = append(p.Retirements, next)
	}
	if resuming {
		if len(p.Retirements) != len(prior.Retirements) {
			p.block("runtime_retirement_changed")
		} else {
			for i, target := range prior.Retirements {
				current := p.Retirements[i]
				if target.State == "retired" && current.State != "retired" {
					p.block("runtime_retirement_changed")
				}
				target.State = current.State
				if target != current {
					p.block("runtime_retirement_changed")
				}
			}
		}
	}
	if resuming && slices.Contains(p.Blockers, "runtime_retirement_changed") {
		p.Retirements = prior.Retirements
	}
	if p.exceedsReceiptBudget() {
		p.block("inventory_capacity")
		p.Retirements = nil
	}
	p.Digest = digest(p.Digest + "\nretire-routes\n" + hookInputDigest(p.Retirements))
	return p
}

func settleUninstallRoutes(ctx context.Context, p *uninstallInventory, client *http.Client, persist func(string) error) error {
	var failure error
	for i := range p.Retirements {
		target := &p.Retirements[i]
		if target.State == "retired" {
			continue
		}
		idx := slices.IndexFunc(p.runtimes, func(scope uninstallRuntime) bool {
			return scope.record.APIURL == target.APIURL && scope.record.ID == target.RuntimeID && scope.record.Installation == target.Installation
		})
		if idx < 0 {
			return errors.New("runtime_retirement_changed")
		}
		err := settleUninstallRoute(ctx, p.runtimes[idx], p.Operation, *target, client)
		if err == nil {
			target.State = "retired"
		} else {
			target.State = "unknown"
			failure = err
		}
		if err := persist("running"); err != nil {
			return errors.New("receipt_unavailable")
		}
		if ctx.Err() != nil {
			return errors.New("runtime_retirement_unconfirmed")
		}
	}
	return failure
}

func settleUninstallRoute(ctx context.Context, scope uninstallRuntime, op string, target uninstallRoute, client *http.Client) error {
	changed := errors.New("runtime_retirement_changed")
	unknown := errors.New("runtime_retirement_unconfirmed")
	s, key := scope.s, scope.key
	// One uninstall can retire several configurations. Use this Runtime's
	// preference without updating health records in the fenced inventory.
	if transport, ok := client.Transport.(endpointTransport); ok {
		local := *client
		transport.store, transport.readOnly = s, true
		local.Transport = transport
		client = &local
	}
	unlock, err := s.lock(ctx)
	if err != nil {
		return unknown
	}
	r, err := readRuntimeRecord(s, key)
	installation, installErr := s.existingInstallation()
	if err != nil || installErr != nil || installation != target.Installation || r.ID != target.RuntimeID || r.APIURL != target.APIURL || r.Installation != target.Installation ||
		r.CredentialGeneration != target.Generation || !r.ManualStop || r.PendingRotation != nil {
		unlock()
		return changed
	}
	j := r.Retirement
	recovering := j != nil
	if j == nil {
		j = &runtimeRetirement{op, r.CredentialGeneration, randomID()}
		r.Retirement = j
		err = saveRuntimeRecord(s, key, r)
	} else if j.Operation != op || j.Generation != target.Generation || j.Next == "" {
		err = changed
	}
	unlock()
	if err != nil {
		return changed
	}

	base := r.APIURL + "/runtime/v1/connect/" + r.ID + "/retire"
	type receipt struct {
		V            int    `json:"v"`
		Operation    string `json:"operation_id"`
		Installation string `json:"installation_id"`
		RuntimeID    string `json:"runtime_id"`
		Generation   int64  `json:"credential_generation"`
		State        string `json:"state"`
	}
	expected := receipt{1, op, r.Installation, r.ID, j.Generation, "retired"}
	verify := func(method, url, token string, body []byte) bool {
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		raw, err := runtimeCredentialRequest(probe, client, method, url, token, body)
		var got receipt
		return err == nil && decodeQuickResultObject(raw, &got) == nil && got == expected
	}
	lookup := base + "/" + op
	readReceipt := func() bool {
		return verify(http.MethodGet, lookup, r.Connector, nil) || verify(http.MethodGet, lookup, j.Next, nil)
	}
	if !recovering || !readReceipt() {
		body, _ := json.Marshal(map[string]any{"v": 1, "operation_id": op, "installation_id": r.Installation, "credential_generation": j.Generation, "next_connector_hash": digest(j.Next)})
		if !verify(http.MethodPost, base, r.Connector, body) && !readReceipt() {
			return unknown
		}
	}
	unlock, err = s.lock(ctx)
	if err != nil {
		return unknown
	}
	defer unlock()
	current, err := readRuntimeRecord(s, key)
	if err != nil || current.ID != r.ID || current.Installation != r.Installation || current.Connector != r.Connector ||
		current.CredentialGeneration != j.Generation || current.Retirement == nil || *current.Retirement != *j || !current.ManualStop {
		return changed
	}
	current.Connector = j.Next
	current.CredentialGeneration++
	current.Retirement.Next = ""
	current.Generation++
	for id, grant := range current.Grants {
		current.Grants[id] = runtimeGrant{Generation: grant.Generation + 1, OperationID: op}
	}
	if err := saveRuntimeRecord(s, key, current); err != nil {
		return unknown
	}
	return nil
}
