//go:build linux

package kvm

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const (
	iocNone  = 0
	iocWrite = 1
	iocRead  = 2

	evSyn = 0x00
	evKey = 0x01
	evRel = 0x02
	evAbs = 0x03

	synReport = 0

	relX      = 0x00
	relY      = 0x01
	relHWheel = 0x06
	relWheel  = 0x08

	absX            = 0x00
	absY            = 0x01
	absMTSlot       = 0x2f
	absMTPositionX  = 0x35
	absMTPositionY  = 0x36
	absMTTrackingID = 0x39

	btnLeft          = 0x110
	btnRight         = 0x111
	btnMiddle        = 0x112
	btnSide          = 0x113
	btnExtra         = 0x114
	btnToolFinger    = 0x145
	btnTouch         = 0x14a
	btnToolDoubleTap = 0x14d
	btnToolTripleTap = 0x14e

	inputPropButtonPad = 0x02

	busVirtual          = 0x06
	uinputNamePrefix    = "dflink-virtual-"
	uinputKbdMouseName  = "dflink-virtual-kbdmouse"
	uinputAbsName       = "dflink-virtual-abs"
	uinputMasterAbsName = uinputNamePrefix + "master-abs"
)

func ioc(dir, typ, nr, size uintptr) uintptr {
	return (dir << 30) | (size << 16) | (typ << 8) | nr
}

func iow(typ, nr, size uintptr) uintptr { return ioc(iocWrite, typ, nr, size) }
func ior(typ, nr, size uintptr) uintptr { return ioc(iocRead, typ, nr, size) }
func io_(typ, nr uintptr) uintptr       { return ioc(iocNone, typ, nr, 0) }

var (
	uiDevCreate  = io_('U', 1)
	uiDevDestroy = io_('U', 2)
	uiDevSetup   = iow('U', 3, unsafe.Sizeof(uinputSetup{}))
	uiAbsSetup   = iow('U', 4, unsafe.Sizeof(uinputAbsSetup{}))
	uiSetEvBit   = iow('U', 100, 4)
	uiSetKeyBit  = iow('U', 101, 4)
	uiSetRelBit  = iow('U', 102, 4)
	uiSetAbsBit  = iow('U', 103, 4)

	evIocGrab = iow('E', 0x90, 4)
)

func evIocGName(size uintptr) uintptr {
	return ior('E', 0x06, size)
}

func evIocGProp(size uintptr) uintptr {
	return ior('E', 0x09, size)
}

func evIocGBit(ev uintptr, size uintptr) uintptr {
	return ior('E', 0x20+ev, size)
}

func evIocGAbs(abs uintptr) uintptr {
	return ior('E', 0x40+abs, unsafe.Sizeof(inputAbsInfo{}))
}

type inputID struct {
	BusType uint16
	Vendor  uint16
	Product uint16
	Version uint16
}

type uinputSetup struct {
	ID           inputID
	Name         [80]byte
	FFEffectsMax uint32
}

type inputAbsInfo struct {
	Value      int32
	Minimum    int32
	Maximum    int32
	Fuzz       int32
	Flat       int32
	Resolution int32
}

type uinputAbsSetup struct {
	Code    uint16
	_       uint16
	AbsInfo inputAbsInfo
}

type linuxInputEvent struct {
	Time  syscall.Timeval
	Type  uint16
	Code  uint16
	Value int32
}

func ioctlPtr(fd uintptr, req uintptr, arg unsafe.Pointer) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg))
	if errno != 0 {
		return errno
	}
	return nil
}

func ioctlVal(fd uintptr, req uintptr, val uintptr) error {
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, fd, req, val)
	if errno != 0 {
		return errno
	}
	return nil
}

