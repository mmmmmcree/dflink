package kvm

import (
	"fmt"
	"sort"
	"strings"
)

// Canonical keycodes match Linux evdev physical key codes (linux/input-event-codes.h).
const (
	KeyReserved   uint16 = 0
	KeyEsc        uint16 = 1
	Key1          uint16 = 2
	Key2          uint16 = 3
	Key3          uint16 = 4
	Key4          uint16 = 5
	Key5          uint16 = 6
	Key6          uint16 = 7
	Key7          uint16 = 8
	Key8          uint16 = 9
	Key9          uint16 = 10
	Key0          uint16 = 11
	KeyMinus      uint16 = 12
	KeyEqual      uint16 = 13
	KeyBackspace  uint16 = 14
	KeyTab        uint16 = 15
	KeyQ          uint16 = 16
	KeyW          uint16 = 17
	KeyE          uint16 = 18
	KeyR          uint16 = 19
	KeyT          uint16 = 20
	KeyY          uint16 = 21
	KeyU          uint16 = 22
	KeyI          uint16 = 23
	KeyO          uint16 = 24
	KeyP          uint16 = 25
	KeyLeftBrace  uint16 = 26
	KeyRightBrace uint16 = 27
	KeyEnter      uint16 = 28
	KeyLeftCtrl   uint16 = 29
	KeyA          uint16 = 30
	KeyS          uint16 = 31
	KeyD          uint16 = 32
	KeyF          uint16 = 33
	KeyG          uint16 = 34
	KeyH          uint16 = 35
	KeyJ          uint16 = 36
	KeyK          uint16 = 37
	KeyL          uint16 = 38
	KeySemicolon  uint16 = 39
	KeyApostrophe uint16 = 40
	KeyGrave      uint16 = 41
	KeyLeftShift  uint16 = 42
	KeyBackslash  uint16 = 43
	KeyZ          uint16 = 44
	KeyX          uint16 = 45
	KeyC          uint16 = 46
	KeyV          uint16 = 47
	KeyB          uint16 = 48
	KeyN          uint16 = 49
	KeyM          uint16 = 50
	KeyComma      uint16 = 51
	KeyDot        uint16 = 52
	KeySlash      uint16 = 53
	KeyRightShift uint16 = 54
	KeyKPAsterisk uint16 = 55
	KeyLeftAlt    uint16 = 56
	KeySpace      uint16 = 57
	KeyCapsLock   uint16 = 58
	KeyF1         uint16 = 59
	KeyF2         uint16 = 60
	KeyF3         uint16 = 61
	KeyF4         uint16 = 62
	KeyF5         uint16 = 63
	KeyF6         uint16 = 64
	KeyF7         uint16 = 65
	KeyF8         uint16 = 66
	KeyF9         uint16 = 67
	KeyF10        uint16 = 68
	KeyNumLock    uint16 = 69
	KeyScrollLock uint16 = 70
	KeyKP7        uint16 = 71
	KeyKP8        uint16 = 72
	KeyKP9        uint16 = 73
	KeyKPMinus    uint16 = 74
	KeyKP4        uint16 = 75
	KeyKP5        uint16 = 76
	KeyKP6        uint16 = 77
	KeyKPPlus     uint16 = 78
	KeyKP1        uint16 = 79
	KeyKP2        uint16 = 80
	KeyKP3        uint16 = 81
	KeyKP0        uint16 = 82
	KeyKPDot      uint16 = 83
	Key102nd      uint16 = 86
	KeyF11        uint16 = 87
	KeyF12        uint16 = 88
	KeyKPEnter    uint16 = 96
	KeyRightCtrl  uint16 = 97
	KeyKPSlash    uint16 = 98
	KeySysRq      uint16 = 99
	KeyRightAlt   uint16 = 100
	KeyHome       uint16 = 102
	KeyUp         uint16 = 103
	KeyPageUp     uint16 = 104
	KeyLeft       uint16 = 105
	KeyRight      uint16 = 106
	KeyEnd        uint16 = 107
	KeyDown       uint16 = 108
	KeyPageDown   uint16 = 109
	KeyInsert     uint16 = 110
	KeyDelete     uint16 = 111
	KeyPause      uint16 = 119
	KeyLeftMeta   uint16 = 125
	KeyRightMeta  uint16 = 126
	KeyMenu       uint16 = 127
)

