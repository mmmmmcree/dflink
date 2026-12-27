package kvm

const (
	winMacModShift uint8 = 1 << 0
	winMacModCtrl  uint8 = 1 << 1
	winMacModOpt   uint8 = 1 << 2
	winMacModCmd   uint8 = 1 << 3

	winMacTapMaxMs int64 = 280
)

type macSynthActionKind uint8

const (
	macActModFlags macSynthActionKind = iota
	macActKeyDown
	macActKeyUp
	macActTapChord
	macActOpenFinder
)

type macSynthAction struct {
	Kind   macSynthActionKind
	Key    uint16
	Mods   uint8
	ModKey uint16
}

type winMacActiveKey struct {
	outKey  uint16
	outMods uint8
}

type winMacTranslator struct {
	lCtrl, rCtrl   bool
	lShift, rShift bool
	lAlt, rAlt     bool
	lWin, rWin     bool

	altTabActive bool

	winTapCandidate   bool
	winTapDownMs      int64
	shiftTapCandidate bool
	shiftTapDownMs    int64

	emittedMods uint8
	activeKeys  map[uint16]winMacActiveKey
}

func newWinMacTranslator() *winMacTranslator {
	return &winMacTranslator{
		activeKeys: make(map[uint16]winMacActiveKey),
	}
}

func (t *winMacTranslator) ctrlDown() bool  { return t.lCtrl || t.rCtrl }
func (t *winMacTranslator) shiftDown() bool { return t.lShift || t.rShift }
func (t *winMacTranslator) altDown() bool   { return t.lAlt || t.rAlt }
func (t *winMacTranslator) winDown() bool   { return t.lWin || t.rWin }

func (t *winMacTranslator) baselineMods() uint8 {
	if t.altTabActive {
		m := winMacModCmd
		if t.shiftDown() {
			m |= winMacModShift
		}
		return m
	}
	var m uint8
	if t.ctrlDown() {
		m |= winMacModCmd
	}
	if t.altDown() {
		m |= winMacModOpt
	}
	if t.shiftDown() {
		m |= winMacModShift
	}
	return m
}

// MouseModFlags returns the active translated macOS modifier mask for mouse/scroll events.
func (t *winMacTranslator) MouseModFlags() uint8 {
	return t.baselineMods()
}

// OnMouseButton cancels pending Win/Shift tap-alone triggers so Shift+Click or Win+Click never fires them.
func (t *winMacTranslator) OnMouseButton() {
	t.winTapCandidate = false
	t.shiftTapCandidate = false
}

func winMacModCanonicalKey(bit uint8) uint16 {
	switch bit {
	case winMacModShift:
		return KeyLeftShift
	case winMacModCtrl:
		return KeyLeftCtrl
	case winMacModOpt:
		return KeyLeftAlt
	case winMacModCmd:
		return KeyLeftMeta
	default:
		return 0
	}
}

func (t *winMacTranslator) syncMods(target uint8, out *[]macSynthAction) {
	if target == t.emittedMods {
		return
	}
	diff := t.emittedMods ^ target
	// Emit releases before presses to reduce transient conflicting chords.
	for _, bit := range []uint8{winMacModShift, winMacModCtrl, winMacModOpt, winMacModCmd} {
		if diff&bit != 0 && (target&bit) == 0 {
			t.emittedMods &^= bit
			*out = append(*out, macSynthAction{
				Kind:   macActModFlags,
				Mods:   t.emittedMods,
				ModKey: winMacModCanonicalKey(bit),
			})
		}
	}
	for _, bit := range []uint8{winMacModShift, winMacModCtrl, winMacModOpt, winMacModCmd} {
		if diff&bit != 0 && (target&bit) != 0 {
			t.emittedMods |= bit
			*out = append(*out, macSynthAction{
				Kind:   macActModFlags,
				Mods:   t.emittedMods,
				ModKey: winMacModCanonicalKey(bit),
			})
		}
	}
}

