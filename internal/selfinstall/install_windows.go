//go:build windows

package selfinstall

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

const (
	hkeyCurrentUser  uintptr = 0x80000001
	hkeyLocalMachine uintptr = 0x80000002

	keyQueryValue = 0x0001
	keySetValue   = 0x0002

	regSZ       uint32 = 1
	regExpandSZ uint32 = 2

	hwndBroadcast   uintptr = 0xFFFF
	wmSettingChange uintptr = 0x001A
	smtoAbortIfHung uintptr = 0x0002
)

var (
	modAdvapi32 = syscall.NewLazyDLL("advapi32.dll")
	modUser32   = syscall.NewLazyDLL("user32.dll")

	procRegCreateKeyExW  = modAdvapi32.NewProc("RegCreateKeyExW")
	procRegOpenKeyExW    = modAdvapi32.NewProc("RegOpenKeyExW")
	procRegQueryValueExW = modAdvapi32.NewProc("RegQueryValueExW")
	procRegSetValueExW   = modAdvapi32.NewProc("RegSetValueExW")
	procRegCloseKey      = modAdvapi32.NewProc("RegCloseKey")
	procSendMsgTimeoutW  = modUser32.NewProc("SendMessageTimeoutW")
)

// DefaultInstallDir returns %LOCALAPPDATA%\dflink\bin (or %ProgramFiles%\dflink\bin for system).
func DefaultInstallDir(system bool) (string, error) {
	if system {
		pf := os.Getenv("ProgramFiles")
		if pf == "" {
			pf = `C:\Program Files`
		}
		return filepath.Join(pf, "dflink", "bin"), nil
	}
	localAppData := os.Getenv("LOCALAPPDATA")
	if localAppData == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		localAppData = filepath.Join(home, "AppData", "Local")
	}
	return filepath.Join(localAppData, "dflink", "bin"), nil
}

// Install copies dflink.exe to the install dir and registers it in User (or System) PATH.
func Install(opts Options) (Result, error) {
	src, err := ResolveSourcePath(opts.SourcePath)
	if err != nil {
		return Result{}, err
	}
	binDir, err := ResolveBinDir(opts)
	if err != nil {
		return Result{}, err
	}
	dst := filepath.Join(binDir, BinaryName())
	if err := CopyBinaryAtomic(src, dst); err != nil {
		return Result{}, err
	}

	res := Result{
		InstalledPath: dst,
		BinDir:        binDir,
	}
	if opts.NoPath {
		return res, nil
	}

	root, subKey := envRegistryLocation(opts.System)
	curPath, valType, err := readRegString(root, subKey, "Path", true)
	if err != nil {
		return res, fmt.Errorf("read registry Path: %w", err)
	}
	if valType != regSZ && valType != regExpandSZ {
		valType = regExpandSZ
	}

	updated, changed := AddPathEntry(curPath, binDir, ";", true)
	if !changed {
		res.AlreadyInPath = true
		return res, nil
	}
	if err := writeRegString(root, subKey, "Path", updated, valType); err != nil {
		return res, fmt.Errorf("update registry Path: %w", err)
	}
	broadcastEnvChange()
	res.PathUpdated = true
	res.Note = "Restart open terminals for the updated PATH to take effect."
	return res, nil
}

// Uninstall removes dflink.exe from the install dir and cleans it from User (or System) PATH.
func Uninstall(opts Options) (Result, error) {
	binDir, err := ResolveBinDir(opts)
	if err != nil {
		return Result{}, err
	}
	dst := filepath.Join(binDir, BinaryName())
	res := Result{
		InstalledPath: dst,
		BinDir:        binDir,
	}

	if !opts.NoPath {
		root, subKey := envRegistryLocation(opts.System)
		curPath, valType, err := readRegString(root, subKey, "Path", false)
		if err == nil {
			if updated, changed := RemovePathEntry(curPath, binDir, ";", true); changed {
				if valType != regSZ && valType != regExpandSZ {
					valType = regExpandSZ
				}
				if werr := writeRegString(root, subKey, "Path", updated, valType); werr != nil {
					return res, fmt.Errorf("update registry Path: %w", werr)
				}
				broadcastEnvChange()
				res.PathUpdated = true
			}
		}
	}

	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		// On Windows, a running executable cannot be unlinked, only renamed.
		oldPath := dst + ".old"
		_ = os.Remove(oldPath)
		if rerr := os.Rename(dst, oldPath); rerr == nil {
			res.Note = fmt.Sprintf("Renamed running binary to %s; delete it after this command exits.", oldPath)
		} else {
			return res, fmt.Errorf("remove %s: %w", dst, err)
		}
	}
	return res, nil
}