// openUInputDevices creates two separate virtual devices so libinput/Wayland/Xorg
// classifies relative mouse/keyboard and absolute pointer cleanly without mixing EV_REL+EV_ABS.
func openUInputDevices() (kbdMouse *os.File, absDev *os.File, err error) {
	km, err := os.OpenFile("/dev/uinput", os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /dev/uinput failed (configure udev rule with TAG+=\"uaccess\" / GROUP=\"input\" & trigger udevadm): %w", err)
	}
	fd := km.Fd()
	for _, ev := range []uintptr{evSyn, evKey, evRel} {
		if err := ioctlVal(fd, uiSetEvBit, ev); err != nil {
			_ = km.Close()
			return nil, nil, fmt.Errorf("UI_SET_EVBIT(%d): %w", ev, err)
		}
	}
	for code := uintptr(1); code <= 248; code++ {
		if err := ioctlVal(fd, uiSetKeyBit, code); err != nil {
			_ = km.Close()
			return nil, nil, fmt.Errorf("UI_SET_KEYBIT(%d): %w", code, err)
		}
	}
	for _, btn := range []uintptr{btnLeft, btnRight, btnMiddle, btnSide, btnExtra} {
		if err := ioctlVal(fd, uiSetKeyBit, btn); err != nil {
			_ = km.Close()
			return nil, nil, fmt.Errorf("UI_SET_KEYBIT(btn %d): %w", btn, err)
		}
	}
	for _, rel := range []uintptr{relX, relY, relWheel, relHWheel} {
		if err := ioctlVal(fd, uiSetRelBit, rel); err != nil {
			_ = km.Close()
			return nil, nil, fmt.Errorf("UI_SET_RELBIT(%d): %w", rel, err)
		}
	}
	var kmSetup uinputSetup
	kmSetup.ID = inputID{BusType: busVirtual, Vendor: 0x1D6B, Product: 0xDF01, Version: 1}
	copy(kmSetup.Name[:], uinputKbdMouseName)
	if err := ioctlPtr(fd, uiDevSetup, unsafe.Pointer(&kmSetup)); err != nil {
		_ = km.Close()
		return nil, nil, fmt.Errorf("UI_DEV_SETUP(kbdmouse): %w", err)
	}
	if err := ioctlVal(fd, uiDevCreate, 0); err != nil {
		_ = km.Close()
		return nil, nil, fmt.Errorf("UI_DEV_CREATE(kbdmouse): %w", err)
	}

	ad, err := createUinputAbsDevice(uinputAbsName)
	if err != nil {
		_ = ioctlVal(km.Fd(), uiDevDestroy, 0)
		_ = km.Close()
		return nil, nil, err
	}

	// Brief settle allows udev/libinput to probe newly created devices.
	time.Sleep(50 * time.Millisecond)
	return km, ad, nil
}

func createUinputAbsDevice(name string) (*os.File, error) {
	ad, err := os.OpenFile("/dev/uinput", os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open /dev/uinput (abs): %w", err)
	}
	afd := ad.Fd()
	for _, ev := range []uintptr{evSyn, evKey, evAbs} {
		if err := ioctlVal(afd, uiSetEvBit, ev); err != nil {
			_ = ad.Close()
			return nil, fmt.Errorf("UI_SET_EVBIT(abs %d): %w", ev, err)
		}
	}
	if err := ioctlVal(afd, uiSetKeyBit, btnLeft); err != nil {
		_ = ad.Close()
		return nil, fmt.Errorf("UI_SET_KEYBIT(abs btnLeft): %w", err)
	}
	for _, abs := range []uintptr{absX, absY} {
		if err := ioctlVal(afd, uiSetAbsBit, abs); err != nil {
			_ = ad.Close()
			return nil, fmt.Errorf("UI_SET_ABSBIT(%d): %w", abs, err)
		}
		setup := uinputAbsSetup{
			Code:    uint16(abs),
			AbsInfo: inputAbsInfo{Minimum: 0, Maximum: 65535},
		}
		if err := ioctlPtr(afd, uiAbsSetup, unsafe.Pointer(&setup)); err != nil {
			_ = ad.Close()
			return nil, fmt.Errorf("UI_ABS_SETUP(%d): %w", abs, err)
		}
	}
	var absSetup uinputSetup
	absSetup.ID = inputID{BusType: busVirtual, Vendor: 0x1D6B, Product: 0xDF02, Version: 1}
	copy(absSetup.Name[:], name)
	if err := ioctlPtr(afd, uiDevSetup, unsafe.Pointer(&absSetup)); err != nil {
		_ = ad.Close()
		return nil, fmt.Errorf("UI_DEV_SETUP(abs): %w", err)
	}
	if err := ioctlVal(afd, uiDevCreate, 0); err != nil {
		_ = ad.Close()
		return nil, fmt.Errorf("UI_DEV_CREATE(abs): %w", err)
	}
	return ad, nil
}

