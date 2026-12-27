//go:build windows

package kvm

import (
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

var (
	modUser32   = syscall.NewLazyDLL("user32.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")
	modGdi32    = syscall.NewLazyDLL("gdi32.dll")
	modAdvapi32 = syscall.NewLazyDLL("advapi32.dll")
	modShell32  = syscall.NewLazyDLL("shell32.dll")
	modWtsapi32 = syscall.NewLazyDLL("wtsapi32.dll")

	procSetProcessDpiAwarenessContext = modUser32.NewProc("SetProcessDpiAwarenessContext")
	procSetProcessDPIAware            = modUser32.NewProc("SetProcessDPIAware")
	procGetDpiForSystem               = modUser32.NewProc("GetDpiForSystem")
	procGetDC                         = modUser32.NewProc("GetDC")
	procReleaseDC                     = modUser32.NewProc("ReleaseDC")
	procGetSystemMetrics              = modUser32.NewProc("GetSystemMetrics")
	procEnumDisplayMonitors           = modUser32.NewProc("EnumDisplayMonitors")
	procSetWindowsHookExW             = modUser32.NewProc("SetWindowsHookExW")
	procUnhookWindowsHookEx           = modUser32.NewProc("UnhookWindowsHookEx")
	procCallNextHookEx                = modUser32.NewProc("CallNextHookEx")
	procGetMessageW                   = modUser32.NewProc("GetMessageW")
	procTranslateMessage              = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW              = modUser32.NewProc("DispatchMessageW")
	procPostMessageW                  = modUser32.NewProc("PostMessageW")
	procPostThreadMessageW            = modUser32.NewProc("PostThreadMessageW")
	procSendMessageTimeoutW           = modUser32.NewProc("SendMessageTimeoutW")
	procGetCursorPos                  = modUser32.NewProc("GetCursorPos")
	procSetCursorPos                  = modUser32.NewProc("SetCursorPos")
	procGetCursorInfo                 = modUser32.NewProc("GetCursorInfo")
	procSetCursor                     = modUser32.NewProc("SetCursor")
	procCreateCursor                  = modUser32.NewProc("CreateCursor")
	procDestroyCursor                 = modUser32.NewProc("DestroyCursor")
	procSetWindowPos                  = modUser32.NewProc("SetWindowPos")
	procShowWindow                    = modUser32.NewProc("ShowWindow")
	procSetLayeredWindowAttributes    = modUser32.NewProc("SetLayeredWindowAttributes")
	procSendInput                     = modUser32.NewProc("SendInput")
	procGetAsyncKeyState              = modUser32.NewProc("GetAsyncKeyState")
	procRegisterClassExW              = modUser32.NewProc("RegisterClassExW")
	procCreateWindowExW               = modUser32.NewProc("CreateWindowExW")
	procDestroyWindow                 = modUser32.NewProc("DestroyWindow")
	procDefWindowProcW                = modUser32.NewProc("DefWindowProcW")
	procRegisterRawInputDevices       = modUser32.NewProc("RegisterRawInputDevices")
	procGetRawInputData               = modUser32.NewProc("GetRawInputData")
	procGetClipCursor                 = modUser32.NewProc("GetClipCursor")
	procClipCursor                    = modUser32.NewProc("ClipCursor")
	procGetForegroundWindow           = modUser32.NewProc("GetForegroundWindow")
	procGetWindowThreadProcessId      = modUser32.NewProc("GetWindowThreadProcessId")
	procOpenInputDesktop              = modUser32.NewProc("OpenInputDesktop")
	procGetThreadDesktop              = modUser32.NewProc("GetThreadDesktop")
	procSetThreadDesktop              = modUser32.NewProc("SetThreadDesktop")
	procCloseDesktop                  = modUser32.NewProc("CloseDesktop")
	procGetUserObjectInformationW     = modUser32.NewProc("GetUserObjectInformationW")
	procSystemParametersInfoW         = modUser32.NewProc("SystemParametersInfoW")
	procOpenClipboard                 = modUser32.NewProc("OpenClipboard")
	procCloseClipboard                = modUser32.NewProc("CloseClipboard")
	procEmptyClipboard                = modUser32.NewProc("EmptyClipboard")
	procGetClipboardData              = modUser32.NewProc("GetClipboardData")
	procSetClipboardData              = modUser32.NewProc("SetClipboardData")
	procGetClipboardSequenceNumber    = modUser32.NewProc("GetClipboardSequenceNumber")
	procIsClipboardFormatAvailable    = modUser32.NewProc("IsClipboardFormatAvailable")
	procRegisterClipboardFormatW      = modUser32.NewProc("RegisterClipboardFormatW")

	procGetCurrentThreadId          = modKernel32.NewProc("GetCurrentThreadId")
	procGetCurrentProcess           = modKernel32.NewProc("GetCurrentProcess")
	procOpenProcess                 = modKernel32.NewProc("OpenProcess")
	procCloseHandle                 = modKernel32.NewProc("CloseHandle")
	procGetModuleHandleW            = modKernel32.NewProc("GetModuleHandleW")
	procGlobalAlloc                 = modKernel32.NewProc("GlobalAlloc")
	procGlobalLock                  = modKernel32.NewProc("GlobalLock")
	procGlobalUnlock                = modKernel32.NewProc("GlobalUnlock")
	procGlobalFree                  = modKernel32.NewProc("GlobalFree")
	procGlobalSize                  = modKernel32.NewProc("GlobalSize")
	procRtlMoveMemory               = modKernel32.NewProc("RtlMoveMemory")
	procWTSGetActiveConsoleSessionI = modKernel32.NewProc("WTSGetActiveConsoleSessionId")
	procWaitForSingleObject         = modKernel32.NewProc("WaitForSingleObject")
	procTerminateProcess            = modKernel32.NewProc("TerminateProcess")

	procOpenProcessToken      = modAdvapi32.NewProc("OpenProcessToken")
	procGetTokenInformation   = modAdvapi32.NewProc("GetTokenInformation")
	procIsWellKnownSid        = modAdvapi32.NewProc("IsWellKnownSid")
	procLookupPrivilegeValueW = modAdvapi32.NewProc("LookupPrivilegeValueW")
	procAdjustTokenPrivileges = modAdvapi32.NewProc("AdjustTokenPrivileges")
	procDuplicateTokenEx      = modAdvapi32.NewProc("DuplicateTokenEx")
	procCreateProcessAsUserW  = modAdvapi32.NewProc("CreateProcessAsUserW")

	procDragQueryFileW    = modShell32.NewProc("DragQueryFileW")
	procILCreateFromPathW = modShell32.NewProc("ILCreateFromPathW")
	procILGetSize         = modShell32.NewProc("ILGetSize")
	procILFree            = modShell32.NewProc("ILFree")
	procWTSQueryUserToken = modWtsapi32.NewProc("WTSQueryUserToken")
	procOpenDesktopW      = modUser32.NewProc("OpenDesktopW")

	procGetDeviceCaps = modGdi32.NewProc("GetDeviceCaps")

	dpiOnce sync.Once
)

const (
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79
	smCXScreen        = 0
	smCYScreen        = 1
	smCXCursor        = 13
	smCYCursor        = 14

	wsPopup        = 0x80000000
	wsExTopMost    = 0x00000008
	wsExToolWindow = 0x00000080
	wsExLayered    = 0x00080000
	wsExNoActivate = 0x08000000
	hwndTopMost    = ^uintptr(0)
	swpNoSize      = 0x0001
	swpNoMove      = 0x0002
	swpNoZOrder    = 0x0004
	swpNoActivate  = 0x0010
	swpShowWindow  = 0x0040
	swpHideWindow  = 0x0080
	swHide         = 0
	lwaAlpha       = 0x00000002
	htClient       = 1
	maNoActivate   = 3
	cursorShowing  = 0x00000001

	whKeyboardLL = 13
	whMouseLL    = 14

	wmQuit                = 0x0012
	wmSetCursor           = 0x0020
	wmMouseActivate       = 0x0021
	wmNcHitTest           = 0x0084
	wmInput               = 0x00FF
	wmAppRunClipTask      = 0x8001
	wmAppSetCursorOverlay = 0x8002
	smtoAbortIfHung  = 0x0002
	wmKeyDown        = 0x0100
	wmKeyUp          = 0x0101
	wmSysKeyDown     = 0x0104
	wmSysKeyUp       = 0x0105
	wmMouseMove      = 0x0200
	wmLButtonDown    = 0x0201
	wmLButtonUp      = 0x0202
	wmRButtonDown    = 0x0204
	wmRButtonUp      = 0x0205
	wmMButtonDown    = 0x0207
	wmMButtonUp      = 0x0208
	wmMouseWheel     = 0x020A
	wmXButtonDown    = 0x020B
	wmXButtonUp      = 0x020C
	wmMouseHWheel    = 0x020E

	llkhfExtended = 0x01
	llkhfInjected = 0x10
	llmhfInjected = 0x01

	inputMouse    = 0
	inputKeyboard = 1

	mouseEventFMove        = 0x0001
	mouseEventFLeftDown    = 0x0002
	mouseEventFLeftUp      = 0x0004
	mouseEventFRightDown   = 0x0008
	mouseEventFRightUp     = 0x0010
	mouseEventFMiddleDown  = 0x0020
	mouseEventFMiddleUp    = 0x0040
	mouseEventFXDown       = 0x0080
	mouseEventFXUp         = 0x0100
	mouseEventFWheel       = 0x0800
	mouseEventFHWheel      = 0x1000
	mouseEventFVirtualDesk = 0x4000
	mouseEventFAbsolute    = 0x8000

	logPixelsX = 88

	keyEventFExtendedKey = 0x0001
	keyEventFKeyUp       = 0x0002
	keyEventFScanCode    = 0x0008

	xbutton1 = 0x0001
	xbutton2 = 0x0002

	vkShift   = 0x10
	vkControl = 0x11
	vkMenu    = 0x12

	cfUnicodeText  = 13
	cfHDrop        = 15
	gmemMoveable   = 0x0002
	gmemZeroInit   = 0x0040
	dropEffectCopy = 1

	dpiAwarenessContextPerMonitorAwareV2 = ^uintptr(3)

	hwndMessage = ^uintptr(2) // HWND_MESSAGE = (HWND)-3

	ridInput             = 0x10000003
	rimTypeMouse         = 0
	ridevRemove          = 0x00000001
	ridevInputSink       = 0x00000100
	hidUsagePageGeneric  = 0x01
	hidUsageGenericMouse = 0x02
	mouseMoveAbsolute    = 0x01
	spiGetMouseSpeed     = 0x0070

	tokenQuery              = 0x0008
	tokenUserClass          = 1
	tokenElevationClass     = 20
	winLocalSystemSid       = 22
	uoiName                 = 2
	desktopAccessAll        = 0x01FF
	maximumAllowed          = 0x02000000
	processQueryLimitedInfo = 0x1000
	errAccessDenied         = syscall.Errno(5)
)

type winRect struct {
	Left   int32
	Top    int32
	Right  int32
	Bottom int32
}

type winWndClassExW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     uintptr
	HIcon         uintptr
	HCursor       uintptr
	HbrBackground uintptr
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       uintptr
}

