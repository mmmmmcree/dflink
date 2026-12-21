//go:build darwin && cgo

package kvm

/*
#cgo LDFLAGS: -framework CoreGraphics -framework CoreFoundation -framework ApplicationServices
#include <CoreGraphics/CoreGraphics.h>
#include <CoreFoundation/CoreFoundation.h>
#include <ApplicationServices/ApplicationServices.h>
#include <pthread.h>
#include <stdatomic.h>

extern void goMacMouseEvent(int kind, double x, double y, double dx, double dy, int button, int down);
extern void goMacKeyEvent(int keycode, int down);
extern void goMacFlagsChanged(int keycode, uint64_t flags);

static pthread_mutex_t gLock = PTHREAD_MUTEX_INITIALIZER;
static CFMachPortRef gTap = NULL;
static CFRunLoopRef gRunLoop = NULL;
static _Atomic int gRemoteActive = 0;
static int gCursorHidden = 0;
static int64_t gInjectedTag = 0x44464C4B; // "DFLK"

static CGEventRef eventTapCallback(CGEventTapProxy proxy, CGEventType type, CGEventRef event, void *userInfo) {
    if (type == kCGEventTapDisabledByTimeout || type == kCGEventTapDisabledByUserInput) {
        pthread_mutex_lock(&gLock);
        if (gTap) CGEventTapEnable(gTap, true);
        pthread_mutex_unlock(&gLock);
        return event;
    }
    if (CGEventGetIntegerValueField(event, kCGEventSourceUserData) == gInjectedTag) {
        return event;
    }
    int remote = atomic_load(&gRemoteActive);
    CGPoint pt = CGEventGetLocation(event);
    switch (type) {
        case kCGEventMouseMoved:
        case kCGEventLeftMouseDragged:
        case kCGEventRightMouseDragged:
        case kCGEventOtherMouseDragged: {
            double dx = CGEventGetDoubleValueField(event, kCGMouseEventDeltaX);
            double dy = CGEventGetDoubleValueField(event, kCGMouseEventDeltaY);
            goMacMouseEvent(0, pt.x, pt.y, dx, dy, 0, 0);
            if (remote) return NULL;
            break;
        }
        case kCGEventLeftMouseDown:
            goMacMouseEvent(1, pt.x, pt.y, 0, 0, 1, 1);
            if (remote) return NULL;
            break;
        case kCGEventLeftMouseUp:
            goMacMouseEvent(1, pt.x, pt.y, 0, 0, 1, 0);
            if (remote) return NULL;
            break;
        case kCGEventRightMouseDown:
            goMacMouseEvent(1, pt.x, pt.y, 0, 0, 2, 1);
            if (remote) return NULL;
            break;
        case kCGEventRightMouseUp:
            goMacMouseEvent(1, pt.x, pt.y, 0, 0, 2, 0);
            if (remote) return NULL;
            break;
        case kCGEventOtherMouseDown: {
            int btn = (int)CGEventGetIntegerValueField(event, kCGMouseEventButtonNumber) + 1;
            goMacMouseEvent(1, pt.x, pt.y, 0, 0, btn, 1);
            if (remote) return NULL;
            break;
        }
        case kCGEventOtherMouseUp: {
            int btn = (int)CGEventGetIntegerValueField(event, kCGMouseEventButtonNumber) + 1;
            goMacMouseEvent(1, pt.x, pt.y, 0, 0, btn, 0);
            if (remote) return NULL;
            break;
        }
        case kCGEventScrollWheel: {
            double dy = CGEventGetDoubleValueField(event, kCGScrollWheelEventDeltaAxis1);
            double dx = CGEventGetDoubleValueField(event, kCGScrollWheelEventDeltaAxis2);
            goMacMouseEvent(2, pt.x, pt.y, dx, dy, 0, 0);
            if (remote) return NULL;
            break;
        }
        case kCGEventKeyDown:
            goMacKeyEvent((int)CGEventGetIntegerValueField(event, kCGKeyboardEventKeycode), 1);
            if (remote) return NULL;
            break;
        case kCGEventKeyUp:
            goMacKeyEvent((int)CGEventGetIntegerValueField(event, kCGKeyboardEventKeycode), 0);
            if (remote) return NULL;
            break;
        case kCGEventFlagsChanged:
            goMacFlagsChanged((int)CGEventGetIntegerValueField(event, kCGKeyboardEventKeycode), (uint64_t)CGEventGetFlags(event));
            if (remote) return NULL;
            break;
        default:
            break;
    }
    return event;
}

static int startMacTap(void) {
    CGEventMask mask =
        CGEventMaskBit(kCGEventMouseMoved) |
        CGEventMaskBit(kCGEventLeftMouseDragged) |
        CGEventMaskBit(kCGEventRightMouseDragged) |
        CGEventMaskBit(kCGEventOtherMouseDragged) |
        CGEventMaskBit(kCGEventLeftMouseDown) |
        CGEventMaskBit(kCGEventLeftMouseUp) |
        CGEventMaskBit(kCGEventRightMouseDown) |
        CGEventMaskBit(kCGEventRightMouseUp) |
        CGEventMaskBit(kCGEventOtherMouseDown) |
        CGEventMaskBit(kCGEventOtherMouseUp) |
        CGEventMaskBit(kCGEventScrollWheel) |
        CGEventMaskBit(kCGEventKeyDown) |
        CGEventMaskBit(kCGEventKeyUp) |
        CGEventMaskBit(kCGEventFlagsChanged);
    CFMachPortRef tap = CGEventTapCreate(kCGSessionEventTap, kCGHeadInsertEventTap, kCGEventTapOptionDefault, mask, eventTapCallback, NULL);
    if (!tap) return -1;
    CFRunLoopSourceRef src = CFMachPortCreateRunLoopSource(kCFAllocatorDefault, tap, 0);
    CFRunLoopRef rl = CFRunLoopGetCurrent();
    pthread_mutex_lock(&gLock);
    gTap = tap;
    gRunLoop = rl;
    pthread_mutex_unlock(&gLock);
    CFRunLoopAddSource(rl, src, kCFRunLoopCommonModes);
    CGEventTapEnable(tap, true);
    CFRelease(src);
    return 0;
}

static void runMacLoop(void) {
    CFRunLoopRun();
    pthread_mutex_lock(&gLock);
    if (gTap) { CFRelease(gTap); gTap = NULL; }
    gRunLoop = NULL;
    pthread_mutex_unlock(&gLock);
}

static void stopMacLoop(void) {
    pthread_mutex_lock(&gLock);
    CFRunLoopRef rl = gRunLoop;
    if (rl) CFRunLoopStop(rl);
    pthread_mutex_unlock(&gLock);
}

static void setMacRemoteCapture(int active, int doWarp, double wx, double wy) {
    atomic_store(&gRemoteActive, active);
    pthread_mutex_lock(&gLock);
    if (active) {
        CGAssociateMouseAndMouseCursorPosition(false);
        if (!gCursorHidden) {
            CGDisplayHideCursor(CGMainDisplayID());
            gCursorHidden = 1;
        }
    } else {
        if (doWarp) {
            CGWarpMouseCursorPosition(CGPointMake(wx, wy));
        }
        if (gCursorHidden) {
            CGDisplayShowCursor(CGMainDisplayID());
            gCursorHidden = 0;
        }
        CGAssociateMouseAndMouseCursorPosition(true);
    }
    pthread_mutex_unlock(&gLock);
}

static void getMacUnionBounds(int *x, int *y, int *w, int *h) {
    CGDirectDisplayID ids[16];
    uint32_t count = 0;
    if (CGGetActiveDisplayList(16, ids, &count) != kCGErrorSuccess || count == 0) {
        CGRect r = CGDisplayBounds(CGMainDisplayID());
        *x = (int)r.origin.x; *y = (int)r.origin.y; *w = (int)r.size.width; *h = (int)r.size.height;
        return;
    }
    CGRect u = CGDisplayBounds(ids[0]);
    for (uint32_t i = 1; i < count; i++) {
        u = CGRectUnion(u, CGDisplayBounds(ids[i]));
    }
    *x = (int)u.origin.x; *y = (int)u.origin.y; *w = (int)u.size.width; *h = (int)u.size.height;
}

static void postMacMouseMove(double x, double y, int heldButton, uint64_t flags) {
    CGEventType t = kCGEventMouseMoved;
    CGMouseButton b = kCGMouseButtonLeft;
    if (heldButton == 1) { t = kCGEventLeftMouseDragged; b = kCGMouseButtonLeft; }
    else if (heldButton == 2) { t = kCGEventRightMouseDragged; b = kCGMouseButtonRight; }
    else if (heldButton >= 3) { t = kCGEventOtherMouseDragged; b = (CGMouseButton)(heldButton - 1); }
    CGEventRef e = CGEventCreateMouseEvent(NULL, t, CGPointMake(x, y), b);
    CGEventSetFlags(e, (CGEventFlags)flags);
    CGEventSetIntegerValueField(e, kCGEventSourceUserData, gInjectedTag);
    CGEventPost(kCGHIDEventTap, e);
    CFRelease(e);
}

static void postMacMouseButton(double x, double y, int button, int down, int clickCount, uint64_t flags) {
    CGEventType t;
    CGMouseButton b;
    if (button == 1) { t = down ? kCGEventLeftMouseDown : kCGEventLeftMouseUp; b = kCGMouseButtonLeft; }
    else if (button == 2) { t = down ? kCGEventRightMouseDown : kCGEventRightMouseUp; b = kCGMouseButtonRight; }
    else { t = down ? kCGEventOtherMouseDown : kCGEventOtherMouseUp; b = (CGMouseButton)(button - 1); }
    CGEventRef e = CGEventCreateMouseEvent(NULL, t, CGPointMake(x, y), b);
    CGEventSetIntegerValueField(e, kCGMouseEventClickState, (int64_t)clickCount);
    CGEventSetFlags(e, (CGEventFlags)flags);
    CGEventSetIntegerValueField(e, kCGEventSourceUserData, gInjectedTag);
    CGEventPost(kCGHIDEventTap, e);
    CFRelease(e);
}

static void postMacScroll(int dx, int dy, uint64_t flags) {
    CGEventRef e = CGEventCreateScrollWheelEvent(NULL, kCGScrollEventUnitPixel, 2, dy, dx);
    CGEventSetFlags(e, (CGEventFlags)flags);
    CGEventSetIntegerValueField(e, kCGEventSourceUserData, gInjectedTag);
    CGEventPost(kCGHIDEventTap, e);
    CFRelease(e);
}

static void postMacKey(int keycode, int down, uint64_t flags) {
    CGEventRef e = CGEventCreateKeyboardEvent(NULL, (CGKeyCode)keycode, down != 0);
    CGEventSetFlags(e, (CGEventFlags)flags);
    CGEventSetIntegerValueField(e, kCGEventSourceUserData, gInjectedTag);
    CGEventPost(kCGHIDEventTap, e);
    CFRelease(e);
}

static void postMacFlagsChanged(int keycode, uint64_t flags) {
    CGEventRef e = CGEventCreateKeyboardEvent(NULL, (CGKeyCode)keycode, true);
    CGEventSetType(e, kCGEventFlagsChanged);
    CGEventSetFlags(e, (CGEventFlags)flags);
    CGEventSetIntegerValueField(e, kCGEventSourceUserData, gInjectedTag);
    CGEventPost(kCGHIDEventTap, e);
    CFRelease(e);
}
*/
import "C"

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

