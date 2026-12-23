//go:build darwin && cgo

package kvm

import (
	"context"
	"errors"
	"math"
	"sync"
	"time"
)

const macDoubleClickMaxDist = 5.0

type macInjector struct {
	mu              sync.Mutex
	cfgW            int
	cfgH            int
	onLeave         func(edge Edge, normPos float64)
	bounds          Rect
	boundsUpdatedMs int64
	lastInjectMs    int64
	vx              float64
	vy              float64
	lastCX          float64
	lastCY          float64
	lastCursorValid bool
	stuckEdge       Edge
	stuckPush       float64
	stuckStartMs    int64
	leaveMask       uint8
	swapCmdCtrl     bool
	keyMap          map[uint16]uint16
	mouseScale      float64
	scrollScale     float64
	invertScroll    bool
	wheelXRem       float64
	wheelYRem       float64
	cooldownEndMs   int64
	pressedKeys     map[uint16]struct{}
	pressedButtons  map[uint8]struct{}
	capsLockOn      bool
	modFlags        uint64
	lastClickTime   time.Time
	lastClickBtn    uint8
	lastClickX      float64
	lastClickY      float64
	clickCount      int
	lastInputErr    string
}

func NewInjector(cfgW, cfgH int) Injector {
	in := &macInjector{
		cfgW:           cfgW,
		cfgH:           cfgH,
		mouseScale:     1.0,
		scrollScale:    1.0,
		pressedKeys:    make(map[uint16]struct{}),
		pressedButtons: make(map[uint8]struct{}),
	}
	in.bounds = in.effectiveBounds()
	cx, cy := in.bounds.Center()
	in.vx, in.vy = float64(cx), float64(cy)
	return in
}

func (m *macInjector) effectiveBounds() Rect {
	b := macUnionRect()
	if m.cfgW > 0 && m.cfgH > 0 {
		b.W, b.H = m.cfgW, m.cfgH
	}
	return b
}

func (m *macInjector) LastInputError() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastInputErr
}

func (m *macInjector) Start(_ context.Context, onLeave func(edge Edge, normPos float64)) error {
	m.mu.Lock()
	m.onLeave = onLeave
	m.bounds = m.effectiveBounds()
	m.boundsUpdatedMs = time.Now().UnixMilli()
	trusted := macAccessibilityTrusted()
	if !trusted {
		m.lastInputErr = "macOS Accessibility permission not granted for dflink (System Settings -> Privacy & Security -> Accessibility)"
	} else {
		m.lastInputErr = ""
	}
	errMsg := m.lastInputErr
	m.mu.Unlock()
	if !trusted {
		return errors.New(errMsg)
	}
	return nil
}

func (m *macInjector) ScreenBounds() Rect {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bounds
}

// CoordScale returns 1.0 because CoreGraphics coordinates are already logical points.
func (m *macInjector) CoordScale() float64 {
	return 1.0
}

func (m *macInjector) Enter(p EnterParams) error {
	b := m.effectiveBounds()
	x, y := b.EdgeEntryPoint(p.EntryEdge, p.NormPos, macEdgeWarpInset)
	now := time.Now().UnixMilli()
	m.mu.Lock()
	m.bounds = b
	m.boundsUpdatedMs = now
	m.lastInjectMs = now
	m.vx, m.vy = float64(x), float64(y)
	m.lastCursorValid = false
	m.stuckEdge = EdgeNone
	m.stuckPush = 0
	m.stuckStartMs = 0
	m.leaveMask = EdgesToMask(p.LeaveEdges)
	m.swapCmdCtrl = p.SwapCmdCtrl
	m.keyMap = cloneKeyMapCodes(p.KeyMap)
	m.mouseScale = NormalizeScale(p.MouseScale)
	m.scrollScale = NormalizeScale(p.ScrollScale)
	m.invertScroll = p.InvertScroll
	m.wheelXRem = 0
	m.wheelYRem = 0
	m.cooldownEndMs = now + macReturnCooldownMs
	m.mu.Unlock()
	macWarpAndShowCursor(float64(x), float64(y))
	return nil
}

func (m *macInjector) UpdateConfig(cfg InjectorConfig) error {
	m.mu.Lock()
	m.leaveMask = EdgesToMask(cfg.LeaveEdges)
	m.swapCmdCtrl = cfg.SwapCmdCtrl
	m.keyMap = cloneKeyMapCodes(cfg.KeyMap)
	m.mouseScale = NormalizeScale(cfg.MouseScale)
	m.scrollScale = NormalizeScale(cfg.ScrollScale)
	m.invertScroll = cfg.InvertScroll
	m.mu.Unlock()
	return nil
}

