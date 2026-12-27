//go:build linux

package kvm

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"
)

const (
	linuxMaxOvershootPx    = 120
	linuxModReleaseWaitMax = 150 * time.Millisecond
)

type linuxCapturer struct {
	mu           sync.Mutex
	onEvent      func(CaptureEvent)
	evCh         chan CaptureEvent
	escapeCh     chan struct{}
	grabMu       sync.Mutex
	bounds       Rect
	devs         []*os.File
	mouseDevs    []*os.File
	kbdDevs      []*os.File
	tpMu         sync.Mutex
	touchpads    []*touchpadState
	absMu        sync.Mutex
	absDev       *os.File
	remoteActive atomic.Bool
	edgeMask     EdgeMaskState
	cooldownEnd  atomic.Int64
	vx           int
	vy           int
	savedX       int
	savedY       int
	hasSavedPos  bool
	lCtrlDown    bool
	rCtrlDown    bool
	lAltDown     bool
	rAltDown     bool
	lShiftDown   bool
	rShiftDown   bool
	arrowDown    bool
	modReleaseCh chan struct{}
	stopped      atomic.Bool
	stopCh       chan struct{}
	stopOnce     sync.Once
	cancel       context.CancelFunc
}

// NewCapturer returns the pure-Go Linux /dev/input/event* evdev Capturer.
func NewCapturer() Capturer {
	b := detectLinuxScreenRect(0, 0)
	cx, cy := b.Center()
	return &linuxCapturer{
		evCh:         make(chan CaptureEvent, 2048),
		escapeCh:     make(chan struct{}, 1),
		modReleaseCh: make(chan struct{}, 1),
		bounds:       b,
		vx:           cx,
		vy:           cy,
		stopCh:       make(chan struct{}),
	}
}

func (c *linuxCapturer) ScreenBounds() Rect {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bounds
}

func (c *linuxCapturer) CoordScale() float64 {
	return detectLinuxCoordScale()
}

func (c *linuxCapturer) SetEdgeMask(mask uint8) {
	c.edgeMask.Set(mask)
}

