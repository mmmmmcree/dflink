//go:build windows

package kvm

import (
	"math"
	"syscall"
	"testing"
)

func newTestWinCapturer(bounds Rect, startMs int64, clipFn func() (Rect, bool)) (*winCapturer, *int64) {
	now := startMs
	cx, cy := bounds.Center()
	c := &winCapturer{
		evCh:            make(chan CaptureEvent, 64),
		escapeCh:        make(chan struct{}, 1),
		stopCh:          make(chan struct{}),
		done:            make(chan struct{}),
		getClipCursor:   clipFn,
		clearClipCursor: func() {},
		getCursorPos:    func() (int, int, bool) { return cx, cy, true },
		setCursorPos: func(x, y int) bool {
			cx, cy = x, y
			return true
		},
		getPrimaryRect:  func() Rect { return bounds },
		setCursorHidden: func(bool, int, int) {},
		nowMs:           func() int64 { return now },
	}
	c.boundsPtr.Store(&bounds)
	c.anchorX = int32(cx)
	c.anchorY = int32(cy)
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
	c.hookClipped.Store(true)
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

func TestWinCapturerUsesHookBallisticsWithoutRawDoubleEmit(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 3840, H: 2160}
	curX, curY := 1920, 1080
	c, _ := newTestWinCapturer(bounds, 1000, func() (Rect, bool) { return bounds, true })
	c.getCursorPos = func() (int, int, bool) { return curX, curY, true }
	c.rawInputActive.Store(true)
	c.rawSeenRel.Store(true)
	c.remoteActive.Store(true)

	// Accelerated WH_MOUSE_LL delta (e.g. EPP 49px for 20 raw counts) must be emitted directly.
	c.handleRemoteHookMouseMove(1969, 1080)
	evs := drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Kind != CaptureInput || evs[0].Input.Type != InputMouseMoveRel || evs[0].Input.DX != 49 || evs[0].Input.DY != 0 {
		t.Fatalf("expected hook delta DX=49, got %+v", evs)
	}

	// Raw Input must NOT emit or double-count while unclipped.
	c.handleRawMouseDelta(20, 0)
	if evs := drainCaptureEvents(c.evCh); len(evs) != 0 {
		t.Fatalf("expected no double-emit from WM_INPUT while hook is unclipped, got %+v", evs)
	}

	// External app warping cursor to (500,500) must not cause a jump: delta uses live GetCursorPos().
	curX, curY = 500, 500
	c.handleRemoteHookMouseMove(512, 503)
	evs = drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Input.DX != 12 || evs[0].Input.DY != 3 {
		t.Fatalf("expected jump-free delta DX=12 DY=3 from live cursor pos, got %+v", evs)
	}
}

func TestWinCapturerFallsBackToRawInputWhenClippedInRemoteMode(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 3840, H: 2160}
	clipped := Rect{X: 1920, Y: 1080, W: 1, H: 1}
	curClip := clipped
	c, _ := newTestWinCapturer(bounds, 1000, func() (Rect, bool) { return curClip, true })
	c.rawInputActive.Store(true)
	c.rawSeenRel.Store(true)
	c.remoteActive.Store(true)

	// Persistent tight ClipCursor causes hook dx==0,dy==0 -> flips hookClipped=true.
	c.handleRemoteHookMouseMove(1920, 1080)
	if !c.hookClipped.Load() {
		t.Fatalf("expected hookClipped=true under persistent tight ClipCursor")
	}

	// Raw Input fallback seamlessly emits deltas while clipped.
	c.handleRawMouseDelta(-15, 4)
	evs := drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Input.DX != -15 || evs[0].Input.DY != 4 {
		t.Fatalf("expected Raw Input fallback delta DX=-15 DY=4 while clipped, got %+v", evs)
	}

	// Once ClipCursor clears, hook clears hookClipped and resumes Windows-accelerated deltas without double-emit.
	curClip = bounds
	c.handleRemoteHookMouseMove(1938, 1080)
	if c.hookClipped.Load() {
		t.Fatalf("expected hookClipped=false after ClipCursor cleared")
	}
	evs = drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Input.DX != 18 || evs[0].Input.DY != 0 {
		t.Fatalf("expected hook delta DX=18 after unclip, got %+v", evs)
	}
	c.handleRawMouseDelta(10, 0)
	if evs := drainCaptureEvents(c.evCh); len(evs) != 0 {
		t.Fatalf("expected no double-emit from WM_INPUT after unclip, got %+v", evs)
	}
}

