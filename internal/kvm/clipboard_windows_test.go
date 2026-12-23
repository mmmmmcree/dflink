//go:build windows

package kvm

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"reflect"
	"testing"
	"unsafe"
)

func TestDropFilesRoundTripAndEdgeCases(t *testing.T) {
	want := []string{
		`C:\Users\alice\Downloads\report.pdf`,
		`D:\测试目录\你好 world.txt`,
		`E:\folder with spaces`,
	}
	raw := buildDropFilesBytes(want)
	got, err := parseDropFilesBytes(raw)
	if err != nil {
		t.Fatalf("parseDropFilesBytes failed: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round-trip mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}

	// ANSI fallback (fWide = 0)
	ansi := make([]byte, dropFilesHeaderSize)
	binary.LittleEndian.PutUint32(ansi[0:4], dropFilesHeaderSize)
	binary.LittleEndian.PutUint32(ansi[16:20], 0)
	ansi = append(ansi, []byte("C:\\a.txt\x00C:\\b.txt\x00\x00")...)
	gotANSI, err := parseDropFilesBytes(ansi)
	if err != nil {
		t.Fatalf("parseDropFilesBytes ANSI failed: %v", err)
	}
	wantANSI := []string{`C:\a.txt`, `C:\b.txt`}
	if !reflect.DeepEqual(gotANSI, wantANSI) {
		t.Fatalf("ANSI mismatch: got=%#v want=%#v", gotANSI, wantANSI)
	}

	// Truncated header
	if _, err := parseDropFilesBytes([]byte{1, 2, 3}); err == nil {
		t.Fatalf("expected error on truncated buffer")
	}

	// Invalid offset
	bad := make([]byte, dropFilesHeaderSize+4)
	binary.LittleEndian.PutUint32(bad[0:4], 999)
	if _, err := parseDropFilesBytes(bad); err == nil {
		t.Fatalf("expected error on invalid offset")
	}
}

func TestWinClipHelperPayloadAndProcs(t *testing.T) {
	if err := procDragQueryFileW.Find(); err != nil {
		t.Fatalf("DragQueryFileW not found: %v", err)
	}
	if err := procWTSQueryUserToken.Find(); err != nil {
		t.Fatalf("WTSQueryUserToken not found: %v", err)
	}

	orig := winClipHelperPayload{
		Op:    "read",
		Files: []string{`C:\temp\a.txt`, `D:\中文\b.zip`},
		Text:  "sample",
	}
	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var got winClipHelperPayload
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if !reflect.DeepEqual(got, orig) {
		t.Fatalf("payload round-trip mismatch: got=%#v want=%#v", got, orig)
	}
}

func TestBuildShellIDListBytesAndRealPIDL(t *testing.T) {
	item1 := []byte{0x04, 0x00, 0xAA, 0xBB, 0x00, 0x00}
	item2 := []byte{0x05, 0x00, 0xCC, 0xDD, 0xEE, 0x00, 0x00}
	cida := buildShellIDListBytes([][]byte{item1, item2})
	if len(cida) == 0 {
		t.Fatalf("expected non-empty CIDA buffer")
	}
	if cidl := binary.LittleEndian.Uint32(cida[0:4]); cidl != 2 {
		t.Fatalf("cidl = %d, want 2", cidl)
	}
	off0 := int(binary.LittleEndian.Uint32(cida[4:8]))
	off1 := int(binary.LittleEndian.Uint32(cida[8:12]))
	off2 := int(binary.LittleEndian.Uint32(cida[12:16]))
	if cida[off0] != 0 || cida[off0+1] != 0 {
		t.Fatalf("expected empty Desktop root PIDL at off0=%d, got %v", off0, cida[off0:off0+2])
	}
	if !reflect.DeepEqual(cida[off1:off1+len(item1)], item1) {
		t.Fatalf("item1 mismatch")
	}
	if !reflect.DeepEqual(cida[off2:off2+len(item2)], item2) {
		t.Fatalf("item2 mismatch")
	}

	// Real read-only PIDL test (never touches live clipboard).
	real := buildShellIDListForPaths([]string{t.TempDir()})
	if len(real) < 12 {
		t.Fatalf("expected valid real CIDA buffer, got len=%d", len(real))
	}
	if cidl := binary.LittleEndian.Uint32(real[0:4]); cidl != 1 {
		t.Fatalf("real cidl = %d, want 1", cidl)
	}
	rOff0 := int(binary.LittleEndian.Uint32(real[4:8]))
	if real[rOff0] != 0 || real[rOff0+1] != 0 {
		t.Fatalf("expected real empty root PIDL at off0=%d", rOff0)
	}
}

func TestWinClipWorkerPumpsMessages(t *testing.T) {
	var hwnd uintptr
	runOnWinClipThread(func(h uintptr) {
		hwnd = h
	})
	if hwnd == 0 {
		t.Fatalf("expected non-zero hidden clipboard owner HWND")
	}
	var res uintptr
	ret, _, err := procSendMessageTimeoutW.Call(hwnd, 0, 0, 0, smtoAbortIfHung, 500, uintptr(unsafe.Pointer(&res)))
	if ret == 0 {
		t.Fatalf("clipboard owner HWND 0x%x is hung (did not respond to WM_NULL): %v", hwnd, err)
	}
}

func TestWinClipAuthPayloadAndSeqProc(t *testing.T) {
	if err := procGetClipboardSequenceNumber.Find(); err != nil {
		t.Fatalf("GetClipboardSequenceNumber not found: %v", err)
	}
	orig := winClipAuthPayload{Port: 54321, Token: "abcdef0123456789"}
	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var got winClipAuthPayload
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if got != orig {
		t.Fatalf("auth payload mismatch: got=%+v want=%+v", got, orig)
	}
}

func TestWinClipboardCloseInvalidateAndBoundedReadJSONLine(t *testing.T) {
	w := &winClipboard{isSystem: true}
	w.setCachedText("stale-text")
	w.invalidateCachedText()
	if txt, ok := w.takeCachedText(); ok || txt != "" {
		t.Fatalf("expected invalidated cache empty, got (%q, %v)", txt, ok)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if !w.closed.Load() {
		t.Fatalf("expected closed=true after Close()")
	}

	// Oversized line without newline must fail cleanly with bounded memory.
	huge := bytes.Repeat([]byte("a"), winClipMaxLineBytes+64)
	br := bufio.NewReaderSize(bytes.NewReader(huge), 4096)
	var out winClipHelperPayload
	if err := readJSONLine(br, &out); err == nil {
		t.Fatalf("expected error on oversized unterminated RPC line")
	}

	// Valid newline-terminated JSON line parses properly.
	valid := []byte(`{"op":"read","text":"ok"}` + "\n")
	if err := readJSONLine(bufio.NewReader(bytes.NewReader(valid)), &out); err != nil {
		t.Fatalf("expected valid line to decode, got %v", err)
	}
	if out.Op != "read" || out.Text != "ok" {
		t.Fatalf("unexpected decoded payload: %+v", out)
	}
}
