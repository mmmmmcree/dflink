package slave

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dflink/internal/config"
	"dflink/internal/crypto"
	"dflink/internal/discovery"
	"dflink/internal/filexfer"
	"dflink/internal/ipc"
	"dflink/internal/kvm"
	"dflink/internal/proto"
	"dflink/internal/tunnel"
	"dflink/internal/version"
)

const (
	maxPreAuthConns   = 32
	maxPreAuthPayload = 16 << 10 // 16 KiB cap for HELLO / PAIR_REQ
	maxPairFailures   = 5
	maxFileXferConns  = 4
)

// Options configures a Slave Agent (supports injecting mocks for testing).
type Options struct {
	ConfigDir           string
	Injector            kvm.Injector
	Clipboard           kvm.Clipboard
	DiscoveryListenAddr string
	DisableIPC          bool
	PingInterval        time.Duration
	PongTimeout         time.Duration
	InputRetryInterval  time.Duration
	ReleaseLocalMaster  func()
	Logger              *log.Logger
}

// StatusSnapshot is returned by GET /v1/status on the Slave IPC server.
type StatusSnapshot struct {
	NodeID           string                 `json:"node_id"`
	Name             string                 `json:"name"`
	OS               string                 `json:"os"`
	Version          string                 `json:"version,omitempty"`
	Fingerprint      string                 `json:"fingerprint"`
	ListenAddr       string                 `json:"listen_addr"`
	ControlPort      int                    `json:"control_port"`
	DiscoveryPort    int                    `json:"discovery_port"`
	ScreenWidth      int                    `json:"screen_width"`
	ScreenHeight     int                    `json:"screen_height"`
	CoordScale       float64                `json:"coord_scale,omitempty"`
	InputReady       bool                   `json:"input_ready"`
	Elevated         *bool                  `json:"elevated,omitempty"`
	System           *bool                  `json:"system,omitempty"`
	InputError       string                 `json:"input_error,omitempty"`
	ClipStatus       string                 `json:"clip_status,omitempty"`
	MasterConnected  bool                   `json:"master_connected"`
	ConnectedMaster  string                 `json:"connected_master,omitempty"`
	ConnectedMasters []string               `json:"connected_masters,omitempty"`
	FocusedMaster    string                 `json:"focused_master,omitempty"`
	RemoteControlled bool                   `json:"remote_controlled,omitempty"`
	PairingActive    bool                   `json:"pairing_active"`
	PairingExpires   string                 `json:"pairing_expires,omitempty"`
	TrustedMasters   []config.TrustedMaster `json:"trusted_masters"`
}

// PairStartResponse is returned by POST /v1/pair/start.
type PairStartResponse struct {
	Token   string `json:"token"`
	Expires string `json:"expires"`
}

type masterSession struct {
	masterID      string
	name          string
	sess          *tunnel.Session
	caps          []string
	lastSentText  string
	lastSentSig   string
	lastSentPaths []string
}

// Agent runs the standalone headless Slave background service.
type Agent struct {
	configDir string
	opts      Options
	logger    *log.Logger
	id        *crypto.Identity

	mu               sync.Mutex
	cfg              *config.SlaveConfig
	pairToken        string
	pairExpiry       time.Time
	pairFailures     int
	sessions         map[string]*masterSession // keyed by master NodeID
	focusedSess      *tunnel.Session           // master currently holding remote focus
	focusedMasterID  string
	focusedEnterSeq  uint64
	focusedSessPtr   atomic.Pointer[tunnel.Session] // wait-free fast path for OnInput / OnInputConfig
	remoteControlled bool
	inputReady       bool
	inputErr         string
	lastClipSig      string
	lastClipText     string
	lastClipPaths    []string
	clipNote         string
	closed           bool

	clipWriter kvm.AsyncTextWriter
	masterIPC  ipc.CoLocatedCaller

	resetMu          sync.Mutex
	leaveInFlight    atomic.Bool
	clipSyncInFlight atomic.Bool
	preAuthSem       chan struct{}
	fileXferSem      chan struct{}
	clipCache        *filexfer.ClipCache
	clipOffers       *filexfer.OfferStore
	closedCh         chan struct{}
	closeOnce        sync.Once

	injector  kvm.Injector
	inputQ    *slaveInputQueue
	clipboard kvm.Clipboard
	tlsLn     net.Listener
	resp      *discovery.Responder
	ipcSrv    *ipc.Server

	controlPort int
}

// New initializes a standalone Slave Agent from configDir.
func New(opts Options) (*Agent, error) {
	cfgDir, err := config.DefaultConfigDir(opts.ConfigDir)
	if err != nil {
		return nil, err
	}
	id, err := crypto.LoadOrCreateIdentity(cfgDir)
	if err != nil {
		return nil, err
	}
	cfg, err := config.LoadSlaveConfig(cfgDir)
	if err != nil {
		return nil, err
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.New(os.Stdout, "[dflink-slave] ", log.LstdFlags)
	}
	inj := opts.Injector
	if inj == nil {
		inj = kvm.NewInjector(cfg.ScreenWidth, cfg.ScreenHeight)
	}
	clip := opts.Clipboard
	if clip == nil {
		clip = kvm.NewClipboardForDir(cfgDir)
	}
	return &Agent{
		configDir:   cfgDir,
		opts:        opts,
		logger:      logger,
		id:          id,
		cfg:         cfg,
		sessions:    make(map[string]*masterSession),
		injector:    inj,
		clipboard:   clip,
		preAuthSem:  make(chan struct{}, maxPreAuthConns),
		fileXferSem: make(chan struct{}, maxFileXferConns),
		clipCache:   filexfer.NewClipCache(config.ClipCacheDir(cfgDir)),
		clipOffers:  filexfer.NewOfferStore(),
		closedCh:    make(chan struct{}),
	}, nil
}

// Identity returns the slave's cryptographic identity.
func (a *Agent) Identity() *crypto.Identity {
	return a.id
}

// ControlAddr returns the bound TLS listener address.
func (a *Agent) ControlAddr() string {
	if a.tlsLn == nil {
		return ""
	}
	return a.tlsLn.Addr().String()
}

// ControlPort returns the bound TLS listener port.
func (a *Agent) ControlPort() int {
	return a.controlPort
}

// DiscoveryAddr returns the bound UDP discovery address.
func (a *Agent) DiscoveryAddr() string {
	if a.resp == nil || a.resp.Addr() == nil {
		return ""
	}
	return a.resp.Addr().String()
}

// StartPairingWindow enables a single-use pairing window for ttl and returns the token.
func (a *Agent) StartPairingWindow(ttl time.Duration) PairStartResponse {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	tok := crypto.GeneratePairToken()
	exp := time.Now().Add(ttl)
	a.mu.Lock()
	a.pairToken = tok
	a.pairExpiry = exp
	a.pairFailures = 0
	a.mu.Unlock()
	a.logger.Printf("pairing window opened until %s", exp.Format(time.RFC3339))
	return PairStartResponse{
		Token:   tok,
		Expires: exp.Format(time.RFC3339),
	}
}