type winRawInputDevice struct {
	UsagePage uint16
	Usage     uint16
	Flags     uint32
	Target    uintptr
}

type winRawInputHeader struct {
	Type   uint32
	Size   uint32
	Device uintptr
	WParam uintptr
}

type winRawMouse struct {
	Flags            uint16
	_                uint16
	ButtonFlags      uint16
	ButtonData       uint16
	RawButtons       uint32
	LastX            int32
	LastY            int32
	ExtraInformation uint32
}

type winRawInputMouse struct {
	Header winRawInputHeader
	Mouse  winRawMouse
}

type winPoint struct {
	X int32
	Y int32
}

type winCursorInfo struct {
	CbSize      uint32
	Flags       uint32
	HCursor     uintptr
	PtScreenPos winPoint
}

type winMsg struct {
	HWnd    uintptr
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      winPoint
}

type winMSLLHookStruct struct {
	Pt          winPoint
	MouseData   uint32
	Flags       uint32
	Time        uint32
	DwExtraInfo uintptr
}

type winKBDLLHookStruct struct {
	VKCode      uint32
	ScanCode    uint32
	Flags       uint32
	Time        uint32
	DwExtraInfo uintptr
}

func initDPIAwareness() {
	dpiOnce.Do(func() {
		if err := procSetProcessDpiAwarenessContext.Find(); err == nil {
			r, _, _ := procSetProcessDpiAwarenessContext.Call(dpiAwarenessContextPerMonitorAwareV2)
			if r != 0 {
				return
			}
		}
		if err := procSetProcessDPIAware.Find(); err == nil {
			_, _, _ = procSetProcessDPIAware.Call()
		}
	})
}

