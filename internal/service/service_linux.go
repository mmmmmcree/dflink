//go:build linux

package service

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"dflink/internal/config"
)

const (
	uinputModuleConf = "/etc/modules-load.d/dflink-uinput.conf"
	uinputUdevRule   = "/etc/udev/rules.d/99-dflink-uinput.rules"
	uinputRuleBody   = "KERNEL==\"uinput\", MODE=\"0660\", GROUP=\"input\", TAG+=\"uaccess\", OPTIONS+=\"static_node=uinput\"\n"
)

func unitName(role string) string {
	return "dflink-" + role + ".service"
}

func systemUnitPath(role string) string {
	return filepath.Join("/etc/systemd/system", unitName(role))
}

func userUnitPathForHome(home, role string) string {
	return filepath.Join(home, ".config", "systemd", "user", unitName(role))
}

func unitPath(role string) (string, error) {
	cfgHome, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cfgHome, "systemd", "user", unitName(role)), nil
}

func systemUnitExists(role string) bool {
	_, err := os.Stat(systemUnitPath(role))
	return err == nil
}

func escapeSystemdArg(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, `%`, `%%`)
	return s
}

func renderUserUnit(role, binaryPath, configDir string) string {
	return fmt.Sprintf(`[Unit]
Description=dflink %s standalone software KVM daemon
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart="%s" %s run --config-dir "%s"
Restart=always
RestartSec=2

[Install]
WantedBy=default.target
`, role, escapeSystemdArg(binaryPath), role, escapeSystemdArg(configDir))
}

func renderSystemUnit(role, binaryPath, configDir, runUser, homeDir string, addInputGroup bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, `[Unit]
Description=dflink %s standalone software KVM daemon (system)
After=network-online.target systemd-udev-settle.service
Wants=network-online.target

[Service]
Type=simple
User=%s
`, role, runUser)
	if addInputGroup && runUser != "" && runUser != "root" {
		b.WriteString("SupplementaryGroups=input\n")
	}
	b.WriteString("Environment=DFLINK_SYSTEM_SERVICE=1\n")
	if homeDir != "" {
		fmt.Fprintf(&b, "Environment=\"HOME=%s\"\n", escapeSystemdArg(homeDir))
	}
	fmt.Fprintf(&b, `ExecStart="%s" %s run --config-dir "%s"
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
`, escapeSystemdArg(binaryPath), role, escapeSystemdArg(configDir))
	return b.String()
}

func targetUser(explicit string) (*user.User, error) {
	name := strings.TrimSpace(explicit)
	if name == "" && os.Geteuid() == 0 {
		name = strings.TrimSpace(os.Getenv("SUDO_USER"))
	}
	if name != "" {
		return user.Lookup(name)
	}
	return user.Current()
}

// ResolveConfigDir picks the user's existing ~/.config/dflink when invoked via sudo / --system
// unless an explicit --config-dir or DFLINK_CONFIG_DIR is provided.
func ResolveConfigDir(explicitDir string, system bool, userName string) (string, error) {
	if explicitDir != "" || os.Getenv("DFLINK_CONFIG_DIR") != "" {
		return config.DefaultConfigDir(explicitDir)
	}
	if system || strings.TrimSpace(userName) != "" || (os.Geteuid() == 0 && strings.TrimSpace(os.Getenv("SUDO_USER")) != "") {
		u, err := targetUser(userName)
		if err != nil {
			return "", fmt.Errorf("resolve target user config dir: %w", err)
		}
		return filepath.Join(u.HomeDir, ".config", "dflink"), nil
	}
	return config.DefaultConfigDir("")
}

func ensureUInputBootSetup() {
	if _, err := os.Stat(uinputModuleConf); os.IsNotExist(err) {
		_ = os.MkdirAll(filepath.Dir(uinputModuleConf), 0o755)
		_ = os.WriteFile(uinputModuleConf, []byte("uinput\n"), 0o644)
	}
	if _, err := os.Stat(uinputUdevRule); os.IsNotExist(err) {
		_ = os.MkdirAll(filepath.Dir(uinputUdevRule), 0o755)
		_ = os.WriteFile(uinputUdevRule, []byte(uinputRuleBody), 0o644)
	}
	_ = exec.Command("modprobe", "uinput").Run()
	_ = exec.Command("udevadm", "control", "--reload-rules").Run()
	_ = exec.Command("udevadm", "trigger", "/dev/uinput").Run()
}