func (m *macInjector) Inject(ev InputEvent) error {
	switch ev.Type {
	case InputMouseMoveRel:
		now := time.Now().UnixMilli()
		gx, gy, hasPos := macCursorPos()
		m.mu.Lock()
		if now-m.boundsUpdatedMs >= 2000 {
			m.bounds = m.effectiveBounds()
			m.boundsUpdatedMs = now
		}
		b := m.bounds
		if hasPos && now-m.lastInjectMs >= macIdleResyncMs {
			m.vx = ClampFloat(gx, float64(b.X), float64(b.X+maxInt(b.W-1, 0)))
			m.vy = ClampFloat(gy, float64(b.Y), float64(b.Y+maxInt(b.H-1, 0)))
		}
		m.lastInjectMs = now
		scale := m.mouseScale
		if scale <= 0 {
			scale = 1.0
		}
		sdx := float64(ev.DX) * scale
		sdy := float64(ev.DY) * scale
		nx := m.vx + sdx
		ny := m.vy + sdy
		outEdge, outMag := BestOutwardEdge(m.leaveMask, sdx, sdy)
		if m.leaveMask != 0 && now >= m.cooldownEndMs {
			hit := CheckLeaveEdge(m.leaveMask, b, nx, ny)
			if hit != EdgeNone && m.onLeave != nil {
				pos := b.EdgeNormPos(hit, int(math.Round(m.vx)), int(math.Round(m.vy)))
				cb := m.onLeave
				m.stuckEdge = EdgeNone
				m.stuckPush = 0
				m.stuckStartMs = 0
				m.cooldownEndMs = now + macLeaveRetryCooldownMs
				m.mu.Unlock()
				cb(hit, pos)
				return nil
			}
			// Stuck-wall escape for asymmetric multi-monitor layouts or tight cursor clamps.
			if hasPos {
				if outEdge == EdgeNone || outMag <= 0 {
					m.stuckEdge = EdgeNone
					m.stuckPush = 0
					m.stuckStartMs = 0
				} else if m.lastCursorValid && (math.Abs(gx-m.lastCX) >= 1 || math.Abs(gy-m.lastCY) >= 1) {
					m.stuckEdge = EdgeNone
					m.stuckPush = 0
					m.stuckStartMs = 0
				} else if m.lastCursorValid && len(m.pressedButtons) == 0 {
					if m.stuckEdge != outEdge {
						m.stuckEdge = outEdge
						m.stuckPush = 0
						m.stuckStartMs = now
					} else if m.stuckStartMs == 0 {
						m.stuckStartMs = now
					}
					m.stuckPush += outMag
					if m.stuckPush >= macStuckWallMinPush && now-m.stuckStartMs >= macStuckWallMinMs && m.onLeave != nil {
						pos := b.EdgeNormPos(outEdge, int(math.Round(gx)), int(math.Round(gy)))
						cb := m.onLeave
						m.stuckEdge = EdgeNone
						m.stuckPush = 0
						m.stuckStartMs = 0
						m.cooldownEndMs = now + macLeaveRetryCooldownMs
						m.mu.Unlock()
						cb(outEdge, pos)
						return nil
					}
				}
			}
		}
		if hasPos {
			m.lastCX, m.lastCY, m.lastCursorValid = gx, gy, true
		}
		m.vx = ClampFloat(nx, float64(b.X), float64(b.X+maxInt(b.W-1, 0)))
		m.vy = ClampFloat(ny, float64(b.Y), float64(b.Y+maxInt(b.H-1, 0)))
		px, py := math.Round(m.vx), math.Round(m.vy)
		heldBtn := m.anyHeldButtonLocked()
		flags := m.modFlags
		m.mu.Unlock()
		macPostMouseMove(px, py, sdx, sdy, heldBtn, flags)

	case InputMouseMoveAbs:
		m.mu.Lock()
		b := m.bounds
		x := b.X + int(float64(ev.NX)/65535.0*float64(maxInt(b.W-1, 0)))
		y := b.Y + int(float64(ev.NY)/65535.0*float64(maxInt(b.H-1, 0)))
		m.vx, m.vy = float64(x), float64(y)
		m.lastInjectMs = time.Now().UnixMilli()
		flags := m.modFlags
		m.mu.Unlock()
		macPostMouseMove(float64(x), float64(y), 0, 0, 0, flags)

	case InputMouseButton:
		m.mu.Lock()
		x, y := m.vx, m.vy
		if ev.Down {
			m.pressedButtons[ev.Button] = struct{}{}
			dist := math.Hypot(x-m.lastClickX, y-m.lastClickY)
			if m.lastClickBtn == ev.Button && time.Since(m.lastClickTime) < 500*time.Millisecond && dist <= macDoubleClickMaxDist {
				m.clickCount++
				if m.clickCount > 3 {
					m.clickCount = 1
				}
			} else {
				m.clickCount = 1
				m.lastClickBtn = ev.Button
			}
			m.lastClickX, m.lastClickY = x, y
			m.lastClickTime = time.Now()
		} else {
			delete(m.pressedButtons, ev.Button)
		}
		clicks := m.clickCount
		flags := m.modFlags
		m.mu.Unlock()
		down := 0
		if ev.Down {
			down = 1
		}
		macPostMouseButton(x, y, int(ev.Button), down, clicks, flags)

	case InputMouseWheel:
		m.mu.Lock()
		scale := m.scrollScale
		if scale <= 0 {
			scale = 1.0
		}
		dir := 1.0
		if m.invertScroll {
			dir = -1.0
		}
		m.wheelXRem += float64(-int(ev.DX)) * scale * dir / 10.0
		m.wheelYRem += float64(int(ev.DY)) * scale * dir / 10.0
		ex := int(math.Trunc(m.wheelXRem))
		ey := int(math.Trunc(m.wheelYRem))
		m.wheelXRem -= float64(ex)
		m.wheelYRem -= float64(ey)
		flags := m.modFlags
		m.mu.Unlock()
		if ex != 0 || ey != 0 {
			macPostScroll(ex, ey, flags)
		}

	case InputKey:
		m.mu.Lock()
		code := ApplyKeyMap(ev.Code, m.swapCmdCtrl, m.keyMap)
		if code == KeyCapsLock && ev.Down {
			m.capsLockOn = !m.capsLockOn
		}
		if ev.Down {
			m.pressedKeys[code] = struct{}{}
		} else {
			delete(m.pressedKeys, code)
		}
		isMod := isModifierKey(code)
		m.recomputeModFlagsLocked()
		flags := m.modFlags
		m.mu.Unlock()
		if mc, ok := CanonicalToMacKey(code); ok {
			if isMod {
				macPostFlagsChanged(int(mc), flags)
			} else {
				down := 0
				if ev.Down {
					down = 1
				}
				macPostKey(int(mc), down, flags)
			}
		}
	}
	return nil
}

