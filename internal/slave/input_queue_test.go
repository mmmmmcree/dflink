package slave

import (
	"context"
	"sync"
	"testing"
	"time"

	"dflink/internal/kvm"
)

type recordingSlowInjector struct {
	mu       sync.Mutex
	gate     chan struct{}
	events   []kvm.InputEvent
	enters   int
	releases int
}

func (r *recordingSlowInjector) Start(context.Context, func(kvm.Edge, float64)) error { return nil }
func (r *recordingSlowInjector) ScreenBounds() kvm.Rect                               { return kvm.Rect{W: 1920, H: 1080} }
func (r *recordingSlowInjector) CoordScale() float64                                  { return 1.0 }
func (r *recordingSlowInjector) Reset(context.Context) error                          { return nil }
func (r *recordingSlowInjector) Stop() error                                          { return nil }
func (r *recordingSlowInjector) UpdateConfig(kvm.InjectorConfig) error                { return nil }

func (r *recordingSlowInjector) Enter(kvm.EnterParams) error {
	r.mu.Lock()
	r.enters++
	r.mu.Unlock()
	return nil
}

func (r *recordingSlowInjector) ReleaseAll() error {
	r.mu.Lock()
	r.releases++
	r.mu.Unlock()
	return nil
}

func (r *recordingSlowInjector) Inject(ev kvm.InputEvent) error {
	if r.gate != nil {
		<-r.gate
	}
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
	return nil
}

func TestInputQueueCoalescesMovesAndPreservesClickOrder(t *testing.T) {
	gate := make(chan struct{})
	inj := &recordingSlowInjector{gate: gate}
	q := newSlaveInputQueue(inj)
	q.Start(context.Background())
	defer q.Close()

	// Seed one blocking move so subsequent enqueues accumulate while consumer is blocked.
	q.EnqueueInput(kvm.InputEvent{Type: kvm.InputMouseMoveRel, DX: 1, DY: 2})
	time.Sleep(15 * time.Millisecond)

	for i := 0; i < 100; i++ {
		q.EnqueueInput(kvm.InputEvent{Type: kvm.InputMouseMoveRel, DX: 1, DY: 2})
	}
	q.EnqueueInput(kvm.InputEvent{Type: kvm.InputMouseButton, Button: kvm.ButtonLeft, Down: true})
	for i := 0; i < 50; i++ {
		q.EnqueueInput(kvm.InputEvent{Type: kvm.InputMouseMoveRel, DX: -1, DY: 0})
	}

	close(gate)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		inj.mu.Lock()
		n := len(inj.events)
		inj.mu.Unlock()
		if n >= 4 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	inj.mu.Lock()
	evs := append([]kvm.InputEvent(nil), inj.events...)
	inj.mu.Unlock()
	if len(evs) != 4 {
		t.Fatalf("expected 4 events (seed move, coalesced +100/+200, click, coalesced -50/0), got %d: %+v", len(evs), evs)
	}
	if evs[1].Type != kvm.InputMouseMoveRel || evs[1].DX != 100 || evs[1].DY != 200 {
		t.Fatalf("unexpected coalesced move before click: %+v", evs[1])
	}
	if evs[2].Type != kvm.InputMouseButton || evs[2].Button != kvm.ButtonLeft || !evs[2].Down {
		t.Fatalf("expected click at index 2, got %+v", evs[2])
	}
	if evs[3].Type != kvm.InputMouseMoveRel || evs[3].DX != -50 || evs[3].DY != 0 {
		t.Fatalf("unexpected coalesced move after click: %+v", evs[3])
	}
}

func TestInputQueueDropsStaleMovesOnEnterAndReleaseAll(t *testing.T) {
	gate := make(chan struct{})
	inj := &recordingSlowInjector{gate: gate}
	q := newSlaveInputQueue(inj)
	q.Start(context.Background())
	defer q.Close()

	// Block consumer on a single key event so all subsequent moves queue up.
	q.EnqueueInput(kvm.InputEvent{Type: kvm.InputKey, Code: kvm.KeyA, Down: true})
	time.Sleep(15 * time.Millisecond)

	for i := 0; i < 500; i++ {
		q.EnqueueInput(kvm.InputEvent{Type: kvm.InputMouseMoveRel, DX: 5, DY: 5})
	}
	q.EnqueueReleaseAll()
	q.EnqueueEnter(kvm.EnterParams{EntryEdge: kvm.EdgeLeft, NormPos: 0.5, LeaveEdges: []kvm.Edge{kvm.EdgeLeft}})

	close(gate)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		inj.mu.Lock()
		done := inj.enters == 1 && inj.releases == 1
		inj.mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	inj.mu.Lock()
	defer inj.mu.Unlock()
	if inj.enters != 1 || inj.releases != 1 {
		t.Fatalf("expected enter=1 release=1, got enter=%d release=%d", inj.enters, inj.releases)
	}
	for _, ev := range inj.events {
		if ev.Type == kvm.InputMouseMoveRel {
			t.Fatalf("stale mouse move was not dropped on ReleaseAll/Enter: %+v", ev)
		}
	}
}