// ActivePairToken returns the pairing token if the window is currently open, else "".
func (a *Agent) ActivePairToken() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.pairToken == "" || time.Now().After(a.pairExpiry) {
		a.pairToken = ""
		return ""
	}
	return a.pairToken
}

func localHostname() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(h)
}

// Start binds listeners (TLS control, UDP discovery, IPC) and starts the native input injector.
func (a *Agent) Start(ctx context.Context) error {
	if err := a.injector.Start(ctx, a.onLocalLeave); err != nil {
		a.mu.Lock()
		a.inputReady = false
		a.inputErr = err.Error()
		a.mu.Unlock()
		a.logger.Printf("warning: input injector not ready (pairing/status still available): %v", err)
	} else {
		a.mu.Lock()
		a.inputReady = true
		a.inputErr = ""
		a.mu.Unlock()
	}

	a.mu.Lock()
	listenAddr := a.cfg.ListenAddr
	discPort := a.cfg.DiscoveryPort
	a.mu.Unlock()

	tlsLn, err := tls.Listen("tcp", listenAddr, crypto.SlaveTLSConfig(a.id))
	if err != nil {
		_ = a.injector.Stop()
		return fmt.Errorf("listen slave control %s: %w", listenAddr, err)
	}
	a.tlsLn = tlsLn
	a.controlPort = tlsLn.Addr().(*net.TCPAddr).Port

	discListen := a.opts.DiscoveryListenAddr
	if discListen == "" {
		discListen = fmt.Sprintf("0.0.0.0:%d", discPort)
	}
	a.resp = discovery.NewResponder(discovery.ResponderConfig{
		Identity:    a.id,
		ListenAddr:  discListen,
		ControlPort: a.controlPort,
		GetMeta: func() (string, string) {
			a.mu.Lock()
			defer a.mu.Unlock()
			return a.cfg.Name, runtime.GOOS
		},
		GetMasters: func() []config.TrustedMaster {
			a.mu.Lock()
			defer a.mu.Unlock()
			return append([]config.TrustedMaster(nil), a.cfg.TrustedMasters...)
		},
		GetPairToken: a.ActivePairToken,
	})
	if err := a.resp.Start(ctx); err != nil {
		a.logger.Printf("warning: UDP discovery disabled on %s: %v", discListen, err)
	}

	if !a.opts.DisableIPC {
		a.mu.Lock()
		ipcPort := a.cfg.IPCPort
		a.mu.Unlock()
		srv, err := ipc.NewServer(a.configDir, "slave", ipcPort, a.ipcMux())
		if err != nil {
			_ = a.resp.Close()
			_ = a.tlsLn.Close()
			_ = a.injector.Stop()
			return err
		}
		a.ipcSrv = srv
		srv.Start()
	}

	a.inputQ = newSlaveInputQueue(a.injector)
	a.inputQ.Start(ctx)
	go a.retryInjectorLoop(ctx)
	if a.clipCache != nil {
		go a.clipCache.Prune()
	}

	go a.acceptMasters(ctx)
	go func() {
		select {
		case <-ctx.Done():
			a.Close()
		case <-a.closedCh:
		}
	}()

	b := a.injector.ScreenBounds()
	a.logger.Printf("listening control=%s os=%s screen=%dx%d input_ready=%v node_id=%s",
		a.tlsLn.Addr(), runtime.GOOS, b.W, b.H, a.isInputReady(), a.id.NodeID)
	return nil
}

// Run starts the agent, blocks until ctx cancels, and synchronously shuts down cleanly.
func (a *Agent) Run(ctx context.Context) error {
	if err := a.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	a.Close()
	return nil
}

// Close stops listeners, active session, injector, and IPC idempotently.
func (a *Agent) Close() {
	a.closeOnce.Do(func() {
		a.mu.Lock()
		a.closed = true
		var toClose []*tunnel.Session
		for _, ms := range a.sessions {
			if ms != nil && ms.sess != nil {
				toClose = append(toClose, ms.sess)
			}
		}
		a.sessions = make(map[string]*masterSession)
		a.focusedSess = nil
		a.focusedMasterID = ""
		a.focusedEnterSeq = 0
		a.remoteControlled = false
		a.focusedSessPtr.Store(nil)
		a.mu.Unlock()
		close(a.closedCh)

		if a.tlsLn != nil {
			_ = a.tlsLn.Close()
		}
		if a.resp != nil {
			_ = a.resp.Close()
		}
		if a.ipcSrv != nil {
			_ = a.ipcSrv.Close()
		}
		for _, sess := range toClose {
			sess.Close(errors.New("slave shutting down"))
		}
		if a.inputQ != nil {
			a.inputQ.Close()
		}
		_ = a.injector.Stop()
		if c, ok := a.clipboard.(io.Closer); ok {
			_ = c.Close()
		}
	})
}

func (a *Agent) injectorElevated() *bool {
	if ep, ok := a.injector.(kvm.ElevationProvider); ok {
		v := ep.IsElevated()
		return &v
	}
	return nil
}

func (a *Agent) injectorSystem() *bool {
	if sp, ok := a.injector.(kvm.SystemPrivilegeProvider); ok {
		v := sp.IsSystem()
		return &v
	}
	return nil
}

// Status returns a snapshot of the slave state.
func (a *Agent) Status() StatusSnapshot {
	b := a.injector.ScreenBounds()
	var diagErr string
	if dp, ok := a.injector.(kvm.DiagnosticsProvider); ok {
		diagErr = dp.LastInputError()
	}
	elev := a.injectorElevated()
	sys := a.injectorSystem()
	a.mu.Lock()
	defer a.mu.Unlock()
	inputErr := a.inputErr
	if inputErr == "" {
		inputErr = diagErr
	}
	pairActive := a.pairToken != "" && time.Now().Before(a.pairExpiry)
	pairExp := ""
	if pairActive {
		pairExp = a.pairExpiry.Format(time.RFC3339)
	}
	var connected []string
	for id, ms := range a.sessions {
		if ms != nil && ms.sess != nil && !ms.sess.IsClosed() {
			connected = append(connected, id)
		}
	}
	sort.Strings(connected)
	focusedMaster := ""
	if a.remoteControlled {
		focusedMaster = a.focusedMasterID
	}
	connectedMaster := focusedMaster
	if connectedMaster == "" && len(connected) > 0 {
		connectedMaster = connected[0]
	}
	return StatusSnapshot{
		NodeID:           a.id.NodeID,
		Name:             a.cfg.Name,
		OS:               runtime.GOOS,
		Version:          version.String(),
		Fingerprint:      a.id.Fingerprint,
		ListenAddr:       a.cfg.ListenAddr,
		ControlPort:      a.controlPort,
		DiscoveryPort:    a.cfg.DiscoveryPort,
		ScreenWidth:      b.W,
		ScreenHeight:     b.H,
		CoordScale:       a.injector.CoordScale(),
		InputReady:       a.inputReady,
		Elevated:         elev,
		System:           sys,
		InputError:       inputErr,
		ClipStatus:       a.clipNote,
		MasterConnected:  len(connected) > 0,
		ConnectedMaster:  connectedMaster,
		ConnectedMasters: connected,
		FocusedMaster:    focusedMaster,
		RemoteControlled: a.remoteControlled,
		PairingActive:    pairActive,
		PairingExpires:   pairExp,
		TrustedMasters:   append([]config.TrustedMaster(nil), a.cfg.TrustedMasters...),
	}
}

