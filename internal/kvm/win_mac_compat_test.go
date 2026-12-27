package kvm

import "testing"

func findKeyDown(acts []macSynthAction) (macSynthAction, bool) {
	for _, a := range acts {
		if a.Kind == macActKeyDown {
			return a, true
		}
	}
	return macSynthAction{}, false
}

func findKeyUp(acts []macSynthAction) (macSynthAction, bool) {
	for _, a := range acts {
		if a.Kind == macActKeyUp {
			return a, true
		}
	}
	return macSynthAction{}, false
}

func TestWinMacCompatCtrlAndEditingShortcuts(t *testing.T) {
	cases := []struct {
		name     string
		mods     []uint16
		key      uint16
		wantKey  uint16
		wantMods uint8
	}{
		{"Ctrl+C copy", []uint16{KeyLeftCtrl}, KeyC, KeyC, winMacModCmd},
		{"Ctrl+V paste", []uint16{KeyLeftCtrl}, KeyV, KeyV, winMacModCmd},
		{"Ctrl+A select all", []uint16{KeyLeftCtrl}, KeyA, KeyA, winMacModCmd},
		{"Ctrl+S save", []uint16{KeyLeftCtrl}, KeyS, KeyS, winMacModCmd},
		{"Ctrl+Y redo", []uint16{KeyLeftCtrl}, KeyY, KeyZ, winMacModCmd | winMacModShift},
		{"Ctrl+Shift+C SIGINT", []uint16{KeyLeftCtrl, KeyLeftShift}, KeyC, KeyC, winMacModCtrl},
		{"Win+C SIGINT", []uint16{KeyLeftMeta}, KeyC, KeyC, winMacModCtrl},
		{"Ctrl+Tab stays Ctrl+Tab", []uint16{KeyLeftCtrl}, KeyTab, KeyTab, winMacModCtrl},
		{"Ctrl+Left word left", []uint16{KeyLeftCtrl}, KeyLeft, KeyLeft, winMacModOpt},
		{"Ctrl+Right word right", []uint16{KeyLeftCtrl}, KeyRight, KeyRight, winMacModOpt},
		{"Ctrl+Backspace delete word", []uint16{KeyLeftCtrl}, KeyBackspace, KeyBackspace, winMacModOpt},
		{"Home line start", nil, KeyHome, KeyLeft, winMacModCmd},
		{"End line end", nil, KeyEnd, KeyRight, winMacModCmd},
		{"Ctrl+Home doc start", []uint16{KeyLeftCtrl}, KeyHome, KeyUp, winMacModCmd},
		{"Ctrl+End doc end", []uint16{KeyLeftCtrl}, KeyEnd, KeyDown, winMacModCmd},
		{"Alt+F4 quit", []uint16{KeyLeftAlt}, KeyF4, KeyQ, winMacModCmd},
		{"Alt+Left back", []uint16{KeyLeftAlt}, KeyLeft, KeyLeftBrace, winMacModCmd},
		{"Alt+Right forward", []uint16{KeyLeftAlt}, KeyRight, KeyRightBrace, winMacModCmd},
		{"Ctrl+Alt+Del force quit", []uint16{KeyLeftCtrl, KeyLeftAlt}, KeyDelete, KeyEsc, winMacModCmd | winMacModOpt},
		{"Win+L lock", []uint16{KeyLeftMeta}, KeyL, KeyQ, winMacModCtrl | winMacModCmd},
		{"Win+Shift+S screenshot", []uint16{KeyLeftMeta, KeyLeftShift}, KeyS, Key4, winMacModCmd | winMacModShift},
		{"Win+D desktop", []uint16{KeyLeftMeta}, KeyD, KeyF11, 0},
		{"Win+Tab mission control", []uint16{KeyLeftMeta}, KeyTab, KeyUp, winMacModCtrl},
		{"Win+Left rectangle", []uint16{KeyLeftMeta}, KeyLeft, KeyLeft, winMacModCtrl | winMacModOpt},
		{"Win+Right rectangle", []uint16{KeyLeftMeta}, KeyRight, KeyRight, winMacModCtrl | winMacModOpt},
		{"Win+Up rectangle", []uint16{KeyLeftMeta}, KeyUp, KeyUp, winMacModCtrl | winMacModOpt},
		{"Win+Down rectangle", []uint16{KeyLeftMeta}, KeyDown, KeyDown, winMacModCtrl | winMacModOpt},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tr := newWinMacTranslator()
			now := int64(1000)
			for _, m := range tc.mods {
				tr.HandleKey(m, true, now, false)
				now += 10
			}
			acts := tr.HandleKey(tc.key, true, now, false)
			kd, ok := findKeyDown(acts)
			if !ok || kd.Key != tc.wantKey || kd.Mods != tc.wantMods {
				t.Fatalf("keydown got (%+v, ok=%v), want (key=%d, mods=%#x)", kd, ok, tc.wantKey, tc.wantMods)
			}
			// Release modifiers BEFORE letter key; letter key-up must still release translated key.
			for _, m := range tc.mods {
				tr.HandleKey(m, false, now+10, false)
			}
			upActs := tr.HandleKey(tc.key, false, now+20, false)
			ku, ok := findKeyUp(upActs)
			if !ok || ku.Key != tc.wantKey {
				t.Fatalf("keyup got (%+v, ok=%v), want key=%d", ku, ok, tc.wantKey)
			}
			if tr.emittedMods != 0 || len(tr.activeKeys) != 0 {
				t.Fatalf("leftover state: emittedMods=%#x activeKeys=%+v", tr.emittedMods, tr.activeKeys)
			}
		})
	}
}

