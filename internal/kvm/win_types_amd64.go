//go:build windows && (amd64 || arm64)

package kvm

import "unsafe"

type winMouseInput struct {
	DX          int32
	DY          int32
	MouseData   uint32
	DwFlags     uint32
	Time        uint32
	_           uint32
	DwExtraInfo uintptr
}

type winKeybdInput struct {
	WVk         uint16
	WScan       uint16
	DwFlags     uint32
	Time        uint32
	_           uint32
	DwExtraInfo uintptr
}

// winInput matches Win32 INPUT on 64-bit Windows (40 bytes total).
type winInput struct {
	Type uint32
	_    uint32
	Data [32]byte
}

func makeMouseInput(mi winMouseInput) winInput {
	var in winInput
	in.Type = inputMouse
	*(*winMouseInput)(unsafe.Pointer(&in.Data[0])) = mi
	return in
}

func makeKeybdInput(ki winKeybdInput) winInput {
	var in winInput
	in.Type = inputKeyboard
	*(*winKeybdInput)(unsafe.Pointer(&in.Data[0])) = ki
	return in
}
