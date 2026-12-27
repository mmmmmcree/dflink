package kvm

import "testing"

func newTestClickpad() *touchpadState {
	// 10 units/mm on both axes
	return newTouchpadState(touchpadConfig{
		MinX: 0, MaxX: 1500, ResX: 10,
		MinY: 0, MaxY: 1000, ResY: 10,
		HasMT:       true,
		IsButtonPad: true,
	})
}

func TestTouchpadSingleFingerMoveAndSubpixelAccum(t *testing.T) {
	tp := newTestClickpad()
	// Initial touch must never emit jump delta.
	tp.HandleAbs(tpAbsMTSlot, 0)
	tp.HandleAbs(tpAbsMTTrackingID, 1)
	tp.HandleAbs(tpAbsMTPosX, 500)
	tp.HandleAbs(tpAbsMTPosY, 500)
	res := tp.HandleSyn(1000, false, 1.5)
	if res.DX != 0 || res.DY != 0 {
		t.Fatalf("initial touch emitted (%d,%d), want (0,0)", res.DX, res.DY)
	}

	// Tiny sub-unit step (0.01mm? use 1 unit = 0.1mm -> ~2.5px at 1.5x)
	// Better test accumulation with ResX=1000 -> 1 unit = 0.001mm -> 0.02475px.
	tpFine := newTouchpadState(touchpadConfig{
		MinX: 0, MaxX: 100000, ResX: 1000,
		MinY: 0, MaxY: 100000, ResY: 1000,
		HasMT:       true,
		IsButtonPad: true,
	})
	tpFine.HandleAbs(tpAbsMTSlot, 0)
	tpFine.HandleAbs(tpAbsMTTrackingID, 1)
	tpFine.HandleAbs(tpAbsMTPosX, 1000)
	tpFine.HandleAbs(tpAbsMTPosY, 1000)
	tpFine.HandleSyn(1000, true, 1.0)

	totalDX := 0
	for i := 1; i <= 10; i++ {
		tpFine.HandleAbs(tpAbsMTPosX, int32(1000+i*10)) // 0.01mm per frame -> <1px each
		r := tpFine.HandleSyn(int64(1000+i*10), true, 1.0)
		totalDX += r.DX
	}
	if totalDX <= 0 {
		t.Fatalf("expected subpixel accumulation to emit positive DX, got %d", totalDX)
	}
}

func TestTouchpadJumpRejection(t *testing.T) {
	tp := newTestClickpad()
	tp.HandleAbs(tpAbsMTSlot, 0)
	tp.HandleAbs(tpAbsMTTrackingID, 1)
	tp.HandleAbs(tpAbsMTPosX, 200)
	tp.HandleAbs(tpAbsMTPosY, 200)
	tp.HandleSyn(1000, false, 1.0)

	// 400 units = 40mm > 25mm jump threshold -> must discard
	tp.HandleAbs(tpAbsMTPosX, 600)
	tp.HandleAbs(tpAbsMTPosY, 200)
	res := tp.HandleSyn(1010, false, 1.0)
	if res.DX != 0 || res.DY != 0 {
		t.Fatalf("expected jump to be discarded, got (%d,%d)", res.DX, res.DY)
	}
}

func TestTouchpadTapToClick(t *testing.T) {
	cases := []struct {
		name    string
		fingers int
		remote  bool
		wantBtn uint8
	}{
		{"one_finger_remote", 1, true, ButtonLeft},
		{"two_finger_remote", 2, true, ButtonRight},
		{"three_finger_remote", 3, true, ButtonMiddle},
		{"one_finger_local", 1, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tp := newTestClickpad()
			for i := 0; i < tc.fingers; i++ {
				tp.HandleAbs(tpAbsMTSlot, int32(i))
				tp.HandleAbs(tpAbsMTTrackingID, int32(i+1))
				tp.HandleAbs(tpAbsMTPosX, int32(100+i*100))
				tp.HandleAbs(tpAbsMTPosY, 100)
			}
			tp.HandleSyn(1000, tc.remote, 1.0)
			for i := 0; i < tc.fingers; i++ {
				tp.HandleAbs(tpAbsMTSlot, int32(i))
				tp.HandleAbs(tpAbsMTTrackingID, -1)
			}
			res := tp.HandleSyn(1100, tc.remote, 1.0)
			if tc.wantBtn == 0 {
				if len(res.Buttons) != 0 {
					t.Fatalf("local tap emitted buttons: %+v", res.Buttons)
				}
				return
			}
			if len(res.Buttons) != 2 || res.Buttons[0].Button != tc.wantBtn || !res.Buttons[0].Down || res.Buttons[1].Button != tc.wantBtn || res.Buttons[1].Down {
				t.Fatalf("unexpected tap buttons: %+v, want down+up for %d", res.Buttons, tc.wantBtn)
			}
		})
	}
}

