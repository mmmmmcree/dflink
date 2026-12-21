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
extern void goMacKeyEvent(int keycode, int down, uint64_t flags);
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
            goMacKeyEvent((int)CGEventGetIntegerValueField(event, kCGKeyboardEventKeycode), 1, (uint64_t)CGEventGetFlags(event));
            if (remote) return NULL;
            break;
        case kCGEventKeyUp:
            goMacKeyEvent((int)CGEventGetIntegerValueField(event, kCGKeyboardEventKeycode), 0, (uint64_t)CGEventGetFlags(event));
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

static int getMacCursorPos(double *x, double *y) {
    CGEventRef ev = CGEventCreate(NULL);
    if (!ev) return 0;
    CGPoint pt = CGEventGetLocation(ev);
    CFRelease(ev);
    *x = pt.x;
    *y = pt.y;
    return 1;
}

static void postMacMouseMove(double x, double y, double dx, double dy, int heldButton, uint64_t flags) {
    CGEventType t = kCGEventMouseMoved;
    CGMouseButton b = kCGMouseButtonLeft;
    if (heldButton == 1) { t = kCGEventLeftMouseDragged; b = kCGMouseButtonLeft; }
    else if (heldButton == 2) { t = kCGEventRightMouseDragged; b = kCGMouseButtonRight; }
    else if (heldButton >= 3) { t = kCGEventOtherMouseDragged; b = (CGMouseButton)(heldButton - 1); }
    CGEventRef e = CGEventCreateMouseEvent(NULL, t, CGPointMake(x, y), b);
    CGEventSetDoubleValueField(e, kCGMouseEventDeltaX, dx);
    CGEventSetDoubleValueField(e, kCGMouseEventDeltaY, dy);
    CGEventSetFlags(e, (CGEventFlags)flags);
    CGEventSetIntegerValueField(e, kCGEventSourceUserData, gInjectedTag);
    CGEventPost(kCGHIDEventTap, e);
    CFRelease(e);
}

static void warpAndShowMacCursor(double x, double y) {
    CGWarpMouseCursorPosition(CGPointMake(x, y));
    CGAssociateMouseAndMouseCursorPosition(true);
    postMacMouseMove(x, y, 1, 0, 0, 0);
}

static void setMacRemoteCapture(int active, int doWarp, double wx, double wy) {
    atomic_store(&gRemoteActive, active);
    double tx = wx, ty = wy;
    int redraw = 0;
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
        } else {
            getMacCursorPos(&tx, &ty);
        }
        CGAssociateMouseAndMouseCursorPosition(true);
        if (gCursorHidden) {
            CGDisplayShowCursor(CGMainDisplayID());
            gCursorHidden = 0;
        }
        redraw = 1;
    }
    pthread_mutex_unlock(&gLock);
    if (redraw) {
        // Force WindowServer to immediately redraw/unhide the cursor after returning local.
        postMacMouseMove(tx, ty, 0, 0, 0, 0);
    }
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
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

const (
	macReturnCooldownMs     = 300
	macLeaveRetryCooldownMs = 250
	macIdleResyncMs         = 1000
	macEdgeWarpInset        = 16

	macDevLCtrlMask  = 0x0001
	macDevLShiftMask = 0x0002
	macDevRShiftMask = 0x0004
	macDevLCmdMask   = 0x0008
	macDevRCmdMask   = 0x0010
	macDevLAltMask   = 0x0020
	macDevRAltMask   = 0x0040
	macDevRCtrlMask  = 0x2000
	macDevAnyModMask = 0x207F
)

var activeMacCap atomic.Pointer[macCapturer]