var activeMacCap atomic.Pointer[macCapturer]

type macCapturer struct {
	mu           sync.Mutex
	onEvent      func(CaptureEvent)
	evCh         chan CaptureEvent
	stopCh       chan struct{}
	stopOnce     sync.Once
	boundsPtr    atomic.Pointer[Rect]
	remoteActive atomic.Bool
	cooldownEnd  atomic.Int64
	stopped      atomic.Bool

	lCtrlDown    bool
	rCtrlDown    bool
	lAltDown     bool
	rAltDown     bool
	lShiftDown   bool
	rShiftDown   bool
	lMetaDown    bool
	rMetaDown    bool
	capsLockDown bool

	done chan struct{}
}

func NewCapturer() Capturer {
	m := &macCapturer{
		evCh:   make(chan CaptureEvent, 2048),
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
	}
	b := macScreenRect()
	m.boundsPtr.Store(&b)
	return m
}

func macScreenRect() Rect {
	var x, y, w, h C.int
	C.getMacUnionBounds(&x, &y, &w, &h)
	return Rect{X: int(x), Y: int(y), W: int(w), H: int(h)}
}

func (m *macCapturer) ScreenBounds() Rect {
	if p := m.boundsPtr.Load(); p != nil {
		return *p
	}
	return macScreenRect()
}

