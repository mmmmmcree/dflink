package kvm

import "sync"

// AsyncTextWriter coalesces pending clipboard text writes onto a single background goroutine
// so tunnel read loops never stall on slow OS clipboard I/O or helper RPCs.
type AsyncTextWriter struct {
	mu         sync.Mutex
	pending    string
	writeFn    func(string) error
	onErr      func(error)
	hasPending bool
	running    bool
}

// Enqueue schedules text to be written via writeFn. If a write is already in flight,
// only the most recent queued value and callbacks are retained.
func (w *AsyncTextWriter) Enqueue(text string, writeFn func(string) error, onErr func(error)) {
	if writeFn == nil {
		return
	}
	w.mu.Lock()
	w.pending = text
	w.writeFn = writeFn
	w.onErr = onErr
	w.hasPending = true
	if w.running {
		w.mu.Unlock()
		return
	}
	w.running = true
	w.mu.Unlock()

	go func() {
		for {
			w.mu.Lock()
			if !w.hasPending {
				w.running = false
				w.mu.Unlock()
				return
			}
			t := w.pending
			fn := w.writeFn
			errFn := w.onErr
			w.pending = ""
			w.writeFn = nil
			w.onErr = nil
			w.hasPending = false
			w.mu.Unlock()
			if err := fn(t); err != nil && errFn != nil {
				errFn(err)
			}
		}
	}()
}
