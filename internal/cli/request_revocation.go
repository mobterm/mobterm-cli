package cli

import "os"

// Recheck only original recipients of the revoked scope. The saved decision,
// if present, belongs to its winner and cannot transfer to a different Pair.
type requestGrants struct {
	pairs        map[string]Pair
	unified      accessRows
	approvals    map[string]map[string]int64
	interactions InteractionPolicy
}

func (g requestGrants) hasParticipant(audience map[string]int64, winner, installation, agent, kind string) bool {
	for id, generation := range audience {
		p := g.pairs[id]
		if generation <= 0 || winner != "" && winner != id || p.Status != "active" || p.InstallationID != installation {
			continue
		}
		if row, ok := g.unified[id]; ok && (!row.Enabled || row.Generation != generation) {
			continue
		}
		if kind == "" {
			if g.approvals[id][agent] > 0 {
				return true
			}
		} else if g.interactions[id][agent][kind] > 0 {
			return true
		}
	}
	return false
}

// Caller owns Store.lock and has committed the legacy write. A shared
// OpenCode permission can have two disjoint audiences for one native claim.
func settleDisabledRequestsLocked(s Store, pair, agent, kind string) error {
	var g requestGrants
	var err error
	if g.pairs, err = s.pairs(); err != nil {
		return err
	}
	if g.unified, err = readAccess(s); err != nil {
		return err
	}
	shared := agent == "opencode" && (kind == "" || kind == "approval")
	if kind == "" || shared {
		if g.approvals, err = localApprovals(s, ""); err != nil {
			return err
		}
	}
	if kind != "" || shared {
		if g.interactions, err = localInteractions(s, ""); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if kind == "" && stringsHasApproval(name) {
			err = g.releaseApproval(s, name, pair, agent)
		} else if id, ok := interactionFileID(name); ok && (kind != "" || shared) {
			err = g.cancelInteraction(s, id, pair, agent, kind)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (g requestGrants) releaseApproval(s Store, name, pair, agent string) error {
	r, err := approvalRead(s, name[9:len(name)-5])
	if err != nil {
		return err
	}
	if r.Agent != agent || r.Pairs[pair] <= 0 || r.State != "pending" && r.State != "decision_recorded" {
		return nil
	}
	if g.hasParticipant(r.Pairs, r.DecidingPair, r.Locator.InstallationID, agent, "") {
		return nil
	}
	r.State, r.OperationJSON = "released", ""
	if err := s.writeJSON(name, r); err != nil {
		return err
	}
	return resolveApprovalActivityLocked(s, r)
}

func (g requestGrants) cancelInteraction(s Store, id, pair, agent, kind string) error {
	r, err := interactionRead(s, id)
	if err != nil {
		return err
	}
	if r.Agent != agent || r.State != "pending" && r.State != "decision_recorded" {
		return nil
	}
	legacy := r.LegacyApproval
	if kind == "" {
		if r.Kind != "approval" || legacy == nil || legacy.Pairs[pair] <= 0 {
			return nil
		}
	} else if r.Kind != kind || r.Pairs[pair] <= 0 {
		return nil
	}
	winner := ""
	if r.Frame != nil {
		winner = r.Frame.PairID
	}
	if g.hasParticipant(r.Pairs, winner, r.Locator.InstallationID, agent, r.Kind) || legacy != nil && g.hasParticipant(legacy.Pairs, winner, r.Locator.InstallationID, agent, "") {
		return nil
	}
	r.State, r.RequestJSON = "native_cancelled", ""
	if r.Frame != nil {
		r.Frame.ResponseJSON = ""
	}
	return saveInteractionTransitionLocked(s, r)
}
