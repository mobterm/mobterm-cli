package cli

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

// SSH supplies executable paths. Runtime supplies only selection assertions.
// The two wire formats share the same fixed operations and result fields.
type workspaceListSelectors struct {
	Tmux  map[string]string `json:"tmux"`
	Herdr map[string]string `json:"herdr"`
}

func (s workspaceListSelectors) valid(key string) bool {
	return s.Tmux[key] != "" && (len(s.Tmux) == 1 || len(s.Tmux) == 2 && s.Tmux["socket"] != "") &&
		s.Herdr[key] != "" && len(s.Herdr) == 2 && s.Herdr["namespace"] != ""
}

var workspaceListBackends = [2]struct{ key, operation string }{
	{"tmux", "tmux.discovery"},
	{"herdr", "herdr.list"},
}

func readWorkspaceList(ctx context.Context, in io.Reader) (map[string]any, error) {
	var raw json.RawMessage
	var f struct {
		V int `json:"v"`
		workspaceListSelectors
	}
	if readStrictFrame(ctx, in, &raw, maxFrame) != nil || decodeQuickResultObject(raw, &f) != nil ||
		f.V != 1 || !f.valid("executable") {
		return nil, errors.New("invalid_request")
	}
	targets := [2]workspaceQuery{
		{V: 1, Executable: f.Tmux["executable"], Socket: f.Tmux["socket"]},
		{V: 1, Executable: f.Herdr["executable"], Namespace: f.Herdr["namespace"]},
	}
	// discover validates each target before invoking its executable. A bad
	// socket or namespace must leave the other directory available.
	// Reserve one byte for the SSH output newline.
	return discoverWorkspaceList(ctx, maxDiscoveryOutput-1, func(ctx context.Context, i int) (map[string]any, error) {
		return targets[i].discover(ctx, workspaceListBackends[i].operation)
	})
}

// A usable directory gets a short grace period for its peer. A missing or
// failed backend alone never shortens the remaining backend's initial budget.
func discoverWorkspaceList(parent context.Context, limit int, read func(context.Context, int) (map[string]any, error)) (map[string]any, error) {
	ctx, cancel := context.WithTimeout(parent, 1500*time.Millisecond)
	defer cancel()
	type outcome struct {
		key    string
		result map[string]any
		err    error
	}
	done := make(chan outcome, len(workspaceListBackends))
	for i, backend := range workspaceListBackends {
		go func() {
			result, err := read(ctx, i)
			if err != nil && ctx.Err() != nil {
				err = errors.New("query_timeout")
			}
			done <- outcome{backend.key, result, err}
		}()
	}
	// Include the pending peer's timeout in the wire size. The first result
	// can shorten the budget only if the client could display it immediately.
	timeout := map[string]any{"error": "query_timeout"}
	result := map[string]any{"v": 1, "operation": "workspace.list", "tmux": timeout, "herdr": timeout}
	// Wait for both commands to be reaped, including on cancellation.
	for i := range workspaceListBackends {
		o := <-done
		if o.err != nil {
			result[o.key] = map[string]any{"error": safeCode(o.err.Error())}
			continue
		}
		result[o.key] = o.result
		if i == 0 {
			if raw, err := json.Marshal(result); err == nil && len(raw) <= limit {
				grace := time.AfterFunc(500*time.Millisecond, cancel)
				defer grace.Stop()
			}
		}
	}
	if parent.Err() != nil {
		return nil, errors.New("query_failed")
	}
	return fitWorkspaceList(result, limit)
}

// Keep the combined result atomic. A client can request a large directory
// with its original single-backend pagination and independent digest.
func fitWorkspaceList(result map[string]any, limit int) (map[string]any, error) {
	for {
		raw, err := json.Marshal(result)
		if err != nil {
			return nil, errors.New("invalid_response")
		}
		if len(raw) <= limit {
			return result, nil
		}
		largest, size := "", 0
		for _, backend := range workspaceListBackends {
			side := result[backend.key].(map[string]any)
			if side["error"] == nil {
				b, _ := json.Marshal(side)
				if len(b) > size {
					largest, size = backend.key, len(b)
				}
			}
		}
		if largest == "" {
			return nil, errors.New("output_limit")
		}
		result[largest] = map[string]any{"error": "page_required"}
	}
}
