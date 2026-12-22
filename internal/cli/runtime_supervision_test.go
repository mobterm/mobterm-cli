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
	// This fixture launches the child directly. Its token and crash history
	// must not claim that a session manager has registered a replacement.
	assertUnregisteredRuntime(t, s, q)
	second, now, live := start()
	if now.Epoch == prior.Epoch || now.Generation <= prior.Generation || now.Recovery.Count != 1 || live.RelayConnected {
		t.Fatal("fresh isolated recovery required")
	}
	// Keep the store lock unavailable throughout the frozen status probe. This
	// models SIGSTOP landing in a store transaction without relying on timing.
	releaseStore, err := s.lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer releaseStore()
		if err := second.Process.Signal(syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		probe, cancel := context.WithTimeout(t.Context(), 4*time.Second)
		defer cancel()
		status, err := manageRuntime(probe, s, "status", q, false)
		if err != nil || status.State != "starting" || status.Health != "unresponsive" {
			t.Fatalf("frozen status: %+v %v", status, err)
		}
	}()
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

func assertUnregisteredRuntime(t *testing.T, s Store, q runtimeRequest) {
	t.Helper()
	status, err := manageRuntime(t.Context(), s, "status", q, false)
	if err != nil || status.ManualStop {
		t.Fatal(status, err)
	}
	if status.State == "stopped" && status.Health == "stopped" {
		return
	}
	if status.State != "starting" || status.Health != "unresponsive" || status.Reason != "runtime_service_unverified" {
		t.Fatalf("service registration is absent or unverifiable: %+v", status)
	}
}

func TestRuntimeTokenBeforeServiceRegistration(t *testing.T) {
	s, q, _, _ := supervisedFixture(t)
	assertUnregisteredRuntime(t, s, q)
}

func TestRuntimeUpgradeRejectsUnverifiedServiceBeforeDrain(t *testing.T) {
	s, _, key, r := supervisedFixture(t)
	// Run the child directly without registering a job with the host manager.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	cmd := exec.CommandContext(ctx, r.Executable, "daemon", "supervised", key, r.ServiceToken)
	cmd.Env = runtimeEnvironment(s)
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
	})
	for {
		current, err := readRuntimeRecord(s, key)
		if err != nil {
			t.Fatal(err)
		}
		if live, err := observeRuntime(s, key, current); err == nil && live != nil && live.PID == cmd.Process.Pid {
			r = current
			break
		}
		if !sleepRuntime(ctx, 20*time.Millisecond) {
			t.Fatal("verified IPC unavailable")
		}
	}
	if runtimeUpgradeServiceReady(ctx, runtimeUpdateScope{store: s, key: key, record: r, version: version}) {
		t.Fatal("upgrade accepted a child without a registered service")
	}
	other := r
	other.ID = newRuntimeUUID()
	if err := sessionRegistration(s, key, other, r.ServiceToken, 0, "", ""); err != nil {
		t.Fatal(err)
	}
	// The candidate advertises supervision. The updater must reject the
	// unverified service before changing the epoch or stopping the child.
	candidate := []byte(`#!/bin/sh
echo '{"version":"v1.2.3","runtime_lifecycle_protocols":[1],"runtime_supervision_protocols":[1]}'
`)
	err := replaceRuntimeBinary(ctx, s, r.Executable, candidate, 0700, "v1.2.3", nil, installProvenance{})
	if err == nil || err.Error() != "runtime_service_disabled_or_unverified_stop_first" {
		t.Errorf("expected preflight rejection, got %v", err)
	}
	current, err := readRuntimeRecord(s, key)
	if err != nil || current.Epoch != r.Epoch || current.Generation != r.Generation || current.ServiceToken != r.ServiceToken {
		t.Fatal("upgrade fenced the running service", err)
	}
	if live, err := observeRuntime(s, key, current); err != nil || live == nil || live.PID != cmd.Process.Pid {
		t.Fatal("upgrade interrupted the original process", err)
	}
}

