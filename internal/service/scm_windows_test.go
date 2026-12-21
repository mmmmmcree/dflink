//go:build windows

package service

import (
	"runtime"
	"testing"
	"unsafe"
)

func TestSCMWindowsStructSizes(t *testing.T) {
	if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
		if got := unsafe.Sizeof(winServiceTableEntry{}); got != 16 {
			t.Fatalf("expected winServiceTableEntry size 16 on %s, got %d", runtime.GOARCH, got)
		}
	} else {
		if got := unsafe.Sizeof(winServiceTableEntry{}); got != 8 {
			t.Fatalf("expected winServiceTableEntry size 8 on %s, got %d", runtime.GOARCH, got)
		}
	}
	if got := unsafe.Sizeof(winServiceStatus{}); got != 28 {
		t.Fatalf("expected winServiceStatus size 28, got %d", got)
	}
	if got := unsafe.Sizeof(winLUID{}); got != 8 {
		t.Fatalf("expected winLUID size 8, got %d", got)
	}
	if got := unsafe.Sizeof(winTokenPrivileges{}); got != 16 {
		t.Fatalf("expected winTokenPrivileges size 16, got %d", got)
	}
}