// TrustMaster adds or updates a trusted master offline and persists slave.json.
func (a *Agent) TrustMaster(m config.TrustedMaster) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	old := append([]config.TrustedMaster(nil), a.cfg.TrustedMasters...)
	a.cfg.UpsertTrustedMaster(m)
	if err := config.SaveSlaveConfig(a.configDir, a.cfg); err != nil {
		a.cfg.TrustedMasters = old
		return err
	}
	return nil
}

func (a *Agent) isInputReady() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inputReady
}

func (a *Agent) inputState() (ready bool, errMsg string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.inputReady, a.inputErr
}

func (a *Agent) tryRecoverInjector(ctx context.Context) bool {
	a.resetMu.Lock()
	defer a.resetMu.Unlock()
	select {
	case <-a.closedCh:
		return false
	case <-ctx.Done():
		return false
	default:
	}
	if a.isInputReady() {
		return true
	}
	var err error
	if a.inputQ != nil {
		err = a.inputQ.EnqueueStart(ctx, a.onLocalLeave)
	} else {
		err = a.injector.Start(ctx, a.onLocalLeave)
	}
	if err != nil {
		a.mu.Lock()
		a.inputReady = false
		a.inputErr = err.Error()
		a.mu.Unlock()
		return false
	}
	a.mu.Lock()
	a.inputReady = true
	a.inputErr = ""
	a.mu.Unlock()
	a.logger.Printf("input injector recovered and is now ready")
	return true
}

func (a *Agent) retryInjectorLoop(ctx context.Context) {
	interval := a.opts.InputRetryInterval
	if interval <= 0 {
		interval = 3 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.closedCh:
			return
		case <-ticker.C:
			if !a.isInputReady() {
				_ = a.tryRecoverInjector(ctx)
			}
		}
	}
}

// notifyLocalMasterRelease asks a co-located Master daemon (if running on the same machine)
// to release remote capture so both sides can never simultaneously lock each other.
func (a *Agent) notifyLocalMasterRelease() {
	if a.opts.ReleaseLocalMaster != nil {
		a.opts.ReleaseLocalMaster()
		return
	}
	if a.opts.DisableIPC {
		return
	}
	var resp struct {
		ActiveFocus string `json:"active_focus"`
	}
	if ok, _ := a.masterIPC.Post(a.configDir, "master", "/v1/focus", map[string]any{"target": "local", "only_if_remote": true}, &resp); ok {
		a.logger.Printf("released co-located master focus -> %s", resp.ActiveFocus)
	}
}

// YieldRemoteFocus releases remote control held by an incoming Master and sends FrameLeave(EdgeNone)
// so a co-located Master can safely switch focus outward without mutual deadlock.
func (a *Agent) YieldRemoteFocus() bool {
	a.mu.Lock()
	if !a.remoteControlled || a.focusedSess == nil || a.focusedSess.IsClosed() {
		a.remoteControlled = false
		a.focusedSess = nil
		a.focusedMasterID = ""
		a.focusedEnterSeq = 0
		a.focusedSessPtr.Store(nil)
		a.mu.Unlock()
		return false
	}
	a.remoteControlled = false
	sess := a.focusedSess
	seq := a.focusedEnterSeq
	a.focusedSess = nil
	a.focusedMasterID = ""
	a.focusedEnterSeq = 0
	a.focusedSessPtr.Store(nil)
	a.mu.Unlock()

	if a.inputQ != nil {
		a.inputQ.ClearMoves()
		a.inputQ.EnqueueReleaseAll()
	} else {
		_ = a.injector.ReleaseAll()
	}
	a.logger.Printf("yielding remote focus (seq=%d) to local master", seq)
	_ = sess.SendLeave(proto.LeaveMsg{Edge: "", Pos: 0.5, Seq: seq})
	return true
}

// onLocalLeave dispatches asynchronously so the tunnel read loop never deadlocks on clipboard/TLS write.
// FrameLeave is sent FIRST before clipboard sync so a slow clipboard can never trap focus on Slave.
func (a *Agent) onLocalLeave(edge kvm.Edge, normPos float64) {
	if !a.leaveInFlight.CompareAndSwap(false, true) {
		return
	}
	// Snapshot sess/seq and clear remoteControlled synchronously under a.mu so a
	// rapid re-enter cannot make the leave goroutine send the new session's seq.
	a.mu.Lock()
	a.remoteControlled = false
	sess := a.focusedSess
	ms := a.sessions[a.focusedMasterID]
	seq := a.focusedEnterSeq
	// Single-master compatibility: if a leave fires before OnEnter is processed
	// (or right after ReleaseAll) and only one master is connected, deliver it
	// with Seq=0 so focus cannot remain trapped.
	if sess == nil && len(a.sessions) == 1 {
		for _, only := range a.sessions {
			ms = only
			sess = only.sess
			seq = 0
		}
	}
	a.focusedSess = nil
	a.focusedMasterID = ""
	a.focusedEnterSeq = 0
	a.focusedSessPtr.Store(nil)
	clipSync := a.cfg.ClipboardSync
	a.mu.Unlock()

	if a.inputQ != nil {
		a.inputQ.EnqueueReleaseAll()
	}
	go func(s *tunnel.Session, target *masterSession, leaveSeq uint64, doClip bool) {
		defer a.leaveInFlight.Store(false)
		if s == nil || s.IsClosed() {
			if a.inputQ == nil {
				_ = a.injector.ReleaseAll()
			}
			return
		}
		a.logger.Printf("leave edge=%s pos=%.2f", edge, normPos)
		_ = s.SendLeave(proto.LeaveMsg{Edge: string(edge), Pos: normPos, Seq: leaveSeq})
		if a.inputQ == nil {
			_ = a.injector.ReleaseAll()
		}

		if doClip && target != nil && a.clipSyncInFlight.CompareAndSwap(false, true) {
			go func(cur *masterSession) {
				defer a.clipSyncInFlight.Store(false)
				a.syncClipboardToMaster(cur)
			}(target)
		}
	}(sess, ms, seq, clipSync)
}

func (a *Agent) setClipNote(note string) {
	a.mu.Lock()
	a.clipNote = note
	a.mu.Unlock()
}

func (a *Agent) getClipNote() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.clipNote
}

func (a *Agent) enqueueClipboardWriteText(text string) {
	a.clipWriter.Enqueue(text, a.clipboard.WriteText, func(err error) {
		a.logger.Printf("clipboard write text failed: %v", err)
	})
}

