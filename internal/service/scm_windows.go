//go:build windows

package service

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

var (
	modAdvapi32 = syscall.NewLazyDLL("advapi32.dll")
	modKernel32 = syscall.NewLazyDLL("kernel32.dll")

	procStartServiceCtrlDispatcherW = modAdvapi32.NewProc("StartServiceCtrlDispatcherW")
	procRegisterServiceCtrlHandlerE = modAdvapi32.NewProc("RegisterServiceCtrlHandlerExW")
	procSetServiceStatus            = modAdvapi32.NewProc("SetServiceStatus")
	procOpenProcessToken            = modAdvapi32.NewProc("OpenProcessToken")
	procLookupPrivilegeValueW       = modAdvapi32.NewProc("LookupPrivilegeValueW")
	procAdjustTokenPrivileges       = modAdvapi32.NewProc("AdjustTokenPrivileges")
	procDuplicateTokenEx            = modAdvapi32.NewProc("DuplicateTokenEx")
	procSetTokenInformation         = modAdvapi32.NewProc("SetTokenInformation")
	procCreateProcessAsUserW        = modAdvapi32.NewProc("CreateProcessAsUserW")

	procGetCurrentProcess           = modKernel32.NewProc("GetCurrentProcess")
	procWTSGetActiveConsoleSessionI = modKernel32.NewProc("WTSGetActiveConsoleSessionId")
	procCloseHandle                 = modKernel32.NewProc("CloseHandle")
	procWaitForSingleObject         = modKernel32.NewProc("WaitForSingleObject")
	procTerminateProcess            = modKernel32.NewProc("TerminateProcess")
)

const (
	svcWin32OwnProcess = 0x00000010

	svcStopped      = 0x00000001
	svcStartPending = 0x00000002
	svcStopPending  = 0x00000003
	svcRunning      = 0x00000004

	svcAcceptStop          = 0x00000001
	svcAcceptShutdown      = 0x00000004
	svcAcceptSessionChange = 0x00000080

	svcCtrlStop          = 0x00000001
	svcCtrlInterrogate   = 0x00000004
	svcCtrlShutdown      = 0x00000005
	svcCtrlSessionChange = 0x0000000E

	noError = 0

	tokenAdjustPrivileges = 0x0020
	tokenQuery            = 0x0008
	tokenDuplicate        = 0x0002
	tokenAssignPrimary    = 0x0001
	tokenSessionIDClass   = 12
	tokenPrimary          = 1
	securityImpersonation = 2
	sePrivilegeEnabled    = 0x00000002
	maximumAllowed        = 0x02000000
	createNoWindow        = 0x08000000
	createUnicodeEnv      = 0x00000400

	invalidSessionID = 0xFFFFFFFF
	waitObject0      = 0
	maxSvcLogBytes   = 1 << 20
)

type winServiceTableEntry struct {
	ServiceName *uint16
	ServiceProc uintptr
}

type winServiceStatus struct {
	ServiceType             uint32
	CurrentState            uint32
	ControlsAccepted        uint32
	Win32ExitCode           uint32
	ServiceSpecificExitCode uint32
	CheckPoint              uint32
	WaitHint                uint32
}

type winLUID struct {
	LowPart  uint32
	HighPart int32
}

type winTokenPrivileges struct {
	PrivilegeCount uint32
	Luid           winLUID
	Attributes     uint32
}

type scmHostState struct {
	mu            sync.Mutex
	role          string
	configDir     string
	serviceName   string
	statusHandle  uintptr
	currentState  uint32
	stopCh        chan struct{}
	stopOnce      sync.Once
	sessionCh     chan struct{}
	childHandle   uintptr
	childPID      uint32
	childSession  uint32
	logFileMu     sync.Mutex
	logPath       string
}

var (
	activeSCMHost *scmHostState
	scmCBOnce     sync.Once
	scmMainCB     uintptr
	scmCtrlCB     uintptr
)

