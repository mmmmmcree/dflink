package kvm

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strings"
)

// Edge identifies one of the four monitor boundaries.
type Edge string

const (
	EdgeNone  Edge = ""
	EdgeLeft  Edge = "left"
	EdgeRight Edge = "right"
	EdgeUp    Edge = "up"
	EdgeDown  Edge = "down"
)

// ParseEdge parses a user-supplied edge name.
func ParseEdge(s string) Edge {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "left":
		return EdgeLeft
	case "right":
		return EdgeRight
	case "up", "top":
		return EdgeUp
	case "down", "bottom":
		return EdgeDown
	default:
		return EdgeNone
	}
}

// OppositeEdge returns the edge facing e on the adjacent monitor.
func OppositeEdge(e Edge) Edge {
	switch e {
	case EdgeLeft:
		return EdgeRight
	case EdgeRight:
		return EdgeLeft
	case EdgeUp:
		return EdgeDown
	case EdgeDown:
		return EdgeUp
	default:
		return EdgeNone
	}
}

// Rect represents screen coordinates in virtual desktop pixels.
type Rect struct {
	X int
	Y int
	W int
	H int
}

// Right returns the exclusive right coordinate.
func (r Rect) Right() int { return r.X + r.W }

// Bottom returns the exclusive bottom coordinate.
func (r Rect) Bottom() int { return r.Y + r.H }

// Center returns the center pixel of r.
func (r Rect) Center() (int, int) {
	return r.X + r.W/2, r.Y + r.H/2
}

// ClampPoint constrains (x, y) inside [X, Right()-1] x [Y, Bottom()-1].
func (r Rect) ClampPoint(x, y int) (int, int) {
	if r.W <= 0 || r.H <= 0 {
		return x, y
	}
	if x < r.X {
		x = r.X
	} else if x >= r.X+r.W {
		x = r.X + r.W - 1
	}
	if y < r.Y {
		y = r.Y
	} else if y >= r.Y+r.H {
		y = r.Y + r.H - 1
	}
	return x, y
}

// EdgeNormPos computes normalized position [0..1] along edge e for point (x, y).
func (r Rect) EdgeNormPos(e Edge, x, y int) float64 {
	var pos float64
	switch e {
	case EdgeLeft, EdgeRight:
		if r.H > 1 {
			pos = float64(y-r.Y) / float64(r.H-1)
		} else {
			pos = 0.5
		}
	case EdgeUp, EdgeDown:
		if r.W > 1 {
			pos = float64(x-r.X) / float64(r.W-1)
		} else {
			pos = 0.5
		}
	default:
		return 0.5
	}
	if pos < 0 {
		return 0
	}
	if pos > 1 {
		return 1
	}
	return pos
}

// EdgeEntryPoint computes an interior pixel coordinate `inset` px inside edge e at normPos.
func (r Rect) EdgeEntryPoint(e Edge, normPos float64, inset int) (int, int) {
	if normPos < 0 {
		normPos = 0
	}
	if normPos > 1 {
		normPos = 1
	}
	if inset < 1 {
		inset = 1
	}
	switch e {
	case EdgeLeft:
		return r.ClampPoint(r.X+inset, r.Y+int(math.Round(normPos*float64(maxInt(r.H-1, 0)))))
	case EdgeRight:
		return r.ClampPoint(r.X+r.W-1-inset, r.Y+int(math.Round(normPos*float64(maxInt(r.H-1, 0)))))
	case EdgeUp:
		return r.ClampPoint(r.X+int(math.Round(normPos*float64(maxInt(r.W-1, 0)))), r.Y+inset)
	case EdgeDown:
		return r.ClampPoint(r.X+int(math.Round(normPos*float64(maxInt(r.W-1, 0)))), r.Y+r.H-1-inset)
	default:
		return r.Center()
	}
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// ClampInt16 saturates v into [-32768, 32767] instead of wrapping on narrowing cast.
func ClampInt16(v int) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(v)
}

// InputType identifies a compact binary input event.
type InputType byte

const (
	InputMouseMoveRel InputType = 0x01
	InputMouseMoveAbs InputType = 0x02
	InputMouseButton  InputType = 0x03
	InputMouseWheel   InputType = 0x04
	InputKey          InputType = 0x05
)

// Mouse button codes.
const (
	ButtonLeft   uint8 = 1
	ButtonRight  uint8 = 2
	ButtonMiddle uint8 = 3
	ButtonX1     uint8 = 4
	ButtonX2     uint8 = 5
)

// InputEvent is the canonical platform-neutral input event transmitted over FrameInput.
type InputEvent struct {
	Type   InputType
	DX     int16  // relative move / horizontal wheel delta
	DY     int16  // relative move / vertical wheel delta (+up, 120 = 1 notch)
	NX     uint16 // normalized abs X (0..65535)
	NY     uint16 // normalized abs Y (0..65535)
	Button uint8  // mouse button (1..5)
	Code   uint16 // canonical Linux evdev physical keycode
	Down   bool   // true = press/down, false = release/up
}

