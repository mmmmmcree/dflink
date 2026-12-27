//go:build darwin

package service

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"dflink/internal/config"
)

// ResolveConfigDir returns the resolved configuration directory on macOS.
func ResolveConfigDir(explicitDir string, _ bool, _ string) (string, error) {
	return config.DefaultConfigDir(explicitDir)
}

func label(role string) string {
	return "com.dflink." + role
}

func plistPath(role string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", label(role)+".plist"), nil
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

// Install writes a user LaunchAgent plist (Aqua GUI session, UTF-8 locale) and loads it with launchctl.
func Install(opts Options) error {
	role, err := validateRole(opts.Role)
	if err != nil {
		return err
	}
	pp, err := plistPath(role)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(pp), 0o755); err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		home = "/"
	}

	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>WorkingDirectory</key>
  <string>%s</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>%s</string>
    <string>run</string>
    <string>--config-dir</string>
    <string>%s</string>
  </array>
  <key>EnvironmentVariables</key>
  <dict>
    <key>LANG</key>
    <string>en_US.UTF-8</string>
    <key>LC_CTYPE</key>
    <string>UTF-8</string>
  </dict>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>LimitLoadToSessionType</key>
  <string>Aqua</string>
  <key>StandardOutPath</key>
  <string>/dev/null</string>
  <key>StandardErrorPath</key>
  <string>/dev/null</string>
</dict>
</plist>
`, label(role), xmlEscape(home), xmlEscape(opts.BinaryPath), role, xmlEscape(opts.ConfigDir))

	if err := os.WriteFile(pp, []byte(plist), 0o644); err != nil {
		return err
	}
	sendIPCShutdown(role, opts.ConfigDir)
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	_ = exec.Command("launchctl", "bootout", domain, pp).Run()

	var lastOut []byte
	var lastErr error
	for i := 0; i < 8; i++ {
		lastOut, lastErr = exec.Command("launchctl", "bootstrap", domain, pp).CombinedOutput()
		if lastErr == nil {
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("launchctl bootstrap failed: %w\n%s", lastErr, strings.TrimSpace(string(lastOut)))
}

// Uninstall unloads and deletes the LaunchAgent plist.
func Uninstall(role string) error {
	r, err := validateRole(role)
	if err != nil {
		return err
	}
	pp, err := plistPath(r)
	if err != nil {
		return err
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	_ = exec.Command("launchctl", "bootout", domain, pp).Run()
	if err := os.Remove(pp); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Status checks launchctl status for the LaunchAgent.
func Status(role string) (string, error) {
	r, err := validateRole(role)
	if err != nil {
		return "", err
	}
	target := fmt.Sprintf("gui/%d/%s", os.Getuid(), label(r))
	out, err := exec.Command("launchctl", "print", target).CombinedOutput()
	if err != nil {
		return "not installed / not loaded", nil
	}
	return strings.TrimSpace(string(out)), nil
}

// IsInstalled reports whether the LaunchAgent plist for role exists.
func IsInstalled(role string) bool {
	r, err := validateRole(role)
	if err != nil {
		return false
	}
	pp, err := plistPath(r)
	if err != nil {
		return false
	}
	_, err = os.Stat(pp)
	return err == nil
}

// RestartIfInstalled restarts the LaunchAgent for role if installed.
func RestartIfInstalled(role string, _ string) (bool, error) {
	r, err := validateRole(role)
	if err != nil {
		return false, err
	}
	pp, err := plistPath(r)
	if err != nil {
		return false, err
	}
	if _, err := os.Stat(pp); err != nil {
		return false, nil
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	target := fmt.Sprintf("%s/%s", domain, label(r))
	if err := exec.Command("launchctl", "kickstart", "-k", target).Run(); err == nil {
		return true, nil
	}
	_ = exec.Command("launchctl", "bootout", domain, pp).Run()
	time.Sleep(200 * time.Millisecond)
	if out, err := exec.Command("launchctl", "bootstrap", domain, pp).CombinedOutput(); err != nil {
		return false, fmt.Errorf("launchctl bootstrap failed: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	return true, nil
}
