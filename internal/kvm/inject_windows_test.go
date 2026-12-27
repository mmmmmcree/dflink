//go:build windows

package kvm

import (
	"context"
	"math"
	"testing"
	"unsafe"
)

func newFakeWinInjector(bounds Rect, startMs int64, getPos func() (int, int, bool), sendFn func([]winInput) uint32) (*winInjector, *int64) {
	now := startMs
	in := &winInjector{
		mouseScale:     1.0,
		scrollScale:    1.0,
		pressedKeys:    make(map[uint16]struct{}),
		pressedButtons: make(map[uint8]struct{}),
		getCursorPos:   getPos,
		setCursorPos:   func(int, int) bool { return true },
		sendInputs:     sendFn,
		getBounds:      func() Rect { return bounds },
		coordScaleFn:   func() float64 { return 1.0 },
		isUIPIBlocked:  func() bool { return false },
		syncDesktop:    func() (bool, bool) { return false, true },
		nowMs:          func() int64 { return now },
	}
	in.bounds = bounds
	in.boundsUpdatedMs = now
	return in, &now
}

func TestWinInjectorReleaseAllPreservesReturnEdgeAndRetriesLeave(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	in, now := newFakeWinInjector(bounds, 1000,
		func() (int, int, bool) { return 2, 500, true },
		func([]winInput) uint32 { return 1 },
	)

	var leaves int
	_ = in.Start(context.Background(), func(edge Edge, _ float64) {
		if edge == EdgeLeft {
			leaves++
		}
	})
	_ = in.Enter(EnterParams{EntryEdge: EdgeLeft, NormPos: 0.5, LeaveEdges: []Edge{EdgeLeft}})
	// Sync vx near left edge so a -5 move crosses X=0.
	in.mu.Lock()
	in.vx = 2
	in.mu.Unlock()

	// ReleaseAll must NOT clear leaveMask.
	_ = in.ReleaseAll()

	*now += winReturnCooldownMs
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -5, DY: 0})
	if leaves != 1 {
		t.Fatalf("expected 1 leave after ReleaseAll, got %d", leaves)
	}

	// Within retry cooldown, duplicate leave must be suppressed.
	*now += 50
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -5, DY: 0})
	if leaves != 1 {
		t.Fatalf("expected leave suppressed during cooldown, got %d", leaves)
	}

	// After retry cooldown, leaveMask is still armed so leave retries reliably.
	*now += winLeaveRetryCooldownMs
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -5, DY: 0})
	if leaves != 2 {
		t.Fatalf("expected retry leave after cooldown, got %d", leaves)
	}

	// Stop clears leaveMask.
	_ = in.Stop()
	*now += winLeaveRetryCooldownMs
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -5, DY: 0})
	if leaves != 2 {
		t.Fatalf("expected no leave after Stop, got %d", leaves)
	}
}

func TestWinInjectorEscapesWhenCursorPosUnavailable(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	in, now := newFakeWinInjector(bounds, 1000,
		func() (int, int, bool) { return 0, 0, false },
		func([]winInput) uint32 { return 1 },
	)

	var leaves int
	_ = in.Start(context.Background(), func(edge Edge, norm float64) {
		if edge == EdgeLeft && norm == 0.5 {
			leaves++
		}
	})
	_ = in.Enter(EnterParams{EntryEdge: EdgeLeft, NormPos: 0.5, LeaveEdges: []Edge{EdgeLeft}})
	in.mu.Lock()
	in.vx, in.vy = 400, 500
	in.mu.Unlock()
	*now += winReturnCooldownMs

	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -20, DY: 0})
	if leaves != 0 {
		t.Fatalf("expected no leave before threshold, got %d", leaves)
	}
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -25, DY: 0})
	if leaves != 1 {
		t.Fatalf("expected leave when GetCursorPos fails and outward push >= 40, got %d", leaves)
	}
}

func TestWinInjectorEscapesWhenUIPIBlocksSendInput(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	in, now := newFakeWinInjector(bounds, 1000,
		func() (int, int, bool) { return 400, 500, true },
		func([]winInput) uint32 { return 0 },
	)

	var leaves int
	_ = in.Start(context.Background(), func(edge Edge, _ float64) {
		if edge == EdgeLeft {
			leaves++
		}
	})
	_ = in.Enter(EnterParams{EntryEdge: EdgeLeft, NormPos: 0.5, LeaveEdges: []Edge{EdgeLeft}})
	in.mu.Lock()
	in.vx, in.vy = 400, 500
	in.mu.Unlock()
	*now += winReturnCooldownMs

	// First move records cursor position and adds outward push (30 < 40).
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -30, DY: 0})
	if leaves != 0 {
		t.Fatalf("expected no leave before UIPI push threshold, got %d", leaves)
	}
	// Second move crosses 40px while SendInput keeps returning 0.
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -15, DY: 0})
	if leaves != 1 {
		t.Fatalf("expected leave when SendInput returns 0, got %d", leaves)
	}
}

