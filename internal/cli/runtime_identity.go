package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// The machine identifier never leaves the local process. The fallback keeps
// minimal systems without a machine ID usable, with the legacy rename limit.
var runtimeMachine = sync.OnceValue(func() string {
	if id := localRuntimeMachineID(); id != "" {
		return digest("mobterm.runtime.host.v1\n" + id)
	}
	if name, err := os.Hostname(); err == nil && name != "" {
		return digest("mobterm.runtime.hostname.v1\n" + name)
	}
	return ""
})

// Keep Owner unchanged for the lifetime registration and authenticated IPC
// socket of an already running daemon. Persistent authority separately binds
// the local machine, account, private store, installation file and its ID.
// A change of timestamp alone cannot transfer any of those objects.
func runtimeBinding(s Store, r runtimeRecord) (string, error) {
	gen, err := installationIdentity(s, installationChangeTime, func(unix.Stat_t) string { return "file" })
	if err != nil || !opaqueID.MatchString(r.Installation) || !strings.HasSuffix(gen, "."+r.Installation) {
		return "", errors.New("runtime_store_unverified")
	}
	machine := runtimeMachine()
	if machine == "" {
		return "", errors.New("runtime_host_unverified")
	}
	return digest(fmt.Sprintf("runtime.scope.v1\n%s\n%d\n%s\n%s", machine, os.Geteuid(), gen, r.Owner)), nil
}

var errRuntimeOwnerChanged = errors.New("runtime_identity_changed")

// Upgrade verified legacy records under the store lock. A pre-existing
// mismatch is not proof that the old grants belong to this machine.
func migrateRuntimeBinding(ctx context.Context, s Store, key string) (runtimeRecord, error) {
	unlock, err := s.lock(ctx)
	if err != nil {
		return runtimeRecord{}, err
	}
	defer unlock()
	r, err := readRuntimeRecord(s, key)
	if err != nil || r.Binding != "" {
		return r, err
	}
	r.Binding, err = runtimeBinding(s, r)
	if err == nil {
		if owner, e := runtimeOwner(s); e != nil || owner != r.Owner {
			return r, errors.New("runtime_generation_changed")
		}
		err = saveRuntimeRecord(s, key, r)
	}
	return r, err
}

// A trusted local command or direct SSH request can inspect a stale private
// record or persist an explicit stop. It cannot use the old connector, act
// on manager jobs or carry over grants. Managed requests never enter here.
func inspectDetachedIdentity(ctx context.Context, s Store, key string, r runtimeRecord, op string, q runtimeRequest, interactive bool) (runtimeStatus, error) {
	var status runtimeStatus
	if op == "stop" {
		if interactive {
			generation := r.Generation
			q.RuntimeID, q.OperationID, q.Generation = r.ID, randomID(), &generation
		}
		if q.RuntimeID != r.ID || q.Generation == nil {
			return status, errors.New("runtime_generation_changed")
		}
		raw, _ := json.Marshal(q)
		content := digest("stop\n" + string(raw))
		if r.LastOperation == q.OperationID {
			if r.LastDigest != content || !r.ManualStop {
				return status, errors.New("runtime_operation_conflict")
			}
		} else {
			if *q.Generation != r.Generation {
				return status, errors.New("runtime_generation_changed")
			}
			unlock, err := s.lock(ctx)
			if err != nil {
				return status, err
			}
			current, err := readRuntimeRecord(s, key)
			if !errors.Is(err, errRuntimeOwnerChanged) || current.ID != r.ID || current.Installation != r.Installation || current.Owner != r.Owner || current.Generation != r.Generation || current.Binding != r.Binding || current.ServiceToken != r.ServiceToken {
				unlock()
				return status, errors.New("runtime_generation_changed")
			}
			current.ManualStop = true
			current.fenceService()
			current.Generation++
			current.LastOperation, current.LastDigest = q.OperationID, content
			err = saveRuntimeRecord(s, key, current)
			unlock()
			if err != nil {
				return status, err
			}
			r = current
		}
		if held, err := runtimeHeld(s, key); err != nil {
			return status, err
		} else if held {
			if err = waitRuntimeExit(ctx, s, key, r); err != nil {
				return status, err
			}
		}
	}
	live, err := observeRuntime(s, key, r)
	status = runtimeProjection(ctx, s, key, r, live, err != nil)
	status.Reason = errRuntimeOwnerChanged.Error()
	status.RuntimeCapabilities = nil
	status.BusinessProtocols = nil
	status.ConfirmEnrollment = false
	return status, nil
}
