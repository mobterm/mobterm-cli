package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"
)

type Pair struct {
	SetupPacket
	Status         string `json:"status"`
	PendingSince   int64  `json:"pending_since,omitempty"`
	QuarantinedAt  int64  `json:"quarantined_at,omitempty"`
	NextCheckAt    int64  `json:"next_check_at,omitempty"`
	RetryNotBefore int64  `json:"retry_not_before,omitempty"`
}
type Store struct{ Dir string }

func defaultStore() (Store, error) {
	d := os.Getenv("MOBTERM_CONFIG_DIR")
	if d == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return Store{}, err
		}
		d = filepath.Join(h, ".config", "mobterm")
	}
	a, err := filepath.Abs(d)
	if err != nil {
		return Store{}, err
	}
	// Pin user-owned aliases above the private store once per invocation.
	// Preserve the spelling of supported system aliases and never redirect
	// the private leaf itself.
	if nativeRealParents(a) != nil {
		parent, err := userConfigTarget(filepath.Dir(a))
		if err != nil {
			return Store{}, err
		}
		a = filepath.Join(parent, filepath.Base(a))
	}
	return Store{a}, nil
}
func ensureDir(path string, private bool) error {
	i, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err = ensureDir(filepath.Dir(path), false); err != nil {
			return err
		}
		if err = os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		i, err = os.Lstat(path)
	}
	if err != nil {
		return err
	}
	if !i.IsDir() || i.Mode()&os.ModeSymlink != 0 {
		return errors.New("configuration path is not a real directory")
	}
	if private && i.Mode().Perm()&0077 != 0 {
		return errors.New("configuration directory must have mode 0700")
	}
	return nil
}
func secureRead(path string, limit int64) ([]byte, error) {
	data, _, err := secureReadWithMode(path, limit)
	return data, err
}

