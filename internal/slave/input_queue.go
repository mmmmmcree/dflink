package slave

import (
	"context"
	"runtime"
	"sync"
	"time"

	"dflink/internal/kvm"
)

const maxQueuedSlaveItems = 4096

type qItemKind uint8

const (
	qItemInput qItemKind = iota
	qItemEnter
	qItemReleaseAll
	qItemConfig
	qItemReset
	qItemStart
)

type slaveQueueItem struct {
	kind    qItemKind
	input   kvm.InputEvent
	enter   kvm.EnterParams
	cfg     kvm.InjectorConfig
	onLeave func(kvm.Edge, float64)
	resetCh chan error
}

// slaveInputQueue decouples the TLS read loop from blocking OS input injection
// (SendInput / CGEventPost / uinput), coalesces bursts of mouse moves into a single
// delta, and immediately discards stale mouse moves on Enter/ReleaseAll/disconnect.
type slaveInputQueue struct {
	injector kvm.Injector

	mu       sync.Mutex
	items    []slaveQueueItem
	hasMove  bool
	moveDX   int
	moveDY   int
	notifyCh chan struct{}
	stopCh   chan struct{}
	done     chan struct{}
	closed   bool

	startOnce sync.Once
	stopOnce  sync.Once
}

func newSlaveInputQueue(inj kvm.Injector) *slaveInputQueue {
	return &slaveInputQueue{
		injector: inj,
		notifyCh: make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
		done:     make(chan struct{}),
	}
}

func (q *slaveInputQueue) Start(ctx context.Context) {
	q.startOnce.Do(func() {
		go q.run(ctx)
	})
}

func (q *slaveInputQueue) Close() {
	q.stopOnce.Do(func() {
		q.mu.Lock()
		q.closed = true
		q.items = nil
		q.hasMove = false
		q.moveDX = 0
		q.moveDY = 0
		q.mu.Unlock()
		close(q.stopCh)
	})
	select {
	case <-q.done:
	case <-time.After(500 * time.Millisecond):
	}
}

func (q *slaveInputQueue) signal() {
	select {
	case q.notifyCh <- struct{}{}:
	default:
	}
}

func (q *slaveInputQueue) flushMoveLocked() {
	if !q.hasMove {
		return
	}
	dx := q.moveDX
	dy := q.moveDY
	q.hasMove = false
	q.moveDX = 0
	q.moveDY = 0
	if dx == 0 && dy == 0 {
		return
	}
	q.appendLocked(slaveQueueItem{
		kind: qItemInput,
		input: kvm.InputEvent{
			Type: kvm.InputMouseMoveRel,
			DX:   kvm.ClampInt16(dx),
			DY:   kvm.ClampInt16(dy),
		},
	})
}

func (q *slaveInputQueue) appendLocked(it slaveQueueItem) {
	if len(q.items) >= maxQueuedSlaveItems {
		// Drop the oldest non-control mouse move first; fall back to oldest item.
		dropped := false
		for i := range q.items {
			if q.items[i].kind == qItemInput && q.items[i].input.Type == kvm.InputMouseMoveRel {
				q.items = append(q.items[:i], q.items[i+1:]...)
				dropped = true
				break
			}
		}
		if !dropped {
			return
		}
	}
	q.items = append(q.items, it)
}

func (q *slaveInputQueue) dropMovesLocked() {
	q.hasMove = false
	q.moveDX = 0
	q.moveDY = 0
	if len(q.items) == 0 {
		return
	}
	dst := q.items[:0]
	for _, it := range q.items {
		if it.kind == qItemInput && (it.input.Type == kvm.InputMouseMoveRel || it.input.Type == kvm.InputMouseMoveAbs) {
			continue
		}
		dst = append(dst, it)
	}
	q.items = dst
}

func (q *slaveInputQueue) EnqueueInput(ev kvm.InputEvent) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	if ev.Type == kvm.InputMouseMoveRel {
		q.moveDX += int(ev.DX)
		q.moveDY += int(ev.DY)
		q.hasMove = true
	} else {
		q.flushMoveLocked()
		q.appendLocked(slaveQueueItem{kind: qItemInput, input: ev})
	}
	q.mu.Unlock()
	q.signal()
}

