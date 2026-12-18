package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const apiRequestTimeout = 60 * time.Second
const networkCommandTimeout = 2*apiRequestTimeout + 5*time.Second

type API struct{ Client *http.Client }

// Preserve cancellation/timeout evidence without exposing network error text.
// The displayed legacy error remains unchanged for other API callers.
type apiConnectionError struct{ cause error }

func (e *apiConnectionError) Error() string { return "API unavailable" }
func (e *apiConnectionError) Unwrap() error { return e.cause }

type apiResponseError struct{ cause error }

func (e *apiResponseError) Error() string { return "invalid API response" }
func (e *apiResponseError) Unwrap() error { return e.cause }

type APIError struct {
	Status     int
	Code       string
	RetryAfter time.Duration
}

func (e *APIError) Error() string { return fmt.Sprintf("API HTTP %d (%s)", e.Status, e.Code) }
func newAPI() API {
	api, _ := newOwnedAPI()
	return api
}

// A long-lived network owner uses the returned cleanup function. A custom
// shared RoundTripper remains the responsibility of its provider.
func newOwnedAPI() (API, func()) {
	transport := http.DefaultTransport
	closeIdle := func() {}
	if base, ok := transport.(*http.Transport); ok {
		owned := base.Clone()
		owned.TLSHandshakeTimeout = apiRequestTimeout
		transport = owned
		closeIdle = owned.CloseIdleConnections
	}
	return API{&http.Client{Transport: transport, Timeout: apiRequestTimeout, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return errors.New("redirect refused") }}}, closeIdle
}
func (a API) request(ctx context.Context, p Pair, method, path string, body any) (result map[string]any, requestErr error) {
	if recovery := localAgentRecovery(ctx); recovery != nil {
		if err := recovery.checkPair(p); err != nil {
			return nil, err
		}
	}
	// Keep the last second of a finite command budget for durable result commits.
	deadline := time.Now().Add(apiRequestTimeout)
	if end, ok := ctx.Deadline(); ok {
		reserve := time.Second
		if remaining := time.Until(end); remaining < 5*time.Second {
			reserve = remaining / 5
		}
		if end.Add(-reserve).Before(deadline) {
			deadline = end.Add(-reserve)
		}
	}
	requestCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	ctx = requestCtx

	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		if len(b) > 8192 {
			return nil, errors.New("request exceeds limit")
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(p.APIURL, "/")+path, reader)
	if err != nil {
		return nil, errors.New("invalid API request")
	}
	req.Header.Set("Authorization", "Bearer "+p.SendToken)
	req.Header.Set("Content-Type", "application/json")
	traceCtx, trace := traceRequest(req.Context(), method)
	req = req.WithContext(traceCtx)
	defer func() { trace.finish(requestErr) }()
	resp, err := a.Client.Do(req)
	if err != nil {
		return nil, &apiConnectionError{cause: err}
	}
	defer resp.Body.Close()
	trace.response(resp)
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
	responseError := &APIError{Status: resp.StatusCode, Code: "invalid_api_response", RetryAfter: retryAfter}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16385))
	trace.bodyResult(err)
	if err != nil && (errors.Is(err, context.Canceled) || isTimeoutError(err)) {
		if resp.StatusCode >= 400 {
			err = errors.Join(err, responseError)
		}
		return nil, &apiResponseError{cause: err}
	}
	if err != nil || len(b) > 16384 {
		if resp.StatusCode >= 400 {
			return nil, responseError
		}
		return nil, errors.New("invalid API response")
	}
	v := map[string]any{}
	if json.Unmarshal(b, &v) != nil {
		if resp.StatusCode >= 400 {
			return nil, responseError
		}
		return nil, errors.New("invalid API response")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code, _ := v["error"].(string)
		if len(code) > 80 || strings.ContainsAny(code, "\r\n") {
			code = "request_failed"
		}
		return v, &APIError{Status: resp.StatusCode, Code: code, RetryAfter: retryAfter}
	}
	return v, nil
}

// A Pair GET may return its complete terminal state instead of HTTP 410.
// An unrelated document or a generic authentication error cannot retire it.
func confirmedPairRetirement(p Pair, result map[string]any, err error) string {
	var remote *APIError
	if errors.As(err, &remote) && remote.Status == 410 && (remote.Code == "pair_revoked" || remote.Code == "pair_expired") {
		return strings.TrimPrefix(remote.Code, "pair_")
	}
	if err == nil && result["pair_id"] == p.PairID && result["installation_id"] == p.InstallationID {
		if state, _ := result["status"].(string); state == "revoked" || state == "expired" {
			return state
		}
	}
	return ""
}

func activePairResponse(p Pair, result map[string]any, claim bool) bool {
	// Older claims returned only status. Readback always needs the installation.
	id, hasID := result["pair_id"]
	installation, hasInstallation := result["installation_id"]
	return result["status"] == "active" && (!hasID || id == p.PairID) &&
		(claim && !hasInstallation || installation == p.InstallationID)
}

