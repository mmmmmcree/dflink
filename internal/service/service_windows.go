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

func winServiceName(role string) string {
	return "dflink-" + role
}

func psQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

func vbsQuote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

func winServiceExists(name string) bool {
	return exec.Command("sc.exe", "query", name).Run() == nil
}

func scheduledTaskExists(name string) bool {
	return exec.Command("schtasks", "/Query", "/TN", name).Run() == nil
}

func stopWinService(name string) {
	if !winServiceExists(name) {
		return
	}
	_ = exec.Command("sc.exe", "stop", name).Run()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command("sc.exe", "query", name).Output()
		if err != nil {
			return
		}
		if strings.Contains(strings.ToUpper(string(out)), "STOPPED") {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
}

func deleteWinService(name string) error {
	if !winServiceExists(name) {
		return nil
	}
	stopWinService(name)
	out, err := exec.Command("sc.exe", "delete", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("delete service %s: %w\n%s", name, err, strings.TrimSpace(string(out)))
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !winServiceExists(name) {
			return nil
		}
		time.Sleep(150 * time.Millisecond)
	}
	return nil
}

func sendIPCShutdown(role, configDir string) {
	if configDir == "" {
		return
	}
	cli, cerr := ipc.NewClient(configDir, role)
	if cerr != nil {
		return
	}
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

// stopRunningDaemon stops the Windows service (if installed), scheduled task, and any
// detached `dflink.exe <role> run|service-host` process (including older binaries).
func stopRunningDaemon(role, configDir string) {
	name := taskName(role)
	if winServiceExists(name) {
		stopWinService(name)
	}
	sendIPCShutdown(role, configDir)
	_ = exec.Command("schtasks", "/End", "/TN", name).Run()
	ps := fmt.Sprintf(
		"$self = %d; Get-CimInstance Win32_Process -Filter \"Name='dflink.exe'\" | Where-Object { $_.ProcessId -ne $self -and $_.CommandLine -match '\\b%s\\s+(run|service-host)\\b' } | ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }",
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

func configureSlaveFirewall(opts Options) {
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
		fmt.Printf("NOTE: Service installed & started. If Windows Firewall blocks incoming connections, run as Administrator:\n")
		fmt.Printf("  netsh advfirewall firewall add rule name=dflink-control dir=in action=allow protocol=TCP localport=%d\n", tcpPort)
		fmt.Printf("  netsh advfirewall firewall add rule name=dflink-discovery dir=in action=allow protocol=UDP localport=%d\n", udpPort)
	}
}

func installSlaveWindowsService(opts Options, cleanCfgDir string) error {
	name := winServiceName("slave")
	if scheduledTaskExists(name) {
		_ = exec.Command("schtasks", "/Delete", "/TN", name, "/F").Run()
	}
	if err := deleteWinService(name); err != nil {
		return err
	}

	binCmd := fmt.Sprintf(`"%s" slave service-host --config-dir "%s"`, opts.BinaryPath, cleanCfgDir)
	ps := fmt.Sprintf(`
$ErrorActionPreference = 'Stop'
New-Service -Name %s -BinaryPathName %s -DisplayName 'dflink Slave KVM Service' -StartupType Automatic -Description 'dflink standalone software KVM slave service (supports UAC and Lock Screen)' | Out-Null
`, psQuote(name), psQuote(binCmd))
	cmd := exec.Command("powershell", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", ps)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("create windows service %s failed: %w\n%s", name, err, strings.TrimSpace(string(out)))
	}
	_ = exec.Command("sc.exe", "failure", name, "reset=", "86400", "actions=", "restart/3000/restart/5000/restart/10000").Run()
	if out, err := exec.Command("sc.exe", "start", name).CombinedOutput(); err != nil {
		return fmt.Errorf("start windows service %s failed: %w\n%s", name, err, strings.TrimSpace(string(out)))
	}
	configureSlaveFirewall(opts)
	fmt.Println("Installed Windows Service 'dflink-slave' (LocalSystem, supports UAC & Lock Screen).")
	return nil
}

// Install registers dflink as a background service:
//   - Windows Slave (Administrator): native LocalSystem Windows Service with an active-console
//     SYSTEM worker (supports elevated windows, UAC Secure Desktop, and Lock Screen).
//   - Windows Master (or non-Admin Slave): interactive Scheduled Task via hidden wscript.exe launcher.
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

	// Ensure any stale service/daemon process (possibly running an older binary) is stopped first.
	stopRunningDaemon(role, cleanCfgDir)

	admin := isAdmin()
	if role == "slave" && admin {
		return installSlaveWindowsService(opts, cleanCfgDir)
	}

	// Launch console binary with window style 0 (hidden) via WScript.Shell.
	innerCmd := fmt.Sprintf(`"%s" %s run --config-dir "%s"`, opts.BinaryPath, role, cleanCfgDir)
	vbsPath := filepath.Join(runtimeDir, fmt.Sprintf("launch-%s.vbs", role))
	vbsBody := fmt.Sprintf("Set sh = CreateObject(\"WScript.Shell\")\r\nsh.Run %s, 0, False\r\n", vbsQuote(innerCmd))
	if err := os.WriteFile(vbsPath, []byte(vbsBody), 0o600); err != nil {
		return fmt.Errorf("write launcher %s: %w", vbsPath, err)
	}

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
			fmt.Println("NOTE: Installed as a Limited Scheduled Task; elevated windows, UAC Secure Desktop, and Lock Screen require running 'dflink slave service install' as Administrator (installs a LocalSystem Windows Service).")
		}
		configureSlaveFirewall(opts)
	}
	return nil
}