type winScanSpec struct {
	scan     uint16
	extended bool
}

var canonicalToWinScan = map[uint16]winScanSpec{
	KeyEsc:        {0x01, false},
	Key1:          {0x02, false},
	Key2:          {0x03, false},
	Key3:          {0x04, false},
	Key4:          {0x05, false},
	Key5:          {0x06, false},
	Key6:          {0x07, false},
	Key7:          {0x08, false},
	Key8:          {0x09, false},
	Key9:          {0x0A, false},
	Key0:          {0x0B, false},
	KeyMinus:      {0x0C, false},
	KeyEqual:      {0x0D, false},
	KeyBackspace:  {0x0E, false},
	KeyTab:        {0x0F, false},
	KeyQ:          {0x10, false},
	KeyW:          {0x11, false},
	KeyE:          {0x12, false},
	KeyR:          {0x13, false},
	KeyT:          {0x14, false},
	KeyY:          {0x15, false},
	KeyU:          {0x16, false},
	KeyI:          {0x17, false},
	KeyO:          {0x18, false},
	KeyP:          {0x19, false},
	KeyLeftBrace:  {0x1A, false},
	KeyRightBrace: {0x1B, false},
	KeyEnter:      {0x1C, false},
	KeyLeftCtrl:   {0x1D, false},
	KeyA:          {0x1E, false},
	KeyS:          {0x1F, false},
	KeyD:          {0x20, false},
	KeyF:          {0x21, false},
	KeyG:          {0x22, false},
	KeyH:          {0x23, false},
	KeyJ:          {0x24, false},
	KeyK:          {0x25, false},
	KeyL:          {0x26, false},
	KeySemicolon:  {0x27, false},
	KeyApostrophe: {0x28, false},
	KeyGrave:      {0x29, false},
	KeyLeftShift:  {0x2A, false},
	KeyBackslash:  {0x2B, false},
	KeyZ:          {0x2C, false},
	KeyX:          {0x2D, false},
	KeyC:          {0x2E, false},
	KeyV:          {0x2F, false},
	KeyB:          {0x30, false},
	KeyN:          {0x31, false},
	KeyM:          {0x32, false},
	KeyComma:      {0x33, false},
	KeyDot:        {0x34, false},
	KeySlash:      {0x35, false},
	KeyRightShift: {0x36, false},
	KeyKPAsterisk: {0x37, false},
	KeyLeftAlt:    {0x38, false},
	KeySpace:      {0x39, false},
	KeyCapsLock:   {0x3A, false},
	KeyF1:         {0x3B, false},
	KeyF2:         {0x3C, false},
	KeyF3:         {0x3D, false},
	KeyF4:         {0x3E, false},
	KeyF5:         {0x3F, false},
	KeyF6:         {0x40, false},
	KeyF7:         {0x41, false},
	KeyF8:         {0x42, false},
	KeyF9:         {0x43, false},
	KeyF10:        {0x44, false},
	KeyNumLock:    {0x45, true},
	KeyScrollLock: {0x46, false},
	KeyKP7:        {0x47, false},
	KeyKP8:        {0x48, false},
	KeyKP9:        {0x49, false},
	KeyKPMinus:    {0x4A, false},
	KeyKP4:        {0x4B, false},
	KeyKP5:        {0x4C, false},
	KeyKP6:        {0x4D, false},
	KeyKPPlus:     {0x4E, false},
	KeyKP1:        {0x4F, false},
	KeyKP2:        {0x50, false},
	KeyKP3:        {0x51, false},
	KeyKP0:        {0x52, false},
	KeyKPDot:      {0x53, false},
	Key102nd:      {0x56, false},
	KeyF11:        {0x57, false},
	KeyF12:        {0x58, false},

	// Extended keys (0xE0 prefix)
	KeyKPEnter:   {0x1C, true},
	KeyRightCtrl: {0x1D, true},
	KeyKPSlash:   {0x35, true},
	KeySysRq:     {0x37, true},
	KeyRightAlt:  {0x38, true},
	KeyHome:      {0x47, true},
	KeyUp:        {0x48, true},
	KeyPageUp:    {0x49, true},
	KeyLeft:      {0x4B, true},
	KeyRight:     {0x4D, true},
	KeyEnd:       {0x4F, true},
	KeyDown:      {0x50, true},
	KeyPageDown:  {0x51, true},
	KeyInsert:    {0x52, true},
	KeyDelete:    {0x53, true},
	KeyLeftMeta:  {0x5B, true},
	KeyRightMeta: {0x5C, true},
	KeyMenu:      {0x5D, true},
}

