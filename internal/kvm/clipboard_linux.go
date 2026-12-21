//go:build linux

package kvm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"time"
)

const linuxClipboardTimeout = 1500 * time.Millisecond

type linuxClipboard struct{}

// NewClipboard auto-detects Wayland (wl-paste/wl-copy when WAYLAND_DISPLAY is set)
// or X11 (xclip/xsel), with graceful fallback on errors.
func NewClipboard() Clipboard { return &linuxClipboard{} }

func (l *linuxClipboard) ReadText() (string, error) {
	foundTool := false
	try := func(bin string, args ...string) (string, bool) {
		p, err := exec.LookPath(bin)
		if err != nil {
			return "", false
		}
		foundTool = true
		ctx, cancel := context.WithTimeout(context.Background(), linuxClipboardTimeout)
		defer cancel()
		out, err := exec.CommandContext(ctx, p, args...).Output()
		if err != nil {
			return "", false
		}
		return string(out), true
	}

	if os.Getenv("WAYLAND_DISPLAY") != "" {
		if txt, ok := try("wl-paste", "--no-newline"); ok {
			return txt, nil
		}
	}
	if txt, ok := try("xclip", "-selection", "clipboard", "-o"); ok {
		return txt, nil
	}
	if txt, ok := try("xsel", "--clipboard", "--output"); ok {
		return txt, nil
	}
	if foundTool {
		return "", nil
	}
	return "", errors.New("no clipboard utility found (install wl-clipboard or xclip)")
}

func (l *linuxClipboard) WriteText(text string) error {
	writeWith := func(bin string, args ...string) (bool, error) {
		p, err := exec.LookPath(bin)
		if err != nil {
			return false, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), linuxClipboardTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, p, args...)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return true, err
		}
		if err := cmd.Start(); err != nil {
			return true, err
		}
		_, _ = stdin.Write([]byte(text))
		_ = stdin.Close()
		return true, cmd.Wait()
	}

	if os.Getenv("WAYLAND_DISPLAY") != "" {
		if found, err := writeWith("wl-copy"); found && err == nil {
			return nil
		}
	}
	if found, err := writeWith("xclip", "-selection", "clipboard"); found && err == nil {
		return nil
	}
	if found, err := writeWith("xsel", "--clipboard", "--input"); found && err == nil {
		return nil
	}
	return errors.New("no working clipboard utility found (install wl-clipboard or xclip)")
}
