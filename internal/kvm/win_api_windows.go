//go:build windows

package kvm

import (
	"sync"
	"syscall"
	"unsafe"
)

var (
	modUser32   = syscall.NewLazyDLL("user32.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")

	procSetProcessDpiAwarenessContext = modUser32.NewProc("SetProcessDpiAwarenessContext")
	procSetProcessDPIAware            = modUser32.NewProc("SetProcessDPIAware")
	procGetSystemMetrics              = modUser32.NewProc("GetSystemMetrics")
	procSetWindowsHookExW             = modUser32.NewProc("SetWindowsHookExW")
	procUnhookWindowsHookEx           = modUser32.NewProc("UnhookWindowsHookEx")
	procCallNextHookEx                = modUser32.NewProc("CallNextHookEx")
	procGetMessageW                   = modUser32.NewProc("GetMessageW")
	procTranslateMessage              = modUser32.NewProc("TranslateMessage")
	procDispatchMessageW              = modUser32.NewProc("DispatchMessageW")
	procPostThreadMessageW            = modUser32.NewProc("PostThreadMessageW")
	procGetCursorPos                  = modUser32.NewProc("GetCursorPos")
	procSetCursorPos                  = modUser32.NewProc("SetCursorPos")
	procSendInput                     = modUser32.NewProc("SendInput")
	procGetAsyncKeyState              = modUser32.NewProc("GetAsyncKeyState")
	procOpenClipboard                 = modUser32.NewProc("OpenClipboard")
	procCloseClipboard                = modUser32.NewProc("CloseClipboard")
	procEmptyClipboard                = modUser32.NewProc("EmptyClipboard")
	procGetClipboardData              = modUser32.NewProc("GetClipboardData")
	procSetClipboardData              = modUser32.NewProc("SetClipboardData")

	procGetCurrentThreadId = modKernel32.NewProc("GetCurrentThreadId")
	procGlobalAlloc        = modKernel32.NewProc("GlobalAlloc")
	procGlobalLock         = modKernel32.NewProc("GlobalLock")
	procGlobalUnlock       = modKernel32.NewProc("GlobalUnlock")
	procGlobalFree         = modKernel32.NewProc("GlobalFree")
	procGlobalSize         = modKernel32.NewProc("GlobalSize")
	procRtlMoveMemory      = modKernel32.NewProc("RtlMoveMemory")

	dpiOnce sync.Once
)

const (
	smXVirtualScreen  = 76
	smYVirtualScreen  = 77
	smCXVirtualScreen = 78
	smCYVirtualScreen = 79
	smCXScreen        = 0
	smCYScreen        = 1

	whKeyboardLL = 13
	whMouseLL    = 14

	wmQuit        = 0x0012
	wmKeyDown     = 0x0100
	wmKeyUp       = 0x0101
	wmSysKeyDown  = 0x0104
	wmSysKeyUp    = 0x0105
	wmMouseMove   = 0x0200
	wmLButtonDown = 0x0201
	wmLButtonUp   = 0x0202
	wmRButtonDown = 0x0204
	wmRButtonUp   = 0x0205
	wmMButtonDown = 0x0207
	wmMButtonUp   = 0x0208
	wmMouseWheel  = 0x020A
	wmXButtonDown = 0x020B
	wmXButtonUp   = 0x020C
	wmMouseHWheel = 0x020E

	llkhfExtended = 0x01
	llkhfInjected = 0x10
	llmhfInjected = 0x01

	inputMouse    = 0
	inputKeyboard = 1

	mouseEventFMove       = 0x0001
	mouseEventFLeftDown   = 0x0002
	mouseEventFLeftUp     = 0x0004
	mouseEventFRightDown  = 0x0008
	mouseEventFRightUp    = 0x0010
	mouseEventFMiddleDown = 0x0020
	mouseEventFMiddleUp   = 0x0040
	mouseEventFXDown      = 0x0080
	mouseEventFXUp        = 0x0100
	mouseEventFWheel      = 0x0800
	mouseEventFHWheel     = 0x1000

	keyEventFExtendedKey = 0x0001
	keyEventFKeyUp       = 0x0002
	keyEventFScanCode    = 0x0008

	xbutton1 = 0x0001
	xbutton2 = 0x0002

	vkShift   = 0x10
	vkControl = 0x11
	vkMenu    = 0x12

	cfUnicodeText = 13
	gmemMoveable  = 0x0002

	dpiAwarenessContextPerMonitorAwareV2 = ^uintptr(3)
)

type winPoint struct {
	X int32
	Y int32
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

func winSetCursorPos(x, y int) {
	_, _, _ = procSetCursorPos.Call(uintptr(int32(x)), uintptr(int32(y)))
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