// Pair-scoped reads can be the first place this installation learns that
// archived replies have lost their authority. Commit the same retirement
// marker used by delivery/reconcile before returning the observed result.
func (a API) pairQuery(ctx context.Context, s Store, p Pair, method, path string, body any) (map[string]any, error) {
	result, err := a.request(ctx, p, method, path, body)
	reason := ""
	if err != nil || path == "/v1/pairs/"+p.PairID {
		reason = confirmedPairRetirement(p, result, err)
	}
	if err == nil && result["pair_id"] == p.PairID {
		installation, _ := result["installation_id"].(string)
		if opaqueID.MatchString(installation) && installation != p.InstallationID {
			reason = "installation_replaced"
		}
	}
	if reason != "" {
		if saveErr := s.retirePairIfCurrent(ctx, p.PairID, reason, false, &p); saveErr != nil {
			return result, errors.Join(err, saveErr)
		}
		// The status command consumes its authenticated document to distinguish
		// revoked, expired and installation_changed from a network failure.
		if err == nil && path != "/v1/pairs/"+p.PairID {
			err = errors.New("pair identity retired")
		}
	}
	return result, err
}

func (a API) send(ctx context.Context, p Pair, e Envelope) (map[string]any, error) {
	var v map[string]any
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		v, err = a.request(ctx, p, "POST", "/v1/pairs/"+p.PairID+"/events", e)
		state, _ := v["state"].(string)
		if v["event_id"] == e.EventID && (terminalDelivery(state) || v["outbox_handoff"] == true && (state == "accepted" || state == "sending" || state == "retryable_failed")) {
			return v, nil
		}
		if err == nil {
			return v, nil
		}
		var ae *APIError
		if errors.As(err, &ae) && ae.Status != 429 && ae.Status < 500 {
			return v, err
		}
		if ctx.Err() != nil {
			return v, err
		}
		if attempt == 0 {
			delay := 100 * time.Millisecond
			if ae != nil && ae.RetryAfter > delay {
				delay = ae.RetryAfter
			}
			if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < delay+time.Second {
				return v, err
			}
			select {
			case <-ctx.Done():
				return v, err
			case <-time.After(delay):
			}
		}
	}
	return v, err
}
func setup(ctx context.Context, s Store, a API, in io.Reader) (map[string]any, error) {
	var p SetupPacket
	if err := readFrameContext(ctx, in, &p); err != nil {
		return nil, pairingFailure("setup_frame", "invalid_frame", err)
	}
	if err := p.validate(); err != nil {
		return nil, pairingFailure("setup_frame", "invalid_frame", err)
	}
	id, err := s.installation()
	if err != nil {
		return nil, pairingFailure("installation", "local_config_failed", err)
	}
	if p.InstallationID != id {
		return nil, pairingFailure("installation", "installation_changed", errors.New("installation identity changed"))
	}
	pair := Pair{p, "pending"}
	existing, e := s.pairs()
	if e != nil {
		return nil, pairingFailure("local_save", "local_config_failed", e)
	}
	if old, ok := existing[p.PairID]; ok {
		if old.SetupPacket != p {
			return nil, pairingFailure("local_save", "installation_changed", errors.New("pair identity conflict"))
		}
		pair = old
	}

	if err = s.savePair(ctx, pair); err != nil {
		return nil, pairingFailure("local_save", "local_save_failed", err)
	}
	v, err := a.request(ctx, pair, "POST", "/v1/pairs/"+p.PairID+"/claim", map[string]string{"installation_id": id, "claim_id": p.PairID})
	if err != nil {
		reason := confirmedPairRetirement(pair, v, err)
		if reason == "" {
			// A lost response can leave the original claim active or already cancelled.
			var queryErr error
			v, queryErr = a.request(ctx, pair, "GET", "/v1/pairs/"+p.PairID, nil)
			reason = confirmedPairRetirement(pair, v, queryErr)
			if reason == "" && (queryErr != nil || !activePairResponse(pair, v, false)) {
				return nil, pairingFailure("claim", "unknown", err)
			}
		}
		if reason != "" {
			if retireErr := s.retirePairIfCurrent(ctx, p.PairID, reason, false, &pair); retireErr != nil {
				return nil, pairingFailure("local_save", "local_save_failed", retireErr)
			}
			return nil, pairingFailure("claim", "unknown", err)
		}
	} else if !activePairResponse(pair, v, true) {
		return nil, pairingFailure("claim", "pair_status_failed", errors.New("API has not activated pair"))
	}
	if err = s.transitionPair(ctx, pair, "active"); err != nil {
		return nil, pairingFailure("local_save", "local_save_failed", err)
	}
	pair.Status = "active"
	// Read the durable local value before acknowledging the SSH machine call.
	saved, err := s.pairs()
	if err != nil || saved[p.PairID] != pair {
		return nil, pairingFailure("local_readback", "local_save_failed", errors.New("local pair readback failed"))
	}
	return map[string]any{"v": 1, "pair_id": p.PairID, "installation_id": id, "status": "active", "local_saved": true}, nil
}

// Valid excessively long numeric values saturate at a day: all CLI events expire
// in an hour, so this terminates safely instead of overflowing into an early retry.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if strings.Trim(value, "0123456789") == "" {
		n, e := strconv.ParseUint(value, 10, 64)
		if e != nil || n > 86400 {
			return 24 * time.Hour
		}
		return time.Duration(n) * time.Second
	}
	if date, e := http.ParseTime(value); e == nil && date.After(now) {
		d := date.Sub(now)
		if d > 24*time.Hour {
			return 24 * time.Hour
		}
		return d
	}
	return 0
}
