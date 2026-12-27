package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"time"
)

// Management holds the lifecycle lock across a rotation, while the business
// store lock is held only for the durable local journal and final adoption.
func rotateRuntimeConnector(ctx context.Context, s Store, key string, r *runtimeRecord, client *http.Client) error {
	return rotateConnector(ctx, s, key, r, client, false)
}

func runtimeCredentialMatches(ctx context.Context, client *http.Client, r runtimeRecord, token string, generation int64) bool {
	checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	url := r.APIURL + "/runtime/v1/connect/" + r.ID + "/credential"
	raw, err := runtimeCredentialRequest(checkCtx, client, http.MethodGet, url, token, nil)
	var v struct {
		ID         string `json:"runtime_id"`
		Generation int64  `json:"credential_generation"`
	}
	return err == nil && decodeQuickResultObject(raw, &v) == nil && v.ID == r.ID && v.Generation == generation
}

func rotateConnector(ctx context.Context, s Store, key string, r *runtimeRecord, client *http.Client, automatic bool) error {
	pending := r.PendingRotation
	base := r.APIURL + "/runtime/v1/connect/" + r.ID
	if pending == nil {
		// Verify the active credential before starting an automatic rotation.
		if automatic && !runtimeCredentialMatches(ctx, client, *r, r.Connector, r.CredentialGeneration) {
			return errors.New("runtime_credential_unconfirmed")
		}
		pending = &runtimeRotation{Token: randomID(), Expected: r.CredentialGeneration}
		unlock, err := s.lock(ctx)
		if err != nil {
			return err
		}
		current, readErr := readRuntimeRecord(s, key)
		if readErr != nil || current.Generation != r.Generation || current.Connector != r.Connector || current.PendingRotation != nil || current.Retirement != nil || current.Epoch != r.Epoch || current.ServiceToken != r.ServiceToken {
			err = errors.New("runtime_generation_changed")
		} else if !runtimeGrantsReadyForRotation(current) || automatic && !rotationWindowOpen(s, key, current, time.Now().Unix()) {
			err = errors.New("runtime_rotation_deferred")
		} else {
			current.PendingRotation = pending
			err = saveRuntimeRecord(s, key, current)
			if err == nil {
				*r = current
			}
		}
		unlock()
		if err != nil {
			return err
		}
	} else if runtimeCredentialMatches(ctx, client, *r, pending.Token, pending.Expected+1) {
		r.ConnectorIssuedAt = time.Now().Unix()
		r.Connector, r.CredentialGeneration, r.PendingRotation = pending.Token, pending.Expected+1, nil
		return nil
	} else if !runtimeGrantsReadyForRotation(*r) {
		// A verified replacement can always be adopted, even after retirement
		// of the last Pair. A new POST must wait for outstanding enrollments.
		return errors.New("runtime_rotation_deferred")
	}
	data, err := json.Marshal(struct {
		Expected int64  `json:"expected_generation"`
		Hash     string `json:"connector_hash"`
	}{pending.Expected, digest(pending.Token)})
	if err != nil {
		return err
	}
	postCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	_, _ = runtimeCredentialRequest(postCtx, client, http.MethodPost, base+"/rotate", r.Connector, data)
	cancel()
	// A lost HTTP acknowledgment is not evidence of failure. The only positive
	// proof is a read authenticated with the proposed secret at the new generation.
	if !runtimeCredentialMatches(ctx, client, *r, pending.Token, pending.Expected+1) {
		return errors.New("runtime_rotation_unconfirmed")
	}
	r.ConnectorIssuedAt = time.Now().Unix()
	r.Connector, r.CredentialGeneration, r.PendingRotation = pending.Token, pending.Expected+1, nil
	return nil
}

// A transport error carries only a scheduling hint. Keep URLs, credentials,
// headers and raw errors out of both the local and encrypted diagnostics.
type runtimeReadFailure struct {
	code       string
	after      time.Duration
	opaqueAuth bool
}

func (e *runtimeReadFailure) Error() string { return e.code }

// A proxy can answer an upgrade or a grant check with an HTML challenge.
// Such a response grants nothing, but does not establish a relay rejection.
func runtimeRefusalCode(body io.Reader) string {
	var rejection struct {
		Error string `json:"error"`
	}
	raw, err := io.ReadAll(io.LimitReader(body, 1024))
	if err != nil || json.Unmarshal(raw, &rejection) != nil {
		return ""
	}
	return rejection.Error
}

func runtimeCredentialRequest(ctx context.Context, client *http.Client, method, url, token string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("runtime_request_invalid")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		if method == http.MethodGet {
			return nil, &runtimeReadFailure{code: "runtime_api_unavailable"}
		}
		return nil, errors.New("runtime_api_unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if method == http.MethodGet {
			status := resp.StatusCode
			opaque := (status == http.StatusUnauthorized || status == http.StatusForbidden) && runtimeRefusalCode(resp.Body) == ""
			if opaque || status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 {
				return nil, &runtimeReadFailure{code: "runtime_credential_unconfirmed", opaqueAuth: opaque,
					after: parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
			}
		}
		return nil, errors.New("runtime_credential_unconfirmed")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4097))
	if err != nil && method == http.MethodGet {
		return nil, &runtimeReadFailure{code: "runtime_receipt_invalid"}
	}
	if err != nil || len(raw) > 4096 {
		return nil, errors.New("runtime_receipt_invalid")
	}
	return raw, nil
}