func envRegistryLocation(system bool) (uintptr, string) {
	if system {
		return hkeyLocalMachine, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`
	}
	return hkeyCurrentUser, `Environment`
}

func readRegString(root uintptr, subKey, name string, create bool) (string, uint32, error) {
	subPtr, err := syscall.UTF16PtrFromString(subKey)
	if err != nil {
		return "", 0, err
	}
	var hKey uintptr
	var r1 uintptr
	if create {
		var disp uint32
		r1, _, _ = procRegCreateKeyExW.Call(root, uintptr(unsafe.Pointer(subPtr)), 0, 0, 0, keyQueryValue|keySetValue, 0, uintptr(unsafe.Pointer(&hKey)), uintptr(unsafe.Pointer(&disp)))
	} else {
		r1, _, _ = procRegOpenKeyExW.Call(root, uintptr(unsafe.Pointer(subPtr)), 0, keyQueryValue, uintptr(unsafe.Pointer(&hKey)))
	}
	if r1 != 0 {
		return "", 0, syscall.Errno(r1)
	}
	defer procRegCloseKey.Call(hKey)

	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return "", 0, err
	}
	var valType uint32
	var byteLen uint32
	r1, _, _ = procRegQueryValueExW.Call(hKey, uintptr(unsafe.Pointer(namePtr)), 0, uintptr(unsafe.Pointer(&valType)), 0, uintptr(unsafe.Pointer(&byteLen)))
	if r1 == 2 { // ERROR_FILE_NOT_FOUND
		return "", regExpandSZ, nil
	}
	if r1 != 0 {
		return "", 0, syscall.Errno(r1)
	}
	if byteLen == 0 {
		return "", valType, nil
	}
	units := (byteLen + 1) / 2
	buf := make([]uint16, units)
	r1, _, _ = procRegQueryValueExW.Call(hKey, uintptr(unsafe.Pointer(namePtr)), 0, uintptr(unsafe.Pointer(&valType)), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&byteLen)))
	if r1 != 0 {
		return "", 0, syscall.Errno(r1)
	}
	return syscall.UTF16ToString(buf), valType, nil
}

func writeRegString(root uintptr, subKey, name, val string, valType uint32) error {
	subPtr, err := syscall.UTF16PtrFromString(subKey)
	if err != nil {
		return err
	}
	var hKey uintptr
	var disp uint32
	r1, _, _ := procRegCreateKeyExW.Call(root, uintptr(unsafe.Pointer(subPtr)), 0, 0, 0, keySetValue, 0, uintptr(unsafe.Pointer(&hKey)), uintptr(unsafe.Pointer(&disp)))
	if r1 != 0 {
		return syscall.Errno(r1)
	}
	defer procRegCloseKey.Call(hKey)

	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	u16, err := syscall.UTF16FromString(val)
	if err != nil {
		return err
	}
	byteLen := uint32(len(u16) * 2)
	r1, _, _ = procRegSetValueExW.Call(hKey, uintptr(unsafe.Pointer(namePtr)), 0, uintptr(valType), uintptr(unsafe.Pointer(&u16[0])), uintptr(byteLen))
	if r1 != 0 {
		return syscall.Errno(r1)
	}
	return nil
}

func broadcastEnvChange() {
	envPtr, err := syscall.UTF16PtrFromString("Environment")
	if err != nil {
		return
	}
	var result uintptr
	_, _, _ = procSendMsgTimeoutW.Call(hwndBroadcast, wmSettingChange, 0, uintptr(unsafe.Pointer(envPtr)), smtoAbortIfHung, 2000, uintptr(unsafe.Pointer(&result)))
}