func (m *macCapturer) Start(ctx context.Context, onEvent func(CaptureEvent)) error {
	m.mu.Lock()
	m.onEvent = onEvent
	b := macScreenRect()
	m.boundsPtr.Store(&b)
	m.mu.Unlock()
	activeMacCap.Store(m)

	go func() {
		for {
			select {
			case <-m.stopCh:
				return
			case ev := <-m.evCh:
				m.mu.Lock()
				cb := m.onEvent
				m.mu.Unlock()
				if cb != nil {
					cb(ev)
				}
			}
		}
	}()

	ready := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(m.done)
		if C.startMacTap() != 0 {
			ready <- errors.New("CGEventTapCreate failed: grant Accessibility and Input Monitoring permissions in System Settings")
			return
		}
		ready <- nil
		C.runMacLoop()
	}()
	if err := <-ready; err != nil {
		m.stopOnce.Do(func() { close(m.stopCh) })
		activeMacCap.CompareAndSwap(m, nil)
		return err
	}
	go func() {
		select {
		case <-ctx.Done():
			_ = m.Stop()
		case <-m.stopCh:
		}
	}()
	return nil
}

func (m *macCapturer) emit(ev CaptureEvent) {
	if m.stopped.Load() {
		return
	}
	select {
	case m.evCh <- ev:
	default:
	}
}

