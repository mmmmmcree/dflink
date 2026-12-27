//go:build darwin && cgo

package kvm

/*
#cgo LDFLAGS: -framework AppKit -framework Foundation
#include <stdlib.h>

long long dflinkMacPasteboardChangeCount(void);
char *dflinkMacPasteboardReadText(void);
int dflinkMacPasteboardWriteText(const char *text);
char *dflinkMacPasteboardReadFilesJSON(void);
int dflinkMacPasteboardWriteFilesJSON(const char *jsonStr);
int dflinkMacIsFrontmostVSCode(void);
*/
import "C"

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"unsafe"
)

type darwinNativeClipboard struct {
	snapMu          sync.Mutex
	hasSnap         bool
	snapChangeCount int64
	snapFiles       []string
	snapText        string
}

// NewClipboard returns a native AppKit NSPasteboard clipboard with changeCount caching
// (zero subprocess spawns on every screen crossing).
func NewClipboard() Clipboard { return &darwinNativeClipboard{} }

func (d *darwinNativeClipboard) readSnapshot() ([]string, string, error) {
	cc := int64(C.dflinkMacPasteboardChangeCount())
	d.snapMu.Lock()
	if d.hasSnap && d.snapChangeCount == cc {
		files := append([]string(nil), d.snapFiles...)
		text := d.snapText
		d.snapMu.Unlock()
		return files, text, nil
	}
	d.snapMu.Unlock()

	var files []string
	var text string

	if cFiles := C.dflinkMacPasteboardReadFilesJSON(); cFiles != nil {
		raw := C.GoString(cFiles)
		C.free(unsafe.Pointer(cFiles))
		_ = json.Unmarshal([]byte(raw), &files)
	}
	if len(files) == 0 {
		if cText := C.dflinkMacPasteboardReadText(); cText != nil {
			text = C.GoString(cText)
			C.free(unsafe.Pointer(cText))
		}
	}

	ccAfter := int64(C.dflinkMacPasteboardChangeCount())
	if ccAfter == cc {
		d.snapMu.Lock()
		d.hasSnap = true
		d.snapChangeCount = ccAfter
		d.snapFiles = append([]string(nil), files...)
		d.snapText = text
		d.snapMu.Unlock()
	}
	return files, text, nil
}

func (d *darwinNativeClipboard) ReadText() (string, error) {
	_, text, err := d.readSnapshot()
	return text, err
}

func (d *darwinNativeClipboard) WriteText(text string) error {
	cs := C.CString(text)
	defer C.free(unsafe.Pointer(cs))
	if C.dflinkMacPasteboardWriteText(cs) != 0 {
		return errors.New("NSPasteboard write text failed")
	}
	cc := int64(C.dflinkMacPasteboardChangeCount())
	d.snapMu.Lock()
	d.hasSnap = true
	d.snapChangeCount = cc
	d.snapFiles = nil
	d.snapText = text
	d.snapMu.Unlock()
	return nil
}

func macIsFrontmostVSCode() bool {
	return C.dflinkMacIsFrontmostVSCode() != 0
}

func (d *darwinNativeClipboard) ReadFiles() ([]string, error) {
	files, _, err := d.readSnapshot()
	return files, err
}

func (d *darwinNativeClipboard) WriteFiles(paths []string) error {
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
	raw, err := json.Marshal(cleaned)
	if err != nil {
		return err
	}
	cs := C.CString(string(raw))
	defer C.free(unsafe.Pointer(cs))
	if C.dflinkMacPasteboardWriteFilesJSON(cs) != 0 {
		return errors.New("NSPasteboard writeObjects failed")
	}
	cc := int64(C.dflinkMacPasteboardChangeCount())
	d.snapMu.Lock()
	d.hasSnap = true
	d.snapChangeCount = cc
	d.snapFiles = append([]string(nil), cleaned...)
	d.snapText = ""
	d.snapMu.Unlock()
	return nil
}

func macIsFrontmostVSCode() bool {
	return C.dflinkMacIsFrontmostVSCode() != 0
}
