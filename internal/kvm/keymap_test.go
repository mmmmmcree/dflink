package kvm

import (
	"sync"
	"testing"
	"time"
)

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

func TestKeyMapPresetsRulesAndPriority(t *testing.T) {
	if got := MacKeyToCanonical(107); got != KeyScrollLock {
		t.Fatalf("expected mac keycode 107 -> KeyScrollLock, got %d", got)
	}

	// Preset: mac (semantic Ctrl <-> Cmd)
	macMap, err := ParseKeyMapSpec("mac")
	if err != nil {
		t.Fatal(err)
	}
	compiledMac := CompileKeyMap(macMap)
	if ApplyKeyMap(KeyLeftCtrl, false, compiledMac) != KeyLeftMeta || ApplyKeyMap(KeyLeftMeta, false, compiledMac) != KeyLeftCtrl {
		t.Fatalf("mac preset failed: %+v", macMap)
	}

	// Preset: mac-pos (physical thumb Alt/Opt <-> Cmd/Meta) + custom rule
	combo, err := ParseKeyMapSpec("mac-pos,capslock=ctrl")
	if err != nil {
		t.Fatal(err)
	}
	compiledCombo := CompileKeyMap(combo)
	if ApplyKeyMap(KeyLeftAlt, false, compiledCombo) != KeyLeftMeta ||
		ApplyKeyMap(KeyLeftMeta, false, compiledCombo) != KeyLeftAlt ||
		ApplyKeyMap(KeyCapsLock, false, compiledCombo) != KeyLeftCtrl {
		t.Fatalf("combo keymap failed: %+v", combo)
	}
	// Explicit keyMap entry overrides swapCmdCtrl so keys are never double-swapped.
	if ApplyKeyMap(KeyLeftMeta, true, compiledCombo) != KeyLeftAlt {
		t.Fatalf("expected explicit key_map to override swapCmdCtrl")
	}

	// Clearing preset
	if cleared, err := ParseKeyMapSpec("none"); err != nil || cleared != nil {
		t.Fatalf("expected nil map for none, got (%+v, %v)", cleared, err)
	}

	// Invalid key name rejected
	if _, err := ParseKeyMapSpec("bogus=lctrl"); err == nil {
		t.Fatalf("expected error on unknown key name")
	}

	// Preset: win-compat (mode stored in _mode, excluded from CompileKeyMap)
	wc, err := ParseKeyMapSpec("win-compat,capslock=lctrl")
	if err != nil {
		t.Fatal(err)
	}
	if KeyMapMode(wc) != KeyMapModeWinCompat {
		t.Fatalf("KeyMapMode = %q, want %q", KeyMapMode(wc), KeyMapModeWinCompat)
	}
	if got := FormatKeyMap(wc); got != "win-compat,capslock=lctrl" {
		t.Fatalf("FormatKeyMap = %q, want win-compat,capslock=lctrl", got)
	}
	compiledWC := CompileKeyMap(wc)
	if len(compiledWC) != 1 || compiledWC[KeyCapsLock] != KeyLeftCtrl {
		t.Fatalf("CompileKeyMap should skip %q, got %+v", KeyMapModeKey, compiledWC)
	}
	validatedWC, err := ValidateKeyMap(wc)
	if err != nil || KeyMapMode(validatedWC) != KeyMapModeWinCompat {
		t.Fatalf("ValidateKeyMap(win-compat) = (%+v, %v)", validatedWC, err)
	}
	if _, err := ValidateKeyMap(map[string]string{KeyMapModeKey: "unknown"}); err == nil {
		t.Fatalf("expected error on unknown key_map mode")
	}
}

func TestEdgeMaskStateAndAsyncTextWriter(t *testing.T) {
	var em EdgeMaskState
	if em.Active() != AllEdgesMask {
		t.Fatalf("expected default AllEdgesMask, got %#x", em.Active())
	}
	em.Set(EdgeBit(EdgeLeft))
	if em.Active() != EdgeBit(EdgeLeft) {
		t.Fatalf("expected EdgeLeft mask, got %#x", em.Active())
	}

	var aw AsyncTextWriter
	var mu sync.Mutex
	var got []string
	done := make(chan struct{})
	started := make(chan struct{})
	aw.Enqueue("first", func(s string) error {
		close(started)
		time.Sleep(40 * time.Millisecond)
		mu.Lock()
		got = append(got, s)
		mu.Unlock()
		return nil
	}, nil)
	<-started
	aw.Enqueue("stale", func(s string) error {
		mu.Lock()
		got = append(got, s)
		mu.Unlock()
		return nil
	}, nil)
	aw.Enqueue("latest", func(s string) error {
		mu.Lock()
		got = append(got, s)
		mu.Unlock()
		close(done)
		return nil
	}, nil)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for AsyncTextWriter")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != "first" || got[1] != "latest" {
		t.Fatalf("expected coalesced writes [first latest], got %v", got)
	}
}