func (a *Agent) syncClipboardToMaster(ms *masterSession) {
	if ms == nil || ms.sess == nil || ms.sess.IsClosed() {
		return
	}
	sess := ms.sess
	a.mu.Lock()
	masterID := ms.masterID
	caps := append([]string(nil), ms.caps...)
	lastPaths := append([]string(nil), ms.lastSentPaths...)
	lastSig := ms.lastSentSig
	lastText := ms.lastSentText
	maxBytes := a.cfg.EffectiveClipFileMaxBytes()
	maxFiles := a.cfg.EffectiveClipFileMaxFiles()
	a.mu.Unlock()

	if fc, ok := a.clipboard.(kvm.FileClipboard); ok && proto.HasCapability(caps, proto.CapFileTransfer) && maxBytes > 0 {
		files, err := fc.ReadFiles()
		if err != nil {
			note := fmt.Sprintf("clipboard read files failed: %v", err)
			a.setClipNote(note)
			a.logger.Printf("%s", note)
			return
		}
		if len(files) > 0 {
			if filexfer.EqualPathSets(files, lastPaths) {
				return
			}
			plan, perr := filexfer.BuildPlan(files, filexfer.PlanLimits{MaxBytes: maxBytes, MaxEntries: maxFiles})
			if perr != nil {
				note := fmt.Sprintf("clipboard files skipped (%v); use `dflink cp`", perr)
				a.setClipNote(note)
				a.logger.Printf("%s", note)
				return
			}
			if plan.Signature == lastSig {
				return
			}
			tid := a.clipOffers.Create(masterID, files, plan)
			a.mu.Lock()
			ms.lastSentSig = plan.Signature
			ms.lastSentPaths = append([]string(nil), files...)
			ms.lastSentText = ""
			a.lastClipSig = plan.Signature
			a.lastClipPaths = append([]string(nil), files...)
			a.lastClipText = ""
			a.clipNote = ""
			a.mu.Unlock()
			a.logger.Printf("offering %d clipboard file(s) (%d bytes) to master %q", plan.FileCount, plan.TotalBytes, ms.name)
			_ = sess.SendClipFilesOffer(proto.ClipFilesOfferMsg{
				TransferID: tid,
				Signature:  plan.Signature,
				FileCount:  plan.FileCount,
				TotalBytes: plan.TotalBytes,
				TopNames:   plan.TopNames,
			})
			return
		}
	}

	if text, err := a.clipboard.ReadText(); err != nil {
		note := fmt.Sprintf("clipboard read text failed: %v", err)
		a.setClipNote(note)
		a.logger.Printf("%s", note)
	} else if text != "" {
		if text == lastText && len(lastPaths) == 0 {
			return
		}
		if err := sess.SendClipboard(text); err != nil {
			note := fmt.Sprintf("clipboard text sync failed: %v", err)
			a.setClipNote(note)
			a.logger.Printf("%s", note)
			return
		}
		a.mu.Lock()
		ms.lastSentPaths = nil
		ms.lastSentSig = ""
		ms.lastSentText = text
		a.lastClipPaths = nil
		a.lastClipSig = ""
		a.lastClipText = text
		a.clipNote = ""
		a.mu.Unlock()
		a.logger.Printf("synced clipboard text (%d bytes) to master %q", len(text), ms.name)
	}
}

func (a *Agent) acceptMasters(ctx context.Context) {
	for {
		conn, err := a.tlsLn.Accept()
		if err != nil {
			select {
			case <-a.closedCh:
				return
			case <-ctx.Done():
				return
			default:
			}
			// Retry transient accept errors instead of permanently killing the listener loop.
			time.Sleep(50 * time.Millisecond)
			continue
		}
		select {
		case a.preAuthSem <- struct{}{}:
			go func(c net.Conn) {
				defer func() { <-a.preAuthSem }()
				a.handleMasterConn(ctx, c)
			}(conn)
		default:
			_ = conn.Close()
		}
	}
}

func (a *Agent) handleMasterConn(ctx context.Context, rawConn net.Conn) {
	tc, ok := rawConn.(*tls.Conn)
	if !ok {
		_ = rawConn.Close()
		return
	}
	crypto.SetTCPNoDelay(tc.NetConn())
	hctx, hcancel := context.WithTimeout(ctx, 8*time.Second)
	err := tc.HandshakeContext(hctx)
	hcancel()
	if err != nil {
		_ = tc.Close()
		return
	}
	pubB64, nodeID, fp, err := crypto.PeerCertInfo(tc)
	if err != nil {
		_ = tc.Close()
		return
	}

	_ = tc.SetReadDeadline(time.Now().Add(8 * time.Second))
	typ, payload, err := proto.ReadFrameLimit(tc, maxPreAuthPayload)
	if err != nil {
		_ = tc.Close()
		return
	}

	switch typ {
	case proto.FramePairReq:
		a.handlePairing(tc, pubB64, nodeID, fp, payload)
	case proto.FrameHello:
		a.handleTrustedSession(ctx, tc, nodeID, fp, payload)
	case proto.FrameFileTransferReq:
		a.handleFileTransfer(ctx, tc, nodeID, fp, payload)
	default:
		_ = tc.Close()
	}
}