func isModifierKey(code uint16) bool {
	switch code {
	case KeyLeftShift, KeyRightShift, KeyLeftCtrl, KeyRightCtrl, KeyLeftAlt, KeyRightAlt, KeyLeftMeta, KeyRightMeta, KeyCapsLock:
		return true
	default:
		return false
	}
}

func (m *macInjector) anyHeldButtonLocked() int {
	for _, b := range []uint8{ButtonLeft, ButtonRight, ButtonMiddle, ButtonX1, ButtonX2} {
		if _, ok := m.pressedButtons[b]; ok {
			return int(b)
		}
	}
	return 0
}

func (m *macInjector) recomputeModFlagsLocked() {
	var flags uint64
	if m.capsLockOn {
		flags |= macFlagAlphaShift
	}
	if _, ok := m.pressedKeys[KeyLeftShift]; ok {
		flags |= macFlagShift
	}
	if _, ok := m.pressedKeys[KeyRightShift]; ok {
		flags |= macFlagShift
	}
	if _, ok := m.pressedKeys[KeyLeftCtrl]; ok {
		flags |= macFlagControl
	}
	if _, ok := m.pressedKeys[KeyRightCtrl]; ok {
		flags |= macFlagControl
	}
	if _, ok := m.pressedKeys[KeyLeftAlt]; ok {
		flags |= macFlagAlternate
	}
	if _, ok := m.pressedKeys[KeyRightAlt]; ok {
		flags |= macFlagAlternate
	}
	if _, ok := m.pressedKeys[KeyLeftMeta]; ok {
		flags |= macFlagCommand
	}
	if _, ok := m.pressedKeys[KeyRightMeta]; ok {
		flags |= macFlagCommand
	}
	m.modFlags = flags
}

func (m *macInjector) ReleaseAll() error {
	m.mu.Lock()
	x, y := m.vx, m.vy
	keys := make([]uint16, 0, len(m.pressedKeys))
	for k := range m.pressedKeys {
		keys = append(keys, k)
		delete(m.pressedKeys, k)
	}
	btns := make([]uint8, 0, len(m.pressedButtons))
	for b := range m.pressedButtons {
		btns = append(btns, b)
		delete(m.pressedButtons, b)
	}
	m.stuckEdge = EdgeNone
	m.stuckPush = 0
	m.stuckStartMs = 0
	m.lastCursorValid = false
	m.modFlags = 0
	if m.capsLockOn {
		m.modFlags = macFlagAlphaShift
	}
	flags := m.modFlags
	// Preserve leaveMask across ReleaseAll so async leave/release races can never trap focus.
	m.mu.Unlock()
	for _, b := range btns {
		macPostMouseButton(x, y, int(b), 0, 1, flags)
	}
	for _, k := range keys {
		if mc, ok := CanonicalToMacKey(k); ok {
			if isModifierKey(k) {
				macPostFlagsChanged(int(mc), flags)
			} else {
				macPostKey(int(mc), 0, flags)
			}
		}
	}
	return nil
}

func (m *macInjector) Reset(context.Context) error {
	m.mu.Lock()
	m.leaveMask = 0
	m.mu.Unlock()
	_ = m.ReleaseAll()
	m.mu.Lock()
	m.bounds = m.effectiveBounds()
	m.boundsUpdatedMs = time.Now().UnixMilli()
	m.mu.Unlock()
	return nil
}

func (m *macInjector) Stop() error {
	m.mu.Lock()
	m.leaveMask = 0
	m.mu.Unlock()
	return m.ReleaseAll()
}