func linuxAbsCoordsForPoint(x, y int, b Rect) (ax, ay int32) {
	if b.W <= 1 || b.H <= 1 {
		return 0, 0
	}
	cx, cy := b.ClampPoint(x, y)
	ax = int32(float64(cx-b.X) / float64(b.W-1) * 65535.0)
	ay = int32(float64(cy-b.Y) / float64(b.H-1) * 65535.0)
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
	return ax, ay
}

func emitLinuxAbsMove(f *os.File, ax, ay int32) error {
	if f == nil {
		return nil
	}
	if err := emitLinuxEvent(f, evAbs, absX, ax); err != nil {
		return err
	}
	if err := emitLinuxEvent(f, evAbs, absY, ay); err != nil {
		return err
	}
	return emitLinuxSyn(f)
}

func emitLinuxEvent(f *os.File, typ, code uint16, value int32) error {
	ev := linuxInputEvent{Type: typ, Code: code, Value: value}
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&ev)), unsafe.Sizeof(ev))
	_, err := f.Write(buf)
	return err
}

func emitLinuxSyn(f *os.File) error {
	return emitLinuxEvent(f, evSyn, synReport, 0)
}

var (
	linuxScaleCacheMu sync.Mutex
	linuxScaleVal     float64
	linuxScaleAt      time.Time
)

func isLinuxWaylandSession() bool {
	if strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")) != "" {
		return true
	}
	return detectLinuxSessionEnv().waylandDisplay != ""
}

