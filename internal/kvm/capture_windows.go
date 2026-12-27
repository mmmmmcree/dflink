//go:build windows

package kvm

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	winReturnCooldownMs    = 60
	winEdgeHitCooldownMs   = 80
	winEdgeWarpInset       = 6
	winRawMoveMaxAgeMs     = 150
	winPendingEdgeMaxAgeMs = 50
	winMaxOvershootPx      = 120
	winMaxInitialWarpJump  = 400
	winRemoteEnterGuardMs  = 50
)

var (
	activeWinCapturer atomic.Pointer[winCapturer]
	winHookCBOnce     sync.Once
	winMouseCB        uintptr
	winKbdCB          uintptr
	winRawWndCB       uintptr
	winCursorHideCB   uintptr
)

type winCapturer struct {
	mu                    sync.Mutex
	onEvent               func(CaptureEvent)
	evCh                  chan CaptureEvent
	escapeCh              chan struct{}
	stopCh                chan struct{}
	threadID              uint32
	hideHwnd              uintptr
	blankCursor           uintptr
	overlayX              atomic.Int32
	overlayY              atomic.Int32
	boundsPtr             atomic.Pointer[Rect]
	monitorsPtr           atomic.Pointer[[]Rect]
	monitorsUpdatedMs     atomic.Int64
	anchorX               int32
	anchorY               int32
	remoteActive          atomic.Bool
	rawInputActive        atomic.Bool
	rawSeenRel            atomic.Bool
	rawDirReset           atomic.Bool
	localReset            atomic.Bool
	remoteEnterGuardUntil atomic.Int64
	edgeMask              EdgeMaskState
	hookClipped           atomic.Bool
	rawSpeedBits          atomic.Uint64
	cooldownEnd           atomic.Int64 // unix milliseconds
	lastPosValid          atomic.Bool
	lastX                 int32   // hook-thread only
	lastY                 int32   // hook-thread only
	rawLastMoveMs         int64   // hook-thread only
	rawLastXDir           int8    // hook-thread only (-1, 0, +1)
	rawLastXMs            int64   // hook-thread only
	rawLastYDir           int8    // hook-thread only (-1, 0, +1)
	rawLastYMs            int64   // hook-thread only
	pendingEdge           Edge    // hook-thread only: awaiting queued WM_INPUT confirmation
	pendingEdgeNorm       float64 // hook-thread only
	pendingEdgeMs         int64   // hook-thread only
	pendingOverDX         int16   // hook-thread only
	pendingOverDY         int16   // hook-thread only
	rawRemX               float64 // hook-thread only
	rawRemY               float64 // hook-thread only
	selfElevated          bool
	stopped               atomic.Bool
	stopOnce              sync.Once

	getBounds       func() Rect
	getMonitors     func() []Rect
	getClipCursor   func() (Rect, bool)
	clearClipCursor func()
	getCursorPos    func() (int, int, bool)
	setCursorPos    func(x, y int) bool
	setCursorHidden func(hidden bool, ax, ay int)
	getPrimaryRect  func() Rect
	nowMs           func() int64

	// Tracked Left/Right modifier state inside WH_KEYBOARD_LL (single hook thread).
	lCtrlDown  bool
	rCtrlDown  bool
	lAltDown   bool
	rAltDown   bool
	lShiftDown bool
	rShiftDown bool

	done chan struct{}
}

// NewCapturer returns the native Windows LL-hook + Raw Input Capturer (zero CGO).
func NewCapturer() Capturer {
	c := &winCapturer{
		evCh:            make(chan CaptureEvent, 2048),
		escapeCh:        make(chan struct{}, 1),
		stopCh:          make(chan struct{}),
		done:            make(chan struct{}),
		selfElevated:    winIsCurrentProcessElevated(),
		getBounds:       GetVirtualScreenRect,
		getMonitors:     GetMonitorRects,
		getClipCursor:   winGetClipCursor,
		clearClipCursor: winClearClipCursor,
		getCursorPos:    winGetCursorPos,
		setCursorPos:    winSetCursorPos,
		getPrimaryRect:  GetPrimaryMonitorRect,
		nowMs:           func() int64 { return time.Now().UnixMilli() },
	}
	c.setCursorHidden = c.applyCursorOverlay
	b := GetVirtualScreenRect()
	c.boundsPtr.Store(&b)
	mons := GetMonitorRects()
	c.monitorsPtr.Store(&mons)
	c.monitorsUpdatedMs.Store(time.Now().UnixMilli())
	c.rawSpeedBits.Store(math.Float64bits(winMouseSpeedMultiplier(winGetMouseSpeed())))
	return c
}

func (c *winCapturer) IsElevated() bool {
	return c.selfElevated
}

func (c *winCapturer) ScreenBounds() Rect {
	if p := c.boundsPtr.Load(); p != nil {
		return *p
	}
	return GetVirtualScreenRect()
}

