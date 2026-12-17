package cli

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRuntimeIdentityToleratesMetadataChanges(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		s, q, initial := runtimeFixture(t, "https://metadata.invalid")
		key := digest(q.APIURL)
		before, err := readRuntimeRecord(s, key)
		if err != nil || before.Binding == "" {
			t.Fatal("missing machine binding", err)
		}
		before.Grants["retained_pair_00001"] = runtimeGrant{Confirmed: true, Generation: 3}
		if legacy {
			before.Binding = ""
		}
		if err = saveRuntimeRecord(s, key, before); err != nil {
			t.Fatal(err)
		}
		if legacy {
			if _, err = runtimeCommand(t.Context(), s, []string{"status", "--origin", q.APIURL, "--json"}, nil); err != nil {
				t.Fatal("legacy migration", err)
			}
		}
		now := time.Now().Add(time.Minute)
		if err = os.Chtimes(filepath.Join(s.Dir, "installation.json"), now, now); err != nil {
			t.Fatal(err)
		}
		current, err := readRuntimeRecord(s, key)
		if err != nil || current.Binding == "" || runtimeSocket(current) != runtimeSocket(before) || current.Connector != before.Connector || !current.Grants["retained_pair_00001"].Confirmed {
			t.Fatal("metadata or migration changed authority", err)
		}
		status, err := manageRuntime(t.Context(), s, "status", q, false)
		if err != nil || status.ID != initial.ID || status.Reason != "" {
			t.Fatal("status", err)
		}
		if stopped, err := manageRuntime(t.Context(), s, "stop", q, true); err != nil || !stopped.ManualStop || stopped.Reason != "" {
			t.Fatal("stop", err)
		}
	}
}

func TestRuntimeIdentityMismatchIsLocalStopOnly(t *testing.T) {
	for _, scenario := range []string{"legacy", "file_replacement", "other_machine"} {
		t.Run(scenario, func(t *testing.T) {
			s, q, initial := runtimeFixture(t, "https://stale.invalid")
			key := digest(q.APIURL)
			before, err := readRuntimeRecord(s, key)
			if err != nil {
				t.Fatal(err)
			}
			before.Grants["existing_pair_00001"] = runtimeGrant{Confirmed: true, Generation: 1}
			switch scenario {
			case "legacy":
				before.Binding = ""
				before.Owner = digest("previous hostname")
			case "other_machine":
				before.Binding = digest("different machine")
				before.SupervisionRevision, before.ServiceToken = newRuntimeUUID(), newRuntimeUUID()
			case "file_replacement":
				if err = s.writeJSON("installation.json", storedInstallation{V: 1, ID: q.InstallationID}); err != nil {
					t.Fatal(err)
				}
			}
			if err = saveRuntimeRecord(s, key, before); err != nil {
				t.Fatal(err)
			}
			if _, err = readRuntimeRecord(s, key); !errors.Is(err, errRuntimeOwnerChanged) {
				t.Fatal("inherited stale credentials", err)
			}
			if !errors.Is(serviceRecordError(err), errServiceInactive) {
				t.Fatal("stale service allowed to retry")
			}
			if _, err = manageRuntime(t.Context(), s, "status", q, false); !errors.Is(err, errRuntimeOwnerChanged) {
				t.Fatal("managed access admitted", err)
			}
			local := func(op string) (runtimeStatus, error) {
				v, err := runtimeCommand(t.Context(), s, []string{op, "--stdin-frame", "--json"}, bytes.NewReader(framed(q)))
				result, _ := v.(runtimeStatus)
				return result, err
			}
			status, err := local("status")
			if err != nil || status.Reason != "runtime_identity_changed" || len(status.RuntimeCapabilities) != 0 || status.ID != initial.ID {
				t.Fatal("local inspection", err)
			}
			q.Generation = &initial.Generation
			q.OperationID = newRuntimeUUID()
			if _, err = local("start"); !errors.Is(err, errRuntimeOwnerChanged) {
				t.Fatal("stale start admitted", err)
			}
			q.RuntimeID = newRuntimeUUID()
			if _, err = local("stop"); err == nil {
				t.Fatal("wrong target stopped")
			}
			q.RuntimeID = initial.ID
			stopped, err := local("stop")
			if err != nil || !stopped.ManualStop || stopped.Generation != initial.Generation+1 {
				t.Fatal("stop failed", err)
			}
			if stopped.CleanupPending != (before.ServiceToken != "") {
				t.Fatal("service cleanup pending not reported")
			}
			if retry, err := local("stop"); err != nil || retry.Generation != stopped.Generation {
				t.Fatal("duplicated stop", err)
			}
			current, err := readRuntimeRecord(s, key)
			if !errors.Is(err, errRuntimeOwnerChanged) || current.Owner != before.Owner || current.Binding != before.Binding || current.Connector != before.Connector || !current.ManualStop || !current.Grants["existing_pair_00001"].Confirmed {
				t.Fatal("stop changed stale ownership", err)
			}
		})
	}
}