func detectXrandrScreenRect() (Rect, bool) {
	if os.Getenv("DISPLAY") == "" {
		return Rect{}, false
	}
	xr, err := exec.LookPath("xrandr")
	if err != nil {
		return Rect{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	out, oerr := exec.CommandContext(ctx, xr, "--current").Output()
	cancel()
	if oerr != nil {
		return Rect{}, false
	}
	return parseXrandrCurrent(string(out))
}

func detectDRMScreenRect() (Rect, bool) {
	entries, err := os.ReadDir("/sys/class/drm")
	if err != nil {
		return Rect{}, false
	}
	totalW, maxH := 0, 0
	for _, e := range entries {
		if !strings.Contains(e.Name(), "-") {
			continue
		}
		statusBytes, err := os.ReadFile("/sys/class/drm/" + e.Name() + "/status")
		if err != nil || strings.TrimSpace(string(statusBytes)) != "connected" {
			continue
		}
		modesBytes, err := os.ReadFile("/sys/class/drm/" + e.Name() + "/modes")
		if err != nil {
			continue
		}
		first := strings.TrimSpace(strings.Split(string(modesBytes), "\n")[0])
		if w, h, ok := parseWxH(first); ok {
			totalW += w
			if h > maxH {
				maxH = h
			}
		}
	}
	if totalW > 0 && maxH > 0 {
		return Rect{X: 0, Y: 0, W: totalW, H: maxH}, true
	}
	return Rect{}, false
}

func detectLinuxScreenRect(cfgW, cfgH int) Rect {
	if cfgW > 0 && cfgH > 0 {
		return Rect{X: 0, Y: 0, W: cfgW, H: cfgH}
	}
	if !isLinuxWaylandSession() && os.Getenv("DISPLAY") != "" {
		if r, ok := detectXrandrScreenRect(); ok {
			return r
		}
		if r, ok := detectDRMScreenRect(); ok {
			return r
		}
	} else {
		// On Wayland / system services, prefer DRM physical modes over XWayland's 2x logical view.
		if r, ok := detectDRMScreenRect(); ok {
			return r
		}
		if r, ok := detectXrandrScreenRect(); ok {
			return r
		}
	}
	return Rect{X: 0, Y: 0, W: 1920, H: 1080}
}

func parseXrandrCurrent(out string) (Rect, bool) {
	idx := strings.Index(out, "current ")
	if idx < 0 {
		return Rect{}, false
	}
	rest := out[idx+len("current "):]
	if nl := strings.IndexByte(rest, '\n'); nl >= 0 {
		rest = rest[:nl]
	}
	if comma := strings.IndexByte(rest, ','); comma >= 0 {
		rest = rest[:comma]
	}
	w, h, ok := parseWxH(strings.TrimSpace(rest))
	if !ok {
		return Rect{}, false
	}
	return Rect{X: 0, Y: 0, W: w, H: h}, true
}

func detectLinuxCoordScale() float64 {
	linuxScaleCacheMu.Lock()
	if !linuxScaleAt.IsZero() && time.Since(linuxScaleAt) < 5*time.Second && linuxScaleVal > 0 {
		v := linuxScaleVal
		linuxScaleCacheMu.Unlock()
		return v
	}
	linuxScaleCacheMu.Unlock()

	v := detectLinuxCoordScaleUncached()
	linuxScaleCacheMu.Lock()
	linuxScaleVal = v
	linuxScaleAt = time.Now()
	linuxScaleCacheMu.Unlock()
	return v
}

func detectLinuxCoordScaleUncached() float64 {
	for _, key := range []string{"GDK_SCALE", "QT_SCALE_FACTOR"} {
		if raw := strings.TrimSpace(os.Getenv(key)); raw != "" {
			if v, err := strconv.ParseFloat(raw, 64); err == nil && v > 0 {
				return ClampFloat(v, 0.5, 4.0)
			}
		}
	}
	if gdbus, err := exec.LookPath("gdbus"); err == nil {
		sess := detectLinuxSessionEnv()
		busAddr := strings.TrimSpace(os.Getenv("DBUS_SESSION_BUS_ADDRESS"))
		if busAddr == "" && sess.runtimeDir != "" {
			sock := filepath.Join(sess.runtimeDir, "bus")
			if isLiveUnixSocket(sock) {
				busAddr = "unix:path=" + sock
			}
		}
		if busAddr != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			cmd := exec.CommandContext(ctx, gdbus, "call", "--session",
				"--dest", "org.gnome.Mutter.DisplayConfig",
				"--object-path", "/org/gnome/Mutter/DisplayConfig",
				"--method", "org.gnome.Mutter.DisplayConfig.GetCurrentState")
			cmd.Env = mergeEnv(os.Environ(), map[string]string{"DBUS_SESSION_BUS_ADDRESS": busAddr})
			out, oerr := cmd.Output()
			cancel()
			if oerr == nil {
				if v, ok := parseMutterDisplayScale(string(out)); ok {
					return v
				}
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if data, rerr := os.ReadFile(filepath.Join(home, ".config", "monitors.xml")); rerr == nil {
			if v, ok := parseMonitorsXMLScale(data); ok {
				return v
			}
		}
		if data, rerr := os.ReadFile(filepath.Join(home, ".config", "kdeglobals")); rerr == nil {
			if v, ok := parseKDEGlobalsScale(data); ok {
				return v
			}
		}
	}
	if os.Getenv("DISPLAY") != "" {
		if xrdb, err := exec.LookPath("xrdb"); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			out, oerr := exec.CommandContext(ctx, xrdb, "-query").Output()
			cancel()
			if oerr == nil {
				if v, ok := parseXftDPIScale(string(out)); ok {
					return v
				}
			}
		}
	}
	return 1.0
}

func parseWxH(s string) (int, int, bool) {
	parts := strings.Split(s, "x")
	if len(parts) != 2 {
		return 0, 0, false
	}
	w, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	h, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

func buttonToLinuxCode(btn uint8) uint16 {
	switch btn {
	case ButtonLeft:
		return btnLeft
	case ButtonRight:
		return btnRight
	case ButtonMiddle:
		return btnMiddle
	case ButtonX1:
		return btnSide
	case ButtonX2:
		return btnExtra
	default:
		return 0
	}
}

func linuxCodeToButton(code uint16) uint8 {
	switch code {
	case btnLeft:
		return ButtonLeft
	case btnRight:
		return ButtonRight
	case btnMiddle:
		return ButtonMiddle
	case btnSide:
		return ButtonX1
	case btnExtra:
		return ButtonX2
	default:
		return 0
	}
}
