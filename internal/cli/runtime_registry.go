package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
)

// A local status query reserves an identity so that the next SSH command
// can name it. It does not adopt the executable. Accept only that initial
// state, bound to this store, without using its connector as authority.
func unusedRuntimeOrigin(s Store, key string, catalog doctorCatalog) bool {
	if catalog.identityErr != nil || catalog.pairsErr != nil {
		return false
	}
	for id, p := range catalog.pairs {
		if catalog.pairReason(id, p) != "" || digest(strings.TrimSuffix(p.APIURL, "/")) == key {
			return false
		}
	}
	installation := catalog.installation
	var raw json.RawMessage
	var r runtimeRecord
	if !bodyHashPattern.MatchString(key) || doctorReadJSON(runtimeStateFile(s, key), 64<<10, &raw) != nil ||
		interactionJSON(raw, &r) != nil || !validRuntimeOrigin(r.APIURL) || digest(r.APIURL) != key ||
		!runtimeBusinessUUID(r.ID) || !bodyHashPattern.MatchString(r.Owner) || r.Installation != installation ||
		r.ConnectorIssuedAt <= 0 || len(r.Connector) != 43 || r.CredentialGeneration < 0 || r.CredentialGeneration > 1 {
		return false
	}
	binding, err := runtimeBinding(s, r)
	if err != nil || !reflect.DeepEqual(r, runtimeRecord{
		V: 1, APIURL: r.APIURL, Owner: r.Owner, Binding: binding, ID: r.ID, Installation: installation,
		Connector: r.Connector, CredentialGeneration: r.CredentialGeneration, ConnectorIssuedAt: r.ConnectorIssuedAt,
		Grants: map[string]runtimeGrant{},
	}) {
		return false
	}
	// Never create a lock or wait for a live process during inspection.
	f, err := doctorPrivateFile(runtimeLockPath(s, key))
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	return syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) == nil
}

// Lifetime registrations span private config roots but are local to this UID,
// boot and executable path. The kernel releases the lock even after SIGKILL.
func runtimeRegistryPath(binary string) (string, error) {
	parent, err := filepath.EvalSymlinks(filepath.Dir(binary))
	if err != nil || !filepath.IsAbs(parent) {
		return "", errors.New("runtime_binary_unverified")
	}
	tmp := "/tmp"
	if platformOS == "darwin" {
		tmp = "/private/tmp"
	}
	return filepath.Join(tmp, fmt.Sprintf("mobterm-runtime-%d", os.Geteuid()), digest(filepath.Join(parent, filepath.Base(binary)))), nil
}

func lockRuntimeRegistry(ctx context.Context, binary string) (string, func(), error) {
	dir, err := runtimeRegistryPath(binary)
	if err != nil {
		return "", nil, err
	}
	if err = ensureDir(dir, true); err != nil {
		return "", nil, err
	}
	if err = doctorDirectory(filepath.Dir(dir)); err != nil {
		return "", nil, err
	}
	if err = doctorDirectory(dir); err != nil {
		return "", nil, err
	}
	unlock, err := lockFile(ctx, filepath.Join(filepath.Dir(dir), ".control"))
	return dir, unlock, err
}

type runtimeRegistration struct {
	Dir string `json:"dir"`
	Key string `json:"key"`
	ID  string `json:"runtime_id"`
}

func registerRuntimeProcess(s Store, key string, r runtimeRecord) (func(), error) {
	dir, err := runtimeRegistryPath(r.Executable)
	if err != nil {
		return nil, err
	}
	if err = doctorDirectory(dir); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "instance-"+digest(r.Owner+"\n"+r.ID))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("runtime_registration_busy")
	}
	if err = f.Truncate(0); err == nil {
		err = json.NewEncoder(f).Encode(runtimeRegistration{s.Dir, key, r.ID})
	}
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	// Control operations wait for the local lifetime lock before starting a
	// replacement. Release the registration first while that lock is held.
	return func() { _ = os.Remove(path); _ = f.Close() }, nil
}