func TestWinInjectorEscapesWhenCursorClampedAtAsymmetricWall(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 3840, H: 1080}
	cx, cy := 1920, 900
	in, now := newFakeWinInjector(bounds, 1000,
		func() (int, int, bool) { return cx, cy, true },
		func([]winInput) uint32 { return 1 },
	)

	var leaves int
	_ = in.Start(context.Background(), func(edge Edge, _ float64) {
		if edge == EdgeLeft {
			leaves++
		}
	})
	_ = in.Enter(EnterParams{EntryEdge: EdgeLeft, NormPos: 0.5, LeaveEdges: []Edge{EdgeLeft}})
	in.mu.Lock()
	in.vx, in.vy = float64(cx), float64(cy)
	in.mu.Unlock()
	*now += winReturnCooldownMs

	// Normal free leftward motion must NOT false-trigger.
	for i := 0; i < 6; i++ {
		_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -25, DY: 0})
		cx -= 25
		*now += 40
	}
	if leaves != 0 {
		t.Fatalf("normal free cursor motion must not trigger leave, got %d", leaves)
	}

	// Now simulate cursor clamped at an internal asymmetric monitor wall (cx stops changing).
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -25, DY: 0}) // primes lastCX/CY
	for i := 0; i < 8; i++ {
		*now += 70
		_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -25, DY: 0})
	}
	if leaves != 1 {
		t.Fatalf("expected leave when cursor clamped at wall on sustained outward push, got %d", leaves)
	}
}

func TestWinInjectorDoesNotSnapBackOrFalseLeaveUnderCPULag(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	// Simulate OS GetCursorPos lagging behind at x=900 during a 350ms CPU stutter.
	in, now := newFakeWinInjector(bounds, 1000,
		func() (int, int, bool) { return 900, 500, true },
		func([]winInput) uint32 { return 1 },
	)

	var leaves int
	_ = in.Start(context.Background(), func(Edge, float64) { leaves++ })
	_ = in.Enter(EnterParams{EntryEdge: EdgeLeft, NormPos: 0.5, LeaveEdges: []Edge{EdgeLeft}})
	in.mu.Lock()
	in.vx, in.vy = 1000, 500
	in.mu.Unlock()

	// 350ms lag is below winIdleResyncMs (1000ms): vx must advance to 1020, NOT snap back to 920!
	*now += 350
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: 20, DY: 0})
	in.mu.Lock()
	vx := in.vx
	in.mu.Unlock()
	if math.Abs(vx-1020) > 1e-6 {
		t.Fatalf("expected vx=1020 without backward snap under CPU lag, got %v", vx)
	}

	// Short 200ms leftward burst with stagnant cursor must NOT false-trigger stuck-wall leave.
	*now += 200
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -60, DY: 0})
	*now += 100
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -60, DY: 0})
	if leaves != 0 {
		t.Fatalf("expected no false stuck-wall leave during brief CPU lag, got %d", leaves)
	}
}

func TestWinInjectorAbsoluteMoveZeroDoubleAccelAndSubpixelScale(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	var lastFlags uint32
	in, now := newFakeWinInjector(bounds, 1000,
		func() (int, int, bool) { return 100, 100, true },
		func(inputs []winInput) uint32 {
			if len(inputs) == 1 && inputs[0].Type == inputMouse {
				mi := *(*winMouseInput)(unsafe.Pointer(&inputs[0].Data[0]))
				lastFlags = mi.DwFlags
			}
			return uint32(len(inputs))
		},
	)
	_ = in.Start(context.Background(), nil)
	_ = in.Enter(EnterParams{
		EntryEdge:  EdgeLeft,
		NormPos:    0.5,
		LeaveEdges: []Edge{EdgeLeft},
		MouseScale: 0.5,
	})
	in.mu.Lock()
	in.vx, in.vy = 100, 100
	in.mu.Unlock()

	// Three 1px moves at 0.5x scale should accumulate smoothly to +1.5px (vx=101.5).
	for i := 0; i < 3; i++ {
		*now += 10
		_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: 1, DY: 0})
	}
	wantFlags := uint32(mouseEventFMove | mouseEventFAbsolute | mouseEventFVirtualDesk)
	if lastFlags != wantFlags {
		t.Fatalf("expected absolute virtual-desk move flags %#x, got %#x", wantFlags, lastFlags)
	}
	in.mu.Lock()
	vx := in.vx
	in.mu.Unlock()
	if math.Abs(vx-101.5) > 1e-6 {
		t.Fatalf("expected sub-pixel accumulated vx=101.5, got %v", vx)
	}
}

