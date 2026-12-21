package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestCompareVersions(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"v0.1.0", "v0.1.0", 0},
		{"0.1.0", "v0.1.0", 0},
		{"v0.1.0", "v0.2.0", -1},
		{"v0.10.0", "v0.2.0", 1},
		{"dev", "v0.1.0", -1},
		{"dev-abc1234", "v0.0.1", -1},
		{"v1.0.0-rc1", "v1.0.0", -1},
		{"v1.0.0", "v1.0.0-rc1", 1},
	}
	for _, tc := range cases {
		if got := CompareVersions(tc.a, tc.b); got != tc.want {
			t.Errorf("CompareVersions(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestParseSHA256Sums(t *testing.T) {
	h1 := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	h2 := "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	text := fmt.Sprintf("# comment\n%s  dflink-windows-amd64.exe\n%s *dist/dflink-linux-amd64\n", h1, h2)
	m := ParseSHA256Sums(text)
	if m["dflink-windows-amd64.exe"] != h1 {
		t.Fatalf("missing windows hash: %+v", m)
	}
	if m["dflink-linux-amd64"] != h2 {
		t.Fatalf("missing linux hash: %+v", m)
	}
}

func newFakeReleaseServer(t *testing.T, tag string, payload []byte, checksumOverride string) *httptest.Server {
	t.Helper()
	asset := AssetName(runtime.GOOS, runtime.GOARCH)
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])
	if checksumOverride != "" {
		hexSum = checksumOverride
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/owner/repo/releases/latest":
			rel := githubRelease{
				TagName: tag,
				HTMLURL: srv.URL + "/releases/" + tag,
				Assets: []githubAsset{
					{Name: asset, BrowserDownloadURL: srv.URL + "/download/" + asset},
					{Name: "SHA256SUMS.txt", BrowserDownloadURL: srv.URL + "/download/SHA256SUMS.txt"},
				},
			}
			_ = json.NewEncoder(w).Encode(rel)
		case "/download/SHA256SUMS.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", hexSum, asset)
		case "/download/" + asset:
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestUpdateCheckOnlyAndAlreadyLatest(t *testing.T) {
	srv := newFakeReleaseServer(t, "v0.2.0", []byte("new-binary"), "")
	target := filepath.Join(t.TempDir(), "dflink")

	res, err := Update(context.Background(), Options{
		CurrentVersion: "v0.1.0",
		Repo:           "owner/repo",
		APIBaseURL:     srv.URL,
		TargetPath:     target,
		CheckOnly:      true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.AlreadyLatest || res.Updated || res.LatestVersion != "v0.2.0" {
		t.Fatalf("unexpected check result: %+v", res)
	}

	res2, err := Update(context.Background(), Options{
		CurrentVersion: "v0.2.0",
		Repo:           "owner/repo",
		APIBaseURL:     srv.URL,
		TargetPath:     target,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res2.AlreadyLatest || res2.Updated {
		t.Fatalf("expected AlreadyLatest=true, got %+v", res2)
	}
}

func TestUpdateDownloadsVerifiesAndReplacesBinary(t *testing.T) {
	newBin := []byte("new-verified-binary-content")
	srv := newFakeReleaseServer(t, "v0.3.0", newBin, "")
	target := filepath.Join(t.TempDir(), AssetName(runtime.GOOS, runtime.GOARCH))
	if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := Update(context.Background(), Options{
		CurrentVersion: "v0.2.0",
		Repo:           "owner/repo",
		APIBaseURL:     srv.URL,
		TargetPath:     target,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Updated || !res.ChecksumOK {
		t.Fatalf("expected Updated=true ChecksumOK=true, got %+v", res)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != string(newBin) {
		t.Fatalf("unexpected binary content: %q err=%v", got, err)
	}
}

func TestUpdateRejectsBadChecksum(t *testing.T) {
	srv := newFakeReleaseServer(t, "v0.3.0", []byte("tampered"), "0000000000000000000000000000000000000000000000000000000000000000")
	target := filepath.Join(t.TempDir(), AssetName(runtime.GOOS, runtime.GOARCH))
	if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	_, err := Update(context.Background(), Options{
		CurrentVersion: "v0.2.0",
		Repo:           "owner/repo",
		APIBaseURL:     srv.URL,
		TargetPath:     target,
	})
	if err == nil {
		t.Fatalf("expected checksum mismatch error")
	}
	got, _ := os.ReadFile(target)
	if string(got) != "old-binary" {
		t.Fatalf("old binary must remain untouched on checksum failure, got %q", got)
	}
}

func newFakeWebReleaseServer(t *testing.T, tag string, payload []byte, hitAPI *bool) *httptest.Server {
	t.Helper()
	asset := AssetName(runtime.GOOS, runtime.GOARCH)
	sum := sha256.Sum256(payload)
	hexSum := hex.EncodeToString(sum[:])

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/owner/repo/releases/latest" {
			if hitAPI != nil {
				*hitAPI = true
			}
			http.Error(w, "API rate limit exceeded", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/owner/repo/releases/latest":
			w.Header().Set("Location", srv.URL+"/owner/repo/releases/tag/"+tag)
			w.WriteHeader(http.StatusFound)
		case "/owner/repo/releases/download/" + tag + "/SHA256SUMS.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", hexSum, asset)
		case "/owner/repo/releases/download/" + tag + "/" + asset:
			_, _ = w.Write(payload)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestUpdateViaWebRedirectAvoidsGitHubAPI(t *testing.T) {
	newBin := []byte("web-redirect-verified-binary")
	hitAPI := false
	srv := newFakeWebReleaseServer(t, "v0.4.0", newBin, &hitAPI)
	target := filepath.Join(t.TempDir(), AssetName(runtime.GOOS, runtime.GOARCH))
	if err := os.WriteFile(target, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := Update(context.Background(), Options{
		CurrentVersion: "v0.1.0",
		Repo:           "owner/repo",
		WebBaseURL:     srv.URL,
		TargetPath:     target,
	})
	if err != nil {
		t.Fatalf("web redirect update failed: %v", err)
	}
	if hitAPI {
		t.Fatalf("expected zero calls to GitHub REST API")
	}
	if !res.Updated || !res.ChecksumOK || res.LatestVersion != "v0.4.0" {
		t.Fatalf("unexpected result: %+v", res)
	}
	got, _ := os.ReadFile(target)
	if string(got) != string(newBin) {
		t.Fatalf("unexpected binary content: %q", got)
	}
}

func TestUpdateExplicitVersionSkipsDiscovery(t *testing.T) {
	newBin := []byte("pinned-version-binary")
	var srv *httptest.Server
	asset := AssetName(runtime.GOOS, runtime.GOARCH)
	sum := sha256.Sum256(newBin)
	hexSum := hex.EncodeToString(sum[:])

	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/owner/repo/releases/download/v0.2.5/SHA256SUMS.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", hexSum, asset)
		case "/owner/repo/releases/download/v0.2.5/" + asset:
			_, _ = w.Write(newBin)
		default:
			t.Errorf("unexpected discovery request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	target := filepath.Join(t.TempDir(), asset)
	res, err := Update(context.Background(), Options{
		CurrentVersion: "v0.1.0",
		TargetVersion:  "0.2.5",
		Repo:           "owner/repo",
		WebBaseURL:     srv.URL,
		TargetPath:     target,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Updated || res.LatestVersion != "v0.2.5" {
		t.Fatalf("unexpected result: %+v", res)
	}
}
