package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

// Management holds the lifecycle lock across a rotation, while the business
// store lock is held only for the durable local journal and final adoption.
func rotateRuntimeConnector(ctx context.Context, s Store, key string, r *runtimeRecord, client *http.Client) error {
	pending := r.PendingRotation
	base := r.APIURL + "/runtime/v1/connect/" + r.ID
	check := func() bool {
		checkCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		raw, err := runtimeCredentialRequest(checkCtx, client, http.MethodGet, base+"/credential", pending.Token, nil)
		var v struct {
			ID         string `json:"runtime_id"`
			Generation int64  `json:"credential_generation"`
		}
		return err == nil && decodeQuickResultObject(raw, &v) == nil && v.ID == r.ID && v.Generation == pending.Expected+1
	}
	if pending == nil {
		pending = &runtimeRotation{Token: randomID(), Expected: r.CredentialGeneration}
		r.PendingRotation = pending
		unlock, err := s.lock(ctx)
		if err != nil {
			return err
		}
		current, readErr := readRuntimeRecord(s, key)
		if readErr != nil || current.Generation != r.Generation {
			err = errors.New("runtime_generation_changed")
		} else {
			err = saveRuntimeRecord(s, key, *r)
		}
		unlock()
		if err != nil {
			return err
		}
	} else if check() {
		r.Connector, r.CredentialGeneration, r.PendingRotation = pending.Token, pending.Expected+1, nil
		return nil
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
	if !check() {
		return errors.New("runtime_rotation_unconfirmed")
	}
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
func runtimeExplicitRefusal(body io.Reader) bool {
	var rejection struct {
		Error string `json:"error"`
	}
	raw, err := io.ReadAll(io.LimitReader(body, 1024))
	return err == nil && json.Unmarshal(raw, &rejection) == nil && rejection.Error != ""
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
			opaque := (status == http.StatusUnauthorized || status == http.StatusForbidden) && !runtimeExplicitRefusal(resp.Body)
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
