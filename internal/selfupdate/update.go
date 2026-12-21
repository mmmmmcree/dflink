package selfupdate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"dflink/internal/version"
)

const (
	defaultWebBaseURL = "https://github.com"
	maxBinarySize     = 128 << 20 // 128 MiB cap
	maxMetaSize       = 4 << 20   // 4 MiB cap
)

// Options configures Update.
type Options struct {
	CurrentVersion string
	TargetVersion  string // empty = latest release
	Repo           string // owner/repo (default version.DefaultRepo)
	WebBaseURL     string // default https://github.com (uses web redirect, no API rate limit)
	APIBaseURL     string // optional GitHub REST API base URL override
	TargetPath     string // empty = current running executable
	CheckOnly      bool
	Force          bool
	SkipChecksum   bool
	HTTPClient     *http.Client
}

// Result describes the outcome of Update.
type Result struct {
	CurrentVersion string
	LatestVersion  string
	Updated        bool
	AlreadyLatest  bool
	AssetName      string
	TargetPath     string
	ChecksumOK     bool
	ReleaseURL     string
	Note           string
}

type githubRelease struct {
	TagName string        `json:"tag_name"`
	HTMLURL string        `json:"html_url"`
	Assets  []githubAsset `json:"assets"`
}

type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// AssetName returns the expected release asset filename for goos/goarch.
func AssetName(goos, goarch string) string {
	ext := ""
	if goos == "windows" {
		ext = ".exe"
	}
	return fmt.Sprintf("dflink-%s-%s%s", goos, goarch, ext)
}

// CompareVersions compares two version strings (major.minor.patch, optional leading 'v' and prerelease).
// Returns -1 if a < b, 0 if a == b, +1 if a > b.
// "dev" (or empty/dev-*) is always treated as older than any release version.
func CompareVersions(a, b string) int {
	na := strings.TrimPrefix(strings.TrimSpace(a), "v")
	nb := strings.TrimPrefix(strings.TrimSpace(b), "v")
	na = strings.TrimPrefix(na, "V")
	nb = strings.TrimPrefix(nb, "V")
	if na == nb {
		return 0
	}
	aDev := na == "" || na == "dev" || strings.HasPrefix(na, "dev-")
	bDev := nb == "" || nb == "dev" || strings.HasPrefix(nb, "dev-")
	if aDev && !bDev {
		return -1
	}
	if !aDev && bDev {
		return 1
	}

	aMain, aPre := splitPre(na)
	bMain, bPre := splitPre(nb)
	aParts := parseNumParts(aMain)
	bParts := parseNumParts(bMain)
	n := len(aParts)
	if len(bParts) > n {
		n = len(bParts)
	}
	for i := 0; i < n; i++ {
		av, bv := 0, 0
		if i < len(aParts) {
			av = aParts[i]
		}
		if i < len(bParts) {
			bv = bParts[i]
		}
		if av < bv {
			return -1
		}
		if av > bv {
			return 1
		}
	}
	// Release > prerelease for same core version.
	if aPre == "" && bPre != "" {
		return 1
	}
	if aPre != "" && bPre == "" {
		return -1
	}
	return strings.Compare(aPre, bPre)
}

func splitPre(v string) (main, pre string) {
	if idx := strings.IndexByte(v, '+'); idx >= 0 {
		v = v[:idx]
	}
	if idx := strings.IndexByte(v, '-'); idx >= 0 {
		return v[:idx], v[idx+1:]
	}
	return v, ""
}

func parseNumParts(s string) []int {
	parts := strings.Split(s, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil {
			v = 0
		}
		out = append(out, v)
	}
	return out
}

// ParseSHA256Sums parses sha256sum-formatted text into map[filename]hexHash.
func ParseSHA256Sums(text string) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		hash := strings.ToLower(fields[0])
		if len(hash) != 64 {
			continue
		}
		name := strings.TrimPrefix(fields[len(fields)-1], "*")
		name = filepath.Base(name)
		out[name] = hash
	}
	return out
}

// CleanupOldBinary removes any leftover <exe>.old or <exe>.old.* created by previous Windows self-updates.
func CleanupOldBinary() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	_ = os.Remove(exe + ".old")
	matches, err := filepath.Glob(exe + ".old.*")
	if err == nil {
		for _, m := range matches {
			_ = os.Remove(m)
		}
	}
}