func (a *Agent) handleFileTransfer(ctx context.Context, tc *tls.Conn, masterNodeID, masterFP string, payload []byte) {
	defer tc.Close()
	sendAck := func(ack proto.FileTransferAckMsg) {
		_ = tc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_ = proto.WriteJSON(tc, proto.FrameFileTransferAck, ack)
	}

	a.mu.Lock()
	trusted, ok := a.cfg.FindTrustedMasterByFingerprint(masterFP)
	clipSync := a.cfg.ClipboardSync
	maxBytes := a.cfg.EffectiveClipFileMaxBytes()
	maxFiles := a.cfg.EffectiveClipFileMaxFiles()
	a.mu.Unlock()
	if !ok {
		a.logger.Printf("rejected untrusted file transfer from %s (%s)", masterFP, tc.RemoteAddr())
		sendAck(proto.FileTransferAckMsg{OK: false, Error: "untrusted master"})
		return
	}

	var req proto.FileTransferReqMsg
	if err := proto.UnmarshalJSON(payload, &req); err != nil {
		sendAck(proto.FileTransferAckMsg{OK: false, Error: "invalid file transfer request"})
		return
	}
	if req.Version != proto.ProtocolVersion {
		sendAck(proto.FileTransferAckMsg{
			OK:    false,
			Error: fmt.Sprintf("protocol version mismatch (master=%d slave=%d)", req.Version, proto.ProtocolVersion),
		})
		return
	}

	select {
	case a.fileXferSem <- struct{}{}:
		defer func() { <-a.fileXferSem }()
	default:
		sendAck(proto.FileTransferAckMsg{OK: false, Error: "too many concurrent file transfers on slave"})
		return
	}

	_ = tc.SetDeadline(time.Time{})

	switch req.Mode {
	case proto.FileTransferModeClipPush:
		if !clipSync || maxBytes <= 0 {
			sendAck(proto.FileTransferAckMsg{OK: false, Error: "clipboard file sync disabled on slave"})
			return
		}
		if req.TotalBytes > maxBytes {
			note := fmt.Sprintf("clipboard files skipped (%d bytes > limit %d); use `dflink cp`", req.TotalBytes, maxBytes)
			a.setClipNote(note)
			sendAck(proto.FileTransferAckMsg{OK: false, Error: note})
			return
		}
		if req.FileCount > maxFiles {
			note := fmt.Sprintf("clipboard files skipped (%d files > limit %d); use `dflink cp`", req.FileCount, maxFiles)
			a.setClipNote(note)
			sendAck(proto.FileTransferAckMsg{OK: false, Error: note})
			return
		}
		fc, ok := a.clipboard.(kvm.FileClipboard)
		if !ok {
			sendAck(proto.FileTransferAckMsg{OK: false, Error: "slave clipboard does not support file lists"})
			return
		}
		batchDir, err := a.clipCache.PrepareBatchDir()
		if err != nil {
			sendAck(proto.FileTransferAckMsg{OK: false, Error: err.Error()})
			return
		}
		sendAck(proto.FileTransferAckMsg{OK: true})
		limits := filexfer.PlanLimits{MaxBytes: maxBytes, MaxEntries: maxFiles}
		res, err := filexfer.ReceivePlan(ctx, tc, batchDir, limits, "", nil)
		if err != nil {
			_ = os.RemoveAll(batchDir)
			note := fmt.Sprintf("clipboard file receive failed: %v", err)
			a.setClipNote(note)
			a.logger.Printf("%s", note)
			return
		}
		if len(res.StagedTopPaths) > 0 {
			if err := fc.WriteFiles(res.StagedTopPaths); err != nil {
				note := fmt.Sprintf("clipboard write files failed: %v", err)
				a.setClipNote(note)
				a.logger.Printf("%s", note)
				return
			}
			a.mu.Lock()
			a.lastClipSig = req.Signature
			a.lastClipPaths = append([]string(nil), res.StagedTopPaths...)
			a.lastClipText = ""
			if ms := a.sessions[trusted.NodeID]; ms != nil {
				ms.lastSentSig = req.Signature
				ms.lastSentPaths = append([]string(nil), res.StagedTopPaths...)
				ms.lastSentText = ""
			}
			a.clipNote = ""
			a.mu.Unlock()
		}
		a.clipCache.Prune()
		a.logger.Printf("received %d clipboard file(s) (%d bytes) from master %q", res.FileCount, res.TotalBytes, trusted.Name)

	case proto.FileTransferModeClipPull:
		off, found := a.clipOffers.Lookup(req.TransferID, trusted.NodeID)
		if !found {
			sendAck(proto.FileTransferAckMsg{OK: false, Error: "clipboard transfer offer not found or expired"})
			return
		}
		sendAck(proto.FileTransferAckMsg{
			OK:         true,
			FileCount:  off.Plan.FileCount,
			TotalBytes: off.Plan.TotalBytes,
			SingleFile: off.Plan.SingleFile,
			RootName:   off.Plan.RootName,
		})
		if err := filexfer.SendPlan(ctx, tc, off.Plan, nil); err != nil {
			a.logger.Printf("clip_pull send failed (master=%s): %v", masterNodeID, err)
			return
		}
		a.logger.Printf("sent %d clipboard file(s) (%d bytes) to master %q", off.Plan.FileCount, off.Plan.TotalBytes, trusted.Name)

	case proto.FileTransferModeCPPush:
		resolved, err := filexfer.ResolveSlavePath(a.configDir, req.RemotePath)
		if err != nil {
			sendAck(proto.FileTransferAckMsg{OK: false, Error: err.Error()})
			return
		}
		trailingSep := filexfer.HasTrailingSep(req.RemotePath)
		info, statErr := os.Stat(resolved)
		destRoot := resolved
		singleFileDest := ""
		if req.SingleFile {
			if (statErr == nil && info.IsDir()) || trailingSep || strings.TrimSpace(req.RemotePath) == "" || strings.TrimSpace(req.RemotePath) == "." {
				destRoot = resolved
			} else {
				singleFileDest = resolved
				destRoot = filepath.Dir(resolved)
			}
		} else {
			if statErr == nil && !info.IsDir() {
				sendAck(proto.FileTransferAckMsg{OK: false, Error: fmt.Sprintf("destination %q is a file, cannot receive directory/multiple items", resolved)})
				return
			}
			destRoot = resolved
		}
		sendAck(proto.FileTransferAckMsg{OK: true})
		res, err := filexfer.ReceivePlan(ctx, tc, destRoot, filexfer.PlanLimits{}, singleFileDest, nil)
		if err != nil {
			a.logger.Printf("cp_push receive failed (%s): %v", resolved, err)
			return
		}
		a.logger.Printf("cp_push received %d file(s) (%d bytes) -> %s", res.FileCount, res.TotalBytes, resolved)

	case proto.FileTransferModeCPPull:
		resolved, err := filexfer.ResolveSlavePath(a.configDir, req.RemotePath)
		if err != nil {
			sendAck(proto.FileTransferAckMsg{OK: false, Error: err.Error()})
			return
		}
		plan, err := filexfer.BuildPlan([]string{resolved}, filexfer.PlanLimits{})
		if err != nil {
			sendAck(proto.FileTransferAckMsg{OK: false, Error: err.Error()})
			return
		}
		sendAck(proto.FileTransferAckMsg{
			OK:         true,
			FileCount:  plan.FileCount,
			TotalBytes: plan.TotalBytes,
			SingleFile: plan.SingleFile,
			RootName:   plan.RootName,
		})
		if err := filexfer.SendPlan(ctx, tc, plan, nil); err != nil {
			a.logger.Printf("cp_pull send failed (%s): %v", resolved, err)
			return
		}
		a.logger.Printf("cp_pull sent %d file(s) (%d bytes) <- %s", plan.FileCount, plan.TotalBytes, resolved)

	default:
		sendAck(proto.FileTransferAckMsg{OK: false, Error: fmt.Sprintf("unknown transfer mode %q", req.Mode)})
	}
}