func (c *linuxCapturer) Start(ctx context.Context, onEvent func(CaptureEvent)) error {
	cctx, cancel := context.WithCancel(ctx)
	c.mu.Lock()
	c.onEvent = onEvent
	c.cancel = cancel
	c.bounds = detectLinuxScreenRect(0, 0)
	c.mu.Unlock()

	paths, _ := filepath.Glob("/dev/input/event*")
	type tpEntry struct {
		f     *os.File
		state *touchpadState
		isKbd bool
	}
	var opened, mice, kbds []*os.File
	var tpEntries []tpEntry
	var tpStates []*touchpadState
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		isMouse, isKbd, isTP, tpCfg := classifyEvdev(f)
		if isMouse || isKbd || isTP {
			opened = append(opened, f)
			if isMouse || isTP {
				mice = append(mice, f)
			}
			if isKbd {
				kbds = append(kbds, f)
			}
			if isTP {
				st := newTouchpadState(tpCfg)
				tpStates = append(tpStates, st)
				tpEntries = append(tpEntries, tpEntry{f: f, state: st, isKbd: isKbd})
			}
		} else {
			_ = f.Close()
		}
	}
	if len(opened) == 0 {
		cancel()
		return fmt.Errorf("no readable keyboard/mouse devices in /dev/input/event* (add user to 'input' group)")
	}
	c.grabMu.Lock()
	c.devs = opened
	c.mouseDevs = mice
	c.kbdDevs = kbds
	c.grabMu.Unlock()
	c.tpMu.Lock()
	c.touchpads = tpStates
	c.tpMu.Unlock()

	if absDev, err := createUinputAbsDevice(uinputMasterAbsName); err == nil {
		c.absMu.Lock()
		c.absDev = absDev
		c.absMu.Unlock()
	}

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

	tpByFile := make(map[*os.File]tpEntry, len(tpEntries))
	for _, e := range tpEntries {
		tpByFile[e.f] = e
	}
	for _, f := range opened {
		if e, ok := tpByFile[f]; ok {
			go c.readTouchpadLoop(cctx, e.f, e.state, e.isKbd)
		} else {
			go c.readLoop(cctx, f)
		}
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

func (c *linuxCapturer) emit(ev CaptureEvent) {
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

func testBit(bits []byte, bit int) bool {
	idx := bit / 8
	if idx < 0 || idx >= len(bits) {
		return false
	}
	return bits[idx]&(1<<uint(bit%8)) != 0
}

// classifyEvdev selects real keyboards (having KEY_A/KEY_SPACE/KEY_ENTER),
// relative mice (having REL_X and REL_Y), and multitouch/single-touch laptop touchpads
// (EV_ABS + BTN_TOOL_FINGER), skipping virtual dflink devices, switches, and audio jacks.
func classifyEvdev(f *os.File) (isMouse, isKbd, isTouchpad bool, tpCfg touchpadConfig) {
	var nameBuf [256]byte
	if err := ioctlPtr(f.Fd(), evIocGName(uintptr(len(nameBuf))), unsafe.Pointer(&nameBuf[0])); err == nil {
		name := strings.TrimSpace(string(bytes.TrimRight(nameBuf[:], "\x00")))
		if strings.HasPrefix(name, uinputNamePrefix) {
			return false, false, false, touchpadConfig{}
		}
	}
	var evBits [4]byte
	if err := ioctlPtr(f.Fd(), evIocGBit(0, uintptr(len(evBits))), unsafe.Pointer(&evBits[0])); err != nil {
		return false, false, false, touchpadConfig{}
	}
	if testBit(evBits[:], evRel) {
		var relBits [4]byte
		if err := ioctlPtr(f.Fd(), evIocGBit(evRel, uintptr(len(relBits))), unsafe.Pointer(&relBits[0])); err == nil {
			if testBit(relBits[:], relX) && testBit(relBits[:], relY) {
				isMouse = true
			}
		}
	}
	var keyBits [96]byte
	hasKey := testBit(evBits[:], evKey)
	if hasKey {
		if err := ioctlPtr(f.Fd(), evIocGBit(evKey, uintptr(len(keyBits))), unsafe.Pointer(&keyBits[0])); err == nil {
			if testBit(keyBits[:], int(KeyA)) && testBit(keyBits[:], int(KeySpace)) && testBit(keyBits[:], int(KeyEnter)) {
				isKbd = true
			}
		} else {
			hasKey = false
		}
	}
	if !isMouse && hasKey && testBit(evBits[:], evAbs) && testBit(keyBits[:], btnToolFinger) {
		var absBits [8]byte
		if err := ioctlPtr(f.Fd(), evIocGBit(evAbs, uintptr(len(absBits))), unsafe.Pointer(&absBits[0])); err == nil {
			hasMT := testBit(absBits[:], absMTPositionX) && testBit(absBits[:], absMTPositionY)
			hasST := testBit(absBits[:], absX) && testBit(absBits[:], absY)
			if hasMT || hasST {
				isTouchpad = true
				tpCfg.HasMT = hasMT
				codeX, codeY := uintptr(absX), uintptr(absY)
				if hasMT {
					codeX, codeY = absMTPositionX, absMTPositionY
				}
				var infoX, infoY inputAbsInfo
				if err := ioctlPtr(f.Fd(), evIocGAbs(codeX), unsafe.Pointer(&infoX)); err == nil {
					tpCfg.MinX = infoX.Minimum
					tpCfg.MaxX = infoX.Maximum
					tpCfg.ResX = infoX.Resolution
				}
				if err := ioctlPtr(f.Fd(), evIocGAbs(codeY), unsafe.Pointer(&infoY)); err == nil {
					tpCfg.MinY = infoY.Minimum
					tpCfg.MaxY = infoY.Maximum
					tpCfg.ResY = infoY.Resolution
				}
				var props [4]byte
				if err := ioctlPtr(f.Fd(), evIocGProp(uintptr(len(props))), unsafe.Pointer(&props[0])); err == nil {
					tpCfg.IsButtonPad = testBit(props[:], inputPropButtonPad)
				}
			}
		}
	}
	return isMouse, isKbd, isTouchpad, tpCfg
}

func (c *linuxCapturer) hasHeldLocalKeys() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lCtrlDown || c.rCtrlDown || c.lAltDown || c.rAltDown || c.lShiftDown || c.rShiftDown || c.arrowDown
}

func (c *linuxCapturer) resetTouchpads(toRemote bool) {
	c.tpMu.Lock()
	for _, tp := range c.touchpads {
		tp.ResetTransition(toRemote)
	}
	c.tpMu.Unlock()
}

func (c *linuxCapturer) SetRemoteCapture(active bool, warpEdge Edge, normPos float64) error {
	bounds := detectLinuxScreenRect(0, 0)
	c.mu.Lock()
	c.bounds = bounds
	if active {
		c.savedX, c.savedY = c.vx, c.vy
		c.hasSavedPos = true
	} else {
		c.cooldownEnd.Store(time.Now().UnixMilli() + 60)
		if warpEdge != EdgeNone {
			c.vx, c.vy = c.bounds.EdgeEntryPoint(warpEdge, normPos, 24)
		} else if c.hasSavedPos {
			c.vx, c.vy = c.bounds.ClampPoint(c.savedX, c.savedY)
		}
	}
	tx, ty, b := c.vx, c.vy, c.bounds
	c.mu.Unlock()
	c.resetTouchpads(active)

	if !active {
		c.remoteActive.Store(false)
		c.grabMu.Lock()
		for _, f := range c.devs {
			_ = ioctlVal(f.Fd(), evIocGrab, 0)
		}
		c.grabMu.Unlock()
		c.absMu.Lock()
		if c.absDev != nil {
			ax, ay := linuxAbsCoordsForPoint(tx, ty, b)
			_ = emitLinuxAbsMove(c.absDev, ax, ay)
		}
		c.absMu.Unlock()
		return nil
	}

	// Grab mice immediately; if local modifiers/arrows are currently held (e.g.
	// Ctrl+Alt+Arrow hotkey switch), briefly wait for natural release before grabbing
	// keyboards so the local desktop does not see stuck modifiers.
	c.grabMu.Lock()
	for _, f := range c.mouseDevs {
		_ = ioctlVal(f.Fd(), evIocGrab, 1)
	}
	c.grabMu.Unlock()
	c.absMu.Lock()
	if c.absDev != nil {
		_ = emitLinuxAbsMove(c.absDev, 65535, 65535)
	}
	c.absMu.Unlock()

	if c.hasHeldLocalKeys() {
		timer := time.NewTimer(linuxModReleaseWaitMax)
		select {
		case <-c.modReleaseCh:
		case <-timer.C:
		case <-c.stopCh:
		}
		timer.Stop()
	}

	c.mu.Lock()
	c.lCtrlDown, c.rCtrlDown = false, false
	c.lAltDown, c.rAltDown = false, false
	c.lShiftDown, c.rShiftDown = false, false
	c.arrowDown = false
	c.mu.Unlock()

	c.remoteActive.Store(true)
	c.grabMu.Lock()
	for _, f := range c.kbdDevs {
		_ = ioctlVal(f.Fd(), evIocGrab, 1)
	}
	c.grabMu.Unlock()
	return nil
}

func (c *linuxCapturer) Stop() error {
	if c.stopped.Swap(true) {
		return nil
	}
	c.stopOnce.Do(func() { close(c.stopCh) })
	c.remoteActive.Store(false)
	c.mu.Lock()
	if c.cancel != nil {
		c.cancel()
	}
	c.mu.Unlock()
	c.grabMu.Lock()
	for _, f := range c.devs {
		_ = ioctlVal(f.Fd(), evIocGrab, 0)
		_ = f.Close()
	}
	c.devs = nil
	c.mouseDevs = nil
	c.kbdDevs = nil
	c.grabMu.Unlock()
	c.tpMu.Lock()
	c.touchpads = nil
	c.tpMu.Unlock()
	c.absMu.Lock()
	if c.absDev != nil {
		_ = ioctlVal(c.absDev.Fd(), uiDevDestroy, 0)
		_ = c.absDev.Close()
		c.absDev = nil
	}
	c.absMu.Unlock()
	return nil
}

func linuxClampOvershoot(v int) int16 {
	if v > linuxMaxOvershootPx {
		return linuxMaxOvershootPx
	}
	if v < -linuxMaxOvershootPx {
		return -linuxMaxOvershootPx
	}
	return int16(v)
}

func (c *linuxCapturer) readLoop(ctx context.Context, f *os.File) {
	var ev linuxInputEvent
	evSize := int(unsafe.Sizeof(ev))
	buf := make([]byte, evSize)
	var pendingDX, pendingDY int
	var pendingWDX, pendingWDY int

	for {
		if ctx.Err() != nil {
			return
		}
		n, err := f.Read(buf)
		if err != nil || n != evSize {
			return
		}
		ev = *(*linuxInputEvent)(unsafe.Pointer(&buf[0]))
		switch ev.Type {
		case evRel:
			switch ev.Code {
			case relX:
				pendingDX += int(ev.Value)
			case relY:
				pendingDY += int(ev.Value)
			case relWheel:
				pendingWDY += int(ev.Value) * 120
			case relHWheel:
				pendingWDX += int(ev.Value) * 120
			}
		case evSyn:
			if ev.Code == synReport {
				c.flushRelBatch(pendingDX, pendingDY, pendingWDX, pendingWDY)
				pendingDX, pendingDY, pendingWDX, pendingWDY = 0, 0, 0, 0
			}
		case evKey:
			c.handleKeyEvent(ev)
		}
	}
}

func (c *linuxCapturer) readTouchpadLoop(ctx context.Context, f *os.File, tp *touchpadState, isKbd bool) {
	var ev linuxInputEvent
	evSize := int(unsafe.Sizeof(ev))
	buf := make([]byte, evSize)

	for {
		if ctx.Err() != nil {
			return
		}
		n, err := f.Read(buf)
		if err != nil || n != evSize {
			return
		}
		ev = *(*linuxInputEvent)(unsafe.Pointer(&buf[0]))
		switch ev.Type {
		case evAbs:
			c.tpMu.Lock()
			tp.HandleAbs(ev.Code, ev.Value)
			c.tpMu.Unlock()
		case evKey:
			isTPBtn := ev.Code == btnLeft || ev.Code == btnRight || ev.Code == btnMiddle || ev.Code == btnTouch
			isTPTool := ev.Code >= 0x140 && ev.Code <= 0x14f
			if isTPBtn {
				remote := c.remoteActive.Load()
				c.tpMu.Lock()
				btns := tp.HandleKey(ev.Code, ev.Value, remote)
				c.tpMu.Unlock()
				for _, b := range btns {
					c.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseButton, Button: b.Button, Down: b.Down}})
				}
			} else if isKbd && !isTPTool {
				c.handleKeyEvent(ev)
			}
		case evSyn:
			if ev.Code == synReport {
				remote := c.remoteActive.Load()
				scale := detectLinuxCoordScale()
				c.tpMu.Lock()
				res := tp.HandleSyn(time.Now().UnixMilli(), remote, scale)
				c.tpMu.Unlock()
				if res.DX != 0 || res.DY != 0 || res.WheelDX != 0 || res.WheelDY != 0 {
					c.flushRelBatch(res.DX, res.DY, res.WheelDX, res.WheelDY)
				}
				if remote {
					for _, b := range res.Buttons {
						c.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseButton, Button: b.Button, Down: b.Down}})
					}
				}
			}
		}
	}
}