type macCapturer struct {
	mu           sync.Mutex
	onEvent      func(CaptureEvent)
	evCh         chan CaptureEvent
	escapeCh     chan struct{}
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
		evCh:     make(chan CaptureEvent, 2048),
		escapeCh: make(chan struct{}, 1),
		stopCh:   make(chan struct{}),
		done:     make(chan struct{}),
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

// CoordScale returns 1.0 because CoreGraphics coordinates are already DPI-independent logical points.
func (m *macCapturer) CoordScale() float64 {
	return 1.0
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
			case <-m.escapeCh:
				m.mu.Lock()
				cb := m.onEvent
				m.mu.Unlock()
				if cb != nil {
					cb(CaptureEvent{Kind: CaptureEscape})
				}
			}
		}
	}()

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
	if ev.Kind == CaptureEscape {
		select {
		case m.escapeCh <- struct{}{}:
		default:
		}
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
		m.mu.Lock()
		m.lCtrlDown = false
		m.rCtrlDown = false
		m.lAltDown = false
		m.rAltDown = false
		m.lShiftDown = false
		m.rShiftDown = false
		m.lMetaDown = false
		m.rMetaDown = false
		m.mu.Unlock()
		C.setMacRemoteCapture(1, 0, 0, 0)
	} else {
		m.cooldownEnd.Store(time.Now().UnixMilli() + macReturnCooldownMs)
		if warpEdge != EdgeNone {
			x, y := b.EdgeEntryPoint(warpEdge, normPos, macEdgeWarpInset)
			C.setMacRemoteCapture(0, 1, C.double(x), C.double(y))
		} else {
			var gx, gy C.double
			if C.getMacCursorPos(&gx, &gy) != 0 && (int(gx) <= b.X+2 || int(gx) >= b.X+b.W-3 || int(gy) <= b.Y+2 || int(gy) >= b.Y+b.H-3) {
				cx, cy := b.Center()
				C.setMacRemoteCapture(0, 1, C.double(cx), C.double(cy))
			} else {
				C.setMacRemoteCapture(0, 0, 0, 0)
			}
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
			if ix <= b.X && dx < 0 {
				hit = EdgeLeft
			} else if ix >= b.X+b.W-1 && dx > 0 {
				hit = EdgeRight
			} else if iy <= b.Y && dy < 0 {
				hit = EdgeUp
			} else if iy >= b.Y+b.H-1 && dy > 0 {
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
	hasDev := (f & macDevAnyModMask) != 0
	var isDown bool
	m.mu.Lock()
	switch canon {
	case KeyLeftShift:
		if hasDev {
			m.lShiftDown = f&macDevLShiftMask != 0
		} else {
			m.lShiftDown = f&uint64(C.kCGEventFlagMaskShift) != 0
		}
		isDown = m.lShiftDown
	case KeyRightShift:
		if hasDev {
			m.rShiftDown = f&macDevRShiftMask != 0
		} else {
			m.rShiftDown = f&uint64(C.kCGEventFlagMaskShift) != 0
		}
		isDown = m.rShiftDown
	case KeyLeftCtrl:
		if hasDev {
			m.lCtrlDown = f&macDevLCtrlMask != 0
		} else {
			m.lCtrlDown = f&uint64(C.kCGEventFlagMaskControl) != 0
		}
		isDown = m.lCtrlDown
	case KeyRightCtrl:
		if hasDev {
			m.rCtrlDown = f&macDevRCtrlMask != 0
		} else {
			m.rCtrlDown = f&uint64(C.kCGEventFlagMaskControl) != 0
		}
		isDown = m.rCtrlDown
	case KeyLeftAlt:
		if hasDev {
			m.lAltDown = f&macDevLAltMask != 0
		} else {
			m.lAltDown = f&uint64(C.kCGEventFlagMaskAlternate) != 0
		}
		isDown = m.lAltDown
	case KeyRightAlt:
		if hasDev {
			m.rAltDown = f&macDevRAltMask != 0
		} else {
			m.rAltDown = f&uint64(C.kCGEventFlagMaskAlternate) != 0
		}
		isDown = m.rAltDown
	case KeyLeftMeta:
		if hasDev {
			m.lMetaDown = f&macDevLCmdMask != 0
		} else {
			m.lMetaDown = f&uint64(C.kCGEventFlagMaskCommand) != 0
		}
		isDown = m.lMetaDown
	case KeyRightMeta:
		if hasDev {
			m.rMetaDown = f&macDevRCmdMask != 0
		} else {
			m.rMetaDown = f&uint64(C.kCGEventFlagMaskCommand) != 0
		}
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
func goMacKeyEvent(keycode, down C.int, flags C.uint64_t) {
	m := activeMacCap.Load()
	if m == nil {
		return
	}
	canon := MacKeyToCanonical(uint16(keycode))
	isDown := down != 0
	f := uint64(flags)

	m.mu.Lock()
	ctrl := m.lCtrlDown || m.rCtrlDown || (f&uint64(C.kCGEventFlagMaskControl) != 0)
	alt := m.lAltDown || m.rAltDown || (f&uint64(C.kCGEventFlagMaskAlternate) != 0)
	shift := m.lShiftDown || m.rShiftDown || (f&uint64(C.kCGEventFlagMaskShift) != 0)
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
	mu              sync.Mutex
	cfgW            int
	cfgH            int
	onLeave         func(edge Edge, normPos float64)
	bounds          Rect
	boundsUpdatedMs int64
	lastInjectMs    int64
	vx              float64
	vy              float64
	leaveMask       uint8
	swapCmdCtrl     bool
	mouseScale      float64
	scrollScale     float64
	invertScroll    bool
	wheelXRem       float64
	wheelYRem       float64
	cooldownEndMs   int64
	pressedKeys     map[uint16]struct{}
	pressedButtons  map[uint8]struct{}
	modFlags        uint64
	lastClickTime   time.Time
	lastClickBtn    uint8
	clickCount      int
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
	m.leaveMask = EdgesToMask(p.LeaveEdges)
	m.swapCmdCtrl = p.SwapCmdCtrl
	m.mouseScale = NormalizeScale(p.MouseScale)
	m.scrollScale = NormalizeScale(p.ScrollScale)
	m.invertScroll = p.InvertScroll
	m.wheelXRem = 0
	m.wheelYRem = 0
	m.cooldownEndMs = now + macReturnCooldownMs
	m.mu.Unlock()
	C.warpAndShowMacCursor(C.double(x), C.double(y))
	return nil
}

func (m *macInjector) UpdateConfig(cfg InjectorConfig) error {
	m.mu.Lock()
	m.leaveMask = EdgesToMask(cfg.LeaveEdges)
	m.swapCmdCtrl = cfg.SwapCmdCtrl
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
		m.mu.Lock()
		if now-m.boundsUpdatedMs >= 2000 {
			m.bounds = m.effectiveBounds()
			m.boundsUpdatedMs = now
		}
		b := m.bounds
		if now-m.lastInjectMs >= macIdleResyncMs {
			var gx, gy C.double
			if C.getMacCursorPos(&gx, &gy) != 0 {
				m.vx = ClampFloat(float64(gx), float64(b.X), float64(b.X+maxInt(b.W-1, 0)))
				m.vy = ClampFloat(float64(gy), float64(b.Y), float64(b.Y+maxInt(b.H-1, 0)))
			}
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
		if m.leaveMask != 0 && now >= m.cooldownEndMs {
			hit := CheckLeaveEdge(m.leaveMask, b, nx, ny)
			if hit != EdgeNone && m.onLeave != nil {
				pos := b.EdgeNormPos(hit, int(math.Round(m.vx)), int(math.Round(m.vy)))
				cb := m.onLeave
				// Keep leaveMask and retry after cooldown so a missed leave can never trap focus.
				m.cooldownEndMs = now + macLeaveRetryCooldownMs
				m.mu.Unlock()
				cb(hit, pos)
				return nil
			}
		}
		m.vx = ClampFloat(nx, float64(b.X), float64(b.X+maxInt(b.W-1, 0)))
		m.vy = ClampFloat(ny, float64(b.Y), float64(b.Y+maxInt(b.H-1, 0)))
		px, py := math.Round(m.vx), math.Round(m.vy)
		heldBtn := m.anyHeldButtonLocked()
		flags := m.modFlags
		m.mu.Unlock()
		C.postMacMouseMove(C.double(px), C.double(py), C.double(sdx), C.double(sdy), C.int(heldBtn), C.uint64_t(flags))

	case InputMouseMoveAbs:
		m.mu.Lock()
		b := m.bounds
		x := b.X + int(float64(ev.NX)/65535.0*float64(maxInt(b.W-1, 0)))
		y := b.Y + int(float64(ev.NY)/65535.0*float64(maxInt(b.H-1, 0)))
		m.vx, m.vy = float64(x), float64(y)
		m.lastInjectMs = time.Now().UnixMilli()
		flags := m.modFlags
		m.mu.Unlock()
		C.postMacMouseMove(C.double(x), C.double(y), 0, 0, 0, C.uint64_t(flags))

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
			C.postMacScroll(C.int(ex), C.int(ey), C.uint64_t(flags))
		}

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
	// Preserve leaveMask across ReleaseAll so async leave/release races can never trap focus.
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
