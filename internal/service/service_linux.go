//go:build linux

package service

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func unitName(role string) string {
	return "dflink-" + role + ".service"
}

func unitPath(role string) (string, error) {
	cfgHome, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cfgHome, "systemd", "user", unitName(role)), nil
}

func escapeSystemdArg(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, `%`, `%%`)
	return s
}

// Install writes a systemd --user service unit and enables/starts it.
func Install(opts Options) error {
	role, err := validateRole(opts.Role)
	if err != nil {
		return err
	}
	up, err := unitPath(role)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(up), 0o755); err != nil {
		return err
	}
	unit := fmt.Sprintf(`[Unit]
Description=dflink %s standalone software KVM daemon
After=graphical-session.target
PartOf=graphical-session.target

[Service]
Type=simple
ExecStart="%s" %s run --config-dir "%s"
Restart=always
RestartSec=2

[Install]
WantedBy=graphical-session.target
`, role, escapeSystemdArg(opts.BinaryPath), role, escapeSystemdArg(opts.ConfigDir))

	if err := os.WriteFile(up, []byte(unit), 0o644); err != nil {
		return err
	}
	sendIPCShutdown(role, opts.ConfigDir)
	if out, err := exec.Command("systemctl", "--user", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl daemon-reload failed: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("systemctl", "--user", "enable", "--now", unitName(role)).CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl enable --now failed: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Uninstall disables/stops and removes the systemd --user unit.
func Uninstall(role string) error {
	r, err := validateRole(role)
	if err != nil {
		return err
	}
	_ = exec.Command("systemctl", "--user", "disable", "--now", unitName(r)).Run()
	up, err := unitPath(r)
	if err != nil {
		return err
	}
	if err := os.Remove(up); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove unit %s: %w", up, err)
	}
	_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	return nil
}

// Status returns systemctl --user status output.
func Status(role string) (string, error) {
	r, err := validateRole(role)
	if err != nil {
		return "", err
	}
	out, err := exec.Command("systemctl", "--user", "status", unitName(r), "--no-pager").CombinedOutput()
	if err != nil && len(out) == 0 {
		return "not installed", nil
	}
	return strings.TrimSpace(string(out)), nil
}

// IsInstalled reports whether the systemd --user unit for role exists.
func IsInstalled(role string) bool {
	r, err := validateRole(role)
	if err != nil {
		return false
	}
	up, err := unitPath(r)
	if err != nil {
		return false
	}
	_, err = os.Stat(up)
	return err == nil
}

// RestartIfInstalled restarts the systemd --user unit for role if installed.
func RestartIfInstalled(role string, _ string) (bool, error) {
	r, err := validateRole(role)
	if err != nil {
		return false, err
	}
	if !IsInstalled(r) {
		return false, nil
	}
	if out, err := exec.Command("systemctl", "--user", "restart", unitName(r)).CombinedOutput(); err != nil {
		return false, fmt.Errorf("systemctl restart %s failed: %w\n%s", unitName(r), err, strings.TrimSpace(string(out)))
	}
	return true, nil
}
