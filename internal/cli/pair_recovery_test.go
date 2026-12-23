package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const recoveryOrigin = "https://recovery.example.invalid"

func recoveryAttempt(t *testing.T, s Store, seq int, since int64) Pair {
	t.Helper()
	id, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	p := testPair(id, recoveryOrigin)
	p.Status, p.PairID, p.PendingSince = "pending", fmt.Sprintf("pending_pair_%016d", seq), since
	if err := s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	return p
}

func recoveryPair(t *testing.T, s Store, p Pair) Pair {
	t.Helper()
	pairs, err := s.pairs()
	if err != nil {
		t.Fatal(err)
	}
	return pairs[p.PairID]
}

func pairRecoveryAPI(fn func(*http.Request) (int, map[string]any)) API {
	return API{&http.Client{Transport: releaseTransport(func(r *http.Request) (*http.Response, error) {
		code, result := fn(r)
		if code == 0 {
			return nil, errors.New("offline")
		}
		raw, err := json.Marshal(result)
		if err != nil {
			return nil, err
		}
		headers := http.Header{}
		if code == 429 {
			headers.Set("Retry-After", "120")
		}
		return &http.Response{StatusCode: code, Body: io.NopCloser(bytes.NewReader(raw)), Header: headers}, nil
	})}}
}

func recoveryState(p Pair, state string) map[string]any {
	return map[string]any{"pair_id": p.PairID, "installation_id": p.InstallationID, "status": state}
}

func TestPendingPairLifecycle(t *testing.T) {
	const start int64 = 1800000000
	s := testStore(t)
	p := recoveryAttempt(t, s, 1, 0)
	attempts := 0
	response := 401
	api := pairRecoveryAPI(func(r *http.Request) (int, map[string]any) {
		attempts++
		if r.Method != "GET" || r.URL.String() != p.APIURL+"/v1/pairs/"+p.PairID || r.Header.Get("Authorization") != "Bearer "+p.SendToken {
			t.Fatal("unexpected endpoint or credential")
		}
		if response == 200 {
			return 200, recoveryState(p, "expired")
		}
		return response, map[string]any{"error": "unauthorized"}
	})
	review := func(now int64) Pair {
		checkPendingAt(t.Context(), s, api, recoveryOrigin, "", now, false)
		return recoveryPair(t, s, p)
	}
	if got := review(start); got.PendingSince != start || got.Status != "pending_review" || got.SetupPacket != p.SetupPacket {
		t.Fatal("first observation must retain unknown credentials")
	}
	if got := review(start + pendingQuarantineAge - 1); got.QuarantinedAt != 0 {
		t.Fatal("early quarantine")
	}
	at := start + pendingQuarantineAge
	got := review(at)
	if got.QuarantinedAt != at || got.SetupPacket != p.SetupPacket || !got.pending() {
		t.Fatal("missing quarantine at 24 hours")
	}
	if attempt := review(at + 400); attempt.NextCheckAt != at+400+pendingQuarantineAge {
		t.Fatal("missing daily review")
	}
	prior := attempts
	if review(at+401).PendingSince != start || attempts != prior {
		t.Fatal("unnecessary repeated traffic")
	}
	day7 := start + pendingReviewAge
	if got = review(day7 - 100); got.NextCheckAt != day7 {
		t.Fatal("seventh day review skipped")
	}
	response = 404
	if got = review(day7); got.SetupPacket != p.SetupPacket || got.QuarantinedAt != at || got.NextCheckAt != day7+pendingQuarantineAge {
		t.Fatal("unknown vanished by age")
	}
	response = 200
	if review(day7+pendingQuarantineAge) != (Pair{}) {
		t.Fatal("verified expiry not retired")
	}
	var marks []retiredPair
	if err := s.readJSON("pair-history.json", &marks); err != nil || len(marks) != 1 || marks[0].Status != "expired" {
		t.Fatal("missing retirement marker", err)
	}
	if _, err := s.beginPair(t.Context(), p.SetupPacket); err == nil {
		t.Fatal("late setup revived expired credentials")
	}
}

