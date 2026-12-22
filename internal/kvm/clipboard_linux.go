//go:build linux

package kvm

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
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

func (l *linuxClipboard) ReadFiles() ([]string, error) {
	readURI := func(listBin string, listArgs []string, readBin string, readArgs []string) ([]string, bool) {
		lp, err := exec.LookPath(listBin)
		if err != nil {
			return nil, false
		}
		rp, err := exec.LookPath(readBin)
		if err != nil {
			return nil, false
		}
		lctx, lcancel := context.WithTimeout(context.Background(), linuxClipboardTimeout)
		typesOut, err := exec.CommandContext(lctx, lp, listArgs...).Output()
		lcancel()
		if err != nil {
			return nil, false
		}
		hasURI := false
		for _, line := range strings.Split(string(typesOut), "\n") {
			if strings.TrimSpace(line) == "text/uri-list" {
				hasURI = true
				break
			}
		}
		if !hasURI {
			return nil, true
		}
		rctx, rcancel := context.WithTimeout(context.Background(), linuxClipboardTimeout)
		out, err := exec.CommandContext(rctx, rp, readArgs...).Output()
		rcancel()
		if err != nil {
			return nil, false
		}
		return parseFileURIList(string(out)), true
	}

	if os.Getenv("WAYLAND_DISPLAY") != "" {
		if files, ok := readURI("wl-paste", []string{"--list-types"}, "wl-paste", []string{"--type", "text/uri-list"}); ok {
			return files, nil
		}
	}
	if files, ok := readURI("xclip", []string{"-selection", "clipboard", "-t", "TARGETS", "-o"}, "xclip", []string{"-selection", "clipboard", "-t", "text/uri-list", "-o"}); ok {
		return files, nil
	}
	return nil, nil
}

func (l *linuxClipboard) WriteFiles(paths []string) error {
	uriList := formatFileURIList(paths)
	if uriList == "" {
		return errors.New("no file paths to write to clipboard")
	}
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
		_, _ = stdin.Write([]byte(uriList))
		_ = stdin.Close()
		return true, cmd.Wait()
	}

	if os.Getenv("WAYLAND_DISPLAY") != "" {
		if found, err := writeWith("wl-copy", "--type", "text/uri-list"); found && err == nil {
			return nil
		}
	}
	if found, err := writeWith("xclip", "-selection", "clipboard", "-t", "text/uri-list"); found && err == nil {
		return nil
	}
	return errors.New("no working clipboard utility for text/uri-list (install wl-clipboard or xclip)")
}
