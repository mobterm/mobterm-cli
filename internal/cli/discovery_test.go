package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func discoveryEnvironment(t *testing.T) (Store, string) {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("HOME", root)
	t.Setenv("MOBTERM_CONFIG_DIR", filepath.Join(root, "mobterm"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "claude"))
	t.Setenv("OPENCODE_CONFIG_DIR", filepath.Join(root, "opencode"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(root, "pi"))
	t.Setenv("PI_PACKAGE_DIR", "")
	for agent, policy := range agentCompatibilities {
		// User configuration writes made by --version remain in the temporary HOME.
		script := "#!/bin/sh\n[ \"$1\" = --version ] || exit 1\nprintf 'probe\\n' >> " + shellQuote(filepath.Join(root, agent+".probes")) + "\nprintf 'native migration' > \"$HOME/migration\"\nprintf '%s\\n' " + shellQuote(agentOutput(agent, policy.reference)) + "\n"
		if err := os.WriteFile(filepath.Join(bin, policy.launcher()), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	s, err := defaultStore()
	if err != nil {
		t.Fatal(err)
	}
	return s, bin
}

func TestAgentDiscoveryContractAndNoInitialization(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	temporary := t.TempDir()
	t.Setenv("TMPDIR", temporary)
	var out, diag bytes.Buffer
	if code := run([]string{"status", "--agents-json"}, strings.NewReader(""), &out, &diag); code != 0 || diag.Len() != 0 {
		t.Fatalf("discovery failed: %d %s", code, diag.String())
	}
	if out.Len() > 16384 {
		t.Fatal("unbounded response")
	}
	if _, err := os.Lstat(s.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("discovery initialized persistent state", err)
	}
	if _, err := os.Lstat(filepath.Join(os.Getenv("HOME"), "migration")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("probe changed real HOME", err)
	}
	entries, err := os.ReadDir(temporary)
	if err != nil || len(entries) != 0 {
		t.Fatal("probe temporary directories were not removed", err)
	}
	var actual map[string]any
	if json.Unmarshal(out.Bytes(), &actual) != nil {
		t.Fatal("invalid JSON")
	}
	for agent := range agentCompatibilities {
		probes, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), agent+".probes"))
		if err != nil || string(probes) != "probe\n" {
			t.Fatal("agent must be probed exactly once", agent, err)
		}
	}
	// This exact fixture is also consumed by the App parser tests.
	fixture, err := os.ReadFile(testdataDir + "/agents-discovery-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	var expected map[string]any
	if json.Unmarshal(fixture, &expected) != nil {
		t.Fatal("invalid shared fixture")
	}
	actual["version"], actual["commit"] = "dev", "unknown"
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("discovery contract drift:\n%s", out.String())
	}
}

func TestAgentDiscoveryDoesNotReadPairsOrOutboxOrRequestAPI(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	if err := os.Mkdir(s.Dir, 0700); err != nil {
		t.Fatal(err)
	}
	// The original status would reject this identity and cannot safely decode
	// these unrelated files. Discovery must not depend on any of them.
	files := map[string][]byte{}
	for _, name := range []string{"installation.json", "pairs.json", "events.json", "outbox"} {
		files[name] = []byte("not JSON; preserve user data")
		if err := os.WriteFile(filepath.Join(s.Dir, name), files[name], 0600); err != nil {
			t.Fatal(err)
		}
	}
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	requests := 0
	http.DefaultTransport = releaseTransport(func(*http.Request) (*http.Response, error) {
		requests++
		return nil, errors.New("unexpected API request")
	})
	var out, diag bytes.Buffer
	if run([]string{"status", "--agents-json"}, strings.NewReader(""), &out, &diag) != 0 {
		t.Fatal(diag.String())
	}
	if requests != 0 {
		t.Fatal("discovery accessed notification API")
	}
	entries, err := os.ReadDir(s.Dir)
	if err != nil || len(entries) != len(files) {
		t.Fatal("discovery created state files", err)
	}
	for name, before := range files {
		after, err := os.ReadFile(filepath.Join(s.Dir, name))
		if err != nil || !bytes.Equal(before, after) {
			t.Fatal("discovery modified unrelated state", name, err)
		}
	}
}

func TestAgentDiscoveryRejectsMixedFlagsBeforeSideEffects(t *testing.T) {
	for _, args := range [][]string{
		{"--agents-json", "--json"}, {"--json", "--agents-json"}, {"--agents-json", "--installation-json"},
		{"--agents-json", "--pair", "pair"}, {"--agents-json", "--pair="}, {"--agents-json", "--json=false"},
		{"--agents-json", "--agents-json"}, {"--agents-json=false"}, {"--agents-json", "extra"}, {"--agents-json", "--unknown"},
		{"--json", "--json"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			s, _ := discoveryEnvironment(t)
			var out, diag bytes.Buffer
			if run(append([]string{"status"}, args...), strings.NewReader(""), &out, &diag) == 0 {
				t.Fatal("invalid arguments accepted")
			}
			if _, err := os.Lstat(s.Dir); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("invalid arguments initialized state")
			}
			for agent := range agentCompatibilities {
				if _, err := os.Lstat(filepath.Join(os.Getenv("HOME"), agent+".probes")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("invalid arguments probed agent")
				}
			}
		})
	}
}