// The connector belongs to this installation, independently of controller and
// Pair keys. The deadline survives daemon restarts and binary replacements.
const connectorLifetime = 30 * 24 * time.Hour

func runtimeGrantsReadyForRotation(r runtimeRecord) bool {
	active := false
	for _, g := range r.Grants {
		if g.KeyDigest == "" {
			continue
		}
		if !g.Confirmed {
			return false
		}
		active = true
	}
	return active
}

func rotationWindowOpen(s Store, key string, r runtimeRecord, now int64) bool {
	if checkUninstallFence(s) != nil || r.ManualStop || r.Retirement != nil || !runtimeGrantsReadyForRotation(r) {
		return false
	}
	j, err := loadManagementOperations[lifecycleWork](s, key, lifecycleJournalKind, now)
	if err != nil {
		return false
	}
	for _, op := range j.Entries {
		if op.Receipt != nil && op.Created+180 >= now {
			switch op.Receipt.Result.State {
			case "accepted", "executing":
				return false
			}
		}
	}
	return true
}

// Serialize with local/manual maintenance, without holding the application
// data lock during HTTP. On adoption merge only the credential fields. A Pair
// may have been revoked while the request was in flight.
func renewRuntimeConnector(ctx context.Context, s Store, key string, started runtimeRecord, client *http.Client) error {
	_, release, err := lockRuntimeRegistry(ctx, started.Executable)
	if err != nil {
		return err
	}
	defer release()
	control, err := lockFile(ctx, filepath.Join(filepath.Dir(runtimeStateFile(s, key)), ".control"))
	if err != nil {
		return err
	}
	defer control()
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	current, err := readRuntimeRecord(s, key)
	if err != nil || current.ID != started.ID || current.Epoch != started.Epoch || current.Executable != started.Executable ||
		current.Installation != started.Installation || current.ManualStop || current.Retirement != nil || checkUninstallFence(s) != nil {
		unlock()
		return errors.New("runtime_generation_changed")
	}
	if current.PendingRotation == nil {
		if time.Since(time.Unix(current.ConnectorIssuedAt, 0)) < connectorLifetime {
			unlock()
			return nil
		}
		if !rotationWindowOpen(s, key, current, time.Now().Unix()) {
			unlock()
			return errors.New("runtime_rotation_deferred")
		}
	}
	unlock()
	prior := current.Connector
	if err := rotateConnector(ctx, s, key, &current, client, true); err != nil {
		return err
	}
	unlock, err = s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	next, err := readRuntimeRecord(s, key)
	if err != nil || next.ID != current.ID || next.Installation != current.Installation || next.Connector != prior ||
		next.PendingRotation == nil || next.PendingRotation.Token != current.Connector ||
		next.CredentialGeneration+1 != current.CredentialGeneration || next.Retirement != nil {
		return errors.New("runtime_generation_changed")
	}
	next.Connector, next.PendingRotation = current.Connector, nil
	next.ConnectorIssuedAt, next.CredentialGeneration = current.ConnectorIssuedAt, current.CredentialGeneration
	return saveRuntimeRecord(s, key, next)
}

func maintainRuntimeConnector(ctx context.Context, s Store, key string, started runtimeRecord, health *runtimeRelayHealth, wake <-chan struct{}) {
	client := runtimeHTTPClient()
	defer client.CloseIdleConnections()
	retry := 30 * time.Second
	for ctx.Err() == nil {
		current, err := readRuntimeRecord(s, key)
		if err != nil || current.Epoch != started.Epoch {
			return
		}
		delay := time.Until(time.Unix(current.ConnectorIssuedAt, 0).Add(connectorLifetime))
		if current.PendingRotation == nil && delay > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			case <-wake:
			}
			continue
		}
		// Only an interrupted rotation may need to proceed offline. The
		// relay may already require the new connector to re-establish WSS.
		idle := health.connected.Load()
		for i := range health.deadlines {
			if health.deadlines[i].Load() != nil {
				idle = false
			}
		}
		if current.PendingRotation != nil || idle {
			attempt, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := renewRuntimeConnector(attempt, s, key, started, client)
			cancel()
			if err == nil {
				if next, e := readRuntimeRecord(s, key); e == nil && next.Connector != current.Connector {
					// Wake the control loop, which drains the old connector before dialing.
					_, _ = runtimeIPC(next)
				}
				retry = 30 * time.Second
				continue
			}
		}
		if !sleepRuntime(ctx, retry) {
			return
		}
		retry = min(30*time.Minute, 2*retry)
	}
}