func TestPendingPairProofAndIsolation(t *testing.T) {
	const now int64 = 1800000000
	for _, test := range []struct {
		name  string
		code  int
		state string
		want  string
	}{
		{"confirmed", 200, "active", "active"}, {"expired", 200, "expired", ""}, {"revoked", 410, "pair_revoked", ""},
		{"still_pending", 200, "pending", "pending_review"}, {"generic_gone", 410, "unknown", "pending_review"},
		{"forbidden", 403, "forbidden", "pending_review"}, {"offline", 0, "", "pending_review"},
		{"wrong_pair", 200, "revoked", "pending_review"}, {"wrong_store", 200, "active", "pending_review"},
		{"wrong_410", 410, "pair_expired", "pending_review"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := testStore(t)
			p := recoveryAttempt(t, s, 1, now-pendingReviewAge)
			active := testPair(p.InstallationID, p.APIURL)
			other := testPair(p.InstallationID, "https://other.invalid")
			other.Status, other.PairID = "pending", randomID()
			foreign := testPair(randomID(), p.APIURL)
			foreign.Status, foreign.PairID = "pending", randomID()
			for _, unrelated := range []Pair{active, other, foreign} {
				if err := s.savePair(t.Context(), unrelated); err != nil {
					t.Fatal(err)
				}
			}
			calls := 0
			api := pairRecoveryAPI(func(r *http.Request) (int, map[string]any) {
				calls++
				if r.URL.String() != p.APIURL+"/v1/pairs/"+p.PairID {
					t.Fatal("wrong scope")
				}
				if test.name == "wrong_410" {
					return 410, map[string]any{"error": test.state, "installation_id": foreign.InstallationID}
				}
				if test.code != 200 {
					return test.code, map[string]any{"error": test.state}
				}
				body := recoveryState(p, test.state)
				if test.name == "wrong_pair" {
					body["pair_id"] = other.PairID
				}
				if test.name == "wrong_store" {
					body["installation_id"] = foreign.InstallationID
				}
				return 200, body
			})
			checkPendingAt(t.Context(), s, api, p.APIURL, "", now, false)
			got := recoveryPair(t, s, p)
			if calls != 1 || got.Status != test.want || test.want != "" && got.SetupPacket != p.SetupPacket {
				t.Fatal("unexpected recovery", calls, got.Status)
			}
			if test.want == "active" && got != (Pair{SetupPacket: p.SetupPacket, Status: "active"}) {
				t.Fatal("active credentials retained a review deadline")
			}
			for _, unrelated := range []Pair{active, other, foreign} {
				if recoveryPair(t, s, unrelated) != unrelated {
					t.Fatal("another installation, origin or active Pair changed")
				}
			}
		})
	}
}