func TestWinMacCompatAltTabHoldsCmdUntilAltReleased(t *testing.T) {
	tr := newWinMacTranslator()
	tr.HandleKey(KeyLeftAlt, true, 100, false)
	acts := tr.HandleKey(KeyTab, true, 120, false)
	kd, ok := findKeyDown(acts)
	if !ok || kd.Key != KeyTab || kd.Mods != winMacModCmd {
		t.Fatalf("Alt+Tab down got %+v, want Tab+Cmd", kd)
	}
	tr.HandleKey(KeyTab, false, 150, false)
	if tr.emittedMods != winMacModCmd || !tr.altTabActive {
		t.Fatalf("expected Cmd held during Alt+Tab, got mods=%#x active=%v", tr.emittedMods, tr.altTabActive)
	}
	// Shift+Tab inside switcher
	tr.HandleKey(KeyLeftShift, true, 180, false)
	acts2 := tr.HandleKey(KeyTab, true, 190, false)
	kd2, ok := findKeyDown(acts2)
	if !ok || kd2.Key != KeyTab || kd2.Mods != (winMacModCmd|winMacModShift) {
		t.Fatalf("Alt+Shift+Tab got %+v, want Tab+Cmd+Shift", kd2)
	}
	tr.HandleKey(KeyTab, false, 200, false)
	tr.HandleKey(KeyLeftShift, false, 210, false)
	if tr.emittedMods != winMacModCmd {
		t.Fatalf("expected Cmd still held after Shift release, got %#x", tr.emittedMods)
	}
	tr.HandleKey(KeyLeftAlt, false, 250, false)
	if tr.emittedMods != 0 || tr.altTabActive {
		t.Fatalf("expected Cmd released after Alt up, got mods=%#x active=%v", tr.emittedMods, tr.altTabActive)
	}
}

