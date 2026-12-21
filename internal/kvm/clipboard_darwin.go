//go:build darwin

package kvm

import (
	"context"
	"os/exec"
	"time"
)

const darwinClipboardTimeout = 1500 * time.Millisecond

type darwinClipboard struct{}

// NewClipboard uses macOS pbpaste/pbcopy.
func NewClipboard() Clipboard { return &darwinClipboard{} }

func (d *darwinClipboard) ReadText() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), darwinClipboardTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "pbpaste").Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func (d *darwinClipboard) WriteText(text string) error {
	ctx, cancel := context.WithTimeout(context.Background(), darwinClipboardTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "pbcopy")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	_, _ = stdin.Write([]byte(text))
	_ = stdin.Close()
	return cmd.Wait()
}
