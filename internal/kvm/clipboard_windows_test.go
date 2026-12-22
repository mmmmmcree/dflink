//go:build windows

package kvm

import (
	"encoding/binary"
	"encoding/json"
	"reflect"
	"testing"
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