// HandleKey translates a Windows-style physical key event into macOS synthesized actions.
// When isVSCode is true, VSCodeVim normal-mode <C-h/l/j/k/n/w/e/r> chords pass through as real Ctrl.
func (t *winMacTranslator) HandleKey(code uint16, down bool, nowMs int64, isVSCode bool) []macSynthAction {
	var out []macSynthAction

	switch code {
	case KeyLeftCtrl, KeyRightCtrl:
		t.winTapCandidate = false
		t.shiftTapCandidate = false
		if code == KeyLeftCtrl {
			t.lCtrl = down
		} else {
			t.rCtrl = down
		}
		t.syncMods(t.baselineMods(), &out)
		return out

	case KeyLeftAlt, KeyRightAlt:
		t.winTapCandidate = false
		t.shiftTapCandidate = false
		if code == KeyLeftAlt {
			t.lAlt = down
		} else {
			t.rAlt = down
		}
		if !t.altDown() && t.altTabActive {
			t.altTabActive = false
		}
		t.syncMods(t.baselineMods(), &out)
		return out

	case KeyLeftMeta, KeyRightMeta:
		wasDown := t.winDown()
		t.shiftTapCandidate = false
		if code == KeyLeftMeta {
			t.lWin = down
		} else {
			t.rWin = down
		}
		if down {
			if !wasDown && !t.ctrlDown() && !t.altDown() && !t.shiftDown() {
				t.winTapCandidate = true
				t.winTapDownMs = nowMs
			} else {
				t.winTapCandidate = false
			}
			t.syncMods(t.baselineMods(), &out)
			return out
		}
		fireSpotlight := !t.winDown() && t.winTapCandidate && (nowMs-t.winTapDownMs) <= winMacTapMaxMs
		if !t.winDown() {
			t.winTapCandidate = false
		}
		t.syncMods(t.baselineMods(), &out)
		if fireSpotlight {
			out = append(out, macSynthAction{
				Kind: macActTapChord,
				Key:  KeySpace,
				Mods: winMacModCmd,
			})
		}
		return out

	case KeyLeftShift, KeyRightShift:
		wasDown := t.shiftDown()
		t.winTapCandidate = false
		if code == KeyLeftShift {
			t.lShift = down
		} else {
			t.rShift = down
		}
		if down {
			if !wasDown && !t.ctrlDown() && !t.altDown() && !t.winDown() {
				t.shiftTapCandidate = true
				t.shiftTapDownMs = nowMs
			} else {
				t.shiftTapCandidate = false
			}
			t.syncMods(t.baselineMods(), &out)
			return out
		}
		fireIME := !t.shiftDown() && t.shiftTapCandidate && (nowMs-t.shiftTapDownMs) <= winMacTapMaxMs
		if !t.shiftDown() {
			t.shiftTapCandidate = false
		}
		t.syncMods(t.baselineMods(), &out)
		if fireIME {
			out = append(out, macSynthAction{
				Kind: macActTapChord,
				Key:  KeySpace,
				Mods: winMacModCtrl,
			})
		}
		return out
	}

	// Non-modifier key cancels tap-alone candidates.
	t.winTapCandidate = false
	t.shiftTapCandidate = false

	if !down {
		ak, ok := t.activeKeys[code]
		if ok {
			delete(t.activeKeys, code)
			if ak.outKey != 0 {
				out = append(out, macSynthAction{
					Kind: macActKeyUp,
					Key:  ak.outKey,
					Mods: ak.outMods,
				})
			}
		}
		t.syncMods(t.baselineMods(), &out)
		return out
	}

	var shiftBit uint8
	if t.shiftDown() {
		shiftBit = winMacModShift
	}
	ctrl := t.ctrlDown()
	alt := t.altDown()
	win := t.winDown()

	var outKey uint16
	var outMods uint8

	switch {
	case t.altTabActive:
		outKey = code
		outMods = winMacModCmd | shiftBit

	case win && !ctrl && !alt:
		switch code {
		case KeyS:
			if t.shiftDown() {
				outKey = Key4
				outMods = winMacModCmd | winMacModShift
			} else {
				outKey = KeySpace
				outMods = winMacModCmd
			}
		case KeyR:
			outKey = KeySpace
			outMods = winMacModCmd
		case KeyL:
			outKey = KeyQ
			outMods = winMacModCtrl | winMacModCmd
		case KeyTab:
			outKey = KeyUp
			outMods = winMacModCtrl
		case KeyD:
			outKey = KeyF11
			outMods = 0
		case KeyE:
			out = append(out, macSynthAction{Kind: macActOpenFinder})
			return out
		case KeyM:
			outKey = KeyM
			outMods = winMacModCmd
		case KeySpace:
			outKey = KeySpace
			outMods = winMacModCtrl
		case KeyC:
			outKey = KeyC
			outMods = winMacModCtrl
		case KeyLeft:
			outKey = KeyLeft
			outMods = winMacModCtrl | winMacModOpt
		case KeyRight:
			outKey = KeyRight
			outMods = winMacModCtrl | winMacModOpt
		case KeyUp:
			outKey = KeyUp
			outMods = winMacModCtrl | winMacModOpt
		case KeyDown:
			outKey = KeyDown
			outMods = winMacModCtrl | winMacModOpt
		default:
			outKey = code
			outMods = winMacModCtrl | shiftBit
		}

	case alt && !ctrl && !win:
		switch code {
		case KeyTab:
			t.altTabActive = true
			outKey = KeyTab
			outMods = winMacModCmd | shiftBit
		case KeyF4:
			outKey = KeyQ
			outMods = winMacModCmd
		case KeyLeft:
			outKey = KeyLeftBrace
			outMods = winMacModCmd
		case KeyRight:
			outKey = KeyRightBrace
			outMods = winMacModCmd
		case KeySpace:
			outKey = KeySpace
			outMods = winMacModCmd
		default:
			outKey = code
			outMods = winMacModOpt | shiftBit
		}

	case ctrl && !win:
		switch {
		case alt && code == KeyDelete:
			outKey = KeyEsc
			outMods = winMacModCmd | winMacModOpt
		case code == KeyTab:
			outKey = KeyTab
			outMods = winMacModCtrl | shiftBit
		case code == KeyPageUp:
			outKey = KeyPageUp
			outMods = winMacModCtrl | shiftBit
		case code == KeyPageDown:
			outKey = KeyPageDown
			outMods = winMacModCtrl | shiftBit
		case code == KeySpace:
			outKey = KeySpace
			outMods = winMacModCtrl | shiftBit
		case !alt && code == KeyQ:
			outKey = KeyQ
			outMods = winMacModCtrl | shiftBit
		case isVSCode && !alt && !t.shiftDown() && isVSCodeVimCtrlKey(code):
			outKey = code
			outMods = winMacModCtrl
		case !alt && t.shiftDown() && code == KeyC:
			outKey = KeyC
			outMods = winMacModCtrl
		case !alt && !t.shiftDown() && code == KeyY:
			outKey = KeyZ
			outMods = winMacModCmd | winMacModShift
		case !alt && code == KeyLeft:
			outKey = KeyLeft
			outMods = winMacModOpt | shiftBit
		case !alt && code == KeyRight:
			outKey = KeyRight
			outMods = winMacModOpt | shiftBit
		case !alt && code == KeyBackspace:
			outKey = KeyBackspace
			outMods = winMacModOpt
		case !alt && code == KeyDelete:
			outKey = KeyDelete
			outMods = winMacModOpt
		case !alt && code == KeyHome:
			outKey = KeyUp
			outMods = winMacModCmd | shiftBit
		case !alt && code == KeyEnd:
			outKey = KeyDown
			outMods = winMacModCmd | shiftBit
		default:
			outKey = code
			outMods = winMacModCmd | shiftBit
			if alt {
				outMods |= winMacModOpt
			}
		}

	default:
		switch code {
		case KeyHome:
			outKey = KeyLeft
			outMods = winMacModCmd | shiftBit
		case KeyEnd:
			outKey = KeyRight
			outMods = winMacModCmd | shiftBit
		default:
			outKey = code
			outMods = shiftBit
		}
	}

	t.syncMods(outMods, &out)
	t.activeKeys[code] = winMacActiveKey{outKey: outKey, outMods: outMods}
	out = append(out, macSynthAction{
		Kind: macActKeyDown,
		Key:  outKey,
		Mods: outMods,
	})
	return out
}

// Reset releases all active translated keys and modifier flags.
func (t *winMacTranslator) Reset() []macSynthAction {
	var out []macSynthAction
	for code, ak := range t.activeKeys {
		delete(t.activeKeys, code)
		if ak.outKey != 0 {
			out = append(out, macSynthAction{
				Kind: macActKeyUp,
				Key:  ak.outKey,
				Mods: ak.outMods,
			})
		}
	}
	t.lCtrl, t.rCtrl = false, false
	t.lShift, t.rShift = false, false
	t.lAlt, t.rAlt = false, false
	t.lWin, t.rWin = false, false
	t.altTabActive = false
	t.winTapCandidate = false
	t.shiftTapCandidate = false
	t.syncMods(0, &out)
	return out
}

func isVSCodeVimCtrlKey(code uint16) bool {
	switch code {
	case KeyH, KeyL, KeyJ, KeyK, KeyN, KeyW, KeyE, KeyR:
		return true
	default:
		return false
	}
}