func (a *Agent) handlePairing(tc *tls.Conn, pubB64, masterNodeID, masterFP string, payload []byte) {
	defer tc.Close()
	var req proto.PairReqMsg
	if err := proto.UnmarshalJSON(payload, &req); err != nil {
		_ = proto.WriteJSON(tc, proto.FramePairAck, proto.PairAckMsg{OK: false, Error: "invalid pair request"})
		return
	}

	tok := a.ActivePairToken()
	if tok == "" {
		_ = proto.WriteJSON(tc, proto.FramePairAck, proto.PairAckMsg{OK: false, Error: "pairing window is not open"})
		return
	}

	ekm, err := crypto.ExportPairChannelBinding(tc)
	if err != nil {
		_ = proto.WriteJSON(tc, proto.FramePairAck, proto.PairAckMsg{OK: false, Error: "channel binding failed"})
		return
	}
	wantMAC := crypto.ComputePairMAC(tok, "master", ekm, masterFP, a.id.Fingerprint)
	gotMAC, err := hex.DecodeString(strings.TrimSpace(req.MAC))
	if err != nil || !crypto.EqualMAC(wantMAC, gotMAC) {
		a.mu.Lock()
		if a.pairToken == tok {
			a.pairFailures++
			if a.pairFailures >= maxPairFailures {
				a.pairToken = ""
				a.pairExpiry = time.Time{}
				a.logger.Printf("pairing window locked after %d failed attempts", maxPairFailures)
			}
		}
		a.mu.Unlock()
		a.logger.Printf("rejected pairing attempt from %s (bad token)", tc.RemoteAddr())
		_ = proto.WriteJSON(tc, proto.FramePairAck, proto.PairAckMsg{OK: false, Error: "invalid pairing token"})
		return
	}

	// Re-validate active token atomically to prevent concurrent reuse or wiping a rotated token.
	a.mu.Lock()
	if a.closed || a.pairToken != tok || time.Now().After(a.pairExpiry) {
		a.mu.Unlock()
		_ = proto.WriteJSON(tc, proto.FramePairAck, proto.PairAckMsg{OK: false, Error: "pairing token expired or already used"})
		return
	}
	oldMasters := append([]config.TrustedMaster(nil), a.cfg.TrustedMasters...)
	a.cfg.UpsertTrustedMaster(config.TrustedMaster{
		NodeID:      masterNodeID,
		Name:        req.MasterName,
		Fingerprint: masterFP,
		PublicKey:   pubB64,
		PairedAt:    time.Now().Format(time.RFC3339),
	})
	saveErr := config.SaveSlaveConfig(a.configDir, a.cfg)
	if saveErr != nil {
		a.cfg.TrustedMasters = oldMasters
		a.mu.Unlock()
		_ = proto.WriteJSON(tc, proto.FramePairAck, proto.PairAckMsg{OK: false, Error: saveErr.Error()})
		return
	}
	a.pairToken = ""
	a.pairExpiry = time.Time{}
	a.pairFailures = 0
	slaveName := a.cfg.Name
	a.mu.Unlock()

	slaveMAC := crypto.ComputePairMAC(tok, "slave", ekm, masterFP, a.id.Fingerprint)
	_ = proto.WriteJSON(tc, proto.FramePairAck, proto.PairAckMsg{
		OK:          true,
		SlaveNodeID: a.id.NodeID,
		SlaveName:   slaveName,
		Hostname:    localHostname(),
		OS:          runtime.GOOS,
		ControlPort: a.controlPort,
		MAC:         hex.EncodeToString(slaveMAC),
	})
	a.logger.Printf("paired with master %q (%s)", req.MasterName, masterNodeID)
}

