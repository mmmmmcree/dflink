//go:build windows

package kvm

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	winClipHelperTimeoutMs = 3000
	winClipMaxLineBytes    = 16 << 20 // 16 MiB cap per newline-delimited RPC message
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

type winClipAuthPayload struct {
	Port  int    `json:"port"`
	Token string `json:"token"`
}

type winClipHelperClient struct {
	sessionID  uint32
	conn       net.Conn
	br         *bufio.Reader
	procHandle uintptr
}

func (c *winClipHelperClient) close() {
	if c == nil {
		return
	}
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
	if c.procHandle != 0 {
		waitRet, _, _ := procWaitForSingleObject.Call(c.procHandle, 300)
		if uint32(waitRet) != winWaitObject0 {
			_, _, _ = procTerminateProcess.Call(c.procHandle, 1)
			_, _, _ = procWaitForSingleObject.Call(c.procHandle, 300)
		}
		_, _, _ = procCloseHandle.Call(c.procHandle)
		c.procHandle = 0
	}
}

func (c *winClipHelperClient) isProcessAlive() bool {
	if c == nil || c.procHandle == 0 {
		return false
	}
	waitRet, _, _ := procWaitForSingleObject.Call(c.procHandle, 0)
	return uint32(waitRet) != winWaitObject0
}

func readJSONLine(br *bufio.Reader, out any) error {
	var buf []byte
	for {
		frag, err := br.ReadSlice('\n')
		if len(buf)+len(frag) > winClipMaxLineBytes {
			return errors.New("clipboard RPC line exceeds max size")
		}
		buf = append(buf, frag...)
		if err == nil {
			return json.Unmarshal(buf, out)
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
	}
}

func writeJSONLine(conn net.Conn, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	_, err = conn.Write(raw)
	return err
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

func spawnUserSessionProcess(exePath, cmdLine string, sid uint32) (uintptr, error) {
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
		return 0, fmt.Errorf("%w: WTSQueryUserToken(session=%d): %v", errNoActiveUserSession, sid, err)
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
		return 0, fmt.Errorf("DuplicateTokenEx(user): %v", err)
	}
	defer func() { _, _, _ = procCloseHandle.Call(dupTok) }()

	cmdUTF16, err := syscall.UTF16FromString(cmdLine)
	if err != nil {
		return 0, err
	}
	exePtr, err := syscall.UTF16PtrFromString(exePath)
	if err != nil {
		return 0, err
	}
	deskPtr, err := syscall.UTF16PtrFromString(`winsta0\default`)
	if err != nil {
		return 0, err
	}

	var si syscall.StartupInfo
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Desktop = deskPtr
	si.Flags = syscall.STARTF_USESHOWWINDOW
	si.ShowWindow = syscall.SW_HIDE

	var pi syscall.ProcessInformation
	// bInheritHandles = 0 ensures Slave's :24801 TLS listener is never leaked to the helper.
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
		return 0, fmt.Errorf("CreateProcessAsUserW(_win-clip): %v", err)
	}
	if pi.Thread != 0 {
		_, _, _ = procCloseHandle.Call(uintptr(pi.Thread))
	}
	return uintptr(pi.Process), nil
}

