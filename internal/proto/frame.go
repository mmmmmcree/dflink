package proto

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const (
	MaxFramePayload = 4 << 20 // 4 MiB (supports clipboard payloads)
	HeaderSize      = 5       // 1 byte type + 4 bytes big-endian length
)

// FrameType identifies a frame on the multiplexed control + KVM input tunnel.
type FrameType byte

const (
	FrameHello           FrameType = 0x01
	FrameHelloAck        FrameType = 0x02
	FramePing            FrameType = 0x03
	FramePong            FrameType = 0x04
	FrameCmdReset        FrameType = 0x08
	FrameCmdResult       FrameType = 0x09
	FrameStatus          FrameType = 0x0A
	FramePairReq         FrameType = 0x10
	FramePairAck         FrameType = 0x11
	FrameInput           FrameType = 0x20
	FrameEnter           FrameType = 0x21
	FrameLeave           FrameType = 0x22
	FrameReleaseAll      FrameType = 0x23
	FrameClipboard       FrameType = 0x24
	FrameScreenInfo      FrameType = 0x25
	FrameInputConfig     FrameType = 0x26
	FrameClipFilesOffer  FrameType = 0x27
	FrameFileTransferReq FrameType = 0x30
	FrameFileTransferAck FrameType = 0x31
	FrameFileEntry       FrameType = 0x32
	FrameFileChunk       FrameType = 0x33
	FrameFileEntryDone   FrameType = 0x34
	FrameFileBatchDone   FrameType = 0x35
	FrameFileBatchAck    FrameType = 0x36
)

const ClipboardFormatUTF8 byte = 0x01

var ErrFrameTooLarge = errors.New("frame payload exceeds maximum size")

// WriteFrame writes a single length-prefixed frame.
// For payloads <= 4 KiB, header and payload are coalesced into one Write call so
// small KVM input events emit a single TLS record and TCP packet.
func WriteFrame(w io.Writer, typ FrameType, payload []byte) error {
	if len(payload) > MaxFramePayload {
		return fmt.Errorf("%w: %d", ErrFrameTooLarge, len(payload))
	}
	if len(payload) <= 4096 {
		buf := make([]byte, HeaderSize+len(payload))
		buf[0] = byte(typ)
		binary.BigEndian.PutUint32(buf[1:HeaderSize], uint32(len(payload)))
		copy(buf[HeaderSize:], payload)
		_, err := w.Write(buf)
		return err
	}
	var hdr [HeaderSize]byte
	hdr[0] = byte(typ)
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

// ReadFrame reads a single length-prefixed frame up to MaxFramePayload.
func ReadFrame(r io.Reader) (FrameType, []byte, error) {
	return ReadFrameLimit(r, MaxFramePayload)
}

// ReadFrameLimit reads a single length-prefixed frame enforcing maxPayload.
// Bytes are read incrementally in capped chunks rather than pre-allocating length
// from an untrusted peer header (prevents pre-auth memory amplification DoS).
func ReadFrameLimit(r io.Reader, maxPayload uint32) (FrameType, []byte, error) {
	var hdr [HeaderSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	typ := FrameType(hdr[0])
	length := binary.BigEndian.Uint32(hdr[1:])
	if length > maxPayload {
		return 0, nil, fmt.Errorf("%w: %d", ErrFrameTooLarge, length)
	}
	if length == 0 {
		return typ, nil, nil
	}
	var buf bytes.Buffer
	initCap := int(length)
	if initCap > 16<<10 {
		initCap = 16 << 10
	}
	buf.Grow(initCap)
	scratch := make([]byte, 16<<10)
	n, err := io.CopyBuffer(&buf, io.LimitReader(r, int64(length)), scratch)
	if err != nil {
		return 0, nil, err
	}
	if uint32(n) != length {
		return 0, nil, io.ErrUnexpectedEOF
	}
	return typ, buf.Bytes(), nil
}

// EncodeClipboardText encodes a UTF-8 clipboard payload.
func EncodeClipboardText(text string) []byte {
	buf := make([]byte, 1+len(text))
	buf[0] = ClipboardFormatUTF8
	copy(buf[1:], text)
	return buf
}

// DecodeClipboardText decodes a UTF-8 clipboard payload.
func DecodeClipboardText(payload []byte) (string, error) {
	if len(payload) < 1 {
		return "", errors.New("clipboard frame empty")
	}
	if payload[0] != ClipboardFormatUTF8 {
		return "", fmt.Errorf("unsupported clipboard format: %d", payload[0])
	}
	return string(payload[1:]), nil
}

// WriteJSON marshals v as JSON and writes it as a frame.
func WriteJSON(w io.Writer, typ FrameType, v any) error {
	payload, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFrame(w, typ, payload)
}

// UnmarshalJSON decodes a frame payload into v.
func UnmarshalJSON(payload []byte, v any) error {
	return json.Unmarshal(payload, v)
}
