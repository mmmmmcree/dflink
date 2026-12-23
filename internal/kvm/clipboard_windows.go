//go:build windows

package kvm

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"
)

const (
	dropFilesHeaderSize = 20
	maxDropFilesBytes   = 4 << 20
	clipCacheTTL        = 2 * time.Second
)

type winClipTask struct {
	fn   func(hwnd uintptr)
	done chan struct{}
}

var (
	winClipWorkerOnce sync.Once
	winClipWorkerDone atomic.Bool
	winClipQueueMu    sync.Mutex
	winClipQueue      []winClipTask
	winClipHWND       uintptr
	winClipTID        uintptr
)

func drainWinClipTasks(hwnd uintptr) {
	for {
		winClipQueueMu.Lock()
		if len(winClipQueue) == 0 {
			winClipQueueMu.Unlock()
			return
		}
		task := winClipQueue[0]
		winClipQueue[0] = winClipTask{}
		winClipQueue = winClipQueue[1:]
		if len(winClipQueue) == 0 {
			winClipQueue = nil
		}
		winClipQueueMu.Unlock()

		task.fn(hwnd)
		close(task.done)
	}
}

// ensureWinClipWorker runs all Win32 clipboard operations on a single OS-locked thread
// owning a hidden message-only HWND while actively pumping Win32 messages via GetMessageW.
// Without a message pump, Windows marks the clipboard owner HWND as hung and Shell Paste
// (Explorer / OneCommander IContextMenu::InvokeCommand("paste")) fails with ERROR_TIMEOUT (0x800705B4).
func ensureWinClipWorker() {
	winClipWorkerOnce.Do(func() {
		ready := make(chan struct{})
		go func() {
			runtime.LockOSThread()
			defer runtime.UnlockOSThread()

			tid, _, _ := procGetCurrentThreadId.Call()
			var hwnd uintptr
			classPtr, _ := syscall.UTF16PtrFromString("STATIC")
			emptyPtr, _ := syscall.UTF16PtrFromString("")
			hInst, _, _ := procGetModuleHandleW.Call(0)
			if h, _, _ := procCreateWindowExW.Call(
				0,
				uintptr(unsafe.Pointer(classPtr)),
				uintptr(unsafe.Pointer(emptyPtr)),
				0,
				0, 0, 0, 0,
				hwndMessage,
				0,
				hInst,
				0,
			); h != 0 {
				hwnd = h
			}

			winClipQueueMu.Lock()
			winClipHWND = hwnd
			winClipTID = tid
			winClipQueueMu.Unlock()
			close(ready)

			var msg winMsg
			for {
				r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&msg)), 0, 0, 0)
				if int32(r) <= 0 {
					break
				}
				if msg.Message == wmAppRunClipTask {
					drainWinClipTasks(hwnd)
					continue
				}
				_, _, _ = procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
				_, _, _ = procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
			}
			if hwnd != 0 {
				_, _, _ = procDestroyWindow.Call(hwnd)
			}
			winClipWorkerDone.Store(true)
			winClipQueueMu.Lock()
			rem := winClipQueue
			winClipQueue = nil
			winClipHWND = 0
			winClipTID = 0
			winClipQueueMu.Unlock()
			for _, t := range rem {
				t.fn(0)
				close(t.done)
			}
		}()
		<-ready
	})
}

func runOnWinClipThread(fn func(hwnd uintptr)) {
	ensureWinClipWorker()
	if winClipWorkerDone.Load() {
		fn(0)
		return
	}
	done := make(chan struct{})
	winClipQueueMu.Lock()
	if winClipWorkerDone.Load() {
		winClipQueueMu.Unlock()
		fn(0)
		return
	}
	winClipQueue = append(winClipQueue, winClipTask{fn: fn, done: done})
	hwnd := winClipHWND
	tid := winClipTID
	winClipQueueMu.Unlock()

	if hwnd != 0 {
		_, _, _ = procPostMessageW.Call(hwnd, wmAppRunClipTask, 0, 0)
	} else if tid != 0 {
		_, _, _ = procPostThreadMessageW.Call(tid, wmAppRunClipTask, 0, 0)
	}
	<-done
}

type winClipboard struct {
	configDir  string
	isSystem   bool
	directOnly bool
	closed     atomic.Bool

	snapMu    sync.Mutex
	snapSeq   uint32
	snapFiles []string
	snapText  string

	cacheMu    sync.Mutex
	cachedText string
	cachedAt   time.Time

	helperMu sync.Mutex
	helper   *winClipHelperClient
}