func startPersistentClipHelper(configDir string, sid uint32) (*winClipHelperClient, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer ln.Close()

	var tokBytes [32]byte
	if _, err := rand.Read(tokBytes[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(tokBytes[:])
	auth := winClipAuthPayload{
		Port:  ln.Addr().(*net.TCPAddr).Port,
		Token: token,
	}
	rawAuth, err := json.Marshal(auth)
	if err != nil {
		return nil, err
	}

	tmpDir := winClipTempDir(configDir)
	f, err := os.CreateTemp(tmpDir, "clip-auth-*.json")
	if err != nil {
		return nil, err
	}
	authPath := f.Name()
	_, werr := f.Write(rawAuth)
	_ = f.Close()
	defer os.Remove(authPath)
	if werr != nil {
		return nil, werr
	}

	exePath, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if resolved, rerr := filepath.EvalSymlinks(exePath); rerr == nil {
		exePath = resolved
	}

	cmdLine := fmt.Sprintf(`"%s" _win-clip --serve --auth "%s"`, exePath, authPath)
	procHandle, err := spawnUserSessionProcess(exePath, cmdLine, sid)
	if err != nil {
		return nil, err
	}
	client := &winClipHelperClient{
		sessionID:  sid,
		procHandle: procHandle,
	}

	if tl, ok := ln.(*net.TCPListener); ok {
		_ = tl.SetDeadline(time.Now().Add(winClipHelperTimeoutMs * time.Millisecond))
	}
	conn, err := ln.Accept()
	if err != nil {
		client.close()
		return nil, fmt.Errorf("accept _win-clip helper: %w", err)
	}
	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	br := bufio.NewReaderSize(conn, 64<<10)
	var gotAuth struct {
		Token string `json:"token"`
	}
	if err := readJSONLine(br, &gotAuth); err != nil {
		_ = conn.Close()
		client.close()
		return nil, fmt.Errorf("read _win-clip auth: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(gotAuth.Token)), []byte(token)) != 1 {
		_ = conn.Close()
		client.close()
		return nil, errors.New("rejected _win-clip helper with bad token")
	}
	_ = conn.SetDeadline(time.Time{})
	client.conn = conn
	client.br = br
	return client, nil
}

func (w *winClipboard) callUserSessionHelper(req winClipHelperPayload) (winClipHelperPayload, error) {
	sidRet, _, _ := procWTSGetActiveConsoleSessionI.Call()
	sid := uint32(sidRet)
	if sid == winInvalidSessionID {
		return winClipHelperPayload{}, errNoActiveUserSession
	}

	w.helperMu.Lock()
	defer w.helperMu.Unlock()
	if w.closed.Load() {
		return winClipHelperPayload{}, errors.New("clipboard closed")
	}

	for attempt := 0; attempt < 2; attempt++ {
		if w.helper == nil || w.helper.sessionID != sid || !w.helper.isProcessAlive() {
			if w.helper != nil {
				w.helper.close()
				w.helper = nil
			}
			h, err := startPersistentClipHelper(w.configDir, sid)
			if err != nil {
				return winClipHelperPayload{}, err
			}
			w.helper = h
		}

		_ = w.helper.conn.SetDeadline(time.Now().Add(winClipHelperTimeoutMs * time.Millisecond))
		if err := writeJSONLine(w.helper.conn, req); err != nil {
			w.helper.close()
			w.helper = nil
			continue
		}
		var resp winClipHelperPayload
		if err := readJSONLine(w.helper.br, &resp); err != nil {
			w.helper.close()
			w.helper = nil
			continue
		}
		_ = w.helper.conn.SetDeadline(time.Time{})
		return resp, nil
	}
	return winClipHelperPayload{}, errors.New("_win-clip helper RPC failed after retry")
}

func handleWinClipOp(direct *winClipboard, req winClipHelperPayload) winClipHelperPayload {
	resp := winClipHelperPayload{Op: req.Op}
	switch req.Op {
	case "read":
		files, text, rerr := direct.readDirectSnapshot()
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
	return resp
}

// RunWinClipHelper runs clipboard read/write inside the active user's desktop session.
// `--serve --auth <path>` keeps a persistent helper with a message-pumped HWND and
// GetClipboardSequenceNumber cache so screen crossings avoid process spawn overhead.
func RunWinClipHelper(args []string) error {
	fs := flag.NewFlagSet("_win-clip", flag.ContinueOnError)
	serve := fs.Bool("serve", false, "run persistent loopback RPC helper until parent disconnects")
	authPath := fs.String("auth", "", "auth JSON file path for --serve mode")
	ioPath := fs.String("io", "", "JSON request/response file path for one-shot mode")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *serve {
		if *authPath == "" {
			return errors.New("--auth is required with --serve")
		}
		raw, err := os.ReadFile(*authPath)
		_ = os.Remove(*authPath)
		if err != nil {
			return err
		}
		var auth winClipAuthPayload
		if err := json.Unmarshal(raw, &auth); err != nil {
			return err
		}
		conn, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", auth.Port), 2*time.Second)
		if err != nil {
			return err
		}
		defer conn.Close()
		if tc, ok := conn.(*net.TCPConn); ok {
			_ = tc.SetNoDelay(true)
		}
		if err := writeJSONLine(conn, struct {
			Token string `json:"token"`
		}{Token: auth.Token}); err != nil {
			return err
		}

		direct := &winClipboard{directOnly: true}
		br := bufio.NewReaderSize(conn, 64<<10)
		for {
			var req winClipHelperPayload
			if err := readJSONLine(br, &req); err != nil {
				return nil
			}
			resp := handleWinClipOp(direct, req)
			if err := writeJSONLine(conn, resp); err != nil {
				return nil
			}
		}
	}

	if *ioPath == "" {
		return errors.New("--io or --serve --auth is required")
	}
	raw, err := os.ReadFile(*ioPath)
	if err != nil {
		return err
	}
	var req winClipHelperPayload
	if err := json.Unmarshal(raw, &req); err != nil {
		return err
	}
	resp := handleWinClipOp(&winClipboard{directOnly: true}, req)
	out, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	return os.WriteFile(*ioPath, out, 0o600)
}
