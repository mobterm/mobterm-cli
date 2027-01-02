package cli

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"time"
)

type liveReminderKey struct{}

// Only the original hook's asynchronous sender has time to retry these
// reads. A later outbox flush, other prompts and coalesced state keep their
// own budgets. Never retry sealing or delivery as part of a grant read.
func readReminderGrant[T any](ctx context.Context, s Store, api API, p Pair, intent RunIntent, read func(context.Context, Store, API, Pair) (T, error)) (T, error) {
	h := intent.Payload.Interaction
	owner, ok := ctx.Value(liveReminderKey{}).(InteractionRecord)
	if !ok || intent.Kind != "needs_input" || h == nil || h.RequestID != owner.RequestID || owner.Pairs[p.PairID] <= 0 {
		return read(ctx, s, api, p)
	}
	var value T
	err := retryLivePrompt(ctx, h.ExpiresAt, 2*time.Second, func(check context.Context) error {
		current, valid := currentNotificationRequest(s, h, p.PairID)
		if !valid || current.OwnerToken != owner.OwnerToken || current.Pairs[p.PairID] != owner.Pairs[p.PairID] || !interactionCurrentPair(s, p) {
			return errNoticeSuppressed
		}
		var err error
		value, err = read(check, s, api, p)
		return err
	})
	return value, err
}

// Only transport errors and explicit temporary HTTP failures permit a new
// read. A refusal, a changed generation or a malformed grant must fail closed.
func promptRetryAfter(err error) (time.Duration, bool) {
	var remote *APIError
	var read *runtimeReadFailure
	var connection *apiConnectionError
	var body *apiResponseError
	switch {
	case errors.As(err, &remote):
		return remote.RetryAfter, remote.Status == http.StatusRequestTimeout || remote.Status == http.StatusTooManyRequests || remote.Status >= 500
	case errors.As(err, &read):
		return read.after, !read.opaqueAuth
	default:
		return 0, errors.As(err, &connection) || errors.As(err, &body)
	}
}

// Only for live prompt checks or an identical, idempotent notification.
// The caller revalidates ownership on every attempt and performs any native
// dispatch once, outside this loop. Never sleep with the store lock held.
func retryLivePrompt(ctx context.Context, expires int64, window time.Duration, attempt func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, min(time.Until(time.Unix(expires, 0)), 4*window))
	defer cancel()
	end, _ := ctx.Deadline()
	for n := 0; ; n++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		check, done := context.WithTimeout(ctx, window)
		err := attempt(check)
		done()
		if err == nil || n == 2 {
			return err
		}
		after, ok := promptRetryAfter(err)
		delay := max(after, (250*time.Millisecond+rand.N(100*time.Millisecond))<<(2*n))
		if !ok || delay > time.Until(end)-250*time.Millisecond || !sleepRuntime(ctx, delay) {
			return err
		}
	}
}
