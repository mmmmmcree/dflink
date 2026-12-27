//go:build linux

package kvm

import "testing"

func TestLinuxAbsCoordsForPoint(t *testing.T) {
	b := Rect{X: 0, Y: 0, W: 2880, H: 1800}
	if ax, ay := linuxAbsCoordsForPoint(0, 0, b); ax != 0 || ay != 0 {
		t.Fatalf("origin = (%d,%d), want (0,0)", ax, ay)
	}
	if ax, ay := linuxAbsCoordsForPoint(2879, 1799, b); ax != 65535 || ay != 65535 {
		t.Fatalf("bottom-right = (%d,%d), want (65535,65535)", ax, ay)
	}
	ax, ay := linuxAbsCoordsForPoint(1440, 900, b)
	if ax < 32700 || ax > 32900 || ay < 32700 || ay > 32900 {
		t.Fatalf("center = (%d,%d), want near (32767,32767)", ax, ay)
	}
	if ax, ay := linuxAbsCoordsForPoint(-50, 9999, b); ax != 0 || ay != 65535 {
		t.Fatalf("clamped = (%d,%d), want (0,65535)", ax, ay)
	}
	if ax, ay := linuxAbsCoordsForPoint(10, 10, Rect{}); ax != 0 || ay != 0 {
		t.Fatalf("zero rect = (%d,%d), want (0,0)", ax, ay)
	}
}