func (h *scmHostState) logf(format string, args ...any) {
	if h == nil || h.logPath == "" {
		return
	}
	msg := fmt.Sprintf("%s [dflink-%s-svc] %s\r\n", time.Now().Format("2006/01/02 15:04:05"), h.role, fmt.Sprintf(format, args...))
	h.logFileMu.Lock()
	defer h.logFileMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(h.logPath), 0o700); err != nil {
		return
	}
	if st, err := os.Stat(h.logPath); err == nil && st.Size() > maxSvcLogBytes {
		old := h.logPath + ".old"
		_ = os.Remove(old)
		_ = os.Rename(h.logPath, old)
	}
	f, err := os.OpenFile(h.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(msg)
	_ = f.Close()
}

func (h *scmHostState) setState(state uint32, controls uint32, waitHint uint32, exitCode uint32) {
	h.mu.Lock()
	h.currentState = state
	handle := h.statusHandle
	h.mu.Unlock()
	if handle == 0 {
		return
	}
	st := winServiceStatus{
		ServiceType:      svcWin32OwnProcess,
		CurrentState:     state,
		ControlsAccepted: controls,
		Win32ExitCode:    exitCode,
		WaitHint:         waitHint,
	}
	_, _, _ = procSetServiceStatus.Call(handle, uintptr(unsafe.Pointer(&st)))
}

func (h *scmHostState) signalStop() {
	h.stopOnce.Do(func() { close(h.stopCh) })
}

func (h *scmHostState) signalSessionChange() {
	select {
	case h.sessionCh <- struct{}{}:
	default:
	}
}

func winServiceCtrlHandler(ctrl uint32, _ uint32, _ uintptr, _ uintptr) uintptr {
	h := activeSCMHost
	if h == nil {
		return noError
	}
	switch ctrl {
	case svcCtrlStop, svcCtrlShutdown:
		h.setState(svcStopPending, 0, 5000, 0)
		h.signalStop()
		return noError
	case svcCtrlSessionChange:
		h.signalSessionChange()
		return noError
	case svcCtrlInterrogate:
		h.mu.Lock()
		st := h.currentState
		h.mu.Unlock()
		var controls uint32
		if st == svcRunning {
			controls = svcAcceptStop | svcAcceptShutdown | svcAcceptSessionChange
		}
		h.setState(st, controls, 0, 0)
		return noError
	default:
		return noError
	}
}

func winServiceMain(_ uint32, _ uintptr) uintptr {
	h := activeSCMHost
	if h == nil {
		return 0
	}
	namePtr, err := syscall.UTF16PtrFromString(h.serviceName)
	if err != nil {
		return 0
	}
	handle, _, _ := procRegisterServiceCtrlHandlerE.Call(uintptr(unsafe.Pointer(namePtr)), scmCtrlCB, 0)
	if handle == 0 {
		return 0
	}
	h.mu.Lock()
	h.statusHandle = handle
	h.mu.Unlock()

	h.setState(svcStartPending, 0, 5000, 0)
	h.runSupervisorLoop()
	h.setState(svcStopped, 0, 0, 0)
	return 0
}

func enablePrivilege(tok uintptr, name string) error {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	var luid winLUID
	r, _, err := procLookupPrivilegeValueW.Call(0, uintptr(unsafe.Pointer(namePtr)), uintptr(unsafe.Pointer(&luid)))
	if r == 0 {
		return fmt.Errorf("LookupPrivilegeValueW(%s): %w", name, err)
	}
	tp := winTokenPrivileges{
		PrivilegeCount: 1,
		Luid:           luid,
		Attributes:     sePrivilegeEnabled,
	}
	r, _, err = procAdjustTokenPrivileges.Call(
		tok,
		0,
		uintptr(unsafe.Pointer(&tp)),
		unsafe.Sizeof(tp),
		0,
		0,
	)
	if r == 0 {
		return fmt.Errorf("AdjustTokenPrivileges(%s): %w", name, err)
	}
	return nil
}

func activeConsoleSessionID() uint32 {
	r, _, _ := procWTSGetActiveConsoleSessionI.Call()
	return uint32(r)
}

