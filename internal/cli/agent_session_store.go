package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

const agentSessionsFile = "agent-sessions-v1.json"
const agentSessionsLimit = 8 << 20

type sessionProcess struct {
	PID   int    `json:"pid"`
	Birth string `json:"birth"`
}

func (p sessionProcess) valid() bool { return p.PID > 1 && strongTmuxOccupant.MatchString(p.Birth) }
func (p sessionProcess) alive() bool { return p.valid() && sameQuickProcess(p.PID, p.Birth) }
func (p sessionProcess) gone() bool  { return p.valid() && goneQuickProcess(p.PID, p.Birth) }

type agentSessionRecord struct {
	agentSessionReceipt
	Request string         `json:"request_digest"`
	Created int64          `json:"created_at"`
	Target  sessionProcess `json:"target,omitzero"`
}

type agentSessionLog map[string]agentSessionRecord

func sessionLog(s Store, installation string) (agentSessionLog, error) {
	log := agentSessionLog{}
	err := doctorReadJSON(filepath.Join(s.Dir, agentSessionsFile), agentSessionsLimit, &log)
	if errors.Is(err, os.ErrNotExist) {
		return log, nil
	}
	invalid := errors.New("storage_unavailable")
	if err != nil || log == nil || len(log) > 1024 {
		return nil, invalid
	}
	for key, r := range log {
		if r.V != 1 || !r.agentSessionID.valid() || r.Installation != installation || r.Operation != key || r.Created <= 0 || !bodyHashPattern.MatchString(r.Request) ||
			!interactionAgent(r.Agent) || (r.Start != "" && !runtimeBusinessUUID(r.Start)) {
			return nil, invalid
		}
		switch r.State {
		case "running":
			if !r.Target.valid() || r.Start != key || r.Locator == nil || r.Locator.Backend != "tmux" || r.Locator.validate() != nil ||
				r.Locator.InstallationID != installation || r.Locator.OccupantID != r.Target.Birth || !filepath.IsAbs(r.Directory) || !sessionDirectoryValid(r.Directory) {
				return nil, invalid
			}
		case "closing", "closed":
			if !r.Target.valid() {
				return nil, invalid
			}
		case "unknown", "failed":
			if r.Error == "" {
				return nil, invalid
			}
		default:
			return nil, invalid
		}
	}
	return log, nil
}

func (log agentSessionLog) save(s Store) error {
	raw, err := json.Marshal(log)
	if err != nil || len(log) > 1024 || len(raw) > agentSessionsLimit {
		return errors.New("storage_unavailable")
	}
	return atomicWrite(filepath.Join(s.Dir, agentSessionsFile), raw, 0600)
}

func (r agentSessionRecord) result(rt runtimeRecord) agentSessionReceipt {
	out := r.agentSessionReceipt
	if out.State == "running" || out.State == "closing" {
		switch {
		case r.Target.gone():
			removeExitedSessionSocket(rt, r)
			out.State, out.Locator = "closed", nil
		case !r.Target.alive():
			out.State, out.Error, out.Locator = "unknown", "outcome_unknown", nil
		}
	}
	return out
}

// Reserve once before any action. In-flight or interrupted operations stay
// unknown. A status query can never turn a missing record into another launch.
func (srv *agentSessionService) claim(ctx context.Context, p Pair, op string, q agentSessionRequest) (agentSessionRecord, bool) {
	failure := func(reason string) (agentSessionRecord, bool) {
		return agentSessionRecord{agentSessionReceipt: q.failure(op, reason)}, false
	}
	s := srv.store
	unlock, err := s.lock(ctx)
	if err != nil {
		return failure("storage_unavailable")
	}
	defer unlock()
	if !srv.authorized(ctx, q, p) {
		return failure("pair_unavailable")
	}
	log, err := sessionLog(s, q.Installation)
	if err != nil {
		return failure("storage_unavailable")
	}
	request, _ := json.Marshal(q)
	hash := digest(op + "\n" + string(request))
	if r, ok := log[q.Operation]; ok {
		if r.agentSessionID != q.agentSessionID || (op != "status" && r.Request != hash) {
			return failure("operation_conflict")
		}
		return r, false
	}
	if op == "status" {
		return failure("operation_not_found")
	}
	now := time.Now().Unix()
	for k, r := range log {
		if r.Created <= now-outboxRetention && (r.State == "failed" || r.State == "closed" || r.State == "unknown" || r.Target.gone()) {
			removeExitedSessionSocket(srv.runtime, r)
			delete(log, k)
		}
	}
	r := agentSessionRecord{agentSessionReceipt: q.failure(op, "outcome_unknown"), Request: hash, Created: now}
	r.Agent, r.Start = q.Agent, q.Start
	if op == "start" {
		r.Start = q.Operation
	}
	log[q.Operation] = r
	if log.save(s) != nil {
		return failure("storage_unavailable")
	}
	return r, true
}

func (srv *agentSessionService) execute(ctx context.Context, api API, op string, q agentSessionRequest) agentSessionReceipt {
	p, err := replyPair(srv.store, q.Pair)
	if err != nil {
		return q.failure(op, "pair_unavailable")
	}
	if q.V == 2 {
		return srv.conversation(ctx, api, p, op, q)
	}
	r, claimed := srv.claim(ctx, p, op, q)
	if !claimed {
		return r.result(srv.runtime)
	}
	// Pair revocation on the API must take effect even if this host hasn't
	// received a policy change yet. Payload and directory stay on the host.
	if consent, ok := verifySessionConsent(ctx, srv.store, api, p); !ok {
		r.State, r.Error = "failed", "pair_unavailable"
	} else if op == "start" {
		srv.start(ctx, p, q, &r, consent)
	} else {
		srv.close(ctx, api, p, q, &r, consent)
	}
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	unlock, err := srv.store.lock(commit)
	if err != nil {
		return q.failure(op, "outcome_unknown")
	}
	defer unlock()
	log, err := sessionLog(srv.store, q.Installation)
	if err != nil || log[q.Operation].Request != r.Request || checkUninstallFence(srv.store) != nil {
		return q.failure(op, "outcome_unknown")
	}
	log[q.Operation] = r
	if log.save(srv.store) != nil {
		return q.failure(op, "outcome_unknown")
	}
	return r.result(srv.runtime)
}
