//go:build windows

package kvm

import (
	"runtime"
	"testing"
	"unsafe"
)

func TestWindowsStructSizesAndScreenRect(t *testing.T) {
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		if got := unsafe.Sizeof(winMouseInput{}); got != 32 {
			t.Fatalf("expected winMouseInput size 32 on %s, got %d", runtime.GOARCH, got)
		}
		if got := unsafe.Sizeof(winInput{}); got != 40 {
			t.Fatalf("expected winInput size 40 on %s, got %d", runtime.GOARCH, got)
		}
		if got := unsafe.Sizeof(winWndClassExW{}); got != 80 {
			t.Fatalf("expected winWndClassExW size 80 on %s, got %d", runtime.GOARCH, got)
		}
		if got := unsafe.Sizeof(winRawInputDevice{}); got != 16 {
			t.Fatalf("expected winRawInputDevice size 16 on %s, got %d", runtime.GOARCH, got)
		}
		if got := unsafe.Sizeof(winRawInputHeader{}); got != 24 {
			t.Fatalf("expected winRawInputHeader size 24 on %s, got %d", runtime.GOARCH, got)
		}
		if got := unsafe.Sizeof(winRawInputMouse{}); got != 48 {
			t.Fatalf("expected winRawInputMouse size 48 on %s, got %d", runtime.GOARCH, got)
		}
	} else {
		if got := unsafe.Sizeof(winMouseInput{}); got != 24 {
			t.Fatalf("expected winMouseInput size 24 on %s, got %d", runtime.GOARCH, got)
		}
		if got := unsafe.Sizeof(winInput{}); got != 28 {
			t.Fatalf("expected winInput size 28 on %s, got %d", runtime.GOARCH, got)
		}
		if got := unsafe.Sizeof(winWndClassExW{}); got != 48 {
			t.Fatalf("expected winWndClassExW size 48 on %s, got %d", runtime.GOARCH, got)
		}
		if got := unsafe.Sizeof(winRawInputDevice{}); got != 12 {
			t.Fatalf("expected winRawInputDevice size 12 on %s, got %d", runtime.GOARCH, got)
		}
		if got := unsafe.Sizeof(winRawInputHeader{}); got != 16 {
			t.Fatalf("expected winRawInputHeader size 16 on %s, got %d", runtime.GOARCH, got)
		}
		if got := unsafe.Sizeof(winRawInputMouse{}); got != 40 {
			t.Fatalf("expected winRawInputMouse size 40 on %s, got %d", runtime.GOARCH, got)
		}
	}
	if got := unsafe.Sizeof(winRect{}); got != 16 {
		t.Fatalf("expected winRect size 16, got %d", got)
	}
	if got := unsafe.Sizeof(winRawMouse{}); got != 24 {
		t.Fatalf("expected winRawMouse size 24, got %d", got)
	}
	rect := GetVirtualScreenRect()
	if rect.W <= 0 || rect.H <= 0 {
		t.Fatalf("expected positive virtual screen size, got %+v", rect)
	}
	clip, hasClip := winGetClipCursor()
	t.Logf("virtual screen bounds: %+v clip=%+v (ok=%v) mouseSpeed=%d", rect, clip, hasClip, winGetMouseSpeed())
}

func TestWindowsDesktopSyncAndSystemCheck(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	var h uintptr
	defer func() { winCloseDesktopHandle(h) }()
	name, switched, ok := winAttachThreadToInputDesktop(&h)
	if !ok || name == "" {
		t.Fatalf("expected winAttachThreadToInputDesktop to succeed, got name=%q switched=%v ok=%v", name, switched, ok)
	}
	t.Logf("desktop=%q switched=%v isSystem=%v", name, switched, winIsCurrentProcessSystem())
}