func TestRuntimeDisableSupervisionKeepsExitedRuntimeStopped(t *testing.T) {
	s, q, key, record := supervisedFixture(t)
	record.Epoch = newRuntimeUUID()
	record.Recovery.CooldownUntil = time.Now().Unix() + 300
	if err := saveRuntimeRecord(s, key, record); err != nil {
		t.Fatal(err)
	}
	q.OperationID, q.Generation = randomID(), &record.Generation
	receipt, err := manageRuntime(t.Context(), s, "disable-supervision", q, false)
	// A host without an accessible session manager can persist the opt-out,
	// but cannot confirm retirement of the previous service.
	if err != nil && err.Error() != "runtime_service_unverified" {
		t.Fatal(err)
	}
	current, readErr := readRuntimeRecord(s, key)
	if readErr != nil || current.ServiceToken != "" || current.SupervisionRevision != "" || current.Epoch != record.Epoch ||
		current.ManualStop || current.Recovery.CooldownUntil != 0 || current.Generation != record.Generation+1 {
		t.Fatal(current.Generation, current.Epoch, readErr)
	}
	if err != nil {
		if current.RetiredService != record.ServiceToken {
			t.Fatal("lost pending retirement")
		}
		return
	}
	if receipt.State != "stopped" || receipt.Health != "stopped" || receipt.SupervisionMode != "detached" || current.RetiredService != "" {
		t.Fatal(receipt)
	}
	replayed, err := manageRuntime(t.Context(), s, "disable-supervision", q, false)
	if err != nil || replayed.State != "stopped" || replayed.Generation != receipt.Generation {
		t.Fatal(replayed, err)
	}
}

func TestRuntimeManualStopSurvivesDisableSupervision(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://stopped.invalid")
	key := digest(q.APIURL)
	record, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	record.ManualStop = true
	if err := saveRuntimeRecord(s, key, record); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"disable-supervision", "ensure"} {
		got, err := manageRuntime(t.Context(), s, op, q, true)
		if err != nil || !got.ManualStop || got.State != "stopped" || got.SupervisionMode != "detached" || got.CredentialGeneration != 1 {
			t.Fatal(op, got, err)
		}
	}
}

func TestRuntimeRequiresPersistedCredentialIdentity(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://stopped.invalid")
	key := digest(q.APIURL)
	current, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	for _, missing := range []string{"generation", "issued_at"} {
		record := current
		record.ManualStop = true
		if missing == "generation" {
			record.CredentialGeneration = 0
		} else {
			record.ConnectorIssuedAt = 0
		}
		if err := saveRuntimeRecord(s, key, record); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(runtimeStateFile(s, key))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := manageRuntime(t.Context(), s, "ensure", q, true); err == nil || err.Error() != "runtime_identity_changed" {
			t.Fatal("accepted incomplete identity", missing, err)
		}
		if after, err := os.ReadFile(runtimeStateFile(s, key)); err != nil || string(before) != string(after) {
			t.Fatal("rewrote unverified identity", missing, err)
		}
	}
}

func TestRuntimeStopPersistsBeforePendingServiceCleanup(t *testing.T) {
	for _, op := range []string{"stop", "uninstall"} {
		t.Run(op, func(t *testing.T) {
			s, q, key, r := supervisedFixture(t)
			// A previous service switch fenced the old registration and
			// reserved a replacement token but never finished its cleanup.
			r.RetiredService, r.ServiceToken = r.ServiceToken, newRuntimeUUID()
			if err := saveRuntimeRecord(s, key, r); err != nil {
				t.Fatal(err)
			}
			dir, err := runtimeRegistryPath(r.Executable)
			if err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(dir, "session-"+r.RetiredService)
			if err := atomicWrite(marker, []byte("{}"), 0600); err != nil {
				t.Fatal(err)
			}
			q.OperationID, q.Generation = randomID(), &r.Generation
			stop := func() error {
				if op == "uninstall" {
					return stopRuntimeForMaintenance(t.Context(), s, key, r)
				}
				_, err := manageRuntime(t.Context(), s, op, q, false)
				return err
			}
			if err := stop(); err == nil || err.Error() != "runtime_service_scope_unverified" {
				t.Fatal("unverified service cleanup", err)
			}
			record, err := readRuntimeRecord(s, key)
			if err != nil || !record.ManualStop || record.Generation != r.Generation+1 ||
				record.RetiredService != r.RetiredService || record.ServiceToken != "" {
				t.Fatal("lost stop or retirement identity", err)
			}
			if err := stop(); err == nil || err.Error() != "runtime_service_scope_unverified" {
				t.Fatal("same request must retry cleanup", err)
			}
			status, err := manageRuntime(t.Context(), s, "ensure", q, true)
			if err != nil || !status.ManualStop || !status.CleanupPending || status.State != "stopped" || status.Generation != record.Generation {
				t.Fatal("ensure after pending stop", status, err)
			}
			for _, token := range []string{r.ServiceToken, r.RetiredService} {
				if _, err := admitSupervisedRuntime(t.Context(), s, key, token); !errors.Is(err, errServiceInactive) {
					t.Fatal("stopped token accepted", err)
				}
			}
		})
	}
}

