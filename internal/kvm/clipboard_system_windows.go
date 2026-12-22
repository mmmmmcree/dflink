//go:build windows

package kvm

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

const (
	winClipHelperTimeoutMs = 2500
	winInvalidSessionID    = 0xFFFFFFFF
	winWaitObject0         = 0
	winTokenAdjustPrivs    = 0x0020
	winTokenDuplicate      = 0x0002
	winTokenAssignPrimary  = 0x0001
	winTokenPrimary        = 1
	winSecurityImpersonate = 2
	winSePrivilegeEnabled  = 0x00000002
	winCreateNoWindow      = 0x08000000
	winCreateUnicodeEnv    = 0x00000400
)

var errNoActiveUserSession = errors.New("no active interactive user session")

type winClipLUID struct {
	LowPart  uint32
	HighPart int32
}

type winClipTokenPrivileges struct {
	PrivilegeCount uint32
	Luid           winClipLUID
	Attributes     uint32
}

type winClipHelperPayload struct {
	Op    string   `json:"op"`
	Text  string   `json:"text,omitempty"`
	Files []string `json:"files,omitempty"`
	Error string   `json:"error,omitempty"`
}

func winClipEnablePrivilege(tok uintptr, name string) {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return
	}
	var luid winClipLUID
	r, _, _ := procLookupPrivilegeValueW.Call(0, uintptr(unsafe.Pointer(namePtr)), uintptr(unsafe.Pointer(&luid)))
	if r == 0 {
		return
	}
	tp := winClipTokenPrivileges{
		PrivilegeCount: 1,
		Luid:           luid,
		Attributes:     winSePrivilegeEnabled,
	}
	_, _, _ = procAdjustTokenPrivileges.Call(tok, 0, uintptr(unsafe.Pointer(&tp)), unsafe.Sizeof(tp), 0, 0)
}

func winClipTempDir(configDir string) string {
	if configDir != "" {
		dir := filepath.Join(configDir, "runtime")
		if err := os.MkdirAll(dir, 0o700); err == nil {
			return dir
		}
	}
	pub := os.Getenv("PUBLIC")
	if pub == "" {
		pub = `C:\Users\Public`
	}
	dir := filepath.Join(pub, "dflink-clip-io")
	_ = os.MkdirAll(dir, 0o700)
	return dir
}