func spawnSessionSystemWorker(exePath, role, configDir string, sessionID uint32) (uintptr, uint32, error) {
	proc, _, _ := procGetCurrentProcess.Call()
	var selfTok uintptr
	r, _, err := procOpenProcessToken.Call(
		proc,
		tokenAdjustPrivileges|tokenQuery|tokenDuplicate|tokenAssignPrimary,
		uintptr(unsafe.Pointer(&selfTok)),
	)
	if r == 0 || selfTok == 0 {
		return 0, 0, fmt.Errorf("OpenProcessToken(self): %w", err)
	}
	defer func() { _, _, _ = procCloseHandle.Call(selfTok) }()

	// Best-effort enable required privileges for LocalSystem cross-session process launch.
	_ = enablePrivilege(selfTok, "SeTcbPrivilege")
	_ = enablePrivilege(selfTok, "SeAssignPrimaryTokenPrivilege")
	_ = enablePrivilege(selfTok, "SeIncreaseQuotaPrivilege")

	var dupTok uintptr
	r, _, err = procDuplicateTokenEx.Call(
		selfTok,
		maximumAllowed,
		0,
		securityImpersonation,
		tokenPrimary,
		uintptr(unsafe.Pointer(&dupTok)),
	)
	if r == 0 || dupTok == 0 {
		return 0, 0, fmt.Errorf("DuplicateTokenEx: %w", err)
	}
	defer func() { _, _, _ = procCloseHandle.Call(dupTok) }()

	sid := sessionID
	r, _, err = procSetTokenInformation.Call(
		dupTok,
		tokenSessionIDClass,
		uintptr(unsafe.Pointer(&sid)),
		4,
	)
	if r == 0 {
		return 0, 0, fmt.Errorf("SetTokenInformation(TokenSessionId=%d): %w", sessionID, err)
	}

	var cmdLine string
	if configDir != "" {
		cmdLine = fmt.Sprintf(`"%s" %s run --config-dir "%s"`, exePath, role, configDir)
	} else {
		cmdLine = fmt.Sprintf(`"%s" %s run`, exePath, role)
	}
	cmdUTF16, err := syscall.UTF16FromString(cmdLine)
	if err != nil {
		return 0, 0, err
	}
	exePtr, err := syscall.UTF16PtrFromString(exePath)
	if err != nil {
		return 0, 0, err
	}
	deskPtr, err := syscall.UTF16PtrFromString(`winsta0\default`)
	if err != nil {
		return 0, 0, err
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
		createNoWindow|createUnicodeEnv,
		0,
		0,
		uintptr(unsafe.Pointer(&si)),
		uintptr(unsafe.Pointer(&pi)),
	)
	if r == 0 {
		return 0, 0, fmt.Errorf("CreateProcessAsUserW(session=%d): %w", sessionID, err)
	}
	if pi.Thread != 0 {
		_, _, _ = procCloseHandle.Call(uintptr(pi.Thread))
	}
	return uintptr(pi.Process), pi.ProcessId, nil
}

func (h *scmHostState) stopWorker() {
	h.mu.Lock()
	proc := h.childHandle
	pid := h.childPID
	h.childHandle = 0
	h.childPID = 0
	h.childSession = invalidSessionID
	h.mu.Unlock()
	if proc == 0 {
		return
	}
	defer func() { _, _, _ = procCloseHandle.Call(proc) }()

	sendIPCShutdown(h.role, h.configDir)
	r, _, _ := procWaitForSingleObject.Call(proc, 1500)
	if uint32(r) != waitObject0 {
		h.logf("worker pid=%d did not exit gracefully; terminating", pid)
		_, _, _ = procTerminateProcess.Call(proc, 1)
		_, _, _ = procWaitForSingleObject.Call(proc, 1000)
	}
}

func (h *scmHostState) workerAlive() bool {
	h.mu.Lock()
	proc := h.childHandle
	h.mu.Unlock()
	if proc == 0 {
		return false
	}
	r, _, _ := procWaitForSingleObject.Call(proc, 0)
	return uint32(r) != waitObject0
}

