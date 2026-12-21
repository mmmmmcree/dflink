//go:build linux

package kvm

import (
	"context"
	"math"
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
	vx             float64
	vy             float64
	remX           float64
	remY           float64
	leaveMask      uint8
	swapCmdCtrl    bool
	mouseScale     float64
	scrollScale    float64
	invertScroll   bool
	cooldownEndMs  int64
	wheelYAccum    float64
	wheelXAccum    float64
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
		vx:             float64(cx),
		vy:             float64(cy),
		mouseScale:     1.0,
		scrollScale:    1.0,
		pressedKeys:    make(map[uint16]struct{}),
		pressedButtons: make(map[uint8]struct{}),
	}
}

func (in *linuxInjector) CoordScale() float64 {
	return detectLinuxCoordScale()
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

func (in *linuxInjector) Enter(p EnterParams) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.absDev == nil {
		return nil
	}
	in.bounds = detectLinuxScreenRect(in.cfgW, in.cfgH)
	x, y := in.bounds.EdgeEntryPoint(p.EntryEdge, p.NormPos, 16)
	in.vx, in.vy = float64(x), float64(y)
	in.remX, in.remY = 0, 0
	in.leaveMask = EdgesToMask(p.LeaveEdges)
	in.swapCmdCtrl = p.SwapCmdCtrl
	in.mouseScale = NormalizeScale(p.MouseScale)
	in.scrollScale = NormalizeScale(p.ScrollScale)
	in.invertScroll = p.InvertScroll
	in.cooldownEndMs = time.Now().UnixMilli() + 300
	in.wheelXAccum = 0
	in.wheelYAccum = 0

	ax := int32(float64(x-in.bounds.X) / float64(maxInt(in.bounds.W-1, 1)) * 65535.0)
	ay := int32(float64(y-in.bounds.Y) / float64(maxInt(in.bounds.H-1, 1)) * 65535.0)
	_ = emitLinuxEvent(in.absDev, evAbs, absX, ax)
	_ = emitLinuxEvent(in.absDev, evAbs, absY, ay)
	return emitLinuxSyn(in.absDev)
}

func (in *linuxInjector) UpdateConfig(cfg InjectorConfig) error {
	in.mu.Lock()
	in.leaveMask = EdgesToMask(cfg.LeaveEdges)
	in.swapCmdCtrl = cfg.SwapCmdCtrl
	in.mouseScale = NormalizeScale(cfg.MouseScale)
	in.scrollScale = NormalizeScale(cfg.ScrollScale)
	in.invertScroll = cfg.InvertScroll
	in.mu.Unlock()
	return nil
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
		scale := in.mouseScale
		if scale <= 0 {
			scale = 1.0
		}
		sdx := float64(ev.DX) * scale
		sdy := float64(ev.DY) * scale
		nx := in.vx + sdx
		ny := in.vy + sdy
		b := in.bounds
		if in.leaveMask != 0 && time.Now().UnixMilli() >= in.cooldownEndMs {
			hit := CheckLeaveEdge(in.leaveMask, b, nx, ny)
			if hit != EdgeNone && in.onLeave != nil {
				pos := b.EdgeNormPos(hit, int(math.Round(in.vx)), int(math.Round(in.vy)))
				cb := in.onLeave
				// Keep leaveMask and retry after cooldown so a missed leave can never trap focus.
				in.cooldownEndMs = time.Now().UnixMilli() + 250
				in.mu.Unlock()
				cb(hit, pos)
				return nil
			}
		}
		in.vx = ClampFloat(nx, float64(b.X), float64(b.X+maxInt(b.W-1, 0)))
		in.vy = ClampFloat(ny, float64(b.Y), float64(b.Y+maxInt(b.H-1, 0)))
		in.remX += sdx
		in.remY += sdy
		ex := int32(math.Trunc(in.remX))
		ey := int32(math.Trunc(in.remY))
		in.remX -= float64(ex)
		in.remY -= float64(ey)
		if ex == 0 && ey == 0 {
			in.mu.Unlock()
			return nil
		}
		_ = emitLinuxEvent(km, evRel, relX, ex)
		_ = emitLinuxEvent(km, evRel, relY, ey)
		err := emitLinuxSyn(km)
		in.mu.Unlock()
		return err

	case InputMouseMoveAbs:
		if ad == nil {
			in.mu.Unlock()
			return nil
		}
		in.vx = float64(in.bounds.X) + float64(ev.NX)/65535.0*float64(maxInt(in.bounds.W-1, 0))
		in.vy = float64(in.bounds.Y) + float64(ev.NY)/65535.0*float64(maxInt(in.bounds.H-1, 0))
		in.remX, in.remY = 0, 0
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
		scale := in.scrollScale
		if scale <= 0 {
			scale = 1.0
		}
		dir := 1.0
		if in.invertScroll {
			dir = -1.0
		}
		in.wheelYAccum += float64(ev.DY) * scale * dir
		in.wheelXAccum += float64(ev.DX) * scale * dir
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
	// Preserve leaveMask across ReleaseAll so async leave/release races can never trap focus.
	in.wheelXAccum = 0
	in.wheelYAccum = 0
	in.remX = 0
	in.remY = 0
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
	in.leaveMask = 0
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
