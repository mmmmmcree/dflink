//go:build !windows

package selfinstall

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// DefaultInstallDir returns ~/.local/bin (or /usr/local/bin for system installs).
func DefaultInstallDir(system bool) (string, error) {
	if system {
		return "/usr/local/bin", nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "bin"), nil
}

// Install copies dflink into the target bin dir and checks/optionally updates shell PATH.
func Install(opts Options) (Result, error) {
	src, err := ResolveSourcePath(opts.SourcePath)
	if err != nil {
		return Result{}, err
	}
	binDir, err := ResolveBinDir(opts)
	if err != nil {
		return Result{}, err
	}
	dst := filepath.Join(binDir, BinaryName())
	if err := CopyBinaryAtomic(src, dst); err != nil {
		return Result{}, err
	}

	res := Result{
		InstalledPath: dst,
		BinDir:        binDir,
	}
	if opts.NoPath {
		return res, nil
	}

	if ContainsPathEntry(os.Getenv("PATH"), binDir, ":", false) {
		res.AlreadyInPath = true
		return res, nil
	}

	if opts.UpdateShell {
		shell := strings.ToLower(filepath.Base(os.Getenv("SHELL")))
		if shell == "fish" {
			res.Note = fmt.Sprintf("fish shell detected. Run:\n  fish_add_path %s", binDir)
			return res, nil
		}
		profile, err := detectShellProfile()
		if err != nil {
			return res, err
		}
		raw, rerr := os.ReadFile(profile)
		if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return res, rerr
		}
		updated, changed := UpsertShellPathBlock(string(raw), binDir)
		if changed {
			if err := os.WriteFile(profile, []byte(updated), 0o644); err != nil {
				return res, err
			}
			res.PathUpdated = true
			res.Note = fmt.Sprintf("Added PATH block to %s. Run `source %s` or open a new terminal.", profile, profile)
		} else {
			res.AlreadyInPath = true
		}
		return res, nil
	}

	res.Note = fmt.Sprintf("%s is not in PATH yet. Add:\n  export PATH=\"%s:$PATH\"\nOr re-run with: dflink install --update-shell", binDir, binDir)
	return res, nil
}

// Uninstall removes dflink from binDir and strips any managed PATH block from shell profiles.
func Uninstall(opts Options) (Result, error) {
	binDir, err := ResolveBinDir(opts)
	if err != nil {
		return Result{}, err
	}
	dst := filepath.Join(binDir, BinaryName())
	res := Result{
		InstalledPath: dst,
		BinDir:        binDir,
	}

	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return res, fmt.Errorf("remove %s: %w", dst, err)
	}

	if opts.NoPath {
		return res, nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return res, nil
	}
	for _, name := range []string{".zshrc", ".bashrc", ".bash_profile", ".profile"} {
		p := filepath.Join(home, name)
		raw, rerr := os.ReadFile(p)
		if rerr != nil {
			continue
		}
		updated, removed := RemoveShellPathBlock(string(raw))
		if removed {
			if err := os.WriteFile(p, []byte(updated), 0o644); err == nil {
				res.PathUpdated = true
			}
		}
	}
	return res, nil
}

func detectShellProfile() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	shell := strings.ToLower(filepath.Base(os.Getenv("SHELL")))
	switch shell {
	case "zsh":
		return filepath.Join(home, ".zshrc"), nil
	case "bash":
		if runtime.GOOS == "darwin" {
			return filepath.Join(home, ".bash_profile"), nil
		}
		return filepath.Join(home, ".bashrc"), nil
	}
	for _, name := range []string{".zshrc", ".bashrc"} {
		p := filepath.Join(home, name)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return filepath.Join(home, ".profile"), nil
}