func winClipboardSeq() uint32 {
	if procGetClipboardSequenceNumber.Find() != nil {
		return 0
	}
	r, _, _ := procGetClipboardSequenceNumber.Call()
	return uint32(r)
}

func (w *winClipboard) cachedSnapshot() (files []string, text string, ok bool) {
	seq := winClipboardSeq()
	if seq == 0 {
		return nil, "", false
	}
	w.snapMu.Lock()
	defer w.snapMu.Unlock()
	if w.snapSeq == seq && seq != 0 {
		return append([]string(nil), w.snapFiles...), w.snapText, true
	}
	return nil, "", false
}

func (w *winClipboard) storeSnapshot(seq uint32, files []string, text string) {
	if seq == 0 {
		return
	}
	w.snapMu.Lock()
	w.snapSeq = seq
	w.snapFiles = append([]string(nil), files...)
	w.snapText = text
	w.snapMu.Unlock()
}

// Close terminates any persistent user-session clipboard helper spawned by this instance.
func (w *winClipboard) Close() error {
	w.closed.Store(true)
	w.helperMu.Lock()
	h := w.helper
	w.helper = nil
	w.helperMu.Unlock()
	if h != nil {
		h.close()
	}
	return nil
}

// NewClipboard returns a pure-Go Windows clipboard implementation (text + CF_HDROP files).
func NewClipboard() Clipboard {
	return NewClipboardForDir("")
}

// NewClipboardForDir returns a Windows clipboard implementation aware of configDir.
// When running as LocalSystem (admin=SYSTEM), it transparently executes clipboard I/O
// inside the active console user's interactive session via `_win-clip`.
func NewClipboardForDir(configDir string) Clipboard {
	return &winClipboard{
		configDir: configDir,
		isSystem:  winIsCurrentProcessSystem(),
	}
}

func openClipboardWithRetry(hwnd uintptr) error {
	var lastErr error
	for i := 0; i < 6; i++ {
		r, _, err := procOpenClipboard.Call(hwnd)
		if r != 0 {
			return nil
		}
		lastErr = err
		time.Sleep(15 * time.Millisecond)
	}
	return fmt.Errorf("OpenClipboard failed: %v", lastErr)
}

func readTextDirect(hwnd uintptr) (string, error) {
	if err := openClipboardWithRetry(hwnd); err != nil {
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

func writeTextDirect(hwnd uintptr, text string) error {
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

	if err := openClipboardWithRetry(hwnd); err != nil {
		return err
	}
	defer procCloseClipboard.Call()

	_, _, _ = procEmptyClipboard.Call()
	if s, _, err := procSetClipboardData.Call(cfUnicodeText, hMem); s == 0 {
		return fmt.Errorf("SetClipboardData failed: %v", err)
	}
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
	binary.LittleEndian.PutUint32(buf[16:20], 1)                 // fWide = TRUE (UTF-16LE)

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

	parts := bytes.Split(data, []byte{0})
	for _, p := range parts {
		if len(p) == 0 {
			break
		}
		paths = append(paths, string(p))
	}
	return paths, nil
}

func readDropFilesViaDragQuery(hDrop uintptr) ([]string, error) {
	countRet, _, _ := procDragQueryFileW.Call(hDrop, uintptr(0xFFFFFFFF), 0, 0)
	count := uint32(countRet)
	if count == 0 {
		return nil, nil
	}
	paths := make([]string, 0, count)
	for i := uint32(0); i < count; i++ {
		nRet, _, _ := procDragQueryFileW.Call(hDrop, uintptr(i), 0, 0)
		n := uint32(nRet)
		if n == 0 {
			continue
		}
		buf := make([]uint16, n+1)
		copied, _, _ := procDragQueryFileW.Call(hDrop, uintptr(i), uintptr(unsafe.Pointer(&buf[0])), uintptr(n+1))
		if copied == 0 {
			continue
		}
		paths = append(paths, syscall.UTF16ToString(buf[:copied]))
	}
	return paths, nil
}

func readFilesDirect(hwnd uintptr) ([]string, error) {
	avail, _, _ := procIsClipboardFormatAvailable.Call(cfHDrop)
	if avail == 0 {
		return nil, nil
	}
	if err := openClipboardWithRetry(hwnd); err != nil {
		return nil, err
	}
	defer procCloseClipboard.Call()

	h, _, getErr := procGetClipboardData.Call(cfHDrop)
	if h == 0 {
		return nil, fmt.Errorf("GetClipboardData(CF_HDROP) failed: %v", getErr)
	}

	if paths, err := readDropFilesViaDragQuery(h); err == nil && len(paths) > 0 {
		return paths, nil
	}

	// Fallback: inspect raw HGLOBAL DROPFILES memory directly.
	size, _, _ := procGlobalSize.Call(h)
	if size >= dropFilesHeaderSize && size <= maxDropFilesBytes {
		if ptr, _, _ := procGlobalLock.Call(h); ptr != 0 {
			buf := make([]byte, int(size))
			_, _, _ = procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&buf[0])), ptr, size)
			_, _, _ = procGlobalUnlock.Call(h)
			paths, err := parseDropFilesBytes(buf)
			if err == nil && len(paths) > 0 {
				return paths, nil
			}
			if err != nil {
				return nil, fmt.Errorf("CF_HDROP parse failed: %w", err)
			}
		}
	}
	return nil, errors.New("CF_HDROP was advertised on clipboard but yielded no readable file paths")
}