func (c *linuxCapturer) flushRelBatch(dx, dy, wdx, wdy int) {
	if dx == 0 && dy == 0 && wdx == 0 && wdy == 0 {
		return
	}
	if c.remoteActive.Load() {
		if dx != 0 || dy != 0 {
			c.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseMoveRel, DX: ClampInt16(dx), DY: ClampInt16(dy)}})
		}
		if wdx != 0 || wdy != 0 {
			c.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseWheel, DX: ClampInt16(wdx), DY: ClampInt16(wdy)}})
		}
		return
	}
	if (dx != 0 || dy != 0) && time.Now().UnixMilli() >= c.cooldownEnd.Load() {
		c.mu.Lock()
		nx := c.vx + dx
		ny := c.vy + dy
		b := c.bounds
		mask := c.edgeMask.Active()
		var hit Edge
		var overDX, overDY int16
		if HasLeaveEdge(mask, EdgeLeft) && nx < b.X {
			hit = EdgeLeft
			overDX = linuxClampOvershoot(nx - b.X)
		} else if HasLeaveEdge(mask, EdgeRight) && nx >= b.X+b.W {
			hit = EdgeRight
			overDX = linuxClampOvershoot(nx - (b.X + b.W - 1))
		} else if HasLeaveEdge(mask, EdgeUp) && ny < b.Y {
			hit = EdgeUp
			overDY = linuxClampOvershoot(ny - b.Y)
		} else if HasLeaveEdge(mask, EdgeDown) && ny >= b.Y+b.H {
			hit = EdgeDown
			overDY = linuxClampOvershoot(ny - (b.Y + b.H - 1))
		}
		c.vx, c.vy = b.ClampPoint(nx, ny)
		pos := b.EdgeNormPos(hit, c.vx, c.vy)
		c.mu.Unlock()
		if hit != EdgeNone {
			c.cooldownEnd.Store(time.Now().UnixMilli() + 80)
			c.emit(CaptureEvent{
				Kind:        CaptureEdgeHit,
				Edge:        hit,
				NormPos:     pos,
				OvershootDX: overDX,
				OvershootDY: overDY,
			})
		}
	}
}