func (a *Agent) handleTrustedSession(ctx context.Context, tc *tls.Conn, masterNodeID, masterFP string, payload []byte) {
	var hello proto.HelloMsg
	if err := proto.UnmarshalJSON(payload, &hello); err != nil {
		_ = proto.WriteJSON(tc, proto.FrameHelloAck, proto.HelloAckMsg{OK: false, ErrorMessage: "invalid hello"})
		_ = tc.Close()
		return
	}
	if hello.Version != proto.ProtocolVersion {
		_ = proto.WriteJSON(tc, proto.FrameHelloAck, proto.HelloAckMsg{
			OK:           false,
			Version:      proto.ProtocolVersion,
			ErrorMessage: fmt.Sprintf("protocol version mismatch (master=%d slave=%d)", hello.Version, proto.ProtocolVersion),
		})
		_ = tc.Close()
		return
	}

	a.mu.Lock()
	trusted, ok := a.cfg.FindTrustedMasterByFingerprint(masterFP)
	slaveName := a.cfg.Name
	clipSync := a.cfg.ClipboardSync
	a.mu.Unlock()

	if !ok {
		a.logger.Printf("rejected untrusted master %s from %s", masterFP, tc.RemoteAddr())
		_ = proto.WriteJSON(tc, proto.FrameHelloAck, proto.HelloAckMsg{OK: false, ErrorMessage: "untrusted master"})
		_ = tc.Close()
		return
	}

	_ = tc.SetDeadline(time.Time{})

	a.mu.Lock()
	otherFocused := a.remoteControlled && a.focusedSess != nil && a.focusedMasterID != trusted.NodeID
	var preemptSess *tunnel.Session
	var preemptSeq uint64
	var preemptMasterID string
	if hello.HardReset && otherFocused {
		preemptSess = a.focusedSess
		preemptSeq = a.focusedEnterSeq
		preemptMasterID = a.focusedMasterID
		a.focusedSess = nil
		a.focusedMasterID = ""
		a.focusedEnterSeq = 0
		a.remoteControlled = false
		a.focusedSessPtr.Store(nil)
	}
	a.mu.Unlock()

	var resetErr error
	if hello.HardReset {
		if preemptSess != nil {
			a.logger.Printf("preempting master %s (seq=%d) due to hard reset from %q", preemptMasterID, preemptSeq, trusted.Name)
			go func(s *tunnel.Session, seq uint64) {
				if s != nil && !s.IsClosed() {
					_ = s.SendLeave(proto.LeaveMsg{Edge: "", Pos: 0.5, Seq: seq})
				}
			}(preemptSess, preemptSeq)
		}
		a.resetMu.Lock()
		if a.inputQ != nil {
			resetErr = a.inputQ.EnqueueReset(ctx)
		} else {
			resetErr = a.injector.Reset(ctx)
		}
		a.resetMu.Unlock()
		a.mu.Lock()
		if resetErr != nil {
			a.inputReady = false
			a.inputErr = resetErr.Error()
		} else {
			a.inputReady = true
			a.inputErr = ""
		}
		a.mu.Unlock()
	} else if !otherFocused {
		if a.inputQ != nil {
			a.inputQ.EnqueueReleaseAll()
		} else {
			_ = a.injector.ReleaseAll()
		}
	}

	b := a.injector.ScreenBounds()
	coordScale := a.injector.CoordScale()
	elev := a.injectorElevated()
	sys := a.injectorSystem()
	inputReady, inputErr := a.inputState()
	ack := proto.HelloAckMsg{
		OK:           true,
		Version:      proto.ProtocolVersion,
		AppVersion:   version.String(),
		NodeID:       a.id.NodeID,
		Name:         slaveName,
		Hostname:     localHostname(),
		OS:           runtime.GOOS,
		ScreenWidth:  b.W,
		ScreenHeight: b.H,
		CoordScale:   coordScale,
		InputReady:   inputReady,
		Elevated:     elev,
		System:       sys,
		Capabilities: []string{proto.CapFileTransfer},
	}
	if resetErr != nil {
		ack.ErrorMessage = resetErr.Error()
	} else if !inputReady && inputErr != "" {
		ack.ErrorMessage = inputErr
	}

	var sess *tunnel.Session
	sess = tunnel.NewSession(tc, tunnel.Options{
		PingInterval: a.opts.PingInterval,
		PongTimeout:  a.opts.PongTimeout,
		SendPings:    false,
		OnEnter: func(msg proto.EnterMsg) {
			if !a.isInputReady() {
				a.logger.Printf("rejecting enter (seq=%d): input injector not ready", msg.Seq)
				go func(s *tunnel.Session, seq uint64) {
					if s != nil && !s.IsClosed() {
						_ = s.SendLeave(proto.LeaveMsg{Edge: "", Pos: 0.5, Seq: seq})
					}
				}(sess, msg.Seq)
				return
			}
			// Release any co-located Master focus BEFORE marking remoteControlled=true
			// so observers never see RemoteControlled while a previous /v1/focus local IPC is still in flight.
			a.notifyLocalMasterRelease()
			var prevSess *tunnel.Session
			var prevSeq uint64
			var prevMasterID string
			a.mu.Lock()
			if cur := a.sessions[trusted.NodeID]; cur == nil || cur.sess != sess {
				a.mu.Unlock()
				return
			}
			if a.remoteControlled && a.focusedSess != nil && a.focusedSess != sess {
				prevSess = a.focusedSess
				prevSeq = a.focusedEnterSeq
				prevMasterID = a.focusedMasterID
			}
			a.focusedSess = sess
			a.focusedMasterID = trusted.NodeID
			a.focusedEnterSeq = msg.Seq
			a.remoteControlled = true
			a.focusedSessPtr.Store(sess)
			a.mu.Unlock()
			if prevSess != nil {
				a.logger.Printf("focus preempted from master %s (seq=%d) -> %q (%s)", prevMasterID, prevSeq, trusted.Name, trusted.NodeID)
				if a.inputQ != nil {
					a.inputQ.ClearMoves()
					a.inputQ.EnqueueReleaseAll()
				} else {
					_ = a.injector.ReleaseAll()
				}
				go func(s *tunnel.Session, seq uint64) {
					if s != nil && !s.IsClosed() {
						_ = s.SendLeave(proto.LeaveMsg{Edge: "", Pos: 0.5, Seq: seq})
					}
				}(prevSess, prevSeq)
			}
			a.logger.Printf("enter master=%q edge=%s pos=%.2f leave=%v", trusted.Name, msg.Edge, msg.Pos, msg.LeaveEdges)
			leaveEdges := parseLeaveEdges(msg.LeaveEdges, msg.ReturnEdge)
			p := kvm.EnterParams{
				EntryEdge:    kvm.ParseEdge(msg.Edge),
				NormPos:      msg.Pos,
				LeaveEdges:   leaveEdges,
				SwapCmdCtrl:  msg.SwapCmdCtrl,
				KeyMap:       kvm.CompileKeyMap(msg.KeyMap),
				KeyMapMode:   kvm.KeyMapMode(msg.KeyMap),
				MouseScale:   msg.MouseScale,
				ScrollScale:  msg.ScrollScale,
				InvertScroll: msg.InvertScroll,
			}
			if a.inputQ != nil {
				a.inputQ.EnqueueEnter(p)
			} else {
				_ = a.injector.Enter(p)
			}
		},
		OnInputConfig: func(msg proto.InputConfigMsg) {
			if a.focusedSessPtr.Load() != sess {
				return
			}
			leaveEdges := parseLeaveEdges(msg.LeaveEdges, "")
			cfg := kvm.InjectorConfig{
				LeaveEdges:   leaveEdges,
				SwapCmdCtrl:  msg.SwapCmdCtrl,
				KeyMap:       kvm.CompileKeyMap(msg.KeyMap),
				KeyMapMode:   kvm.KeyMapMode(msg.KeyMap),
				MouseScale:   msg.MouseScale,
				ScrollScale:  msg.ScrollScale,
				InvertScroll: msg.InvertScroll,
			}
			if a.inputQ != nil {
				a.inputQ.EnqueueConfig(cfg)
			} else {
				_ = a.injector.UpdateConfig(cfg)
			}
		},
		OnInput: func(ev kvm.InputEvent) {
			if a.focusedSessPtr.Load() != sess {
				return
			}
			if a.inputQ != nil {
				a.inputQ.EnqueueInput(ev)
			} else {
				_ = a.injector.Inject(ev)
			}
		},
		OnReleaseAll: func() {
			a.mu.Lock()
			if a.focusedSess != sess {
				a.mu.Unlock()
				return
			}
			wasRemote := a.remoteControlled
			ms := a.sessions[trusted.NodeID]
			a.remoteControlled = false
			a.focusedSess = nil
			a.focusedMasterID = ""
			a.focusedEnterSeq = 0
			a.focusedSessPtr.Store(nil)
			a.mu.Unlock()
			if a.inputQ != nil {
				a.inputQ.EnqueueReleaseAll()
			} else {
				_ = a.injector.ReleaseAll()
			}
			// Sync Slave clipboard when returning to Master via hotkey or `dflink focus local`.
			if wasRemote && clipSync && ms != nil && !sess.IsClosed() && a.clipSyncInFlight.CompareAndSwap(false, true) {
				go func(target *masterSession) {
					defer a.clipSyncInFlight.Store(false)
					a.syncClipboardToMaster(target)
				}(ms)
			}
		},
		OnClipboard: func(text string) {
			if !clipSync {
				return
			}
			a.mu.Lock()
			if a.remoteControlled && a.focusedSess != nil && a.focusedSess != sess {
				a.mu.Unlock()
				return
			}
			if cur := a.sessions[trusted.NodeID]; cur != nil && cur.sess == sess {
				cur.lastSentSig = ""
				cur.lastSentPaths = nil
				cur.lastSentText = text
			}
			if text == a.lastClipText && len(a.lastClipPaths) == 0 {
				a.mu.Unlock()
				return
			}
			a.lastClipSig = ""
			a.lastClipPaths = nil
			a.lastClipText = text
			a.clipNote = ""
			a.mu.Unlock()
			// Write asynchronously so the tunnel read loop never blocks on clipboard I/O or helper RPC.
			a.enqueueClipboardWriteText(text)
		},
		OnCmdReset: func(msg proto.CmdResetMsg) proto.CmdResultMsg {
			a.logger.Printf("received CMD_RESET (hard=%v) from master %q", msg.Hard, trusted.Name)
			var prevSess *tunnel.Session
			var prevSeq uint64
			var prevMasterID string
			a.mu.Lock()
			if a.focusedSess != nil && a.focusedSess != sess {
				prevSess = a.focusedSess
				prevSeq = a.focusedEnterSeq
				prevMasterID = a.focusedMasterID
				a.focusedSess = nil
				a.focusedMasterID = ""
				a.focusedEnterSeq = 0
				a.remoteControlled = false
				a.focusedSessPtr.Store(nil)
			}
			a.mu.Unlock()
			if prevSess != nil {
				a.logger.Printf("preempting master %s (seq=%d) due to CMD_RESET from %q", prevMasterID, prevSeq, trusted.Name)
				go func(s *tunnel.Session, seq uint64) {
					if s != nil && !s.IsClosed() {
						_ = s.SendLeave(proto.LeaveMsg{Edge: "", Pos: 0.5, Seq: seq})
					}
				}(prevSess, prevSeq)
			}
			a.resetMu.Lock()
			var err error
			if a.inputQ != nil {
				err = a.inputQ.EnqueueReset(ctx)
			} else {
				err = a.injector.Reset(ctx)
			}
			a.resetMu.Unlock()
			a.mu.Lock()
			if err != nil {
				a.inputReady = false
				a.inputErr = err.Error()
			} else {
				a.inputReady = true
				a.inputErr = ""
			}
			ready := a.inputReady
			a.mu.Unlock()
			if err != nil {
				return proto.CmdResultMsg{OK: false, Message: err.Error(), InputReady: ready}
			}
			return proto.CmdResultMsg{OK: true, Message: "input injector reset", InputReady: ready}
		},
	})

	// Atomically register session keyed by master NodeID (only replacing a reconnect from the SAME master).
	ms := &masterSession{
		masterID: trusted.NodeID,
		name:     trusted.Name,
		sess:     sess,
		caps:     append([]string(nil), hello.Capabilities...),
	}
	var oldSess *tunnel.Session
	var wasOldFocused bool
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		sess.Close(errors.New("slave shutting down"))
		return
	}
	if old := a.sessions[trusted.NodeID]; old != nil {
		oldSess = old.sess
		if a.focusedSess == old.sess {
			wasOldFocused = true
			a.focusedSess = nil
			a.focusedMasterID = ""
			a.focusedEnterSeq = 0
			a.remoteControlled = false
			a.focusedSessPtr.Store(nil)
		}
	}
	a.sessions[trusted.NodeID] = ms
	a.mu.Unlock()

	if oldSess != nil {
		if wasOldFocused {
			if a.inputQ != nil {
				a.inputQ.ClearMoves()
				a.inputQ.EnqueueReleaseAll()
			} else {
				_ = a.injector.ReleaseAll()
			}
		}
		oldSess.Close(errors.New("replaced by reconnecting master session"))
	}

	if err := sess.WriteJSON(proto.FrameHelloAck, ack); err != nil {
		sess.Close(err)
	} else {
		_ = sess.SendScreenInfo(proto.ScreenInfoMsg{Width: b.W, Height: b.H, OS: runtime.GOOS, CoordScale: coordScale})
		a.logger.Printf("master %q (%s) connected from %s", trusted.Name, masterNodeID, tc.RemoteAddr())
		diagDone := make(chan struct{})
		dp, hasDP := a.injector.(kvm.DiagnosticsProvider)
		go func() {
			ticker := time.NewTicker(500 * time.Millisecond)
			defer ticker.Stop()
			lastReady := inputReady
			lastErr := ack.ErrorMessage
			lastClip := ""
			for {
				select {
				case <-diagDone:
					return
				case <-ctx.Done():
					return
				case <-ticker.C:
					curReady, curErr := a.inputState()
					if curErr == "" && hasDP {
						curErr = dp.LastInputError()
					}
					curClip := a.getClipNote()
					if curReady == lastReady && curErr == lastErr && curClip == lastClip {
						continue
					}
					if curErr != lastErr && curErr != "" {
						a.logger.Printf("input error: %s", curErr)
					}
					lastReady = curReady
					lastErr = curErr
					lastClip = curClip
					curB := a.injector.ScreenBounds()
					_ = sess.SendStatus(proto.StatusMsg{
						InputReady:   curReady,
						ScreenWidth:  curB.W,
						ScreenHeight: curB.H,
						Elevated:     elev,
						System:       sys,
						LastError:    curErr,
						ClipStatus:   curClip,
					})
				}
			}
		}()
		_ = sess.Run(ctx)
		close(diagDone)
	}

	a.mu.Lock()
	if cur := a.sessions[trusted.NodeID]; cur != nil && cur.sess == sess {
		delete(a.sessions, trusted.NodeID)
	}
	wasFocused := a.focusedSess == sess
	if wasFocused {
		a.focusedSess = nil
		a.focusedMasterID = ""
		a.focusedEnterSeq = 0
		a.remoteControlled = false
		a.focusedSessPtr.Store(nil)
	}
	a.mu.Unlock()
	if wasFocused {
		if a.inputQ != nil {
			a.inputQ.ClearMoves()
			a.inputQ.EnqueueReleaseAll()
		} else {
			_ = a.injector.ReleaseAll()
		}
	}
	a.logger.Printf("master %q disconnected: %v", trusted.Name, sess.Err())
}