// Uninstall stops and removes the Windows Service and/or Scheduled Task and (for slave) firewall rules.
func Uninstall(role string) error {
	r, err := validateRole(role)
	if err != nil {
		return err
	}
	name := taskName(r)
	stopRunningDaemon(r, "")
	hadAny := false
	var firstErr error
	if winServiceExists(name) {
		hadAny = true
		if err := deleteWinService(name); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if scheduledTaskExists(name) {
		hadAny = true
		if out, err := exec.Command("schtasks", "/Delete", "/TN", name, "/F").CombinedOutput(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("delete scheduled task %s: %w\n%s", name, err, strings.TrimSpace(string(out)))
		}
	}
	if !hadAny && firstErr == nil {
		return fmt.Errorf("dflink %s service is not installed", r)
	}
	if r == "slave" {
		_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=dflink-control").Run()
		_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=dflink-discovery").Run()
	}
	return firstErr
}

// Status returns the Windows Service or Scheduled Task status text.
func Status(role string) (string, error) {
	r, err := validateRole(role)
	if err != nil {
		return "", err
	}
	name := taskName(r)
	if winServiceExists(name) {
		qOut, _ := exec.Command("sc.exe", "query", name).CombinedOutput()
		cOut, _ := exec.Command("sc.exe", "qc", name).CombinedOutput()
		return strings.TrimSpace(string(qOut)) + "\n" + strings.TrimSpace(string(cOut)), nil
	}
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

// IsInstalled reports whether the Windows Service or Scheduled Task for role exists.
func IsInstalled(role string) bool {
	r, err := validateRole(role)
	if err != nil {
		return false
	}
	name := taskName(r)
	return winServiceExists(name) || scheduledTaskExists(name)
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

// RestartIfInstalled gracefully shuts down and restarts the installed Windows Service or Scheduled Task.
func RestartIfInstalled(role string, configDir string) (bool, error) {
	r, err := validateRole(role)
	if err != nil {
		return false, err
	}
	name := taskName(r)
	if winServiceExists(name) {
		stopWinService(name)
		stopRunningDaemon(r, configDir)
		if out, err := exec.Command("sc.exe", "start", name).CombinedOutput(); err != nil {
			return false, fmt.Errorf("start windows service %s failed: %w\n%s", name, err, strings.TrimSpace(string(out)))
		}
		return true, nil
	}
	if !scheduledTaskExists(name) {
		return false, nil
	}
	stopRunningDaemon(r, configDir)
	if isAdmin() {
		upgradeTaskRunLevelIfLimited(name)
		if r == "slave" {
			fmt.Println("TIP: Run 'dflink slave service install' as Administrator to upgrade from Scheduled Task to LocalSystem Windows Service for UAC & Lock-Screen support.")
		}
	} else if r == "slave" && isTaskRunLevelLimited(name) {
		fmt.Println("NOTE: dflink-slave is running without Administrator privileges; re-run 'dflink slave service install' as Administrator to install the LocalSystem Windows Service for UAC & elevated windows.")
	}
	if out, err := exec.Command("schtasks", "/Run", "/TN", name).CombinedOutput(); err != nil {
		return false, fmt.Errorf("start scheduled task %s failed: %w\n%s", name, err, strings.TrimSpace(string(out)))
	}
	return true, nil
}
