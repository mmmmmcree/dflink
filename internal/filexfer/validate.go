package filexfer

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
)

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// SanitizeRelPath validates a slash-normalized relative archive path and rejects traversal attempts.
func SanitizeRelPath(rel string) (string, error) {
	if rel == "" {
		return "", errors.New("empty relative path")
	}
	if strings.ContainsRune(rel, '\x00') {
		return "", errors.New("relative path contains NUL byte")
	}
	s := strings.ReplaceAll(rel, "\\", "/")
	if strings.HasPrefix(s, "/") {
		return "", fmt.Errorf("relative path must not be absolute: %q", rel)
	}
	if len(s) >= 2 && isASCIIAlpha(s[0]) && s[1] == ':' {
		return "", fmt.Errorf("relative path must not contain drive prefix: %q", rel)
	}
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("invalid relative path segment in %q", rel)
		}
		if strings.ContainsRune(seg, ':') {
			return "", fmt.Errorf("invalid colon in relative path %q", rel)
		}
	}
	clean := path.Clean(s)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("unsafe relative path %q", rel)
	}
	return clean, nil
}

// JoinSafe joins a sanitized relative path onto destRoot and verifies the result stays within destRoot.
func JoinSafe(destRoot, rel string) (string, error) {
	cleanRel, err := SanitizeRelPath(rel)
	if err != nil {
		return "", err
	}
	absRoot, err := filepath.Abs(destRoot)
	if err != nil {
		return "", err
	}
	target := filepath.Join(absRoot, filepath.FromSlash(cleanRel))
	absTarget, err := filepath.Abs(target)
	if err != nil {
		return "", err
	}
	relCheck, err := filepath.Rel(absRoot, absTarget)
	if err != nil {
		return "", err
	}
	if relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) || filepath.IsAbs(relCheck) {
		return "", fmt.Errorf("path %q escapes destination root", rel)
	}
	return absTarget, nil
}

// ParseEndpoint splits a `peer:path` endpoint while preserving local Windows drive paths (`C:\...`, `D:/...`).
func ParseEndpoint(arg string) (peer string, remotePath string, isRemote bool) {
	idx := strings.IndexByte(arg, ':')
	if idx < 0 {
		return "", arg, false
	}
	// Single ASCII letter prefix is a Windows drive letter (e.g. C:\foo or D:/bar).
	if idx == 1 && isASCIIAlpha(arg[0]) {
		return "", arg, false
	}
	// Require at least 2 characters and no path separators before ':'.
	if idx < 2 {
		return "", arg, false
	}
	prefix := arg[:idx]
	if strings.ContainsAny(prefix, `/\`) {
		return "", arg, false
	}
	return prefix, arg[idx+1:], true
}

// ResolveUserHome resolves the interactive user's home directory.
// Supports Windows LocalSystem (...\Users\<name>\AppData\...), macOS sudo
// (/Users/<name>/Library/...), and Linux sudo (/home/<name>/.config/...).
func ResolveUserHome(configDir string) string {
	if configDir != "" {
		norm := strings.ReplaceAll(filepath.Clean(configDir), "\\", "/")
		lower := strings.ToLower(norm)
		if idx := strings.Index(lower, "/users/"); idx >= 0 {
			rest := norm[idx+len("/users/"):]
			parts := strings.Split(rest, "/")
			if len(parts) >= 2 && parts[0] != "" &&
				(strings.EqualFold(parts[1], "appdata") || strings.EqualFold(parts[1], "library")) {
				userHomeSlash := norm[:idx+len("/users/")] + parts[0]
				return filepath.FromSlash(userHomeSlash)
			}
		}
		if idx := strings.Index(lower, "/home/"); idx >= 0 {
			rest := norm[idx+len("/home/"):]
			parts := strings.Split(rest, "/")
			if len(parts) >= 2 && parts[0] != "" && strings.EqualFold(parts[1], ".config") {
				userHomeSlash := norm[:idx+len("/home/")] + parts[0]
				return filepath.FromSlash(userHomeSlash)
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home
	}
	return "."
}

// ResolveSlavePath expands empty, ".", "~", and relative remote paths against ResolveUserHome(configDir).
func ResolveSlavePath(configDir, remotePath string) (string, error) {
	p := strings.TrimSpace(remotePath)
	home := ResolveUserHome(configDir)
	if p == "" || p == "." {
		dl := filepath.Join(home, "Downloads")
		if info, err := os.Stat(dl); err == nil && info.IsDir() {
			return dl, nil
		}
		return home, nil
	}
	if p == "~" {
		return home, nil
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return filepath.Join(home, filepath.FromSlash(strings.ReplaceAll(p[2:], "\\", "/"))), nil
	}
	clean := filepath.Clean(filepath.FromSlash(strings.ReplaceAll(p, "\\", "/")))
	if !filepath.IsAbs(clean) && !(len(clean) >= 2 && isASCIIAlpha(clean[0]) && clean[1] == ':') {
		return filepath.Join(home, clean), nil
	}
	return clean, nil
}

// HasTrailingSep reports whether raw ends with '/' or '\'.
func HasTrailingSep(raw string) bool {
	return strings.HasSuffix(raw, "/") || strings.HasSuffix(raw, `\`)
}

// TopRelComponent returns the first path segment of a sanitized slash-normalized relative path.
func TopRelComponent(rel string) string {
	if i := strings.IndexByte(rel, '/'); i >= 0 {
		return rel[:i]
	}
	return rel
}
