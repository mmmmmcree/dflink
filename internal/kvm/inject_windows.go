//go:build windows

package kvm

import (
	"context"
	"sync"
	"time"
)

const winLeaveRetryCooldownMs = 250

type winInjector struct {
	mu              sync.Mutex
	cfgW            int
	cfgH            int
	onLeave         func(edge Edge, normPos float64)
	bounds          Rect
	boundsUpdatedMs int64
	returnEdge      Edge
	swapCmdCtrl     bool
	cooldownEndMs   int64
	lastCursorValid bool
	lastCX          int
	lastCY          int
	stuckPush       int
	stuckStartMs    int64
	pressedKeys     map[uint16]struct{}
	pressedButtons  map[uint8]struct{}

	getCursorPos func() (int, int, bool)
	setCursorPos func(x, y int)
	sendInputs   func(inputs []winInput) uint32
	getBounds    func() Rect
	nowMs        func() int64
}

// NewInjector returns the native Windows SendInput Injector (zero CGO).
func NewInjector(cfgW, cfgH int) Injector {
	in := &winInjector{
		cfgW:           cfgW,
		cfgH:           cfgH,
		pressedKeys:    make(map[uint16]struct{}),
		pressedButtons: make(map[uint8]struct{}),
		getCursorPos:   winGetCursorPos,
		setCursorPos:   winSetCursorPos,
		sendInputs:     winSendInputs,
		getBounds:      GetVirtualScreenRect,
		nowMs:          func() int64 { return time.Now().UnixMilli() },
	}
	in.bounds = in.effectiveBounds()
	in.boundsUpdatedMs = in.nowMs()
	return in
}

func (in *winInjector) effectiveBounds() Rect {
	b := in.getBounds()
	if in.cfgW > 0 && in.cfgH > 0 {
		b.W, b.H = in.cfgW, in.cfgH
	}
	return b
}

func outwardDelta(edge Edge, dx, dy int) int {
	switch edge {
	case EdgeLeft:
		return -dx
	case EdgeRight:
		return dx
	case EdgeUp:
		return -dy
	case EdgeDown:
		return dy
	default:
		return 0
	}
}

func movedOutward(edge Edge, prevX, prevY, curX, curY int) bool {
	switch edge {
	case EdgeLeft:
		return curX < prevX
	case EdgeRight:
		return curX > prevX
	case EdgeUp:
		return curY < prevY
	case EdgeDown:
		return curY > prevY
	default:
		return false
	}
}

func (in *winInjector) Start(_ context.Context, onLeave func(edge Edge, normPos float64)) error {
	initDPIAwareness()
	in.mu.Lock()
	in.onLeave = onLeave
	in.bounds = in.effectiveBounds()
	in.boundsUpdatedMs = in.nowMs()
	in.mu.Unlock()
	return nil
}

func (in *winInjector) ScreenBounds() Rect {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.bounds
}

func (in *winInjector) Enter(entryEdge Edge, normPos float64, returnEdge Edge, swapCmdCtrl bool) error {
	b := in.effectiveBounds()
	x, y := b.EdgeEntryPoint(entryEdge, normPos, winEdgeWarpInset)
	now := in.nowMs()
	in.mu.Lock()
	in.bounds = b
	in.boundsUpdatedMs = now
	in.returnEdge = returnEdge
	in.swapCmdCtrl = swapCmdCtrl
	in.cooldownEndMs = now + winReturnCooldownMs
	in.stuckPush = 0
	in.stuckStartMs = 0
	in.lastCursorValid = false
	setPos := in.setCursorPos
	in.mu.Unlock()
	setPos(x, y)
	return nil
}

