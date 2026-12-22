package config

import (
	"os"
	"path/filepath"
)

// DefaultConfigDir returns the resolved configuration directory.
// Precedence: explicit customDir > DFLINK_CONFIG_DIR env > os.UserConfigDir()/dflink.
func DefaultConfigDir(customDir string) (string, error) {
	if customDir != "" {
		return filepath.Abs(customDir)
	}
	if env := os.Getenv("DFLINK_CONFIG_DIR"); env != "" {
		return filepath.Abs(env)
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "dflink"), nil
}

// RuntimeDir returns the runtime directory for ephemeral local IPC info.
func RuntimeDir(configDir string) string {
	return filepath.Join(configDir, "runtime")
}

// ClipCacheDir returns the staging directory for clipboard file transfers.
func ClipCacheDir(configDir string) string {
	return filepath.Join(configDir, "cache", "clip")
}

// MasterConfigPath returns the path to master.json.
func MasterConfigPath(configDir string) string {
	return filepath.Join(configDir, "master.json")
}

// SlaveConfigPath returns the path to slave.json.
func SlaveConfigPath(configDir string) string {
	return filepath.Join(configDir, "slave.json")
}