func (m *macCapturer) SetRemoteCapture(active bool, warpEdge Edge, normPos float64) error {
	b := macScreenRect()
	m.boundsPtr.Store(&b)
	m.remoteActive.Store(active)
	if active {
		C.setMacRemoteCapture(1, 0, 0, 0)
	} else {
		m.cooldownEnd.Store(time.Now().UnixMilli() + 180)
		if warpEdge != EdgeNone {
			x, y := b.EdgeEntryPoint(warpEdge, normPos, 6)
			C.setMacRemoteCapture(0, 1, C.double(x), C.double(y))
		} else {
			C.setMacRemoteCapture(0, 0, 0, 0)
		}
	}
	return nil
}

func (m *macCapturer) Stop() error {
	if m.stopped.Swap(true) {
		return nil
	}
	m.remoteActive.Store(false)
	m.stopOnce.Do(func() { close(m.stopCh) })
	C.setMacRemoteCapture(0, 0, 0, 0)
	C.stopMacLoop()
	activeMacCap.CompareAndSwap(m, nil)
	return nil
}

//export goMacMouseEvent
func goMacMouseEvent(kind C.int, x, y, dx, dy C.double, button, down C.int) {
	m := activeMacCap.Load()
	if m == nil {
		return
	}
	if !m.remoteActive.Load() {
		if kind == 0 && time.Now().UnixMilli() >= m.cooldownEnd.Load() {
			b := m.ScreenBounds()
			ix, iy := int(x), int(y)
			var hit Edge
			if ix <= b.X {
				hit = EdgeLeft
			} else if ix >= b.X+b.W-1 {
				hit = EdgeRight
			} else if iy <= b.Y {
				hit = EdgeUp
			} else if iy >= b.Y+b.H-1 {
				hit = EdgeDown
			}
			if hit != EdgeNone {
				m.cooldownEnd.Store(time.Now().UnixMilli() + 250)
				m.emit(CaptureEvent{Kind: CaptureEdgeHit, Edge: hit, NormPos: b.EdgeNormPos(hit, ix, iy)})
			}
		}
		return
	}
	switch kind {
	case 0:
		cdx := ClampInt16(int(dx))
		cdy := ClampInt16(int(dy))
		if cdx != 0 || cdy != 0 {
			m.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseMoveRel, DX: cdx, DY: cdy}})
		}
	case 1:
		m.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseButton, Button: uint8(button), Down: down != 0}})
	case 2:
		// Scale wheel notches to canonical 120 units/notch and match Win/Linux horizontal sign.
		m.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseWheel, DX: ClampInt16(int(-dx * 120)), DY: ClampInt16(int(dy * 120))}})
	}
}

