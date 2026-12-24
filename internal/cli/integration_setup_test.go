package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func allIntegrationReceipt(t *testing.T, check bool, code int) reconcileReceipt {
	t.Helper()
	args := []string{"hooks", "reconcile", "--all", "--json"}
	if check {
		args = append(args, "--check")
	}
	var out, diag bytes.Buffer
	got := run(args, nil, &out, &diag)
	var receipt reconcileReceipt
	if got != code || diag.Len() != 0 || !decodeUpgradeReceipt(out.Bytes(), &receipt) || !check && !receipt.validUpgrade(receipt.CLIPath, version, code) {
		t.Fatalf("setup exit=%d state=%+v diagnostic=%q", got, receipt, diag.String())
	}
	return receipt
}

func TestAllIntegrationSetup(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	preview := allIntegrationReceipt(t, true, 0)
	if len(preview.Agents) != len(agentAdapters) || !preview.RequiresAction {
		t.Fatal(preview)
	}
	for _, a := range preview.Agents {
		if a.Status != "available" {
			t.Fatal(a)
		}
	}
	for _, dir := range []string{s.Dir, os.Getenv("CODEX_HOME"), os.Getenv("CLAUDE_CONFIG_DIR"), os.Getenv("OPENCODE_CONFIG_DIR"), os.Getenv("PI_CODING_AGENT_DIR"), filepath.Join(os.Getenv("HOME"), ".gemini")} {
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("preview wrote files", dir, err)
		}
	}
	applied := allIntegrationReceipt(t, false, 0)
	if len(applied.Agents) != len(agentAdapters) {
		t.Fatal(applied)
	}
	for _, a := range applied.Agents {
		for _, part := range a.Components {
			if part.Status != "updated" {
				t.Fatal(a)
			}
		}
	}
	saved := map[string]os.FileInfo{}
	for _, spec := range agentAdapters {
		names, err := integrationPaths(s, applied.CLIPath, spec.name)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range names {
			if st, e := os.Stat(name); e == nil {
				saved[name] = st
			}
		}
	}
	for _, a := range allIntegrationReceipt(t, false, 0).Agents {
		if a.Status != "current" {
			t.Fatal(a)
		}
	}
	for name, st := range saved {
		now, err := os.Stat(name)
		if err != nil || !os.SameFile(st, now) || !st.ModTime().Equal(now.ModTime()) {
			t.Fatal("rewrote current file", name)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"hooks", "uninstall", "--agent", "claude", "--json"}, nil, &stdout, &stderr); code != 0 {
		t.Fatal(stderr.String())
	}
	if disabled, err := integrationOptedOut(s, "claude"); err != nil || !disabled {
		t.Fatal(disabled, err)
	}
	if a := allIntegrationReceipt(t, false, 0).Agents[1]; a.Status != "skipped" || nativeHooksInstalled(s, "claude") {
		t.Fatal(a)
	}
	if code := run([]string{"hooks", "install", "--agent", "claude", "--json"}, nil, &stdout, &stderr); code != 0 {
		t.Fatal(stderr.String())
	}
	if disabled, err := integrationOptedOut(s, "claude"); err != nil || disabled {
		t.Fatal(disabled, err)
	}
	if a := allIntegrationReceipt(t, false, 0).Agents[1]; a.Status != "current" {
		t.Fatal(a)
	}
}

func TestAllIntegrationSetupPreservesDisabledAndMissing(t *testing.T) {
	s, bin := discoveryEnvironment(t)
	if err := os.Remove(filepath.Join(bin, "omp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(bin, "agy")); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		filepath.Join(os.Getenv("CODEX_HOME"), "config.toml"):            "[features]\nhooks=false\n",
		filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "settings.json"):   `{"disableAllHooks":true}`,
		filepath.Join(os.Getenv("PI_CODING_AGENT_DIR"), "settings.json"): `{"extensions":["-extensions/mobterm-jumpto.ts"]}`,
	} {
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		writeLayoutFile(t, name, []byte(data), 0600)
	}
	for _, check := range []bool{true, false} {
		r := allIntegrationReceipt(t, check, 2)
		if len(r.Agents) != 4 {
			t.Fatal(r)
		}
		for _, i := range []int{0, 1, 3} {
			for _, c := range r.Agents[i].Components {
				if c.Reason != "disabled" {
					t.Fatal(c)
				}
				if found, err := reconcileCandidate(s, r.Agents[i].Agent, c.Component); err != nil || found {
					t.Fatal("disabled integration was installed", err)
				}
			}
		}
	}
	if !nativeHooksInstalled(s, "opencode") {
		t.Fatal("independent install skipped")
	}
}

