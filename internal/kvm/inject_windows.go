//go:build windows

package kvm

import (
	"context"
	"sync"
	"time"
)

type winInjector struct {
	mu             sync.Mutex
	cfgW           int
	cfgH           int
	onLeave        func(edge Edge, normPos float64)
	bounds         Rect
	returnEdge     Edge
	swapCmdCtrl    bool
	cooldownEndMs  int64
	pressedKeys    map[uint16]struct{}
	pressedButtons map[uint8]struct{}
}

// NewInjector returns the native Windows SendInput Injector (zero CGO).
func NewInjector(cfgW, cfgH int) Injector {
	in := &winInjector{
		cfgW:           cfgW,
		cfgH:           cfgH,
		pressedKeys:    make(map[uint16]struct{}),
		pressedButtons: make(map[uint8]struct{}),
	}
	in.bounds = in.effectiveBounds()
	return in
}

func (in *winInjector) effectiveBounds() Rect {
	b := GetVirtualScreenRect()
	if in.cfgW > 0 && in.cfgH > 0 {
		b.W, b.H = in.cfgW, in.cfgH
	}
	return b
}

func (in *winInjector) Start(_ context.Context, onLeave func(edge Edge, normPos float64)) error {
	initDPIAwareness()
	in.mu.Lock()
	in.onLeave = onLeave
	in.bounds = in.effectiveBounds()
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
	x, y := b.EdgeEntryPoint(entryEdge, normPos, 6)
	in.mu.Lock()
	in.bounds = b
	in.returnEdge = returnEdge
	in.swapCmdCtrl = swapCmdCtrl
	in.cooldownEndMs = time.Now().UnixMilli() + winReturnCooldownMs
	in.mu.Unlock()
	winSetCursorPos(x, y)
	return nil
}

func (in *winInjector) Inject(ev InputEvent) error {
	switch ev.Type {
	case InputMouseMoveRel:
		var fireLeave bool
		var retEdge Edge
		var leavePos float64
		var onLeave func(Edge, float64)

		in.mu.Lock()
		b := in.bounds
		if in.returnEdge != EdgeNone && time.Now().UnixMilli() >= in.cooldownEndMs {
			if cx, cy, ok := winGetCursorPos(); ok {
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
					// Clear returnEdge immediately so queued deltas never emit duplicate leaves.
					in.returnEdge = EdgeNone
					in.cooldownEndMs = time.Now().UnixMilli() + winReturnCooldownMs
				}
			}
		}
		in.mu.Unlock()

		if fireLeave {
			onLeave(retEdge, leavePos)
			return nil
		}
		winSendInputs([]winInput{makeMouseInput(winMouseInput{
			DX:      int32(ev.DX),
			DY:      int32(ev.DY),
			DwFlags: mouseEventFMove,
		})})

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
	in.returnEdge = EdgeNone
	in.mu.Unlock()

	for _, b := range btns {
		mi := buttonToWinMouseInput(b, false)
		if mi.DwFlags != 0 {
			winSendInputs([]winInput{makeMouseInput(mi)})
		}
	}
	for _, k := range keys {
		sendWinKey(k, false)
	}
	return nil
}

func (in *winInjector) Reset(_ context.Context) error {
	_ = in.ReleaseAll()
	in.mu.Lock()
	in.bounds = in.effectiveBounds()
	in.mu.Unlock()
	return nil
}

func (in *winInjector) Stop() error {
	return in.ReleaseAll()
}