func TestWinCapturerNoOppositeDirectionRawDebt(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 3840, H: 2160}
	c, now := newTestWinCapturer(bounds, 1000, func() (Rect, bool) { return bounds, true })
	c.rawInputActive.Store(true)
	c.rawSeenRel.Store(true)

	// Continuous rightward motion (+500 counts) with no 150ms pause, then immediate reversal left (-10 counts).
	c.handleLocalMouseMove(200, 500)
	c.handleRawMouseDelta(500, 0)
	*now += 10
	c.handleRawMouseDelta(-10, 0)
	*now += 10
	c.handleLocalMouseMove(0, 500)

	evs := drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Kind != CaptureEdgeHit || evs[0].Edge != EdgeLeft {
		t.Fatalf("expected immediate EdgeLeft with no opposite-direction raw debt, got %+v", evs)
	}
}

func TestWinCapturerHookBeforeRawInputPendingEdge(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 3840, H: 2160}
	c, now := newTestWinCapturer(bounds, 1000, func() (Rect, bool) { return bounds, true })
	c.rawInputActive.Store(true)
	c.rawSeenRel.Store(true)

	// Prime inside desktop, then simulate >150ms idle.
	c.handleLocalMouseMove(10, 500)
	*now += 300

	// WH_MOUSE_LL arrives BEFORE WM_INPUT: must hold pending edge, not emit yet.
	c.handleLocalMouseMove(-12, 500)
	if evs := drainCaptureEvents(c.evCh); len(evs) != 0 {
		t.Fatalf("expected no emit before confirming WM_INPUT, got %+v", evs)
	}

	// Confirming WM_INPUT arrives 1ms later -> emits EdgeLeft with OvershootDX=-12.
	*now += 1
	c.handleRawMouseDelta(-15, 0)
	evs := drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Kind != CaptureEdgeHit || evs[0].Edge != EdgeLeft || evs[0].OvershootDX != -12 {
		t.Fatalf("expected pending EdgeLeft with OvershootDX=-12, got %+v", evs)
	}

	// Opposite WM_INPUT must cancel pending edge.
	*now += 300
	c.handleLocalMouseMove(10, 500)
	c.handleLocalMouseMove(-8, 500)
	*now += 1
	c.handleRawMouseDelta(10, 0)
	if evs := drainCaptureEvents(c.evCh); len(evs) != 0 {
		t.Fatalf("expected opposite WM_INPUT to cancel pending edge, got %+v", evs)
	}

	// Synthetic warp with NO WM_INPUT must emit nothing.
	*now += 300
	c.handleLocalMouseMove(10, 500)
	c.handleLocalMouseMove(-8, 500)
	*now += winPendingEdgeMaxAgeMs + 5
	c.handleRawMouseDelta(-10, 0)
	if evs := drainCaptureEvents(c.evCh); len(evs) != 0 {
		t.Fatalf("expected expired pending edge not to emit, got %+v", evs)
	}
}

func TestWinCapturerDeceleratingUnclampedOvershootTriggersEdge(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 3840, H: 2160}
	c, now := newTestWinCapturer(bounds, 1000, func() (Rect, bool) { return bounds, true })
	c.rawInputActive.Store(true)
	c.rawSeenRel.Store(true)
	c.cooldownEnd.Store(1050)

	// Blocked during cooldown with large unclamped overshoot x=-30.
	c.handleLocalMouseMove(-30, 500)
	if evs := drainCaptureEvents(c.evCh); len(evs) != 0 {
		t.Fatalf("expected blocked during cooldown, got %+v", evs)
	}

	// After cooldown, slower push x=-10 must still trigger EdgeLeft with OvershootDX=-10.
	*now = 1060
	c.handleRawMouseDelta(-10, 0)
	c.handleLocalMouseMove(-10, 500)
	evs := drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Kind != CaptureEdgeHit || evs[0].Edge != EdgeLeft || evs[0].OvershootDX != -10 {
		t.Fatalf("expected EdgeLeft on decelerating overshoot x=-10, got %+v", evs)
	}
}

func TestWinCapturerEdgeMaskIgnoresUnconnectedEdgesAndCooldown(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 3840, H: 2160}
	c, now := newTestWinCapturer(bounds, 1000, func() (Rect, bool) { return bounds, true })
	c.rawInputActive.Store(true)
	c.rawSeenRel.Store(true)
	c.SetEdgeMask(EdgeBit(EdgeLeft))

	// Grazing top edge (unconnected) with upward raw delta must emit nothing and arm NO cooldown.
	c.handleLocalMouseMove(100, 10)
	c.handleRawMouseDelta(0, -20)
	*now += 5
	c.handleLocalMouseMove(100, 0)
	if evs := drainCaptureEvents(c.evCh); len(evs) != 0 {
		t.Fatalf("expected unconnected top edge ignored, got %+v", evs)
	}

	// 10ms later hitting connected left edge must immediately emit EdgeLeft.
	*now += 10
	c.handleRawMouseDelta(-20, 0)
	c.handleLocalMouseMove(0, 0)
	evs := drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Kind != CaptureEdgeHit || evs[0].Edge != EdgeLeft {
		t.Fatalf("expected immediate EdgeLeft without cooldown poison, got %+v", evs)
	}
}

