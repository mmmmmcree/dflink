//go:build windows

package config

import (
	"path/filepath"
	"strings"
)

// ClipCacheDir returns the staging directory for clipboard file transfers.
// On Windows, if configDir lives under ...\Users\<name>\AppData\Roaming or
// non-Temp AppData\Local, files are staged under ...\Users\<name>\.dflink-clip
// instead so Microsoft Store (MSIX) apps with AppData VFS redirection (such as
// OneCommander) can read staged files directly during Shell Paste.
func ClipCacheDir(configDir string) string {
	clean := filepath.Clean(configDir)
	norm := strings.ReplaceAll(clean, "\\", "/")
	lower := strings.ToLower(norm)

	if idx := strings.Index(lower, "/users/"); idx >= 0 {
		restNorm := norm[idx+len("/users/"):]
		restLower := lower[idx+len("/users/"):]
		parts := strings.Split(restNorm, "/")
		lowerParts := strings.Split(restLower, "/")
		if len(parts) >= 3 && parts[0] != "" && lowerParts[1] == "appdata" {
			userHome := filepath.FromSlash(norm[:idx+len("/users/")] + parts[0])
			switch lowerParts[2] {
			case "roaming":
				return filepath.Join(userHome, ".dflink-clip")
			case "local":
				if len(lowerParts) < 4 || lowerParts[3] != "temp" {
					return filepath.Join(userHome, ".dflink-clip")
				}
			}
		}
	}
	return filepath.Join(clean, "cache", "clip")
}