func (c *winCapturer) CoordScale() float64 {
	return GetCoordScale()
}

func (c *winCapturer) SetEdgeMask(mask uint8) {
	c.edgeMask.Set(mask)
}

func (c *winCapturer) activeEdgeMask() uint8 {
	return c.edgeMask.Active()
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func clampOvershoot(v int) int16 {
	if v > winMaxOvershootPx {
		return winMaxOvershootPx
	}
	if v < -winMaxOvershootPx {
		return -winMaxOvershootPx
	}
	return int16(v)
}

func rawDeltaMatchesEdge(e Edge, dx, dy int) bool {
	switch e {
	case EdgeLeft:
		return dx < 0
	case EdgeRight:
		return dx > 0
	case EdgeUp:
		return dy < 0
	case EdgeDown:
		return dy > 0
	default:
		return false
	}
}

func rawDeltaOpposesEdge(e Edge, dx, dy int) bool {
	switch e {
	case EdgeLeft:
		return dx > 0
	case EdgeRight:
		return dx < 0
	case EdgeUp:
		return dy > 0
	case EdgeDown:
		return dy < 0
	default:
		return false
	}
}

func (c *winCapturer) currentMonitors(b Rect, now int64) []Rect {
	ptr := c.monitorsPtr.Load()
	if c.getMonitors != nil && (ptr == nil || now-c.monitorsUpdatedMs.Load() >= 2000) {
		mons := c.getMonitors()
		if len(mons) > 0 {
			c.monitorsPtr.Store(&mons)
			c.monitorsUpdatedMs.Store(now)
			return mons
		}
	}
	if ptr != nil && len(*ptr) > 0 {
		return *ptr
	}
	return []Rect{b}
}

func (c *winCapturer) Start(ctx context.Context, onEvent func(CaptureEvent)) error {
	c.mu.Lock()
	c.onEvent = onEvent
	b := c.ScreenBounds()
	if c.getBounds != nil {
		b = c.getBounds()
	}
	c.boundsPtr.Store(&b)
	if c.getMonitors != nil {
		mons := c.getMonitors()
		if len(mons) > 0 {
			c.monitorsPtr.Store(&mons)
			c.monitorsUpdatedMs.Store(c.nowMs())
		}
	}
	pm := GetPrimaryMonitorRect()
	ax, ay := pm.Center()
	c.anchorX = int32(ax)
	c.anchorY = int32(ay)
	c.mu.Unlock()

	activeWinCapturer.Store(c)

	go func() {
		for {
			select {
			case <-c.stopCh:
				return
			case <-c.escapeCh:
				c.mu.Lock()
				cb := c.onEvent
				c.mu.Unlock()
				if cb != nil {
					cb(CaptureEvent{Kind: CaptureEscape})
				}
			}
		}
	}()

	go func() {
		for {
			select {
			case <-c.stopCh:
				return
			case ev := <-c.evCh:
				c.mu.Lock()
				cb := c.onEvent
				c.mu.Unlock()
				if cb != nil {
					cb(ev)
				}
			}
		}
	}()

	readyCh := make(chan error, 1)
	go c.hookLoop(readyCh)
	if err := <-readyCh; err != nil {
		c.stopOnce.Do(func() { close(c.stopCh) })
		activeWinCapturer.CompareAndSwap(c, nil)
		return err
	}

	go func() {
		select {
		case <-ctx.Done():
			_ = c.Stop()
		case <-c.stopCh:
		}
	}()
	return nil
}

func (c *winCapturer) hookLoop(readyCh chan<- error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(c.done)

	initDPIAwareness()
	tid, _, _ := procGetCurrentThreadId.Call()
	c.mu.Lock()
	c.threadID = uint32(tid)
	c.mu.Unlock()

	winHookCBOnce.Do(func() {
		winMouseCB = syscall.NewCallback(winMouseHookProc)
		winKbdCB = syscall.NewCallback(winKeyboardHookProc)
		winRawWndCB = syscall.NewCallback(winRawInputWndProc)
		winCursorHideCB = syscall.NewCallback(winCursorHideWndProc)
	})

	hInst, _, _ := procGetModuleHandleW.Call(0)
	blankCursor := winCreateBlankCursor(hInst)
	hideHwnd := createCursorHideOverlay(hInst, blankCursor)
	c.mu.Lock()
	c.blankCursor = blankCursor
	c.hideHwnd = hideHwnd
	c.mu.Unlock()
	cleanupOverlay := func() {
		c.mu.Lock()
		c.hideHwnd = 0
		c.blankCursor = 0
		c.mu.Unlock()
		destroyCursorHideOverlay(hideHwnd)
		winDestroyCursor(blankCursor)
	}

	c.rawSpeedBits.Store(math.Float64bits(winMouseSpeedMultiplier(winGetMouseSpeed())))
	hwnd := registerRawInputSink()
	if hwnd != 0 {
		c.rawInputActive.Store(true)
	}

	mHook, _, err := procSetWindowsHookExW.Call(whMouseLL, winMouseCB, 0, 0)
	if mHook == 0 {
		unregisterRawInputSink(hwnd)
		cleanupOverlay()
		c.rawInputActive.Store(false)
		readyCh <- fmt.Errorf("SetWindowsHookExW(WH_MOUSE_LL) failed: %v", err)
		return
	}
	kHook, _, err := procSetWindowsHookExW.Call(whKeyboardLL, winKbdCB, 0, 0)
	if kHook == 0 {
		_, _, _ = procUnhookWindowsHookEx.Call(mHook)
		unregisterRawInputSink(hwnd)
		cleanupOverlay()
		c.rawInputActive.Store(false)
		readyCh <- fmt.Errorf("SetWindowsHookExW(WH_KEYBOARD_LL) failed: %v", err)
		return
	}

	readyCh <- nil

	var msg winMsg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}

	_, _, _ = procUnhookWindowsHookEx.Call(mHook)
	_, _, _ = procUnhookWindowsHookEx.Call(kHook)
	unregisterRawInputSink(hwnd)
	cleanupOverlay()
	c.rawInputActive.Store(false)
}

