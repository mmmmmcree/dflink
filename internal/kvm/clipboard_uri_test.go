package kvm

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestFileURIListRoundTrip(t *testing.T) {
	raw := strings.Join([]string{
		"# comment line",
		"",
		"file:///tmp/hello%20world.txt",
		"file://localhost/home/user/%E4%B8%AD%E6%96%87.pdf",
		"file://otherhost/ignored/path",
		"https://example.com/not-a-file",
		"file:///C:/Users/alice/test%20file.zip",
	}, "\r\n")
	got := parseFileURIList(raw)
	want := []string{
		filepath.FromSlash("/tmp/hello world.txt"),
		filepath.FromSlash("/home/user/中文.pdf"),
		filepath.FromSlash("C:/Users/alice/test file.zip"),
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseFileURIList mismatch:\ngot:  %#v\nwant: %#v", got, want)
	}

	formatted := formatFileURIList([]string{"/tmp/my file.txt", "/tmp/测试.bin"})
	if !strings.Contains(formatted, "/tmp/my%20file.txt") || !strings.Contains(formatted, "file:///") {
		t.Fatalf("expected escaped space in URI list, got %q", formatted)
	}
	reparsed := parseFileURIList(formatted)
	if len(reparsed) != 2 || !strings.HasSuffix(filepath.ToSlash(reparsed[0]), "/tmp/my file.txt") || !strings.HasSuffix(filepath.ToSlash(reparsed[1]), "/tmp/测试.bin") {
		t.Fatalf("unexpected reparsed URI list: %#v", reparsed)
	}

	// GTK x-special/gnome-copied-files round-trip
	gnome := formatGnomeCopiedFiles([]string{"/tmp/gtk file.txt"})
	if !strings.HasPrefix(gnome, "copy\nfile:///") {
		t.Fatalf("unexpected gnome-copied-files format: %q", gnome)
	}
	gp := parseFileURIList(gnome)
	if len(gp) != 1 || !strings.HasSuffix(filepath.ToSlash(gp[0]), "/tmp/gtk file.txt") {
		t.Fatalf("unexpected parsed gnome-copied-files: %#v", gp)
	}

	// Local hostname URI should be accepted.
	if host, err := os.Hostname(); err == nil && host != "" {
		hp := parseFileURIList("file://" + host + "/tmp/local.txt\n")
		if len(hp) != 1 || hp[0] != filepath.FromSlash("/tmp/local.txt") {
			t.Fatalf("expected local hostname URI accepted, got %#v", hp)
		}
	}
}
