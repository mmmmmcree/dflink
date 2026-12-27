//go:build windows

package kvm

import (
	"context"
	"math"
	"sync"
	"time"
)

const (
	winLeaveRetryCooldownMs = 120
	winIdleResyncMs         = 1000
	winStuckWallMinPush     = 180.0
	winStuckWallMinMs       = 450
)

type winInjector struct {
	mu                sync.Mutex
	cfgW              int
	cfgH              int
	onLeave           func(edge Edge, normPos float64)
	bounds            Rect
	monitors          []Rect
	boundsUpdatedMs   int64
	leaveMask         uint8
	swapCmdCtrl       bool
	keyMap            map[uint16]uint16
	mouseScale        float64
	scrollScale       float64
	invertScroll      bool
	wheelXRem         float64
	wheelYRem         float64
	vx                float64
	vy                float64
	posInitialized    bool
	lastInjectMs      int64
	cooldownEndMs     int64
	lastCursorValid   bool
	lastCX            int
	lastCY            int
	stuckEdge         Edge
	stuckPush         float64
	stuckStartMs      int64
	lastInputErr      string
	selfElevated      bool
	selfSystem        bool
	activeDeskHandle  uintptr
	lastDesktopSyncMs int64
	lastUIPICheckMs   int64
	cachedUIPIBlock   bool
	noMoveCount       int
	noMoveStartMs     int64
	pressedKeys       map[uint16]struct{}
	pressedButtons    map[uint8]struct{}

	getCursorPos  func() (int, int, bool)
	setCursorPos  func(x, y int) bool
	sendInputs    func(inputs []winInput) uint32
	getBounds     func() Rect
	getMonitors   func() []Rect
	coordScaleFn  func() float64
	isUIPIBlocked func() bool
	syncDesktop   func() (switched bool, ok bool)
	nowMs         func() int64
}

// NewInjector returns the native Windows SendInput Injector (zero CGO).
func NewInjector(cfgW, cfgH int) Injector {
	elev := winIsCurrentProcessElevated()
	sys := winIsCurrentProcessSystem()
	in := &winInjector{
		cfgW:           cfgW,
		cfgH:           cfgH,
		mouseScale:     1.0,
		scrollScale:    1.0,
		selfElevated:   elev,
		selfSystem:     sys,
		pressedKeys:    make(map[uint16]struct{}),
		pressedButtons: make(map[uint8]struct{}),
		getCursorPos:   winGetCursorPos,
		setCursorPos:   winSetCursorPos,
		sendInputs:     winSendInputs,
		getBounds:      GetVirtualScreenRect,
		getMonitors:    GetMonitorRects,
		coordScaleFn:   GetCoordScale,
		isUIPIBlocked:  func() bool { return winIsForegroundBlockedByUIPI(elev) },
		nowMs:          func() int64 { return time.Now().UnixMilli() },
	}
	in.syncDesktop = in.syncWinDesktop
	in.bounds = in.effectiveBounds()
	in.refreshMonitorsLocked(in.bounds)
	in.boundsUpdatedMs = in.nowMs()
	return in
}

func (in *winInjector) refreshMonitorsLocked(b Rect) {
	if in.getMonitors != nil {
		if mons := in.getMonitors(); len(mons) > 0 {
			in.monitors = mons
			return
		}
	}
	in.monitors = []Rect{b}
}

func (in *winInjector) effectiveBounds() Rect {
	b := in.getBounds()
	if in.cfgW > 0 && in.cfgH > 0 {
		b.W, b.H = in.cfgW, in.cfgH
	}
	return b
}

func (in *winInjector) CoordScale() float64 {
	if in.coordScaleFn != nil {
		return in.coordScaleFn()
	}
	return 1.0
}

func (in *winInjector) LastInputError() string {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.lastInputErr
}

func (in *winInjector) IsElevated() bool {
	return in.selfElevated
}

func (in *winInjector) IsSystem() bool {
	return in.selfSystem
}

func (in *winInjector) syncWinDesktop() (switched bool, ok bool) {
	in.mu.Lock()
	_, switched, ok = winAttachThreadToInputDesktop(&in.activeDeskHandle)
	in.mu.Unlock()
	return switched, ok
}