var winScanToCanonical map[winScanSpec]uint16

// macOS virtual CGKeyCode <-> canonical evdev keycode mapping.
var canonicalToMac = map[uint16]uint16{
	KeyA:          0,
	KeyS:          1,
	KeyD:          2,
	KeyF:          3,
	KeyH:          4,
	KeyG:          5,
	KeyZ:          6,
	KeyX:          7,
	KeyC:          8,
	KeyV:          9,
	KeyB:          11,
	KeyQ:          12,
	KeyW:          13,
	KeyE:          14,
	KeyR:          15,
	KeyY:          16,
	KeyT:          17,
	Key1:          18,
	Key2:          19,
	Key3:          20,
	Key4:          21,
	Key6:          22,
	Key5:          23,
	KeyEqual:      24,
	Key9:          25,
	Key7:          26,
	KeyMinus:      27,
	Key8:          28,
	Key0:          29,
	KeyRightBrace: 30,
	KeyO:          31,
	KeyU:          32,
	KeyLeftBrace:  33,
	KeyI:          34,
	KeyP:          35,
	KeyEnter:      36,
	KeyL:          37,
	KeyJ:          38,
	KeyApostrophe: 39,
	KeyK:          40,
	KeySemicolon:  41,
	KeyBackslash:  42,
	KeyComma:      43,
	KeySlash:      44,
	KeyN:          45,
	KeyM:          46,
	KeyDot:        47,
	KeyTab:        48,
	KeySpace:      49,
	KeyGrave:      50,
	KeyBackspace:  51,
	KeyEsc:        53,
	KeyRightMeta:  54,
	KeyLeftMeta:   55,
	KeyLeftShift:  56,
	KeyCapsLock:   57,
	KeyLeftAlt:    58,
	KeyLeftCtrl:   59,
	KeyRightShift: 60,
	KeyRightAlt:   61,
	KeyRightCtrl:  62,
	KeyKPDot:      65,
	Key102nd:      10,
	KeyKPAsterisk: 67,
	KeyKPPlus:     69,
	KeyNumLock:    71,
	KeyScrollLock: 107,
	KeyKPSlash:    75,
	KeyKPEnter:    76,
	KeyKPMinus:    78,
	KeyKP0:        82,
	KeyKP1:        83,
	KeyKP2:        84,
	KeyKP3:        85,
	KeyKP4:        86,
	KeyKP5:        87,
	KeyKP6:        88,
	KeyKP7:        89,
	KeyKP8:        91,
	KeyKP9:        92,
	KeyF5:         96,
	KeyF6:         97,
	KeyF7:         98,
	KeyF3:         99,
	KeyF8:         100,
	KeyF9:         101,
	KeyF11:        103,
	KeyF10:        109,
	KeyF12:        111,
	KeyInsert:     114,
	KeyHome:       115,
	KeyPageUp:     116,
	KeyDelete:     117,
	KeyF4:         118,
	KeyEnd:        119,
	KeyF2:         120,
	KeyPageDown:   121,
	KeyF1:         122,
	KeyLeft:       123,
	KeyRight:      124,
	KeyDown:       125,
	KeyUp:         126,
}

var macToCanonical map[uint16]uint16

func init() {
	winScanToCanonical = make(map[winScanSpec]uint16, len(canonicalToWinScan))
	for canon, spec := range canonicalToWinScan {
		winScanToCanonical[spec] = canon
	}
	macToCanonical = make(map[uint16]uint16, len(canonicalToMac))
	for canon, mc := range canonicalToMac {
		macToCanonical[mc] = canon
	}
}