func writeFilesDirect(hwnd uintptr, paths []string) error {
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

	if err := openClipboardWithRetry(hwnd); err != nil {
		return err
	}
	defer procCloseClipboard.Call()

	_, _, _ = procEmptyClipboard.Call()
	if s, _, err := procSetClipboardData.Call(cfHDrop, hDrop); s == 0 {
		return fmt.Errorf("SetClipboardData(CF_HDROP) failed: %v", err)
	}
	freeDrop = false

	// Hint Windows Explorer / OneCommander to COPY rather than MOVE staged cache files.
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

	// Best-effort populate "Shell IDList Array" (CFSTR_SHELLIDLIST / CIDA) so Windows Shell Paste
	// handlers (Explorer / OneCommander IContextMenu::InvokeCommand("paste")) match native copies.
	if cida := buildShellIDListForPaths(cleaned); len(cida) > 0 {
		if fmtName, err := syscall.UTF16PtrFromString("Shell IDList Array"); err == nil {
			if fmtID, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(fmtName))); fmtID != 0 {
				if hCida, _, _ := procGlobalAlloc.Call(gmemMoveable|gmemZeroInit, uintptr(len(cida))); hCida != 0 {
					if cPtr, _, _ := procGlobalLock.Call(hCida); cPtr != 0 {
						_, _, _ = procRtlMoveMemory.Call(cPtr, uintptr(unsafe.Pointer(&cida[0])), uintptr(len(cida)))
						_, _, _ = procGlobalUnlock.Call(hCida)
						if s, _, _ := procSetClipboardData.Call(fmtID, hCida); s == 0 {
							_, _, _ = procGlobalFree.Call(hCida)
						}
					} else {
						_, _, _ = procGlobalFree.Call(hCida)
					}
				}
			}
		}
	}
	return nil
}

// buildShellIDListBytes constructs a Windows CIDA ("Shell IDList Array") buffer
// using an empty 2-byte Desktop root PIDL followed by each item's absolute PIDL.
func buildShellIDListBytes(itemPIDLs [][]byte) []byte {
	if len(itemPIDLs) == 0 {
		return nil
	}
	headerSize := 4 + (len(itemPIDLs)+1)*4
	total := headerSize + 2 // 2-byte empty Desktop root PIDL
	for _, p := range itemPIDLs {
		total += len(p)
	}
	buf := make([]byte, total)
	binary.LittleEndian.PutUint32(buf[0:4], uint32(len(itemPIDLs)))

	off := headerSize
	// aoffset[0] -> empty Desktop root PIDL {0x00, 0x00}
	binary.LittleEndian.PutUint32(buf[4:8], uint32(off))
	off += 2

	for i, p := range itemPIDLs {
		ao := 4 + (i+1)*4
		binary.LittleEndian.PutUint32(buf[ao:ao+4], uint32(off))
		copy(buf[off:off+len(p)], p)
		off += len(p)
	}
	return buf
}

func buildShellIDListForPaths(paths []string) []byte {
	if len(paths) == 0 {
		return nil
	}
	if procILCreateFromPathW.Find() != nil || procILGetSize.Find() != nil || procILFree.Find() != nil {
		return nil
	}
	pidls := make([][]byte, 0, len(paths))
	for _, p := range paths {
		ptr, err := syscall.UTF16PtrFromString(p)
		if err != nil {
			return nil
		}
		pidl, _, _ := procILCreateFromPathW.Call(uintptr(unsafe.Pointer(ptr)))
		if pidl == 0 {
			return nil
		}
		szRet, _, _ := procILGetSize.Call(pidl)
		sz := int(uint32(szRet))
		if sz <= 2 || sz > maxDropFilesBytes {
			_, _, _ = procILFree.Call(pidl)
			return nil
		}
		item := make([]byte, sz)
		_, _, _ = procRtlMoveMemory.Call(uintptr(unsafe.Pointer(&item[0])), pidl, uintptr(sz))
		_, _, _ = procILFree.Call(pidl)
		pidls = append(pidls, item)
	}
	return buildShellIDListBytes(pidls)
}

