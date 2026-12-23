package cli

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestSystemUpgradeAuthorization(t *testing.T) {
	token := newRuntimeUUID()
	d := runtimeServiceDefinition{System: true, Token: token, Path: linuxSystemUnitPath(token)}
	scopes := []runtimeUpdateScope{{record: runtimeRecord{Definition: &d}}}
	unit := filepath.Base(d.Path)
	want := []string{
		"/usr/bin/systemctl --system show --property=Version",
		"/usr/bin/sudo -n -v",
		"/usr/bin/sudo -n -l -- /usr/bin/systemctl --system stop " + unit,
		"/usr/bin/sudo -n -l -- /usr/bin/systemctl --system start " + unit,
	}
	for deny := 0; deny <= len(want); deny++ {
		var got []string
		run := func(_ context.Context, input, path string, args ...string) error {
			if input != "" {
				t.Fatal("unexpected privileged input")
			}
			got = append(got, path+" "+strings.Join(args, " "))
			if len(got) == deny {
				return os.ErrPermission
			}
			return nil
		}
		err := authorizeSystemUpgrade(t.Context(), run, scopes)
		if deny == 0 {
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("preflight %v: %v", got, err)
			}
			for _, action := range []string{"stop", "start"} {
				if systemUnitCommand(t.Context(), run, d, action, false) != nil ||
					got[len(got)-1] != "/usr/bin/sudo -n -- /usr/bin/systemctl --system "+action+" "+unit {
					t.Fatalf("unexpected action %v", got)
				}
			}
			continue
		}
		expected := errUpgradeAdministrator
		if deny == 1 {
			expected = errSystemManagerUnavailable
		}
		if err != expected || !slices.Equal(got, want[:deny]) {
			t.Fatalf("denial %d: %v %v", deny, got, err)
		}
	}
	for deny := 0; deny <= 2; deny++ {
		var got []string
		err := checkUpgradeUnitPermissions(t.Context(), func(_ context.Context, input, path string, args ...string) error {
			got = append(got, path+" "+strings.Join(args, " "))
			if len(got) == deny {
				return os.ErrPermission
			}
			return nil
		}, d)
		if deny == 0 && (err != nil || !slices.Equal(got, want[2:])) ||
			deny != 0 && (err != errUpgradeAdministrator || !slices.Equal(got, want[2:2+deny])) {
			t.Fatalf("inspection ran an unexpected command or missed denial %d: %v %v", deny, got, err)
		}
	}
	for _, action := range []string{"mask", "restart", "--help", "disable other.service"} {
		if systemUnitCommand(t.Context(), nil, d, action, false) == nil {
			t.Fatal("unrecognized command")
		}
	}
	d.Path = linuxSystemUnitPath(newRuntimeUUID())
	if systemUnitCommand(t.Context(), nil, d, "stop", false) == nil {
		t.Fatal("other system unit accepted")
	}
}