var (
	winEnumMonOnce sync.Once
	winEnumMonCB   uintptr
	winEnumMonMu   sync.Mutex
	winEnumMonAcc  []Rect
)

func winEnumMonitorProc(_ uintptr, _ uintptr, lprcMonitor uintptr, _ uintptr) uintptr {
	if lprcMonitor != 0 {
		var rc winRect
		_, _, _ = procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&rc)), lprcMonitor, unsafe.Sizeof(rc))
		w := int(rc.Right - rc.Left)
		h := int(rc.Bottom - rc.Top)
		if w > 0 && h > 0 {
			winEnumMonAcc = append(winEnumMonAcc, Rect{
				X: int(rc.Left),
				Y: int(rc.Top),
				W: w,
				H: h,
			})
		}
	}
	return 1
}

// GetMonitorRects returns the bounding rectangle of every active display monitor.
func GetMonitorRects() []Rect {
	initDPIAwareness()
	winEnumMonOnce.Do(func() {
		winEnumMonCB = syscall.NewCallback(winEnumMonitorProc)
	})
	winEnumMonMu.Lock()
	winEnumMonAcc = winEnumMonAcc[:0]
	_, _, _ = procEnumDisplayMonitors.Call(0, 0, winEnumMonCB, 0)
	out := make([]Rect, len(winEnumMonAcc))
	copy(out, winEnumMonAcc)
	winEnumMonMu.Unlock()
	if len(out) == 0 {
		return []Rect{GetVirtualScreenRect()}
	}
	return out
}

