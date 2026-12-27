package kvm

import (
	"math"
	"testing"
)

func TestAsymmetricDualMonitorOuterEdges(t *testing.T) {
	m1 := Rect{X: 0, Y: 0, W: 3840, H: 2160}    // primary landscape
	m2 := Rect{X: 3840, Y: 0, W: 2160, H: 3840} // secondary portrait
	union := Rect{X: 0, Y: 0, W: 6000, H: 3840}
	monitors := []Rect{m1, m2}
	all := AllEdgesMask

	// Bottom of M1 triggers EdgeDown even near X=3839 adjacent to M2.
	hit, norm, _, overDY := DetectOuterEdgeHit(monitors, union, all, 1000, 2159, 1000, 2150, 120)
	if hit != EdgeDown || overDY != 0 {
		t.Fatalf("M1 bottom contact got (%q, overDY=%d), want (EdgeDown, 0)", hit, overDY)
	}
	if math.Abs(norm-(1000.0/5999.0)) > 1e-4 {
		t.Fatalf("M1 bottom norm = %v, want ~%v", norm, 1000.0/5999.0)
	}
	hit, _, _, overDY = DetectOuterEdgeHit(monitors, union, all, 3839, 2162, 3839, 2159, 120)
	if hit != EdgeDown || overDY != 3 {
		t.Fatalf("M1 bottom overshoot near seam got (%q, overDY=%d), want (EdgeDown, 3)", hit, overDY)
	}

	// Internal seam M1 <-> M2 must never trigger EdgeRight or EdgeLeft.
	if h, _, _, _ := DetectOuterEdgeHit(monitors, union, all, 3839, 1000, 3830, 1000, 120); h != EdgeNone {
		t.Fatalf("M1 internal right seam triggered %q", h)
	}
	if h, _, _, _ := DetectOuterEdgeHit(monitors, union, all, 3840, 1000, 3845, 1000, 120); h != EdgeNone {
		t.Fatalf("M2 internal left seam triggered %q", h)
	}

	// Bottom of M2 triggers EdgeDown.
	if h, _, _, _ := DetectOuterEdgeHit(monitors, union, all, 5000, 3839, 5000, 3830, 120); h != EdgeDown {
		t.Fatalf("M2 bottom triggered %q, want EdgeDown", h)
	}

	// OuterEdgeEntryPoint lands on real monitor interior, never in dead void below M1.
	x1, y1 := OuterEdgeEntryPoint(monitors, union, EdgeDown, 0.32, 6)
	if !rectContainsPoint(m1, x1, y1) || y1 != 2153 {
		t.Fatalf("EdgeDown 0.32 entry = (%d,%d), want on M1 at y=2153", x1, y1)
	}
	x2, y2 := OuterEdgeEntryPoint(monitors, union, EdgeDown, 0.82, 6)
	if !rectContainsPoint(m2, x2, y2) || y2 != 3833 {
		t.Fatalf("EdgeDown 0.82 entry = (%d,%d), want on M2 at y=3833", x2, y2)
	}

	// EdgeLeft uses M1 vertical span [0, 2160) so normPos round-trips accurately.
	lx, ly := OuterEdgeEntryPoint(monitors, union, EdgeLeft, 0.5, 6)
	if lx != 6 || ly != 1080 {
		t.Fatalf("EdgeLeft 0.5 entry = (%d,%d), want (6,1080)", lx, ly)
	}
	_, lyEnd := OuterEdgeEntryPoint(monitors, union, EdgeLeft, 1.0, 6)
	if lyEnd != 2158 {
		t.Fatalf("EdgeLeft 1.0 entry y = %d, want 2158", lyEnd)
	}
	if n := OuterEdgeNormPos(monitors, union, m1, EdgeLeft, 0, 1080); math.Abs(n-(1080.0/2159.0)) > 1e-4 {
		t.Fatalf("EdgeLeft normPos at y=1080 = %v, want ~0.5", n)
	}

	// Slave leave and clamp behavior.
	leaveEdge, _ := CheckMonitorsLeaveEdge(monitors, union, EdgeBit(EdgeDown), 1000, 2155, 1000, 2161)
	if leaveEdge != EdgeDown {
		t.Fatalf("CheckMonitorsLeaveEdge M1 bottom = %q, want EdgeDown", leaveEdge)
	}
	cx, cy := ClampFloatToMonitors(monitors, union, 3835, 1000, 3845, 1000)
	if cx != 3845 || cy != 1000 {
		t.Fatalf("expected seamless crossing into M2, got (%v,%v)", cx, cy)
	}
	cx, cy = ClampFloatToMonitors(monitors, union, 1000, 2155, 1000, 2170)
	if cx != 1000 || cy != 2159 {
		t.Fatalf("expected clamp to M1 bottom, got (%v,%v)", cx, cy)
	}
}
