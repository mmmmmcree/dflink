package kvm

import "math"

const (
	tpMaxSlots         = 10
	tpBasePxPerMM      = 22.0
	tpMaxJumpMM        = 25.0
	tpTapMaxDurationMs = 220
	tpTapMaxMoveMM     = 4.0
	tpScrollMMPerNotch = 4.0

	tpAbsX            = 0x00
	tpAbsY            = 0x01
	tpAbsMTSlot       = 0x2f
	tpAbsMTPosX       = 0x35
	tpAbsMTPosY       = 0x36
	tpAbsMTTrackingID = 0x39

	tpBtnLeft   = 0x110
	tpBtnRight  = 0x111
	tpBtnMiddle = 0x112
	tpBtnTouch  = 0x14a
)

type touchpadConfig struct {
	MinX, MaxX, ResX int32
	MinY, MaxY, ResY int32
	HasMT            bool
	IsButtonPad      bool
}

type touchpadButtonEvent struct {
	Button uint8
	Down   bool
}

type touchpadResult struct {
	DX      int
	DY      int
	WheelDX int
	WheelDY int
	Buttons []touchpadButtonEvent
}

type touchpadSlot struct {
	active  bool
	x       int32
	y       int32
	prevX   int32
	prevY   int32
	hasPrev bool
}

type touchpadState struct {
	cfg             touchpadConfig
	slots           [tpMaxSlots]touchpadSlot
	curSlot         int
	seenMT          bool
	stActive        bool
	stX             int32
	stY             int32
	stPrevX         int32
	stPrevY         int32
	stHasPrev       bool
	prevActiveCount int
	peakFingers     int
	touchStartMs    int64
	touchMoveMM     float64
	touchHadClick   bool
	touchHadScroll  bool
	suppressTap     bool
	pressedClickBtn uint8
	lastMoveMs      int64
	remX            float64
	remY            float64
	wheelAccumX     float64
	wheelAccumY     float64
}

func newTouchpadState(cfg touchpadConfig) *touchpadState {
	return &touchpadState{cfg: cfg}
}

func (t *touchpadState) unitsToMMX(du int32) float64 {
	if t.cfg.ResX > 0 {
		return float64(du) / float64(t.cfg.ResX)
	}
	span := float64(t.cfg.MaxX - t.cfg.MinX)
	if span > 0 {
		return float64(du) / span * 100.0
	}
	return 0
}

func (t *touchpadState) unitsToMMY(du int32) float64 {
	if t.cfg.ResY > 0 {
		return float64(du) / float64(t.cfg.ResY)
	}
	span := float64(t.cfg.MaxY - t.cfg.MinY)
	if span > 0 {
		return float64(du) / span * 65.0
	}
	return 0
}

func (t *touchpadState) activeCount() int {
	if t.seenMT {
		n := 0
		for i := range t.slots {
			if t.slots[i].active {
				n++
			}
		}
		return n
	}
	if t.stActive {
		return 1
	}
	return 0
}

// HandleAbs processes EV_ABS events for MT Type B slots and legacy single-touch fallback.
func (t *touchpadState) HandleAbs(code uint16, value int32) {
	switch code {
	case tpAbsMTSlot:
		t.seenMT = true
		if value >= 0 && value < tpMaxSlots {
			t.curSlot = int(value)
		}
	case tpAbsMTTrackingID:
		t.seenMT = true
		if value >= 0 {
			if !t.slots[t.curSlot].active {
				t.slots[t.curSlot].hasPrev = false
			}
			t.slots[t.curSlot].active = true
		} else {
			t.slots[t.curSlot].active = false
			t.slots[t.curSlot].hasPrev = false
		}
	case tpAbsMTPosX:
		t.seenMT = true
		t.slots[t.curSlot].x = value
	case tpAbsMTPosY:
		t.seenMT = true
		t.slots[t.curSlot].y = value
	case tpAbsX:
		if !t.seenMT {
			t.stX = value
		}
	case tpAbsY:
		if !t.seenMT {
			t.stY = value
		}
	}
}

