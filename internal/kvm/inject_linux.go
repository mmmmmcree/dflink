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
	kmDev          *os.File // keyboard + relative mouse fallback
	absDev         *os.File // absolute pointer (eliminates double acceleration)
	onLeave        func(edge Edge, normPos float64)
	vx             float64
	vy             float64
	lastAbsX       int32
	lastAbsY       int32
	hasLastAbs     bool
	remX           float64
	remY           float64
	leaveMask      uint8
	swapCmdCtrl    bool
	keyMap         map[uint16]uint16
	mouseScale     float64
	scrollScale    float64
	invertScroll   bool
	cooldownEndMs  int64
	wheelYAccum    float64
	wheelXAccum    float64
	lastInputErr   string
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

func (in *linuxInjector) IsSystem() bool {
	return os.Getenv("DFLINK_SYSTEM_SERVICE") == "1" || os.Geteuid() == 0
}

func (in *linuxInjector) LastInputError() string {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.lastInputErr
}

func (in *linuxInjector) recordWriteErrLocked(err error) {
	if err != nil {
		in.lastInputErr = err.Error()
	} else {
		in.lastInputErr = ""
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
		in.lastInputErr = err.Error()
		return err
	}
	in.kmDev = km
	in.absDev = ad
	in.lastInputErr = ""
	in.bounds = detectLinuxScreenRect(in.cfgW, in.cfgH)
	return nil
}

func (in *linuxInjector) ScreenBounds() Rect {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.bounds
}

func (in *linuxInjector) pixelToAbsLocked(x, y float64) (int32, int32) {
	b := in.bounds
	ax := int32(ClampFloat(math.Round((x-float64(b.X))/float64(maxInt(b.W-1, 1))*65535.0), 0, 65535))
	ay := int32(ClampFloat(math.Round((y-float64(b.Y))/float64(maxInt(b.H-1, 1))*65535.0), 0, 65535))
	return ax, ay
}

// emitAbsPointLocked sends ABS_X/ABS_Y. When forceNudge is true, it emits a 1-unit
// nudge first whenever an axis matches its previous value so Linux's input core
// never silently deduplicates repeated Enter() warps to the same edge/position.
func (in *linuxInjector) emitAbsPointLocked(ax, ay int32, forceNudge bool) error {
	if in.absDev == nil {
		return nil
	}
	if forceNudge && in.hasLastAbs && (ax == in.lastAbsX || ay == in.lastAbsY) {
		nx := ax ^ 1
		ny := ay ^ 1
		if nx > 65535 {
			nx = ax - 1
		}
		if ny > 65535 {
			ny = ay - 1
		}
		_ = emitLinuxEvent(in.absDev, evAbs, absX, nx)
		_ = emitLinuxEvent(in.absDev, evAbs, absY, ny)
		_ = emitLinuxSyn(in.absDev)
	}
	_ = emitLinuxEvent(in.absDev, evAbs, absX, ax)
	_ = emitLinuxEvent(in.absDev, evAbs, absY, ay)
	err := emitLinuxSyn(in.absDev)
	in.lastAbsX = ax
	in.lastAbsY = ay
	in.hasLastAbs = true
	in.recordWriteErrLocked(err)
	return err
}

func (in *linuxInjector) Enter(p EnterParams) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.bounds = detectLinuxScreenRect(in.cfgW, in.cfgH)
	x, y := in.bounds.EdgeEntryPoint(p.EntryEdge, p.NormPos, 6)
	in.vx, in.vy = float64(x), float64(y)
	in.remX, in.remY = 0, 0
	in.leaveMask = EdgesToMask(p.LeaveEdges)
	in.swapCmdCtrl = p.SwapCmdCtrl
	in.keyMap = cloneKeyMapCodes(p.KeyMap)
	in.mouseScale = NormalizeScale(p.MouseScale)
	in.scrollScale = NormalizeScale(p.ScrollScale)
	in.invertScroll = p.InvertScroll
	in.cooldownEndMs = time.Now().UnixMilli() + 60
	in.wheelXAccum = 0
	in.wheelYAccum = 0
	if in.absDev == nil {
		return nil
	}

	ax, ay := in.pixelToAbsLocked(in.vx, in.vy)
	return in.emitAbsPointLocked(ax, ay, true)
}

func (in *linuxInjector) UpdateConfig(cfg InjectorConfig) error {
	in.mu.Lock()
	in.leaveMask = EdgesToMask(cfg.LeaveEdges)
	in.swapCmdCtrl = cfg.SwapCmdCtrl
	in.keyMap = cloneKeyMapCodes(cfg.KeyMap)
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
				in.cooldownEndMs = time.Now().UnixMilli() + 120
				in.mu.Unlock()
				cb(hit, pos)
				return nil
			}
		}
		in.vx = ClampFloat(nx, float64(b.X), float64(b.X+maxInt(b.W-1, 0)))
		in.vy = ClampFloat(ny, float64(b.Y), float64(b.Y+maxInt(b.H-1, 0)))
		if ad != nil {
			// Absolute pointer injection avoids libinput double acceleration and vx/vy drift.
			ax, ay := in.pixelToAbsLocked(in.vx, in.vy)
			err := in.emitAbsPointLocked(ax, ay, false)
			in.mu.Unlock()
			return err
		}
		if km == nil {
			in.mu.Unlock()
			return nil
		}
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
		in.recordWriteErrLocked(err)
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
		err := in.emitAbsPointLocked(int32(ev.NX), int32(ev.NY), false)
		in.mu.Unlock()
		return err

	case InputMouseButton:
		if km == nil {
			in.mu.Unlock()
			return nil
		}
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
		in.recordWriteErrLocked(err)
		in.mu.Unlock()
		return err

	case InputMouseWheel:
		if km == nil {
			in.mu.Unlock()
			return nil
		}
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
			in.recordWriteErrLocked(err)
		}
		in.mu.Unlock()
		return err

	case InputKey:
		if km == nil {
			in.mu.Unlock()
			return nil
		}
		code := ApplyKeyMap(ev.Code, in.swapCmdCtrl, in.keyMap)
		val := int32(0)
		if ev.Down {
			val = 1
			in.pressedKeys[code] = struct{}{}
		} else {
			delete(in.pressedKeys, code)
		}
		_ = emitLinuxEvent(km, evKey, code, val)
		err := emitLinuxSyn(km)
		in.recordWriteErrLocked(err)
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
	in.hasLastAbs = false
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
