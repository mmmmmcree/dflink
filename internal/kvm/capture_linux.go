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

type linuxCapturer struct {
	mu           sync.Mutex
	onEvent      func(CaptureEvent)
	bounds       Rect
	devs         []*os.File
	remoteActive atomic.Bool
	cooldownEnd  atomic.Int64
	vx           int
	vy           int
	lCtrlDown    bool
	rCtrlDown    bool
	lAltDown     bool
	rAltDown     bool
	lShiftDown   bool
	rShiftDown   bool
	stopped      atomic.Bool
	stopCh       chan struct{}
	stopOnce     sync.Once
	cancel       context.CancelFunc
}

// NewCapturer returns the pure-Go Linux /dev/input/event* evdev Capturer.
func NewCapturer() Capturer {
	b := detectLinuxScreenRect(0, 0)
	cx, cy := b.Center()
	return &linuxCapturer{bounds: b, vx: cx, vy: cy, stopCh: make(chan struct{})}
}

func (c *linuxCapturer) ScreenBounds() Rect {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bounds
}

func (c *linuxCapturer) CoordScale() float64 {
	return detectLinuxCoordScale()
}

func (c *linuxCapturer) Start(ctx context.Context, onEvent func(CaptureEvent)) error {
	cctx, cancel := context.WithCancel(ctx)
	c.mu.Lock()
	c.onEvent = onEvent
	c.cancel = cancel
	c.bounds = detectLinuxScreenRect(0, 0)
	c.mu.Unlock()

	paths, _ := filepath.Glob("/dev/input/event*")
	var opened []*os.File
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		if shouldCaptureEvdev(f) {
			opened = append(opened, f)
		} else {
			_ = f.Close()
		}
	}
	if len(opened) == 0 {
		cancel()
		return fmt.Errorf("no readable keyboard/mouse devices in /dev/input/event* (add user to 'input' group)")
	}
	c.mu.Lock()
	c.devs = opened
	c.mu.Unlock()

	for _, f := range opened {
		go c.readLoop(cctx, f)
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

func testBit(bits []byte, bit int) bool {
	idx := bit / 8
	if idx < 0 || idx >= len(bits) {
		return false
	}
	return bits[idx]&(1<<uint(bit%8)) != 0
}

// shouldCaptureEvdev selects only real keyboards (having KEY_A/KEY_SPACE/KEY_ENTER)
// and relative mice (having REL_X and REL_Y), skipping virtual dflink devices,
// power/lid switches, audio jacks, and EV_ABS-only laptop touchpads.
func shouldCaptureEvdev(f *os.File) bool {
	var nameBuf [256]byte
	if err := ioctlPtr(f.Fd(), evIocGName(uintptr(len(nameBuf))), unsafe.Pointer(&nameBuf[0])); err == nil {
		name := strings.TrimSpace(string(bytes.TrimRight(nameBuf[:], "\x00")))
		if strings.HasPrefix(name, uinputNamePrefix) {
			return false
		}
	}
	var evBits [4]byte
	if err := ioctlPtr(f.Fd(), evIocGBit(0, uintptr(len(evBits))), unsafe.Pointer(&evBits[0])); err != nil {
		return false
	}
	if testBit(evBits[:], evRel) {
		var relBits [4]byte
		if err := ioctlPtr(f.Fd(), evIocGBit(evRel, uintptr(len(relBits))), unsafe.Pointer(&relBits[0])); err == nil {
			if testBit(relBits[:], relX) && testBit(relBits[:], relY) {
				return true
			}
		}
	}
	if testBit(evBits[:], evKey) {
		var keyBits [32]byte
		if err := ioctlPtr(f.Fd(), evIocGBit(evKey, uintptr(len(keyBits))), unsafe.Pointer(&keyBits[0])); err == nil {
			if testBit(keyBits[:], int(KeyA)) && testBit(keyBits[:], int(KeySpace)) && testBit(keyBits[:], int(KeyEnter)) {
				return true
			}
		}
	}
	return false
}

func (c *linuxCapturer) SetRemoteCapture(active bool, warpEdge Edge, normPos float64) error {
	c.remoteActive.Store(active)
	c.mu.Lock()
	devs := append([]*os.File(nil), c.devs...)
	if !active {
		c.cooldownEnd.Store(time.Now().UnixMilli() + 300)
		if warpEdge != EdgeNone {
			c.vx, c.vy = c.bounds.EdgeEntryPoint(warpEdge, normPos, 16)
		}
	} else {
		c.lCtrlDown, c.rCtrlDown = false, false
		c.lAltDown, c.rAltDown = false, false
		c.lShiftDown, c.rShiftDown = false, false
	}
	c.mu.Unlock()

	grab := uintptr(0)
	if active {
		grab = 1
	}
	for _, f := range devs {
		_ = ioctlVal(f.Fd(), evIocGrab, grab)
	}
	return nil
}

func (c *linuxCapturer) Stop() error {
	if c.stopped.Swap(true) {
		return nil
	}
	c.stopOnce.Do(func() { close(c.stopCh) })
	_ = c.SetRemoteCapture(false, EdgeNone, 0.5)
	c.mu.Lock()
	if c.cancel != nil {
		c.cancel()
	}
	devs := c.devs
	c.devs = nil
	c.mu.Unlock()
	for _, f := range devs {
		_ = f.Close()
	}
	return nil
}

func (c *linuxCapturer) readLoop(ctx context.Context, f *os.File) {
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
		c.handleEvent(ev)
	}
}