func TestPendingPairInterruptedRetirement(t *testing.T) {
	for _, mode := range []string{"confirmed", "unscoped", "other", "unknown", "active"} {
		t.Run(mode, func(t *testing.T) {
			s := testStore(t)
			p := recoveryAttempt(t, s, 1, 100)
			h := retiredPair{PairRef: digest(p.PairID), Status: "abandoned", OriginRef: digest(p.APIURL), InstallationRef: digest(p.InstallationID), RetiredAt: 110}
			switch mode {
			case "unscoped":
				h.InstallationRef = ""
			case "other":
				h.OriginRef = digest("https://other.invalid")
			case "unknown":
				h.Status = "pending"
			case "active":
				p.Status, p.PendingSince = "active", 0
				if err := s.savePair(t.Context(), p); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.writeJSON("pair-history.json", []retiredPair{h}); err != nil {
				t.Fatal(err)
			}
			api := pairRecoveryAPI(func(*http.Request) (int, map[string]any) {
				t.Fatal("sent a retired credential")
				return 0, nil
			})
			checkPendingAt(t.Context(), s, api, p.APIURL, "", 120, false)
			want := p
			if mode == "confirmed" {
				want = Pair{}
			}
			if recoveryPair(t, s, p) != want {
				t.Fatal("retirement crossed its scope")
			}
			if _, err := s.beginPair(t.Context(), p.SetupPacket); err == nil {
				t.Fatal("marker failed to block late setup")
			}
		})
	}
}

func TestPendingPairTerminalStatus(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, scoped := range []bool{true, false} {
		for _, code := range []int{200, 410} {
			s := testStore(t)
			p := recoveryAttempt(t, s, 1, 100)
			api := pairRecoveryAPI(func(*http.Request) (int, map[string]any) {
				if code == 410 {
					return code, map[string]any{"error": "pair_expired"}
				}
				return code, recoveryState(p, "expired")
			})
			var row map[string]any
			if scoped {
				row, _ = status(t.Context(), s, api, p.PairID, false)
			} else {
				rows, _ := allPairStatus(t.Context(), s, api, p.InstallationID, map[string]Pair{p.PairID: p})
				row = rows[0]
			}
			if row["status"] != "expired" || row["local_saved"] != false || row["action"] != nil || row["local_status"] != nil || row["pending_since"] != nil {
				t.Fatal("stale action after retirement", scoped, code)
			}
		}
	}
}

func TestPendingPairSetupAtLimit(t *testing.T) {
	s := testStore(t)
	now := time.Now().Unix()
	first := recoveryAttempt(t, s, 0, now-100)
	for i := 1; i < 32; i++ {
		recoveryAttempt(t, s, i, now)
	}
	current := testPair(first.InstallationID, first.APIURL)
	api := pairRecoveryAPI(func(r *http.Request) (int, map[string]any) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/pairs/"+current.PairID+"/claim":
			return 200, recoveryState(current, "active")
		case r.URL.Path == "/v1/pairs/"+first.PairID:
			return 410, map[string]any{"error": "pair_expired"}
		default:
			return 404, nil
		}
	})
	_, err := setup(t.Context(), s, api, bytes.NewReader(framed(current.SetupPacket)))
	pairs, readErr := s.pairs()
	if err != nil || readErr != nil || len(pairs) != 32 || pairs[current.PairID] != current || pairs[first.PairID] != (Pair{}) {
		t.Fatal("new claim failed despite confirmed expiry", err, readErr)
	}
}

func TestPendingPairBoundedRecoveryAndCapacity(t *testing.T) {
	const now int64 = 1800000000
	s := testStore(t)
	var first Pair
	for i := 0; i < 32; i++ {
		p := recoveryAttempt(t, s, i, now-pendingQuarantineAge)
		if i == 0 {
			first = p
		}
	}
	seen := map[string]int{}
	api := pairRecoveryAPI(func(r *http.Request) (int, map[string]any) {
		seen[filepath.Base(r.URL.Path)]++
		return 401, map[string]any{"error": "unauthorized"}
	})
	for n := 1; n <= 4; n++ {
		checkPendingAt(t.Context(), s, api, first.APIURL, "", now, false)
		if len(seen) != n*maxPendingChecks {
			t.Fatal("unbounded or starved batch", n, len(seen))
		}
	}
	if recoveryPair(t, s, first).QuarantinedAt != now {
		t.Fatal("not isolated")
	}
	for i := 32; i < 64; i++ {
		recoveryAttempt(t, s, i, now)
	}
	overflow := testPair(first.InstallationID, first.APIURL)
	overflow.Status = "pending"
	if err := s.savePair(t.Context(), overflow); !errors.Is(err, errPendingPairLimit) {
		t.Fatal("pending capacity lost", err)
	}
	if err := s.retirePair(t.Context(), first.PairID, "abandoned", true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.beginPair(t.Context(), first.SetupPacket); err == nil {
		t.Fatal("abandoned entry returned")
	}
}

func TestPendingPairLateReview(t *testing.T) {
	for _, mode := range []string{"abandon", "activated", "cancelled", "replaced", "backoff"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := testStore(t)
			p := recoveryAttempt(t, s, 1, 100)
			calls := 0
			api := pairRecoveryAPI(func(_ *http.Request) (int, map[string]any) {
				calls++
				// All these writes need the same Store lock as recovery.
				switch mode {
				case "abandon":
					if err := s.retirePair(ctx, p.PairID, "abandoned", true); err != nil {
						t.Fatal(err)
					}
				case "activated":
					if err := s.transitionPair(ctx, p, "active"); err != nil {
						t.Fatal(err)
					}
					return 200, recoveryState(p, "revoked")
				case "cancelled":
					cancel()
				case "replaced":
					if err := s.writeJSON("installation.json", storedInstallation{V: 1, ID: randomID()}); err != nil {
						t.Fatal(err)
					}
				case "backoff":
					return 429, map[string]any{"error": "rate_limited"}
				}
				return 200, recoveryState(p, "active")
			})
			checkPendingAt(ctx, s, api, p.APIURL, "", 101, false)
			got := recoveryPair(t, s, p)
			switch mode {
			case "abandon":
				if got != (Pair{}) {
					t.Fatal("late response revived Pair")
				}
			case "activated":
				if got.Status != "active" {
					t.Fatal("late response retired active Pair")
				}
			case "backoff":
				checkPendingAt(ctx, s, api, p.APIURL, "", 220, true)
				if calls != 1 || got.NextCheckAt < 221 || got.NextCheckAt != got.RetryNotBefore {
					t.Fatal("ignored Retry-After", calls)
				}
			default:
				if got != p {
					t.Fatal("superseded request committed")
				}
			}
		})
	}
}