func (q *slaveInputQueue) EnqueueEnter(p kvm.EnterParams) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	p.LeaveEdges = append([]kvm.Edge(nil), p.LeaveEdges...)
	q.dropMovesLocked()
	q.appendLocked(slaveQueueItem{kind: qItemEnter, enter: p})
	q.mu.Unlock()
	q.signal()
}

func (q *slaveInputQueue) EnqueueReleaseAll() {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.dropMovesLocked()
	q.appendLocked(slaveQueueItem{kind: qItemReleaseAll})
	q.mu.Unlock()
	q.signal()
}

func (q *slaveInputQueue) EnqueueConfig(cfg kvm.InjectorConfig) {
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	cfg.LeaveEdges = append([]kvm.Edge(nil), cfg.LeaveEdges...)
	q.appendLocked(slaveQueueItem{kind: qItemConfig, cfg: cfg})
	q.mu.Unlock()
	q.signal()
}

func (q *slaveInputQueue) EnqueueReset(ctx context.Context) error {
	ch := make(chan error, 1)
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return q.injector.Reset(ctx)
	}
	q.dropMovesLocked()
	q.appendLocked(slaveQueueItem{kind: qItemReset, resetCh: ch})
	q.mu.Unlock()
	q.signal()
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-q.stopCh:
		return context.Canceled
	}
}

func (q *slaveInputQueue) EnqueueStart(ctx context.Context, onLeave func(kvm.Edge, float64)) error {
	ch := make(chan error, 1)
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return context.Canceled
	}
	q.appendLocked(slaveQueueItem{kind: qItemStart, onLeave: onLeave, resetCh: ch})
	q.mu.Unlock()
	q.signal()
	select {
	case err := <-ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-q.stopCh:
		return context.Canceled
	}
}

func (q *slaveInputQueue) ClearMoves() {
	q.mu.Lock()
	q.dropMovesLocked()
	q.mu.Unlock()
}

func (q *slaveInputQueue) pop() (slaveQueueItem, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) > 0 {
		it := q.items[0]
		q.items[0] = slaveQueueItem{}
		q.items = q.items[1:]
		if len(q.items) == 0 {
			q.items = nil
		}
		return it, true
	}
	if q.hasMove {
		dx := q.moveDX
		dy := q.moveDY
		q.hasMove = false
		q.moveDX = 0
		q.moveDY = 0
		if dx != 0 || dy != 0 {
			return slaveQueueItem{
				kind: qItemInput,
				input: kvm.InputEvent{
					Type: kvm.InputMouseMoveRel,
					DX:   kvm.ClampInt16(dx),
					DY:   kvm.ClampInt16(dy),
				},
			}, true
		}
	}
	return slaveQueueItem{}, false
}

func (q *slaveInputQueue) run(ctx context.Context) {
	// Pin consumer to a dedicated windowless OS thread so Windows SetThreadDesktop
	// can seamlessly follow Default <-> Winlogon (UAC / Lock Screen) switches.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(q.done)
	for {
		for {
			select {
			case <-q.stopCh:
				return
			case <-ctx.Done():
				return
			default:
			}
			it, ok := q.pop()
			if !ok {
				break
			}
			switch it.kind {
			case qItemInput:
				_ = q.injector.Inject(it.input)
			case qItemEnter:
				_ = q.injector.Enter(it.enter)
			case qItemReleaseAll:
				_ = q.injector.ReleaseAll()
			case qItemConfig:
				_ = q.injector.UpdateConfig(it.cfg)
			case qItemReset:
				err := q.injector.Reset(ctx)
				if it.resetCh != nil {
					it.resetCh <- err
				}
			case qItemStart:
				err := q.injector.Start(ctx, it.onLeave)
				if it.resetCh != nil {
					it.resetCh <- err
				}
			}
		}
		select {
		case <-q.stopCh:
			return
		case <-ctx.Done():
			return
		case <-q.notifyCh:
		}
	}
}