func TestRuntimeSupervisionPersistentCrashBudget(t *testing.T) {
	s, q, key, r := supervisedFixture(t)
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
	status, e := manageRuntime(t.Context(), s, "status", q, false)
	if e != nil || status.State != "stopped" || status.Health != "cooldown" || status.SupervisionMode != "user_session" {
		t.Fatal(status, e)
	}
	if _, err := manageRuntime(t.Context(), s, "start", q, true); err == nil || err.Error() != "runtime_recovery_cooldown" {
		t.Fatal("start bypassed cooldown", err)
	}
	if report := doctorRuntime(t.Context(), s); report.Details["next_action"] != "start_after_cooldown" {
		t.Fatal(report)
	}
	now.ManualStop = true
	if e := saveRuntimeRecord(s, key, now); e != nil {
		t.Fatal(e)
	}
	if report := doctorRuntime(t.Context(), s); report.Counts["manual_stop"] != 1 || report.Details["next_action"] != "" {
		t.Fatal(report)
	}
	now.ManualStop = false
	now.Recovery.CooldownUntil = time.Now().Unix() - 1
	if e := saveRuntimeRecord(s, key, now); e != nil {
		t.Fatal(e)
	}
	status, e = manageRuntime(t.Context(), s, "status", q, false)
	if e != nil || status.State != "stopped" || status.Health != "stopped" || status.ManualStop || status.CooldownUntil != now.Recovery.CooldownUntil {
		t.Fatal(status, e)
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

func TestRuntimeSupervisionWaitsThroughStoreContention(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		name := "recover"
		if stopped {
			name = "stop"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _, key, r := supervisedFixture(t)
			// The runtime has already run once. Drive a real recovery entry with
			// its control and lifetime locks, including the manager's exit code.
			r.Recovery.StartedAt = time.Now().Unix()
			if err := saveRuntimeRecord(s, key, r); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			release, err := s.lock(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if release != nil {
					release()
				}
			}()
			cmd := exec.CommandContext(ctx, r.Executable, "daemon", "supervised", key, r.ServiceToken)
			cmd.Env = runtimeEnvironment(s)
			if err = cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			for {
				held, e := runtimeHeld(s, key)
				if e != nil {
					t.Fatal(e)
				}
				if held {
					break
				}
				if !sleepRuntime(ctx, time.Millisecond*10) {
					t.Fatal("no recovery attempt")
				}
			}
			start := time.Now()
			// Observe its three-second attempt actually release the lifetime and
			// then the management lock while the data lock is still unavailable.
			for {
				held, e := runtimeHeld(s, key)
				if e != nil {
					t.Fatal(e)
				}
				if !held {
					break
				}
				if !sleepRuntime(ctx, 10*time.Millisecond) {
					t.Fatal("busy admission kept the lifetime lock")
				}
			}
			if !sleepRuntime(ctx, 3*time.Second+100*time.Millisecond-time.Since(start)) {
				t.Fatal(ctx.Err())
			}
			current, err := readRuntimeRecord(s, key)
			if err != nil || current.Generation != r.Generation || current.Epoch != r.Epoch || current.Recovery.Count != 0 {
				t.Fatal("busy admission consumed budget", err)
			}
			if stopped {
				current.ManualStop = true
				current.Generation++
				if err = saveRuntimeRecord(s, key, current); err != nil {
					t.Fatal(err)
				}
			}
			release()
			release = nil
			if stopped {
				if err = cmd.Wait(); err != nil {
					t.Fatal("stop must exit without manager retry", err)
				}
				after, err := readRuntimeRecord(s, key)
				if err != nil || !after.ManualStop || after.Epoch != r.Epoch || after.Generation != current.Generation {
					t.Fatal("waiting recovery resurrected a stop", err)
				}
				return
			}
			for {
				current, err = readRuntimeRecord(s, key)
				if err != nil {
					t.Fatal(err)
				}
				live, e := observeRuntime(s, key, current)
				if e == nil && live != nil && live.PID == cmd.Process.Pid {
					break
				}
				if !sleepRuntime(ctx, 10*time.Millisecond) {
					t.Fatal("authorized manager process never became ready")
				}
			}
			if current.Recovery.Count != 1 || current.Epoch == r.Epoch || current.Generation != r.Generation+1 {
				t.Fatal("recovery did not advance exactly once")
			}
		})
	}
}

