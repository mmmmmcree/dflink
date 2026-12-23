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

func isGTKDesktop() bool {
	desk := strings.ToUpper(os.Getenv("XDG_CURRENT_DESKTOP"))
	for _, k := range []string{"GNOME", "XFCE", "CINNAMON", "MATE", "BUDGIE", "PANTHEON"} {
		if strings.Contains(desk, k) {
			return true
		}
	}
	return false
}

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
		if _, err := exec.LookPath("wl-paste"); err == nil {
			// Do not fall through to XWayland xclip/xsel on empty Wayland clipboards.
			if txt, ok := try("wl-paste", "--no-newline"); ok {
				return txt, nil
			}
			return "", nil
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
		if found, err := writeWith("wl-copy"); found {
			return err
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
	readURI := func(listBin string, listArgs []string, readBin string, readArgsFn func(mime string) []string) ([]string, bool) {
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
		mime := ""
		for _, line := range strings.Split(string(typesOut), "\n") {
			t := strings.TrimSpace(line)
			if t == "x-special/gnome-copied-files" {
				mime = t
				break
			}
			if t == "text/uri-list" && mime == "" {
				mime = t
			}
		}
		if mime == "" {
			return nil, true
		}
		rctx, rcancel := context.WithTimeout(context.Background(), linuxClipboardTimeout)
		out, err := exec.CommandContext(rctx, rp, readArgsFn(mime)...).Output()
		rcancel()
		if err != nil {
			return nil, false
		}
		return parseFileURIList(string(out)), true
	}

	if os.Getenv("WAYLAND_DISPLAY") != "" {
		if _, err := exec.LookPath("wl-paste"); err == nil {
			if files, ok := readURI("wl-paste", []string{"--list-types"}, "wl-paste", func(mime string) []string {
				return []string{"--type", mime}
			}); ok {
				return files, nil
			}
			return nil, nil
		}
	}
	if files, ok := readURI("xclip", []string{"-selection", "clipboard", "-t", "TARGETS", "-o"}, "xclip", func(mime string) []string {
		return []string{"-selection", "clipboard", "-t", mime, "-o"}
	}); ok {
		return files, nil
	}
	return nil, nil
}

func (l *linuxClipboard) WriteFiles(paths []string) error {
	mime := "text/uri-list"
	payload := formatFileURIList(paths)
	if isGTKDesktop() {
		mime = "x-special/gnome-copied-files"
		payload = formatGnomeCopiedFiles(paths)
	}
	if payload == "" {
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
		_, _ = stdin.Write([]byte(payload))
		_ = stdin.Close()
		return true, cmd.Wait()
	}

	if os.Getenv("WAYLAND_DISPLAY") != "" {
		if found, err := writeWith("wl-copy", "--type", mime); found {
			return err
		}
	}
	if found, err := writeWith("xclip", "-selection", "clipboard", "-t", mime); found && err == nil {
		return nil
	}
	return errors.New("no working clipboard utility for file list (install wl-clipboard or xclip)")
}