func (c *linuxCapturer) handleKeyEvent(ev linuxInputEvent) {
	remote := c.remoteActive.Load()
	if ev.Value == 2 && !remote {
		return
	}
	down := ev.Value != 0
	if btn := linuxCodeToButton(ev.Code); btn != 0 {
		if remote && ev.Value != 2 {
			c.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseButton, Button: btn, Down: down}})
		}
		return
	}

	canon := ev.Code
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
	case KeyLeft, KeyRight, KeyUp, KeyDown:
		c.arrowDown = down
	}
	ctrl := c.lCtrlDown || c.rCtrlDown
	alt := c.lAltDown || c.rAltDown
	shift := c.lShiftDown || c.rShiftDown
	allReleased := !ctrl && !alt && !shift && !c.arrowDown
	c.mu.Unlock()

	if allReleased {
		select {
		case c.modReleaseCh <- struct{}{}:
		default:
		}
	}

	if ev.Value == 1 && remote && (canon == KeyScrollLock || (canon == KeyEsc && ctrl && alt && shift)) {
		c.emit(CaptureEvent{Kind: CaptureEscape})
		return
	}
	if ev.Value == 1 && !remote && ctrl && alt && !shift {
		switch canon {
		case KeyLeft:
			c.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeLeft})
			return
		case KeyRight:
			c.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeRight})
			return
		case KeyUp:
			c.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeUp})
			return
		case KeyDown:
			c.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeDown})
			return
		}
	}
	if remote {
		c.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputKey, Code: canon, Down: down}})
	}
}
