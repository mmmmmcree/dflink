//go:build !windows

package service

import "errors"

// RunWindowsServiceHost is only supported on Windows.
func RunWindowsServiceHost(role, configDir string) error {
	return errors.New("windows service host is only supported on Windows")
}