// HandleKey processes touchpad button events (ignoring key repeats).
func (t *touchpadState) HandleKey(code uint16, value int32, remote bool) []touchpadButtonEvent {
	if value == 2 {
		return nil
	}
	down := value != 0
	if code == tpBtnTouch {
		t.stActive = down
		if !down {
			t.stHasPrev = false
		}
		return nil
	}

	if t.cfg.IsButtonPad {
		if code != tpBtnLeft {
			return nil
		}
		if down {
			t.touchHadClick = true
			if !remote {
				return nil
			}
			n := t.activeCount()
			btn := ButtonLeft
			if n >= 3 {
				btn = ButtonMiddle
			} else if n == 2 {
				btn = ButtonRight
			}
			t.pressedClickBtn = btn
			return []touchpadButtonEvent{{Button: btn, Down: true}}
		}
		if t.pressedClickBtn != 0 {
			btn := t.pressedClickBtn
			t.pressedClickBtn = 0
			return []touchpadButtonEvent{{Button: btn, Down: false}}
		}
		return nil
	}

	var btn uint8
	switch code {
	case tpBtnLeft:
		btn = ButtonLeft
	case tpBtnRight:
		btn = ButtonRight
	case tpBtnMiddle:
		btn = ButtonMiddle
	default:
		return nil
	}
	if down {
		t.touchHadClick = true
	}
	if !remote {
		return nil
	}
	return []touchpadButtonEvent{{Button: btn, Down: down}}
}

func (t *touchpadState) collectActive() []*touchpadSlot {
	if t.seenMT {
		out := make([]*touchpadSlot, 0, tpMaxSlots)
		for i := range t.slots {
			if t.slots[i].active {
				out = append(out, &t.slots[i])
			}
		}
		return out
	}
	if t.stActive {
		// Mirror single-touch state through a temporary view updated back in HandleSyn.
		return []*touchpadSlot{{
			active:  true,
			x:       t.stX,
			y:       t.stY,
			prevX:   t.stPrevX,
			prevY:   t.stPrevY,
			hasPrev: t.stHasPrev,
		}}
	}
	return nil
}