func liveRuntimeInventory(ctx context.Context, dir string) ([]runtimeUpdateScope, error) {
	names, err := doctorRecordNames(ctx, dir, 512, func(s string) bool { return strings.HasPrefix(s, "instance-") })
	if err != nil {
		return nil, err
	}
	var active []runtimeUpdateScope
	for _, name := range names {
		path := filepath.Join(dir, name)
		f, e := doctorPrivateFile(path)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return nil, e
		}
		e = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		if e == nil {
			// Stale receipt from a crashed process; a new start holds the
			// registry control lock before it can register any replacement.
			_ = os.Remove(path)
			f.Close()
			continue
		}
		f.Close()
		if !errors.Is(e, syscall.EWOULDBLOCK) {
			return nil, e
		}
		var reg runtimeRegistration
		if e = doctorReadJSON(path, 8192, &reg); errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil || !filepath.IsAbs(reg.Dir) || !bodyHashPattern.MatchString(reg.Key) {
			return nil, errors.New("runtime_live_scope_unverified")
		}
		s := Store{Dir: reg.Dir}
		r, e := readRuntimeRecord(s, reg.Key)
		if e != nil || r.ID != reg.ID {
			return nil, errors.New("runtime_live_scope_unverified")
		}
		got, e := runtimeRegistryPath(r.Executable)
		if e != nil || got != dir {
			return nil, errors.New("runtime_binary_unverified")
		}
		live, e := observeRuntime(s, reg.Key, r)
		if e != nil {
			return nil, errors.New("runtime_running_version_unverified")
		}
		if live != nil {
			active = append(active, runtimeUpdateScope{store: s, key: reg.Key, record: r, version: live.Version, relayConnected: live.RelayConnected})
		}
	}
	// Session jobs can be between OS-managed restarts without a live process
	// registration. Never swap their executable until the manager is quiesced.
	sessions, e := doctorRecordNames(ctx, dir, 512, func(n string) bool { return strings.HasPrefix(n, "session-") })
	if e != nil {
		return nil, e
	}
	liveSessions := make(map[string]bool)
	for _, scope := range active {
		if scope.record.ServiceToken != "" {
			liveSessions[scope.record.ServiceToken] = true
		}
	}
	for _, name := range sessions {
		token := strings.TrimPrefix(name, "session-")
		if !opaqueID.MatchString(token) || !liveSessions[token] {
			return nil, errors.New("runtime_recovery_in_progress_stop_first")
		}
	}
	return active, nil
}

// A live installer keeps the read end of its private guard FIFO open until
// after the executable swap. O_NONBLOCK distinguishes an abandoned FIFO after
// a crash (ENXIO) without opening any process, sending data or inspecting PIDs.
func checkRuntimeInstallerGuard(binary string) error {
	if filepath.Base(binary) != "mobterm-cli" {
		return nil
	}
	dir := filepath.Dir(binary)
	f, err := os.Open(dir)
	if err != nil {
		return errors.New("runtime_install_directory_unverified")
	}
	defer f.Close()
	for {
		names, e := f.Readdirnames(128)
		for _, name := range names {
			if !strings.HasPrefix(name, ".mobterm-cli-install.") || !strings.HasSuffix(name, ".runtime-guard") {
				continue
			}
			path := filepath.Join(dir, name)
			info, err := os.Lstat(path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
				return errors.New("runtime_install_guard_unverified")
			}
			guard, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENXIO) {
				continue
			}
			if err != nil {
				return errors.New("runtime_install_guard_unverified")
			}
			guard.Close()
			return errors.New("runtime_update_in_progress")
		}
		if errors.Is(e, io.EOF) {
			return nil
		}
		if e != nil {
			return errors.New("runtime_install_directory_unverified")
		}
	}
}
