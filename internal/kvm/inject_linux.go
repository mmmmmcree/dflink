//go:build linux

package kvm

import (
	"context"
	"os"
	"sync"
	"time"
)

type linuxInjector struct {
	mu             sync.Mutex
	cfgW           int
	cfgH           int
	bounds         Rect
	kmDev          *os.File // keyboard + relative mouse
	absDev         *os.File // absolute pointer warping
	onLeave        func(edge Edge, normPos float64)
	vx             int
	vy             int
	returnEdge     Edge
	swapCmdCtrl    bool
	cooldownEndMs  int64
	wheelYAccum    int32
	wheelXAccum    int32
	pressedKeys    map[uint16]struct{}
	pressedButtons map[uint8]struct{}
}

// NewInjector returns the pure-Go Linux /dev/uinput Injector (works on X11 & Wayland).
func NewInjector(cfgW, cfgH int) Injector {
	b := detectLinuxScreenRect(cfgW, cfgH)
	cx, cy := b.Center()
	return &linuxInjector{
		cfgW:           cfgW,
		cfgH:           cfgH,
		bounds:         b,
		vx:             cx,
		vy:             cy,
		pressedKeys:    make(map[uint16]struct{}),
		pressedButtons: make(map[uint8]struct{}),
	}
}

func (in *linuxInjector) Start(_ context.Context, onLeave func(edge Edge, normPos float64)) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.onLeave = onLeave
	if in.kmDev != nil {
		return nil
	}
	km, ad, err := openUInputDevices()
	if err != nil {
		return err
	}
	in.kmDev = km
	in.absDev = ad
	in.bounds = detectLinuxScreenRect(in.cfgW, in.cfgH)
	return nil
}

func (in *linuxInjector) ScreenBounds() Rect {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.bounds
}

func (in *linuxInjector) Enter(entryEdge Edge, normPos float64, returnEdge Edge, swapCmdCtrl bool) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.absDev == nil {
		return nil
	}
	in.bounds = detectLinuxScreenRect(in.cfgW, in.cfgH)
	x, y := in.bounds.EdgeEntryPoint(entryEdge, normPos, 16)
	in.vx, in.vy = x, y
	in.returnEdge = returnEdge
	in.swapCmdCtrl = swapCmdCtrl
	in.cooldownEndMs = time.Now().UnixMilli() + 300
	in.wheelXAccum = 0
	in.wheelYAccum = 0

	ax := int32(float64(x-in.bounds.X) / float64(maxInt(in.bounds.W-1, 1)) * 65535.0)
	ay := int32(float64(y-in.bounds.Y) / float64(maxInt(in.bounds.H-1, 1)) * 65535.0)
	_ = emitLinuxEvent(in.absDev, evAbs, absX, ax)
	_ = emitLinuxEvent(in.absDev, evAbs, absY, ay)
	return emitLinuxSyn(in.absDev)
}