func runUserSessionClipHelper(configDir string, req winClipHelperPayload) (winClipHelperPayload, error) {
	sidRet, _, _ := procWTSGetActiveConsoleSessionI.Call()
	sid := uint32(sidRet)
	if sid == winInvalidSessionID {
		return winClipHelperPayload{}, errNoActiveUserSession
	}

	selfProc, _, _ := procGetCurrentProcess.Call()
	var selfTok uintptr
	if r, _, _ := procOpenProcessToken.Call(selfProc, winTokenAdjustPrivs|tokenQuery|winTokenDuplicate|winTokenAssignPrimary, uintptr(unsafe.Pointer(&selfTok))); r != 0 && selfTok != 0 {
		winClipEnablePrivilege(selfTok, "SeTcbPrivilege")
		winClipEnablePrivilege(selfTok, "SeAssignPrimaryTokenPrivilege")
		winClipEnablePrivilege(selfTok, "SeIncreaseQuotaPrivilege")
		_, _, _ = procCloseHandle.Call(selfTok)
	}

	var userTok uintptr
	r, _, err := procWTSQueryUserToken.Call(uintptr(sid), uintptr(unsafe.Pointer(&userTok)))
	if r == 0 || userTok == 0 {
		return winClipHelperPayload{}, fmt.Errorf("%w: WTSQueryUserToken(session=%d): %v", errNoActiveUserSession, sid, err)
	}
	defer func() { _, _, _ = procCloseHandle.Call(userTok) }()

	var dupTok uintptr
	r, _, err = procDuplicateTokenEx.Call(
		userTok,
		maximumAllowed,
		0,
		winSecurityImpersonate,
		winTokenPrimary,
		uintptr(unsafe.Pointer(&dupTok)),
	)
	if r == 0 || dupTok == 0 {
		return winClipHelperPayload{}, fmt.Errorf("DuplicateTokenEx(user): %v", err)
	}
	defer func() { _, _, _ = procCloseHandle.Call(dupTok) }()

	exePath, err := os.Executable()
	if err != nil {
		return winClipHelperPayload{}, err
	}
	if resolved, rerr := filepath.EvalSymlinks(exePath); rerr == nil {
		exePath = resolved
	}

	tmpDir := winClipTempDir(configDir)
	f, err := os.CreateTemp(tmpDir, "clip-io-*.json")
	if err != nil {
		return winClipHelperPayload{}, err
	}
	ioPath := f.Name()
	rawReq, err := json.Marshal(req)
	if err != nil {
		_ = f.Close()
		_ = os.Remove(ioPath)
		return winClipHelperPayload{}, err
	}
	_, werr := f.Write(rawReq)
	_ = f.Close()
	defer os.Remove(ioPath)
	if werr != nil {
		return winClipHelperPayload{}, werr
	}

	cmdLine := fmt.Sprintf(`"%s" _win-clip --io "%s"`, exePath, ioPath)
	cmdUTF16, err := syscall.UTF16FromString(cmdLine)
	if err != nil {
		return winClipHelperPayload{}, err
	}
	exePtr, err := syscall.UTF16PtrFromString(exePath)
	if err != nil {
		return winClipHelperPayload{}, err
	}
	deskPtr, err := syscall.UTF16PtrFromString(`winsta0\default`)
	if err != nil {
		return winClipHelperPayload{}, err
	}

	var si syscall.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Desktop = deskPtr
	si.Flags = syscall.STARTF_USESHOWWINDOW
	si.ShowWindow = syscall.SW_HIDE

	var pi syscall.ProcessInformation
	r, _, err = procCreateProcessAsUserW.Call(
		dupTok,
		uintptr(unsafe.Pointer(exePtr)),
		uintptr(unsafe.Pointer(&cmdUTF16[0])),
		0,
		0,
		0,
		winCreateNoWindow|winCreateUnicodeEnv,
		0,
		0,
		uintptr(unsafe.Pointer(&si)),
		uintptr(unsafe.Pointer(&pi)),
	)
	if r == 0 {
		return winClipHelperPayload{}, fmt.Errorf("CreateProcessAsUserW(_win-clip): %v", err)
	}
	if pi.Thread != 0 {
		_, _, _ = procCloseHandle.Call(uintptr(pi.Thread))
	}
	defer func() { _, _, _ = procCloseHandle.Call(uintptr(pi.Process)) }()

	waitRet, _, _ := procWaitForSingleObject.Call(uintptr(pi.Process), winClipHelperTimeoutMs)
	if uint32(waitRet) != winWaitObject0 {
		_, _, _ = procTerminateProcess.Call(uintptr(pi.Process), 1)
		_, _, _ = procWaitForSingleObject.Call(uintptr(pi.Process), 500)
		return winClipHelperPayload{}, fmt.Errorf("_win-clip helper timed out after %dms", winClipHelperTimeoutMs)
	}

	rawResp, err := os.ReadFile(ioPath)
	if err != nil {
		return winClipHelperPayload{}, fmt.Errorf("read _win-clip response: %w", err)
	}
	var resp winClipHelperPayload
	if err := json.Unmarshal(rawResp, &resp); err != nil {
		return winClipHelperPayload{}, fmt.Errorf("parse _win-clip response: %w", err)
	}
	return resp, nil
}

// RunWinClipHelper executes one clipboard read/write operation inside the active user's desktop session.
func RunWinClipHelper(args []string) error {
	fs := flag.NewFlagSet("_win-clip", flag.ContinueOnError)
	ioPath := fs.String("io", "", "JSON request/response file path")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *ioPath == "" {
		return errors.New("--io is required")
	}
	raw, err := os.ReadFile(*ioPath)
	if err != nil {
		return err
	}
	var req winClipHelperPayload
	if err := json.Unmarshal(raw, &req); err != nil {
		return err
	}

	resp := winClipHelperPayload{Op: req.Op}
	direct := &winClipboard{directOnly: true}
	switch req.Op {
	case "read":
		files, text, rerr := readSnapshotDirect()
		if rerr != nil {
			resp.Error = rerr.Error()
		} else {
			resp.Files = files
			resp.Text = text
		}
	case "write-text":
		if werr := direct.WriteText(req.Text); werr != nil {
			resp.Error = werr.Error()
		}
	case "write-files":
		if werr := direct.WriteFiles(req.Files); werr != nil {
			resp.Error = werr.Error()
		}
	default:
		resp.Error = fmt.Sprintf("unknown _win-clip op %q", req.Op)
	}

	out, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	return os.WriteFile(*ioPath, out, 0o600)
}