func (in *winInjector) Inject(ev InputEvent) error {
	switch ev.Type {
	case InputMouseMoveRel:
		var fireLeave bool
		var retEdge Edge
		var leavePos float64
		var onLeave func(Edge, float64)

		now := in.nowMs()
		in.mu.Lock()
		if now-in.boundsUpdatedMs >= 2000 {
			in.bounds = in.effectiveBounds()
			in.boundsUpdatedMs = now
		}
		b := in.bounds
		getPos := in.getCursorPos
		sendFn := in.sendInputs
		if in.returnEdge != EdgeNone && now >= in.cooldownEndMs {
			cx, cy, ok := getPos()
			out := outwardDelta(in.returnEdge, int(ev.DX), int(ev.DY))
			if !ok {
				// Lock screen / UAC / Secure Desktop: GetCursorPos fails, so escape on sustained outward push.
				if out < 0 {
					in.stuckPush = 0
					in.stuckStartMs = 0
				} else if out > 0 {
					in.stuckPush += out
					if in.stuckPush >= 40 && in.onLeave != nil {
						fireLeave = true
						retEdge = in.returnEdge
						leavePos = 0.5
						onLeave = in.onLeave
						in.stuckPush = 0
						in.stuckStartMs = 0
						in.cooldownEndMs = now + winLeaveRetryCooldownMs
					}
				}
			} else {
				nx := cx + int(ev.DX)
				ny := cy + int(ev.DY)
				leave := (in.returnEdge == EdgeLeft && nx < b.X) ||
					(in.returnEdge == EdgeRight && nx >= b.X+b.W) ||
					(in.returnEdge == EdgeUp && ny < b.Y) ||
					(in.returnEdge == EdgeDown && ny >= b.Y+b.H)
				if leave && in.onLeave != nil {
					fireLeave = true
					retEdge = in.returnEdge
					leavePos = b.EdgeNormPos(retEdge, cx, cy)
					onLeave = in.onLeave
					in.stuckPush = 0
					in.stuckStartMs = 0
					// Keep returnEdge and retry after cooldown so a missed leave can never trap focus.
					in.cooldownEndMs = now + winLeaveRetryCooldownMs
				} else {
					// Detect cursor clamped on asymmetric multi-monitor wall, ClipCursor, or UIPI drop.
					if out < 0 {
						in.stuckPush = 0
						in.stuckStartMs = 0
					} else if out > 0 {
						if in.lastCursorValid && movedOutward(in.returnEdge, in.lastCX, in.lastCY, cx, cy) {
							in.stuckPush = 0
							in.stuckStartMs = 0
						} else if in.lastCursorValid && len(in.pressedButtons) == 0 {
							if in.stuckStartMs == 0 {
								in.stuckStartMs = now
							}
							in.stuckPush += out
							if in.stuckPush >= 80 && now-in.stuckStartMs >= 150 && in.onLeave != nil {
								fireLeave = true
								retEdge = in.returnEdge
								leavePos = b.EdgeNormPos(retEdge, cx, cy)
								onLeave = in.onLeave
								in.stuckPush = 0
								in.stuckStartMs = 0
								in.cooldownEndMs = now + winLeaveRetryCooldownMs
							}
						}
					}
					in.lastCX, in.lastCY, in.lastCursorValid = cx, cy, true
				}
			}
		}
		in.mu.Unlock()

		if fireLeave {
			onLeave(retEdge, leavePos)
			return nil
		}
		sent := sendFn([]winInput{makeMouseInput(winMouseInput{
			DX:      int32(ev.DX),
			DY:      int32(ev.DY),
			DwFlags: mouseEventFMove,
		})})
		if sent == 0 {
			// SendInput blocked (UIPI / Secure Desktop): accumulate outward push to allow escape.
			in.mu.Lock()
			if in.returnEdge != EdgeNone && now >= in.cooldownEndMs {
				out := outwardDelta(in.returnEdge, int(ev.DX), int(ev.DY))
				if out > 0 {
					in.stuckPush += out
					if in.stuckPush >= 40 && in.onLeave != nil {
						fireLeave = true
						retEdge = in.returnEdge
						if in.lastCursorValid {
							leavePos = in.bounds.EdgeNormPos(retEdge, in.lastCX, in.lastCY)
						} else {
							leavePos = 0.5
						}
						onLeave = in.onLeave
						in.stuckPush = 0
						in.stuckStartMs = 0
						in.cooldownEndMs = now + winLeaveRetryCooldownMs
					}
				}
			}
			in.mu.Unlock()
			if fireLeave {
				onLeave(retEdge, leavePos)
			}
		}

	case InputMouseMoveAbs:
		in.mu.Lock()
		b := in.bounds
		in.mu.Unlock()
		x := b.X + int(float64(ev.NX)/65535.0*float64(maxInt(b.W-1, 0)))
		y := b.Y + int(float64(ev.NY)/65535.0*float64(maxInt(b.H-1, 0)))
		winSetCursorPos(x, y)

	case InputMouseButton:
		in.mu.Lock()
		if ev.Down {
			in.pressedButtons[ev.Button] = struct{}{}
		} else {
			delete(in.pressedButtons, ev.Button)
		}
		in.mu.Unlock()
		mi := buttonToWinMouseInput(ev.Button, ev.Down)
		if mi.DwFlags != 0 {
			winSendInputs([]winInput{makeMouseInput(mi)})
		}

	case InputMouseWheel:
		var inputs []winInput
		if ev.DY != 0 {
			inputs = append(inputs, makeMouseInput(winMouseInput{
				MouseData: uint32(int32(ev.DY)),
				DwFlags:   mouseEventFWheel,
			}))
		}
		if ev.DX != 0 {
			inputs = append(inputs, makeMouseInput(winMouseInput{
				MouseData: uint32(int32(ev.DX)),
				DwFlags:   mouseEventFHWheel,
			}))
		}
		winSendInputs(inputs)

	case InputKey:
		in.mu.Lock()
		code := ApplySwapCmdCtrl(ev.Code, in.swapCmdCtrl)
		if ev.Down {
			in.pressedKeys[code] = struct{}{}
		} else {
			delete(in.pressedKeys, code)
		}
		in.mu.Unlock()
		sendWinKey(code, ev.Down)
	}
	return nil
}

