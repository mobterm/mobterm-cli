package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSendDailyRetryAfterExitsWithinCommandBudget(t *testing.T) {
	var calls atomic.Int32
	s := testStore(t)
	id, _ := s.installation()
	var e Envelope
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var got Envelope
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil || got != e {
			t.Error("request changed envelope", err)
		}
		w.Header().Set("Retry-After", "86400")
		w.WriteHeader(http.StatusTooManyRequests)
		printJSON(w, map[string]string{"error": "notification_global_daily_limit"})
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p := testPair(id, server.URL)
	if err := s.savePair(ctx, p); err != nil {
		t.Fatal(err)
	}
	d, err := enqueueDelivery(ctx, s, p, "test", randomID(), Locator{V: 1, InstallationID: id, Backend: "test"}, "")
	if err != nil {
		t.Fatal(err)
	}
	e = *d.Envelope
	started := time.Now()
	result, err := deliverOne(ctx, s, API{server.Client()}, d)
	if err != nil || result["error"] != "retry_after_expiry" || result["state"] != "permanent_failed" {
		t.Fatal("outbox retained a retry beyond expiry", result, err)
	}
	if calls.Load() != 1 {
		t.Fatal("daily limit retried", calls.Load())
	}
	if time.Since(started) > time.Second {
		t.Fatal("waited despite next-day retry")
	}
}