func (w *winClipboard) setCachedText(text string) {
	w.cacheMu.Lock()
	w.cachedText = text
	w.cachedAt = time.Now()
	w.cacheMu.Unlock()
}

func (w *winClipboard) invalidateCachedText() {
	w.cacheMu.Lock()
	w.cachedText = ""
	w.cachedAt = time.Time{}
	w.cacheMu.Unlock()
}

func (w *winClipboard) takeCachedText() (string, bool) {
	w.cacheMu.Lock()
	defer w.cacheMu.Unlock()
	if !w.cachedAt.IsZero() && time.Since(w.cachedAt) <= clipCacheTTL {
		t := w.cachedText
		w.cachedText = ""
		w.cachedAt = time.Time{}
		return t, true
	}
	return "", false
}

func (w *winClipboard) readDirectSnapshot() (files []string, text string, err error) {
	if cf, ct, ok := w.cachedSnapshot(); ok {
		return cf, ct, nil
	}
	var seqBefore, seqAfter uint32
	runOnWinClipThread(func(hwnd uintptr) {
		seqBefore = winClipboardSeq()
		files, err = readFilesDirect(hwnd)
		if err == nil && len(files) == 0 {
			text, err = readTextDirect(hwnd)
		}
		seqAfter = winClipboardSeq()
	})
	if err == nil && seqAfter != 0 && seqBefore == seqAfter {
		w.storeSnapshot(seqAfter, files, text)
	}
	return files, text, err
}

func (w *winClipboard) ReadText() (string, error) {
	if w.isSystem && !w.directOnly {
		if t, ok := w.takeCachedText(); ok {
			return t, nil
		}
		resp, err := w.callUserSessionHelper(winClipHelperPayload{Op: "read"})
		if err == nil {
			if resp.Error != "" {
				return "", errors.New(resp.Error)
			}
			return resp.Text, nil
		}
		if !errors.Is(err, errNoActiveUserSession) {
			return "", err
		}
	}
	_, text, err := w.readDirectSnapshot()
	return text, err
}

func (w *winClipboard) WriteText(text string) error {
	w.invalidateCachedText()
	if w.isSystem && !w.directOnly {
		resp, err := w.callUserSessionHelper(winClipHelperPayload{Op: "write-text", Text: text})
		if err == nil {
			if resp.Error != "" {
				return errors.New(resp.Error)
			}
			return nil
		}
		if !errors.Is(err, errNoActiveUserSession) {
			return err
		}
	}
	var err error
	var seqAfter uint32
	runOnWinClipThread(func(hwnd uintptr) {
		err = writeTextDirect(hwnd, text)
		if err == nil {
			seqAfter = winClipboardSeq()
		}
	})
	if err == nil && seqAfter != 0 {
		w.storeSnapshot(seqAfter, nil, text)
	}
	return err
}

func (w *winClipboard) ReadFiles() ([]string, error) {
	if w.isSystem && !w.directOnly {
		resp, err := w.callUserSessionHelper(winClipHelperPayload{Op: "read"})
		if err == nil {
			if resp.Error != "" {
				return nil, errors.New(resp.Error)
			}
			if len(resp.Files) == 0 {
				w.setCachedText(resp.Text)
			} else {
				w.invalidateCachedText()
			}
			return resp.Files, nil
		}
		if !errors.Is(err, errNoActiveUserSession) {
			return nil, err
		}
	}
	files, _, err := w.readDirectSnapshot()
	return files, err
}

func (w *winClipboard) WriteFiles(paths []string) error {
	w.invalidateCachedText()
	if w.isSystem && !w.directOnly {
		resp, err := w.callUserSessionHelper(winClipHelperPayload{Op: "write-files", Files: paths})
		if err == nil {
			if resp.Error != "" {
				return errors.New(resp.Error)
			}
			return nil
		}
		if !errors.Is(err, errNoActiveUserSession) {
			return err
		}
	}
	var err error
	var seqAfter uint32
	runOnWinClipThread(func(hwnd uintptr) {
		err = writeFilesDirect(hwnd, paths)
		if err == nil {
			seqAfter = winClipboardSeq()
		}
	})
	if err == nil && seqAfter != 0 {
		w.storeSnapshot(seqAfter, paths, "")
	}
	return err
}