// GetVirtualScreenRect returns the full Windows virtual desktop bounding rectangle.
func GetVirtualScreenRect() Rect {
	initDPIAwareness()
	x, _, _ := procGetSystemMetrics.Call(smXVirtualScreen)
	y, _, _ := procGetSystemMetrics.Call(smYVirtualScreen)
	w, _, _ := procGetSystemMetrics.Call(smCXVirtualScreen)
	h, _, _ := procGetSystemMetrics.Call(smCYVirtualScreen)
	if int(int32(w)) <= 0 || int(int32(h)) <= 0 {
		return GetPrimaryMonitorRect()
	}
	return Rect{X: int(int32(x)), Y: int(int32(y)), W: int(int32(w)), H: int(int32(h))}
}

// GetPrimaryMonitorRect returns the primary monitor rectangle (guaranteed valid interior anchor).
func GetPrimaryMonitorRect() Rect {
	initDPIAwareness()
	w, _, _ := procGetSystemMetrics.Call(smCXScreen)
	h, _, _ := procGetSystemMetrics.Call(smCYScreen)
	return Rect{X: 0, Y: 0, W: int(int32(w)), H: int(int32(h))}
}

func winGetCursorPos() (int, int, bool) {
	var pt winPoint
	r, _, _ := procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	return int(pt.X), int(pt.Y), r != 0
}

func winGetCursorInfo() (flags uint32, hCursor uintptr, ok bool) {
	ci := winCursorInfo{CbSize: uint32(unsafe.Sizeof(winCursorInfo{}))}
	r, _, _ := procGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci)))
	if r == 0 {
		return 0, 0, false
	}
	return ci.Flags, ci.HCursor, true
}

