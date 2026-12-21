//go:build windows

package kvm

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	winReturnCooldownMs = 300
	winEdgeWarpInset    = 16
)

var (
	activeWinCapturer atomic.Pointer[winCapturer]
	winHookCBOnce     sync.Once
	winMouseCB        uintptr
	winKbdCB          uintptr
)

type winCapturer struct {
	mu           sync.Mutex
	onEvent      func(CaptureEvent)
	evCh         chan CaptureEvent
	escapeCh     chan struct{}
	stopCh       chan struct{}
	threadID     uint32
	boundsPtr    atomic.Pointer[Rect]
	anchorX      int32
	anchorY      int32
	remoteActive atomic.Bool
	cooldownEnd  atomic.Int64 // unix milliseconds
	lastPosValid atomic.Bool
	lastX        int32 // hook-thread only
	lastY        int32 // hook-thread only
	stopped      atomic.Bool
	stopOnce     sync.Once

	// Tracked Left/Right modifier state inside WH_KEYBOARD_LL (single hook thread).
	lCtrlDown  bool
	rCtrlDown  bool
	lAltDown   bool
	rAltDown   bool
	lShiftDown bool
	rShiftDown bool

	done chan struct{}
}

// NewCapturer returns the native Windows LL-hook Capturer (zero CGO).
func NewCapturer() Capturer {
	c := &winCapturer{
		evCh:     make(chan CaptureEvent, 2048),
		escapeCh: make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
		done:     make(chan struct{}),
	}
	b := GetVirtualScreenRect()
	c.boundsPtr.Store(&b)
	return c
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

func (c *winCapturer) Start(ctx context.Context, onEvent func(CaptureEvent)) error {
	c.mu.Lock()
	c.onEvent = onEvent
	b := GetVirtualScreenRect()
	c.boundsPtr.Store(&b)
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
	})

	mHook, _, err := procSetWindowsHookExW.Call(whMouseLL, winMouseCB, 0, 0)
	if mHook == 0 {
		readyCh <- fmt.Errorf("SetWindowsHookExW(WH_MOUSE_LL) failed: %v", err)
		return
	}
	kHook, _, err := procSetWindowsHookExW.Call(whKeyboardLL, winKbdCB, 0, 0)
	if kHook == 0 {
		_, _, _ = procUnhookWindowsHookEx.Call(mHook)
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
	b := GetVirtualScreenRect()
	c.boundsPtr.Store(&b)

	if active {
		// Release any modifiers held locally (e.g., Ctrl+Alt during hotkey switch) before swallowing future KeyUps.
		c.releaseLocalModifiers()
		// Anchor at center of primary monitor (never an off-monitor gap in asymmetric multi-monitor layouts).
		pm := GetPrimaryMonitorRect()
		ax, ay := pm.Center()
		winSetCursorPos(ax, ay)
		// Verify actual cursor position (handles UIPI / ClipCursor clamps cleanly).
		if gx, gy, ok := winGetCursorPos(); ok {
			ax, ay = gx, gy
		}
		atomic.StoreInt32(&c.anchorX, int32(ax))
		atomic.StoreInt32(&c.anchorY, int32(ay))
		c.remoteActive.Store(true)
	} else {
		c.remoteActive.Store(false)
		c.lastPosValid.Store(false)
		c.cooldownEnd.Store(time.Now().UnixMilli() + winReturnCooldownMs)
		if warpEdge != EdgeNone {
			x, y := b.EdgeEntryPoint(warpEdge, normPos, winEdgeWarpInset)
			winSetCursorPos(x, y)
		} else if gx, gy, ok := winGetCursorPos(); ok {
			if gx <= b.X+2 || gx >= b.X+b.W-3 || gy <= b.Y+2 || gy >= b.Y+b.H-3 {
				pm := GetPrimaryMonitorRect()
				cx, cy := pm.Center()
				winSetCursorPos(cx, cy)
			}
		}
	}
	return nil
}

func (c *winCapturer) Stop() error {
	if c.stopped.Swap(true) {
		return nil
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
			hasLast := c.lastPosValid.Swap(true)
			lx, ly := int(c.lastX), int(c.lastY)
			c.lastX = ms.Pt.X
			c.lastY = ms.Pt.Y
			if hasLast && time.Now().UnixMilli() >= c.cooldownEnd.Load() {
				b := c.ScreenBounds()
				x, y := int(ms.Pt.X), int(ms.Pt.Y)
				var hit Edge
				if x <= b.X && x <= lx {
					hit = EdgeLeft
				} else if x >= b.X+b.W-1 && x >= lx {
					hit = EdgeRight
				} else if y <= b.Y && y <= ly {
					hit = EdgeUp
				} else if y >= b.Y+b.H-1 && y >= ly {
					hit = EdgeDown
				}
				if hit != EdgeNone {
					c.cooldownEnd.Store(time.Now().UnixMilli() + 250)
					c.emit(CaptureEvent{
						Kind:    CaptureEdgeHit,
						Edge:    hit,
						NormPos: b.EdgeNormPos(hit, x, y),
					})
				}
			}
		}
		r, _, _ := procCallNextHookEx.Call(0, uintptr(nCode), wParam, lParam)
		return r
	}

	switch wParam {
	case wmMouseMove:
		ax := atomic.LoadInt32(&c.anchorX)
		ay := atomic.LoadInt32(&c.anchorY)
		dx := int(ms.Pt.X - ax)
		dy := int(ms.Pt.Y - ay)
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