// WinScanToCanonical translates a Windows hardware scan code + extended flag + virtual key
// into a canonical evdev physical keycode.
func WinScanToCanonical(scan uint16, extended bool, vk uint16) uint16 {
	// Windows reports Pause as VK_PAUSE (0x13) with scan 0x45 (non-extended),
	// and NumLock as VK_NUMLOCK (0x90). Handle both explicitly.
	switch vk {
	case 0x13: // VK_PAUSE
		return KeyPause
	case 0x90: // VK_NUMLOCK
		return KeyNumLock
	case 0x91: // VK_SCROLL
		return KeyScrollLock
	case 0x2C: // VK_SNAPSHOT
		return KeySysRq
	case 0x5B: // VK_LWIN
		return KeyLeftMeta
	case 0x5C: // VK_RWIN
		return KeyRightMeta
	case 0x5D: // VK_APPS
		return KeyMenu
	case 0xA2: // VK_LCONTROL
		return KeyLeftCtrl
	case 0xA3: // VK_RCONTROL
		return KeyRightCtrl
	case 0xA4: // VK_LMENU
		return KeyLeftAlt
	case 0xA5: // VK_RMENU
		return KeyRightAlt
	case 0xA0: // VK_LSHIFT
		return KeyLeftShift
	case 0xA1: // VK_RSHIFT
		return KeyRightShift
	}
	if canon, ok := winScanToCanonical[winScanSpec{scan: scan, extended: extended}]; ok {
		return canon
	}
	return KeyReserved
}

// CanonicalToWinScan translates a canonical evdev keycode into a Windows scan code + extended flag.
func CanonicalToWinScan(code uint16) (scan uint16, extended bool, ok bool) {
	spec, exists := canonicalToWinScan[code]
	if !exists {
		return 0, false, false
	}
	return spec.scan, spec.extended, true
}

// MacKeyToCanonical translates a macOS CGKeyCode into a canonical evdev keycode.
func MacKeyToCanonical(macCode uint16) uint16 {
	return macToCanonical[macCode]
}

// CanonicalToMacKey translates a canonical evdev keycode into a macOS CGKeyCode.
func CanonicalToMacKey(code uint16) (uint16, bool) {
	mc, ok := canonicalToMac[code]
	return mc, ok
}

// ApplySwapCmdCtrl swaps Ctrl and Meta/Cmd keys when swap is enabled.
func ApplySwapCmdCtrl(code uint16, swap bool) uint16 {
	if !swap {
		return code
	}
	switch code {
	case KeyLeftCtrl:
		return KeyLeftMeta
	case KeyLeftMeta:
		return KeyLeftCtrl
	case KeyRightCtrl:
		return KeyRightMeta
	case KeyRightMeta:
		return KeyRightCtrl
	default:
		return code
	}
}