// HandleSyn commits the current EV_SYN frame into relative pointer deltas,
// two-finger natural scroll ticks, or tap-to-click button pairs.
func (t *touchpadState) HandleSyn(nowMs int64, remote bool, coordScale float64) touchpadResult {
	var res touchpadResult
	if coordScale <= 0 {
		coordScale = 1.0
	}
	active := t.collectActive()
	n := len(active)

	if n == 0 {
		if t.prevActiveCount > 0 {
			if remote && !t.suppressTap && !t.touchHadClick && !t.touchHadScroll &&
				t.pressedClickBtn == 0 &&
				(nowMs-t.touchStartMs) <= tpTapMaxDurationMs &&
				t.touchMoveMM <= tpTapMaxMoveMM {
				btn := ButtonLeft
				if t.peakFingers >= 3 {
					btn = ButtonMiddle
				} else if t.peakFingers == 2 {
					btn = ButtonRight
				}
				res.Buttons = []touchpadButtonEvent{
					{Button: btn, Down: true},
					{Button: btn, Down: false},
				}
			}
			t.suppressTap = false
			t.touchHadClick = false
			t.touchHadScroll = false
			t.touchMoveMM = 0
			t.peakFingers = 0
			t.lastMoveMs = 0
			t.remX = 0
			t.remY = 0
			t.wheelAccumX = 0
			t.wheelAccumY = 0
		}
		t.prevActiveCount = 0
		return res
	}

	if t.prevActiveCount == 0 {
		t.touchStartMs = nowMs
		t.touchMoveMM = 0
		t.touchHadClick = false
		t.touchHadScroll = false
		t.peakFingers = n
	} else if n > t.peakFingers {
		t.peakFingers = n
	}

	if n == 1 || (n >= 2 && t.pressedClickBtn != 0) {
		if t.prevActiveCount == n {
			var bestDX, bestDY, bestDist float64
			for _, s := range active {
				if !s.hasPrev {
					continue
				}
				dxMM := t.unitsToMMX(s.x - s.prevX)
				dyMM := t.unitsToMMY(s.y - s.prevY)
				dist := math.Hypot(dxMM, dyMM)
				if dist > tpMaxJumpMM {
					continue
				}
				if dist > bestDist {
					bestDist = dist
					bestDX = dxMM
					bestDY = dyMM
				}
			}
			if bestDist > 0 {
				t.touchMoveMM += bestDist
				dtSec := 0.012
				if t.lastMoveMs > 0 && nowMs > t.lastMoveMs && nowMs-t.lastMoveMs <= 100 {
					dtSec = float64(nowMs-t.lastMoveMs) / 1000.0
				}
				speed := bestDist / dtSec
				gain := ClampFloat(0.75+speed*0.0075, 0.75, 2.0)
				pxPerMM := tpBasePxPerMM * coordScale * gain
				t.remX += bestDX * pxPerMM
				t.remY += bestDY * pxPerMM
				ex := int(math.Trunc(t.remX))
				ey := int(math.Trunc(t.remY))
				t.remX -= float64(ex)
				t.remY -= float64(ey)
				res.DX = ex
				res.DY = ey
			}
			t.lastMoveMs = nowMs
		}
	} else if n == 2 && t.pressedClickBtn == 0 {
		if t.prevActiveCount == 2 && active[0].hasPrev && active[1].hasPrev {
			d0x := t.unitsToMMX(active[0].x - active[0].prevX)
			d0y := t.unitsToMMY(active[0].y - active[0].prevY)
			d1x := t.unitsToMMX(active[1].x - active[1].prevX)
			d1y := t.unitsToMMY(active[1].y - active[1].prevY)
			if math.Hypot(d0x, d0y) <= tpMaxJumpMM && math.Hypot(d1x, d1y) <= tpMaxJumpMM {
				dxMM := (d0x + d1x) * 0.5
				dyMM := (d0y + d1y) * 0.5
				dist := math.Hypot(dxMM, dyMM)
				if dist > 0 {
					t.touchMoveMM += dist
					if remote {
						t.touchHadScroll = true
						t.wheelAccumY += (dyMM / tpScrollMMPerNotch) * 120.0
						t.wheelAccumX += (-dxMM / tpScrollMMPerNotch) * 120.0
						for t.wheelAccumY >= 120.0 {
							res.WheelDY += 120
							t.wheelAccumY -= 120.0
						}
						for t.wheelAccumY <= -120.0 {
							res.WheelDY -= 120
							t.wheelAccumY += 120.0
						}
						for t.wheelAccumX >= 120.0 {
							res.WheelDX += 120
							t.wheelAccumX -= 120.0
						}
						for t.wheelAccumX <= -120.0 {
							res.WheelDX -= 120
							t.wheelAccumX += 120.0
						}
					}
				}
			}
		}
	}

	if t.seenMT {
		for _, s := range active {
			s.prevX = s.x
			s.prevY = s.y
			s.hasPrev = true
		}
	} else if t.stActive {
		t.stPrevX = t.stX
		t.stPrevY = t.stY
		t.stHasPrev = true
	}
	t.prevActiveCount = n
	return res
}

// ResetTransition clears accumulated deltas and suppresses a stray tap across
// local <-> remote focus transitions.
func (t *touchpadState) ResetTransition(toRemote bool) {
	t.suppressTap = true
	t.remX = 0
	t.remY = 0
	t.wheelAccumX = 0
	t.wheelAccumY = 0
	t.lastMoveMs = 0
	for i := range t.slots {
		t.slots[i].hasPrev = false
	}
	t.stHasPrev = false
	if !toRemote {
		t.pressedClickBtn = 0
	}
}