func TestWinInjectorMultiEdgeLeave(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	in, now := newFakeWinInjector(bounds, 1000,
		func() (int, int, bool) { return 1915, 500, true },
		func([]winInput) uint32 { return 1 },
	)
	var hitEdge Edge
	_ = in.Start(context.Background(), func(edge Edge, _ float64) {
		hitEdge = edge
	})
	_ = in.Enter(EnterParams{
		EntryEdge:  EdgeLeft,
		NormPos:    0.5,
		LeaveEdges: []Edge{EdgeLeft, EdgeRight},
	})
	in.mu.Lock()
	in.vx, in.vy = 1915, 500
	in.mu.Unlock()
	*now += winReturnCooldownMs

	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: 10, DY: 0})
	if hitEdge != EdgeRight {
		t.Fatalf("expected right-edge leave, got %q", hitEdge)
	}
}

func TestWinInjectorScrollScaleAndInvert(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	var gotDelta int32
	in, _ := newFakeWinInjector(bounds, 1000,
		func() (int, int, bool) { return 100, 100, true },
		func(inputs []winInput) uint32 {
			if len(inputs) == 1 && inputs[0].Type == inputMouse {
				mi := *(*winMouseInput)(unsafe.Pointer(&inputs[0].Data[0]))
				if mi.DwFlags == mouseEventFWheel {
					gotDelta = int32(mi.MouseData)
				}
			}
			return uint32(len(inputs))
		},
	)
	_ = in.Start(context.Background(), nil)
	_ = in.Enter(EnterParams{
		EntryEdge:    EdgeLeft,
		NormPos:      0.5,
		LeaveEdges:   []Edge{EdgeLeft},
		ScrollScale:  1.5,
		InvertScroll: true,
	})
	_ = in.Inject(InputEvent{Type: InputMouseWheel, DY: 120})
	if gotDelta != -180 {
		t.Fatalf("expected scaled+inverted scroll delta -180, got %d", gotDelta)
	}
}

func TestWinInjectorDetectsSilentUIPIEvenWhenSendInputReturns1(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	in, now := newFakeWinInjector(bounds, 1000,
		func() (int, int, bool) { return 400, 500, true },
		func([]winInput) uint32 { return 1 },
	)
	in.isUIPIBlocked = func() bool { return true }

	var leaves int
	_ = in.Start(context.Background(), func(edge Edge, _ float64) {
		if edge == EdgeLeft {
			leaves++
		}
	})
	_ = in.Enter(EnterParams{EntryEdge: EdgeLeft, NormPos: 0.5, LeaveEdges: []Edge{EdgeLeft}})
	if got := in.LastInputError(); got == "" {
		t.Fatalf("expected LastInputError set immediately on Enter when UIPI blocks foreground")
	}

	in.mu.Lock()
	in.vx, in.vy = 400, 500
	in.mu.Unlock()
	*now += winReturnCooldownMs

	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -30, DY: 0})
	if got := in.LastInputError(); got == "" {
		t.Fatalf("expected LastInputError set during silent UIPI drop")
	}
	if leaves != 0 {
		t.Fatalf("expected no leave before 40px outward push, got %d", leaves)
	}
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -15, DY: 0})
	if leaves != 1 {
		t.Fatalf("expected fast escape on 40px outward push under silent UIPI, got %d", leaves)
	}
}

func TestWinInjectorDetectsFrozenCursorDiagnostic(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	in, now := newFakeWinInjector(bounds, 1000,
		func() (int, int, bool) { return 100, 100, true },
		func([]winInput) uint32 { return 1 },
	)
	var leaves int
	_ = in.Start(context.Background(), func(Edge, float64) { leaves++ })
	_ = in.Enter(EnterParams{EntryEdge: EdgeLeft, NormPos: 0.5, LeaveEdges: []Edge{EdgeLeft}})
	in.mu.Lock()
	in.vx, in.vy = 100, 100
	in.mu.Unlock()
	*now += winReturnCooldownMs

	// Push rightward (away from EdgeLeft) so stuck-wall leave does not apply.
	for i := 0; i < 9; i++ {
		*now += 60
		_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: 20, DY: 0})
	}
	if got := in.LastInputError(); got != winCursorNoMoveMsg {
		t.Fatalf("expected frozen cursor diagnostic %q, got %q", winCursorNoMoveMsg, got)
	}
	if leaves != 0 {
		t.Fatalf("expected no false leave for diagnostic-only frozen cursor, got %d", leaves)
	}
}