func (c *linuxCapturer) handleEvent(ev linuxInputEvent) {
	c.mu.Lock()
	cb := c.onEvent
	c.mu.Unlock()
	if cb == nil {
		return
	}

	switch ev.Type {
	case evRel:
		var dx, dy int16
		var wdx, wdy int16
		switch ev.Code {
		case relX:
			dx = ClampInt16(int(ev.Value))
		case relY:
			dy = ClampInt16(int(ev.Value))
		case relWheel:
			wdy = ClampInt16(int(ev.Value) * 120)
		case relHWheel:
			wdx = ClampInt16(int(ev.Value) * 120)
		}
		if c.remoteActive.Load() {
			if dx != 0 || dy != 0 {
				cb(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseMoveRel, DX: dx, DY: dy}})
			}
			if wdx != 0 || wdy != 0 {
				cb(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseWheel, DX: wdx, DY: wdy}})
			}
			return
		}
		if (dx != 0 || dy != 0) && time.Now().UnixMilli() >= c.cooldownEnd.Load() {
			c.mu.Lock()
			nx := c.vx + int(dx)
			ny := c.vy + int(dy)
			b := c.bounds
			var hit Edge
			if nx < b.X {
				hit = EdgeLeft
			} else if nx >= b.X+b.W {
				hit = EdgeRight
			} else if ny < b.Y {
				hit = EdgeUp
			} else if ny >= b.Y+b.H {
				hit = EdgeDown
			}
			c.vx, c.vy = b.ClampPoint(nx, ny)
			pos := b.EdgeNormPos(hit, c.vx, c.vy)
			c.mu.Unlock()
			if hit != EdgeNone {
				c.cooldownEnd.Store(time.Now().UnixMilli() + 250)
				cb(CaptureEvent{Kind: CaptureEdgeHit, Edge: hit, NormPos: pos})
			}
		}

	case evKey:
		if ev.Value == 2 {
			return
		}
		down := ev.Value == 1
		if btn := linuxCodeToButton(ev.Code); btn != 0 {
			if c.remoteActive.Load() {
				cb(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseButton, Button: btn, Down: down}})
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
		}
		ctrl := c.lCtrlDown || c.rCtrlDown
		alt := c.lAltDown || c.rAltDown
		shift := c.lShiftDown || c.rShiftDown
		c.mu.Unlock()

		remote := c.remoteActive.Load()

		if down && remote && (canon == KeyScrollLock || (canon == KeyEsc && ctrl && alt && shift)) {
			cb(CaptureEvent{Kind: CaptureEscape})
			return
		}
		if down && !remote && ctrl && alt && !shift {
			switch canon {
			case KeyLeft:
				cb(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeLeft})
				return
			case KeyRight:
				cb(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeRight})
				return
			case KeyUp:
				cb(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeUp})
				return
			case KeyDown:
				cb(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeDown})
				return
			}
		}
		if remote {
			cb(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputKey, Code: canon, Down: down}})
		}
	}
}