func TestAllIntegrationSetupLegacy(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureDir(s.Dir, true); err != nil {
		t.Fatal(err)
	}
	path, _ := configPath("codex")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	before, record, err := editCodex([]byte("notify = ['user-notifier']\n"), "install", path, exe, HookRecord{})
	if err != nil || s.writeJSON("hooks-codex.json", record) != nil {
		t.Fatal(err)
	}
	writeLayoutFile(t, path, before, 0600)
	claude, _ := configPath("claude")
	if err := ensureDir(filepath.Dir(claude), false); err != nil {
		t.Fatal(err)
	}
	previous, owner, err := editClaude(nil, "install", claude, exe, HookRecord{})
	if err != nil {
		t.Fatal(err)
	}
	writeLayoutFile(t, claude, previous, 0600)
	// A file alone cannot prove the existing commands belong to us.
	for _, check := range []bool{true, false} {
		if r := installNewComponent(t.Context(), s, "claude", "hooks", exe, check); r.Status != "attention" {
			t.Fatal(r)
		}
		if data, err := os.ReadFile(claude); err != nil || !bytes.Equal(data, previous) {
			t.Fatal("unowned commands changed", err)
		}
	}
	var doc struct {
		Hooks map[string]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(previous, &doc); err != nil {
		t.Fatal(err)
	}
	delete(doc.Hooks, "Elicitation")
	delete(owner.ClaudeOwned, "Elicitation")
	previous, err = json.Marshal(doc)
	if err != nil || s.writeJSON("hooks-claude.json", owner) != nil {
		t.Fatal("legacy hooks fixture", err)
	}
	writeLayoutFile(t, claude, previous, 0600)
	legacy := nativeHookRecord{V: 1, Agent: "claude", Path: claude, Store: s.Dir, Revision: 1, Executable: exe, HostToken: randomID(), Files: map[string]nativeOwnedFile{}}
	assets, ref, err := renderNativeAssets(s, "claude", claude, exe, legacy.HostToken)
	if err != nil {
		t.Fatal(err)
	}
	legacy.Reference = ref
	for file, data := range assets {
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		writeLayoutFile(t, file, data, 0600)
		legacy.Files[file] = nativeOwnedFile{SHA: nativeDigest(data)}
	}
	if err := s.writeJSON(nativeRecordName("claude"), legacy); err != nil {
		t.Fatal(err)
	}
	for _, check := range []bool{true, false} {
		r := allIntegrationReceipt(t, check, 0)
		for _, a := range r.Agents[:2] {
			if check && a.Status != "available" || !check && a.Status != "updated" {
				t.Fatal(a)
			}
		}
	}
	if err := s.readJSON("hooks-codex.json", &record); err != nil || record.CodexJSON == "" || len(record.Chain) != 1 || record.Chain[0] != "user-notifier" {
		t.Fatal("lost notifier chain", err)
	}
	if err := s.readJSON("hooks-claude.json", &owner); err != nil || owner.ClaudeOwned["Elicitation"] == "" {
		t.Fatal("missing Claude event", err)
	}
	var upgraded nativeHookRecord
	if err := s.readJSON(nativeRecordName("claude"), &upgraded); err != nil || !upgraded.ClaudeSkill || upgraded.HostToken != legacy.HostToken || len(upgraded.Files) != 6 || !nativeHooksInstalled(s, "claude") {
		t.Fatal("legacy Mod migration", err)
	}
	if err := os.WriteFile(claude, []byte(`{"hooks":{}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if a := allIntegrationReceipt(t, false, 0).Agents[1]; a.Components[0].Status != "skipped" {
		t.Fatal(a)
	}
	data, _ := os.ReadFile(claude)
	if !json.Valid(data) || bytes.Contains(data, []byte("mobterm")) {
		t.Fatal("restored manually removed hooks")
	}
}

func TestAllIntegrationSetupLegacyUpgradeClaim(t *testing.T) {
	s, exe := testUninstallInstall(t)
	previous := version
	version = "v1.2.3"
	t.Cleanup(func() { version = previous })
	installation, err := s.installation()
	if err != nil {
		t.Fatal(err)
	}
	p := testPair(installation, "https://upgrade.invalid")
	if err := s.savePair(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	key := digest(p.APIURL)
	if err := ensureRuntimeRecord(t.Context(), s, key, runtimeRequest{V: 1, APIURL: p.APIURL, InstallationID: installation}); err != nil {
		t.Fatal(err)
	}
	r, err := readRuntimeRecord(s, key)
	if err != nil {
		t.Fatal(err)
	}
	r.Executable, r.Epoch = exe, newRuntimeUUID()
	r.Grants[p.PairID] = runtimeGrant{Generation: 1, Confirmed: true, KeyDigest: digest(p.EncryptionKey), OperationID: newRuntimeUUID(), Capabilities: []string{runtimeUpgradeCapability}}
	if err := saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	image, err := verifiedUpgradeImage(exe)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	frame := lifecycleFrame{V: 1, Action: "upgrade", ID: newRuntimeUUID(), Installation: installation, Runtime: r.ID, Epoch: newRuntimeUUID(), Generation: &r.Generation, Expires: now + 15, ReleaseID: 10, TargetVersion: version, CurrentVersion: "v1.2.2", InstallGeneration: image.Generation}
	envelope := runtimeBusinessEnvelope{Capability: runtimeUpgradeCapability, Operation: "send", RuntimeID: r.ID, PairID: p.PairID, InstallationID: installation, CredentialGeneration: r.CredentialGeneration, GrantGeneration: 1}
	work := lifecycleWork{Frame: frame, Envelope: envelope, Image: "old", Result: lifecycleResult{V: 1, ID: frame.ID, State: "executing"}}
	claim := newManagementClaim[lifecycleWork](s, API{}, p, lifecycleJournalKind, frame.ID, frame.Expires, frame)
	j := managementJournal[lifecycleWork]{V: 1, Kind: lifecycleJournalKind, Entries: map[string]managementEntry[lifecycleWork]{claim.id: {Owner: claim.owner, Digest: claim.input, Created: now, Receipt: &work}}}
	assertClaim := func(want bool) {
		t.Helper()
		if err := j.save(s, key, lifecycleJournalKind); err != nil {
			t.Fatal(err)
		}
		if got := currentUpgradeClaim(t.Context(), s, exe, key, claim.id); got != want {
			t.Fatalf("expected claim=%v got=%v", want, got)
		}
	}
	assertClaim(true)
	command := exe + " daemon maintenance-worker " + s.Dir + " " + key + " " + claim.id
	if !legacyUpgradeSetup(t.Context(), s, exe, command) ||
		legacyUpgradeSetup(t.Context(), s, exe, command+" extra") ||
		legacyUpgradeSetup(t.Context(), s, exe, "other"+command) {
		t.Fatal("expected only the exact maintenance worker invocation")
	}
	if upgradeParent(t.Context(), exe) != "" {
		t.Fatal("unlocked ordinary invocation detected as upgrade")
	}
	unlock, err := lockImageCommand(t.Context(), []string{"upgrade"}, exe)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if legacyUpgradeSetup(t.Context(), s, exe, upgradeParent(t.Context(), exe)) {
		t.Fatal("unrelated parent detected as upgrade worker")
	}
	work.Frame.TargetVersion = "v2.0.0"
	assertClaim(false)
	work.Frame.TargetVersion = version
	work.Result.State = "completed"
	assertClaim(false)
	work.Result.State = "executing"
	delete(r.Grants, p.PairID)
	if err := saveRuntimeRecord(s, key, r); err != nil {
		t.Fatal(err)
	}
	assertClaim(false)
}

func TestAllIntegrationSetupPurge(t *testing.T) {
	s, bin := testUninstallInstall(t)
	if err := registerInstallScope(t.Context(), installMetadataDir(bin), s); err != nil {
		t.Fatal(err)
	}
	if err := setIntegrationOptOut(t.Context(), s, "pi", true); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Dir, integrationPreferenceFile("pi"))
	plan := inventoryUninstall(t.Context(), s, bin, "purge", newRuntimeUUID())
	if len(plan.Blockers) > 0 || plan.remove[path] == "" {
		t.Fatal("preference missing from purge plan", plan.Blockers)
	}
	if err := os.WriteFile(path, []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	plan = inventoryUninstall(t.Context(), s, bin, "purge", newRuntimeUUID())
	if len(plan.Blockers) == 0 || plan.remove[path] != "" {
		t.Fatal("unrecognized file included in purge plan")
	}
}

func TestAllIntegrationSetupLegacyUpgradePreference(t *testing.T) {
	for command, want := range map[string]bool{
		"mobterm-cli upgrade":                         false,
		"mobterm-cli upgrade --with-integrations":     false,
		"mobterm-cli upgrade --version v1.2.3 --json": false,
		"/home/user with spaces/.local/bin/mobterm-cli upgrade --with-integrations=false --version v1.2.3": true,
		"./mobterm-cli upgrade -with-integrations=0":                                                       true,
		"mobterm-cli upgrade --with-integrations=false --with-integrations":                                false,
		"other upgrade --with-integrations=false":                                                          false,
	} {
		if got := legacyUpgradeOptOut(command); got != want {
			t.Fatalf("%s: got %t", command, got)
		}
	}
}

func TestAllIntegrationSetupAdmission(t *testing.T) {
	for _, tc := range []struct {
		args  []string
		write bool
	}{
		{[]string{"--all", "--check=true", "--json"}, false},
		{[]string{"--check", "--all", "--check=false"}, true},
		{[]string{"--all", "--json"}, true},
		{[]string{"--check", "--json"}, false},
	} {
		if uninstallAdmissionRequired(append([]string{"hooks", "reconcile"}, tc.args...)) != tc.write {
			t.Fatal("unexpected installation lock decision", tc.args)
		}
	}
}