// EncodeInputEvent encodes ev into a compact binary slice (3..5 bytes, zero JSON overhead).
func EncodeInputEvent(ev InputEvent) []byte {
	var down uint8
	if ev.Down {
		down = 1
	}
	switch ev.Type {
	case InputMouseMoveRel:
		buf := make([]byte, 5)
		buf[0] = byte(ev.Type)
		binary.BigEndian.PutUint16(buf[1:3], uint16(ev.DX))
		binary.BigEndian.PutUint16(buf[3:5], uint16(ev.DY))
		return buf
	case InputMouseMoveAbs:
		buf := make([]byte, 5)
		buf[0] = byte(ev.Type)
		binary.BigEndian.PutUint16(buf[1:3], ev.NX)
		binary.BigEndian.PutUint16(buf[3:5], ev.NY)
		return buf
	case InputMouseButton:
		return []byte{byte(ev.Type), ev.Button, down}
	case InputMouseWheel:
		buf := make([]byte, 5)
		buf[0] = byte(ev.Type)
		binary.BigEndian.PutUint16(buf[1:3], uint16(ev.DX))
		binary.BigEndian.PutUint16(buf[3:5], uint16(ev.DY))
		return buf
	case InputKey:
		buf := make([]byte, 4)
		buf[0] = byte(ev.Type)
		binary.BigEndian.PutUint16(buf[1:3], ev.Code)
		buf[3] = down
		return buf
	default:
		return []byte{byte(ev.Type)}
	}
}

// DecodeInputEvent parses a compact binary FrameInput payload.
func DecodeInputEvent(b []byte) (InputEvent, error) {
	if len(b) < 1 {
		return InputEvent{}, errors.New("empty input payload")
	}
	t := InputType(b[0])
	switch t {
	case InputMouseMoveRel:
		if len(b) != 5 {
			return InputEvent{}, fmt.Errorf("invalid move_rel len %d", len(b))
		}
		return InputEvent{
			Type: t,
			DX:   int16(binary.BigEndian.Uint16(b[1:3])),
			DY:   int16(binary.BigEndian.Uint16(b[3:5])),
		}, nil
	case InputMouseMoveAbs:
		if len(b) != 5 {
			return InputEvent{}, fmt.Errorf("invalid move_abs len %d", len(b))
		}
		return InputEvent{
			Type: t,
			NX:   binary.BigEndian.Uint16(b[1:3]),
			NY:   binary.BigEndian.Uint16(b[3:5]),
		}, nil
	case InputMouseButton:
		if len(b) != 3 {
			return InputEvent{}, fmt.Errorf("invalid mouse_button len %d", len(b))
		}
		return InputEvent{
			Type:   t,
			Button: b[1],
			Down:   b[2] != 0,
		}, nil
	case InputMouseWheel:
		if len(b) != 5 {
			return InputEvent{}, fmt.Errorf("invalid mouse_wheel len %d", len(b))
		}
		return InputEvent{
			Type: t,
			DX:   int16(binary.BigEndian.Uint16(b[1:3])),
			DY:   int16(binary.BigEndian.Uint16(b[3:5])),
		}, nil
	case InputKey:
		if len(b) != 4 {
			return InputEvent{}, fmt.Errorf("invalid key len %d", len(b))
		}
		return InputEvent{
			Type: t,
			Code: binary.BigEndian.Uint16(b[1:3]),
			Down: b[3] != 0,
		}, nil
	default:
		return InputEvent{}, fmt.Errorf("unknown input event type %d", t)
	}
}

// CaptureEventKind classifies events produced by a Master Capturer.
type CaptureEventKind uint8

const (
	CaptureInput CaptureEventKind = iota
	CaptureEdgeHit
	CaptureSwitchDir
	CaptureEscape
)

// CaptureEvent is emitted asynchronously by a Capturer.
type CaptureEvent struct {
	Kind    CaptureEventKind
	Input   InputEvent
	Edge    Edge
	NormPos float64
}

// Capturer captures physical keyboard/mouse input on Master.
type Capturer interface {
	Start(ctx context.Context, onEvent func(CaptureEvent)) error
	SetRemoteCapture(active bool, warpEdge Edge, normPos float64) error
	ScreenBounds() Rect
	Stop() error
}

// Injector synthesizes keyboard/mouse input on Slave.
type Injector interface {
	Start(ctx context.Context, onLeave func(edge Edge, normPos float64)) error
	Enter(entryEdge Edge, normPos float64, returnEdge Edge, swapCmdCtrl bool) error
	Inject(ev InputEvent) error
	ReleaseAll() error
	ScreenBounds() Rect
	Reset(ctx context.Context) error
	Stop() error
}

// Clipboard provides plain UTF-8 clipboard read/write.
type Clipboard interface {
	ReadText() (string, error)
	WriteText(text string) error
}