func TestPendingPairSetupAndScopedReadback(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	s := testStore(t)
	first := recoveryAttempt(t, s, 1, time.Now().Unix())
	current := testPair(first.InstallationID, first.APIURL)
	counts := map[string]int{}
	api := pairRecoveryAPI(func(r *http.Request) (int, map[string]any) {
		counts[r.Method]++
		if r.Method == http.MethodPost && r.URL.Path == "/v1/pairs/"+current.PairID+"/claim" {
			saved := recoveryPair(t, s, current)
			if !saved.pending() || saved.PendingSince <= 0 {
				t.Fatal("claim preceded durable attempt")
			}
			// Simulate a competing daemon which observed the successful claim.
			if err := s.transitionPair(t.Context(), saved, "active"); err != nil {
				t.Fatal(err)
			}
			return 200, recoveryState(current, "active")
		}
		if r.Method == http.MethodGet && r.URL.Path == "/v1/pairs/"+first.PairID {
			return 200, recoveryState(first, "revoked")
		}
		t.Fatal("unexpected request")
		return 0, nil
	})
	result, err := setup(t.Context(), s, api, bytes.NewReader(framed(current.SetupPacket)))
	if err != nil || result["local_saved"] != true || counts["POST"] != 1 || counts["GET"] != 1 ||
		recoveryPair(t, s, current) != current || recoveryPair(t, s, first) != (Pair{}) {
		t.Fatal("post-claim recovery failed", err, counts)
	}
	p := recoveryAttempt(t, s, 2, 100)
	checkPendingAt(t.Context(), s, pairRecoveryAPI(func(*http.Request) (int, map[string]any) { return 404, nil }), p.APIURL, "", 100+pendingReviewAge, false)
	quarantined := recoveryPair(t, s, p)
	list, err := allPairStatus(t.Context(), s, pairRecoveryAPI(func(*http.Request) (int, map[string]any) {
		t.Fatal("global query contacted quarantined Pair")
		return 0, nil
	}), p.InstallationID, map[string]Pair{p.PairID: quarantined})
	if err != nil || len(list) != 1 || list[0]["quarantined_at"] == nil || list[0]["action"] != "reconcile_or_abandon_pending" {
		t.Fatal("isolated attempt not visible", err)
	}
	output, _ := json.Marshal(list)
	if strings.Contains(string(output), p.SendToken) || strings.Contains(string(output), p.EncryptionKey) {
		t.Fatal("credential leaked in diagnostics")
	}
	result, err = status(t.Context(), s, pairRecoveryAPI(func(*http.Request) (int, map[string]any) { return 200, recoveryState(p, "active") }), p.PairID, false)
	if err != nil || result["local_status"] != "active" || result["action"] != nil || recoveryPair(t, s, p).Status != "active" {
		t.Fatal("authenticated status did not finish setup", err)
	}
	info, err := os.Stat(filepath.Join(s.Dir, "pairs.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("credential permissions", err)
	}
}