func buttonToWinMouseInput(btn uint8, down bool) winMouseInput {
	switch btn {
	case ButtonLeft:
		if down {
			return winMouseInput{DwFlags: mouseEventFLeftDown}
		}
		return winMouseInput{DwFlags: mouseEventFLeftUp}
	case ButtonRight:
		if down {
			return winMouseInput{DwFlags: mouseEventFRightDown}
		}
		return winMouseInput{DwFlags: mouseEventFRightUp}
	case ButtonMiddle:
		if down {
			return winMouseInput{DwFlags: mouseEventFMiddleDown}
		}
		return winMouseInput{DwFlags: mouseEventFMiddleUp}
	case ButtonX1:
		if down {
			return winMouseInput{DwFlags: mouseEventFXDown, MouseData: xbutton1}
		}
		return winMouseInput{DwFlags: mouseEventFXUp, MouseData: xbutton1}
	case ButtonX2:
		if down {
			return winMouseInput{DwFlags: mouseEventFXDown, MouseData: xbutton2}
		}
		return winMouseInput{DwFlags: mouseEventFXUp, MouseData: xbutton2}
	default:
		return winMouseInput{}
	}
}

func sendWinKey(canon uint16, down bool) {
	scan, ext, ok := CanonicalToWinScan(canon)
	if !ok {
		return
	}
	flags := uint32(keyEventFScanCode)
	if ext {
		flags |= keyEventFExtendedKey
	}
	if !down {
		flags |= keyEventFKeyUp
	}
	winSendInputs([]winInput{makeKeybdInput(winKeybdInput{
		WScan:   scan,
		DwFlags: flags,
	})})
}

func (in *winInjector) ReleaseAll() error {
	in.mu.Lock()
	keys := make([]uint16, 0, len(in.pressedKeys))
	for k := range in.pressedKeys {
		keys = append(keys, k)
		delete(in.pressedKeys, k)
	}
	btns := make([]uint8, 0, len(in.pressedButtons))
	for b := range in.pressedButtons {
		btns = append(btns, b)
		delete(in.pressedButtons, b)
	}
	// Preserve returnEdge across ReleaseAll so async leave/release races can never trap focus.
	in.stuckPush = 0
	in.stuckStartMs = 0
	in.lastCursorValid = false
	sendFn := in.sendInputs
	in.mu.Unlock()

	for _, b := range btns {
		mi := buttonToWinMouseInput(b, false)
		if mi.DwFlags != 0 {
			sendFn([]winInput{makeMouseInput(mi)})
		}
	}
	for _, k := range keys {
		sendWinKey(k, false)
	}
	return nil
}

func (in *winInjector) Reset(_ context.Context) error {
	in.mu.Lock()
	in.returnEdge = EdgeNone
	in.mu.Unlock()
	_ = in.ReleaseAll()
	in.mu.Lock()
	in.bounds = in.effectiveBounds()
	in.boundsUpdatedMs = in.nowMs()
	in.mu.Unlock()
	return nil
}

func (in *winInjector) Stop() error {
	in.mu.Lock()
	in.returnEdge = EdgeNone
	in.mu.Unlock()
	return in.ReleaseAll()
}