func (c *winCapturer) blankCursorHandle() uintptr {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.blankCursor
}

func createCursorHideOverlay(hInst, blankCursor uintptr) uintptr {
	className, err := syscall.UTF16PtrFromString("dflinkCursorHideOverlay")
	if err != nil {
		return 0
	}
	wc := winWndClassExW{
		CbSize:        uint32(unsafe.Sizeof(winWndClassExW{})),
		LpfnWndProc:   winCursorHideCB,
		HInstance:     hInst,
		HCursor:       blankCursor,
		LpszClassName: className,
	}
	// RegisterClassExW fails benignly with ERROR_CLASS_ALREADY_EXISTS on restarts; proceed to CreateWindowExW.
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, _ := procCreateWindowExW.Call(
		wsExTopMost|wsExToolWindow|wsExLayered|wsExNoActivate,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(className)),
		wsPopup,
		0, 0, 5, 5,
		0,
		0,
		hInst,
		0,
	)
	if hwnd == 0 {
		return 0
	}
	_, _, _ = procSetLayeredWindowAttributes.Call(hwnd, 0, 1, lwaAlpha)
	return hwnd
}

func destroyCursorHideOverlay(hwnd uintptr) {
	if hwnd != 0 {
		_, _, _ = procShowWindow.Call(hwnd, swHide)
		_, _, _ = procDestroyWindow.Call(hwnd)
	}
}

func winCursorHideWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmNcHitTest:
		return htClient
	case wmMouseActivate:
		return maNoActivate
	case wmSetCursor:
		if c := activeWinCapturer.Load(); c != nil {
			if blank := c.blankCursorHandle(); blank != 0 {
				_, _, _ = procSetCursor.Call(blank)
				return 1
			}
		}
		return 0
	case wmAppSetCursorOverlay:
		if wParam != 0 {
			c := activeWinCapturer.Load()
			if c == nil {
				return 0
			}
			ox := int(c.overlayX.Load())
			oy := int(c.overlayY.Load())
			b := c.ScreenBounds()
			_, _, _ = procSetWindowPos.Call(hwnd, hwndTopMost, uintptr(ox-2), uintptr(oy-2), 5, 5, swpShowWindow|swpNoActivate)
			nudgeX := ox - 3
			if nudgeX < b.X {
				nudgeX = ox + 3
			}
			_ = winSetCursorPos(nudgeX, oy)
			_ = winSetCursorPos(ox, oy)
			if blank := c.blankCursorHandle(); blank != 0 {
				_, _, _ = procSetCursor.Call(blank)
			}
		} else {
			_, _, _ = procShowWindow.Call(hwnd, swHide)
		}
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

func (c *winCapturer) applyCursorOverlay(hidden bool, ax, ay int) {
	c.mu.Lock()
	hwnd := c.hideHwnd
	tid := c.threadID
	c.mu.Unlock()
	if hwnd == 0 {
		return
	}
	c.overlayX.Store(int32(ax))
	c.overlayY.Store(int32(ay))
	var wp uintptr
	if hidden {
		wp = 1
	}
	curTid, _, _ := procGetCurrentThreadId.Call()
	if uint32(curTid) == tid {
		_ = winCursorHideWndProc(hwnd, wmAppSetCursorOverlay, wp, 0)
		return
	}
	var res uintptr
	_, _, _ = procSendMessageTimeoutW.Call(
		hwnd,
		wmAppSetCursorOverlay,
		wp,
		0,
		smtoAbortIfHung,
		150,
		uintptr(unsafe.Pointer(&res)),
	)
}