//export goMacFlagsChanged
func goMacFlagsChanged(keycode C.int, flags C.uint64_t) {
	m := activeMacCap.Load()
	if m == nil {
		return
	}
	canon := MacKeyToCanonical(uint16(keycode))
	if canon == KeyReserved {
		return
	}
	f := uint64(flags)
	var isDown bool
	m.mu.Lock()
	switch canon {
	case KeyLeftShift:
		m.lShiftDown = !m.lShiftDown && (f&uint64(C.kCGEventFlagMaskShift) != 0)
		isDown = m.lShiftDown
	case KeyRightShift:
		m.rShiftDown = !m.rShiftDown && (f&uint64(C.kCGEventFlagMaskShift) != 0)
		isDown = m.rShiftDown
	case KeyLeftCtrl:
		m.lCtrlDown = !m.lCtrlDown && (f&uint64(C.kCGEventFlagMaskControl) != 0)
		isDown = m.lCtrlDown
	case KeyRightCtrl:
		m.rCtrlDown = !m.rCtrlDown && (f&uint64(C.kCGEventFlagMaskControl) != 0)
		isDown = m.rCtrlDown
	case KeyLeftAlt:
		m.lAltDown = !m.lAltDown && (f&uint64(C.kCGEventFlagMaskAlternate) != 0)
		isDown = m.lAltDown
	case KeyRightAlt:
		m.rAltDown = !m.rAltDown && (f&uint64(C.kCGEventFlagMaskAlternate) != 0)
		isDown = m.rAltDown
	case KeyLeftMeta:
		m.lMetaDown = !m.lMetaDown && (f&uint64(C.kCGEventFlagMaskCommand) != 0)
		isDown = m.lMetaDown
	case KeyRightMeta:
		m.rMetaDown = !m.rMetaDown && (f&uint64(C.kCGEventFlagMaskCommand) != 0)
		isDown = m.rMetaDown
	case KeyCapsLock:
		m.capsLockDown = f&uint64(C.kCGEventFlagMaskAlphaShift) != 0
		isDown = m.capsLockDown
	default:
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()

	if m.remoteActive.Load() {
		m.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputKey, Code: canon, Down: isDown}})
	}
}

//export goMacKeyEvent
func goMacKeyEvent(keycode, down C.int) {
	m := activeMacCap.Load()
	if m == nil {
		return
	}
	canon := MacKeyToCanonical(uint16(keycode))
	isDown := down != 0

	m.mu.Lock()
	ctrl := m.lCtrlDown || m.rCtrlDown
	alt := m.lAltDown || m.rAltDown
	shift := m.lShiftDown || m.rShiftDown
	m.mu.Unlock()

	remote := m.remoteActive.Load()

	if isDown && remote && (canon == KeyScrollLock || (canon == KeyEsc && ctrl && alt && shift)) {
		m.emit(CaptureEvent{Kind: CaptureEscape})
		return
	}
	if isDown && !remote && ctrl && alt && !shift {
		switch canon {
		case KeyLeft:
			m.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeLeft})
			return
		case KeyRight:
			m.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeRight})
			return
		case KeyUp:
			m.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeUp})
			return
		case KeyDown:
			m.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeDown})
			return
		}
	}
	if remote && canon != KeyReserved {
		m.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputKey, Code: canon, Down: isDown}})
	}
}

