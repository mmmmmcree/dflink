//go:build !windows

package config

import "path/filepath"

// ClipCacheDir returns the staging directory for clipboard file transfers.
func ClipCacheDir(configDir string) string {
	return filepath.Join(configDir, "cache", "clip")
}
