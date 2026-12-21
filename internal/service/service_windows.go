//go:build windows

package service

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"dflink/internal/ipc"
)

func taskName(role string) string {
	return "dflink-" + role
}

func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func vbsQuote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// Install registers a Windows Scheduled Task running at user logon in the interactive desktop
// session via a hidden wscript.exe launcher (no black console window on the desktop).
func Install(opts Options) error {
	role, err := validateRole(opts.Role)
	if err != nil {
		return err
	}
	cleanCfgDir := strings.TrimRight(filepath.Clean(opts.ConfigDir), `\`)
	runtimeDir := filepath.Join(cleanCfgDir, "runtime")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", runtimeDir, err)
	}

	// Launch console binary with window style 0 (hidden) via WScript.Shell.
	innerCmd := fmt.Sprintf(`"%s" %s run --config-dir "%s"`, opts.BinaryPath, role, cleanCfgDir)
	vbsPath := filepath.Join(runtimeDir, fmt.Sprintf("launch-%s.vbs", role))
	vbsBody := fmt.Sprintf("Set sh = CreateObject(\"WScript.Shell\")\r\nsh.Run %s, 0, False\r\n", vbsQuote(innerCmd))
	if err := os.WriteFile(vbsPath, []byte(vbsBody), 0o600); err != nil {
		return fmt.Errorf("write launcher %s: %w", vbsPath, err)
	}

	name := taskName(role)
	wscriptArgs := fmt.Sprintf(`//B //Nologo "%s"`, vbsPath)
	ps := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$user = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
$action = New-ScheduledTaskAction -Execute 'wscript.exe' -Argument %s
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -Hidden
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
Register-ScheduledTask -TaskName %s -Action $action -Trigger $trigger -Settings $settings -Principal $principal -Force | Out-Null
Start-ScheduledTask -TaskName %s
`, psQuote(wscriptArgs), psQuote(name), psQuote(name))

	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", ps)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("register scheduled task %s failed: %w\n%s", name, err, strings.TrimSpace(string(out)))
	}

	if role == "slave" {
		tcpPort := opts.ControlPort
		if tcpPort <= 0 {
			tcpPort = 24801
		}
		udpPort := opts.DiscoveryPort
		if udpPort <= 0 {
			udpPort = 24802
		}
		// Remove stale rules before re-adding to avoid duplicate entries on reinstall.
		_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=dflink-control").Run()
		_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=dflink-discovery").Run()
		fwErr1 := exec.Command("netsh", "advfirewall", "firewall", "add", "rule",
			"name=dflink-control", "dir=in", "action=allow", "protocol=TCP",
			fmt.Sprintf("localport=%d", tcpPort)).Run()
		fwErr2 := exec.Command("netsh", "advfirewall", "firewall", "add", "rule",
			"name=dflink-discovery", "dir=in", "action=allow", "protocol=UDP",
			fmt.Sprintf("localport=%d", udpPort)).Run()
		if fwErr1 != nil || fwErr2 != nil {
			fmt.Printf("NOTE: Scheduled task installed & started. If Windows Firewall blocks incoming connections, run as Administrator:\n")
			fmt.Printf("  netsh advfirewall firewall add rule name=dflink-control dir=in action=allow protocol=TCP localport=%d\n", tcpPort)
			fmt.Printf("  netsh advfirewall firewall add rule name=dflink-discovery dir=in action=allow protocol=UDP localport=%d\n", udpPort)
		}
	}
	return nil
}

// Uninstall stops and removes the Windows Scheduled Task and (for slave) firewall rules.
func Uninstall(role string) error {
	r, err := validateRole(role)
	if err != nil {
		return err
	}
	name := taskName(r)
	_ = exec.Command("schtasks", "/End", "/TN", name).Run()
	out, err := exec.Command("schtasks", "/Delete", "/TN", name, "/F").CombinedOutput()
	if err != nil {
		return fmt.Errorf("delete scheduled task %s: %w\n%s", name, err, strings.TrimSpace(string(out)))
	}
	if r == "slave" {
		_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=dflink-control").Run()
		_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=dflink-discovery").Run()
	}
	return nil
}

// Status returns the Scheduled Task status text.
func Status(role string) (string, error) {
	r, err := validateRole(role)
	if err != nil {
		return "", err
	}
	name := taskName(r)
	out, err := exec.Command("schtasks", "/Query", "/TN", name, "/FO", "LIST").CombinedOutput()
	if err != nil {
		msg := strings.ToLower(string(out))
		if strings.Contains(msg, "cannot find") || strings.Contains(msg, "找不到") {
			return "not installed", nil
		}
		return "", fmt.Errorf("query scheduled task %s failed: %s", name, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

// IsInstalled reports whether the Windows Scheduled Task for role exists.
func IsInstalled(role string) bool {
	r, err := validateRole(role)
	if err != nil {
		return false
	}
	err = exec.Command("schtasks", "/Query", "/TN", taskName(r)).Run()
	return err == nil
}

// RestartIfInstalled gracefully shuts down a running daemon via IPC and restarts its Scheduled Task.
func RestartIfInstalled(role string, configDir string) (bool, error) {
	r, err := validateRole(role)
	if err != nil {
		return false, err
	}
	if !IsInstalled(r) {
		return false, nil
	}
	if configDir != "" {
		if cli, cerr := ipc.NewClient(configDir, r); cerr == nil {
			var out map[string]bool
			ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
			_ = cli.Post(ctx, "/v1/shutdown", map[string]any{}, &out)
			cancel()
			// Wait briefly for the process to exit so the new binary launches cleanly.
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				var st map[string]any
				pctx, pcancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
				gerr := cli.Get(pctx, "/v1/status", &st)
				pcancel()
				if gerr != nil {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
		}
	}
	_ = exec.Command("schtasks", "/End", "/TN", taskName(r)).Run()
	time.Sleep(200 * time.Millisecond)
	if out, err := exec.Command("schtasks", "/Run", "/TN", taskName(r)).CombinedOutput(); err != nil {
		return false, fmt.Errorf("start scheduled task %s failed: %w\n%s", taskName(r), err, strings.TrimSpace(string(out)))
	}
	return true, nil
}