func removeUserUnitForAccount(u *user.User, role string) {
	if u == nil || u.HomeDir == "" {
		return
	}
	up := userUnitPathForHome(u.HomeDir, role)
	if _, err := os.Stat(up); err == nil {
		uid, err1 := strconv.ParseUint(u.Uid, 10, 32)
		gid, err2 := strconv.ParseUint(u.Gid, 10, 32)
		cmd := exec.Command("systemctl", "--user", "disable", "--now", unitName(role))
		if err1 == nil {
			cmd.Env = append(os.Environ(),
				fmt.Sprintf("XDG_RUNTIME_DIR=/run/user/%d", uid),
				fmt.Sprintf("DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/%d/bus", uid),
			)
		}
		if err1 == nil && err2 == nil && os.Geteuid() == 0 && uid != 0 {
			cmd.SysProcAttr = &syscall.SysProcAttr{
				Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid)},
			}
		}
		_ = cmd.Run()
		_ = os.Remove(up)
	}
	userSystemd := filepath.Join(u.HomeDir, ".config", "systemd", "user")
	for _, target := range []string{"default.target.wants", "graphical-session.target.wants"} {
		_ = os.Remove(filepath.Join(userSystemd, target, unitName(role)))
	}
}

func installSystemUnit(role string, opts Options) error {
	if os.Geteuid() != 0 {
		return fmt.Errorf("--system requires root privileges; re-run with sudo")
	}
	u, err := targetUser(opts.User)
	if err != nil {
		return fmt.Errorf("lookup user %q: %w", opts.User, err)
	}
	ensureUInputBootSetup()
	removeUserUnitForAccount(u, role)
	sendIPCShutdown(role, opts.ConfigDir)

	_, gerr := user.LookupGroup("input")
	addInputGroup := gerr == nil
	unit := renderSystemUnit(role, opts.BinaryPath, opts.ConfigDir, u.Username, u.HomeDir, addInputGroup)
	sp := systemUnitPath(role)
	if err := os.MkdirAll(filepath.Dir(sp), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(sp, []byte(unit), 0o644); err != nil {
		return err
	}
	if out, err := exec.Command("systemctl", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl daemon-reload failed: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("systemctl", "enable", "--now", unitName(role)).CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl enable --now %s failed: %w\n%s", unitName(role), err, strings.TrimSpace(string(out)))
	}
	fmt.Printf("Installed system service %s (user=%s, input_group=%v, survives logout and starts before login).\n", sp, u.Username, addInputGroup && u.Username != "root")
	return nil
}

// Install writes either a system-level systemd unit (--system, pre-login & logout-safe)
// or a logout-resilient systemd --user unit (WantedBy=default.target).
func Install(opts Options) error {
	role, err := validateRole(opts.Role)
	if err != nil {
		return err
	}
	if opts.System {
		return installSystemUnit(role, opts)
	}
	if systemUnitExists(role) {
		return fmt.Errorf("system service already installed at %s; re-run with `sudo dflink %s service install --system` to update, or `sudo dflink %s service uninstall` first", systemUnitPath(role), role, role)
	}
	up, err := unitPath(role)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(up), 0o755); err != nil {
		return err
	}
	unit := renderUserUnit(role, opts.BinaryPath, opts.ConfigDir)
	if err := os.WriteFile(up, []byte(unit), 0o644); err != nil {
		return err
	}
	// Drop any stale graphical-session.target.wants link left by earlier installs.
	_ = os.Remove(filepath.Join(filepath.Dir(up), "graphical-session.target.wants", unitName(role)))
	sendIPCShutdown(role, opts.ConfigDir)
	if out, err := exec.Command("systemctl", "--user", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl daemon-reload failed: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	if out, err := exec.Command("systemctl", "--user", "enable", "--now", unitName(role)).CombinedOutput(); err != nil {
		return fmt.Errorf("systemctl enable --now failed: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	if u, uerr := user.Current(); uerr == nil {
		out, lerr := exec.Command("loginctl", "show-user", u.Username, "-p", "Linger").Output()
		if lerr != nil || !strings.Contains(string(out), "Linger=yes") {
			fmt.Printf("tip: to keep dflink running after logout, run `sudo loginctl enable-linger %s` or switch to `sudo dflink %s service install --system` for login-screen control.\n", u.Username, role)
		}
	}
	return nil
}

// Uninstall disables/stops and removes the system unit (if installed) and any user unit.
func Uninstall(role string) error {
	r, err := validateRole(role)
	if err != nil {
		return err
	}
	if systemUnitExists(r) {
		if os.Geteuid() != 0 {
			return fmt.Errorf("system service installed at %s; re-run with sudo", systemUnitPath(r))
		}
		_ = exec.Command("systemctl", "disable", "--now", unitName(r)).Run()
		if err := os.Remove(systemUnitPath(r)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove unit %s: %w", systemUnitPath(r), err)
		}
		_ = exec.Command("systemctl", "daemon-reload").Run()
	}
	if os.Geteuid() == 0 {
		if sudo := strings.TrimSpace(os.Getenv("SUDO_USER")); sudo != "" {
			if u, uerr := user.Lookup(sudo); uerr == nil {
				removeUserUnitForAccount(u, r)
			}
		}
	}
	_ = exec.Command("systemctl", "--user", "disable", "--now", unitName(r)).Run()
	up, err := unitPath(r)
	if err == nil {
		if rerr := os.Remove(up); rerr != nil && !os.IsNotExist(rerr) {
			return fmt.Errorf("remove unit %s: %w", up, rerr)
		}
		_ = os.Remove(filepath.Join(filepath.Dir(up), "graphical-session.target.wants", unitName(r)))
		_ = os.Remove(filepath.Join(filepath.Dir(up), "default.target.wants", unitName(r)))
	}
	_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
	return nil
}

// Status returns systemctl status output (system unit if installed, else user unit).
func Status(role string) (string, error) {
	r, err := validateRole(role)
	if err != nil {
		return "", err
	}
	var cmd *exec.Cmd
	if systemUnitExists(r) {
		cmd = exec.Command("systemctl", "status", unitName(r), "--no-pager")
	} else {
		cmd = exec.Command("systemctl", "--user", "status", unitName(r), "--no-pager")
	}
	out, err := cmd.CombinedOutput()
	if err != nil && len(out) == 0 {
		return "not installed", nil
	}
	return strings.TrimSpace(string(out)), nil
}

// IsInstalled reports whether either a system or user systemd unit for role exists.
func IsInstalled(role string) bool {
	r, err := validateRole(role)
	if err != nil {
		return false
	}
	if systemUnitExists(r) {
		return true
	}
	up, err := unitPath(r)
	if err != nil {
		return false
	}
	_, err = os.Stat(up)
	return err == nil
}

// RestartIfInstalled restarts the system unit (if installed) or the systemd --user unit.
func RestartIfInstalled(role string, _ string) (bool, error) {
	r, err := validateRole(role)
	if err != nil {
		return false, err
	}
	if systemUnitExists(r) {
		if out, err := exec.Command("systemctl", "restart", unitName(r)).CombinedOutput(); err != nil {
			hint := ""
			if os.Geteuid() != 0 {
				hint = fmt.Sprintf(" (try: sudo dflink %s service restart)", r)
			}
			return false, fmt.Errorf("systemctl restart %s failed%s: %w\n%s", unitName(r), hint, err, strings.TrimSpace(string(out)))
		}
		return true, nil
	}
	if !IsInstalled(r) {
		return false, nil
	}
	if out, err := exec.Command("systemctl", "--user", "restart", unitName(r)).CombinedOutput(); err != nil {
		return false, fmt.Errorf("systemctl restart %s failed: %w\n%s", unitName(r), err, strings.TrimSpace(string(out)))
	}
	return true, nil
}
