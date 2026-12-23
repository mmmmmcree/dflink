package filexfer

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"dflink/internal/proto"
)

func TestBuildPlanAndLimits(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "proj")
	emptyDir := filepath.Join(sub, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	f1 := filepath.Join(dir, "alpha.txt")
	f2 := filepath.Join(sub, "nested.bin")
	fZero := filepath.Join(sub, "zero.txt")
	if err := os.WriteFile(f1, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, make([]byte, 300*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fZero, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// Colliding top-level basenames from two separate directories
	dir2 := t.TempDir()
	f1Dup := filepath.Join(dir2, "alpha.txt")
	if err := os.WriteFile(f1Dup, []byte("second"), 0o644); err != nil {
		t.Fatal(err)
	}

	plan, err := BuildPlan([]string{f1, f1Dup, sub}, PlanLimits{})
	if err != nil {
		t.Fatalf("BuildPlan failed: %v", err)
	}
	if plan.SingleFile {
		t.Fatalf("expected multi-item plan")
	}
	if plan.FileCount != 4 {
		t.Fatalf("expected 4 files, got %d", plan.FileCount)
	}
	if len(plan.TopNames) != 3 || plan.TopNames[0] != "alpha.txt" || plan.TopNames[1] != "alpha (2).txt" {
		t.Fatalf("unexpected TopNames: %#v", plan.TopNames)
	}

	// Determinism check
	plan2, err := BuildPlan([]string{sub, f1, f1Dup}, PlanLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Signature != plan2.Signature {
		t.Fatalf("signature mismatch across input order: %s vs %s", plan.Signature, plan2.Signature)
	}

	// Size limit enforcement
	if _, err := BuildPlan([]string{sub}, PlanLimits{MaxBytes: 1024}); err == nil {
		t.Fatalf("expected ErrTooLarge")
	}
	// Entry limit enforcement
	if _, err := BuildPlan([]string{sub}, PlanLimits{MaxEntries: 2}); err == nil {
		t.Fatalf("expected ErrTooManyFiles")
	}

	// Symlink inside directory skipped (best effort on Windows without symlink privileges)
	if runtime.GOOS != "windows" {
		sym := filepath.Join(sub, "link-out")
		if err := os.Symlink(f1, sym); err == nil {
			pSym, err := BuildPlan([]string{sub}, PlanLimits{})
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range pSym.Entries {
				if strings.Contains(e.RelPath, "link-out") {
					t.Fatalf("expected inner symlink to be skipped, got %s", e.RelPath)
				}
			}
		}
	}
}

func TestSanitizeAndJoinSafe(t *testing.T) {
	bad := []string{
		"",
		"/etc/passwd",
		`\Windows\System32`,
		"../evil.txt",
		"a/../../evil.txt",
		"a/../b",
		"a/./b",
		"C:/foo.txt",
		"a:stream",
		"bad\x00name",
	}
	for _, b := range bad {
		if _, err := SanitizeRelPath(b); err == nil {
			t.Errorf("expected SanitizeRelPath(%q) to fail", b)
		}
	}
	root := t.TempDir()
	got, err := JoinSafe(root, "dir/sub/file.txt")
	if err != nil {
		t.Fatalf("JoinSafe valid failed: %v", err)
	}
	if !strings.HasPrefix(got, root) {
		t.Fatalf("expected %s under %s", got, root)
	}
}

func TestParseEndpoint(t *testing.T) {
	cases := []struct {
		arg      string
		peer     string
		path     string
		isRemote bool
	}{
		{`C:\Users\alice\a.txt`, "", `C:\Users\alice\a.txt`, false},
		{`D:/work/file.zip`, "", `D:/work/file.zip`, false},
		{`/abs/dir:name/file`, "", `/abs/dir:name/file`, false},
		{`PC1:D:\Downloads\`, "PC1", `D:\Downloads\`, true},
		{`macbook:~/Desktop/out.bin`, "macbook", `~/Desktop/out.bin`, true},
		{`PC1:`, "PC1", "", true},
		{`relative.txt`, "", `relative.txt`, false},
	}
	for _, tc := range cases {
		p, rp, rem := ParseEndpoint(tc.arg)
		if p != tc.peer || rp != tc.path || rem != tc.isRemote {
			t.Errorf("ParseEndpoint(%q) = (%q,%q,%v), want (%q,%q,%v)", tc.arg, p, rp, rem, tc.peer, tc.path, tc.isRemote)
		}
	}
}

func TestResolveUserHomeForSystemService(t *testing.T) {
	cfg := filepath.FromSlash(`C:/Users/alice/AppData/Roaming/dflink`)
	got := ResolveUserHome(cfg)
	want := filepath.FromSlash(`C:/Users/alice`)
	if got != want {
		t.Fatalf("ResolveUserHome(%q) = %q, want %q", cfg, got, want)
	}
}

func TestSendReceiveRoundTripAndCorruption(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	sub := filepath.Join(srcDir, "bundle")
	if err := os.MkdirAll(filepath.Join(sub, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 700*1024+13)
	for i := range big {
		big[i] = byte(i * 31)
	}
	if err := os.WriteFile(filepath.Join(sub, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "zero.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	plan, err := BuildPlan([]string{sub}, PlanLimits{})
	if err != nil {
		t.Fatal(err)
	}

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	errCh := make(chan error, 1)
	var recvRes *ReceiveResult
	go func() {
		var rerr error
		recvRes, rerr = ReceivePlan(ctx, c2, dstDir, PlanLimits{}, "", nil)
		errCh <- rerr
	}()

	if err := SendPlan(ctx, c1, plan, nil); err != nil {
		t.Fatalf("SendPlan failed: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("ReceivePlan failed: %v", err)
	}
	if recvRes.FileCount != 2 || recvRes.TotalBytes != int64(len(big)) {
		t.Fatalf("unexpected ReceiveResult: %+v", recvRes)
	}
	gotBig, err := os.ReadFile(filepath.Join(dstDir, "bundle", "big.bin"))
	if err != nil || string(gotBig) != string(big) {
		t.Fatalf("big.bin content mismatch (err=%v len=%d)", err, len(gotBig))
	}
	if fi, err := os.Stat(filepath.Join(dstDir, "bundle", "empty")); err != nil || !fi.IsDir() {
		t.Fatalf("expected empty directory to be preserved")
	}
	if fi, err := os.Stat(filepath.Join(dstDir, "bundle", "zero.txt")); err != nil || fi.Size() != 0 {
		t.Fatalf("expected zero.txt to exist with size 0")
	}

	// Verify SHA-256 corruption is rejected and partial temp file removed.
	badDst := t.TempDir()
	c3, c4 := net.Pipe()
	defer c3.Close()
	defer c4.Close()
	rErrCh := make(chan error, 1)
	go func() {
		_, rerr := ReceivePlan(ctx, c4, badDst, PlanLimits{}, "", nil)
		rErrCh <- rerr
	}()
	_ = proto.WriteJSON(c3, proto.FrameFileEntry, proto.FileEntryMsg{RelPath: "bad.txt", Size: 5})
	_ = proto.WriteFrame(c3, proto.FrameFileChunk, []byte("hello"))
	_ = proto.WriteJSON(c3, proto.FrameFileEntryDone, proto.FileEntryDoneMsg{SHA256: "deadbeef", Bytes: 5})
	// ReceivePlan sends FrameFileBatchAck immediately on checksum mismatch; drain it so net.Pipe never deadlocks.
	typ, payload, rerr := proto.ReadFrameLimit(c3, 64<<10)
	if rerr != nil || typ != proto.FrameFileBatchAck {
		t.Fatalf("expected FrameFileBatchAck on corruption, got typ=%d err=%v payload=%s", typ, rerr, payload)
	}
	if err := <-rErrCh; err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch error, got %v", err)
	}
	entries, _ := os.ReadDir(badDst)
	if len(entries) != 0 {
		t.Fatalf("expected temp file cleanup on checksum mismatch, left %v", entries)
	}
}

func TestClipCachePruneAndOfferStore(t *testing.T) {
	base := t.TempDir()
	cache := NewClipCache(base)
	for i := 0; i < 5; i++ {
		if _, err := cache.PrepareBatchDir(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cache.Prune()
	entries, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 3 {
		t.Fatalf("expected 3 newest batches kept, got %d", len(entries))
	}

	store := NewOfferStore()
	store.ttl = 50 * time.Millisecond
	id := store.Create("master-a", []string{"/tmp/x"}, &Plan{})
	if _, ok := store.Lookup(id, "master-b"); ok {
		t.Fatalf("expected master isolation on offer lookup")
	}
	if _, ok := store.Lookup(id, "master-a"); !ok {
		t.Fatalf("expected valid offer lookup for master-a")
	}
	time.Sleep(80 * time.Millisecond)
	if _, ok := store.Lookup(id, "master-a"); ok {
		t.Fatalf("expected offer to expire")
	}
}

func TestResolveUserHomeRelativePathAndModes(t *testing.T) {
	if got := filepath.ToSlash(ResolveUserHome(`C:\Users\alice\AppData\Roaming\dflink`)); got != "C:/Users/alice" {
		t.Fatalf("windows home mismatch: %q", got)
	}
	if got := filepath.ToSlash(ResolveUserHome("/Users/bob/Library/Application Support/dflink")); got != "/Users/bob" {
		t.Fatalf("darwin home mismatch: %q", got)
	}
	if got := filepath.ToSlash(ResolveUserHome("/home/carol/.config/dflink")); got != "/home/carol" {
		t.Fatalf("linux home mismatch: %q", got)
	}

	rel, err := ResolveSlavePath("/home/carol/.config/dflink", "docs/note.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got := filepath.ToSlash(rel); got != "/home/carol/docs/note.txt" {
		t.Fatalf("expected relative path under user home, got %q", got)
	}

	if m := fileModeForWrite(0o600); m != 0o600 {
		t.Fatalf("expected 0600 preserved, got %o", m)
	}
	if m := fileModeForWrite(0o700); m != 0o700 {
		t.Fatalf("expected 0700 preserved, got %o", m)
	}
	if m := fileModeForWrite(0o444); m != 0o644 {
		t.Fatalf("expected 0444 upgraded with owner write to 0644, got %o", m)
	}
	if m := fileModeForWrite(0); m != 0o644 {
		t.Fatalf("expected 0 defaulted to 0644, got %o", m)
	}
}