func winCreateBlankCursor(hInst uintptr) uintptr {
	wRaw, _, _ := procGetSystemMetrics.Call(smCXCursor)
	hRaw, _, _ := procGetSystemMetrics.Call(smCYCursor)
	w, h := int(int32(wRaw)), int(int32(hRaw))
	if w <= 0 || w > 128 {
		w = 32
	}
	if h <= 0 || h > 128 {
		h = 32
	}
	planeSize := ((w + 7) / 8) * h
	andPlane := make([]byte, planeSize)
	for i := range andPlane {
		andPlane[i] = 0xFF
	}
	xorPlane := make([]byte, planeSize)
	hc, _, _ := procCreateCursor.Call(
		hInst,
		0, 0,
		uintptr(w), uintptr(h),
		uintptr(unsafe.Pointer(&andPlane[0])),
		uintptr(unsafe.Pointer(&xorPlane[0])),
	)
	return hc
}

func winDestroyCursor(hCursor uintptr) {
	if hCursor != 0 {
		_, _, _ = procDestroyCursor.Call(hCursor)
	}
}

func winSetCursorPos(x, y int) bool {
	r, _, _ := procSetCursorPos.Call(uintptr(int32(x)), uintptr(int32(y)))
	return r != 0
}

func winClearClipCursor() {
	_, _, _ = procClipCursor.Call(0)
}

func winIsCurrentProcessElevated() bool {
	proc, _, _ := procGetCurrentProcess.Call()
	var tok uintptr
	r, _, _ := procOpenProcessToken.Call(proc, tokenQuery, uintptr(unsafe.Pointer(&tok)))
	if r == 0 || tok == 0 {
		return false
	}
	defer func() { _, _, _ = procCloseHandle.Call(tok) }()
	var elev uint32
	var retLen uint32
	r, _, _ = procGetTokenInformation.Call(
		tok,
		tokenElevationClass,
		uintptr(unsafe.Pointer(&elev)),
		4,
		uintptr(unsafe.Pointer(&retLen)),
	)
	return r != 0 && elev != 0
}

func winIsCurrentProcessSystem() bool {
	proc, _, _ := procGetCurrentProcess.Call()
	var tok uintptr
	r, _, _ := procOpenProcessToken.Call(proc, tokenQuery, uintptr(unsafe.Pointer(&tok)))
	if r == 0 || tok == 0 {
		return false
	}
	defer func() { _, _, _ = procCloseHandle.Call(tok) }()
	var buf [256]byte
	var retLen uint32
	r, _, _ = procGetTokenInformation.Call(
		tok,
		tokenUserClass,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		uintptr(unsafe.Pointer(&retLen)),
	)
	if r == 0 || retLen < uint32(unsafe.Sizeof(uintptr(0))) {
		return false
	}
	sid := *(*uintptr)(unsafe.Pointer(&buf[0]))
	if sid == 0 {
		return false
	}
	ok, _, _ := procIsWellKnownSid.Call(sid, winLocalSystemSid)
	return ok != 0
}

func winDesktopName(hDesk uintptr) string {
	if hDesk == 0 {
		return ""
	}
	var buf [128]uint16
	var needed uint32
	r, _, _ := procGetUserObjectInformationW.Call(
		hDesk,
		uoiName,
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)*2),
		uintptr(unsafe.Pointer(&needed)),
	)
	if r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf[:])
}

func winCloseDesktopHandle(h uintptr) {
	if h != 0 {
		_, _, _ = procCloseDesktop.Call(h)
	}
}

// winAttachThreadToInputDesktop attaches the calling (windowless, OS-locked) thread
// to the active input desktop (e.g. Default or Winlogon during UAC/lock screen).
// Never closes handles returned by GetThreadDesktop.
func winAttachThreadToInputDesktop(prevHandle *uintptr) (desktopName string, switched bool, ok bool) {
	hInput, _, _ := procOpenInputDesktop.Call(0, 0, desktopAccessAll)
	if hInput == 0 {
		hInput, _, _ = procOpenInputDesktop.Call(0, 0, maximumAllowed)
	}
	if hInput == 0 {
		return "", false, false
	}
	inName := winDesktopName(hInput)
	tid, _, _ := procGetCurrentThreadId.Call()
	hCur, _, _ := procGetThreadDesktop.Call(tid)
	curName := winDesktopName(hCur)
	if inName != "" && strings.EqualFold(inName, curName) {
		_, _, _ = procCloseDesktop.Call(hInput)
		return inName, false, true
	}
	r, _, _ := procSetThreadDesktop.Call(hInput)
	if r == 0 {
		_, _, _ = procCloseDesktop.Call(hInput)
		return curName, false, false
	}
	if prevHandle != nil {
		if *prevHandle != 0 {
			_, _, _ = procCloseDesktop.Call(*prevHandle)
		}
		*prevHandle = hInput
	} else {
		_, _, _ = procCloseDesktop.Call(hInput)
	}
	return inName, true, true
}

