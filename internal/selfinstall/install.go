package selfinstall

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	shellBlockStart = "# >>> dflink PATH >>>"
	shellBlockEnd   = "# <<< dflink PATH <<<"
)

// Options controls installing or uninstalling the dflink CLI binary.
type Options struct {
	SourcePath  string
	Dir         string
	System      bool
	UpdateShell bool
	NoPath      bool
}

// Result describes the outcome of Install or Uninstall.
type Result struct {
	InstalledPath string
	BinDir        string
	PathUpdated   bool
	AlreadyInPath bool
	Note          string
}

// BinaryName returns the installed executable filename for the current OS.
func BinaryName() string {
	if runtime.GOOS == "windows" {
		return "dflink.exe"
	}
	return "dflink"
}

// ResolveSourcePath returns the symlink-resolved path to the source executable.
func ResolveSourcePath(configured string) (string, error) {
	p := configured
	if p == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("locate executable: %w", err)
		}
		p = exe
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if resolved, rerr := filepath.EvalSymlinks(abs); rerr == nil {
		return resolved, nil
	}
	return abs, nil
}

// ResolveBinDir resolves the target install directory from opts or platform default.
func ResolveBinDir(opts Options) (string, error) {
	if strings.TrimSpace(opts.Dir) != "" {
		return filepath.Abs(opts.Dir)
	}
	return DefaultInstallDir(opts.System)
}

// NormalizeDir trims whitespace and trailing separators for PATH entry comparison.
func NormalizeDir(dir string, caseInsensitive bool) string {
	s := strings.TrimSpace(dir)
	s = strings.TrimRight(s, `/\`)
	if caseInsensitive {
		s = strings.ToLower(s)
	}
	return s
}

// ContainsPathEntry reports whether dir is already present in pathVal.
func ContainsPathEntry(pathVal, dir, sep string, caseInsensitive bool) bool {
	target := NormalizeDir(dir, caseInsensitive)
	if target == "" {
		return false
	}
	for _, entry := range strings.Split(pathVal, sep) {
		if NormalizeDir(entry, caseInsensitive) == target {
			return true
		}
	}
	return false
}

// AddPathEntry appends dir to pathVal if not already present.
// Returns the updated value and true if modified.
func AddPathEntry(pathVal, dir, sep string, caseInsensitive bool) (string, bool) {
	trimmedDir := strings.TrimSpace(dir)
	if trimmedDir == "" {
		return pathVal, false
	}
	if ContainsPathEntry(pathVal, trimmedDir, sep, caseInsensitive) {
		return pathVal, false
	}
	if strings.TrimSpace(pathVal) == "" {
		return trimmedDir, true
	}
	if strings.HasSuffix(pathVal, sep) {
		return pathVal + trimmedDir, true
	}
	return pathVal + sep + trimmedDir, true
}

// RemovePathEntry removes all entries matching dir from pathVal.
// Returns the updated value and true if modified.
func RemovePathEntry(pathVal, dir, sep string, caseInsensitive bool) (string, bool) {
	target := NormalizeDir(dir, caseInsensitive)
	if target == "" || pathVal == "" {
		return pathVal, false
	}
	parts := strings.Split(pathVal, sep)
	kept := make([]string, 0, len(parts))
	removed := false
	for _, entry := range parts {
		if NormalizeDir(entry, caseInsensitive) == target {
			removed = true
			continue
		}
		kept = append(kept, entry)
	}
	if !removed {
		return pathVal, false
	}
	return strings.Join(kept, sep), true
}

// UpsertShellPathBlock adds or replaces the managed dflink PATH block in a shell profile.
func UpsertShellPathBlock(content, binDir string) (string, bool) {
	cleaned, _ := RemoveShellPathBlock(content)
	escaped := strings.ReplaceAll(binDir, `"`, `\"`)
	block := fmt.Sprintf("%s\nexport PATH=\"%s:$PATH\"\n%s\n", shellBlockStart, escaped, shellBlockEnd)

	var out strings.Builder
	out.WriteString(cleaned)
	if cleaned != "" && !strings.HasSuffix(cleaned, "\n") {
		out.WriteByte('\n')
	}
	if cleaned != "" {
		out.WriteByte('\n')
	}
	out.WriteString(block)
	updated := out.String()
	if updated == content {
		return content, false
	}
	return updated, true
}

// RemoveShellPathBlock strips the managed dflink PATH block from a shell profile.
func RemoveShellPathBlock(content string) (string, bool) {
	startIdx := strings.Index(content, shellBlockStart)
	if startIdx < 0 {
		return content, false
	}
	endRel := strings.Index(content[startIdx:], shellBlockEnd)
	if endRel < 0 {
		return content, false
	}
	endIdx := startIdx + endRel + len(shellBlockEnd)
	if endIdx < len(content) && content[endIdx] == '\r' {
		endIdx++
	}
	if endIdx < len(content) && content[endIdx] == '\n' {
		endIdx++
	}
	// Collapse one preceding blank line added on insert.
	cutStart := startIdx
	if cutStart >= 2 && content[cutStart-2:cutStart] == "\n\n" {
		cutStart--
	} else if cutStart >= 3 && content[cutStart-3:cutStart] == "\n\r\n" {
		cutStart -= 2
	}
	return content[:cutStart] + content[endIdx:], true
}

// CopyBinaryAtomic copies src to dst atomically with executable permissions.
// If src and dst refer to the same file, it is a no-op.
// If overwriting a running binary on Windows fails, it swaps via a .old file.
func CopyBinaryAtomic(src, dst string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("stat source %s: %w", src, err)
	}
	if dstInfo, err := os.Stat(dst); err == nil && os.SameFile(srcInfo, dstInfo) {
		return nil
	}

	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}

	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("open source %s: %w", src, err)
	}
	defer in.Close()

	tmp, err := os.CreateTemp(dir, ".dflink-install-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("copy binary: %w", err)
	}
	if err := tmp.Chmod(0o755); err != nil {
		_ = err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync binary: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close binary: %w", err)
	}

	if err := os.Rename(tmpName, dst); err != nil {
		oldPath := dst + ".old"
		_ = os.Remove(oldPath)
		rerr := os.Rename(dst, oldPath)
		if rerr != nil {
			oldPath = fmt.Sprintf("%s.old.%d", dst, time.Now().UnixNano())
			rerr = os.Rename(dst, oldPath)
		}
		if rerr != nil {
			return fmt.Errorf("replace %s: %w (backup err: %v)", dst, err, rerr)
		}
		if rerr := os.Rename(tmpName, dst); rerr != nil {
			_ = os.Rename(oldPath, dst)
			return fmt.Errorf("move new binary to %s: %w", dst, rerr)
		}
		_ = os.Remove(oldPath)
	}
	cleanup = false
	return nil
}