func registerRawInputSink() uintptr {
	hInst, _, _ := procGetModuleHandleW.Call(0)
	className, err := syscall.UTF16PtrFromString("dflinkRawInputSink")
	if err != nil {
		return 0
	}
	wc := winWndClassExW{
		CbSize:        uint32(unsafe.Sizeof(winWndClassExW{})),
		LpfnWndProc:   winRawWndCB,
		HInstance:     hInst,
		LpszClassName: className,
	}
	// RegisterClassExW fails benignly with ERROR_CLASS_ALREADY_EXISTS on restarts; proceed to CreateWindowExW.
	_, _, _ = procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(className)),
		0,
		0, 0, 0, 0,
		hwndMessage,
		0,
		hInst,
		0,
	)
	if hwnd == 0 {
		return 0
	}
	rid := winRawInputDevice{
		UsagePage: hidUsagePageGeneric,
		Usage:     hidUsageGenericMouse,
		Flags:     ridevInputSink,
		Target:    hwnd,
	}
	r, _, _ := procRegisterRawInputDevices.Call(
		uintptr(unsafe.Pointer(&rid)),
		1,
		unsafe.Sizeof(rid),
	)
	if r == 0 {
		_, _, _ = procDestroyWindow.Call(hwnd)
		return 0
	}
	return hwnd
}

func unregisterRawInputSink(hwnd uintptr) {
	if hwnd == 0 {
		return
	}
	rid := winRawInputDevice{
		UsagePage: hidUsagePageGeneric,
		Usage:     hidUsageGenericMouse,
		Flags:     ridevRemove,
		Target:    0,
	}
	_, _, _ = procRegisterRawInputDevices.Call(
		uintptr(unsafe.Pointer(&rid)),
		1,
		unsafe.Sizeof(rid),
	)
	_, _, _ = procDestroyWindow.Call(hwnd)
}

func winRawInputWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	if msg == wmInput {
		c := activeWinCapturer.Load()
		if c != nil && lParam != 0 {
			var buf [64]byte
			size := uint32(len(buf))
			r, _, _ := procGetRawInputData.Call(
				lParam,
				ridInput,
				uintptr(unsafe.Pointer(&buf[0])),
				uintptr(unsafe.Pointer(&size)),
				unsafe.Sizeof(winRawInputHeader{}),
			)
			if r != ^uintptr(0) && uint32(r) != ^uint32(0) && r >= unsafe.Sizeof(winRawInputHeader{}) {
				raw := *(*winRawInputMouse)(unsafe.Pointer(&buf[0]))
				if raw.Header.Type == rimTypeMouse && raw.Header.Device != 0 && (raw.Mouse.Flags&mouseMoveAbsolute) == 0 {
					c.handleRawMouseDelta(int(raw.Mouse.LastX), int(raw.Mouse.LastY))
				}
			}
		}
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return ret
}

func (c *winCapturer) handleRawMouseDelta(dx, dy int) {
	if dx == 0 && dy == 0 {
		return
	}
	c.rawSeenRel.Store(true)
	now := c.nowMs()
	if c.rawDirReset.Swap(false) {
		c.rawLastXDir = 0
		c.rawLastXMs = 0
		c.rawLastYDir = 0
		c.rawLastYMs = 0
		c.rawRemX = 0
		c.rawRemY = 0
		c.pendingEdge = EdgeNone
		c.pendingEdgeMs = 0
	}
	if now-c.rawLastMoveMs > winRawMoveMaxAgeMs {
		c.rawRemX = 0
		c.rawRemY = 0
	}
	c.rawLastMoveMs = now
	if dx < 0 {
		c.rawLastXDir = -1
		c.rawLastXMs = now
	} else if dx > 0 {
		c.rawLastXDir = 1
		c.rawLastXMs = now
	}
	if dy < 0 {
		c.rawLastYDir = -1
		c.rawLastYMs = now
	} else if dy > 0 {
		c.rawLastYDir = 1
		c.rawLastYMs = now
	}

	if !c.remoteActive.Load() {
		if c.pendingEdge != EdgeNone {
			if now-c.pendingEdgeMs > winPendingEdgeMaxAgeMs || now < c.cooldownEnd.Load() || !HasLeaveEdge(c.activeEdgeMask(), c.pendingEdge) {
				c.pendingEdge = EdgeNone
				c.pendingEdgeMs = 0
			} else if rawDeltaMatchesEdge(c.pendingEdge, dx, dy) {
				edge := c.pendingEdge
				norm := c.pendingEdgeNorm
				overDX := c.pendingOverDX
				overDY := c.pendingOverDY
				c.pendingEdge = EdgeNone
				c.pendingEdgeMs = 0
				b := c.ScreenBounds()
				clipped := false
				if c.getClipCursor != nil {
					if clip, ok := c.getClipCursor(); isCursorClippedByApp(clip, ok, b) {
						clipped = true
					}
				}
				if !clipped {
					c.cooldownEnd.Store(now + winEdgeHitCooldownMs)
					c.emit(CaptureEvent{
						Kind:        CaptureEdgeHit,
						Edge:        edge,
						NormPos:     norm,
						OvershootDX: overDX,
						OvershootDY: overDY,
					})
				}
			} else if rawDeltaOpposesEdge(c.pendingEdge, dx, dy) {
				c.pendingEdge = EdgeNone
				c.pendingEdgeMs = 0
			}
		}
		return
	}

	if !c.hookClipped.Load() {
		return
	}
	mult := math.Float64frombits(c.rawSpeedBits.Load())
	if mult <= 0 {
		mult = 1.0
	}
	c.rawRemX += float64(dx) * mult
	c.rawRemY += float64(dy) * mult
	ex := int(math.Trunc(c.rawRemX))
	ey := int(math.Trunc(c.rawRemY))
	c.rawRemX -= float64(ex)
	c.rawRemY -= float64(ey)
	if ex == 0 && ey == 0 {
		return
	}
	c.emit(CaptureEvent{
		Kind: CaptureInput,
		Input: InputEvent{
			Type: InputMouseMoveRel,
			DX:   ClampInt16(ex),
			DY:   ClampInt16(ey),
		},
	})
}

