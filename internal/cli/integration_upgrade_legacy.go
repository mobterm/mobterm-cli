package cli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// A previous CLI can hand off to an updated installation with no explicit
// setup flag. Only look for its command when the upgrade transaction is live.
func upgradeParent(ctx context.Context, bin string) string {
	if !officialInstallPath(bin) || !releaseVersion.MatchString(version) {
		return ""
	}
	lock, err := os.OpenFile(filepath.Join(installMetadataDir(bin), ".upgrade-lock"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer lock.Close()
	info, err := lock.Stat()
	if err != nil || !info.Mode().IsRegular() || !errors.Is(syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK) {
		return ""
	}
	parent := os.Getppid()
	if parent <= 1 {
		return ""
	}
	// Access bounded argv only, never the environment. Do not log the result.
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var raw []byte
	if platformOS == "linux" {
		raw, err = secureRead("/proc/"+strconv.Itoa(parent)+"/cmdline", 12288)
		raw = []byte(strings.ReplaceAll(strings.TrimSuffix(string(raw), "\x00"), "\x00", " "))
	} else {
		budget := 12288
		raw, err = probeCommand(exec.CommandContext(ctx, "/bin/ps", "-ww", "-p", strconv.Itoa(parent), "-o", "args="), &budget)
	}
	if err != nil {
		return ""
	}
	if parent != os.Getppid() {
		return ""
	}
	return strings.TrimSuffix(string(raw), "\n")
}

// An old local upgrader may have explicitly disabled integrations. Its
// default did not include a flag. Keep that distinct from an explicit opt-out.
func legacyUpgradeOptOut(command string) bool {
	name, args, ok := strings.Cut(command, " upgrade ")
	if !ok || filepath.Base(name) != "mobterm-cli" {
		return false
	}
	skip := false
	for _, arg := range strings.Fields(args) {
		name, value, set := strings.Cut(arg, "=")
		if name != "-with-integrations" && name != "--with-integrations" {
			continue
		}
		enabled, err := strconv.ParseBool(value)
		skip = set && err == nil && !enabled
	}
	return skip
}

// An older managed upgrade invokes the new binary with the original
// "hooks reconcile --json" command, after checking its grant and restoring
// the daemon. Preserve owned-only reconciliation everywhere else, including
// manual SSH checks. Never use an upgrade lock by itself as proof of a claim.
func legacyUpgradeSetup(ctx context.Context, s Store, bin, command string) bool {
	suffix, ok := strings.CutPrefix(command, bin+" daemon maintenance-worker "+s.Dir+" ")
	key, id, found := strings.Cut(suffix, " ")
	if !ok || !found || !bodyHashPattern.MatchString(key) || !bodyHashPattern.MatchString(id) {
		return false
	}
	return currentUpgradeClaim(ctx, s, bin, key, id)
}

func currentUpgradeClaim(ctx context.Context, s Store, bin, key, id string) bool {
	now := time.Now().Unix()
	j, err := loadManagementOperations[lifecycleWork](s, key, lifecycleJournalKind, now)
	entry := j.Entries[id]
	w := entry.Receipt
	if err != nil || w == nil || entry.Created > now || now-entry.Created > 150 || w.Result.State != "executing" || w.Result.ID != w.Frame.ID ||
		w.Envelope.Capability != runtimeUpgradeCapability || w.Envelope.Operation != "send" || w.Frame.Action != "upgrade" || w.Frame.TargetVersion != version {
		return false
	}
	image, err := verifiedUpgradeImage(bin)
	if err != nil || image.Generation != w.Frame.InstallGeneration || w.Image == "" || w.Image == image.FileID {
		return false
	}
	p, err := replyPair(s, w.Envelope.PairID)
	if err != nil {
		return false
	}
	c := newManagementClaim[lifecycleWork](s, API{}, p, lifecycleJournalKind, w.Frame.ID, w.Frame.Expires, w.Frame)
	if c.id != id || c.key != key || c.owner != entry.Owner || c.input != entry.Digest {
		return false
	}
	r, err := readRuntimeRecord(s, key)
	if err != nil || !sameInstalledPath(r.Executable, bin) || r.Installation != w.Frame.Installation || r.ID != w.Frame.Runtime {
		return false
	}
	g := runtimeBusinessGate{Key: key, Envelope: w.Envelope, Capability: runtimeUpgradeCapability, Pair: p}
	g.Envelope.RunEpoch, g.Envelope.StopGeneration, g.Envelope.Deadline = r.Epoch, r.Generation, now+2
	return runtimeBusinessLocalCheck(context.WithValue(ctx, runtimeBusinessContextKey{}, &g), s) == nil
}
