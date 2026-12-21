package kvm

import "testing"

func TestKeymapRoundTripsAndSwap(t *testing.T) {
	for canon, spec := range canonicalToWinScan {
		if canon == KeyPause {
			continue
		}
		var vk uint16
		switch canon {
		case KeyNumLock:
			vk = 0x90
		case KeyScrollLock:
			vk = 0x91
		case KeySysRq:
			vk = 0x2C
		}
		got := WinScanToCanonical(spec.scan, spec.extended, vk)
		if got != canon {
			t.Fatalf("win roundtrip failed for canon=%d spec=%+v: got=%d", canon, spec, got)
		}
	}

	for canon, macCode := range canonicalToMac {
		if got := MacKeyToCanonical(macCode); got != canon {
			t.Fatalf("mac roundtrip failed for canon=%d mac=%d: got=%d", canon, macCode, got)
		}
	}

	if ApplySwapCmdCtrl(KeyLeftCtrl, true) != KeyLeftMeta || ApplySwapCmdCtrl(KeyLeftMeta, true) != KeyLeftCtrl {
		t.Fatalf("swap cmd/ctrl failed")
	}
	if ApplySwapCmdCtrl(KeyRightCtrl, true) != KeyRightMeta || ApplySwapCmdCtrl(KeyRightMeta, true) != KeyRightCtrl {
		t.Fatalf("swap right cmd/ctrl failed")
	}
	if ApplySwapCmdCtrl(KeyA, true) != KeyA {
		t.Fatalf("swap should not affect regular keys")
	}
}

func TestInputEventCodec(t *testing.T) {
	events := []InputEvent{
		{Type: InputMouseMoveRel, DX: -15, DY: 42},
		{Type: InputMouseMoveAbs, NX: 32768, NY: 1024},
		{Type: InputMouseButton, Button: ButtonLeft, Down: true},
		{Type: InputMouseButton, Button: ButtonRight, Down: false},
		{Type: InputMouseWheel, DX: -120, DY: 120},
		{Type: InputKey, Code: KeyA, Down: true},
		{Type: InputKey, Code: KeyLeftMeta, Down: false},
	}
	for _, ev := range events {
		enc := EncodeInputEvent(ev)
		dec, err := DecodeInputEvent(enc)
		if err != nil {
			t.Fatalf("decode failed for %+v: %v", ev, err)
		}
		if dec != ev {
			t.Fatalf("mismatch: want %+v got %+v", ev, dec)
		}
	}
}

func TestRectEdgeMath(t *testing.T) {
	r := Rect{X: 0, Y: 0, W: 1920, H: 1080}
	if p := r.EdgeNormPos(EdgeRight, 1919, 540); p < 0.49 || p > 0.51 {
		t.Fatalf("unexpected norm pos %f", p)
	}
	x, y := r.EdgeEntryPoint(EdgeLeft, 0.5, 6)
	if x != 6 || y < 530 || y > 550 {
		t.Fatalf("unexpected left entry (%d,%d)", x, y)
	}
	x, y = r.EdgeEntryPoint(EdgeRight, 0.5, 6)
	if x != 1913 || y < 530 || y > 550 {
		t.Fatalf("unexpected right entry (%d,%d)", x, y)
	}
	if OppositeEdge(EdgeLeft) != EdgeRight || OppositeEdge(EdgeUp) != EdgeDown {
		t.Fatalf("OppositeEdge mismatch")
	}
}
