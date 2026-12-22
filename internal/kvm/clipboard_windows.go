//go:build windows

package kvm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

const (
	dropFilesHeaderSize = 20
	maxDropFilesBytes   = 4 << 20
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

func buildDropFilesBytes(paths []string) []byte {
	var u16 []uint16
	for _, p := range paths {
		if p == "" {
			continue
		}
		u16 = append(u16, utf16.Encode([]rune(p))...)
		u16 = append(u16, 0)
	}
	u16 = append(u16, 0) // double-NUL terminator

	buf := make([]byte, dropFilesHeaderSize+len(u16)*2)
	binary.LittleEndian.PutUint32(buf[0:4], dropFilesHeaderSize) // pFiles
	// pt.x (4:8), pt.y (8:12), fNC (12:16) remain 0
	binary.LittleEndian.PutUint32(buf[16:20], 1) // fWide = TRUE (UTF-16LE)

	off := dropFilesHeaderSize
	for _, unit := range u16 {
		binary.LittleEndian.PutUint16(buf[off:off+2], unit)
		off += 2
	}
	return buf
}

func parseDropFilesBytes(raw []byte) ([]string, error) {
	if len(raw) < dropFilesHeaderSize {
		return nil, errors.New("DROPFILES buffer too short")
	}
	offset := int(binary.LittleEndian.Uint32(raw[0:4]))
	if offset < dropFilesHeaderSize || offset > len(raw) {
		return nil, fmt.Errorf("invalid DROPFILES offset: %d", offset)
	}
	fWide := binary.LittleEndian.Uint32(raw[16:20]) != 0
	data := raw[offset:]

	var paths []string
	if fWide {
		n := len(data) / 2
		units := make([]uint16, n)
		for i := 0; i < n; i++ {
			units[i] = binary.LittleEndian.Uint16(data[i*2 : i*2+2])
		}
		start := 0
		for i, u := range units {
			if u == 0 {
				if i == start {
					break
				}
				paths = append(paths, string(utf16.Decode(units[start:i])))
				start = i + 1
			}
		}
		return paths, nil
	}

	// ANSI fallback (rare legacy sources)
	parts := bytes.Split(data, []byte{0})
	for _, p := range parts {
		if len(p) == 0 {
			break
		}
		paths = append(paths, string(p))
	}
	return paths, nil
}

func (w *winClipboard) ReadFiles() ([]string, error) {
	avail, _, _ := procIsClipboardFormatAvailable.Call(cfHDrop)
	if avail == 0 {
		return nil, nil
	}
	if err := openClipboardWithRetry(); err != nil {
		return nil, err
	}
	defer procCloseClipboard.Call()

	h, _, _ := procGetClipboardData.Call(cfHDrop)
	if h == 0 {
		return nil, nil
	}
	size, _, _ := procGlobalSize.Call(h)
	if size < dropFilesHeaderSize {
		return nil, nil
	}
	if size > maxDropFilesBytes {
		return nil, fmt.Errorf("CF_HDROP payload too large: %d bytes", size)
	}
	ptr, _, _ := procGlobalLock.Call(h)
	if ptr == 0 {
		return nil, nil
	}
	defer procGlobalUnlock.Call(h)

	buf := make([]byte, int(size))
	_, _, _ = procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&buf[0])), ptr, size)
	return parseDropFilesBytes(buf)
}

func (w *winClipboard) WriteFiles(paths []string) error {
	cleaned := make([]string, 0, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		cleaned = append(cleaned, filepath.Clean(p))
	}
	if len(cleaned) == 0 {
		return errors.New("no file paths to write to clipboard")
	}

	raw := buildDropFilesBytes(cleaned)
	hDrop, _, err := procGlobalAlloc.Call(gmemMoveable|gmemZeroInit, uintptr(len(raw)))
	if hDrop == 0 {
		return fmt.Errorf("GlobalAlloc(CF_HDROP) failed: %v", err)
	}
	freeDrop := true
	defer func() {
		if freeDrop {
			_, _, _ = procGlobalFree.Call(hDrop)
		}
	}()
	ptr, _, err := procGlobalLock.Call(hDrop)
	if ptr == 0 {
		return fmt.Errorf("GlobalLock(CF_HDROP) failed: %v", err)
	}
	_, _, _ = procRtlMoveMemory.Call(ptr, uintptr(unsafe.Pointer(&raw[0])), uintptr(len(raw)))
	_, _, _ = procGlobalUnlock.Call(hDrop)

	if err := openClipboardWithRetry(); err != nil {
		return err
	}
	defer procCloseClipboard.Call()

	_, _, _ = procEmptyClipboard.Call()
	if s, _, err := procSetClipboardData.Call(cfHDrop, hDrop); s == 0 {
		return fmt.Errorf("SetClipboardData(CF_HDROP) failed: %v", err)
	}
	freeDrop = false

	// Hint Windows Explorer to COPY rather than MOVE staged cache files.
	if fmtName, err := syscall.UTF16PtrFromString("Preferred DropEffect"); err == nil {
		if fmtID, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(fmtName))); fmtID != 0 {
			if hEff, _, _ := procGlobalAlloc.Call(gmemMoveable|gmemZeroInit, 4); hEff != 0 {
				if ePtr, _, _ := procGlobalLock.Call(hEff); ePtr != 0 {
					var eff [4]byte
					binary.LittleEndian.PutUint32(eff[:], dropEffectCopy)
					_, _, _ = procRtlMoveMemory.Call(ePtr, uintptr(unsafe.Pointer(&eff[0])), 4)
					_, _, _ = procGlobalUnlock.Call(hEff)
					if s, _, _ := procSetClipboardData.Call(fmtID, hEff); s == 0 {
						_, _, _ = procGlobalFree.Call(hEff)
					}
				} else {
					_, _, _ = procGlobalFree.Call(hEff)
				}
			}
		}
	}
	return nil
}