func TestSystemLifecyclePermissions(t *testing.T) {
	token := newRuntimeUUID()
	d := runtimeServiceDefinition{System: true, Token: token, Path: linuxSystemUnitPath(token)}
	unit := filepath.Base(d.Path)
	const prefix = "/usr/bin/sudo -n -l -- "
	const ctl = prefix + "/usr/bin/systemctl --system "
	for _, tc := range []struct {
		op   string
		live bool
		want []string
	}{
		{"start", false, []string{ctl + "start " + unit}},
		{"stop", true, []string{ctl + "stop " + unit}},
		{"restart", true, []string{ctl + "stop " + unit, ctl + "start " + unit}},
		{"disable-supervision", true, []string{ctl + "disable --now " + unit}},
		{"enable-supervision", false, []string{ctl + "enable " + unit}},
		{"enable-supervision", true, []string{ctl + "enable " + unit, ctl + "start " + unit}},
		{"uninstall", true, []string{ctl + "disable --now " + unit, prefix + "/usr/bin/unlink " + d.Path, ctl + "daemon-reload"}},
	} {
		for deny := 0; deny <= len(tc.want); deny++ {
			var listed []string
			run := func(_ context.Context, input, path string, args ...string) error {
				cmd := path + " " + strings.Join(args, " ")
				if input != "" {
					t.Fatal("privileged input")
				}
				if cmd == "/usr/bin/systemctl --system show --property=Version" || cmd == "/usr/bin/sudo -n -v" {
					return nil
				}
				listed = append(listed, cmd)
				if len(listed) == deny {
					return os.ErrPermission
				}
				return nil
			}
			var err error
			if tc.op == "uninstall" {
				err = (uninstallRuntime{}).systemRemovalCommands(t.Context(), run, d, "", true)
			} else {
				err = authorizeSystemLifecycle(t.Context(), run, d, systemLifecycleCommands(tc.op, tc.live))
			}
			if deny == 0 && (err != nil || !slices.Equal(tc.want, listed)) ||
				deny != 0 && (err == nil || !slices.Equal(tc.want[:deny], listed)) {
				t.Fatalf("%s denial %d: %v %v", tc.op, deny, listed, err)
			}
		}
	}
	for _, action := range []string{"disable", "enable"} {
		other := d
		other.Path = linuxSystemUnitPath(newRuntimeUUID())
		if systemUnitCommand(t.Context(), nil, other, action, false) == nil {
			t.Fatal("accepted substituted unit")
		}
	}
}

func TestSystemUpgradeHandoff(t *testing.T) {
	fields := []string{"User=" + strconv.Itoa(os.Geteuid()), "KillMode=process", "NeedDaemonReload=no", "DropInPaths="}
	if !systemServiceHandoff(fields) {
		t.Fatal("expected a same-account worker to survive unit stop")
	}
	for i, changed := range []string{"User=other", "KillMode=control-group", "NeedDaemonReload=yes", "DropInPaths=/override.conf"} {
		candidate := slices.Clone(fields)
		candidate[i] = changed
		if systemServiceHandoff(candidate) || systemServiceHandoff(slices.Delete(candidate, i, i+1)) {
			t.Fatal("accepted a changed or missing systemd property", changed)
		}
	}
}