func TestRuntimeSupervisedManagerShutdown(t *testing.T) {
	s, _, key, r := supervisedFixture(t)
	// Model a manager shutdown just before the next crash would trip the
	// budget. Launch only the fixture's service entry, never a host job.
	r.Recovery = runtimeRecovery{StartedAt: time.Now().Unix(), Count: 2}
	if err := saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.Executable, "daemon", "supervised", key, r.ServiceToken)
	cmd.Env = runtimeEnvironment(s)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	started, err := waitForRuntimeService(ctx, s, key, &r)
	if err != nil || started.PID != cmd.Process.Pid || r.Recovery.Count != 3 {
		t.Fatal("started service", err)
	}
	if err = cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err = cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	after, err := readRuntimeRecord(s, key)
	if err != nil || !after.Recovery.CleanExit || after.Recovery.StartedAt == 0 || after.Generation != r.Generation {
		t.Fatal("shutdown lost the durable recovery fence", err)
	}
	next, err := admitSupervisedRuntime(ctx, s, key, r.ServiceToken)
	if err != nil || next.Recovery.CleanExit || next.Recovery.Count != 0 || next.Generation != r.Generation+1 || next.Epoch == started.Epoch {
		t.Fatal("normal restart consumed crash budget", err)
	}
	// A late shutdown marker for another epoch cannot mask a crash.
	recordRuntimeShutdown(s, key, r.ServiceToken, started.Epoch)
	crashed, err := admitSupervisedRuntime(ctx, s, key, r.ServiceToken)
	if err != nil || crashed.Recovery.Count != 1 {
		t.Fatal("a stale shutdown masked a crash", err)
	}
	crashed.ManualStop = true
	if err = saveRuntimeRecord(s, key, crashed); err != nil {
		t.Fatal(err)
	}
	recordRuntimeShutdown(s, key, r.ServiceToken, crashed.Epoch)
	if _, err = admitSupervisedRuntime(ctx, s, key, r.ServiceToken); !errors.Is(err, errServiceInactive) {
		t.Fatal("shutdown reset manual stop", err)
	}
}

func TestRuntimeServicePiPackage(t *testing.T) {
	s, _, key, r := supervisedFixture(t)
	for _, path := range []string{".", "relative", "/tmp/package\nname", "/tmp/../bad", "/"} {
		t.Setenv("PI_PACKAGE_DIR", path)
		for _, entry := range runtimeEnvironment(s) {
			if strings.HasPrefix(entry, "PI_PACKAGE_DIR=") {
				t.Fatal("accepted an unsafe daemon root")
			}
		}
	}
	r.PolicySource = "administrator"
	for _, render := range []func(Store, string, runtimeRecord) ([]byte, error){serviceUnit, servicePlist, serviceRC} {
		r.Definition = nil
		t.Setenv("PI_PACKAGE_DIR", "")
		prev, err := render(s, key, r)
		if err != nil {
			t.Fatal(err)
		}
		pkg := filepath.Join(t.TempDir(), "pi package")
		t.Setenv("PI_PACKAGE_DIR", pkg)
		current, err := render(s, key, r)
		if err != nil || !strings.Contains(string(current), "PI_PACKAGE_DIR") || !strings.Contains(string(current), pkg) {
			t.Fatal("lost Pi package selection", err)
		}
		r.Definition = &runtimeServiceDefinition{System: true, Hash: digest(string(prev))}
		got, err := render(s, key, r)
		if err != nil || string(got) != string(current) || digest(string(got)) == r.Definition.Hash {
			t.Fatal("reconstructed a stale environment from an administrator plan", err)
		}
	}
}
