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

// stopRunningDaemon stops the scheduled task and any detached `dflink.exe <role> run`
// process (including older binaries that predate IPC /v1/shutdown).
func stopRunningDaemon(role, configDir string) {
	if configDir != "" {
		if cli, cerr := ipc.NewClient(configDir, role); cerr == nil {
			var out map[string]bool
			ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
			_ = cli.Post(ctx, "/v1/shutdown", map[string]any{}, &out)
			cancel()
			deadline := time.Now().Add(1500 * time.Millisecond)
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
	_ = exec.Command("schtasks", "/End", "/TN", taskName(role)).Run()
	ps := fmt.Sprintf(
		"$self = %d; Get-CimInstance Win32_Process -Filter \"Name='dflink.exe'\" | Where-Object { $_.ProcessId -ne $self -and $_.CommandLine -match '\\b%s\\s+run\\b' } | ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }",
		os.Getpid(), role,
	)
	_ = exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", ps).Run()
	time.Sleep(250 * time.Millisecond)
}

func isAdmin() bool {
	ps := "([Security.Principal.WindowsPrincipal][Security.Principal.WindowsIdentity]::GetCurrent()).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)"
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", ps).Output()
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(string(out)), "true")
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

	// Ensure any stale detached daemon process (possibly running an older binary) is stopped first.
	stopRunningDaemon(role, cleanCfgDir)

	// Launch console binary with window style 0 (hidden) via WScript.Shell.
	innerCmd := fmt.Sprintf(`"%s" %s run --config-dir "%s"`, opts.BinaryPath, role, cleanCfgDir)
	vbsPath := filepath.Join(runtimeDir, fmt.Sprintf("launch-%s.vbs", role))
	vbsBody := fmt.Sprintf("Set sh = CreateObject(\"WScript.Shell\")\r\nsh.Run %s, 0, False\r\n", vbsQuote(innerCmd))
	if err := os.WriteFile(vbsPath, []byte(vbsBody), 0o600); err != nil {
		return fmt.Errorf("write launcher %s: %w", vbsPath, err)
	}

	admin := isAdmin()
	runLevel := "Limited"
	if admin {
		runLevel = "Highest"
	}

	name := taskName(role)
	wscriptArgs := fmt.Sprintf(`//B //Nologo "%s"`, vbsPath)
	ps := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
$user = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
$action = New-ScheduledTaskAction -Execute 'wscript.exe' -Argument %s
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -Hidden
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel %s
Register-ScheduledTask -TaskName %s -Action $action -Trigger $trigger -Settings $settings -Principal $principal -Force | Out-Null
Start-ScheduledTask -TaskName %s
`, psQuote(wscriptArgs), runLevel, psQuote(name), psQuote(name))

	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", ps)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("register scheduled task %s failed: %w\n%s", name, err, strings.TrimSpace(string(out)))
	}

	if role == "slave" {
		if !admin {
			fmt.Println("NOTE: Installed with Limited privileges; if an elevated/Administrator window is focused on Slave, Windows UIPI blocks input injection. Re-run 'dflink slave service install' as Administrator to allow control over elevated windows.")
		}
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
	stopRunningDaemon(r, "")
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

func upgradeTaskRunLevelIfLimited(name string) {
	ps := fmt.Sprintf(`
$t = Get-ScheduledTask -TaskName %s -ErrorAction SilentlyContinue
if ($t -and $t.Principal.RunLevel -ne 'Highest') {
	$user = [System.Security.Principal.WindowsIdentity]::GetCurrent().Name
	$p = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Highest
	Set-ScheduledTask -TaskName %s -Principal $p | Out-Null
}
`, psQuote(name), psQuote(name))
	_ = exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", ps).Run()
}

func isTaskRunLevelLimited(name string) bool {
	ps := fmt.Sprintf(`
$t = Get-ScheduledTask -TaskName %s -ErrorAction SilentlyContinue
if ($t -and $t.Principal.RunLevel -ne 'Highest') { 'limited' }
`, psQuote(name))
	out, err := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", ps).Output()
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(string(out)), "limited")
}

// RestartIfInstalled gracefully shuts down a running daemon via IPC, stops any leftover
// detached process, upgrades RunLevel to Highest when run as Administrator, and restarts its Scheduled Task.
func RestartIfInstalled(role string, configDir string) (bool, error) {
	r, err := validateRole(role)
	if err != nil {
		return false, err
	}
	name := taskName(r)
	if !IsInstalled(r) {
		return false, nil
	}
	stopRunningDaemon(r, configDir)
	if isAdmin() {
		upgradeTaskRunLevelIfLimited(name)
	} else if r == "slave" && isTaskRunLevelLimited(name) {
		fmt.Println("NOTE: dflink-slave is running without Administrator privileges; if Slave ignores input over elevated windows, re-run 'dflink slave service install' as Administrator.")
	}
	if out, err := exec.Command("schtasks", "/Run", "/TN", name).CombinedOutput(); err != nil {
		return false, fmt.Errorf("start scheduled task %s failed: %w\n%s", name, err, strings.TrimSpace(string(out)))
	}
	return true, nil
}