func isCursorClippedByApp(clip Rect, hasClip bool, b Rect) bool {
	if !hasClip || clip.W <= 0 || clip.H <= 0 {
		return false
	}
	return clip.W < b.W-4 || clip.H < b.H-4
}

func (c *winCapturer) hasRecentOutwardRawMove(hit Edge, now int64) bool {
	switch hit {
	case EdgeLeft:
		return c.rawLastXDir < 0 && now-c.rawLastXMs <= winRawMoveMaxAgeMs
	case EdgeRight:
		return c.rawLastXDir > 0 && now-c.rawLastXMs <= winRawMoveMaxAgeMs
	case EdgeUp:
		return c.rawLastYDir < 0 && now-c.rawLastYMs <= winRawMoveMaxAgeMs
	case EdgeDown:
		return c.rawLastYDir > 0 && now-c.rawLastYMs <= winRawMoveMaxAgeMs
	default:
		return false
	}
}

func (c *winCapturer) handleLocalMouseMove(x, y int) {
	if c.localReset.Swap(false) {
		c.pendingEdge = EdgeNone
		c.pendingEdgeMs = 0
	}
	b := c.ScreenBounds()
	hasLast := c.lastPosValid.Swap(true)
	lx, ly := int(c.lastX), int(c.lastY)
	cx, cy := b.ClampPoint(x, y)
	c.lastX = int32(cx)
	c.lastY = int32(cy)
	now := c.nowMs()
	if !hasLast || now < c.cooldownEnd.Load() {
		c.pendingEdge = EdgeNone
		c.pendingEdgeMs = 0
		return
	}
	mask := c.activeEdgeMask()
	monitors := c.currentMonitors(b, now)
	hit, norm, overDX, overDY := DetectOuterEdgeHit(monitors, b, mask, x, y, lx, ly, winMaxOvershootPx)
	if hit == EdgeNone {
		c.pendingEdge = EdgeNone
		c.pendingEdgeMs = 0
		return
	}
	// Guard 1: never switch focus while a foreground app (e.g. UE / game) holds a tight ClipCursor lock.
	if c.getClipCursor != nil {
		if clip, ok := c.getClipCursor(); isCursorClippedByApp(clip, ok, b) {
			c.pendingEdge = EdgeNone
			c.pendingEdgeMs = 0
			return
		}
	}
	// Guard 2: require recent physical outward Raw Input so synthetic SetCursorPos warps don't trigger edge switches.
	// If WH_MOUSE_LL arrived before the queued WM_INPUT message, record a short-lived pending edge.
	if c.rawInputActive.Load() && c.rawSeenRel.Load() && !c.hasRecentOutwardRawMove(hit, now) {
		c.pendingEdge = hit
		c.pendingEdgeNorm = norm
		c.pendingEdgeMs = now
		c.pendingOverDX = overDX
		c.pendingOverDY = overDY
		return
	}
	c.pendingEdge = EdgeNone
	c.pendingEdgeMs = 0
	c.cooldownEnd.Store(now + winEdgeHitCooldownMs)
	c.emit(CaptureEvent{
		Kind:        CaptureEdgeHit,
		Edge:        hit,
		NormPos:     norm,
		OvershootDX: overDX,
		OvershootDY: overDY,
	})
}