func winIsForegroundBlockedByUIPI(selfElevated bool) bool {
	if selfElevated {
		return false
	}
	hwnd, _, _ := procGetForegroundWindow.Call()
	if hwnd == 0 {
		return false
	}
	var pid uint32
	_, _, _ = procGetWindowThreadProcessId.Call(hwnd, uintptr(unsafe.Pointer(&pid)))
	if pid == 0 {
		return false
	}
	hProc, _, err := procOpenProcess.Call(processQueryLimitedInfo, 0, uintptr(pid))
	if hProc == 0 {
		return err == errAccessDenied
	}
	defer func() { _, _, _ = procCloseHandle.Call(hProc) }()
	var hTok uintptr
	r, _, err := procOpenProcessToken.Call(hProc, tokenQuery, uintptr(unsafe.Pointer(&hTok)))
	if r == 0 || hTok == 0 {
		return err == errAccessDenied
	}
	defer func() { _, _, _ = procCloseHandle.Call(hTok) }()
	var elev uint32
	var retLen uint32
	r, _, _ = procGetTokenInformation.Call(
		hTok,
		tokenElevationClass,
		uintptr(unsafe.Pointer(&elev)),
		4,
		uintptr(unsafe.Pointer(&retLen)),
	)
	return r != 0 && elev != 0
}

func winSendInputs(inputs []winInput) uint32 {
	if len(inputs) == 0 {
		return 0
	}
	r, _, _ := procSendInput.Call(
		uintptr(len(inputs)),
		uintptr(unsafe.Pointer(&inputs[0])),
		unsafe.Sizeof(inputs[0]),
	)
	return uint32(r)
}

func winKeyIsDown(vk int) bool {
	r, _, _ := procGetAsyncKeyState.Call(uintptr(vk))
	return (uint16(r) & 0x8000) != 0
}

func winGetClipCursor() (Rect, bool) {
	var rc winRect
	r, _, _ := procGetClipCursor.Call(uintptr(unsafe.Pointer(&rc)))
	if r == 0 {
		return Rect{}, false
	}
	return Rect{
		X: int(rc.Left),
		Y: int(rc.Top),
		W: int(rc.Right - rc.Left),
		H: int(rc.Bottom - rc.Top),
	}, true
}

func winGetMouseSpeed() int {
	var speed uint32 = 10
	r, _, _ := procSystemParametersInfoW.Call(spiGetMouseSpeed, 0, uintptr(unsafe.Pointer(&speed)), 0)
	if r == 0 || speed == 0 {
		return 10
	}
	return int(speed)
}

func winMouseSpeedMultiplier(speed int) float64 {
	switch {
	case speed <= 1:
		return 0.03125
	case speed == 2:
		return 0.0625
	case speed >= 3 && speed <= 10:
		return float64(speed-2) / 8.0
	case speed >= 11 && speed <= 20:
		return 1.0 + float64(speed-10)*0.25
	default:
		return 1.0
	}
}

// GetCoordScale returns the system DPI scale factor relative to 96 DPI (e.g. 2.0 at 200% scaling).
func GetCoordScale() float64 {
	initDPIAwareness()
	var dpi int
	if err := procGetDpiForSystem.Find(); err == nil {
		if r, _, _ := procGetDpiForSystem.Call(); r > 0 {
			dpi = int(r)
		}
	}
	if dpi == 0 {
		if dc, _, _ := procGetDC.Call(0); dc != 0 {
			if r, _, _ := procGetDeviceCaps.Call(dc, logPixelsX); r > 0 {
				dpi = int(r)
			}
			_, _, _ = procReleaseDC.Call(0, dc)
		}
	}
	if dpi <= 0 {
		return 1.0
	}
	return ClampFloat(float64(dpi)/96.0, 0.5, 4.0)
}