func (a *Agent) ipcMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodGet) {
			return
		}
		ipc.WriteJSON(w, http.StatusOK, a.Status())
	})
	mux.HandleFunc("/v1/pair/start", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		var req struct {
			TTLSeconds int `json:"ttl_seconds"`
		}
		_ = ipc.ReadJSON(r, &req)
		ttl := 5 * time.Minute
		if req.TTLSeconds > 0 {
			ttl = time.Duration(req.TTLSeconds) * time.Second
		}
		ipc.WriteJSON(w, http.StatusOK, a.StartPairingWindow(ttl))
	})
	mux.HandleFunc("/v1/trust", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		var m config.TrustedMaster
		if err := ipc.ReadJSON(r, &m); err != nil {
			ipc.WriteError(w, http.StatusBadRequest, "invalid json body")
			return
		}
		pub, err := crypto.ParsePublicKeyBase64(m.PublicKey)
		if err != nil {
			ipc.WriteError(w, http.StatusBadRequest, "invalid public_key: "+err.Error())
			return
		}
		if m.NodeID == "" || m.NodeID != crypto.NodeIDFromPubKey(pub) {
			ipc.WriteError(w, http.StatusBadRequest, "node_id does not match public_key")
			return
		}
		if fpBytes, err := hex.DecodeString(strings.ToLower(m.Fingerprint)); err != nil || len(fpBytes) != 32 {
			ipc.WriteError(w, http.StatusBadRequest, "invalid SHA-256 fingerprint hex")
			return
		}
		m.Fingerprint = strings.ToLower(m.Fingerprint)
		if m.PairedAt == "" {
			m.PairedAt = time.Now().Format(time.RFC3339)
		}
		if err := a.TrustMaster(m); err != nil {
			ipc.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ipc.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/v1/yield", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		yielded := a.YieldRemoteFocus()
		ipc.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true, "yielded": yielded})
	})
	mux.HandleFunc("/v1/shutdown", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		ipc.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
		go func() {
			time.Sleep(50 * time.Millisecond)
			a.Close()
		}()
	})
	return mux
}

func parseLeaveEdges(edges []string, fallback string) []kvm.Edge {
	out := make([]kvm.Edge, 0, len(edges)+1)
	for _, s := range edges {
		if e := kvm.ParseEdge(s); e != kvm.EdgeNone {
			out = append(out, e)
		}
	}
	if len(out) == 0 && fallback != "" {
		if e := kvm.ParseEdge(fallback); e != kvm.EdgeNone {
			out = append(out, e)
		}
	}
	return out
}