func (c *winCapturer) releaseLocalModifiers() {
	c.mu.Lock()
	var held []uint16
	if c.lCtrlDown {
		held = append(held, KeyLeftCtrl)
		c.lCtrlDown = false
	}
	if c.rCtrlDown {
		held = append(held, KeyRightCtrl)
		c.rCtrlDown = false
	}
	if c.lAltDown {
		held = append(held, KeyLeftAlt)
		c.lAltDown = false
	}
	if c.rAltDown {
		held = append(held, KeyRightAlt)
		c.rAltDown = false
	}
	if c.lShiftDown {
		held = append(held, KeyLeftShift)
		c.lShiftDown = false
	}
	if c.rShiftDown {
		held = append(held, KeyRightShift)
		c.rShiftDown = false
	}
	c.mu.Unlock()
	for _, k := range held {
		sendWinKey(k, false)
	}
}

func (c *winCapturer) SetRemoteCapture(active bool, warpEdge Edge, normPos float64) error {
	b := c.ScreenBounds()
	if c.getBounds != nil {
		b = c.getBounds()
	}
	c.boundsPtr.Store(&b)
	now := time.Now().UnixMilli()
	if c.nowMs != nil {
		now = c.nowMs()
	}
	var monitors []Rect
	if c.getMonitors != nil {
		monitors = c.getMonitors()
		if len(monitors) > 0 {
			c.monitorsPtr.Store(&monitors)
			c.monitorsUpdatedMs.Store(now)
		}
	}
	if len(monitors) == 0 {
		monitors = c.currentMonitors(b, now)
	}

	if active {
		// Release any modifiers held locally (e.g., Ctrl+Alt during hotkey switch) before swallowing future KeyUps.
		c.releaseLocalModifiers()
		c.hookClipped.Store(false)
		if c.getClipCursor != nil {
			if clip, ok := c.getClipCursor(); isCursorClippedByApp(clip, ok, b) && c.clearClipCursor != nil {
				c.clearClipCursor()
			}
		}
		// Anchor at center of primary monitor (never an off-monitor gap in asymmetric multi-monitor layouts).
		pm := GetPrimaryMonitorRect()
		if c.getPrimaryRect != nil {
			pm = c.getPrimaryRect()
		}
		ax, ay := pm.Center()
		if c.setCursorPos != nil {
			_ = c.setCursorPos(ax, ay)
		}
		// Verify actual cursor position (handles UIPI / ClipCursor clamps cleanly).
		if c.getCursorPos != nil {
			if gx, gy, ok := c.getCursorPos(); ok {
				ax, ay = gx, gy
			}
		}
		atomic.StoreInt32(&c.anchorX, int32(ax))
		atomic.StoreInt32(&c.anchorY, int32(ay))
		now := time.Now().UnixMilli()
		if c.nowMs != nil {
			now = c.nowMs()
		}
		c.rawSpeedBits.Store(math.Float64bits(winMouseSpeedMultiplier(winGetMouseSpeed())))
		c.localReset.Store(true)
		c.rawDirReset.Store(true)
		c.remoteEnterGuardUntil.Store(now + winRemoteEnterGuardMs)
		c.remoteActive.Store(true)
		if c.setCursorHidden != nil {
			c.setCursorHidden(true, ax, ay)
		}
	} else {
		if c.setCursorHidden != nil {
			c.setCursorHidden(false, 0, 0)
		}
		now := time.Now().UnixMilli()
		if c.nowMs != nil {
			now = c.nowMs()
		}
		c.hookClipped.Store(false)
		c.lastPosValid.Store(false)
		c.localReset.Store(true)
		c.rawDirReset.Store(true)
		c.remoteEnterGuardUntil.Store(0)
		c.cooldownEnd.Store(now + winReturnCooldownMs)
		if warpEdge != EdgeNone {
			x, y := OuterEdgeEntryPoint(monitors, b, warpEdge, normPos, winEdgeWarpInset)
			if c.setCursorPos != nil {
				_ = c.setCursorPos(x, y)
			} else {
				_ = winSetCursorPos(x, y)
			}
		} else {
			var gx, gy int
			var ok bool
			if c.getCursorPos != nil {
				gx, gy, ok = c.getCursorPos()
			} else {
				gx, gy, ok = winGetCursorPos()
			}
			if ok && (gx <= b.X+2 || gx >= b.X+b.W-3 || gy <= b.Y+2 || gy >= b.Y+b.H-3) {
				pm := GetPrimaryMonitorRect()
				if c.getPrimaryRect != nil {
					pm = c.getPrimaryRect()
				}
				cx, cy := pm.Center()
				if c.setCursorPos != nil {
					_ = c.setCursorPos(cx, cy)
				} else {
					_ = winSetCursorPos(cx, cy)
				}
			} else if ok {
				nx := gx + 1
				if nx >= b.X+b.W {
					nx = gx - 1
				}
				if c.setCursorPos != nil {
					_ = c.setCursorPos(nx, gy)
					_ = c.setCursorPos(gx, gy)
				} else {
					_ = winSetCursorPos(nx, gy)
					_ = winSetCursorPos(gx, gy)
				}
			}
		}
		c.remoteActive.Store(false)
	}
	return nil
}

