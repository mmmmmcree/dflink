//go:build linux

package kvm

import (
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestFindLiveWaylandSocket(t *testing.T) {
	dir := t.TempDir()
	// Write lock file and stale non-listening socket file.
	if err := os.WriteFile(filepath.Join(dir, "wayland-0.lock"), []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	stalePath := filepath.Join(dir, "wayland-0")
	staleLn, err := net.Listen("unix", stalePath)
	if err != nil {
		t.Fatal(err)
	}
	_ = staleLn.Close()
	if got := findLiveWaylandSocket(dir, "wayland-0"); got != "" {
		t.Fatalf("expected empty for stale socket, got %q", got)
	}

	livePath := filepath.Join(dir, "wayland-1")
	liveLn, err := net.Listen("unix", livePath)
	if err != nil {
		t.Fatal(err)
	}
	defer liveLn.Close()

	if got := findLiveWaylandSocket(dir, "wayland-0"); got != "wayland-1" {
		t.Fatalf("expected fallback to wayland-1, got %q", got)
	}
	if got := findLiveWaylandSocket(dir, "wayland-1"); got != "wayland-1" {
		t.Fatalf("expected preferred wayland-1, got %q", got)
	}
}

func TestMergeEnv(t *testing.T) {
	base := []string{"PATH=/usr/bin", "WAYLAND_DISPLAY=wayland-0", "DISPLAY=:0"}
	got := mergeEnv(base, map[string]string{"DISPLAY": ":1", "XAUTHORITY": "/tmp/xa"}, "WAYLAND_DISPLAY")
	want := []string{"PATH=/usr/bin", "DISPLAY=:1", "XAUTHORITY=/tmp/xa"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mergeEnv got %v, want %v", got, want)
	}
}

func TestFindLiveX11Display(t *testing.T) {
	dir := t.TempDir()
	staleLn, err := net.Listen("unix", filepath.Join(dir, "X0"))
	if err != nil {
		t.Fatal(err)
	}
	_ = staleLn.Close()
	if got := findLiveX11Display(dir, ":0", os.Getuid()); got != "" {
		t.Fatalf("expected empty for stale X11 socket, got %q", got)
	}

	liveLn, err := net.Listen("unix", filepath.Join(dir, "X2"))
	if err != nil {
		t.Fatal(err)
	}
	defer liveLn.Close()

	if got := findLiveX11Display(dir, ":0", os.Getuid()); got != ":2" {
		t.Fatalf("expected fallback to :2, got %q", got)
	}
	if got := findLiveX11Display(dir, ":2.0", os.Getuid()); got != ":2" {
		t.Fatalf("expected preferred :2, got %q", got)
	}
}

func TestLinuxClipboardNoopWithoutGraphicalSession(t *testing.T) {
	emptyDir := t.TempDir()
	emptyX11 := t.TempDir()
	oldX11 := linuxX11Dir
	linuxX11Dir = emptyX11
	t.Cleanup(func() { linuxX11Dir = oldX11 })
	t.Setenv("XDG_RUNTIME_DIR", emptyDir)
	t.Setenv("WAYLAND_DISPLAY", "wayland-99")
	t.Setenv("DISPLAY", ":99")

	c := NewClipboard()
	txt, err := c.ReadText()
	if err != nil || txt != "" {
		t.Fatalf("ReadText without session = (%q, %v), want (\"\", nil)", txt, err)
	}
	if err := c.WriteText("hello"); err != nil {
		t.Fatalf("WriteText without session = %v, want nil", err)
	}
	fc := c.(FileClipboard)
	files, err := fc.ReadFiles()
	if err != nil || len(files) != 0 {
		t.Fatalf("ReadFiles without session = (%v, %v), want (nil, nil)", files, err)
	}
	if err := fc.WriteFiles([]string{"/tmp/a"}); err != nil {
		t.Fatalf("WriteFiles without session = %v, want nil", err)
	}
}
