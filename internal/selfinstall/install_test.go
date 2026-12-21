package selfinstall

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPathEntryHelpers(t *testing.T) {
	// Windows style (case-insensitive, trailing slash)
	winPath := `C:\Windows\System32;C:\Users\me\AppData\Local\dflink\bin\`
	if !ContainsPathEntry(winPath, `c:\users\me\appdata\local\dflink\bin`, ";", true) {
		t.Fatalf("expected case-insensitive match with trailing slash")
	}
	if _, changed := AddPathEntry(winPath, `C:\Users\me\AppData\Local\dflink\bin`, ";", true); changed {
		t.Fatalf("expected duplicate add to be no-op")
	}
	added, changed := AddPathEntry(`C:\Windows\System32`, `C:\dflink\bin`, ";", true)
	if !changed || added != `C:\Windows\System32;C:\dflink\bin` {
		t.Fatalf("unexpected AddPathEntry result: %q changed=%v", added, changed)
	}
	removed, changed := RemovePathEntry(added, `c:\dflink\bin\`, ";", true)
	if !changed || removed != `C:\Windows\System32` {
		t.Fatalf("unexpected RemovePathEntry result: %q changed=%v", removed, changed)
	}

	// Unix style (case-sensitive)
	unixPath := "/usr/bin:/usr/local/bin"
	if ContainsPathEntry(unixPath, "/USR/LOCAL/BIN", ":", false) {
		t.Fatalf("unix PATH comparison should be case-sensitive")
	}
	uAdded, changed := AddPathEntry(unixPath, "/home/me/.local/bin", ":", false)
	if !changed || uAdded != "/usr/bin:/usr/local/bin:/home/me/.local/bin" {
		t.Fatalf("unexpected unix AddPathEntry: %q", uAdded)
	}
	uRemoved, changed := RemovePathEntry(uAdded, "/home/me/.local/bin/", ":", false)
	if !changed || uRemoved != unixPath {
		t.Fatalf("unexpected unix RemovePathEntry: %q", uRemoved)
	}
}

func TestShellPathBlock(t *testing.T) {
	orig := "export FOO=bar\n"
	updated, changed := UpsertShellPathBlock(orig, "/home/me/.local/bin")
	if !changed {
		t.Fatalf("expected block insertion")
	}
	updated2, changed2 := UpsertShellPathBlock(updated, "/home/me/.local/bin")
	if changed2 || updated2 != updated {
		t.Fatalf("expected idempotent UpsertShellPathBlock")
	}
	cleaned, removed := RemoveShellPathBlock(updated)
	if !removed || cleaned != orig {
		t.Fatalf("expected clean round-trip removal, got %q (removed=%v)", cleaned, removed)
	}
}

func TestCopyBinaryAtomic(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.bin")
	dst := filepath.Join(dir, "sub", "dst.bin")
	if err := os.WriteFile(src, []byte("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CopyBinaryAtomic(src, dst); err != nil {
		t.Fatalf("initial copy failed: %v", err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "v1" {
		t.Fatalf("expected v1, got %q", got)
	}
	// Same-file copy is a no-op
	if err := CopyBinaryAtomic(dst, dst); err != nil {
		t.Fatalf("same-file copy failed: %v", err)
	}
	// Overwrite copy
	if err := os.WriteFile(src, []byte("v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := CopyBinaryAtomic(src, dst); err != nil {
		t.Fatalf("overwrite copy failed: %v", err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "v2" {
		t.Fatalf("expected v2, got %q", got)
	}
}
