//go:build windows

package kvm

import (
	"fmt"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

type winClipboard struct{}

// NewClipboard returns a pure-Go Windows UTF-16LE clipboard implementation.
func NewClipboard() Clipboard { return &winClipboard{} }

func openClipboardWithRetry() error {
	var lastErr error
	for i := 0; i < 5; i++ {
		r, _, err := procOpenClipboard.Call(0)
		if r != 0 {
			return nil
		}
		lastErr = err
		time.Sleep(15 * time.Millisecond)
	}
	return fmt.Errorf("OpenClipboard failed: %v", lastErr)
}

func (w *winClipboard) ReadText() (string, error) {
	if err := openClipboardWithRetry(); err != nil {
		return "", err
	}
	defer procCloseClipboard.Call()

	h, _, _ := procGetClipboardData.Call(cfUnicodeText)
	if h == 0 {
		return "", nil
	}
	ptr, _, _ := procGlobalLock.Call(h)
	if ptr == 0 {
		return "", nil
	}
	defer procGlobalUnlock.Call(h)

	size, _, _ := procGlobalSize.Call(h)
	if size < 2 {
		return "", nil
	}
	maxUnits := int(size / 2)
	if maxUnits > 2<<20 {
		maxUnits = 2 << 20
	}
	buf := make([]uint16, maxUnits)
	_, _, _ = procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&buf[0])), ptr, uintptr(maxUnits*2))
	return syscall.UTF16ToString(buf), nil
}

func (w *winClipboard) WriteText(text string) error {
	u16 := utf16.Encode([]rune(text))
	u16 = append(u16, 0)
	byteLen := uintptr(len(u16) * 2)

	hMem, _, err := procGlobalAlloc.Call(gmemMoveable, byteLen)
	if hMem == 0 {
		return fmt.Errorf("GlobalAlloc failed: %v", err)
	}
	freeMem := true
	defer func() {
		if freeMem {
			_, _, _ = procGlobalFree.Call(hMem)
		}
	}()

	ptr, _, err := procGlobalLock.Call(hMem)
	if ptr == 0 {
		return fmt.Errorf("GlobalLock failed: %v", err)
	}
	_, _, _ = procRtlMoveMemory.Call(ptr, uintptr(unsafe.Pointer(&u16[0])), byteLen)
	_, _, _ = procGlobalUnlock.Call(hMem)

	if err := openClipboardWithRetry(); err != nil {
		return err
	}
	defer procCloseClipboard.Call()

	_, _, _ = procEmptyClipboard.Call()
	if s, _, err := procSetClipboardData.Call(cfUnicodeText, hMem); s == 0 {
		return fmt.Errorf("SetClipboardData failed: %v", err)
	}
	// Clipboard now owns hMem; do not free it.
	freeMem = false
	return nil
}
