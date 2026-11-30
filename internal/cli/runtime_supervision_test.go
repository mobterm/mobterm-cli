package cli

import (
	"context"
	"encoding/xml"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func supervisedFixture(t *testing.T) (Store, runtimeRequest, string, runtimeRecord) {
	t.Helper()
	s, q, _ := runtimeFixture(t, "https://recovery.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	r.Executable, err = os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r.SupervisionRevision, r.ServiceToken = newRuntimeUUID(), newRuntimeUUID()
	if err = saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	if err = sessionRegistration(s, key, r, r.ServiceToken, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	dir, err := runtimeRegistryPath(r.Executable)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		os.Remove(filepath.Join(dir, "session-"+r.ServiceToken))
		os.Remove(filepath.Join(dir, "instance-"+digest(r.Owner+"\n"+r.ID)))
		os.Remove(runtimeSocket(r))
		os.Remove(filepath.Dir(runtimeSocket(r)))
	})
	return s, q, key, r
}

func TestRuntimeSupervisedChildCrashFreezeAndFences(t *testing.T) {
	s, q, key, r := supervisedFixture(t)
	child := func() *exec.Cmd {
		cmd := exec.Command(r.Executable, "daemon", "supervised", key, r.ServiceToken)
		cmd.Env = runtimeEnvironment(s)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		return cmd
	}
	start := func() (*exec.Cmd, runtimeRecord, *runtimeLive) {
		cmd := child()
		wait, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		for {
			record, err := readRuntimeRecord(s, key)
			if err != nil {
				t.Fatal(err)
			}
			live, err := observeRuntime(s, key, record)
			if err == nil && live != nil && live.PID == cmd.Process.Pid {
				return cmd, record, live
			}
			if !sleepRuntime(wait, 10*time.Millisecond) {
				t.Fatal("supervised child did not publish verified IPC")
			}
		}
	}
	// Drive the public service executable exactly as a manager would after an
	// abnormal exit. No host login service, OOM or unrelated process is touched.
	first, prior, _ := start()
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := first.Wait(); err == nil {
		t.Fatal("fixture must have crashed")
	}
	second, now, live := start()
	if now.Epoch == prior.Epoch || now.Generation <= prior.Generation || now.Recovery.Count != 1 || live.RelayConnected {
		t.Fatal("fresh isolated recovery required")
	}
	if err := second.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	status, err := manageRuntime(t.Context(), s, "status", q, false)
	if err != nil || status.State == "running" || status.Health != "unresponsive" {
		t.Fatalf("frozen status: %+v %v", status, err)
	}
	if err = second.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	if err = second.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = second.Wait()
	now.ManualStop = true
	now.Generation++
	if err = saveRuntimeRecord(s, key, now); err != nil {
		t.Fatal(err)
	}
	late := child()
	if err = late.Wait(); err != nil {
		t.Fatal("stopped supervisor should exit successfully", err)
	}
	after, err := readRuntimeRecord(s, key)
	if err != nil || after.Generation != now.Generation || after.Epoch != now.Epoch {
		t.Fatal("late service resurrected stop")
	}
	now.ManualStop = false
	now.ServiceToken = newRuntimeUUID()
	if err = saveRuntimeRecord(s, key, now); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(serveRuntimeLoop(t.Context(), s, key, "", r.ServiceToken, nil), errServiceInactive) {
		t.Fatal("retired service started")
	}
}

func TestRuntimeSupervisionPersistentCrashBudget(t *testing.T) {
	s, _, key, r := supervisedFixture(t)
	for i := 0; i < 4; i++ {
		next, err := admitSupervisedRuntime(t.Context(), s, key, r.ServiceToken)
		if err != nil || next.Recovery.Count != i || next.Generation <= r.Generation || next.Epoch == r.Epoch {
			t.Fatal(i, next.Recovery, err)
		}
		r = next
	}
	if _, err := admitSupervisedRuntime(t.Context(), s, key, r.ServiceToken); !errors.Is(err, errServiceInactive) {
		t.Fatal("fourth recovery admitted")
	}
	now, e := readRuntimeRecord(s, key)
	if e != nil || now.Epoch != r.Epoch || now.Recovery.Count != 3 || now.Recovery.CooldownUntil < time.Now().Unix()+295 {
		t.Fatal(now.Recovery, e)
	}
	status := runtimeProjection(now, nil)
	if status.Health != "cooldown" || status.SupervisionMode != "user_session" {
		t.Fatal(status)
	}
	q := runtimeRequest{V: 1, APIURL: r.APIURL, InstallationID: r.Installation}
	if _, err := manageRuntime(t.Context(), s, "start", q, true); err == nil || err.Error() != "runtime_recovery_cooldown" {
		t.Fatal("start bypassed cooldown", err)
	}
	// A manager resuming the stale entry after the cooldown still cannot reset
	// the persisted budget. A distinct, explicit start is required.
	cooldown := runtimeRecovery{StartedAt: 100, Count: 3, CooldownUntil: 999}
	if cooldown.accept(1000) {
		t.Fatal("implicit recovery after cooldown")
	}
	stable := runtimeRecovery{StartedAt: 100, Count: 3}
	if !stable.accept(160) || stable.Count != 1 || stable.CooldownUntil != 0 {
		t.Fatal("stable operation did not reset consecutive failure count")
	}
}

func TestRuntimeLaunchConfigurationPreservesScope(t *testing.T) {
	s, _, key, r := supervisedFixture(t)
	s.Dir = filepath.Join(s.Dir, "with <space> & quote")
	r.Executable = filepath.Join(s.Dir, "bin", "mobterm-cli")
	raw, err := servicePlist(s, key, r)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Dict struct {
			Keys []string `xml:"key"`
			Args struct {
				Strings []string `xml:"string"`
			} `xml:"array"`
		} `xml:"dict"`
	}
	if err = xml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if strings.Join(doc.Dict.Args.Strings, "\n") != strings.Join([]string{r.Executable, "daemon", "supervised", key, r.ServiceToken}, "\n") {
		t.Fatal("manager dropped frozen arguments")
	}
	for _, v := range []string{"<key>AbandonProcessGroup</key><true/>", "<key>SuccessfulExit</key><false/>"} {
		if !strings.Contains(string(raw), v) {
			t.Fatal("unsafe recovery policy")
		}
	}
	if strings.Contains(string(raw), r.Connector) || strings.Contains(runtimePlist(s, key, r.ServiceToken), "/LaunchAgents/") {
		t.Fatal("unsafe service placement or credential disclosure")
	}
}
