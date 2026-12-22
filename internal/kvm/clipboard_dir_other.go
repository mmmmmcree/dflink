//go:build !windows

package kvm

import "errors"

// NewClipboardForDir returns the platform clipboard (configDir is only used on Windows LocalSystem).
func NewClipboardForDir(_ string) Clipboard {
	return NewClipboard()
}

// RunWinClipHelper is a Windows-only internal subcommand.
func RunWinClipHelper(_ []string) error {
	return errors.New("_win-clip is only supported on Windows")
}