func TestWinInjectorResyncsDesktopAndRecoversOnUAC(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	attached := false
	sendCalls := 0
	in, now := newFakeWinInjector(bounds, 1000,
		func() (int, int, bool) {
			if !attached {
				return 0, 0, false
			}
			return 500, 500, true
		},
		func([]winInput) uint32 {
			sendCalls++
			return 1
		},
	)
	syncCalls := 0
	in.syncDesktop = func() (bool, bool) {
		syncCalls++
		if !attached {
			attached = true
			return true, true
		}
		return false, true
	}

	var leaves int
	_ = in.Start(context.Background(), func(Edge, float64) { leaves++ })
	attached = false // simulate UAC desktop switching right before Inject
	_ = in.Enter(EnterParams{EntryEdge: EdgeLeft, NormPos: 0.5, LeaveEdges: []Edge{EdgeLeft}})
	in.mu.Lock()
	in.vx, in.vy = 500, 500
	in.mu.Unlock()
	sendCalls = 0
	attached = false
	*now += winReturnCooldownMs

	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -50, DY: 0})
	if !attached {
		t.Fatalf("expected syncDesktop to re-attach after GetCursorPos failed")
	}
	if got := in.LastInputError(); got != "" {
		t.Fatalf("expected empty LastInputError after desktop recovery, got %q", got)
	}
	if leaves != 0 {
		t.Fatalf("expected no false leave after desktop recovery, got %d", leaves)
	}
	if sendCalls != 1 {
		t.Fatalf("expected 1 SendInput call after recovery, got %d", sendCalls)
	}
}

func TestWinInjectorRetriesSendInputAfterDesktopSwitch(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	switched := false
	sendCalls := 0
	in, _ := newFakeWinInjector(bounds, 1000,
		func() (int, int, bool) { return 500, 500, true },
		func([]winInput) uint32 {
			sendCalls++
			if !switched {
				return 0
			}
			return 1
		},
	)
	in.syncDesktop = func() (bool, bool) {
		if !switched {
			switched = true
			return true, true
		}
		return false, true
	}

	_ = in.Start(context.Background(), nil)
	in.ensureDesktopSynced(1000, true) // prime prior desktop sync as slaveInputQueue would
	switched = false
	sendCalls = 0
	_ = in.Inject(InputEvent{Type: InputMouseButton, Button: ButtonLeft, Down: true})
	if sendCalls != 2 {
		t.Fatalf("expected SendInput retried once after desktop switch (2 calls), got %d", sendCalls)
	}
	if got := in.LastInputError(); got != "" {
		t.Fatalf("expected empty LastInputError after retry succeeded, got %q", got)
	}
}

func TestWinInjectorAsymmetricDualMonitorEntryAndLeave(t *testing.T) {
	m1 := Rect{X: 0, Y: 0, W: 3840, H: 2160}
	m2 := Rect{X: 3840, Y: 0, W: 2160, H: 3840}
	union := Rect{X: 0, Y: 0, W: 6000, H: 3840}
	mons := []Rect{m1, m2}

	var setX, setY int
	in, now := newFakeWinInjector(union, 1000,
		func() (int, int, bool) { return setX, setY, true },
		func([]winInput) uint32 { return 1 },
	)
	in.getMonitors = func() []Rect { return mons }
	in.setCursorPos = func(x, y int) bool {
		setX, setY = x, y
		return true
	}

	var leftEdge Edge
	_ = in.Start(context.Background(), func(edge Edge, _ float64) {
		leftEdge = edge
	})

	// Enter from Mac (EdgeDown, 0.32) must land on M1 at y=2153, never in dead void.
	_ = in.Enter(EnterParams{EntryEdge: EdgeDown, NormPos: 0.32, LeaveEdges: []Edge{EdgeDown}})
	if !rectContainsPoint(m1, setX, setY) || setY != 2153 {
		t.Fatalf("Enter(EdgeDown, 0.32) landed at (%d,%d), want on M1 at y=2153", setX, setY)
	}

	// Push down past M1 bottom (Y=2159) -> must leave immediately.
	*now += winReturnCooldownMs
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: 0, DY: 10})
	if leftEdge != EdgeDown {
		t.Fatalf("expected leave via EdgeDown at M1 bottom, got %q", leftEdge)
	}

	// Enter from Ubuntu (EdgeLeft, 0.5) must land at M1 vertical center (y=1080).
	_ = in.Enter(EnterParams{EntryEdge: EdgeLeft, NormPos: 0.5, LeaveEdges: []Edge{EdgeLeft}})
	if setX != 6 || setY != 1080 {
		t.Fatalf("Enter(EdgeLeft, 0.5) landed at (%d,%d), want (6,1080)", setX, setY)
	}
}
