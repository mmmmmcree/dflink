//go:build darwin

package kvm

import "os/exec"

type darwinClipboard struct{}

// NewClipboard uses macOS pbpaste/pbcopy.
func NewClipboard() Clipboard { return &darwinClipboard{} }

func (d *darwinClipboard) ReadText() (string, error) {
	out, err := exec.Command("pbpaste").Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func (d *darwinClipboard) WriteText(text string) error {
	cmd := exec.Command("pbcopy")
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
