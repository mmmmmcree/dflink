//go:build windows

package kvm

import (
	"math"
	"testing"
)

func newTestWinCapturer(bounds Rect, startMs int64, clipFn func() (Rect, bool)) (*winCapturer, *int64) {
	now := startMs
	c := &winCapturer{
		evCh:          make(chan CaptureEvent, 64),
		escapeCh:      make(chan struct{}, 1),
		stopCh:        make(chan struct{}),
		done:          make(chan struct{}),
		getClipCursor: clipFn,
		nowMs:         func() int64 { return now },
	}
	c.boundsPtr.Store(&bounds)
	c.rawSpeedBits.Store(math.Float64bits(1.0))
	return c, &now
}

func drainCaptureEvents(ch chan CaptureEvent) []CaptureEvent {
	var out []CaptureEvent
	for {
		select {
		case ev := <-ch:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func TestWinMouseSpeedMultiplier(t *testing.T) {
	cases := []struct {
		speed int
		want  float64
	}{
		{1, 0.03125},
		{2, 0.0625},
		{6, 0.5},
		{10, 1.0},
		{14, 2.0},
		{20, 3.5},
	}
	for _, tc := range cases {
		if got := winMouseSpeedMultiplier(tc.speed); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("winMouseSpeedMultiplier(%d) = %v, want %v", tc.speed, got, tc.want)
		}
	}
}

func TestWinCapturerRawInputDrivesRemoteMovesAndSubpixelSpeed(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	c, now := newTestWinCapturer(bounds, 1000, func() (Rect, bool) { return bounds, true })
	c.rawInputActive.Store(true)
	c.remoteActive.Store(true)
	c.rawSpeedBits.Store(math.Float64bits(winMouseSpeedMultiplier(6))) // 0.5x

	// Three 1px raw deltas accumulate to 1.5px -> should emit exactly one DX=1 event with 0.5 remainder carried.
	c.handleRawMouseDelta(1, 0)
	*now += 10
	c.handleRawMouseDelta(1, 0)
	*now += 10
	c.handleRawMouseDelta(1, 0)

	evs := drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Kind != CaptureInput || evs[0].Input.Type != InputMouseMoveRel || evs[0].Input.DX != 1 || evs[0].Input.DY != 0 {
		t.Fatalf("expected single DX=1 event from 3x1px at 0.5x speed, got %+v", evs)
	}
	// One more 1px delta finishes the next whole pixel (0.5 + 0.5 = 1.0).
	*now += 10
	c.handleRawMouseDelta(1, -4)
	evs = drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Input.DX != 1 || evs[0].Input.DY != -2 {
		t.Fatalf("expected DX=1 DY=-2, got %+v", evs)
	}
}

func TestWinCapturerBlocksSpuriousEdgeHitUnderClipCursorOrSyntheticWarp(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 3840, H: 2160}
	clipped := Rect{X: 100, Y: 100, W: 1280, H: 720}
	curClip := bounds

	c, now := newTestWinCapturer(bounds, 1000, func() (Rect, bool) { return curClip, true })
	c.rawInputActive.Store(true)
	c.rawSeenRel.Store(true)

	// 1. Prime last position inside desktop.
	c.handleLocalMouseMove(10, 500)

	// 2. Under tight ClipCursor (e.g. UE game client), edge-hit must be blocked even with real raw move.
	curClip = clipped
	c.handleRawMouseDelta(-20, 0)
	*now += 10
	c.handleLocalMouseMove(0, 500)
	if evs := drainCaptureEvents(c.evCh); len(evs) != 0 {
		t.Fatalf("expected edge-hit blocked under ClipCursor, got %+v", evs)
	}

	// 3. Unclipped, but synthetic warp to x=0 with NO recent outward raw move must be blocked.
	curClip = bounds
	*now += 500 // expire previous raw move
	c.handleLocalMouseMove(10, 500)
	c.handleLocalMouseMove(0, 500)
	if evs := drainCaptureEvents(c.evCh); len(evs) != 0 {
		t.Fatalf("expected synthetic edge warp blocked without raw input, got %+v", evs)
	}

	// 4. Unclipped + real recent outward raw move + cursor at left edge -> MUST emit EdgeLeft.
	*now += 300
	c.handleLocalMouseMove(10, 500)
	c.handleRawMouseDelta(-15, 0)
	*now += 10
	c.handleLocalMouseMove(0, 500)
	evs := drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Kind != CaptureEdgeHit || evs[0].Edge != EdgeLeft {
		t.Fatalf("expected EdgeLeft on real unclipped raw push, got %+v", evs)
	}
}

func TestWinCapturerFallsBackToHookWhenRemoteRawInputStops(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 3840, H: 2160}
	c, _ := newTestWinCapturer(bounds, 1000, func() (Rect, bool) { return bounds, true })
	c.rawInputActive.Store(true)
	c.rawSeenRel.Store(true)
	c.remoteActive.Store(true)
	c.anchorX = 1920
	c.anchorY = 1080
	c.rawRemoteCount.Store(0)

	// First 2 hook moves wait in grace period for WM_INPUT.
	c.handleRemoteHookMouseMove(1910, 1080)
	c.handleRemoteHookMouseMove(1910, 1080)
	if evs := drainCaptureEvents(c.evCh); len(evs) != 0 {
		t.Fatalf("expected 2-event grace period before hook fallback, got %+v", evs)
	}

	// 3rd hook move falls back and emits DX=-10.
	c.handleRemoteHookMouseMove(1910, 1080)
	evs := drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Kind != CaptureInput || evs[0].Input.Type != InputMouseMoveRel || evs[0].Input.DX != -10 || evs[0].Input.DY != 0 {
		t.Fatalf("expected fallback DX=-10 on 3rd move without WM_INPUT, got %+v", evs)
	}

	// Once WM_INPUT delivers a delta in remote mode, hook must NOT double-emit.
	c.handleRawMouseDelta(-5, 0)
	_ = drainCaptureEvents(c.evCh)
	c.handleRemoteHookMouseMove(1900, 1080)
	if evs := drainCaptureEvents(c.evCh); len(evs) != 0 {
		t.Fatalf("expected no double-emit once WM_INPUT is active in remote mode, got %+v", evs)
	}
}
