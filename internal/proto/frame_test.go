package proto

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	if err := WriteJSON(&buf, FrameHello, HelloMsg{Version: ProtocolVersion, NodeID: "abc", Name: "master"}); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FramePing, nil); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(&buf, FrameEnter, EnterMsg{Edge: "right", Pos: 0.42, ReturnEdge: "left", SwapCmdCtrl: true}); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FrameClipboard, EncodeClipboardText("你好 dflink!")); err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(&buf, FrameReleaseAll, nil); err != nil {
		t.Fatal(err)
	}

	typ, p1, err := ReadFrame(&buf)
	if err != nil || typ != FrameHello {
		t.Fatalf("read hello failed: typ=%v err=%v", typ, err)
	}
	var hello HelloMsg
	if err := UnmarshalJSON(p1, &hello); err != nil || hello.Name != "master" {
		t.Fatalf("unmarshal hello failed: %+v %v", hello, err)
	}

	typ, p2, err := ReadFrame(&buf)
	if err != nil || typ != FramePing || len(p2) != 0 {
		t.Fatalf("read ping failed: typ=%v len=%d err=%v", typ, len(p2), err)
	}

	typ, p3, err := ReadFrame(&buf)
	if err != nil || typ != FrameEnter {
		t.Fatalf("read enter failed: typ=%v err=%v", typ, err)
	}
	var enter EnterMsg
	if err := UnmarshalJSON(p3, &enter); err != nil || enter.Edge != "right" || !enter.SwapCmdCtrl {
		t.Fatalf("unmarshal enter failed: %+v %v", enter, err)
	}

	typ, p4, err := ReadFrame(&buf)
	if err != nil || typ != FrameClipboard {
		t.Fatalf("read clipboard failed: typ=%v err=%v", typ, err)
	}
	text, err := DecodeClipboardText(p4)
	if err != nil || text != "你好 dflink!" {
		t.Fatalf("decode clipboard failed: %q %v", text, err)
	}

	typ, _, err = ReadFrame(&buf)
	if err != nil || typ != FrameReleaseAll {
		t.Fatalf("read release_all failed: typ=%v err=%v", typ, err)
	}
}

func TestOversizedAndTruncatedFrames(t *testing.T) {
	var buf bytes.Buffer
	var hdr [HeaderSize]byte
	hdr[0] = byte(FrameInput)
	binary.BigEndian.PutUint32(hdr[1:], MaxFramePayload+1)
	buf.Write(hdr[:])
	if _, _, err := ReadFrame(&buf); !errors.Is(err, ErrFrameTooLarge) {
		t.Fatalf("expected ErrFrameTooLarge, got %v", err)
	}

	var buf2 bytes.Buffer
	hdr[0] = byte(FrameInput)
	binary.BigEndian.PutUint32(hdr[1:], 10)
	buf2.Write(hdr[:])
	buf2.Write([]byte("short"))
	if _, _, err := ReadFrame(&buf2); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("expected ErrUnexpectedEOF, got %v", err)
	}
}