func TestWinCapturerPreWarpJumpGuard(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 3840, H: 2160}
	curX, curY := 1920, 1080
	c, now := newTestWinCapturer(bounds, 1000, func() (Rect, bool) { return bounds, true })
	c.getCursorPos = func() (int, int, bool) { return curX, curY, true }
	c.remoteActive.Store(true)
	c.remoteEnterGuardUntil.Store(*now + winRemoteEnterGuardMs)

	// Multiple consecutive pre-warp artifact jumps (-1920px) within 50ms must all be dropped.
	for i := 0; i < 3; i++ {
		*now += 2
		c.handleRemoteHookMouseMove(0, 1080)
	}
	if evs := drainCaptureEvents(c.evCh); len(evs) != 0 {
		t.Fatalf("expected consecutive huge pre-warp jumps dropped, got %+v", evs)
	}

	// Subsequent normal move (-45px) must be emitted cleanly and clear the guard.
	*now += 2
	c.handleRemoteHookMouseMove(1875, 1080)
	evs := drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Kind != CaptureInput || evs[0].Input.DX != -45 || evs[0].Input.DY != 0 {
		t.Fatalf("expected normal DX=-45 after jump guard cleared, got %+v", evs)
	}
	if c.remoteEnterGuardUntil.Load() != 0 {
		t.Fatalf("expected guard cleared after normal move")
	}

	// Guard also expires naturally after winRemoteEnterGuardMs.
	c.remoteEnterGuardUntil.Store(*now + winRemoteEnterGuardMs)
	*now += winRemoteEnterGuardMs + 1
	c.handleRemoteHookMouseMove(1000, 1080)
	evs = drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Input.DX != -920 {
		t.Fatalf("expected move emitted after guard expired, got %+v", evs)
	}
}

func TestWinCapturerCornerOvershootPriority(t *testing.T) {
	bounds := Rect{X: 0, Y: 0, W: 3840, H: 2160}
	c, now := newTestWinCapturer(bounds, 1000, func() (Rect, bool) { return bounds, true })
	c.rawInputActive.Store(true)
	c.rawSeenRel.Store(true)
	c.SetEdgeMask(EdgeBit(EdgeLeft) | EdgeBit(EdgeUp))

	// Cursor sits on left edge (x=0, y=10) then slides straight UP past top edge (x=0, y=-15).
	c.handleLocalMouseMove(0, 10)
	c.handleRawMouseDelta(0, -25)
	*now += 5
	c.handleLocalMouseMove(0, -15)

	evs := drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Kind != CaptureEdgeHit || evs[0].Edge != EdgeUp || evs[0].OvershootDY != -15 {
		t.Fatalf("expected EdgeUp with OvershootDY=-15 at corner, got %+v", evs)
	}
}

func TestWinCapturerAsymmetricDualMonitorBottomEdgeAndWarp(t *testing.T) {
	m1 := Rect{X: 0, Y: 0, W: 3840, H: 2160}
	m2 := Rect{X: 3840, Y: 0, W: 2160, H: 3840}
	union := Rect{X: 0, Y: 0, W: 6000, H: 3840}
	mons := []Rect{m1, m2}

	c, now := newTestWinCapturer(union, 1000, func() (Rect, bool) { return union, true })
	var warpedX, warpedY int
	c.getBounds = func() Rect { return union }
	c.getMonitors = func() []Rect { return mons }
	c.monitorsPtr.Store(&mons)
	c.monitorsUpdatedMs.Store(*now)
	c.getPrimaryRect = func() Rect { return m1 }
	c.setCursorPos = func(x, y int) bool {
		warpedX, warpedY = x, y
		return true
	}
	c.SetEdgeMask(EdgeBit(EdgeLeft) | EdgeBit(EdgeRight) | EdgeBit(EdgeDown))

	// Internal seam M1 <-> M2 must not trigger EdgeRight.
	c.handleLocalMouseMove(3830, 1000)
	*now += 5
	c.handleLocalMouseMove(3839, 1000)
	if evs := drainCaptureEvents(c.evCh); len(evs) != 0 {
		t.Fatalf("internal seam M1->M2 triggered edge hit: %+v", evs)
	}

	// Bottom edge of primary M1 (Y=2159) must trigger EdgeDown even though union bottom is 3839.
	*now += 100
	c.handleLocalMouseMove(1500, 2150)
	*now += 5
	c.handleLocalMouseMove(1500, 2159)
	evs := drainCaptureEvents(c.evCh)
	if len(evs) != 1 || evs[0].Kind != CaptureEdgeHit || evs[0].Edge != EdgeDown {
		t.Fatalf("expected EdgeDown at M1 bottom Y=2159, got %+v", evs)
	}

	// Returning from Mac (EdgeDown, normPos=0.32) must warp onto M1 (Y=2153), never dead void (Y=3833).
	if err := c.SetRemoteCapture(false, EdgeDown, 0.32); err != nil {
		t.Fatalf("SetRemoteCapture(false) error: %v", err)
	}
	if !rectContainsPoint(m1, warpedX, warpedY) || warpedY != 2153 {
		t.Fatalf("return warp landed at (%d,%d), want on M1 at y=2153", warpedX, warpedY)
	}
}

