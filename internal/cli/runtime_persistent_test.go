package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestRuntimeInstallDistinguishesLegacyDisable(t *testing.T) {
	r := runtimeRecord{V: 1, Generation: 4, Installation: newRuntimeUUID(), ID: newRuntimeUUID(), LastOperation: newRuntimeUUID(), APIURL: "https://fixture.invalid"}
	g := r.Generation - 1
	q := runtimeRequest{V: 1, APIURL: r.APIURL, InstallationID: r.Installation, RuntimeID: r.ID, OperationID: r.LastOperation, Generation: &g}
	raw, _ := json.Marshal(q)
	r.LastDigest = digest("disable-supervision\n" + string(raw))
	if !legacyDisabledSupervision(r) {
		t.Fatal("lost explicit opt-out")
	}
	r.LastDigest = digest("enable-supervision\n" + string(raw))
	if legacyDisabledSupervision(r) {
		t.Fatal("adopted missing revision as opt-out")
	}
}

func TestRuntimeAdministratorSelectionRemainsUnprivileged(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://admin.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := prepareSystemRuntime(t.Context(), s, key, r, bin); err == nil {
		t.Fatal("changed policy without explicit stop")
	}
	r.ManualStop = true
	if err := saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	status, err := prepareSystemRuntime(t.Context(), s, key, r, bin)
	if err != nil {
		t.Fatal(err)
	}
	plan := status.SystemService
	if plan == nil || plan.UID != os.Geteuid() || status.ServiceLevel != "manual" || status.ServiceReason != "administrator_registration_required" || strings.Contains(plan.Definition, r.Connector) || plan.Hash != digest(plan.Definition) {
		t.Fatal("invalid administrator plan")
	}
	if _, err = os.Lstat(plan.Path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("unexpected system file", err)
	}
	current, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = admitSupervisedRuntime(t.Context(), s, key, current.ServiceToken); !errors.Is(err, errServiceInactive) {
		t.Fatal("missing administrator-approved file admitted")
	}
	repeat, err := prepareSystemRuntime(t.Context(), s, key, current, bin)
	if err != nil || repeat.Generation != status.Generation || repeat.SystemService.Hash != plan.Hash {
		t.Fatal("replaced pending service", err)
	}
	unit, err := serviceUnit(s, key, current)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "\nUser="+strconv.Itoa(os.Geteuid())+"\n") || !strings.Contains(string(unit), "WantedBy=multi-user.target\n") {
		t.Fatal("system service account or target missing")
	}
	if platformOS == "darwin" && (!strings.HasPrefix(plan.Path, "/Library/LaunchDaemons/") || !strings.Contains(plan.Definition, "<key>UserName</key>")) {
		t.Fatal("unbound system domain")
	}
	current.Executable = filepath.Join(s.Dir, "bin with space", "%user$test")
	unit, err = serviceUnit(s, key, current)
	if err != nil || !strings.Contains(string(unit), `bin with space/%%user$$test" daemon supervised`) {
		t.Fatal("unit expansion", err)
	}
	current.Executable += "\nRestart=always"
	if _, err = serviceUnit(s, key, current); err == nil {
		t.Fatal("invalid multiline unit")
	}
}

func TestInstallRetryRespectsExplicitPolicyAndPromotesDetached(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://retry.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	r.PolicySource = "install"
	check := func(live bool, backend, reason string, wanted bool) {
		t.Helper()
		retry, err := shouldAdoptInstalledService(t.Context(), s, key, r, runtimeStatus{SupervisionBackend: backend, ServiceReason: reason}, live)
		if err != nil || retry != wanted {
			t.Fatalf("source=%s manual_stop=%t backend=%s reason=%s live=%t retry=%t err=%v", r.PolicySource, r.ManualStop, backend, reason, live, retry, err)
		}
	}
	check(true, "unavailable", "manager_unavailable", false)
	check(true, "launchd", "manager_unavailable", true)
	check(false, "unavailable", "manager_unavailable", true)
	r.ServiceToken = newRuntimeUUID()
	r.SupervisionRevision = newRuntimeUUID()
	check(false, "launchd", "service_disabled", false)
	r.ServiceToken = ""
	r.ManualStop = true
	check(false, "launchd", "", false)
	r.ManualStop = false
	r.Recovery.CooldownUntil = 10
	check(false, "launchd", "", false)
	r.Recovery.CooldownUntil = 0
	r.PolicySource = "disabled"
	check(false, "launchd", "", false)
}
