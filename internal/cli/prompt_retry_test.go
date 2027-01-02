package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Fail only the fresh grant GET after the signed answer is on disk. Both
// native protocols must keep that original decision until one dispatch.
func interruptPromptCheck(t *testing.T, api API, s Store, kind string, revoke bool) API {
	t.Helper()
	var calls atomic.Int32
	t.Cleanup(func() {
		want := int32(2)
		if revoke {
			want = 1
		}
		if calls.Load() != want {
			t.Errorf("expected %d grant checks after recording, got %d", want, calls.Load())
		}
	})
	path := "/capabilities"
	if kind == "interaction" {
		path = "/interaction-capabilities"
	}
	return API{&http.Client{Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method == "GET" && strings.HasSuffix(req.URL.Path, path) {
			files, _ := filepath.Glob(filepath.Join(s.Dir, kind+"-*.json"))
			for _, name := range files {
				raw, _ := os.ReadFile(name)
				var record struct{ State string }
				if json.Unmarshal(raw, &record) == nil && record.State == "decision_recorded" && calls.Add(1) == 1 {
					if revoke {
						if err := s.writeJSON("approval-policy-v2.json", map[string]map[string]int64{}); err != nil {
							t.Error(err)
						}
					}
					return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader(`{"error":"unavailable"}`))}, nil
				}
			}
		}
		return api.Client.Transport.RoundTrip(req)
	})}}
}

func TestPromptRetryLimits(t *testing.T) {
	for _, failure := range []error{
		&APIError{Status: 403},
		&APIError{Status: 429, RetryAfter: time.Hour},
		&runtimeReadFailure{opaqueAuth: true},
		errors.New("interaction_disabled"),
		errors.New("runtime_cloud_grant_unconfirmed"),
	} {
		calls := 0
		err := retryLivePrompt(t.Context(), time.Now().Unix()+30, time.Second, func(context.Context) error {
			calls++
			return failure
		})
		if err != failure || calls != 1 {
			t.Errorf("retried a refusal or excessive delay: %v, calls %d", failure, calls)
		}
	}
	if err := retryLivePrompt(t.Context(), time.Now().Unix(), time.Second, func(context.Context) error {
		t.Fatal("expired prompt attempted")
		return nil
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	calls := 0
	refused := &APIError{Status: 410}
	err := retryLivePrompt(t.Context(), time.Now().Unix()+30, time.Second, func(context.Context) error {
		calls++
		if calls == 1 {
			return &runtimeReadFailure{code: "runtime_api_unavailable"}
		}
		return refused
	})
	if calls != 2 || err != refused {
		t.Fatal("ignored revocation on recovery")
	}
}
