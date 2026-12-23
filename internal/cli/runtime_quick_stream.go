package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"sync"
	"time"
)

const (
	quickStreamHeader    = "X-Mobterm-Quick-Stream"
	quickStreamMaxFrames = 8
	quickStreamLifetime  = 20 * time.Second
	quickStreamWireLimit = 12 << 10
)

type quickStreamContextKey struct{}

type quickStreamFrame struct {
	V          int    `json:"v"`
	Type       string `json:"type"`
	Pair       string `json:"pair_id"`
	Generation int64  `json:"grant_generation"`
	RequestID  string `json:"request_id"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
	OccurredAt int64  `json:"occurred_at"`
}

type quickStreamLease struct {
	requestID string
	remaining int
	until     time.Time
}

// One bounded set per negotiated connection. Invalidate the previous request
// before queuing a replacement, even if the optional watch channel is full.
type runtimeQuickStreams struct {
	write  func(context.Context, []byte) error
	mu     sync.Mutex
	active map[quickResultIdentity]quickStreamLease
}

func quickStreams(ctx context.Context) *runtimeQuickStreams {
	streams, _ := ctx.Value(quickStreamContextKey{}).(*runtimeQuickStreams)
	return streams
}

func (s *runtimeQuickStreams) replace(job quickResultIdentity, requestID string, frames int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.active, job)
	if frames == 0 {
		return
	}
	now := time.Now()
	for id, lease := range s.active {
		if !now.Before(lease.until) {
			delete(s.active, id)
		}
	}
	if len(s.active) >= runtimeWatchLimit {
		return
	}
	if s.active == nil {
		s.active = make(map[quickResultIdentity]quickStreamLease)
	}
	s.active[job] = quickStreamLease{requestID, frames, now.Add(quickStreamLifetime)}
}

func (s *runtimeQuickStreams) allowed(w runtimeWatch, spend bool) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lease := s.active[w.job]
	if lease.requestID != w.streamRequest || lease.remaining <= 0 || !time.Now().Before(lease.until) {
		return false
	}
	if spend {
		lease.remaining--
		s.active[w.job] = lease
	}
	return true
}

// Forward only the worker's sealed rolling sample. No command, job ID, key
// or plaintext enters this frame. A push cannot renew either lease.
func (s *runtimeQuickStreams) push(ctx context.Context, store Store, key string, connected runtimeRecord, w runtimeWatch, live quickResultReceipt) {
	if _, ok := w.authorizedRecord(store, key, connected); !ok || ctx.Err() != nil {
		return
	}
	row, err := getQuickJob(store, w.job)
	if err != nil || row.SubmitProtocol != 3 || row.RuntimePairID != w.pair || !row.permitsRuntimePair(w.pair) ||
		row.State != "running" || row.KeyDigest != w.jobKeyDigest || live.quickResultIdentity != w.job ||
		!sameQuickProcess(row.Worker, row.WorkerBirth) || live.OccurredAt < row.StartedAt || live.OccurredAt > time.Now().Unix() {
		return
	}
	if _, err = decode64(live.Nonce, 12); err != nil {
		return
	}
	ciphertext, err := base64.StdEncoding.Strict().DecodeString(live.Ciphertext)
	if err != nil || len(ciphertext) <= 16 || len(ciphertext) > quickResultPlainLimit+16 || base64.StdEncoding.EncodeToString(ciphertext) != live.Ciphertext {
		return
	}
	raw, err := json.Marshal(quickStreamFrame{1, "quick_stream", w.pair, w.generation, w.streamRequest, live.Nonce, live.Ciphertext, live.OccurredAt})
	if err != nil || len(raw) > quickStreamWireLimit || ctx.Err() != nil || !s.allowed(w, true) {
		return
	}
	write, cancel := context.WithTimeout(ctx, runtimeReceiptBudget)
	defer cancel()
	_ = s.write(write, raw)
}
