package cli

import (
	"context"
	"time"
)

// A coder/websocket write timeout can close the entire socket. A short-lived
// producer may give up its place in line, but once a frame starts only the
// connector's deadline or a real write error may interrupt it.
const (
	runtimeRelayWriteBudget = 6 * time.Second
	runtimeRelayReplyWait   = 8 * time.Second
)

type runtimeWritePriority uint8

const (
	runtimeHeartbeatWrite runtimeWritePriority = iota
	runtimeControlWrite
	runtimeReplyWrite
	runtimeOptionalWrite
)

type runtimeRelayFrame struct {
	ctx  context.Context
	raw  []byte
	done chan error
}

type runtimeRelayWriter struct {
	ctx    context.Context
	write  func(context.Context, []byte) error
	queues [runtimeOptionalWrite + 1]chan runtimeRelayFrame
}

func newRuntimeRelayWriter(ctx context.Context, write func(context.Context, []byte) error) *runtimeRelayWriter {
	w := &runtimeRelayWriter{ctx: ctx, write: write}
	for i := range w.queues {
		// Producers are already bounded by their worker limits. No extra
		// buffered frames or goroutines can accumulate on a slow link.
		w.queues[i] = make(chan runtimeRelayFrame)
	}
	return w
}

func (w *runtimeRelayWriter) send(ctx context.Context, priority runtimeWritePriority, raw []byte) error {
	frame := runtimeRelayFrame{ctx, raw, make(chan error, 1)}
	select {
	case <-w.ctx.Done():
		return w.ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	case w.queues[priority] <- frame:
		// In flight: the final result decides whether a stream watermark
		// advances, even if the producer's sample budget has expired.
		return <-frame.done
	}
}

func (w *runtimeRelayWriter) optional(ctx context.Context, raw []byte) error {
	return w.send(ctx, runtimeOptionalWrite, raw)
}

func (w *runtimeRelayWriter) next() (runtimeRelayFrame, bool) {
	for _, queue := range w.queues {
		select {
		case f := <-queue:
			return f, true
		default:
		}
	}
	select {
	case <-w.ctx.Done():
		return runtimeRelayFrame{}, false
	case f := <-w.queues[runtimeHeartbeatWrite]:
		return f, true
	case f := <-w.queues[runtimeControlWrite]:
		return f, true
	case f := <-w.queues[runtimeReplyWrite]:
		return f, true
	case f := <-w.queues[runtimeOptionalWrite]:
		return f, true
	}
}

func (w *runtimeRelayWriter) run() {
	for w.ctx.Err() == nil {
		f, ok := w.next()
		if !ok {
			return
		}
		if err := f.ctx.Err(); err != nil {
			f.done <- err
			continue
		}
		write, stop := context.WithTimeout(w.ctx, runtimeRelayWriteBudget)
		err := w.write(write, f.raw)
		stop()
		f.done <- err
		if err != nil {
			return
		}
	}
}
