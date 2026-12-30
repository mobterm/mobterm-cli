package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestOMPProfileAndDataRoots(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	home := os.Getenv("HOME")
	shared := os.Getenv("PI_CODING_AGENT_DIR")
	xdg := filepath.Join(home, "data")
	t.Setenv("XDG_DATA_HOME", xdg)
	t.Setenv("PI_CONFIG_DIR", "")
	t.Setenv("PI_PROFILE", "other")
	t.Setenv("OMP_PROFILE", "")
	assertPaths := func(root, data string) {
		t.Helper()
		if asset, err := nativeConfigPath("omp"); err != nil || asset != filepath.Join(root, "extensions", "mobterm-omp.ts") {
			t.Fatal("wrong extension path", asset, err)
		}
		if sessions, err := ompSessionsDirectory(); err != nil || sessions != filepath.Join(data, "sessions") {
			t.Fatal("wrong sessions path", sessions, err)
		}
	}
	assertPaths(shared, shared)
	root := filepath.Join(home, ".omp", "agent")
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(home, ".omp", "profiles", "other", "agent"))
	assertPaths(root, root)
	if !slices.Contains(runtimeEnvironment(s), "OMP_PROFILE=default") {
		t.Fatal("explicit default profile lost")
	}
	t.Setenv("PI_CODING_AGENT_DIR", "")
	assertPaths(root, root)
	if err := os.MkdirAll(filepath.Join(xdg, "omp"), 0700); err != nil {
		t.Fatal(err)
	}
	migrated := runtime.GOOS == "linux" || runtime.GOOS == "darwin"
	if migrated {
		assertPaths(root, filepath.Join(xdg, "omp"))
	}
	t.Setenv("OMP_PROFILE", "work")
	t.Setenv("PI_CONFIG_DIR", ".custom")
	t.Setenv("PI_CODING_AGENT_DIR", shared)
	root = filepath.Join(home, ".custom", "profiles", "work", "agent")
	assertPaths(root, root)
	env := runtimeEnvironment(s)
	if !slices.Contains(env, "OMP_PROFILE=work") || !slices.Contains(env, "PI_CONFIG_DIR=.custom") {
		t.Fatal("supervised profile lost")
	}
	profile := filepath.Join(xdg, "omp", "profiles", "work")
	if err := os.MkdirAll(profile, 0700); err != nil {
		t.Fatal(err)
	}
	if migrated {
		assertPaths(root, profile)
	}
	for _, invalid := range []string{"../outside", "con", "a.", "Upper", strings.Repeat("a", 65)} {
		t.Setenv("OMP_PROFILE", invalid)
		if _, err := ompAgentDirectory(); err == nil || !slices.Contains(runtimeEnvironment(s), "OMP_PROFILE=.") {
			t.Fatal("invalid profile accepted")
		}
	}
}

func TestOMPProbeAndExtensionLifecycle(t *testing.T) {
	s, bin := discoveryEnvironment(t)
	t.Setenv("OMP_PROFILE", "")
	t.Setenv("PI_CONFIG_DIR", "")
	if err := os.Remove(filepath.Join(bin, "agy")); err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	change := func(action string) error {
		receipt, err := changeManagedHooks(t.Context(), s, "omp", action, false, exe)
		if err == nil && action == "install" && receipt["activation"] != "restart_required" {
			t.Fatal("missing restart hint")
		}
		return err
	}
	path, err := nativeConfigPath("omp")
	if err != nil {
		t.Fatal(err)
	}
	entry := filepath.Join(bin, "omp")
	writeLayoutFile(t, entry, []byte("#!/usr/bin/env bun\n"), 0700)
	bun := filepath.Join(bin, "bun")
	for _, banner := range []string{"19.8.14", "omp/v19.8.14", "omp/19.8.13", "omp/19.8.14"} {
		writeLayoutFile(t, bun, []byte("#!/bin/sh\n[ \"$1\" = "+shellQuote(entry)+" ] && [ \"$2\" = --version ] && echo "+shellQuote(banner)+"\n"), 0700)
		if banner != "omp/19.8.14" {
			if change("install") == nil {
				t.Fatal("unsupported version accepted", banner)
			}
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatal("configuration written before probe")
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	pi, _ := nativeConfigPath("pi")
	writeLayoutFile(t, pi, []byte("leave unrelated Pi extension alone"), 0600)
	writeLayoutFile(t, path, []byte("user asset"), 0600)
	if change("install") == nil {
		t.Fatal("claimed unowned asset")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := change("install"); err != nil {
			t.Fatal(err)
		}
	}
	if !nativeHooksInstalled(s, "omp") || inspectHook(s, "omp").ConfigurationState != "complete" {
		t.Fatal("extension not installed")
	}
	r := runReconcileTest(t, false, 0)
	if len(r.Agents) != 5 || r.Agents[4].Agent != "omp" || r.Agents[4].Status != "current" || !r.validUpgrade(r.CLIPath, r.CLIVersion, 0) {
		t.Fatal("OMP-only optional receipt invalid", r)
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte("__MOBTERM_")) || !bytes.Contains(data, []byte(`"notify", "--source", "omp"`)) {
		t.Fatal("extension was not rendered")
	}
	writeLayoutFile(t, path, []byte("edited"), 0600)
	if change("install") == nil || change("uninstall") == nil || nativeHooksInstalled(s, "omp") {
		t.Fatal("accepted modified asset")
	}
	writeLayoutFile(t, path, data, 0600)
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
	status := map[string]any{}
	addStatusDiagnostics(t.Context(), s, "", status)
	if status["health"].(map[string]agentHealth)["omp"].ConfigurationState != "complete" {
		t.Fatal("orphaned extension hidden")
	}
	if err := change("uninstall"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("owned extension not removed")
	}
	if data, err := os.ReadFile(pi); err != nil || string(data) != "leave unrelated Pi extension alone" {
		t.Fatal("Pi asset changed")
	}
}

func TestOMPVerifiedCompletion(t *testing.T) {
	s, _ := discoveryEnvironment(t)
	for _, name := range []string{"MOBTERM_MANAGED_AGENT", "OMP_PROFILE", "PI_CONFIG_DIR", "TMUX", "HERDR_PANE_ID"} {
		t.Setenv(name, "")
	}
	exe, _ := os.Executable()
	if err := changeHooks(t.Context(), s, "omp", "install", "", exe, true); err != nil {
		t.Fatal(err)
	}
	var record nativeHookRecord
	if err := s.readJSON(nativeRecordName("omp"), &record); err != nil {
		t.Fatal(err)
	}
	event := map[string]string{"event": "agent_end", "runtime_version": agentCompatibilities["omp"].reference, "session_id": "019ea9ea-ad4c-7a47-8740-73379256d94e", "leaf_id": "leaf1", "host_token": record.HostToken}
	payload := func() string { data, _ := json.Marshal(event); return string(data) }
	for key, bad := range map[string]string{"event": "tool_call", "runtime_version": "19.8.13", "session_id": "latest", "leaf_id": "", "host_token": randomID()} {
		value := event[key]
		event[key] = bad
		if notify(t.Context(), s, API{}, "omp", []byte(payload())) == nil {
			t.Fatal("accepted invalid", key)
		}
		event[key] = value
	}
	t.Setenv("MOBTERM_MANAGED_AGENT", "omp")
	if err := notify(t.Context(), s, API{}, "omp", []byte(payload())); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MOBTERM_MANAGED_AGENT", "")
	first := payload()
	event["leaf_id"] = "leaf2"
	verifyTerminalCompletions(t, s, "omp", first, first, payload())
}