func TestWinCapturerHidesAndRestoresCursorOnRemoteTransition(t *testing.T) {
	m1 := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	c, _ := newTestWinCapturer(m1, 1000, func() (Rect, bool) { return m1, true })
	var events []string
	var curX, curY int
	var hideCalls []struct {
		hidden bool
		ax, ay int
	}
	var setPosCalls [][2]int
	c.getCursorPos = func() (int, int, bool) { return curX, curY, true }
	c.setCursorPos = func(x, y int) bool {
		curX, curY = x, y
		setPosCalls = append(setPosCalls, [2]int{x, y})
		events = append(events, "pos")
		return true
	}
	c.setCursorHidden = func(hidden bool, ax, ay int) {
		hideCalls = append(hideCalls, struct {
			hidden bool
			ax, ay int
		}{hidden: hidden, ax: ax, ay: ay})
		if hidden {
			events = append(events, "hide")
		} else {
			events = append(events, "show")
		}
	}

	// Entering remote hides cursor at verified primary center anchor.
	if err := c.SetRemoteCapture(true, EdgeNone, 0.5); err != nil {
		t.Fatalf("SetRemoteCapture(true) error: %v", err)
	}
	if len(hideCalls) != 1 || !hideCalls[0].hidden || hideCalls[0].ax != 960 || hideCalls[0].ay != 540 {
		t.Fatalf("unexpected hide call on enter: %+v", hideCalls)
	}

	// Returning with EdgeRight restores cursor BEFORE warping to right edge.
	events = nil
	setPosCalls = nil
	if err := c.SetRemoteCapture(false, EdgeRight, 0.5); err != nil {
		t.Fatalf("SetRemoteCapture(false, EdgeRight) error: %v", err)
	}
	if len(events) < 2 || events[0] != "show" || events[1] != "pos" {
		t.Fatalf("expected show before return warp pos, got %v", events)
	}
	if curX != m1.X+m1.W-1-winEdgeWarpInset {
		t.Fatalf("expected warp to right edge x=%d, got %d", m1.X+m1.W-1-winEdgeWarpInset, curX)
	}

	// Returning with EdgeNone while stationary restores cursor and nudges to refresh WM_SETCURSOR.
	events = nil
	setPosCalls = nil
	curX, curY = 960, 540
	if err := c.SetRemoteCapture(false, EdgeNone, 0.5); err != nil {
		t.Fatalf("SetRemoteCapture(false, EdgeNone) error: %v", err)
	}
	if len(events) < 3 || events[0] != "show" {
		t.Fatalf("expected show followed by nudge pos calls, got %v", events)
	}
	if len(setPosCalls) != 2 || setPosCalls[0] == setPosCalls[1] || setPosCalls[1] != [2]int{960, 540} {
		t.Fatalf("expected 1px nudge and restore to (960,540), got %v", setPosCalls)
	}
}

func TestWinBlankCursorAndOverlayCreation(t *testing.T) {
	hInst, _, _ := procGetModuleHandleW.Call(0)
	blank := winCreateBlankCursor(hInst)
	if blank == 0 {
		t.Fatalf("winCreateBlankCursor returned 0")
	}
	defer winDestroyCursor(blank)

	winHookCBOnce.Do(func() {
		winMouseCB = syscall.NewCallback(winMouseHookProc)
		winKbdCB = syscall.NewCallback(winKeyboardHookProc)
		winRawWndCB = syscall.NewCallback(winRawInputWndProc)
		winCursorHideCB = syscall.NewCallback(winCursorHideWndProc)
	})
	fgBefore, _, _ := procGetForegroundWindow.Call()
	hwnd := createCursorHideOverlay(hInst, blank)
	if hwnd == 0 {
		t.Fatalf("createCursorHideOverlay returned 0")
	}
	defer destroyCursorHideOverlay(hwnd)
	fgAfter, _, _ := procGetForegroundWindow.Call()
	if fgBefore != fgAfter {
		t.Fatalf("overlay creation changed foreground window: before=%x after=%x", fgBefore, fgAfter)
	}
}