func (in *winInjector) ensureDesktopSynced(now int64, force bool) bool {
	if in.syncDesktop == nil {
		return false
	}
	in.mu.Lock()
	if !force && in.lastDesktopSyncMs != 0 && now-in.lastDesktopSyncMs < 250 {
		in.mu.Unlock()
		return false
	}
	in.lastDesktopSyncMs = now
	fn := in.syncDesktop
	in.mu.Unlock()

	switched, _ := fn()
	if switched {
		b := in.effectiveBounds()
		in.mu.Lock()
		in.bounds = b
		in.refreshMonitorsLocked(b)
		in.boundsUpdatedMs = now
		in.mu.Unlock()
	}
	return switched
}

func (in *winInjector) checkUIPIBlockedLocked(now int64, force bool) bool {
	if in.isUIPIBlocked == nil {
		return false
	}
	if !force && in.lastUIPICheckMs != 0 && now-in.lastUIPICheckMs < 150 {
		return in.cachedUIPIBlock
	}
	blocked := in.isUIPIBlocked()
	in.cachedUIPIBlock = blocked
	in.lastUIPICheckMs = now
	return blocked
}

const (
	winSendInputBlockedMsg = "Windows blocked input (UAC Secure Desktop or elevated foreground window); re-run 'dflink slave service install' as Administrator to install the LocalSystem service"
	winCursorNoMoveMsg     = "Slave cursor did not move after SendInput (possible UIPI elevated window, ClipCursor lock, or non-interactive session)"
)

func virtualToWinAbs(x, y int, b Rect) (int32, int32) {
	w := maxInt(b.W-1, 1)
	h := maxInt(b.H-1, 1)
	ax := int(math.Round(float64(x-b.X) / float64(w) * 65535.0))
	ay := int(math.Round(float64(y-b.Y) / float64(h) * 65535.0))
	if ax < 0 {
		ax = 0
	} else if ax > 65535 {
		ax = 65535
	}
	if ay < 0 {
		ay = 0
	} else if ay > 65535 {
		ay = 65535
	}
	return int32(ax), int32(ay)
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
	in.refreshMonitorsLocked(in.bounds)
	in.boundsUpdatedMs = in.nowMs()
	in.mu.Unlock()
	return nil
}

func (in *winInjector) ScreenBounds() Rect {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.bounds
}

func (in *winInjector) Enter(p EnterParams) error {
	now := in.nowMs()
	in.ensureDesktopSynced(now, true)
	b := in.effectiveBounds()
	in.mu.Lock()
	in.bounds = b
	in.refreshMonitorsLocked(b)
	x, y := OuterEdgeEntryPoint(in.monitors, b, p.EntryEdge, p.NormPos, winEdgeWarpInset)
	in.boundsUpdatedMs = now
	in.leaveMask = EdgesToMask(p.LeaveEdges)
	in.swapCmdCtrl = p.SwapCmdCtrl
	in.keyMap = cloneKeyMapCodes(p.KeyMap)
	in.mouseScale = NormalizeScale(p.MouseScale)
	in.scrollScale = NormalizeScale(p.ScrollScale)
	in.invertScroll = p.InvertScroll
	in.wheelXRem = 0
	in.wheelYRem = 0
	in.vx = float64(x)
	in.vy = float64(y)
	in.posInitialized = true
	in.lastInjectMs = now
	in.cooldownEndMs = now + winReturnCooldownMs
	in.stuckEdge = EdgeNone
	in.stuckPush = 0
	in.stuckStartMs = 0
	in.lastCursorValid = false
	in.noMoveCount = 0
	in.noMoveStartMs = 0
	setPos := in.setCursorPos
	sendFn := in.sendInputs
	absX, absY := virtualToWinAbs(x, y, b)
	in.mu.Unlock()
	ok := setPos(x, y)
	moveEv := []winInput{makeMouseInput(winMouseInput{
		DX:      absX,
		DY:      absY,
		DwFlags: mouseEventFMove | mouseEventFAbsolute | mouseEventFVirtualDesk,
	})}
	sent := sendFn(moveEv)
	if !ok || sent == 0 {
		in.ensureDesktopSynced(now, true)
		ok = setPos(x, y)
		sent = sendFn(moveEv)
	}
	in.mu.Lock()
	uipi := in.checkUIPIBlockedLocked(now, true)
	if !ok || sent == 0 || uipi {
		in.lastInputErr = winSendInputBlockedMsg
	} else {
		in.lastInputErr = ""
	}
	in.mu.Unlock()
	return nil
}

