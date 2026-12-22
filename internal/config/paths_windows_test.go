//go:build windows

package config

import (
	"path/filepath"
	"testing"
)

func TestClipCacheDirAvoidsAppDataOnWindows(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{
			in:   `C:\Users\alice\AppData\Roaming\dflink`,
			want: `C:\Users\alice\.dflink-clip`,
		},
		{
			in:   `C:\Users\alice\AppData\Local\dflink`,
			want: `C:\Users\alice\.dflink-clip`,
		},
		{
			in:   `C:\Users\alice\AppData\Local\Temp\Test123\001`,
			want: `C:\Users\alice\AppData\Local\Temp\Test123\001\cache\clip`,
		},
		{
			in:   `D:\custom\dflink`,
			want: `D:\custom\dflink\cache\clip`,
		},
	}
	for _, tc := range cases {
		got := ClipCacheDir(tc.in)
		if filepath.Clean(got) != filepath.Clean(tc.want) {
			t.Errorf("ClipCacheDir(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