// Read content and permissions from the same no-follow, regular-file handle.
func secureReadWithMode(path string, limit int64) ([]byte, os.FileMode, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	i, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if !i.Mode().IsRegular() {
		return nil, 0, diagnosticError("unsafe_file_type", errors.New("configuration is not a regular file"))
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, 0, err
	}
	if int64(len(b)) > limit {
		return nil, 0, diagnosticError("config_too_large", errors.New("configuration exceeds size limit"))
	}
	return b, i.Mode().Perm(), nil
}
func atomicWrite(path string, data []byte, mode os.FileMode) error {
	if i, err := os.Lstat(path); err == nil {
		if !i.Mode().IsRegular() {
			return errors.New("refusing non-regular destination")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".mobterm-write-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if err = f.Chmod(mode.Perm()); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(name, path); err != nil {
		return err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
func (s Store) lock(ctx context.Context) (func(), error) {
	if err := ensureDir(s.Dir, true); err != nil {
		return nil, err
	}
	return s.lockData(ctx, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX)
}
func lockFile(ctx context.Context, path string) (func(), error) {
	return lockFileWait(ctx, path, false)
}

// Queue same-process writers before opening an FD. Only the head polls the
// cross-process flock, so a fresh observer cannot repeatedly pass a writer.
type storeLockQueue struct {
	slot  chan struct{}
	users int
}

var storeQueues = struct {
	sync.Mutex
	paths map[string]*storeLockQueue
}{paths: make(map[string]*storeLockQueue)}

func enterStoreQueue(ctx context.Context, path string) (func(), error) {
	storeQueues.Lock()
	q := storeQueues.paths[path]
	if q == nil {
		q = &storeLockQueue{slot: make(chan struct{}, 1)}
		storeQueues.paths[path] = q
	}
	if q.users >= 128 {
		storeQueues.Unlock()
		return nil, errors.New("configuration busy")
	}
	q.users++
	storeQueues.Unlock()
	leave := func() {
		storeQueues.Lock()
		defer storeQueues.Unlock()
		q.users--
		if q.users == 0 {
			delete(storeQueues.paths, path)
		}
	}
	select {
	case q.slot <- struct{}{}:
		return func() { <-q.slot; leave() }, nil
	case <-ctx.Done():
		leave()
		return nil, errors.New("configuration busy")
	}
}

// A writer waiting for the data lock holds a short-lived exclusive flock on
// the existing config directory. A process releasing and reacquiring .lock
// must pass this gate again. No queue files survive an interrupted command.
// Only the general store uses this gate: independent bucket locks can nest
// store transactions and must never contend on the same gate.
func (s Store) lockData(ctx context.Context, flags, mode int) (func(), error) {
	path := filepath.Join(s.Dir, ".lock")
	if mode == syscall.LOCK_SH {
		return s.lockThroughDirectory(ctx, path, flags, mode)
	}
	leave, err := enterStoreQueue(ctx, path)
	if err != nil {
		return nil, err
	}
	unlock, err := s.lockThroughDirectory(ctx, path, flags, mode)
	if err != nil {
		leave()
		return nil, err
	}
	return func() { unlock(); leave() }, nil
}

func (s Store) lockThroughDirectory(ctx context.Context, path string, flags, mode int) (func(), error) {
	gate, err := os.OpenFile(s.Dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	defer gate.Close()
	if err = waitFlock(ctx, gate, syscall.LOCK_EX, 2*time.Millisecond); err != nil {
		return nil, err
	}
	return lockPath(ctx, path, flags, mode, 2*time.Millisecond)
}

func lockFileWait(ctx context.Context, path string, queued bool) (func(), error) {
	if !queued {
		return lockPath(ctx, path, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX, 20*time.Millisecond)
	}
	leave, err := enterStoreQueue(ctx, path)
	if err != nil {
		return nil, err
	}
	unlock, err := lockPath(ctx, path, os.O_CREATE|os.O_RDWR, syscall.LOCK_EX, 2*time.Millisecond)
	if err != nil {
		leave()
		return nil, err
	}
	return func() { unlock(); leave() }, nil
}

func lockPath(ctx context.Context, path string, flags, mode int, interval time.Duration) (func(), error) {
	if ctx.Err() != nil {
		return nil, errors.New("command_budget_exhausted")
	}
	f, err := os.OpenFile(path, flags|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = waitFlock(ctx, f, mode, interval); err != nil {
		f.Close()
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

func waitFlock(ctx context.Context, f *os.File, mode int, interval time.Duration) error {
	var tick *time.Ticker
	defer func() {
		if tick != nil {
			tick.Stop()
		}
	}()
	for ctx.Err() == nil {
		err := syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB)
		if err == nil {
			if ctx.Err() != nil {
				break
			}
			return nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN && err != syscall.EINTR {
			return err
		}
		if tick == nil {
			tick = time.NewTicker(interval)
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
	return errors.New("configuration busy")
}
func (s Store) readJSON(name string, v any) error {
	b, err := secureRead(filepath.Join(s.Dir, name), 2*1024*1024)
	if err != nil {
		return err
	}
	switch v.(type) {
	case *HookRecord, *nativeHookRecord:
		return decodeIntegrationRecord(b, v)
	}
	return json.Unmarshal(b, v)
}

// Ownership and recovery require an unambiguous object at every level.
func decodeIntegrationRecord(data []byte, target any) error {
	root, err := parseJSONC(data)
	if err != nil || ambiguousRecordFields(root, reflect.TypeOf(target).Elem()) || json.Unmarshal(data, target) != nil {
		return diagnosticError("record_invalid", errors.New("invalid integration record"))
	}
	return nil
}

// encoding/json matches tagged struct fields case-insensitively, while map
// keys (such as event names and asset paths) retain their exact spelling.
func ambiguousRecordFields(node *jsoncNode, schema reflect.Type) bool {
	switch schema.Kind() {
	case reflect.Pointer:
		return ambiguousRecordFields(node, schema.Elem())
	case reflect.Struct:
		for field := range schema.Fields() {
			name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			found := false
			for key, child := range node.keys {
				if !strings.EqualFold(key, name) {
					continue
				}
				if found || ambiguousRecordFields(child, field.Type) {
					return true
				}
				found = true
			}
		}
	case reflect.Map:
		for _, child := range node.keys {
			if ambiguousRecordFields(child, schema.Elem()) {
				return true
			}
		}
	}
	return false
}

func (s Store) writeJSON(name string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if len(b)+1 > 2*1024*1024 {
		return errors.New("configuration exceeds size limit")
	}
	return atomicWrite(filepath.Join(s.Dir, name), append(b, '\n'), 0600)
}

type storedInstallation struct {
	V  int    `json:"v"`
	ID string `json:"installation_id"`
}

// Automatic queries may inspect an existing private store, never bootstrap one.
func (s Store) existingInstallation() (string, error) {
	i, err := os.Lstat(s.Dir)
	if err != nil {
		return "", err
	}
	if !i.IsDir() || i.Mode().Perm()&0077 != 0 {
		return "", errors.New("invalid private store")
	}
	var v storedInstallation
	if err := s.readJSON("installation.json", &v); err != nil {
		return "", err
	}
	if v.V != 1 || !opaqueID.MatchString(v.ID) {
		return "", errors.New("invalid installation identity")
	}
	return v.ID, nil
}

func (s Store) installation() (string, error) {
	if err := ensureDir(s.Dir, true); err != nil {
		return "", err
	}
	// Existing identity is immutable and written atomically. A read must not
	// queue behind run/outbox fsyncs before every high-frequency tool Hook.
	if id, err := s.existingInstallation(); !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	ctx, c := context.WithTimeout(context.Background(), 2*time.Second)
	defer c()
	unlock, err := s.lock(ctx)
	if err != nil {
		return "", err
	}
	defer unlock()
	// Concurrent first use still chooses exactly one identity under Store.lock.
	if id, err := s.existingInstallation(); !errors.Is(err, os.ErrNotExist) {
		return id, err
	}
	v := storedInstallation{V: 1, ID: randomID()}
	// With no installation identity on disk, reads are already blocked. Reclaim
	// the previous installation's private bodies before publishing a new ID.
	if err := s.pruneBodies(v.ID, "", time.Now().Unix(), 0, 0); err != nil {
		return "", err
	}
	return v.ID, s.writeJSON("installation.json", v)
}
func (s Store) pairs() (map[string]Pair, error) {
	v := map[string]Pair{}
	err := s.readJSON("pairs.json", &v)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return v, err
}
func (s Store) savePair(ctx context.Context, p Pair) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return s.savePairLocked(p)
}
func (s Store) transitionPair(ctx context.Context, expected Pair, status string) error {
	unlock, err := s.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	pairs, err := s.pairs()
	if err != nil {
		return err
	}
	current, ok := pairs[expected.PairID]
	// An authenticated activation can race the same setup or a background
	// review. Only that exact credential and installation can converge.
	activating := status == "active" && expected.pending() && current.SetupPacket == expected.SetupPacket &&
		(current.pending() || current.Status == "active")
	if !ok || current != expected && !activating {
		return errors.New("pair_operation_superseded")
	}
	if !pairRecoveryCurrent(ctx) {
		return errors.New("pair_operation_superseded")
	}
	if activating {
		if id, err := s.existingInstallation(); err != nil || id != current.InstallationID {
			return errors.New("installation_changed")
		}
	}
	next := current
	next.Status = status
	if !next.pending() {
		next = Pair{SetupPacket: current.SetupPacket, Status: status}
	}
	return s.savePairLocked(next)
}
func (s Store) savePairLocked(p Pair) error {
	if err := checkUninstallFence(s); err != nil {
		return err
	}
	v, err := s.pairs()
	if err != nil {
		return err
	}
	var retired []retiredPair
	if e := s.readJSON("pair-history.json", &retired); e != nil && !errors.Is(e, os.ErrNotExist) {
		return e
	}
	for _, summary := range retired {
		if summary.PairRef == digest(p.PairID) {
			return errors.New("pair_retired_new_pair_required")
		}
	}
	if old, ok := v[p.PairID]; ok && old.SetupPacket != p.SetupPacket {
		return errors.New("pair identity conflict")
	}
	active, pending := 0, 0
	for id, old := range v {
		if id == p.PairID {
			continue
		}
		if old.pending() {
			if old.QuarantinedAt == 0 {
				pending++
			}
		} else {
			active++
		}
	}
	if p.pending() {
		if p.QuarantinedAt == 0 && pending >= 32 {
			return errPendingPairLimit
		}
	} else if active >= 32 {
		return errors.New("active_pair_limit")
	}

	if old, ok := v[p.PairID]; ok && old.Status == "active" && p.Status != "active" {
		if err := invalidateAccessLocked(s, p.PairID, false); err != nil {
			return err
		}
	}
	v[p.PairID] = p
	return s.writeJSON("pairs.json", v)
}