func (in *winInjector) UpdateConfig(cfg InjectorConfig) error {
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

func (in *winInjector) Inject(ev InputEvent) error {
	in.ensureDesktopSynced(in.nowMs(), false)
	switch ev.Type {
	case InputMouseMoveRel:
		var fireLeave bool
		var retEdge Edge
		var leavePos float64
		var onLeave func(Edge, float64)
		var absX, absY int32
		var sendFn func([]winInput) uint32
		var outEdge Edge
		var outMag float64

		now := in.nowMs()
		in.mu.Lock()
		if now-in.boundsUpdatedMs >= 2000 {
			in.bounds = in.effectiveBounds()
			in.refreshMonitorsLocked(in.bounds)
			in.boundsUpdatedMs = now
		}
		b := in.bounds
		getPos := in.getCursorPos
		sendFn = in.sendInputs
		scale := in.mouseScale
		if scale <= 0 {
			scale = 1.0
		}
		sdx := float64(ev.DX) * scale
		sdy := float64(ev.DY) * scale

		cx, cy, ok := getPos()
		if !ok {
			in.mu.Unlock()
			in.ensureDesktopSynced(now, true)
			in.mu.Lock()
			cx, cy, ok = getPos()
			if ok {
				b = in.effectiveBounds()
				in.bounds = b
				in.boundsUpdatedMs = now
			}
		}
		if ok && (!in.posInitialized || now-in.lastInjectMs >= winIdleResyncMs) {
			// Resync virtual position only after a genuine idle pause so high-CPU SendInput lag never snaps vx/vy backward.
			in.vx = float64(cx)
			in.vy = float64(cy)
			in.posInitialized = true
		} else if !in.posInitialized {
			mx, my := b.Center()
			in.vx = float64(mx)
			in.vy = float64(my)
			in.posInitialized = true
		}
		in.lastInjectMs = now

		nx := in.vx + sdx
		ny := in.vy + sdy
		outEdge, outMag = BestOutwardEdge(in.leaveMask, sdx, sdy)

		if ok && in.lastCursorValid {
			if cx != in.lastCX || cy != in.lastCY {
				in.noMoveCount = 0
				in.noMoveStartMs = 0
			} else if len(in.pressedButtons) == 0 && (math.Abs(in.vx-float64(cx)) >= 25 || math.Abs(in.vy-float64(cy)) >= 25) {
				in.noMoveCount++
				if in.noMoveStartMs == 0 {
					in.noMoveStartMs = now
				}
			}
		}

		if in.leaveMask != 0 && now >= in.cooldownEndMs {
			if !ok {
				in.lastInputErr = winSendInputBlockedMsg
				// Lock screen / UAC / Secure Desktop: GetCursorPos fails, so escape on sustained outward push.
				if outEdge == EdgeNone || outMag <= 0 {
					in.stuckEdge = EdgeNone
					in.stuckPush = 0
					in.stuckStartMs = 0
				} else {
					if in.stuckEdge != outEdge {
						in.stuckEdge = outEdge
						in.stuckPush = 0
					}
					in.stuckPush += outMag
					if in.stuckPush >= 40 && in.onLeave != nil {
						fireLeave = true
						retEdge = outEdge
						leavePos = 0.5
						onLeave = in.onLeave
						in.stuckEdge = EdgeNone
						in.stuckPush = 0
						in.stuckStartMs = 0
						in.cooldownEndMs = now + winLeaveRetryCooldownMs
					}
				}
			} else {
				hit, hitNorm := CheckMonitorsLeaveEdge(in.monitors, b, in.leaveMask, in.vx, in.vy, nx, ny)
				if hit != EdgeNone && in.onLeave != nil {
					fireLeave = true
					retEdge = hit
					leavePos = hitNorm
					onLeave = in.onLeave
					in.stuckEdge = EdgeNone
					in.stuckPush = 0
					in.stuckStartMs = 0
					// Keep leaveMask and retry after cooldown so a missed leave can never trap focus.
					in.cooldownEndMs = now + winLeaveRetryCooldownMs
				} else {
					// Detect cursor clamped on asymmetric multi-monitor wall, ClipCursor, or UIPI drop.
					if outEdge == EdgeNone || outMag <= 0 {
						in.stuckEdge = EdgeNone
						in.stuckPush = 0
						in.stuckStartMs = 0
					} else {
						if in.lastCursorValid && (cx != in.lastCX || cy != in.lastCY || movedOutward(outEdge, in.lastCX, in.lastCY, cx, cy)) {
							in.stuckEdge = EdgeNone
							in.stuckPush = 0
							in.stuckStartMs = 0
						} else if in.lastCursorValid && len(in.pressedButtons) == 0 {
							if in.stuckEdge != outEdge {
								in.stuckEdge = outEdge
								in.stuckPush = 0
								in.stuckStartMs = now
							} else if in.stuckStartMs == 0 {
								in.stuckStartMs = now
							}
							in.stuckPush += outMag
							if in.stuckPush >= winStuckWallMinPush && now-in.stuckStartMs >= winStuckWallMinMs && in.onLeave != nil {
								fireLeave = true
								retEdge = outEdge
								leavePos = b.EdgeNormPos(retEdge, cx, cy)
								onLeave = in.onLeave
								in.stuckEdge = EdgeNone
								in.stuckPush = 0
								in.stuckStartMs = 0
								in.cooldownEndMs = now + winLeaveRetryCooldownMs
							}
						}
					}
				}
			}
		}
		if ok {
			in.lastCX, in.lastCY, in.lastCursorValid = cx, cy, true
		}

		if !fireLeave {
			in.vx, in.vy = ClampFloatToMonitors(in.monitors, b, in.vx, in.vy, nx, ny)
			absX, absY = virtualToWinAbs(int(math.Round(in.vx)), int(math.Round(in.vy)), b)
		}
		in.mu.Unlock()

		if fireLeave {
			onLeave(retEdge, leavePos)
			return nil
		}
		// Absolute virtual-desktop injection bypasses Slave pointer acceleration curve (eliminates double acceleration).
		moveEv := []winInput{makeMouseInput(winMouseInput{
			DX:      absX,
			DY:      absY,
			DwFlags: mouseEventFMove | mouseEventFAbsolute | mouseEventFVirtualDesk,
		})}
		sent := sendFn(moveEv)
		if sent == 0 {
			in.ensureDesktopSynced(now, true)
			sent = sendFn(moveEv)
		}
		in.mu.Lock()
		uipi := in.checkUIPIBlockedLocked(now, sent == 0 || in.noMoveCount >= 3)
		blocked := sent == 0 || uipi
		if blocked {
			// SendInput blocked (UIPI / Secure Desktop): accumulate outward push to allow escape.
			in.lastInputErr = winSendInputBlockedMsg
			if in.leaveMask != 0 && now >= in.cooldownEndMs && outEdge != EdgeNone && outMag > 0 {
				if in.stuckEdge != outEdge {
					in.stuckEdge = outEdge
					in.stuckPush = 0
				}
				in.stuckPush += outMag
				if in.stuckPush >= 40 && in.onLeave != nil {
					fireLeave = true
					retEdge = outEdge
					if in.lastCursorValid {
						leavePos = in.bounds.EdgeNormPos(retEdge, in.lastCX, in.lastCY)
					} else {
						leavePos = 0.5
					}
					onLeave = in.onLeave
					in.stuckEdge = EdgeNone
					in.stuckPush = 0
					in.stuckStartMs = 0
					in.cooldownEndMs = now + winLeaveRetryCooldownMs
				}
			}
		} else if in.noMoveCount >= 5 && now-in.noMoveStartMs >= 250 {
			in.lastInputErr = winCursorNoMoveMsg
		} else if in.noMoveCount == 0 && ok {
			in.lastInputErr = ""
		}
		in.mu.Unlock()
		if fireLeave {
			onLeave(retEdge, leavePos)
		}

	case InputMouseMoveAbs:
		in.mu.Lock()
		b := in.bounds
		x := b.X + int(float64(ev.NX)/65535.0*float64(maxInt(b.W-1, 0)))
		y := b.Y + int(float64(ev.NY)/65535.0*float64(maxInt(b.H-1, 0)))
		in.vx = float64(x)
		in.vy = float64(y)
		in.posInitialized = true
		in.lastInjectMs = in.nowMs()
		setPos := in.setCursorPos
		in.mu.Unlock()
		setPos(x, y)

	case InputMouseButton:
		in.mu.Lock()
		if ev.Down {
			in.pressedButtons[ev.Button] = struct{}{}
		} else {
			delete(in.pressedButtons, ev.Button)
		}
		sendFn := in.sendInputs
		in.mu.Unlock()
		mi := buttonToWinMouseInput(ev.Button, ev.Down)
		if mi.DwFlags != 0 {
			btnEv := []winInput{makeMouseInput(mi)}
			sent := sendFn(btnEv)
			if sent == 0 {
				in.ensureDesktopSynced(in.nowMs(), true)
				sent = sendFn(btnEv)
			}
			in.mu.Lock()
			uipi := in.checkUIPIBlockedLocked(in.nowMs(), sent == 0)
			if sent == 0 || uipi {
				in.lastInputErr = winSendInputBlockedMsg
			} else if in.noMoveCount < 5 {
				in.lastInputErr = ""
			}
			in.mu.Unlock()
		}

	case InputMouseWheel:
		in.mu.Lock()
		scale := in.scrollScale
		if scale <= 0 {
			scale = 1.0
		}
		dir := 1.0
		if in.invertScroll {
			dir = -1.0
		}
		in.wheelYRem += float64(ev.DY) * scale * dir
		in.wheelXRem += float64(ev.DX) * scale * dir
		emitY := int32(math.Trunc(in.wheelYRem))
		emitX := int32(math.Trunc(in.wheelXRem))
		in.wheelYRem -= float64(emitY)
		in.wheelXRem -= float64(emitX)
		sendFn := in.sendInputs
		in.mu.Unlock()

		var inputs []winInput
		if emitY != 0 {
			inputs = append(inputs, makeMouseInput(winMouseInput{
				MouseData: uint32(emitY),
				DwFlags:   mouseEventFWheel,
			}))
		}
		if emitX != 0 {
			inputs = append(inputs, makeMouseInput(winMouseInput{
				MouseData: uint32(emitX),
				DwFlags:   mouseEventFHWheel,
			}))
		}
		if len(inputs) > 0 {
			sent := sendFn(inputs)
			if sent == 0 {
				in.ensureDesktopSynced(in.nowMs(), true)
				sent = sendFn(inputs)
			}
			in.mu.Lock()
			uipi := in.checkUIPIBlockedLocked(in.nowMs(), sent == 0)
			if sent == 0 || uipi {
				in.lastInputErr = winSendInputBlockedMsg
			} else if in.noMoveCount < 5 {
				in.lastInputErr = ""
			}
			in.mu.Unlock()
		}

	case InputKey:
		in.mu.Lock()
		code := ApplyKeyMap(ev.Code, in.swapCmdCtrl, in.keyMap)
		if ev.Down {
			in.pressedKeys[code] = struct{}{}
		} else {
			delete(in.pressedKeys, code)
		}
		sendFn := in.sendInputs
		in.mu.Unlock()
		sent := sendWinKeyWith(sendFn, code, ev.Down)
		if sent == 0 {
			in.ensureDesktopSynced(in.nowMs(), true)
			sent = sendWinKeyWith(sendFn, code, ev.Down)
		}
		in.mu.Lock()
		uipi := in.checkUIPIBlockedLocked(in.nowMs(), sent == 0)
		if sent == 0 || uipi {
			in.lastInputErr = winSendInputBlockedMsg
		} else if in.noMoveCount < 5 {
			in.lastInputErr = ""
		}
		in.mu.Unlock()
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

func sendWinKey(canon uint16, down bool) uint32 {
	return sendWinKeyWith(winSendInputs, canon, down)
}

func sendWinKeyWith(sendFn func([]winInput) uint32, canon uint16, down bool) uint32 {
	scan, ext, ok := CanonicalToWinScan(canon)
	if !ok {
		return 1
	}
	flags := uint32(keyEventFScanCode)
	if ext {
		flags |= keyEventFExtendedKey
	}
	if !down {
		flags |= keyEventFKeyUp
	}
	return sendFn([]winInput{makeKeybdInput(winKeybdInput{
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
	// Preserve leaveMask across ReleaseAll so async leave/release races can never trap focus.
	in.stuckEdge = EdgeNone
	in.stuckPush = 0
	in.stuckStartMs = 0
	in.lastCursorValid = false
	sendFn := in.sendInputs
	in.mu.Unlock()

	if len(btns) == 0 && len(keys) == 0 {
		return nil
	}
	in.ensureDesktopSynced(in.nowMs(), true)
	for _, b := range btns {
		mi := buttonToWinMouseInput(b, false)
		if mi.DwFlags != 0 {
			sendFn([]winInput{makeMouseInput(mi)})
		}
	}
	for _, k := range keys {
		sendWinKeyWith(sendFn, k, false)
	}
	return nil
}

func (in *winInjector) Reset(_ context.Context) error {
	in.mu.Lock()
	in.leaveMask = 0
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
	in.leaveMask = 0
	in.mu.Unlock()
	err := in.ReleaseAll()
	in.mu.Lock()
	hDesk := in.activeDeskHandle
	in.activeDeskHandle = 0
	in.mu.Unlock()
	winCloseDesktopHandle(hDesk)
	return err
}