func (h *scmHostState) runSupervisorLoop() {
	exePath, err := os.Executable()
	if err != nil {
		h.logf("resolve executable failed: %v", err)
		return
	}
	if resolved, rerr := filepath.EvalSymlinks(exePath); rerr == nil {
		exePath = resolved
	}

	h.setState(svcRunning, svcAcceptStop|svcAcceptShutdown|svcAcceptSessionChange, 0, 0)
	h.logf("service started exe=%s config_dir=%s", exePath, h.configDir)

	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	ensureWorker := func() {
		sid := activeConsoleSessionID()
		if sid == invalidSessionID {
			return
		}
		h.mu.Lock()
		curProc := h.childHandle
		curSid := h.childSession
		h.mu.Unlock()

		if curProc != 0 {
			if curSid == sid && h.workerAlive() {
				return
			}
			h.logf("restarting worker (old_session=%d new_session=%d)", curSid, sid)
			h.stopWorker()
		}
		proc, pid, serr := spawnSessionSystemWorker(exePath, h.role, h.configDir, sid)
		if serr != nil {
			h.logf("spawn worker failed (session=%d): %v", sid, serr)
			return
		}
		h.mu.Lock()
		h.childHandle = proc
		h.childPID = pid
		h.childSession = sid
		h.mu.Unlock()
		h.logf("spawned SYSTEM worker pid=%d in session=%d", pid, sid)
	}

	ensureWorker()
	for {
		select {
		case <-h.stopCh:
			h.logf("stopping service and worker")
			h.stopWorker()
			return
		case <-h.sessionCh:
			ensureWorker()
		case <-ticker.C:
			if !h.workerAlive() {
				h.mu.Lock()
				hasOld := h.childHandle != 0
				h.mu.Unlock()
				if hasOld {
					h.logf("worker exited unexpectedly; respawning")
					h.stopWorker()
					timer := time.NewTimer(1 * time.Second)
					select {
					case <-h.stopCh:
						timer.Stop()
						return
					case <-timer.C:
					}
				}
			}
			ensureWorker()
		}
	}
}

// RunWindowsServiceHost runs the native LocalSystem Windows Service control loop
// and supervises a SYSTEM worker process inside the active console session so
// UAC Secure Desktop (Winlogon) and lock-screen input work seamlessly.
func RunWindowsServiceHost(role, configDir string) error {
	r, err := validateRole(role)
	if err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	cleanCfgDir := ""
	logPath := ""
	if strings.TrimSpace(configDir) != "" {
		cleanCfgDir = strings.TrimRight(filepath.Clean(configDir), `\`)
		logPath = filepath.Join(cleanCfgDir, "runtime", r+"-service.log")
	}

	svcName := winServiceName(r)
	host := &scmHostState{
		role:         r,
		configDir:    cleanCfgDir,
		serviceName:  svcName,
		stopCh:       make(chan struct{}),
		sessionCh:    make(chan struct{}, 1),
		childSession: invalidSessionID,
		logPath:      logPath,
	}
	activeSCMHost = host

	scmCBOnce.Do(func() {
		scmMainCB = syscall.NewCallback(winServiceMain)
		scmCtrlCB = syscall.NewCallback(winServiceCtrlHandler)
	})

	namePtr, err := syscall.UTF16PtrFromString(svcName)
	if err != nil {
		return err
	}
	table := [2]winServiceTableEntry{
		{ServiceName: namePtr, ServiceProc: scmMainCB},
		{},
	}
	ret, _, callErr := procStartServiceCtrlDispatcherW.Call(uintptr(unsafe.Pointer(&table[0])))
	if ret == 0 {
		host.logf("StartServiceCtrlDispatcherW failed: %v", callErr)
		return fmt.Errorf("StartServiceCtrlDispatcherW(%s) failed: %w", svcName, callErr)
	}
	return nil
}