// Update checks GitHub Releases (via web redirect by default to avoid anonymous API rate limits),
// verifies SHA256SUMS.txt, and atomically replaces the binary.
func Update(ctx context.Context, opts Options) (Result, error) {
	curVer := strings.TrimSpace(opts.CurrentVersion)
	if curVer == "" {
		curVer = version.Version
	}
	repo := strings.TrimSpace(opts.Repo)
	if repo == "" {
		repo = version.DefaultRepo
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}

	targetPath := strings.TrimSpace(opts.TargetPath)
	if targetPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return Result{}, fmt.Errorf("locate executable: %w", err)
		}
		if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
			exe = resolved
		}
		targetPath = exe
	}
	targetPath, err := filepath.Abs(targetPath)
	if err != nil {
		return Result{}, err
	}

	asset := AssetName(runtime.GOOS, runtime.GOARCH)
	var rel *githubRelease
	if apiBase := strings.TrimRight(strings.TrimSpace(opts.APIBaseURL), "/"); apiBase != "" {
		relURL := fmt.Sprintf("%s/repos/%s/releases/latest", apiBase, repo)
		if tv := normalizeTag(opts.TargetVersion); tv != "" {
			relURL = fmt.Sprintf("%s/repos/%s/releases/tags/%s", apiBase, repo, tv)
		}
		rel, err = fetchRelease(ctx, client, relURL)
	} else {
		webBase := strings.TrimRight(strings.TrimSpace(opts.WebBaseURL), "/")
		if webBase == "" {
			webBase = defaultWebBaseURL
		}
		rel, err = resolveReleaseViaWeb(ctx, client, webBase, repo, opts.TargetVersion, asset)
	}
	if err != nil {
		return Result{}, err
	}

	res := Result{
		CurrentVersion: curVer,
		LatestVersion:  rel.TagName,
		AssetName:      asset,
		TargetPath:     targetPath,
		ReleaseURL:     rel.HTMLURL,
	}

	if !opts.Force && strings.TrimSpace(opts.TargetVersion) == "" && CompareVersions(curVer, rel.TagName) >= 0 {
		res.AlreadyLatest = true
		return res, nil
	}
	if opts.CheckOnly {
		return res, nil
	}

	var binAsset *githubAsset
	var sumAsset *githubAsset
	for i := range rel.Assets {
		switch rel.Assets[i].Name {
		case asset:
			binAsset = &rel.Assets[i]
		case "SHA256SUMS.txt":
			sumAsset = &rel.Assets[i]
		}
	}
	if binAsset == nil {
		return res, fmt.Errorf("release %s does not contain asset %s", rel.TagName, asset)
	}

	var wantHash string
	if !opts.SkipChecksum {
		if sumAsset == nil {
			return res, fmt.Errorf("release %s is missing SHA256SUMS.txt (pass --no-verify to bypass)", rel.TagName)
		}
		sumBytes, err := downloadBytes(ctx, client, sumAsset.BrowserDownloadURL, maxMetaSize)
		if err != nil {
			return res, fmt.Errorf("download SHA256SUMS.txt: %w", err)
		}
		sums := ParseSHA256Sums(string(sumBytes))
		var ok bool
		wantHash, ok = sums[asset]
		if !ok {
			return res, fmt.Errorf("SHA256SUMS.txt does not contain checksum for %s", asset)
		}
	}

	tmpPath, gotHash, err := downloadToTemp(ctx, client, binAsset.BrowserDownloadURL, filepath.Dir(targetPath))
	if err != nil {
		return res, fmt.Errorf("download %s: %w", asset, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if !opts.SkipChecksum {
		if !strings.EqualFold(gotHash, wantHash) {
			return res, fmt.Errorf("checksum mismatch for %s: got %s, want %s", asset, gotHash, wantHash)
		}
		res.ChecksumOK = true
	}

	if err := replaceBinary(tmpPath, targetPath); err != nil {
		return res, err
	}
	cleanup = false
	res.Updated = true
	if runtime.GOOS == "darwin" {
		res.Note = "macOS note: if the updated binary is unsigned, you may need to re-grant Accessibility and Input Monitoring permissions in System Settings."
	}
	return res, nil
}

func normalizeTag(tv string) string {
	tv = strings.TrimSpace(tv)
	if tv == "" {
		return ""
	}
	if !strings.HasPrefix(tv, "v") && !strings.HasPrefix(tv, "V") {
		tv = "v" + tv
	}
	return tv
}

// resolveReleaseViaWeb resolves the latest tag using github.com's 302 redirect (no REST API rate limit)
// and builds direct release download URLs.
func resolveReleaseViaWeb(ctx context.Context, baseClient *http.Client, webBase, repo, targetVersion, asset string) (*githubRelease, error) {
	tag := normalizeTag(targetVersion)
	if tag == "" {
		latestURL := fmt.Sprintf("%s/%s/releases/latest", webBase, repo)
		noRedirect := *baseClient
		noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		req, err := newGitHubRequest(ctx, http.MethodGet, latestURL, "text/html")
		if err != nil {
			return nil, err
		}
		resp, err := noRedirect.Do(req)
		if err != nil {
			return nil, fmt.Errorf("query latest release %s: %w", latestURL, err)
		}
		defer resp.Body.Close()

		if resp.StatusCode < 300 || resp.StatusCode >= 400 {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			return nil, fmt.Errorf("latest release redirect returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if loc == "" {
			return nil, fmt.Errorf("latest release redirect missing Location header from %s", latestURL)
		}
		parsed, err := url.Parse(loc)
		if err != nil {
			return nil, fmt.Errorf("invalid redirect Location %q: %w", loc, err)
		}
		cleanPath := strings.TrimRight(parsed.Path, "/")
		if strings.HasSuffix(cleanPath, "/releases") {
			return nil, fmt.Errorf("no published releases found for %s", repo)
		}
		const marker = "/releases/tag/"
		idx := strings.Index(cleanPath, marker)
		if idx < 0 {
			return nil, fmt.Errorf("unexpected release redirect location %q", loc)
		}
		tag = strings.TrimSpace(cleanPath[idx+len(marker):])
		if slash := strings.IndexByte(tag, '/'); slash >= 0 {
			tag = tag[:slash]
		}
		if tag == "" {
			return nil, fmt.Errorf("could not extract release tag from %q", loc)
		}
	}

	dlBase := fmt.Sprintf("%s/%s/releases/download/%s", webBase, repo, url.PathEscape(tag))
	return &githubRelease{
		TagName: tag,
		HTMLURL: fmt.Sprintf("%s/%s/releases/tag/%s", webBase, repo, url.PathEscape(tag)),
		Assets: []githubAsset{
			{Name: asset, BrowserDownloadURL: dlBase + "/" + asset},
			{Name: "SHA256SUMS.txt", BrowserDownloadURL: dlBase + "/SHA256SUMS.txt"},
		},
	}, nil
}

func newGitHubRequest(ctx context.Context, method, reqURL string, accept string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "dflink-updater/"+version.Version)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	} else if tok := strings.TrimSpace(os.Getenv("GH_TOKEN")); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	return req, nil
}

