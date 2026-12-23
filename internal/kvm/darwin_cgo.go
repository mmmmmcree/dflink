//go:build darwin && cgo

package kvm

/*
#cgo LDFLAGS: -framework CoreGraphics -framework CoreFoundation -framework ApplicationServices
#include <CoreGraphics/CoreGraphics.h>
#include <CoreFoundation/CoreFoundation.h>
#include <ApplicationServices/ApplicationServices.h>
#include <dlfcn.h>
#include <pthread.h>
#include <stdatomic.h>

extern void goMacMouseEvent(int kind, double x, double y, double dx, double dy, int button, int down);
extern int goMacKeyEvent(int keycode, int down, uint64_t flags);
extern void goMacFlagsChanged(int keycode, uint64_t flags);

static pthread_mutex_t gLock = PTHREAD_MUTEX_INITIALIZER;
static CFMachPortRef gTap = NULL;
static CFRunLoopRef gRunLoop = NULL;
static _Atomic int gRemoteActive = 0;
static int gCursorHidden = 0;
static int gBgCursorEnabled = 0;
static int64_t gInjectedTag = 0x44464C4B; // "DFLK"

// Dynamically enable cursor hiding for headless/background LaunchAgent processes
// without hard-linking private CoreGraphics symbols.
static void enableBackgroundCursorControl(void) {
    if (gBgCursorEnabled) return;
    typedef int (*cgsMainConnIDFn)(void);
    typedef int (*cgsSetConnPropFn)(int cid, int targetCid, CFStringRef key, CFTypeRef value);
    cgsMainConnIDFn mainConnID = (cgsMainConnIDFn)dlsym(RTLD_DEFAULT, "CGSMainConnectionID");
    cgsSetConnPropFn setConnProp = (cgsSetConnPropFn)dlsym(RTLD_DEFAULT, "CGSSetConnectionProperty");
    if (mainConnID && setConnProp) {
        int cid = mainConnID();
        CFStringRef key = CFStringCreateWithCString(NULL, "SetsCursorInBackground", kCFStringEncodingUTF8);
        if (key) {
            setConnProp(cid, cid, key, kCFBooleanTrue);
            CFRelease(key);
        }
    }
    gBgCursorEnabled = 1;
}

static int isMacAccessibilityTrusted(void) {
    return AXIsProcessTrusted() ? 1 : 0;
}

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
            int64_t isCont = CGEventGetIntegerValueField(event, kCGScrollWheelEventIsContinuous);
            if (isCont) {
                double dy = CGEventGetDoubleValueField(event, kCGScrollWheelEventPointDeltaAxis1);
                double dx = CGEventGetDoubleValueField(event, kCGScrollWheelEventPointDeltaAxis2);
                goMacMouseEvent(3, pt.x, pt.y, dx, dy, 0, 0);
            } else {
                double dy = CGEventGetDoubleValueField(event, kCGScrollWheelEventDeltaAxis1);
                double dx = CGEventGetDoubleValueField(event, kCGScrollWheelEventDeltaAxis2);
                goMacMouseEvent(2, pt.x, pt.y, dx, dy, 0, 0);
            }
            if (remote) return NULL;
            break;
        }
        case kCGEventKeyDown: {
            int swallow = goMacKeyEvent((int)CGEventGetIntegerValueField(event, kCGKeyboardEventKeycode), 1, (uint64_t)CGEventGetFlags(event));
            if (swallow || remote) return NULL;
            break;
        }
        case kCGEventKeyUp: {
            int swallow = goMacKeyEvent((int)CGEventGetIntegerValueField(event, kCGKeyboardEventKeycode), 0, (uint64_t)CGEventGetFlags(event));
            if (swallow || remote) return NULL;
            break;
        }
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
    if (!e) return;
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

static void getMacPrimaryBounds(int *x, int *y, int *w, int *h) {
    CGRect r = CGDisplayBounds(CGMainDisplayID());
    *x = (int)r.origin.x; *y = (int)r.origin.y; *w = (int)r.size.width; *h = (int)r.size.height;
}

static void getMacUnionBounds(int *x, int *y, int *w, int *h) {
    CGDirectDisplayID ids[16];
    uint32_t count = 0;
    if (CGGetActiveDisplayList(16, ids, &count) != kCGErrorSuccess || count == 0) {
        getMacPrimaryBounds(x, y, w, h);
        return;
    }
    CGRect u = CGDisplayBounds(ids[0]);
    for (uint32_t i = 1; i < count; i++) {
        u = CGRectUnion(u, CGDisplayBounds(ids[i]));
    }
    *x = (int)u.origin.x; *y = (int)u.origin.y; *w = (int)u.size.width; *h = (int)u.size.height;
}

static void setMacRemoteCapture(int active, int doWarp, double wx, double wy) {
    atomic_store(&gRemoteActive, active);
    double tx = wx, ty = wy;
    int redraw = 0;
    pthread_mutex_lock(&gLock);
    if (active) {
        enableBackgroundCursorControl();
        int px, py, pw, ph;
        getMacPrimaryBounds(&px, &py, &pw, &ph);
        CGWarpMouseCursorPosition(CGPointMake((double)(px + pw / 2), (double)(py + ph / 2)));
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
        postMacMouseMove(tx, ty, 0, 0, 0, 0);
    }
}

static void postMacMouseButton(double x, double y, int button, int down, int clickCount, uint64_t flags) {
    CGEventType t;
    CGMouseButton b;
    if (button == 1) { t = down ? kCGEventLeftMouseDown : kCGEventLeftMouseUp; b = kCGMouseButtonLeft; }
    else if (button == 2) { t = down ? kCGEventRightMouseDown : kCGEventRightMouseUp; b = kCGMouseButtonRight; }
    else { t = down ? kCGEventOtherMouseDown : kCGEventOtherMouseUp; b = (CGMouseButton)(button - 1); }
    CGEventRef e = CGEventCreateMouseEvent(NULL, t, CGPointMake(x, y), b);
    if (!e) return;
    CGEventSetIntegerValueField(e, kCGMouseEventClickState, (int64_t)clickCount);
    CGEventSetFlags(e, (CGEventFlags)flags);
    CGEventSetIntegerValueField(e, kCGEventSourceUserData, gInjectedTag);
    CGEventPost(kCGHIDEventTap, e);
    CFRelease(e);
}

static void postMacScroll(int dx, int dy, uint64_t flags) {
    CGEventRef e = CGEventCreateScrollWheelEvent(NULL, kCGScrollEventUnitPixel, 2, dy, dx);
    if (!e) return;
    CGEventSetFlags(e, (CGEventFlags)flags);
    CGEventSetIntegerValueField(e, kCGEventSourceUserData, gInjectedTag);
    CGEventPost(kCGHIDEventTap, e);
    CFRelease(e);
}

static void postMacKey(int keycode, int down, uint64_t flags) {
    CGEventRef e = CGEventCreateKeyboardEvent(NULL, (CGKeyCode)keycode, down != 0);
    if (!e) return;
    CGEventSetFlags(e, (CGEventFlags)flags);
    CGEventSetIntegerValueField(e, kCGEventSourceUserData, gInjectedTag);
    CGEventPost(kCGHIDEventTap, e);
    CFRelease(e);
}

static void postMacFlagsChanged(int keycode, uint64_t flags) {
    CGEventRef e = CGEventCreateKeyboardEvent(NULL, (CGKeyCode)keycode, true);
    if (!e) return;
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
	macReturnCooldownMs     = 60
	macEdgeHitCooldownMs    = 80
	macLeaveRetryCooldownMs = 120
	macIdleResyncMs         = 1000
	macEdgeWarpInset        = 6
	macMaxOvershootPx       = 120
	macStuckWallMinPush     = 180.0
	macStuckWallMinMs       = 450

	macDevLCtrlMask  = 0x0001
	macDevLShiftMask = 0x0002
	macDevRShiftMask = 0x0004
	macDevLCmdMask   = 0x0008
	macDevRCmdMask   = 0x0010
	macDevLAltMask   = 0x0020
	macDevRAltMask   = 0x0040
	macDevRCtrlMask  = 0x2000
	macDevAnyModMask = 0x207F

	macFlagAlphaShift = uint64(C.kCGEventFlagMaskAlphaShift)
	macFlagShift      = uint64(C.kCGEventFlagMaskShift)
	macFlagControl    = uint64(C.kCGEventFlagMaskControl)
	macFlagAlternate  = uint64(C.kCGEventFlagMaskAlternate)
	macFlagCommand    = uint64(C.kCGEventFlagMaskCommand)
)

// Pure Go-typed bridge helpers shared with inject_darwin_cgo.go.
func macUnionRect() Rect {
	var x, y, w, h C.int
	C.getMacUnionBounds(&x, &y, &w, &h)
	return Rect{X: int(x), Y: int(y), W: int(w), H: int(h)}
}

func macPrimaryRect() Rect {
	var x, y, w, h C.int
	C.getMacPrimaryBounds(&x, &y, &w, &h)
	return Rect{X: int(x), Y: int(y), W: int(w), H: int(h)}
}

func macCursorPos() (float64, float64, bool) {
	var gx, gy C.double
	if C.getMacCursorPos(&gx, &gy) == 0 {
		return 0, 0, false
	}
	return float64(gx), float64(gy), true
}

func macAccessibilityTrusted() bool {
	return C.isMacAccessibilityTrusted() != 0
}

func macWarpAndShowCursor(x, y float64) {
	C.warpAndShowMacCursor(C.double(x), C.double(y))
}

func macPostMouseMove(x, y, dx, dy float64, heldBtn int, flags uint64) {
	C.postMacMouseMove(C.double(x), C.double(y), C.double(dx), C.double(dy), C.int(heldBtn), C.uint64_t(flags))
}

func macPostMouseButton(x, y float64, btn, down, clicks int, flags uint64) {
	C.postMacMouseButton(C.double(x), C.double(y), C.int(btn), C.int(down), C.int(clicks), C.uint64_t(flags))
}

func macPostScroll(dx, dy int, flags uint64) {
	C.postMacScroll(C.int(dx), C.int(dy), C.uint64_t(flags))
}

func macPostKey(keycode, down int, flags uint64) {
	C.postMacKey(C.int(keycode), C.int(down), C.uint64_t(flags))
}

func macPostFlagsChanged(keycode int, flags uint64) {
	C.postMacFlagsChanged(C.int(keycode), C.uint64_t(flags))
}

func macClampOvershoot(v int) int16 {
	if v > macMaxOvershootPx {
		return macMaxOvershootPx
	}
	if v < -macMaxOvershootPx {
		return -macMaxOvershootPx
	}
	return int16(v)
}

var activeMacCap atomic.Pointer[macCapturer]

type macCapturer struct {
	mu              sync.Mutex
	onEvent         func(CaptureEvent)
	evCh            chan CaptureEvent
	escapeCh        chan struct{}
	stopCh          chan struct{}
	stopOnce        sync.Once
	boundsPtr       atomic.Pointer[Rect]
	boundsUpdatedMs atomic.Int64
	remoteActive    atomic.Bool
	edgeMask        EdgeMaskState
	cooldownEnd     atomic.Int64
	stopped         atomic.Bool

	remX         float64 // protected by mu
	remY         float64 // protected by mu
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
	b := macUnionRect()
	m.boundsPtr.Store(&b)
	m.boundsUpdatedMs.Store(time.Now().UnixMilli())
	return m
}

func (m *macCapturer) ScreenBounds() Rect {
	now := time.Now().UnixMilli()
	if now-m.boundsUpdatedMs.Load() >= 2000 {
		b := macUnionRect()
		m.boundsPtr.Store(&b)
		m.boundsUpdatedMs.Store(now)
		return b
	}
	if p := m.boundsPtr.Load(); p != nil {
		return *p
	}
	return macUnionRect()
}

// CoordScale returns 1.0 because CoreGraphics coordinates are already DPI-independent logical points.
func (m *macCapturer) CoordScale() float64 {
	return 1.0
}

func (m *macCapturer) SetEdgeMask(mask uint8) {
	m.edgeMask.Set(mask)
}

func (m *macCapturer) Start(ctx context.Context, onEvent func(CaptureEvent)) error {
	m.mu.Lock()
	m.onEvent = onEvent
	b := macUnionRect()
	m.boundsPtr.Store(&b)
	m.boundsUpdatedMs.Store(time.Now().UnixMilli())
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

func (m *macCapturer) releaseLocalModifiers() {
	m.mu.Lock()
	var held []uint16
	if m.lCtrlDown {
		held = append(held, KeyLeftCtrl)
		m.lCtrlDown = false
	}
	if m.rCtrlDown {
		held = append(held, KeyRightCtrl)
		m.rCtrlDown = false
	}
	if m.lAltDown {
		held = append(held, KeyLeftAlt)
		m.lAltDown = false
	}
	if m.rAltDown {
		held = append(held, KeyRightAlt)
		m.rAltDown = false
	}
	if m.lShiftDown {
		held = append(held, KeyLeftShift)
		m.lShiftDown = false
	}
	if m.rShiftDown {
		held = append(held, KeyRightShift)
		m.rShiftDown = false
	}
	if m.lMetaDown {
		held = append(held, KeyLeftMeta)
		m.lMetaDown = false
	}
	if m.rMetaDown {
		held = append(held, KeyRightMeta)
		m.rMetaDown = false
	}
	m.remX = 0
	m.remY = 0
	m.mu.Unlock()
	for _, k := range held {
		if mc, ok := CanonicalToMacKey(k); ok {
			macPostFlagsChanged(int(mc), 0)
		}
	}
}

func (m *macCapturer) SetRemoteCapture(active bool, warpEdge Edge, normPos float64) error {
	b := macUnionRect()
	m.boundsPtr.Store(&b)
	m.boundsUpdatedMs.Store(time.Now().UnixMilli())
	if active {
		m.releaseLocalModifiers()
		m.remoteActive.Store(true)
		C.setMacRemoteCapture(1, 0, 0, 0)
	} else {
		m.cooldownEnd.Store(time.Now().UnixMilli() + macReturnCooldownMs)
		if warpEdge != EdgeNone {
			x, y := b.EdgeEntryPoint(warpEdge, normPos, macEdgeWarpInset)
			C.setMacRemoteCapture(0, 1, C.double(x), C.double(y))
		} else {
			if gx, gy, ok := macCursorPos(); ok && (int(gx) <= b.X+2 || int(gx) >= b.X+b.W-3 || int(gy) <= b.Y+2 || int(gy) >= b.Y+b.H-3) {
				cx, cy := macPrimaryRect().Center()
				C.setMacRemoteCapture(0, 1, C.double(cx), C.double(cy))
			} else {
				C.setMacRemoteCapture(0, 0, 0, 0)
			}
		}
		m.remoteActive.Store(false)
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
	select {
	case <-m.done:
	case <-time.After(1 * time.Second):
	}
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
			mask := m.edgeMask.Active()
			ix, iy := int(x), int(y)
			var hit Edge
			var overDX, overDY int16
			if HasLeaveEdge(mask, EdgeLeft) && ix <= b.X && dx < 0 {
				hit = EdgeLeft
				overDX = macClampOvershoot(int(math.Round(float64(dx))))
			} else if HasLeaveEdge(mask, EdgeRight) && ix >= b.X+b.W-1 && dx > 0 {
				hit = EdgeRight
				overDX = macClampOvershoot(int(math.Round(float64(dx))))
			} else if HasLeaveEdge(mask, EdgeUp) && iy <= b.Y && dy < 0 {
				hit = EdgeUp
				overDY = macClampOvershoot(int(math.Round(float64(dy))))
			} else if HasLeaveEdge(mask, EdgeDown) && iy >= b.Y+b.H-1 && dy > 0 {
				hit = EdgeDown
				overDY = macClampOvershoot(int(math.Round(float64(dy))))
			}
			if hit != EdgeNone {
				m.cooldownEnd.Store(time.Now().UnixMilli() + macEdgeHitCooldownMs)
				m.emit(CaptureEvent{
					Kind:        CaptureEdgeHit,
					Edge:        hit,
					NormPos:     b.EdgeNormPos(hit, ix, iy),
					OvershootDX: overDX,
					OvershootDY: overDY,
				})
			}
		}
		return
	}
	switch kind {
	case 0:
		m.mu.Lock()
		m.remX += float64(dx)
		m.remY += float64(dy)
		ex := int(math.Trunc(m.remX))
		ey := int(math.Trunc(m.remY))
		m.remX -= float64(ex)
		m.remY -= float64(ey)
		m.mu.Unlock()
		cdx := ClampInt16(ex)
		cdy := ClampInt16(ey)
		if cdx != 0 || cdy != 0 {
			m.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseMoveRel, DX: cdx, DY: cdy}})
		}
	case 1:
		m.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseButton, Button: uint8(button), Down: down != 0}})
	case 2:
		// Discrete line-based scroll wheel: 120 units per notch.
		sdx := ClampInt16(int(math.Round(float64(-dx) * 120)))
		sdy := ClampInt16(int(math.Round(float64(dy) * 120)))
		if sdx != 0 || sdy != 0 {
			m.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseWheel, DX: sdx, DY: sdy}})
		}
	case 3:
		// Continuous trackpad pixel scroll: scale softly and suppress zero-delta gesture events.
		sdx := ClampInt16(int(math.Round(float64(-dx) * 4)))
		sdy := ClampInt16(int(math.Round(float64(dy) * 4)))
		if sdx != 0 || sdy != 0 {
			m.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputMouseWheel, DX: sdx, DY: sdy}})
		}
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
			m.lShiftDown = f&macFlagShift != 0
		}
		isDown = m.lShiftDown
	case KeyRightShift:
		if hasDev {
			m.rShiftDown = f&macDevRShiftMask != 0
		} else {
			m.rShiftDown = f&macFlagShift != 0
		}
		isDown = m.rShiftDown
	case KeyLeftCtrl:
		if hasDev {
			m.lCtrlDown = f&macDevLCtrlMask != 0
		} else {
			m.lCtrlDown = f&macFlagControl != 0
		}
		isDown = m.lCtrlDown
	case KeyRightCtrl:
		if hasDev {
			m.rCtrlDown = f&macDevRCtrlMask != 0
		} else {
			m.rCtrlDown = f&macFlagControl != 0
		}
		isDown = m.rCtrlDown
	case KeyLeftAlt:
		if hasDev {
			m.lAltDown = f&macDevLAltMask != 0
		} else {
			m.lAltDown = f&macFlagAlternate != 0
		}
		isDown = m.lAltDown
	case KeyRightAlt:
		if hasDev {
			m.rAltDown = f&macDevRAltMask != 0
		} else {
			m.rAltDown = f&macFlagAlternate != 0
		}
		isDown = m.rAltDown
	case KeyLeftMeta:
		if hasDev {
			m.lMetaDown = f&macDevLCmdMask != 0
		} else {
			m.lMetaDown = f&macFlagCommand != 0
		}
		isDown = m.lMetaDown
	case KeyRightMeta:
		if hasDev {
			m.rMetaDown = f&macDevRCmdMask != 0
		} else {
			m.rMetaDown = f&macFlagCommand != 0
		}
		isDown = m.rMetaDown
	case KeyCapsLock:
		m.capsLockDown = f&macFlagAlphaShift != 0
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
func goMacKeyEvent(keycode, down C.int, flags C.uint64_t) C.int {
	m := activeMacCap.Load()
	if m == nil {
		return 0
	}
	canon := MacKeyToCanonical(uint16(keycode))
	isDown := down != 0
	f := uint64(flags)

	m.mu.Lock()
	ctrl := m.lCtrlDown || m.rCtrlDown || (f&macFlagControl != 0)
	alt := m.lAltDown || m.rAltDown || (f&macFlagAlternate != 0)
	shift := m.lShiftDown || m.rShiftDown || (f&macFlagShift != 0)
	m.mu.Unlock()

	remote := m.remoteActive.Load()

	if isDown && remote && (canon == KeyScrollLock || (canon == KeyEsc && ctrl && alt && shift)) {
		m.emit(CaptureEvent{Kind: CaptureEscape})
		return 1
	}
	if isDown && !remote && ctrl && alt && !shift {
		switch canon {
		case KeyLeft:
			m.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeLeft})
			return 1
		case KeyRight:
			m.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeRight})
			return 1
		case KeyUp:
			m.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeUp})
			return 1
		case KeyDown:
			m.emit(CaptureEvent{Kind: CaptureSwitchDir, Edge: EdgeDown})
			return 1
		}
	}
	if remote && canon != KeyReserved {
		m.emit(CaptureEvent{Kind: CaptureInput, Input: InputEvent{Type: InputKey, Code: canon, Down: isDown}})
		return 1
	}
	return 0
}
