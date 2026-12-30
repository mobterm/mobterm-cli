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

func newDiagnosticAPI(s Store) API {
	api := newAPI()
	api.Client.Transport = endpointTransport{store: s, base: api.Client.Transport, readOnly: true}
	return api
}

func (s Store) api() API {
	api := newAPI()
	api.Client.Transport = endpointTransport{store: s, base: api.Client.Transport, standalone: true}
	return api
}

func (s Store) ownedAPI() (API, func()) {
	api, release := newOwnedAPI()
	api.Client.Transport = endpointTransport{store: s, base: api.Client.Transport}
	return api, release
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
	decode := json.Unmarshal
	if ctx.Value(pairRecoveryKey{}) != nil {
		// Reject ambiguous documents before unattended retirement.
		decode = interactionJSON
	}
	if decode(b, &v) != nil {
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
		if id, ok := result["pair_id"]; ok && id != p.PairID {
			return ""
		}
		if id, ok := result["installation_id"]; ok && id != p.InstallationID {
			return ""
		}
		return strings.TrimPrefix(remote.Code, "pair_")
	}
	if err == nil && result["pair_id"] == p.PairID && result["installation_id"] == p.InstallationID {
		if state, _ := result["status"].(string); state == "revoked" || state == "expired" {
			return state
		}
	}
	return ""
}

func activePairResponse(p Pair, result map[string]any) bool {
	return result["status"] == "active" && result["pair_id"] == p.PairID && result["installation_id"] == p.InstallationID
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
	if err == nil && !p.pending() && result["pair_id"] == p.PairID {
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
	// If every pending slot is occupied, first give confirmed expirations
	// a chance to release one. Do not spend the claim budget on old attempts.
	recoverOthers := func() {
		review, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		checkPendingAt(review, s, a, p.APIURL, p.PairID, time.Now().Unix(), true)
	}
	pair, err := s.beginPair(ctx, p)
	if errors.Is(err, errPendingPairLimit) {
		recoverOthers()
		pair, err = s.beginPair(ctx, p)
	}
	if err != nil {
		if errors.Is(err, errPairIdentityChanged) {
			return nil, pairingFailure("local_save", "installation_changed", err)
		}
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
			if reason == "" && (queryErr != nil || !activePairResponse(pair, v)) {
				return nil, pairingFailure("claim", "unknown", err)
			}
		}
		if reason != "" {
			if retireErr := s.retirePairIfCurrent(ctx, p.PairID, reason, false, &pair); retireErr != nil {
				return nil, pairingFailure("local_save", "local_save_failed", retireErr)
			}
			return nil, pairingFailure("claim", "unknown", err)
		}
	} else if !activePairResponse(pair, v) {
		return nil, pairingFailure("claim", "pair_status_failed", errors.New("API has not activated pair"))
	}
	if err = s.transitionPair(ctx, pair, "active"); err != nil {
		return nil, pairingFailure("local_save", "local_save_failed", err)
	}
	pair = Pair{SetupPacket: p, Status: "active"}
	// The server may now have retired older attempts for the same device.
	recoverOthers()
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