func fetchRelease(ctx context.Context, client *http.Client, reqURL string) (*githubRelease, error) {
	req, err := newGitHubRequest(ctx, http.MethodGet, reqURL, "application/vnd.github+json")
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("query release %s: %w", reqURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("release query returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var rel githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxMetaSize)).Decode(&rel); err != nil {
		return nil, fmt.Errorf("parse release metadata: %w", err)
	}
	if rel.TagName == "" {
		return nil, errors.New("release metadata missing tag_name")
	}
	return &rel, nil
}

func downloadBytes(ctx context.Context, client *http.Client, reqURL string, limit int64) ([]byte, error) {
	req, err := newGitHubRequest(ctx, http.MethodGet, reqURL, "")
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes limit", limit)
	}
	return data, nil
}

func downloadToTemp(ctx context.Context, client *http.Client, reqURL, dir string) (string, string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	req, err := newGitHubRequest(ctx, http.MethodGet, reqURL, "application/octet-stream")
	if err != nil {
		return "", "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	tmp, err := os.CreateTemp(dir, ".dflink-update-*")
	if err != nil {
		return "", "", err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, maxBinarySize+1))
	if err != nil {
		return "", "", err
	}
	if n > maxBinarySize {
		return "", "", fmt.Errorf("downloaded binary exceeds %d bytes limit", maxBinarySize)
	}
	if err := tmp.Chmod(0o755); err != nil {
		return "", "", err
	}
	if err := tmp.Close(); err != nil {
		return "", "", err
	}
	ok = true
	return tmpName, hex.EncodeToString(h.Sum(nil)), nil
}

func replaceBinary(tmpPath, targetPath string) error {
	if runtime.GOOS != "windows" {
		if err := os.Rename(tmpPath, targetPath); err != nil {
			return fmt.Errorf("replace %s: %w", targetPath, err)
		}
		return nil
	}
	// Windows cannot overwrite a running executable directly; rename it to .old (or .old.<ts> if locked).
	if err := os.Rename(tmpPath, targetPath); err == nil {
		return nil
	}
	oldPath := targetPath + ".old"
	_ = os.Remove(oldPath)
	hadOrig := false
	if err := os.Rename(targetPath, oldPath); err == nil {
		hadOrig = true
	} else if errors.Is(err, os.ErrNotExist) {
		// Nothing to back up.
	} else {
		oldPath = fmt.Sprintf("%s.old.%d", targetPath, time.Now().UnixNano())
		if err2 := os.Rename(targetPath, oldPath); err2 == nil {
			hadOrig = true
		} else {
			return fmt.Errorf("rename running binary %s: %w (fallback err: %v)", targetPath, err, err2)
		}
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		if hadOrig {
			_ = os.Rename(oldPath, targetPath)
		}
		return fmt.Errorf("install updated binary %s: %w", targetPath, err)
	}
	_ = os.Remove(oldPath) // best effort; succeeds if target wasn't running
	return nil
}