func (c *winCapturer) Stop() error {
	if c.stopped.Swap(true) {
		return nil
	}
	if c.setCursorHidden != nil {
		c.setCursorHidden(false, 0, 0)
	}
	c.remoteActive.Store(false)
	activeWinCapturer.CompareAndSwap(c, nil)
	c.stopOnce.Do(func() { close(c.stopCh) })

	c.mu.Lock()
	tid := c.threadID
	c.mu.Unlock()
	if tid != 0 {
		_, _, _ = procPostThreadMessageW.Call(uintptr(tid), wmQuit, 0, 0)
	}
	select {
	case <-c.done:
	case <-time.After(1 * time.Second):
	}
	return nil
}

// emit never closes c.evCh so Win32 LL hook callbacks can never panic on send-to-closed-channel.
func (c *winCapturer) emit(ev CaptureEvent) {
	if c.stopped.Load() {
		return
	}
	if ev.Kind == CaptureEscape {
		select {
		case c.escapeCh <- struct{}{}:
		default:
		}
		return
	}
	select {
	case c.evCh <- ev:
	default:
	}
}

func (c *winCapturer) handleRemoteHookMouseMove(ptX, ptY int32) {
	// Use live pre-move cursor position so WH_MOUSE_LL deltas match Windows' exact sensitivity,
	// Enhance Pointer Precision curve, and DPI scaling without jumping when an app warps the cursor.
	curX := atomic.LoadInt32(&c.anchorX)
	curY := atomic.LoadInt32(&c.anchorY)
	if c.getCursorPos != nil {
		if gx, gy, ok := c.getCursorPos(); ok {
			curX, curY = int32(gx), int32(gy)
		}
	}
	dx := int(ptX - curX)
	dy := int(ptY - curY)
	if until := c.remoteEnterGuardUntil.Load(); until != 0 {
		now := time.Now().UnixMilli()
		if c.nowMs != nil {
			now = c.nowMs()
		}
		if now > until {
			c.remoteEnterGuardUntil.Store(0)
		} else if absInt(dx) > winMaxInitialWarpJump || absInt(dy) > winMaxInitialWarpJump {
			atomic.StoreInt32(&c.anchorX, curX)
			atomic.StoreInt32(&c.anchorY, curY)
			return
		} else {
			c.remoteEnterGuardUntil.Store(0)
		}
	}

	b := c.ScreenBounds()
	atEdge := curX <= int32(b.X)+2 || curX >= int32(b.X+b.W)-3 || curY <= int32(b.Y)+2 || curY >= int32(b.Y+b.H)-3
	if atEdge || (dx == 0 && dy == 0) {
		clipped := false
		if c.getClipCursor != nil {
			clip, ok := c.getClipCursor()
			clipped = isCursorClippedByApp(clip, ok, b)
		}
		if clipped || atEdge {
			if c.clearClipCursor != nil {
				c.clearClipCursor()
			}
			if c.getPrimaryRect != nil && c.setCursorPos != nil {
				cx, cy := c.getPrimaryRect().Center()
				_ = c.setCursorPos(cx, cy)
			}
			stillClipped := false
			if c.getClipCursor != nil {
				clip, ok := c.getClipCursor()
				stillClipped = isCursorClippedByApp(clip, ok, b)
			}
			stillAtEdge := false
			if c.getCursorPos != nil {
				if gx, gy, ok := c.getCursorPos(); ok {
					curX, curY = int32(gx), int32(gy)
					stillAtEdge = curX <= int32(b.X)+2 || curX >= int32(b.X+b.W)-3 || curY <= int32(b.Y)+2 || curY >= int32(b.Y+b.H)-3
				}
			}
			if (stillClipped || stillAtEdge) && dx == 0 && dy == 0 && c.rawInputActive.Load() && c.rawSeenRel.Load() {
				c.hookClipped.Store(true)
				return
			}
			atomic.StoreInt32(&c.anchorX, curX)
			atomic.StoreInt32(&c.anchorY, curY)
			if dx != 0 || dy != 0 {
				c.hookClipped.Store(false)
				c.emit(CaptureEvent{
					Kind: CaptureInput,
					Input: InputEvent{
						Type: InputMouseMoveRel,
						DX:   ClampInt16(dx),
						DY:   ClampInt16(dy),
					},
				})
			}
			return
		}
	}

	c.hookClipped.Store(false)
	atomic.StoreInt32(&c.anchorX, curX)
	atomic.StoreInt32(&c.anchorY, curY)
	if dx != 0 || dy != 0 {
		c.emit(CaptureEvent{
			Kind: CaptureInput,
			Input: InputEvent{
				Type: InputMouseMoveRel,
				DX:   ClampInt16(dx),
				DY:   ClampInt16(dy),
			},
		})
	}
}