type macInjector struct {
	mu             sync.Mutex
	cfgW           int
	cfgH           int
	onLeave        func(edge Edge, normPos float64)
	bounds         Rect
	vx             float64
	vy             float64
	returnEdge     Edge
	swapCmdCtrl    bool
	cooldownEndMs  int64
	pressedKeys    map[uint16]struct{}
	pressedButtons map[uint8]struct{}
	modFlags       uint64
	lastClickTime  time.Time
	lastClickBtn   uint8
	clickCount     int
}

func NewInjector(cfgW, cfgH int) Injector {
	in := &macInjector{
		cfgW:           cfgW,
		cfgH:           cfgH,
		pressedKeys:    make(map[uint16]struct{}),
		pressedButtons: make(map[uint8]struct{}),
	}
	in.bounds = in.effectiveBounds()
	cx, cy := in.bounds.Center()
	in.vx, in.vy = float64(cx), float64(cy)
	return in
}

func (m *macInjector) effectiveBounds() Rect {
	b := macScreenRect()
	if m.cfgW > 0 && m.cfgH > 0 {
		b.W, b.H = m.cfgW, m.cfgH
	}
	return b
}

func (m *macInjector) Start(_ context.Context, onLeave func(edge Edge, normPos float64)) error {
	m.mu.Lock()
	m.onLeave = onLeave
	m.bounds = m.effectiveBounds()
	m.mu.Unlock()
	return nil
}

func (m *macInjector) ScreenBounds() Rect {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.bounds
}

func (m *macInjector) Enter(entryEdge Edge, normPos float64, returnEdge Edge, swapCmdCtrl bool) error {
	b := m.effectiveBounds()
	x, y := b.EdgeEntryPoint(entryEdge, normPos, 6)
	m.mu.Lock()
	m.bounds = b
	m.vx, m.vy = float64(x), float64(y)
	m.returnEdge = returnEdge
	m.swapCmdCtrl = swapCmdCtrl
	m.cooldownEndMs = time.Now().UnixMilli() + 180
	m.mu.Unlock()
	C.CGWarpMouseCursorPosition(C.CGPoint{x: C.double(x), y: C.double(y)})
	return nil
}

