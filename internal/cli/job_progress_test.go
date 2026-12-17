package cli

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestQuickProgressIndependentVector(t *testing.T) {
	raw, err := os.ReadFile(testdataDir + "/quick-command-progress-v1.json")
	var fixture struct {
		AAD     string
		Live    quickResultReceipt
		Payload quickProgressPlain
	}
	if err != nil || interactionJSON(raw, &fixture) != nil || fixture.AAD != string(fixture.Live.progressAAD()) {
		t.Fatal("invalid progress vector", err)
	}
	final := loadQuickResultVector(t)
	if final.Receipt.quickResultIdentity != fixture.Live.quickResultIdentity || final.Receipt.Nonce == fixture.Live.Nonce {
		t.Fatal("samples must use the same job identity and distinct nonces")
	}
	q := quickStart{quickResultIdentity: final.Receipt.quickResultIdentity, ResultKey: final.Key}
	if got := openQuickProgress(t, q, fixture.Live); !reflect.DeepEqual(got, fixture.Payload) {
		t.Fatal("progress fields disagree")
	}
}

func TestQuickProgressOlderWorker(t *testing.T) {
	s, p := quickTestPair(t)
	q := quickTestStart(p, 8, "true")
	birth, err := processIdentity(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	row := quickJobRecord{
		quickJobReply: quickJobReply{quickResultIdentity: q.quickResultIdentity, State: "running", StartedAt: time.Now().Unix()},
		Owner:         os.Getuid(), PairID: p.PairID, Worker: os.Getpid(), WorkerBirth: birth, KeyDigest: digest(q.ResultKey),
	}
	if err := row.save(s); err != nil {
		t.Fatal(err)
	}
	got, err := inspectExistingJob(t.Context(), s, p, "status", runtimeJobLookup{q.quickResultIdentity, q.ResultKey})
	if err != nil {
		t.Fatal(err)
	}
	reply := got.(map[string]any)
	if reply["receipt"] != row.quickJobReply || reply["live"] != nil || reply["error"] != nil {
		t.Fatal("unavailable socket changed an ordinary status")
	}
}

func openQuickProgress(t *testing.T, q quickStart, live quickResultReceipt) quickProgressPlain {
	t.Helper()
	key, _ := decode64(q.ResultKey, 32)
	block, _ := aes.NewCipher(key)
	gcm, _ := cipher.NewGCM(block)
	nonce, err := decode64(live.Nonce, gcm.NonceSize())
	if err != nil {
		t.Fatal("invalid running job nonce", err)
	}
	body, _ := base64.StdEncoding.DecodeString(live.Ciphertext)
	aad := strings.Join([]string{"mobterm/quick-command-progress/1", q.InstallationID, q.JobID, q.CommandID, q.RequestDigest}, "\n")
	raw, err := gcm.Open(nil, nonce, body, []byte(aad))
	var p quickProgressPlain
	if err != nil || decodeQuickResultObject(raw, &p) != nil || p.State != "running" || p.StartedAt <= 0 || p.OccurredAt < p.StartedAt || p.OccurredAt != live.OccurredAt ||
		live.quickResultIdentity != q.quickResultIdentity || len(p.Output) != int(min(p.BytesSeen, quickResultTailLimit)) || len(p.StderrMask) != (len(p.Output)+7)/8 {
		t.Fatal("invalid running job sample", err)
	}
	if _, err := gcm.Open(nil, nonce, body, q.aad()); err == nil {
		t.Fatal("sample usable as completion receipt")
	}
	return p
}

func TestQuickWorkerLiveOutput(t *testing.T) {
	s, p := quickTestPair(t)
	t.Chdir(t.TempDir())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	q := quickTestStart(p, 7, "printf 'unique-live'; while [ ! -f more ]; do sleep 0.05; done; printf '%05000d' 1 >&2; while [ ! -f finish ]; do sleep 0.05; done")
	if r, err := handoffQuickJob(t.Context(), exe, q); err != nil || r.State != "accepted" {
		t.Fatal("start", r.State, err)
	}
	job := runtimeJobLookup{q.quickResultIdentity, q.ResultKey}
	for _, wrong := range []struct {
		pair Pair
		key  string
	}{{Pair{SetupPacket: SetupPacket{PairID: "elsewhere"}}, q.ResultKey}, {p, base64.StdEncoding.EncodeToString(make([]byte, 32))}} {
		if _, err := inspectExistingJob(t.Context(), s, wrong.pair, "status", runtimeJobLookup{q.quickResultIdentity, wrong.key}); err == nil {
			t.Fatal("wrong authority accepted")
		}
	}
	waitSample := func(n int64) (quickResultReceipt, quickProgressPlain) {
		t.Helper()
		for until := time.Now().Add(3 * time.Second); time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
			got, err := inspectExistingJob(t.Context(), s, p, "status", job)
			if err != nil {
				t.Fatal(err)
			}
			reply := got.(map[string]any)
			if live, ok := reply["live"].(quickResultReceipt); ok {
				plain := openQuickProgress(t, q, live)
				if live.OccurredAt > reply["server_time"].(int64) || plain.StartedAt != reply["receipt"].(quickJobReply).StartedAt {
					t.Fatal("wrong sample times")
				}
				if plain.BytesSeen == n {
					return live, plain
				}
			}
		}
		t.Fatal("no running sample")
		return quickResultReceipt{}, quickProgressPlain{}
	}
	first, plain := waitSample(11)
	if string(plain.Output) != "unique-live" || plain.Truncated || !bytes.Equal(plain.StderrMask, []byte{0, 0}) {
		t.Fatal("unexpected first snapshot")
	}
	row, _ := getQuickJob(s, q.quickResultIdentity)
	path := quickProgressSocket(row)
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSocket == 0 || info.Mode().Perm() != 0600 {
		t.Fatal("socket permissions", err)
	}
	time.Sleep(275 * time.Millisecond)
	if next, _ := waitSample(11); first != next {
		t.Fatal("unchanged output caused a new sample")
	}
	wrong := row
	wrong.Worker++
	if _, ok := readQuickProgress(t.Context(), wrong); ok {
		t.Fatal("wrong worker accepted")
	}
	if err := os.WriteFile("more", nil, 0600); err != nil {
		t.Fatal(err)
	}
	second, plain := waitSample(5011)
	if second.Nonce == first.Nonce || !plain.Truncated || len(plain.Output) != 4096 || !bytes.Equal(plain.StderrMask, bytes.Repeat([]byte{255}, 512)) {
		t.Fatal("wrong bounded stderr output")
	}
	raw, _ := json.Marshal(second)
	saved, _ := os.ReadFile(filepath.Join(s.Dir, row.filename()))
	for _, secret := range []string{"unique-live", q.ResultKey, q.CommandB64} {
		if bytes.Contains(saved, []byte(secret)) || bytes.Contains(raw, []byte(secret)) {
			t.Fatal("live output or command material retained")
		}
	}
	if err := os.WriteFile("finish", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if final := waitQuickJob(t, s, q); final.State != "succeeded" {
		t.Fatal(final.State)
	}
	if _, err := os.Lstat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("socket directory not removed", err)
	}
	for _, op := range []string{"status", "cancel", "read"} {
		got, err := inspectExistingJob(t.Context(), s, p, op, job)
		if err != nil || got.(map[string]any)["live"] != nil {
			t.Fatal("unexpected live field", op, err)
		}
		if op == "read" {
			final := openQuickTestResult(t, q, got.(map[string]any)["receipt"].(quickResultReceipt))
			if !bytes.Equal(final.Output, plain.Output) || !bytes.Equal(final.StderrMask, plain.StderrMask) {
				t.Fatal("terminal result corrupted")
			}
		}
	}
}