func TestAgentDiscoveryMixedResults(t *testing.T) {
	s, bin := discoveryEnvironment(t)
	if err := os.Remove(filepath.Join(bin, "claude")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte("#!/bin/sh\nprintf 'opencode v1.0.0\\n'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "pi"), []byte("#!/bin/sh\nexit 7\n"), 0700); err != nil {
		t.Fatal(err)
	}
	result, err := discoverAgents(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	capabilities := result["capabilities"].(map[string]any)
	for agent, expected := range map[string]probeStatus{"codex": probeOK, "claude": probeNotFound, "opencode": probeOK, "pi": probeFailed} {
		capability := capabilities[agent].(map[string]any)
		if capability["probe_status"] != expected {
			t.Fatal(agent, capability)
		}
	}
	if capabilities["codex"].(map[string]any)["supported"] != true || capabilities["opencode"].(map[string]any)["version_rejection"] != "below_minimum" {
		t.Fatal("version policy changed")
	}
	health := result["health"].(map[string]agentHealth)
	if health["claude"].State != "not_installed" || health["pi"].State != "unknown" || health["opencode"].State != "unsupported" {
		t.Fatal("runtime failure misclassified", health)
	}
	for _, h := range health {
		if h.ConfigurationState != "not_configured" || h.Loaded != "unknown" {
			t.Fatal("runtime overwrote configuration", h)
		}
	}
}

func TestAgentDiscoveryStandaloneCodexWithoutLoginPath(t *testing.T) {
	s, bin := discoveryEnvironment(t)
	ctx := context.Background()
	home := os.Getenv("HOME")
	primary := filepath.Join(bin, "codex")
	launcher := filepath.Join(home, ".local", "bin", "codex")
	target := filepath.Join(home, ".codex", "packages", "standalone", "releases", "fixture", "bin", "codex")
	for _, path := range []string{launcher, target} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(primary, target); err != nil {
		t.Fatal(err)
	}
	before := watchAgentDigest(s, "codex")
	if err := os.Symlink(target, launcher); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	doctor := doctorAgentChecks(s, exe, doctorOptions{Agent: "codex", Offline: true})
	if watchAgentDigest(s, "codex") == before || doctor[0].Run(ctx).Status != "pass" {
		t.Fatal("offline inspection missed the new launcher")
	}
	if _, err := os.Stat(filepath.Join(home, "codex.probes")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("offline inspection executed the launcher")
	}
	if err := changeHooks(ctx, s, "codex", "install", "", exe, true); err != nil {
		t.Fatal(err)
	}
	if a := runReconcileTest(t, true, 0).Agents[0]; a.Status != "current" || a.ActualVersion != agentOutput("codex", agentCompatibilities["codex"].reference) {
		t.Fatal("upgrade missed the installed Agent", a)
	}
	snapshot, err := discoverAgents(ctx, s)
	if err != nil || snapshot["capabilities"].(map[string]any)["codex"].(map[string]any)["supported"] != true {
		t.Fatal("discovery missed the installed Agent", err)
	}
	if _, err := os.Stat(filepath.Join(home, "migration")); !errors.Is(err, os.ErrNotExist) || os.Getenv("PATH") != bin {
		t.Fatal("probe changed user state")
	}

	writeLayoutFile(t, primary, []byte("#!/bin/sh\necho 'codex-cli 0.1.0'\n"), 0600)
	if got := probeAgent(ctx, "codex"); got.status != probeFailed {
		t.Fatal("unusable PATH entry was hidden", got)
	}
	if err := os.Chmod(primary, 0700); err != nil {
		t.Fatal(err)
	}
	if got := probeAgent(ctx, "codex"); got.reason != "below_minimum" {
		t.Fatal("unsupported PATH selection was hidden", got)
	}
}

func TestAgentDiscoveryRejectsUnsafeCodexFallback(t *testing.T) {
	_, bin := discoveryEnvironment(t)
	t.Setenv("PATH", t.TempDir())
	ctx := context.Background()
	launcher := filepath.Join(os.Getenv("HOME"), ".local", "bin", "codex")
	if err := os.MkdirAll(filepath.Dir(launcher), 0700); err != nil {
		t.Fatal(err)
	}
	if got := probeAgent(ctx, "codex"); got.status != probeNotFound {
		t.Fatal("missing launcher misclassified", got)
	}
	outside := filepath.Join(t.TempDir(), "codex")
	writeLayoutFile(t, outside, []byte("#!/bin/sh\necho 'codex-cli 9.0.0'\n"), 0700)
	writable := filepath.Join(bin, "codex")
	if err := os.Chmod(writable, 0770); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{"dangling": "missing", "outside home": outside, "group writable": writable} {
		t.Run(name, func(t *testing.T) {
			if err := os.Symlink(target, launcher); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(launcher)
			if got := probeAgent(ctx, "codex"); got.status != probeFailed {
				t.Fatal("unusable launcher misclassified", got)
			}
		})
	}
}

func TestAgentDiscoveryOpenCodeAlternateCommand(t *testing.T) {
	s, bin := discoveryEnvironment(t)
	primary, alternate := filepath.Join(bin, "opencode"), filepath.Join(bin, "opencode2")
	if err := os.Rename(primary, alternate); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	watchAgentDigest(s, "opencode")
	doctor := doctorAgentChecks(s, exe, doctorOptions{Agent: "opencode", Offline: true})
	if result := doctor[0].Run(ctx); result.Status != "pass" {
		t.Fatal("offline discovery missed the V2 command", result)
	}
	marker := filepath.Join(os.Getenv("HOME"), "opencode.probes")
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("Runtime watcher or offline Doctor executed the launcher")
	}
	if err := changeHooks(ctx, s, "opencode", "install", "", exe, true); err != nil {
		t.Fatal(err)
	}
	report := runReconcileTest(t, true, 0)
	if a := report.Agents[2]; a.Agent != "opencode" || a.Status != "current" ||
		a.ActualVersion != agentOutput(a.Agent, agentCompatibilities[a.Agent].reference) {
		t.Fatal("upgrade missed V2 installation", a)
	}
	snapshot, err := discoverAgents(ctx, s)
	if err != nil || snapshot["health"].(map[string]agentHealth)["opencode"].State != "complete" {
		t.Fatal("discovery mismatch", err)
	}
	before := watchAgentDigest(s, "opencode")
	previous, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(alternate, []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if watchAgentDigest(s, "opencode") == before {
		t.Fatal("Runtime missed an updated V2 launcher")
	}
	// An unusable primary must remain visible even with a supported alias.
	if err := os.WriteFile(alternate, []byte("#!/bin/sh\nprintf probe >> "+shellQuote(marker)+"\necho 'opencode v2.6.6'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(primary, []byte("#!/bin/sh\necho 'opencode v1.0.0'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := probeAgent(ctx, "opencode"); got.status != probeFailed || doctor[0].Run(ctx).Reason != "probe_failed" {
		t.Fatal("non-executable primary was hidden", got)
	}
	if err := os.Chmod(primary, 0700); err != nil {
		t.Fatal(err)
	}
	if got := probeAgent(ctx, "opencode"); got.reason != "below_minimum" {
		t.Fatal("incompatible primary was hidden", got)
	}
	if err := os.Remove(primary); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("missing", primary); err != nil {
		t.Fatal(err)
	}
	if got := probeAgent(ctx, "opencode"); got.status != probeFailed {
		t.Fatal("dangling primary symlink was hidden", got)
	}
	if now, err := os.ReadFile(marker); err != nil || !bytes.Equal(now, previous) {
		t.Fatal("unexpected alternate probe", err)
	}
	if err := os.Remove(alternate); err != nil {
		t.Fatal(err)
	}
	broken := watchAgentDigest(s, "opencode")
	if err := os.Remove(primary); err != nil {
		t.Fatal(err)
	}
	if watchAgentDigest(s, "opencode") == broken || probeAgent(ctx, "opencode").status != probeNotFound {
		t.Fatal("Runtime missed the transition from a broken launcher to an absent one")
	}
}

func TestAgentWatchPiPackageSelection(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	pkg := t.TempDir()
	t.Setenv("PI_PACKAGE_DIR", pkg)
	before, other := watchAgentDigest(s, "pi"), watchAgentDigest(s, "codex")
	if err := os.WriteFile(filepath.Join(pkg, "package.json"), []byte(`{"version":"1.10.0"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if watchAgentDigest(s, "pi") == before || watchAgentDigest(s, "codex") != other {
		t.Fatal("package metadata did not invalidate only Pi")
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("HOME"), "pi.probes")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("Runtime probed Pi in the background")
	}
}

func TestAgentProbeTypedFailures(t *testing.T) {
	for _, kind := range []string{"missing", "permission", "node", "execution", "pi_package", "timeout", "cancelled", "unknown_output", "prerelease"} {
		t.Run(kind, func(t *testing.T) {
			_, bin := discoveryEnvironment(t)
			agent := "codex"
			expected := probeFailed
			ctx := context.Background()
			var cancel context.CancelFunc
			switch kind {
			case "missing":
				os.Remove(filepath.Join(bin, agent))
				expected = probeNotFound
			case "permission":
				os.Chmod(filepath.Join(bin, agent), 0600)
			case "node":
				os.WriteFile(filepath.Join(bin, agent), []byte("#!/usr/bin/env node\n"), 0700)
			case "execution":
				os.WriteFile(filepath.Join(bin, agent), []byte("#!/bin/sh\nexit 7\n"), 0700)
			case "pi_package":
				agent = "pi"
				t.Setenv("PI_PACKAGE_DIR", "file://remote.invalid/path")
			case "timeout":
				ctx, cancel = context.WithDeadline(ctx, time.Now().Add(-time.Second))
				expected = probeTimeout
			case "cancelled":
				ctx, cancel = context.WithCancel(ctx)
				cancel()
				expected = probeCancelled
			case "unknown_output":
				os.WriteFile(filepath.Join(bin, agent), []byte("#!/bin/sh\nprintf 'unknown version\\n'\n"), 0700)
				expected = probeOK
			case "prerelease":
				os.WriteFile(filepath.Join(bin, agent), []byte("#!/bin/sh\nprintf 'codex-cli 0.100.0-beta\\n'\n"), 0700)
				expected = probeOK
			}
			if cancel != nil {
				defer cancel()
			}
			probe := probeAgent(ctx, agent)
			if probe.status != expected || probe.reason == "" {
				t.Fatalf("%s classified as %#v", kind, probe)
			}
		})
	}
}

func TestAgentDiscoveryCancellationDoesNotPublishSnapshot(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := discoverAgents(ctx, s)
	if !errors.Is(err, context.Canceled) || result != nil {
		t.Fatal("cancelled discovery published a snapshot")
	}
}

func TestAgentDiscoveryKeepsInstalledConfigurationWithoutRuntime(t *testing.T) {
	s, bin := discoveryEnvironment(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := changeHooks(context.Background(), s, "codex", "install", "", exe, false); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(bin, "codex")); err != nil {
		t.Fatal(err)
	}
	result, err := discoverAgents(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	health := result["health"].(map[string]agentHealth)["codex"]
	if health.State != "not_installed" || health.ConfigurationState != "complete" || !result["hooks"].(map[string]bool)["codex"] {
		t.Fatal("missing runtime erased installed integration", health)
	}
	if err := changeHooks(context.Background(), s, "codex", "uninstall", "", exe, true); err != nil {
		t.Fatal("missing runtime prevented removal", err)
	}
}

func TestAgentDiscoveryLocalTimeoutRetainsOtherAgents(t *testing.T) {
	if testing.Short() {
		t.Skip("exercises the real 20-second per-Agent deadline")
	}
	s, bin := discoveryEnvironment(t)
	// Exercise the real per-Agent budget, independently of the overall context.
	if err := os.WriteFile(filepath.Join(bin, "pi"), []byte("#!/bin/sh\nexec /bin/sleep 30\n"), 0700); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	result, err := discoverAgents(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	capabilities := result["capabilities"].(map[string]any)
	if capabilities["pi"].(map[string]any)["probe_status"] != probeTimeout || capabilities["codex"].(map[string]any)["supported"] != true {
		t.Fatal("one timeout swallowed successful probes")
	}
	if elapsed := time.Since(started); elapsed < 20*time.Second || elapsed > 24*time.Second {
		t.Fatalf("probe duration %s outside the 20-second budget and bounded cleanup", elapsed)
	}
}

func TestSlowAgentProbeCommandBudgets(t *testing.T) {
	if testing.Short() {
		t.Skip("exercises install and discovery beyond their former command budgets")
	}
	for _, command := range []string{"install", "discovery"} {
		t.Run(command, func(t *testing.T) {
			_, bin := discoveryEnvironment(t)
			// Exceed both the former five-second probe and ten-second command
			// deadlines while leaving headroom within the new probe budget.
			script := "#!/bin/sh\n/bin/sleep 12\nprintf '2.1.326 (Claude Code)\\n'\n"
			if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			args := []string{"hooks", "install", "--agent", "claude", "--json"}
			if command == "discovery" {
				args = []string{"status", "--agents-json"}
			}
			var out, diag bytes.Buffer
			if code := run(args, strings.NewReader(""), &out, &diag); code != 0 {
				t.Fatalf("slow Agent command failed: %d %s", code, diag.String())
			}
			var result map[string]any
			if err := json.Unmarshal(out.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if command == "install" {
				if result["ok"] != true {
					t.Fatal("slow Agent hook installation failed")
				}
			} else if result["capabilities"].(map[string]any)["claude"].(map[string]any)["supported"] != true {
				t.Fatal("slow Agent was not discovered as supported")
			}
		})
	}
}