func (m *macInjector) Inject(ev InputEvent) error {
	switch ev.Type {
	case InputMouseMoveRel:
		m.mu.Lock()
		b := m.bounds
		nx := m.vx + float64(ev.DX)
		ny := m.vy + float64(ev.DY)
		if m.returnEdge != EdgeNone && time.Now().UnixMilli() >= m.cooldownEndMs {
			leave := (m.returnEdge == EdgeLeft && int(nx) < b.X) ||
				(m.returnEdge == EdgeRight && int(nx) >= b.X+b.W) ||
				(m.returnEdge == EdgeUp && int(ny) < b.Y) ||
				(m.returnEdge == EdgeDown && int(ny) >= b.Y+b.H)
			if leave && m.onLeave != nil {
				ret := m.returnEdge
				pos := b.EdgeNormPos(ret, int(m.vx), int(m.vy))
				cb := m.onLeave
				m.returnEdge = EdgeNone
				m.cooldownEndMs = time.Now().UnixMilli() + 180
				m.mu.Unlock()
				cb(ret, pos)
				return nil
			}
		}
		cx, cy := b.ClampPoint(int(nx), int(ny))
		m.vx, m.vy = float64(cx), float64(cy)
		heldBtn := m.anyHeldButtonLocked()
		flags := m.modFlags
		m.mu.Unlock()
		C.postMacMouseMove(C.double(cx), C.double(cy), C.int(heldBtn), C.uint64_t(flags))

	case InputMouseMoveAbs:
		m.mu.Lock()
		b := m.bounds
		x := b.X + int(float64(ev.NX)/65535.0*float64(maxInt(b.W-1, 0)))
		y := b.Y + int(float64(ev.NY)/65535.0*float64(maxInt(b.H-1, 0)))
		m.vx, m.vy = float64(x), float64(y)
		flags := m.modFlags
		m.mu.Unlock()
		C.postMacMouseMove(C.double(x), C.double(y), 0, C.uint64_t(flags))

	case InputMouseButton:
		m.mu.Lock()
		if ev.Down {
			m.pressedButtons[ev.Button] = struct{}{}
			if m.lastClickBtn == ev.Button && time.Since(m.lastClickTime) < 500*time.Millisecond {
				m.clickCount++
				if m.clickCount > 3 {
					m.clickCount = 1
				}
			} else {
				m.clickCount = 1
				m.lastClickBtn = ev.Button
			}
			m.lastClickTime = time.Now()
		} else {
			delete(m.pressedButtons, ev.Button)
		}
		x, y := m.vx, m.vy
		clicks := m.clickCount
		flags := m.modFlags
		m.mu.Unlock()
		down := 0
		if ev.Down {
			down = 1
		}
		C.postMacMouseButton(C.double(x), C.double(y), C.int(ev.Button), C.int(down), C.int(clicks), C.uint64_t(flags))

	case InputMouseWheel:
		m.mu.Lock()
		flags := m.modFlags
		m.mu.Unlock()
		C.postMacScroll(C.int(-int(ev.DX)/10), C.int(int(ev.DY)/10), C.uint64_t(flags))

	case InputKey:
		m.mu.Lock()
		code := ApplySwapCmdCtrl(ev.Code, m.swapCmdCtrl)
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
				C.postMacFlagsChanged(C.int(mc), C.uint64_t(flags))
			} else {
				down := 0
				if ev.Down {
					down = 1
				}
				C.postMacKey(C.int(mc), C.int(down), C.uint64_t(flags))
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
	if _, ok := m.pressedKeys[KeyLeftShift]; ok {
		flags |= uint64(C.kCGEventFlagMaskShift)
	}
	if _, ok := m.pressedKeys[KeyRightShift]; ok {
		flags |= uint64(C.kCGEventFlagMaskShift)
	}
	if _, ok := m.pressedKeys[KeyLeftCtrl]; ok {
		flags |= uint64(C.kCGEventFlagMaskControl)
	}
	if _, ok := m.pressedKeys[KeyRightCtrl]; ok {
		flags |= uint64(C.kCGEventFlagMaskControl)
	}
	if _, ok := m.pressedKeys[KeyLeftAlt]; ok {
		flags |= uint64(C.kCGEventFlagMaskAlternate)
	}
	if _, ok := m.pressedKeys[KeyRightAlt]; ok {
		flags |= uint64(C.kCGEventFlagMaskAlternate)
	}
	if _, ok := m.pressedKeys[KeyLeftMeta]; ok {
		flags |= uint64(C.kCGEventFlagMaskCommand)
	}
	if _, ok := m.pressedKeys[KeyRightMeta]; ok {
		flags |= uint64(C.kCGEventFlagMaskCommand)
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
	m.modFlags = 0
	m.returnEdge = EdgeNone
	m.mu.Unlock()
	for _, b := range btns {
		C.postMacMouseButton(C.double(x), C.double(y), C.int(b), 0, 1, 0)
	}
	for _, k := range keys {
		if mc, ok := CanonicalToMacKey(k); ok {
			if isModifierKey(k) {
				C.postMacFlagsChanged(C.int(mc), 0)
			} else {
				C.postMacKey(C.int(mc), 0, 0)
			}
		}
	}
	return nil
}

func (m *macInjector) Reset(context.Context) error {
	_ = m.ReleaseAll()
	m.mu.Lock()
	m.bounds = m.effectiveBounds()
	m.mu.Unlock()
	return nil
}

func (m *macInjector) Stop() error { return m.ReleaseAll() }