func winMouseHookProc(nCode int32, wParam uintptr, lParam uintptr) uintptr {
	c := activeWinCapturer.Load()
	if c == nil || nCode < 0 || lParam == 0 {
		r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, lParam)
		return r
	}
	var ms winMSLLHookStruct
	_, _, _ = procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&ms)), lParam, unsafe.Sizeof(ms))
	if ms.Flags&llmhfInjected != 0 {
		r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, lParam)
		return r
	}

	if !c.remoteActive.Load() {
		if wParam == wmMouseMove {
			c.handleLocalMouseMove(int(ms.Pt.X), int(ms.Pt.Y))
		}
		r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, lParam)
		return r
	}

	switch wParam {
	case wmMouseMove:
		c.handleRemoteHookMouseMove(ms.Pt.X, ms.Pt.Y)
		return 1

	case wmLButtonDown, wmLButtonUp:
		c.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseButton, Button: ButtonLeft, Down: wParam == wmLButtonDown}})
		return 1
	case wmRButtonDown, wmRButtonUp:
		c.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseButton, Button: ButtonRight, Down: wParam == wmRButtonDown}})
		return 1
	case wmMButtonDown, wmMButtonUp:
		c.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseButton, Button: ButtonMiddle, Down: wParam == wmMButtonDown}})
		return 1
	case wmXButtonDown, wmXButtonUp:
		xb := uint16(ms.MouseData >> 16)
		btn := ButtonX1
		if xb == xbutton2 {
			btn = ButtonX2
		}
		c.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseButton, Button: btn, Down: wParam == wmXButtonDown}})
		return 1
	case wmMouseWheel:
		delta := int16(ms.MouseData >> 16)
		c.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseWheel, DY: delta}})
		return 1
	case wmMouseHWheel:
		delta := int16(ms.MouseData >> 16)
		c.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseWheel, DX: delta}})
		return 1
	}
	return 1
}

func winKeyboardHookProc(nCode int32, wParam uintptr, lParam uintptr) uintptr {
	c := activeWinCapturer.Load()
	if c == nil || nCode < 0 || lParam == 0 {
		r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, lParam)
		return r
	}
	var kb winKBDLLHookStruct
	_, _, _ = procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&kb)), lParam, unsafe.Sizeof(kb))
	if kb.Flags&llkhfInjected != 0 {
		r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, lParam)
		return r
	}

	down := wParam == wmKeyDown || wParam == wmSysKeyDown
	up := wParam == wmKeyUp || wParam == wmSysKeyUp
	if !down && !up {
		r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, lParam)
		return r
	}

	ext := kb.Flags&llkhfExtended != 0
	canon := WinScanToCanonical(uint16(kb.ScanCode), ext, uint16(kb.VKCode))

	c.mu.Lock()
	switch canon {
	case KeyLeftCtrl:
		c.lCtrlDown = down
	case KeyRightCtrl:
		c.rCtrlDown = down
	case KeyLeftAlt:
		c.lAltDown = down
	case KeyRightAlt:
		c.rAltDown = down
	case KeyLeftShift:
		c.lShiftDown = down
	case KeyRightShift:
		c.rShiftDown = down
	}
	ctrl := c.lCtrlDown || c.rCtrlDown
	alt := c.lAltDown || c.rAltDown
	shift := c.lShiftDown || c.rShiftDown
	// Ignore AltGr (synthesized as LCtrl+RAlt on international layouts).
	isAltGr := c.lCtrlDown && c.rAltDown && !c.lAltDown && !c.rCtrlDown
	c.mu.Unlock()

	remote := c.remoteActive.Load()

	// Emergency escape: ScrollLock or Ctrl+Alt+Shift+Esc (only while remote).
	// OR-in live GetAsyncKeyState so escape works even if modifier hook state desynced.
	if down && remote {
		escCtrl := ctrl || winKeyIsDown(vkControl)
		escAlt := alt || winKeyIsDown(vkMenu)
		escShift := shift || winKeyIsDown(vkShift)
		if canon == KeyScrollLock || (canon == KeyEsc && escCtrl && escAlt && escShift) {
			c.emit(CaptureEvent{Kind: CaptureEscape})
			return 1
		}
	}

	// Direction switch hotkeys: Ctrl+Alt+Arrow (only when local so remote IDE shortcuts still work).
	if down && !remote && ctrl && alt && !shift && !isAltGr {
		switch canon {
		case KeyLeft:
			c.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeLeft})
			return 1
		case KeyRight:
			c.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeRight})
			return 1
		case KeyUp:
			c.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeUp})
			return 1
		case KeyDown:
			c.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeDown})
			return 1
		}
	}

	if !remote {
		r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, lParam)
		return r
	}

	if canon != KeyReserved {
		c.emit(CaptureEvent{
			Kind: CaptureInput,
			Input: InputEvent{
				Type: InputKey,
				Code: canon,
				Down: down,
			},
		})
	}
	return 1
}
