package kvm

import (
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
}
