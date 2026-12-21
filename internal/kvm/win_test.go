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
	} else {
		if got := unsafe.Sizeof(winMouseInput{}); got != 24 {
			t.Fatalf("expected winMouseInput size 24 on %s, got %d", runtime.GOARCH, got)
		}
		if got := unsafe.Sizeof(winInput{}); got != 28 {
			t.Fatalf("expected winInput size 28 on %s, got %d", runtime.GOARCH, got)
		}
	}
	rect := GetVirtualScreenRect()
	if rect.W <= 0 || rect.H <= 0 {
		t.Fatalf("expected positive virtual screen size, got %+v", rect)
	}
	t.Logf("virtual screen bounds: %+v", rect)
}