func TestWinMacCompatTapsFinderAndReset(t *testing.T) {
	tr := newWinMacTranslator()

	// Win tap alone -> Cmd+Space
	tr.HandleKey(KeyLeftMeta, true, 100, false)
	acts := tr.HandleKey(KeyLeftMeta, false, 200, false)
	if len(acts) != 1 || acts[0].Kind != macActTapChord || acts[0].Key != KeySpace || acts[0].Mods != winMacModCmd {
		t.Fatalf("Win tap got %+v, want Cmd+Space tap", acts)
	}

	// Shift tap alone -> Ctrl+Space
	tr.HandleKey(KeyLeftShift, true, 400, false)
	acts = tr.HandleKey(KeyLeftShift, false, 500, false)
	foundTap := false
	for _, a := range acts {
		if a.Kind == macActTapChord && a.Key == KeySpace && a.Mods == winMacModCtrl {
			foundTap = true
		}
	}
	if !foundTap {
		t.Fatalf("Shift tap got %+v, want Ctrl+Space tap", acts)
	}

	// Shift+Click cancels tap
	tr.HandleKey(KeyLeftShift, true, 700, false)
	tr.OnMouseButton()
	acts = tr.HandleKey(KeyLeftShift, false, 750, false)
	for _, a := range acts {
		if a.Kind == macActTapChord {
			t.Fatalf("Shift+Click should not emit tap chord, got %+v", acts)
		}
	}

	// Win+E emits open Finder
	tr.HandleKey(KeyLeftMeta, true, 900, false)
	acts = tr.HandleKey(KeyE, true, 920, false)
	if len(acts) != 1 || acts[0].Kind != macActOpenFinder {
		t.Fatalf("Win+E got %+v, want macActOpenFinder", acts)
	}
	tr.HandleKey(KeyE, false, 950, false)
	if rel := tr.HandleKey(KeyLeftMeta, false, 980, false); len(rel) != 0 {
		t.Fatalf("Win release after Win+E emitted unexpected %+v", rel)
	}

	// Reset releases stuck keys and modifiers
	tr.HandleKey(KeyLeftCtrl, true, 1200, false)
	tr.HandleKey(KeyA, true, 1210, false)
	res := tr.Reset()
	if ku, ok := findKeyUp(res); !ok || ku.Key != KeyA {
		t.Fatalf("Reset did not release KeyA: %+v", res)
	}
	if tr.emittedMods != 0 || len(tr.activeKeys) != 0 {
		t.Fatalf("Reset left state: mods=%#x keys=%+v", tr.emittedMods, tr.activeKeys)
	}
}

func TestWinMacCompatVSCodeVimAndCtrlQ(t *testing.T) {
	// Ctrl+Q and Ctrl+Shift+Q always stay Ctrl globally (never Cmd+Q quit).
	for _, isVS := range []bool{false, true} {
		tr := newWinMacTranslator()
		tr.HandleKey(KeyLeftCtrl, true, 100, isVS)
		if kd, ok := findKeyDown(tr.HandleKey(KeyQ, true, 110, isVS)); !ok || kd.Key != KeyQ || kd.Mods != winMacModCtrl {
			t.Fatalf("Ctrl+Q (isVSCode=%v) got (%+v, ok=%v), want Ctrl+Q", isVS, kd, ok)
		}
		tr.HandleKey(KeyQ, false, 120, isVS)
		tr.HandleKey(KeyLeftShift, true, 130, isVS)
		if kd, ok := findKeyDown(tr.HandleKey(KeyQ, true, 140, isVS)); !ok || kd.Key != KeyQ || kd.Mods != (winMacModCtrl|winMacModShift) {
			t.Fatalf("Ctrl+Shift+Q (isVSCode=%v) got (%+v, ok=%v), want Ctrl+Shift+Q", isVS, kd, ok)
		}
	}

	// VSCodeVim <C-h/l/j/k/n/w/e/r> pass through as Ctrl inside VS Code, Cmd outside.
	for _, k := range []uint16{KeyH, KeyL, KeyJ, KeyK, KeyN, KeyW, KeyE, KeyR} {
		trVS := newWinMacTranslator()
		trVS.HandleKey(KeyLeftCtrl, true, 100, true)
		if kd, ok := findKeyDown(trVS.HandleKey(k, true, 110, true)); !ok || kd.Key != k || kd.Mods != winMacModCtrl {
			t.Fatalf("VSCode Ctrl+%d got (%+v, ok=%v), want Ctrl", k, kd, ok)
		}
		trOther := newWinMacTranslator()
		trOther.HandleKey(KeyLeftCtrl, true, 100, false)
		if kd, ok := findKeyDown(trOther.HandleKey(k, true, 110, false)); !ok || kd.Key != k || kd.Mods != winMacModCmd {
			t.Fatalf("non-VSCode Ctrl+%d got (%+v, ok=%v), want Cmd", k, kd, ok)
		}
	}

	// Standard copy/paste/cut/undo/select-all/save remain Cmd inside VS Code.
	for _, k := range []uint16{KeyC, KeyV, KeyX, KeyZ, KeyA, KeyS} {
		trVS := newWinMacTranslator()
		trVS.HandleKey(KeyLeftCtrl, true, 100, true)
		if kd, ok := findKeyDown(trVS.HandleKey(k, true, 110, true)); !ok || kd.Key != k || kd.Mods != winMacModCmd {
			t.Fatalf("VSCode Ctrl+%d got (%+v, ok=%v), want Cmd", k, kd, ok)
		}
	}
}
