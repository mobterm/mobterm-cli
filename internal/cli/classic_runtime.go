package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Classic hooks have no version field. Bind their version to the dispatching
// process, which may predate an upgrade of the executable selected on PATH.
type classicHostEvidence struct {
	Agent   string
	Version string
}
type classicHostContextKey struct{}

type classicVersionCache struct {
	Installation string `json:"installation_id"`
	Image        string `json:"image"`
	Version      string `json:"version"`
}

var classicHookVersion = runningClassicVersion

func classicHookHost(ctx context.Context, s Store, agent string) (context.Context, string, error) {
	if e, ok := ctx.Value(classicHostContextKey{}).(classicHostEvidence); ok && e.Agent == agent {
		return ctx, e.Version, nil
	}
	actual := classicHookVersion(ctx, s, agent)
	switch runtimeVersionReason(agent, actual) {
	case "":
		return context.WithValue(ctx, classicHostContextKey{}, classicHostEvidence{agent, actual}), actual, nil
	case "below_minimum":
		return ctx, "", fmt.Errorf("running %s %s requires >=%s for integration", agent, actual, minimums[agent])
	default:
		return ctx, "", errors.New("agent_host_version_unconfirmed")
	}
}

func runningClassicVersion(ctx context.Context, s Store, agent string) string {
	ctx, cancel := context.WithTimeout(ctx, agentProbeTimeout)
	defer cancel()
	var pid int
	var matches func(string) bool
	switch agent {
	case "antigravity":
		// The managed Stop command replaces its shell with exec. A detached
		// service can send an alert but cannot identify a foreground terminal.
		pid = os.Getppid()
		matches = func(path string) bool { return filepath.Base(path) == "agy" }
	case "claude":
		pid, _ = strconv.Atoi(os.Getenv("CLAUDE_PID"))
		if pid <= 1 || pid == os.Getpid() || !codexIsAncestor(pid) {
			return ""
		}
		matches = claudeBinaryName
	case "codex":
		matches = codexExecutable
		pid = os.Getppid()
		// A native hook can be invoked through a shell. Select the closest
		// Codex ancestor, including an embedded host or shared daemon.
		for depth := 0; depth < 8 && pid > 1; depth++ {
			if codexDaemonImage(ctx, pid) {
				break
			}
			pid, _ = codexProcessParent(pid)
		}
	default:
		return ""
	}
	if pid <= 1 {
		return ""
	}
	birth, err := processIdentity(pid)
	if err != nil {
		return ""
	}
	image, err := classicProcessImage(ctx, pid, matches)
	if err != nil {
		return ""
	}
	var st unix.Stat_t
	if unix.Stat(image, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		return ""
	}
	// One bounded cache entry per Agent. Events from the same executable
	// reuse its version while PID lifetime and executable vnode still agree.
	key := digest(fmt.Sprintf("%d/%s/%d/%d/%v", pid, birth, st.Dev, st.Ino, st.Ctim))
	cacheFile := agent + "-hook-version.json"
	var cached classicVersionCache
	if s.readJSON(cacheFile, &cached) == nil && cached.Image == key {
		return cached.Version
	}
	out, err := probeSelectedAgent(ctx, agent, "", agentLaunch{executable: image, path: os.Getenv("PATH")}, 4096)
	var after unix.Stat_t
	now, birthErr := processIdentity(pid)
	if err != nil || birthErr != nil || now != birth || unix.Stat(image, &after) != nil || after.Dev != st.Dev || after.Ino != st.Ino || after.Ctim != st.Ctim {
		return ""
	}
	banner := strings.TrimSpace(string(out))
	policy := agentCompatibilities[agent]
	if policy.evaluate(banner) == "unknown_output" {
		return ""
	}
	actual := strings.TrimPrefix(strings.TrimSuffix(strings.TrimPrefix(banner, policy.prefix), policy.suffix), "v")
	// Caching is optional. A hook must not create state or race uninstall
	// merely to remember the verified executable.
	if unlock, err := s.lockData(ctx, os.O_RDWR, unix.LOCK_EX); err == nil {
		if installation, err := s.existingInstallation(); err == nil && checkUninstallFence(s) == nil {
			_ = s.writeJSON(cacheFile, classicVersionCache{installation, key, actual})
		}
		unlock()
	}
	return actual
}

func claudeBinaryName(path string) bool {
	base := filepath.Base(path)
	return base == "claude" || base == "claude.exe" ||
		filepath.Base(filepath.Dir(path)) == "versions" && filepath.Base(filepath.Dir(filepath.Dir(path))) == "claude" && agentVersionToken.MatchString(base)
}
