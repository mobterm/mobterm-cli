package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"
)

func TestUpgradeDownloadProgress(t *testing.T) {
	for _, test := range []struct {
		name  string
		total int64
		want  string
	}{
		{"known", 8, "50%  4 B / 8 B"},
		{"unknown", -1, "4 B  1s"},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var log bytes.Buffer
				caps := terminalCaps{Width: 72, Dynamic: true, Unicode: true}
				p := newUpgradeProgress(&log, func() terminalCaps { return caps }, "auto")
				defer p.finish()
				snapshot := func() string {
					p.mu.Lock()
					defer p.mu.Unlock()
					return log.String()
				}
				p.begin("Downloading package", "Package")
				r, w := io.Pipe()
				client := &http.Client{Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
					context.AfterFunc(req.Context(), func() { r.CloseWithError(req.Context().Err()) })
					return &http.Response{StatusCode: 200, Body: r, ContentLength: test.total}, nil
				})}
				done := make(chan error, 1)
				go func() {
					_, err := download(ctx, client.Transport, "https://github.com/archive", githubAsset, 8, p)
					done <- err
				}()
				if _, err := w.Write([]byte("abcd")); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if got := snapshot(); got != "" {
					t.Fatal("short download flashed progress", got)
				}
				time.Sleep(time.Second)
				synctest.Wait()
				if got := snapshot(); !strings.Contains(got, test.want) || test.total < 0 && strings.Contains(got, "%") {
					t.Fatalf("expected %q in %q", test.want, got)
				}
				// Resize while the reader is blocked. The ticker still redraws
				// a compact frame, which fits without consuming a second row.
				p.mu.Lock()
				caps.Width = 15
				log.Reset()
				p.mu.Unlock()
				time.Sleep(progressInterval)
				synctest.Wait()
				if got := snapshot(); !strings.HasPrefix(got, "\r\x1b[JPackage ") || strings.Contains(got, "\n") {
					t.Fatalf("resize produced %q", got)
				}
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("cancelled download returned %v", err)
				}
				p.finish()
				if !strings.HasSuffix(log.String(), "\r\x1b[K") {
					t.Fatalf("unfinished progress line %q", log.String())
				}
				n := log.Len()
				time.Sleep(time.Second)
				if log.Len() != n {
					t.Fatal("progress continued after finish")
				}
				w.Close()
			})
		})
	}
}

func TestUpgradeProgressPlainAndNever(t *testing.T) {
	for _, mode := range []string{"plain", "never"} {
		var log bytes.Buffer
		caps := func() terminalCaps { return terminalCaps{Width: 80, Dynamic: true} }
		p := newUpgradeProgress(&log, caps, mode)
		p.begin("Downloading checksums", "Checksums")
		p.startBody(32)
		p.Write([]byte("fixture"))
		p.begin("Verifying SHA-256", "SHA-256")
		p.finish()
		if mode == "never" && log.Len() != 0 || mode == "plain" && log.String() != "Downloading checksums\nVerifying SHA-256\n" {
			t.Fatalf("%s output %q", mode, log.String())
		}
		if p.currentStage() != "Verifying SHA-256" {
			t.Fatal("failure stage lost when progress was disabled")
		}
	}
}

func TestUpgradeTransientGetRetry(t *testing.T) {
	for _, test := range []struct {
		name         string
		status       int
		retryAfter   string
		wantAttempts int
		wantSuccess  bool
	}{
		{"dropped connection", 0, "", 2, true},
		{"interrupted package", 200, "", 2, true},
		{"gateway", 502, "", 2, true},
		{"unavailable", 503, "", 2, false},
		{"server cooldown", 503, "60", 1, false},
		{"rate limit", 429, "", 1, false},
		{"forbidden", 403, "", 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				attempts := 0
				start := time.Now()
				transport := releaseTransport(func(req *http.Request) (*http.Response, error) {
					attempts++
					deadline, ok := req.Context().Deadline()
					if !ok || !deadline.Equal(start.Add(30*time.Second)) || req.Method != http.MethodGet {
						t.Fatal("request changed deadline or method")
					}
					body := io.Reader(strings.NewReader("verified"))
					status := 200
					if attempts == 1 || !test.wantSuccess {
						status = test.status
						switch status {
						case 0:
							return nil, io.EOF
						case 200:
							body = io.MultiReader(strings.NewReader("bad"), iotest.ErrReader(io.ErrUnexpectedEOF))
						}
					}
					return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {test.retryAfter}}, Body: io.NopCloser(body), ContentLength: 8}, nil
				})
				p := newUpgradeProgress(io.Discard, func() terminalCaps { return terminalCaps{Width: 80} }, "plain")
				b, err := download(t.Context(), transport, "https://github.com/archive", githubAsset, 8, p)
				if attempts != test.wantAttempts || (err == nil) != test.wantSuccess || test.wantSuccess && (string(b) != "verified" || p.read != 8) {
					t.Fatalf("attempts=%d read=%d result=%q err=%v", attempts, p.read, b, err)
				}
			})
		})
	}
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		defer cancel()
		attempts := 0
		transport := releaseTransport(func(req *http.Request) (*http.Response, error) {
			attempts++
			return nil, io.EOF
		})
		_, err := download(ctx, transport, "https://github.com/archive", githubAsset, 8, nil)
		if attempts != 1 || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("retried after deadline", err)
		}
	})
}

func TestUpgradeRetrySharesRedirectLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		transport := releaseTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 3 {
				return releaseResponse(http.StatusBadGateway, nil), nil
			}
			resp := releaseResponse(http.StatusFound, nil)
			resp.Header.Set("Location", "https://api.github.com/next")
			return resp, nil
		})
		_, err := download(t.Context(), transport, "https://api.github.com/start", githubMetadata, 256, nil)
		if !errors.Is(err, errReleaseSource) || calls != 7 {
			t.Fatalf("requests %d, err %v", calls, err)
		}
	})
}

func TestUpgradePartialResult(t *testing.T) {
	for _, migrate := range []bool{true, false} {
		var out bytes.Buffer
		report := runtimeUpdateReport{InstalledVersion: "v1.2.3"}
		report.displayPartialUpgrade(humanResult{&out, terminalCaps{Width: 200}}, "/test/\x1b[31m/mobterm-cli", migrate, errors.New("runtime_relay_unconfirmed"))
		text := out.String()
		if !strings.Contains(text, "v1.2.3") || strings.Contains(text, "\x1b") ||
			!strings.Contains(text, "runtime_relay_unconfirmed") || !strings.Contains(text, "daemon status") ||
			strings.Contains(text, "Integration updates were skipped") != migrate {
			t.Fatal(text)
		}
	}
}
