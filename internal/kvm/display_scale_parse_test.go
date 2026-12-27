package kvm

import (
	"math"
	"testing"
)

func TestParseMutterDisplayScale(t *testing.T) {
	// Real output from slave-ubuntu (Zenbook S16, 2880x1800 @ 150%)
	single := `[(0, 0, 1.5, uint32 0, true, [('eDP-1', 'SDC', 'ATNA60HR07-0 ', '0x00000000')], @a{sv} {})]`
	if got, ok := parseMutterDisplayScale(single); !ok || math.Abs(got-1.5) > 1e-6 {
		t.Fatalf("single primary = (%v, %v), want (1.5, true)", got, ok)
	}

	multi := `[(0, 0, 1.0, uint32 0, false, [('DP-1', 'DELL', 'U2723QE', '1')], @a{sv} {}), (2560, 0, 1.75, 0, true, [('eDP-1', 'SDC', 'ATNA', '0')], @a{sv} {})]`
	if got, ok := parseMutterDisplayScale(multi); !ok || math.Abs(got-1.75) > 1e-6 {
		t.Fatalf("multi primary = (%v, %v), want (1.75, true)", got, ok)
	}

	fallback := `[(0, 0, 2.0, uint32 0, false, [('DP-1', 'DELL', 'U2723QE', '1')], @a{sv} {})]`
	if got, ok := parseMutterDisplayScale(fallback); !ok || math.Abs(got-2.0) > 1e-6 {
		t.Fatalf("fallback = (%v, %v), want (2.0, true)", got, ok)
	}

	clamped := `[(0, 0, 8.0, uint32 0, true, [('DP-1', 'DELL', 'X', '1')], @a{sv} {})]`
	if got, ok := parseMutterDisplayScale(clamped); !ok || math.Abs(got-4.0) > 1e-6 {
		t.Fatalf("clamped = (%v, %v), want (4.0, true)", got, ok)
	}

	if _, ok := parseMutterDisplayScale("no monitors here"); ok {
		t.Fatal("expected invalid mutter output to fail")
	}
}

func TestParseMonitorsXMLScale(t *testing.T) {
	realXML := `<monitors version="2">
  <configuration>
    <layoutmode>logical</layoutmode>
    <logicalmonitor>
      <x>0</x>
      <y>0</y>
      <scale>1.5</scale>
      <primary>yes</primary>
    </logicalmonitor>
  </configuration>
</monitors>`
	if got, ok := parseMonitorsXMLScale([]byte(realXML)); !ok || math.Abs(got-1.5) > 1e-6 {
		t.Fatalf("real monitors.xml = (%v, %v), want (1.5, true)", got, ok)
	}

	multiXML := `<monitors version="2">
  <configuration>
    <logicalmonitor><scale>1.0</scale></logicalmonitor>
    <logicalmonitor><scale>2.0</scale><primary>yes</primary></logicalmonitor>
  </configuration>
</monitors>`
	if got, ok := parseMonitorsXMLScale([]byte(multiXML)); !ok || math.Abs(got-2.0) > 1e-6 {
		t.Fatalf("multi monitors.xml = (%v, %v), want (2.0, true)", got, ok)
	}

	if _, ok := parseMonitorsXMLScale([]byte("<broken")); ok {
		t.Fatal("expected malformed xml to fail")
	}
}

func TestParseKDEGlobalsScale(t *testing.T) {
	data := `[General]
ScaleFactor=3.0

[KScreen]
ScaleFactor=1.25
`
	if got, ok := parseKDEGlobalsScale([]byte(data)); !ok || math.Abs(got-1.25) > 1e-6 {
		t.Fatalf("kdeglobals = (%v, %v), want (1.25, true)", got, ok)
	}
	if _, ok := parseKDEGlobalsScale([]byte("[General]\nScaleFactor=2.0\n")); ok {
		t.Fatal("expected non-KScreen ScaleFactor to be ignored")
	}
	if _, ok := parseKDEGlobalsScale([]byte("[KScreen]\nScaleFactor=0\n")); ok {
		t.Fatal("expected zero ScaleFactor to fail")
	}
}

func TestParseXftDPIScale(t *testing.T) {
	out := "Xcursor.size:\t24\nXft.dpi:\t144\n"
	if got, ok := parseXftDPIScale(out); !ok || math.Abs(got-1.5) > 1e-6 {
		t.Fatalf("xft dpi = (%v, %v), want (1.5, true)", got, ok)
	}
	if got, ok := parseXftDPIScale("Xft.dpi: 24\n"); !ok || math.Abs(got-0.5) > 1e-6 {
		t.Fatalf("xft dpi clamp low = (%v, %v), want (0.5, true)", got, ok)
	}
	if _, ok := parseXftDPIScale("Xcursor.size: 24\n"); ok {
		t.Fatal("expected missing Xft.dpi to fail")
	}
}