func cloneKeyMapCodes(src map[uint16]uint16) map[uint16]uint16 {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[uint16]uint16, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// CloneKeyMapNames returns a shallow copy of a string key map (nil when empty).
func CloneKeyMapNames(src map[string]string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]string, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

var canonicalKeyNames = map[uint16]string{
	KeyEsc:        "esc",
	Key1:          "1",
	Key2:          "2",
	Key3:          "3",
	Key4:          "4",
	Key5:          "5",
	Key6:          "6",
	Key7:          "7",
	Key8:          "8",
	Key9:          "9",
	Key0:          "0",
	KeyMinus:      "minus",
	KeyEqual:      "equal",
	KeyBackspace:  "backspace",
	KeyTab:        "tab",
	KeyQ:          "q",
	KeyW:          "w",
	KeyE:          "e",
	KeyR:          "r",
	KeyT:          "t",
	KeyY:          "y",
	KeyU:          "u",
	KeyI:          "i",
	KeyO:          "o",
	KeyP:          "p",
	KeyLeftBrace:  "lbrace",
	KeyRightBrace: "rbrace",
	KeyEnter:      "enter",
	KeyLeftCtrl:   "lctrl",
	KeyA:          "a",
	KeyS:          "s",
	KeyD:          "d",
	KeyF:          "f",
	KeyG:          "g",
	KeyH:          "h",
	KeyJ:          "j",
	KeyK:          "k",
	KeyL:          "l",
	KeySemicolon:  "semicolon",
	KeyApostrophe: "apostrophe",
	KeyGrave:      "grave",
	KeyLeftShift:  "lshift",
	KeyBackslash:  "backslash",
	KeyZ:          "z",
	KeyX:          "x",
	KeyC:          "c",
	KeyV:          "v",
	KeyB:          "b",
	KeyN:          "n",
	KeyM:          "m",
	KeyComma:      "comma",
	KeyDot:        "dot",
	KeySlash:      "slash",
	KeyRightShift: "rshift",
	KeyKPAsterisk: "kpasterisk",
	KeyLeftAlt:    "lalt",
	KeySpace:      "space",
	KeyCapsLock:   "capslock",
	KeyF1:         "f1",
	KeyF2:         "f2",
	KeyF3:         "f3",
	KeyF4:         "f4",
	KeyF5:         "f5",
	KeyF6:         "f6",
	KeyF7:         "f7",
	KeyF8:         "f8",
	KeyF9:         "f9",
	KeyF10:        "f10",
	KeyNumLock:    "numlock",
	KeyScrollLock: "scrolllock",
	KeyKP7:        "kp7",
	KeyKP8:        "kp8",
	KeyKP9:        "kp9",
	KeyKPMinus:    "kpminus",
	KeyKP4:        "kp4",
	KeyKP5:        "kp5",
	KeyKP6:        "kp6",
	KeyKPPlus:     "kpplus",
	KeyKP1:        "kp1",
	KeyKP2:        "kp2",
	KeyKP3:        "kp3",
	KeyKP0:        "kp0",
	KeyKPDot:      "kpdot",
	Key102nd:      "102nd",
	KeyF11:        "f11",
	KeyF12:        "f12",
	KeyKPEnter:    "kpenter",
	KeyRightCtrl:  "rctrl",
	KeyKPSlash:    "kpslash",
	KeySysRq:      "sysrq",
	KeyRightAlt:   "ralt",
	KeyHome:       "home",
	KeyUp:         "up",
	KeyPageUp:     "pageup",
	KeyLeft:       "left",
	KeyRight:      "right",
	KeyEnd:        "end",
	KeyDown:       "down",
	KeyPageDown:   "pagedown",
	KeyInsert:     "insert",
	KeyDelete:     "delete",
	KeyPause:      "pause",
	KeyLeftMeta:   "lmeta",
	KeyRightMeta:  "rmeta",
	KeyMenu:       "menu",
}

var nameToCanonicalKey map[string]uint16

func init() {
	nameToCanonicalKey = make(map[string]uint16, len(canonicalKeyNames)+32)
	for code, name := range canonicalKeyNames {
		nameToCanonicalKey[name] = code
	}
	aliases := map[string]uint16{
		"escape":       KeyEsc,
		"bs":           KeyBackspace,
		"return":       KeyEnter,
		"del":          KeyDelete,
		"ins":          KeyInsert,
		"pgup":         KeyPageUp,
		"pgdn":         KeyPageDown,
		"caps":         KeyCapsLock,
		"scroll":       KeyScrollLock,
		"printscreen":  KeySysRq,
		"prtsc":        KeySysRq,
		"apps":         KeyMenu,
		"leftctrl":     KeyLeftCtrl,
		"lcontrol":     KeyLeftCtrl,
		"rightctrl":    KeyRightCtrl,
		"rcontrol":     KeyRightCtrl,
		"leftalt":      KeyLeftAlt,
		"lopt":         KeyLeftAlt,
		"loption":      KeyLeftAlt,
		"rightalt":     KeyRightAlt,
		"ropt":         KeyRightAlt,
		"roption":      KeyRightAlt,
		"altgr":        KeyRightAlt,
		"leftmeta":     KeyLeftMeta,
		"lcmd":         KeyLeftMeta,
		"lcommand":     KeyLeftMeta,
		"lwin":         KeyLeftMeta,
		"lsuper":       KeyLeftMeta,
		"rightmeta":    KeyRightMeta,
		"rcmd":         KeyRightMeta,
		"rcommand":     KeyRightMeta,
		"rwin":         KeyRightMeta,
		"rsuper":       KeyRightMeta,
		"leftshift":    KeyLeftShift,
		"rightshift":   KeyRightShift,
		"tilde":        KeyGrave,
		"backtick":     KeyGrave,
		"quote":        KeyApostrophe,
		"leftbracket":  KeyLeftBrace,
		"rightbracket": KeyRightBrace,
		"period":       KeyDot,
		"equals":       KeyEqual,
		"dash":         KeyMinus,
	}
	for k, v := range aliases {
		nameToCanonicalKey[k] = v
	}
}

// KeyName returns the canonical name for a keycode (or "" if unknown).
func KeyName(code uint16) string {
	return canonicalKeyNames[code]
}

// ParseKeyName parses a canonical key name or common alias into a canonical keycode.
func ParseKeyName(name string) (uint16, bool) {
	s := strings.ToLower(strings.TrimSpace(name))
	code, ok := nameToCanonicalKey[s]
	return code, ok
}

func expandModifierGroup(name string) (left, right uint16, isGroup bool) {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "ctrl", "control":
		return KeyLeftCtrl, KeyRightCtrl, true
	case "alt", "opt", "option":
		return KeyLeftAlt, KeyRightAlt, true
	case "meta", "cmd", "command", "win", "super":
		return KeyLeftMeta, KeyRightMeta, true
	case "shift":
		return KeyLeftShift, KeyRightShift, true
	default:
		return 0, 0, false
	}
}