func TestSystemUpgradeGrantRecheck(t *testing.T) {
	fx := newReplyFixture(t)
	_, bin := testUninstallInstall(t)
	if err := registerInstallScope(t.Context(), installMetadataDir(bin), fx.s); err != nil {
		t.Fatal(err)
	}
	p := fx.pairs[0]
	r := businessRuntimeFixture(t, fx, []string{runtimeUpgradeCapability})
	r.Executable = bin
	key := digest(r.APIURL)
	grant := r.Grants[p.PairID]
	grant.Confirmed = true
	r.Grants[p.PairID] = grant
	r.PolicySource = "administrator"
	r.ServiceToken, r.SupervisionRevision = newRuntimeUUID(), newRuntimeUUID()
	r.Definition = &runtimeServiceDefinition{System: true, Token: r.ServiceToken, Path: linuxSystemUnitPath(r.ServiceToken), Hash: digest("fixture")}
	if err := saveRuntimeRecord(fx.s, key, r); err != nil {
		t.Fatal(err)
	}
	scope := runtimeUpdateScope{store: fx.s, key: key, record: r}
	frame := lifecycleFrame{V: 1, Action: "upgrade", Epoch: r.Epoch, Generation: &r.Generation}
	envelope := watchRequest(t, r, p, runtimeUpgradeCapability, "send", frame)
	u := managedUpgrade{key: key, api: fx.api, frame: frame, gate: runtimeBusinessGate{Key: key, Pair: p, Envelope: envelope, Capability: runtimeUpgradeCapability}}
	unlock, err := u.lockSystemClaim(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	temporary := testStore(t)
	if err := registerInstallScope(t.Context(), installMetadataDir(bin), temporary); err != nil {
		t.Fatal(err)
	}
	if unlock, err := u.lockSystemClaim(t.Context(), scope); err == nil {
		unlock()
		t.Fatal("shared installation accepted after inspection")
	} else if err.Error() != "runtime_shared_installation" {
		t.Fatal(err)
	}
	if err := os.RemoveAll(temporary.Dir); err != nil {
		t.Fatal(err)
	}
	unlock, err = u.lockSystemClaim(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	for _, change := range []func(*runtimeRecord){
		func(r *runtimeRecord) { r.ManualStop = true },
		func(r *runtimeRecord) { r.Epoch = newRuntimeUUID() },
		func(r *runtimeRecord) { r.Generation++ },
		func(r *runtimeRecord) { r.SupervisionRevision = newRuntimeUUID() },
		func(r *runtimeRecord) { r.SystemInstallPending = true },
		func(r *runtimeRecord) { r.Grants = map[string]runtimeGrant{} },
	} {
		current := r
		change(&current)
		if err := saveRuntimeRecord(fx.s, key, current); err != nil {
			t.Fatal(err)
		}
		if unlock, err := u.lockSystemClaim(t.Context(), scope); err == nil {
			unlock()
			t.Fatal("accepted changed grant or service during stop")
		}
	}
	if err := saveRuntimeRecord(fx.s, key, r); err != nil {
		t.Fatal(err)
	}
	u.api = API{Client: &http.Client{Transport: releaseTransport(func(req *http.Request) (*http.Response, error) {
		return releaseResponse(403, nil), nil
	})}}
	if unlock, err := u.lockSystemClaim(t.Context(), scope); err == nil {
		unlock()
		t.Fatal("reused a cloud grant after revocation")
	}
}

func TestSystemUpgradeKeepsOperatorIntent(t *testing.T) {
	s, q, _ := runtimeFixture(t, "https://system-upgrade.invalid")
	key := digest(q.APIURL)
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	r.PolicySource = "administrator"
	r.ServiceToken, r.SupervisionRevision = newRuntimeUUID(), newRuntimeUUID()
	r.Definition = &runtimeServiceDefinition{System: true, Token: r.ServiceToken, Path: linuxSystemUnitPath(r.ServiceToken), Hash: digest("fixture")}
	scope := runtimeUpdateScope{store: s, key: key, record: r}
	if !scope.systemIntent(r) {
		t.Fatal("identical service rejected")
	}
	for _, mutate := range []func(*runtimeRecord){
		func(r *runtimeRecord) { r.ManualStop = true },
		func(r *runtimeRecord) { r.RetiredService = r.ServiceToken },
		func(r *runtimeRecord) { r.SystemInstallPending = true },
		func(r *runtimeRecord) { r.Recovery.CooldownUntil = 42 },
		func(r *runtimeRecord) { r.Retirement = &runtimeRetirement{} },
		func(r *runtimeRecord) { r.ServiceToken = newRuntimeUUID() },
		func(r *runtimeRecord) { r.Installation = randomID() },
		func(r *runtimeRecord) { r.Executable = "/tmp/example" },
		func(r *runtimeRecord) { r.PolicySource = "disabled" },
		func(r *runtimeRecord) { d := *r.Definition; d.Hash = digest("other"); r.Definition = &d },
	} {
		changed := r
		mutate(&changed)
		if scope.systemIntent(changed) {
			t.Fatal("changed service admitted")
		}
	}
	if err = eligibleRuntimeUpgrade(t.Context(), s, key, r, "", installProvenance{}); err == nil || err.Error() != errUpgradeAdministrator.Error() {
		t.Fatal("accepted an unverified administrator service", err)
	}
	if err = saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	if err = restoreRuntimeScopes(t.Context(), []runtimeUpdateScope{scope}, "", nil); !errors.Is(err, errUpgradeIntent) {
		t.Fatal("unprivileged restore accepted system unit", err)
	}
	r.ManualStop = true
	if err = saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	if err = restoreSystemUnits(t.Context(), []runtimeUpdateScope{scope}, "", nil); !errors.Is(err, errUpgradeIntent) {
		t.Fatal("explicit stop lost", err)
	}
}

func TestSystemUpgradeRollbackImage(t *testing.T) {
	for _, change := range []string{"none", "old", "new", "same-bytes-new-inode", "managed", "unpublished", "changed-record"} {
		t.Run(change, func(t *testing.T) {
			_, dest := testUninstallInstall(t)
			prior, err := verifiedUpgradeImage(dest)
			if err != nil {
				t.Fatal(err)
			}
			backup := filepath.Join(filepath.Dir(dest), "backup")
			data := []byte("second image")
			if platformOS == "linux" {
				if err = atomicWrite(backup, data, 0700); err != nil {
					t.Fatal(err)
				}
				if err = exchangeSystemImage(backup, dest); err != nil {
					t.Fatal(err)
				}
			} else {
				if err = os.Rename(dest, backup); err != nil {
					t.Fatal(err)
				}
				if err = atomicWrite(dest, data, 0700); err != nil {
					t.Fatal(err)
				}
			}
			id := imageFileID(dest)
			switch change {
			case "managed", "changed-record":
				err = recordUpgradeImage(dest, prior, nativeDigest(data), id)
				if err == nil && change == "changed-record" {
					err = atomicWrite(filepath.Join(installMetadataDir(dest), "image"), []byte(nativeDigest(data)+" .mobterm-cli-install.other "+id+"\n"), 0600)
				}
			case "new":
				err = os.WriteFile(dest, []byte("changed"), 0700)
			case "old":
				err = os.WriteFile(backup, []byte("changed"), 0700)
			case "same-bytes-new-inode":
				err = atomicWrite(dest, data, 0700)
			}
			if err != nil {
				t.Fatal(err)
			}
			before := imageFileID(dest)
			if change == "managed" || change == "unpublished" || change == "changed-record" {
				err = rollbackManagedSystemImage(dest, backup, id, nativeDigest(data), prior)
			} else {
				err = rollbackSystemImage(dest, backup, id, nativeDigest(data), prior)
			}
			if change != "none" && change != "managed" && change != "unpublished" {
				if err == nil || imageFileID(dest) != before {
					t.Fatal("changed image overwritten")
				}
				return
			}
			current, e := verifiedUpgradeImage(dest)
			if err != nil || e != nil || prior != current {
				t.Fatalf("lost original inode or digest: %v %v", err, e)
			}
		})
	}
}

func TestSystemUpgradeRejectsInvalidRequests(t *testing.T) {
	for _, args := range [][]string{
		{"install-system-update", "--stdin-frame", "--json"},
		{"install-system-update", "/tmp/other", "v0.0.1", digest("fixture")},
		{"install-system-update", "/tmp/other", "v0.0.1", "invalid"},
	} {
		if _, err := runtimeCommand(t.Context(), Store{}, args, strings.NewReader("")); err == nil {
			t.Fatal("unverified manager accepted")
		}
	}
}

func TestSystemUpgradeManagerPin(t *testing.T) {
	s, dest := testUninstallInstall(t)
	hash, err := runtimeBinaryDigest(dest)
	if err != nil {
		t.Fatal(err)
	}
	dir, release, err := lockRuntimeRegistry(t.Context(), dest)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	defer os.RemoveAll(dir)
	if verifiedRuntimeManager(dest, hash) {
		t.Fatal("accepted missing manager marker")
	}
	if err = rememberRuntimeBinary(s, dest); err != nil {
		t.Fatal(err)
	}
	if !verifiedRuntimeManager(dest, hash) || verifiedRuntimeManager(dest, digest("other")) {
		t.Fatal("wrong manager pin")
	}
	marker := filepath.Join(dir, "manager")
	if err = atomicWrite(marker, []byte(hash+"\nextra"), 0600); err != nil {
		t.Fatal(err)
	}
	if verifiedRuntimeManager(dest, hash) {
		t.Fatal("accepted marker with trailing data")
	}
	if err = atomicWrite(marker, []byte(hash+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if verifiedRuntimeManager(dest, hash) {
		t.Fatal("accepted non-private manager marker")
	}
}