func TestTouchpadTwoFingerNaturalScroll(t *testing.T) {
	tp := newTestClickpad()
	for i := 0; i < 2; i++ {
		tp.HandleAbs(tpAbsMTSlot, int32(i))
		tp.HandleAbs(tpAbsMTTrackingID, int32(i+1))
		tp.HandleAbs(tpAbsMTPosX, int32(200+i*100))
		tp.HandleAbs(tpAbsMTPosY, 200)
	}
	tp.HandleSyn(1000, true, 1.0)

	// Move both fingers down by 5mm (50 units) -> natural scroll +120
	for i := 0; i < 2; i++ {
		tp.HandleAbs(tpAbsMTSlot, int32(i))
		tp.HandleAbs(tpAbsMTPosY, 250)
	}
	res := tp.HandleSyn(1020, true, 1.0)
	if res.WheelDY <= 0 || res.DX != 0 || res.DY != 0 {
		t.Fatalf("remote 2-finger scroll got %+v, want WheelDY>0 and DX=DY=0", res)
	}

	// Local 2-finger scroll must emit no move and no wheel so edges never trigger.
	for i := 0; i < 2; i++ {
		tp.HandleAbs(tpAbsMTSlot, int32(i))
		tp.HandleAbs(tpAbsMTPosY, 300)
	}
	localRes := tp.HandleSyn(1040, false, 1.0)
	if localRes.DX != 0 || localRes.DY != 0 || localRes.WheelDX != 0 || localRes.WheelDY != 0 {
		t.Fatalf("local 2-finger scroll emitted %+v, want all zero", localRes)
	}
}

func TestTouchpadClickpadRightClickAndDrag(t *testing.T) {
	tp := newTestClickpad()
	// Put 2 fingers down and physically click -> ButtonRight down
	for i := 0; i < 2; i++ {
		tp.HandleAbs(tpAbsMTSlot, int32(i))
		tp.HandleAbs(tpAbsMTTrackingID, int32(i+1))
		tp.HandleAbs(tpAbsMTPosX, int32(200+i*100))
		tp.HandleAbs(tpAbsMTPosY, 200)
	}
	tp.HandleSyn(1000, true, 1.0)
	ev := tp.HandleKey(tpBtnLeft, 1, true)
	if len(ev) != 1 || ev[0].Button != ButtonRight || !ev[0].Down {
		t.Fatalf("2-finger click got %+v, want ButtonRight down", ev)
	}

	// Drag with second finger while holding clickpad -> moves cursor
	tp.HandleAbs(tpAbsMTSlot, 1)
	tp.HandleAbs(tpAbsMTPosX, 350)
	res := tp.HandleSyn(1020, true, 1.0)
	if res.DX <= 0 {
		t.Fatalf("click-and-drag expected positive DX, got %+v", res)
	}

	// Lift one finger BEFORE releasing click -> release must still send ButtonRight up
	tp.HandleAbs(tpAbsMTSlot, 1)
	tp.HandleAbs(tpAbsMTTrackingID, -1)
	tp.HandleSyn(1030, true, 1.0)
	evUp := tp.HandleKey(tpBtnLeft, 0, true)
	if len(evUp) != 1 || evUp[0].Button != ButtonRight || evUp[0].Down {
		t.Fatalf("click release got %+v, want ButtonRight up", evUp)
	}
}

func TestTouchpadFingerCountTransitionNoJump(t *testing.T) {
	tp := newTestClickpad()
	for i := 0; i < 2; i++ {
		tp.HandleAbs(tpAbsMTSlot, int32(i))
		tp.HandleAbs(tpAbsMTTrackingID, int32(i+1))
		tp.HandleAbs(tpAbsMTPosX, int32(200+i*300))
		tp.HandleAbs(tpAbsMTPosY, 200)
	}
	tp.HandleSyn(1000, false, 1.0)

	// Lift slot 1, leaving only slot 0 at a shifted coordinate -> must not jump
	tp.HandleAbs(tpAbsMTSlot, 1)
	tp.HandleAbs(tpAbsMTTrackingID, -1)
	tp.HandleAbs(tpAbsMTSlot, 0)
	tp.HandleAbs(tpAbsMTPosX, 260)
	res := tp.HandleSyn(1020, false, 1.0)
	if res.DX != 0 || res.DY != 0 {
		t.Fatalf("2->1 transition emitted (%d,%d), want (0,0)", res.DX, res.DY)
	}
}

func TestTouchpadResetTransitionSuppressesTap(t *testing.T) {
	tp := newTestClickpad()
	tp.HandleAbs(tpAbsMTSlot, 0)
	tp.HandleAbs(tpAbsMTTrackingID, 1)
	tp.HandleAbs(tpAbsMTPosX, 200)
	tp.HandleAbs(tpAbsMTPosY, 200)
	tp.HandleSyn(1000, true, 1.0)

	tp.ResetTransition(true)
	tp.HandleAbs(tpAbsMTTrackingID, -1)
	res := tp.HandleSyn(1050, true, 1.0)
	if len(res.Buttons) != 0 {
		t.Fatalf("expected ResetTransition to suppress tap, got %+v", res.Buttons)
	}
}