const (
	// KeyMapModeKey stores an optional translation mode inside KeyMap without changing wire protocol.
	KeyMapModeKey       = "_mode"
	KeyMapModeWinCompat = "win-compat"
)

// KeyMapMode returns the normalized translation mode stored in m, if any.
func KeyMapMode(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(m[KeyMapModeKey]))
}

// ParseKeyMapSpec parses presets (mac, mac-pos, win-compat, none) and comma-separated rules
// (`A<->B`, `A<>B`, `A=B`, `A->B`, `A:B`) into a normalized canonical name map.
func ParseKeyMapSpec(spec string) (map[string]string, error) {
	trimmed := strings.TrimSpace(spec)
	if trimmed == "" {
		return nil, nil
	}
	low := strings.ToLower(trimmed)
	switch low {
	case "none", "clear", "off":
		return nil, nil
	}

	out := make(map[string]string)
	setPair := func(src, dst uint16) {
		sk := canonicalKeyNames[src]
		dk := canonicalKeyNames[dst]
		if sk != "" && dk != "" {
			out[sk] = dk
		}
	}
	for _, rawTok := range strings.Split(trimmed, ",") {
		tok := strings.TrimSpace(rawTok)
		if tok == "" {
			continue
		}
		tokLow := strings.ToLower(tok)
		switch tokLow {
		case "none", "clear", "off":
			out = make(map[string]string)
			continue
		case "mac", "win-to-mac", "mac-to-win", "swap-cmd-ctrl":
			setPair(KeyLeftCtrl, KeyLeftMeta)
			setPair(KeyLeftMeta, KeyLeftCtrl)
			setPair(KeyRightCtrl, KeyRightMeta)
			setPair(KeyRightMeta, KeyRightCtrl)
			continue
		case "mac-pos", "swap-alt-meta", "swap-opt-cmd", "win-alt-meta":
			setPair(KeyLeftAlt, KeyLeftMeta)
			setPair(KeyLeftMeta, KeyLeftAlt)
			setPair(KeyRightAlt, KeyRightMeta)
			setPair(KeyRightMeta, KeyRightAlt)
			continue
		case "win-compat", "windows-mac", "win-mac":
			out[KeyMapModeKey] = KeyMapModeWinCompat
			continue
		}

		var lhs, rhs string
		var swap bool
		switch {
		case strings.Contains(tok, "<->"):
			parts := strings.SplitN(tok, "<->", 2)
			lhs, rhs, swap = parts[0], parts[1], true
		case strings.Contains(tok, "<>"):
			parts := strings.SplitN(tok, "<>", 2)
			lhs, rhs, swap = parts[0], parts[1], true
		case strings.Contains(tok, "->"):
			parts := strings.SplitN(tok, "->", 2)
			lhs, rhs = parts[0], parts[1]
		case strings.Contains(tok, "="):
			parts := strings.SplitN(tok, "=", 2)
			lhs, rhs = parts[0], parts[1]
		case strings.Contains(tok, ":"):
			parts := strings.SplitN(tok, ":", 2)
			lhs, rhs = parts[0], parts[1]
		default:
			return nil, fmt.Errorf("invalid keymap token %q (expected preset or A=B / A<->B)", tok)
		}

		lgL, lgR, lgOK := expandModifierGroup(lhs)
		rgL, rgR, rgOK := expandModifierGroup(rhs)
		if swap {
			if lgOK && rgOK {
				setPair(lgL, rgL)
				setPair(rgL, lgL)
				setPair(lgR, rgR)
				setPair(rgR, lgR)
				continue
			}
			if lgOK || rgOK {
				return nil, fmt.Errorf("ambiguous swap rule %q: specify left/right key (e.g. lctrl<->capslock)", tok)
			}
			lc, ok1 := ParseKeyName(lhs)
			if !ok1 {
				return nil, fmt.Errorf("unknown key name %q in rule %q", strings.TrimSpace(lhs), tok)
			}
			rc, ok2 := ParseKeyName(rhs)
			if !ok2 {
				return nil, fmt.Errorf("unknown key name %q in rule %q", strings.TrimSpace(rhs), tok)
			}
			setPair(lc, rc)
			setPair(rc, lc)
			continue
		}

		if lgOK && rgOK {
			setPair(lgL, rgL)
			setPair(lgR, rgR)
			continue
		}
		if lgOK {
			rc, ok2 := ParseKeyName(rhs)
			if !ok2 {
				return nil, fmt.Errorf("unknown key name %q in rule %q", strings.TrimSpace(rhs), tok)
			}
			setPair(lgL, rc)
			setPair(lgR, rc)
			continue
		}
		if rgOK {
			lc, ok1 := ParseKeyName(lhs)
			if !ok1 {
				return nil, fmt.Errorf("unknown key name %q in rule %q", strings.TrimSpace(lhs), tok)
			}
			setPair(lc, rgL)
			continue
		}
		lc, ok1 := ParseKeyName(lhs)
		if !ok1 {
			return nil, fmt.Errorf("unknown key name %q in rule %q", strings.TrimSpace(lhs), tok)
		}
		rc, ok2 := ParseKeyName(rhs)
		if !ok2 {
			return nil, fmt.Errorf("unknown key name %q in rule %q", strings.TrimSpace(rhs), tok)
		}
		setPair(lc, rc)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// ValidateKeyMap validates and canonicalizes a structured key name mapping.
func ValidateKeyMap(m map[string]string) (map[string]string, error) {
	if len(m) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if k == KeyMapModeKey {
			mode := strings.ToLower(strings.TrimSpace(v))
			if mode != KeyMapModeWinCompat {
				return nil, fmt.Errorf("unknown key_map mode %q", v)
			}
			out[KeyMapModeKey] = KeyMapModeWinCompat
			continue
		}
		kc, ok1 := ParseKeyName(k)
		if !ok1 {
			return nil, fmt.Errorf("unknown source key %q in key_map", k)
		}
		vc, ok2 := ParseKeyName(v)
		if !ok2 {
			return nil, fmt.Errorf("unknown target key %q in key_map", v)
		}
		out[canonicalKeyNames[kc]] = canonicalKeyNames[vc]
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// CompileKeyMap compiles a canonical key name map into a fast keycode lookup table.
func CompileKeyMap(m map[string]string) map[uint16]uint16 {
	if len(m) == 0 {
		return nil
	}
	out := make(map[uint16]uint16, len(m))
	for k, v := range m {
		if k == KeyMapModeKey {
			continue
		}
		kc, ok1 := ParseKeyName(k)
		vc, ok2 := ParseKeyName(v)
		if ok1 && ok2 {
			out[kc] = vc
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// FormatKeyMap returns a deterministic sorted representation of m (e.g. "capslock=lctrl,lalt=lmeta").
func FormatKeyMap(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		if k == KeyMapModeKey {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys)+1)
	if mode := KeyMapMode(m); mode != "" {
		parts = append(parts, mode)
	}
	for _, k := range keys {
		parts = append(parts, k+"="+m[k])
	}
	return strings.Join(parts, ",")
}

// ApplyKeyMap applies explicit per-key remaps first (overriding swapCmdCtrl so a key
// is never double-swapped), falling back to ApplySwapCmdCtrl.
func ApplyKeyMap(code uint16, swapCmdCtrl bool, keyMap map[uint16]uint16) uint16 {
	if len(keyMap) > 0 {
		if mapped, ok := keyMap[code]; ok {
			return mapped
		}
	}
	return ApplySwapCmdCtrl(code, swapCmdCtrl)
}