func (in *linuxInjector) Inject(ev InputEvent) error {
	in.mu.Lock()
	km := in.kmDev
	ad := in.absDev
	if km == nil {
		in.mu.Unlock()
		return nil
	}

	switch ev.Type {
	case InputMouseMoveRel:
		nx := in.vx + int(ev.DX)
		ny := in.vy + int(ev.DY)
		b := in.bounds
		if in.returnEdge != EdgeNone && time.Now().UnixMilli() >= in.cooldownEndMs {
			leave := (in.returnEdge == EdgeLeft && nx < b.X) ||
				(in.returnEdge == EdgeRight && nx >= b.X+b.W) ||
				(in.returnEdge == EdgeUp && ny < b.Y) ||
				(in.returnEdge == EdgeDown && ny >= b.Y+b.H)
			if leave && in.onLeave != nil {
				ret := in.returnEdge
				pos := b.EdgeNormPos(ret, in.vx, in.vy)
				cb := in.onLeave
				// Keep returnEdge and retry after cooldown so a missed leave can never trap focus.
				in.cooldownEndMs = time.Now().UnixMilli() + 250
				in.mu.Unlock()
				cb(ret, pos)
				return nil
			}
		}
		in.vx, in.vy = b.ClampPoint(nx, ny)
		_ = emitLinuxEvent(km, evRel, relX, int32(ev.DX))
		_ = emitLinuxEvent(km, evRel, relY, int32(ev.DY))
		err := emitLinuxSyn(km)
		in.mu.Unlock()
		return err

	case InputMouseMoveAbs:
		if ad == nil {
			in.mu.Unlock()
			return nil
		}
		in.vx = in.bounds.X + int(float64(ev.NX)/65535.0*float64(maxInt(in.bounds.W-1, 0)))
		in.vy = in.bounds.Y + int(float64(ev.NY)/65535.0*float64(maxInt(in.bounds.H-1, 0)))
		_ = emitLinuxEvent(ad, evAbs, absX, int32(ev.NX))
		_ = emitLinuxEvent(ad, evAbs, absY, int32(ev.NY))
		err := emitLinuxSyn(ad)
		in.mu.Unlock()
		return err

	case InputMouseButton:
		code := buttonToLinuxCode(ev.Button)
		if code == 0 {
			in.mu.Unlock()
			return nil
		}
		val := int32(0)
		if ev.Down {
			val = 1
			in.pressedButtons[ev.Button] = struct{}{}
		} else {
			delete(in.pressedButtons, ev.Button)
		}
		_ = emitLinuxEvent(km, evKey, code, val)
		err := emitLinuxSyn(km)
		in.mu.Unlock()
		return err

	case InputMouseWheel:
		in.wheelYAccum += int32(ev.DY)
		in.wheelXAccum += int32(ev.DX)
		emitted := false
		for in.wheelYAccum >= 120 {
			_ = emitLinuxEvent(km, evRel, relWheel, 1)
			in.wheelYAccum -= 120
			emitted = true
		}
		for in.wheelYAccum <= -120 {
			_ = emitLinuxEvent(km, evRel, relWheel, -1)
			in.wheelYAccum += 120
			emitted = true
		}
		for in.wheelXAccum >= 120 {
			_ = emitLinuxEvent(km, evRel, relHWheel, 1)
			in.wheelXAccum -= 120
			emitted = true
		}
		for in.wheelXAccum <= -120 {
			_ = emitLinuxEvent(km, evRel, relHWheel, -1)
			in.wheelXAccum += 120
			emitted = true
		}
		var err error
		if emitted {
			err = emitLinuxSyn(km)
		}
		in.mu.Unlock()
		return err

	case InputKey:
		code := ApplySwapCmdCtrl(ev.Code, in.swapCmdCtrl)
		val := int32(0)
		if ev.Down {
			val = 1
			in.pressedKeys[code] = struct{}{}
		} else {
			delete(in.pressedKeys, code)
		}
		_ = emitLinuxEvent(km, evKey, code, val)
		err := emitLinuxSyn(km)
		in.mu.Unlock()
		return err
	}
	in.mu.Unlock()
	return nil
}

func (in *linuxInjector) releaseAllLocked() error {
	dev := in.kmDev
	// Preserve returnEdge across ReleaseAll so async leave/release races can never trap focus.
	in.wheelXAccum = 0
	in.wheelYAccum = 0
	for b := range in.pressedButtons {
		if dev != nil {
			if code := buttonToLinuxCode(b); code != 0 {
				_ = emitLinuxEvent(dev, evKey, code, 0)
			}
		}
		delete(in.pressedButtons, b)
	}
	for k := range in.pressedKeys {
		if dev != nil {
			_ = emitLinuxEvent(dev, evKey, k, 0)
		}
		delete(in.pressedKeys, k)
	}
	if dev != nil {
		return emitLinuxSyn(dev)
	}
	return nil
}

func (in *linuxInjector) ReleaseAll() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.releaseAllLocked()
}

func (in *linuxInjector) Reset(ctx context.Context) error {
	_ = in.Stop()
	in.mu.Lock()
	cb := in.onLeave
	in.mu.Unlock()
	return in.Start(ctx, cb)
}

func (in *linuxInjector) Stop() error {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.returnEdge = EdgeNone
	_ = in.releaseAllLocked()
	if in.kmDev != nil {
		_ = ioctlVal(in.kmDev.Fd(), uiDevDestroy, 0)
		_ = in.kmDev.Close()
		in.kmDev = nil
	}
	if in.absDev != nil {
		_ = ioctlVal(in.absDev.Fd(), uiDevDestroy, 0)
		_ = in.absDev.Close()
		in.absDev = nil
	}
	return nil
}
