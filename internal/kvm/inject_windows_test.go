//go:build windows

package kvm

import (
	"context"
	"testing"
)

func newFakeWinInjector(bounds Rect, startMs int64, getPos func() (int, int, bool), sendFn func([]winInput) uint32) (*winInjector, *int64) {
	now := startMs
	in := &winInjector{
		pressedKeys:    make(map[uint16]struct{}),
		pressedButtons: make(map[uint8]struct{}),
		getCursorPos:   getPos,
		setCursorPos:   func(int, int) {},
		sendInputs:     sendFn,
		getBounds:      func() Rect { return bounds },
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
	_ = in.Enter(EdgeLeft, 0.5, EdgeLeft, false)

	// ReleaseAll must NOT clear returnEdge.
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

	// After retry cooldown, returnEdge is still armed so leave retries reliably.
	*now += winLeaveRetryCooldownMs
	_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -5, DY: 0})
	if leaves != 2 {
		t.Fatalf("expected retry leave after cooldown, got %d", leaves)
	}

	// Stop clears returnEdge.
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
	_ = in.Enter(EdgeLeft, 0.5, EdgeLeft, false)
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
	_ = in.Enter(EdgeLeft, 0.5, EdgeLeft, false)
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
	_ = in.Enter(EdgeLeft, 0.5, EdgeLeft, false)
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
	for i := 0; i < 4; i++ {
		*now += 60
		_ = in.Inject(InputEvent{Type: InputMouseMoveRel, DX: -25, DY: 0})
	}
	if leaves != 1 {
		t.Fatalf("expected leave when cursor clamped at wall on sustained outward push, got %d", leaves)
	}
}
