package master

import (
	"context"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"dflink/internal/config"
	"dflink/internal/crypto"
	"dflink/internal/discovery"
	"dflink/internal/ipc"
	"dflink/internal/kvm"
	"dflink/internal/proto"
)

// Options configures a standalone Master Daemon.
type Options struct {
	ConfigDir             string
	Capturer              kvm.Capturer
	Clipboard             kvm.Clipboard
	Headless              bool
	ExtraDiscoveryTargets []string
	DisableIPC            bool
	DisableAutoReconnect  bool
	PingInterval          time.Duration
	PongTimeout           time.Duration
	Logger                *log.Logger
}

// StatusSnapshot is returned by GET /v1/status on the Master IPC server.
type StatusSnapshot struct {
	NodeID       string       `json:"node_id"`
	Name         string       `json:"name"`
	Fingerprint  string       `json:"fingerprint"`
	ActiveFocus  string       `json:"active_focus"` // "local" or peer name
	CaptureReady bool         `json:"capture_ready"`
	CaptureError string       `json:"capture_error,omitempty"`
	Peers        []PeerStatus `json:"peers"`
}

// Daemon is the standalone Master KVM controller daemon.
type Daemon struct {
	configDir string
	opts      Options
	logger    *log.Logger
	id        *crypto.Identity

	mu           sync.Mutex
	cfg          *config.MasterConfig
	controllers  map[string]*peerController
	extraTargets []string
	baseCtx      context.Context
	cancel       context.CancelFunc

	router *Router
	ipcSrv *ipc.Server
}

// New initializes a standalone Master Daemon from configDir.
func New(opts Options) (*Daemon, error) {
	cfgDir, err := config.DefaultConfigDir(opts.ConfigDir)
	if err != nil {
		return nil, err
	}
	id, err := crypto.LoadOrCreateIdentity(cfgDir)
	if err != nil {
		return nil, err
	}
	cfg, err := config.LoadMasterConfig(cfgDir)
	if err != nil {
		return nil, err
	}
	logger := opts.Logger
	if logger == nil {
		logger = log.New(os.Stdout, "[dflink-master] ", log.LstdFlags)
	}
	cap := opts.Capturer
	if cap == nil && !opts.Headless {
		cap = kvm.NewCapturer()
	}
	clip := opts.Clipboard
	if clip == nil {
		clip = kvm.NewClipboard()
	}

	d := &Daemon{
		configDir:    cfgDir,
		opts:         opts,
		logger:       logger,
		id:           id,
		cfg:          cfg,
		controllers:  make(map[string]*peerController),
		extraTargets: append([]string(nil), opts.ExtraDiscoveryTargets...),
	}
	d.router = newRouter(d, cap, clip)
	return d, nil
}

// Identity returns the master's cryptographic identity.
func (d *Daemon) Identity() *crypto.Identity {
	return d.id
}

func (d *Daemon) lifecycleCtx() context.Context {
	d.mu.Lock()
	ctx := d.baseCtx
	d.mu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func (d *Daemon) extraDiscoveryTargets() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.extraTargets...)
}

func (d *Daemon) setExtraDiscoveryTargets(targets []string) {
	d.mu.Lock()
	d.extraTargets = append([]string(nil), targets...)
	d.mu.Unlock()
}

// Start launches local input capture, peer controllers, IPC server, and network/wake watcher.
func (d *Daemon) Start(ctx context.Context) error {
	baseCtx, cancel := context.WithCancel(ctx)
	d.mu.Lock()
	d.baseCtx = baseCtx
	d.cancel = cancel
	peers := append([]config.PeerRecord(nil), d.cfg.Peers...)
	ipcPort := d.cfg.IPCPort
	d.mu.Unlock()

	if !d.opts.DisableIPC {
		srv, err := ipc.NewServer(d.configDir, "master", ipcPort, d.ipcMux())
		if err != nil {
			cancel()
			return err
		}
		d.ipcSrv = srv
		srv.Start()
	}

	d.router.start(baseCtx)
	for _, p := range peers {
		pc := d.ensureController(p.NodeID)
		pc.startAutoLoop(baseCtx)
	}

	go d.watchNetworkAndWake(baseCtx)
	d.logger.Printf("started node_id=%s peers=%d", d.id.NodeID, len(peers))
	return nil
}

// Run starts the daemon and blocks until ctx is cancelled.
func (d *Daemon) Run(ctx context.Context) error {
	if err := d.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	d.Close()
	return nil
}

// Close shuts down peer loops, input capture, and IPC server.
func (d *Daemon) Close() {
	d.mu.Lock()
	cancel := d.cancel
	d.cancel = nil
	pcs := make([]*peerController, 0, len(d.controllers))
	for _, pc := range d.controllers {
		pcs = append(pcs, pc)
	}
	d.controllers = make(map[string]*peerController)
	d.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if d.router != nil {
		d.router.stop()
	}
	if d.ipcSrv != nil {
		_ = d.ipcSrv.Close()
	}
	for _, pc := range pcs {
		pc.stop()
	}
}

// Status returns a snapshot of the master daemon and all paired peers.
func (d *Daemon) Status() StatusSnapshot {
	d.mu.Lock()
	name := d.cfg.Name
	peers := append([]config.PeerRecord(nil), d.cfg.Peers...)
	d.mu.Unlock()

	pStatuses := make([]PeerStatus, 0, len(peers))
	for _, p := range peers {
		pc := d.ensureController(p.NodeID)
		pStatuses = append(pStatuses, pc.status())
	}
	activeID, capReady, capErr := d.router.activeFocus()
	focusLabel := "local"
	if activeID != "" {
		if p, ok := d.getPeerCopy(activeID); ok {
			focusLabel = p.Name
		} else {
			focusLabel = activeID
		}
	}
	return StatusSnapshot{
		NodeID:       d.id.NodeID,
		Name:         name,
		Fingerprint:  d.id.Fingerprint,
		ActiveFocus:  focusLabel,
		CaptureReady: capReady,
		CaptureError: capErr,
		Peers:        pStatuses,
	}
}

// FocusPeer switches KVM focus to peerKey (or "local").
func (d *Daemon) FocusPeer(target string) error {
	if strings.EqualFold(strings.TrimSpace(target), "local") || strings.TrimSpace(target) == "" {
		return d.router.FocusLocal()
	}
	return d.router.FocusPeer(target)
}

// ConnectDirect is the explicit IP fallback path: dials addr directly, auto-identifies
// the paired slave via its pinned TLS cert fingerprint (unless peerKey narrows it),
// updates LastIP, and attaches the tunnel.
func (d *Daemon) ConnectDirect(dialCtx context.Context, addr string, peerKey string, hardReset bool) (PeerStatus, error) {
	d.mu.Lock()
	defaultPort := d.cfg.ControlPort
	peers := append([]config.PeerRecord(nil), d.cfg.Peers...)
	d.mu.Unlock()

	if len(peers) == 0 {
		return PeerStatus{}, errors.New("no paired peers configured; pair first with `dflink pair <token>`")
	}

	allowed := make(map[string]struct{})
	if peerKey != "" {
		p, err := d.findPeer(peerKey)
		if err != nil {
			return PeerStatus{}, err
		}
		if p.ControlPort > 0 {
			defaultPort = p.ControlPort
		}
		allowed[strings.ToLower(p.Fingerprint)] = struct{}{}
	} else {
		for _, p := range peers {
			allowed[strings.ToLower(p.Fingerprint)] = struct{}{}
		}
	}

	target := normalizeAddr(addr, defaultPort)
	if target == "" {
		return PeerStatus{}, errors.New("empty address")
	}

	dctx, dcancel := context.WithTimeout(dialCtx, 4*time.Second)
	defer dcancel()
	dialer := &net.Dialer{}
	raw, err := dialer.DialContext(dctx, "tcp", target)
	if err != nil {
		return PeerStatus{}, fmt.Errorf("dial %s: %w", target, err)
	}
	crypto.SetTCPNoDelay(raw)

	tc := tls.Client(raw, crypto.MasterTLSConfig(d.id, allowed))
	hctx, hcancel := context.WithTimeout(dialCtx, 5*time.Second)
	err = tc.HandshakeContext(hctx)
	hcancel()
	if err != nil {
		_ = tc.Close()
		return PeerStatus{}, fmt.Errorf("tls verify %s failed: %w", target, err)
	}

	_, _, fp, err := crypto.PeerCertInfo(tc)
	if err != nil {
		_ = tc.Close()
		return PeerStatus{}, err
	}

	d.mu.Lock()
	idx, ok := d.cfg.FindPeerByFingerprint(fp)
	var peer config.PeerRecord
	if ok {
		peer = d.cfg.Peers[idx]
	}
	d.mu.Unlock()
	if !ok {
		_ = tc.Close()
		return PeerStatus{}, fmt.Errorf("connected peer fingerprint %s not in paired records", fp)
	}

	pc := d.ensureController(peer.NodeID)
	pc.connectMu.Lock()
	defer pc.connectMu.Unlock()
	pc.manualPause.Store(false)
	return pc.attachHandshakedConn(dialCtx, tc, target, peer, hardReset, "direct:ip", false)
}

// Reconnect runs the L0 -> L1 -> L2 -> (optional L3) recovery ladder.
// When peerKey is empty and !opts.HardReset, already-connected peers are left undisturbed.
func (d *Daemon) Reconnect(dialCtx context.Context, peerKey string, opts ReconnectOptions) ([]PeerStatus, error) {
	if peerKey != "" {
		peer, err := d.findPeer(peerKey)
		if err != nil {
			return nil, err
		}
		pc := d.ensureController(peer.NodeID)
		st, err := pc.reconnect(dialCtx, opts, false)
		return []PeerStatus{st}, err
	}

	d.mu.Lock()
	peers := append([]config.PeerRecord(nil), d.cfg.Peers...)
	d.mu.Unlock()
	if len(peers) == 0 {
		return nil, errors.New("no paired peers configured")
	}

	out := make([]PeerStatus, 0, len(peers))
	var toConnect []config.PeerRecord
	for _, p := range peers {
		if !p.Enabled {
			continue
		}
		pc := d.ensureController(p.NodeID)
		if !opts.HardReset && pc.isConnected() {
			out = append(out, pc.status())
			continue
		}
		toConnect = append(toConnect, p)
	}

	var mu sync.Mutex
	var errs []string
	var wg sync.WaitGroup
	for _, p := range toConnect {
		wg.Add(1)
		go func(rec config.PeerRecord) {
			defer wg.Done()
			pc := d.ensureController(rec.NodeID)
			st, err := pc.reconnect(dialCtx, opts, false)
			mu.Lock()
			out = append(out, st)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", rec.Name, err))
			}
			mu.Unlock()
		}(p)
	}
	wg.Wait()
	if len(errs) > 0 {
		return out, errors.New(strings.Join(errs, "; "))
	}
	return out, nil
}

// Disconnect pauses auto-reconnect and closes the tunnel for peerKey (or all peers if empty).
func (d *Daemon) Disconnect(peerKey string) error {
	if peerKey != "" {
		peer, err := d.findPeer(peerKey)
		if err != nil {
			return err
		}
		pc := d.ensureController(peer.NodeID)
		pc.manualPause.Store(true)
		pc.disconnect(errors.New("manual disconnect"))
		return nil
	}
	d.mu.Lock()
	pcs := make([]*peerController, 0, len(d.controllers))
	for _, pc := range d.controllers {
		pcs = append(pcs, pc)
	}
	d.mu.Unlock()
	for _, pc := range pcs {
		pc.manualPause.Store(true)
		pc.disconnect(errors.New("manual disconnect"))
	}
	return nil
}

// Reset sends a remote CMD_RESET to peerKey's slave agent.
func (d *Daemon) Reset(ctx context.Context, peerKey string, hard bool) (proto.CmdResultMsg, error) {
	peer, err := d.findPeer(peerKey)
	if err != nil {
		return proto.CmdResultMsg{}, err
	}
	pc := d.ensureController(peer.NodeID)
	return pc.reset(ctx, hard)
}

func validPosition(pos string) bool {
	switch strings.ToLower(strings.TrimSpace(pos)) {
	case "left", "right", "up", "down":
		return true
	default:
		return false
	}
}

// Pair discovers a slave (or dials explicit addr), performs the KDF-stretched EKM-bound
// HMAC pairing handshake, saves the PeerRecord, connects once, then starts auto-reconnect.
func (d *Daemon) Pair(dialCtx context.Context, token, addr, position, nameOverride string, swapCmdCtrl bool) (*config.PeerRecord, error) {
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("pairing token is required")
	}
	if position == "" {
		position = "right"
	}
	if !validPosition(position) {
		return nil, fmt.Errorf("invalid position %q (expected left|right|up|down)", position)
	}

	var candidates []string
	var discHostname string
	if addr != "" {
		d.mu.Lock()
		defaultPort := d.cfg.ControlPort
		d.mu.Unlock()
		candidates = []string{normalizeAddr(addr, defaultPort)}
	} else {
		opts := discovery.DiscoverOptions{
			DiscoveryPort:    d.discoveryPort(),
			Timeout:          2 * time.Second,
			ExtraTargets:     d.extraDiscoveryTargets(),
			SkipLANBroadcast: false,
		}
		found, err := discovery.DiscoverPairingSlaves(dialCtx, token, opts)
		if err != nil {
			return nil, fmt.Errorf("pairing discovery failed: %w", err)
		}
		if len(found) == 0 {
			return nil, errors.New("no slave in pairing mode found on LAN (try passing --addr <slave-ip>)")
		}
		best := found[0]
		discHostname = best.Hostname
		port := best.ControlPort
		if port <= 0 {
			port = config.DefaultControlPort
		}
		for _, ip := range best.CandidateIPs() {
			candidates = append(candidates, net.JoinHostPort(ip, fmt.Sprintf("%d", port)))
		}
	}

	var tc *tls.Conn
	var target string
	var lastErr error
	for _, cand := range candidates {
		dctx, dcancel := context.WithTimeout(dialCtx, 4*time.Second)
		dialer := &net.Dialer{}
		raw, err := dialer.DialContext(dctx, "tcp", cand)
		dcancel()
		if err != nil {
			lastErr = fmt.Errorf("dial pairing slave %s: %w", cand, err)
			continue
		}
		crypto.SetTCPNoDelay(raw)
		c := tls.Client(raw, crypto.MasterTLSConfig(d.id, nil))
		hctx, hcancel := context.WithTimeout(dialCtx, 5*time.Second)
		err = c.HandshakeContext(hctx)
		hcancel()
		if err != nil {
			_ = c.Close()
			lastErr = fmt.Errorf("pairing tls handshake %s failed: %w", cand, err)
			continue
		}
		tc = c
		target = cand
		break
	}
	if tc == nil {
		if lastErr == nil {
			lastErr = errors.New("no reachable pairing address")
		}
		return nil, lastErr
	}

	slavePub, slaveNodeID, slaveFP, err := crypto.PeerCertInfo(tc)
	if err != nil {
		_ = tc.Close()
		return nil, err
	}
	ekm, err := crypto.ExportPairChannelBinding(tc)
	if err != nil {
		_ = tc.Close()
		return nil, err
	}

	_ = tc.SetDeadline(time.Now().Add(6 * time.Second))
	masterMAC := crypto.ComputePairMAC(token, "master", ekm, d.id.Fingerprint, slaveFP)
	err = proto.WriteJSON(tc, proto.FramePairReq, proto.PairReqMsg{
		MasterNodeID: d.id.NodeID,
		MasterName:   d.masterName(),
		MAC:          hex.EncodeToString(masterMAC),
	})
	if err != nil {
		_ = tc.Close()
		return nil, err
	}
	typ, payload, err := proto.ReadFrameLimit(tc, 64<<10)
	remoteAddr := tc.RemoteAddr().String()
	_ = tc.Close()
	if err != nil || typ != proto.FramePairAck {
		return nil, fmt.Errorf("pairing response failed: typ=%v err=%v", typ, err)
	}
	var ack proto.PairAckMsg
	if err := proto.UnmarshalJSON(payload, &ack); err != nil {
		return nil, err
	}
	if !ack.OK {
		return nil, fmt.Errorf("slave rejected pairing: %s", ack.Error)
	}
	wantSlaveMAC := crypto.ComputePairMAC(token, "slave", ekm, d.id.Fingerprint, slaveFP)
	gotSlaveMAC, err := hex.DecodeString(strings.TrimSpace(ack.MAC))
	if err != nil || !crypto.EqualMAC(wantSlaveMAC, gotSlaveMAC) {
		return nil, errors.New("slave pairing verification MAC mismatch")
	}

	host, portStr, _ := net.SplitHostPort(target)
	if net.ParseIP(host) == nil {
		if rHost, _, rerr := net.SplitHostPort(remoteAddr); rerr == nil && net.ParseIP(rHost) != nil {
			host = rHost
		}
	}
	port := ack.ControlPort
	if port <= 0 {
		_, _ = fmt.Sscanf(portStr, "%d", &port)
	}
	if port <= 0 {
		port = config.DefaultControlPort
	}
	name := ack.SlaveName
	if nameOverride != "" {
		name = nameOverride
	}
	if name == "" {
		name = slaveNodeID
	}
	hostname := ack.Hostname
	if hostname == "" {
		hostname = discHostname
	}

	rec := config.PeerRecord{
		NodeID:      slaveNodeID,
		Name:        name,
		Hostname:    hostname,
		Fingerprint: slaveFP,
		PublicKey:   slavePub,
		Position:    strings.ToLower(position),
		SwapCmdCtrl: swapCmdCtrl,
		LastIP:      host,
		ControlPort: port,
		Enabled:     true,
		LastSeen:    time.Now().Format(time.RFC3339),
	}

	d.mu.Lock()
	d.cfg.UpsertPeer(rec)
	if idx, ok := d.cfg.FindPeerByFingerprint(slaveFP); ok {
		rec = d.cfg.Peers[idx] // reflect any duplicate-name disambiguation
	}
	saveErr := config.SaveMasterConfig(d.configDir, d.cfg)
	baseCtx := d.baseCtx
	d.mu.Unlock()
	if saveErr != nil {
		return nil, saveErr
	}

	// Connect synchronously BEFORE starting autoLoop to avoid double-dial races.
	pc := d.ensureController(rec.NodeID)
	_, _ = pc.dialAndAttach(dialCtx, target, rec, false, "pair:initial", 2*time.Second)
	if baseCtx != nil {
		pc.startAutoLoop(baseCtx)
	}
	return &rec, nil
}

// SetLayout updates a peer's screen position and optional Cmd/Ctrl swap flag.
func (d *Daemon) SetLayout(peerKey, position string, swapCmdCtrl *bool) error {
	if !validPosition(position) {
		return fmt.Errorf("invalid position %q (expected left|right|up|down)", position)
	}
	pos := strings.ToLower(strings.TrimSpace(position))
	d.mu.Lock()
	defer d.mu.Unlock()
	idx, ok := d.cfg.FindPeerByNameOrID(peerKey)
	if !ok {
		return fmt.Errorf("peer %q not found", peerKey)
	}
	d.cfg.Peers[idx].Position = pos
	if swapCmdCtrl != nil {
		d.cfg.Peers[idx].SwapCmdCtrl = *swapCmdCtrl
	}
	return config.SaveMasterConfig(d.configDir, d.cfg)
}

// AddPeer adds or updates a peer offline and starts its auto-reconnect loop.
func (d *Daemon) AddPeer(p config.PeerRecord) error {
	d.mu.Lock()
	d.cfg.UpsertPeer(p)
	err := config.SaveMasterConfig(d.configDir, d.cfg)
	baseCtx := d.baseCtx
	d.mu.Unlock()
	if err != nil {
		return err
	}
	pc := d.ensureController(p.NodeID)
	if baseCtx != nil {
		pc.startAutoLoop(baseCtx)
		pc.wake()
	}
	return nil
}

// RemovePeer disconnects, stops the controller, and deletes a peer from master.json atomically.
func (d *Daemon) RemovePeer(key string) error {
	d.mu.Lock()
	idx, ok := d.cfg.FindPeerByNameOrID(key)
	if !ok {
		d.mu.Unlock()
		return fmt.Errorf("peer %q not found", key)
	}
	nodeID := d.cfg.Peers[idx].NodeID
	d.cfg.Peers = append(d.cfg.Peers[:idx], d.cfg.Peers[idx+1:]...)
	pc := d.controllers[nodeID]
	delete(d.controllers, nodeID)
	err := config.SaveMasterConfig(d.configDir, d.cfg)
	d.mu.Unlock()

	if pc != nil {
		pc.stop()
	}
	return err
}

func (d *Daemon) ensureController(nodeID string) *peerController {
	d.mu.Lock()
	defer d.mu.Unlock()
	if pc, ok := d.controllers[nodeID]; ok {
		return pc
	}
	pc := newPeerController(d, nodeID)
	d.controllers[nodeID] = pc
	return pc
}

func (d *Daemon) getController(nodeID string) *peerController {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.controllers[nodeID]
}

func (d *Daemon) getPeerCopy(nodeID string) (config.PeerRecord, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, p := range d.cfg.Peers {
		if p.NodeID == nodeID {
			return p, true
		}
	}
	return config.PeerRecord{}, false
}

func (d *Daemon) findPeer(key string) (config.PeerRecord, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	idx, ok := d.cfg.FindPeerByNameOrID(key)
	if !ok {
		return config.PeerRecord{}, fmt.Errorf("peer %q not found", key)
	}
	return d.cfg.Peers[idx], nil
}

func (d *Daemon) findConnectedPeerByPosition(edge kvm.Edge) (config.PeerRecord, bool) {
	d.mu.Lock()
	peers := append([]config.PeerRecord(nil), d.cfg.Peers...)
	d.mu.Unlock()
	for _, p := range peers {
		if !p.Enabled || kvm.ParseEdge(p.Position) != edge {
			continue
		}
		if pc := d.getController(p.NodeID); pc != nil && pc.isConnected() {
			return p, true
		}
	}
	return config.PeerRecord{}, false
}

func (d *Daemon) updatePeerEndpoint(nodeID, ip string, port int, hostname string, enableIfDisabled bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.cfg.Peers {
		if d.cfg.Peers[i].NodeID == nodeID {
			if ip != "" && net.ParseIP(ip) != nil {
				d.cfg.Peers[i].LastIP = ip
			}
			if port > 0 {
				d.cfg.Peers[i].ControlPort = port
			}
			if hostname != "" {
				d.cfg.Peers[i].Hostname = hostname
			}
			if enableIfDisabled {
				d.cfg.Peers[i].Enabled = true
			}
			d.cfg.Peers[i].LastSeen = time.Now().Format(time.RFC3339)
			_ = config.SaveMasterConfig(d.configDir, d.cfg)
			return
		}
	}
}

func (d *Daemon) autoReconnectEnabled() bool {
	if d.opts.DisableAutoReconnect {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg.AutoReconnect
}

func (d *Daemon) clipboardSyncEnabled() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg.ClipboardSync
}

func (d *Daemon) masterName() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg.Name
}

func (d *Daemon) discoveryPort() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cfg.DiscoveryPort
}

func (d *Daemon) watchNetworkAndWake(ctx context.Context) {
	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	lastIPs := strings.Join(sortedLocalIPs(), ",")
	// Strip monotonic clock reading so wall-clock jump detects OS suspend on Linux/macOS too.
	lastWall := time.Now().Round(0)

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			curIPs := strings.Join(sortedLocalIPs(), ",")
			wakeAll := false
			if curIPs != lastIPs {
				d.logger.Printf("network change detected (%s -> %s), waking peer reconnect loops", lastIPs, curIPs)
				lastIPs = curIPs
				wakeAll = true
			}
			wallNow := now.Round(0)
			if wallNow.Sub(lastWall) > 10*time.Second {
				d.logger.Printf("system resume detected (jump=%s), waking peer reconnect loops", wallNow.Sub(lastWall).Truncate(time.Second))
				wakeAll = true
			}
			lastWall = wallNow
			if wakeAll {
				d.mu.Lock()
				pcs := make([]*peerController, 0, len(d.controllers))
				for _, pc := range d.controllers {
					pcs = append(pcs, pc)
				}
				d.mu.Unlock()
				for _, pc := range pcs {
					pc.wake()
				}
			}
		}
	}
}

func sortedLocalIPs() []string {
	ips := discovery.LocalIPv4Strings()
	sort.Strings(ips)
	return ips
}

func (d *Daemon) ipcMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodGet) {
			return
		}
		ipc.WriteJSON(w, http.StatusOK, d.Status())
	})
	mux.HandleFunc("/v1/connect", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		var req struct {
			Addr      string `json:"addr"`
			Peer      string `json:"peer"`
			HardReset bool   `json:"hard_reset"`
		}
		if err := ipc.ReadJSON(r, &req); err != nil || req.Addr == "" {
			ipc.WriteError(w, http.StatusBadRequest, "addr is required")
			return
		}
		st, err := d.ConnectDirect(r.Context(), req.Addr, req.Peer, req.HardReset)
		if err != nil {
			ipc.WriteError(w, http.StatusBadGateway, err.Error())
			return
		}
		ipc.WriteJSON(w, http.StatusOK, st)
	})
	mux.HandleFunc("/v1/reconnect", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		var req struct {
			Peer      string `json:"peer"`
			Scan      bool   `json:"scan"`
			HardReset bool   `json:"hard_reset"`
		}
		_ = ipc.ReadJSON(r, &req)
		res, err := d.Reconnect(r.Context(), req.Peer, ReconnectOptions{ScanSubnet: req.Scan, HardReset: req.HardReset})
		if err != nil {
			ipc.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error(), "peers": res})
			return
		}
		ipc.WriteJSON(w, http.StatusOK, map[string]any{"peers": res})
	})
	mux.HandleFunc("/v1/disconnect", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		var req struct {
			Peer string `json:"peer"`
		}
		_ = ipc.ReadJSON(r, &req)
		if err := d.Disconnect(req.Peer); err != nil {
			ipc.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		ipc.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/v1/reset", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		var req struct {
			Peer string `json:"peer"`
			Hard bool   `json:"hard"`
		}
		if err := ipc.ReadJSON(r, &req); err != nil || req.Peer == "" {
			ipc.WriteError(w, http.StatusBadRequest, "peer is required")
			return
		}
		res, err := d.Reset(r.Context(), req.Peer, req.Hard)
		if err != nil {
			ipc.WriteError(w, http.StatusBadGateway, err.Error())
			return
		}
		ipc.WriteJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("/v1/focus", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		var req struct {
			Target string `json:"target"`
		}
		_ = ipc.ReadJSON(r, &req)
		if err := d.FocusPeer(req.Target); err != nil {
			ipc.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		ipc.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "active_focus": d.Status().ActiveFocus})
	})
	mux.HandleFunc("/v1/pair", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		var req struct {
			Token       string `json:"token"`
			Addr        string `json:"addr"`
			Position    string `json:"position"`
			Name        string `json:"name"`
			SwapCmdCtrl bool   `json:"swap_cmd_ctrl"`
		}
		if err := ipc.ReadJSON(r, &req); err != nil || req.Token == "" {
			ipc.WriteError(w, http.StatusBadRequest, "token is required")
			return
		}
		rec, err := d.Pair(r.Context(), req.Token, req.Addr, req.Position, req.Name, req.SwapCmdCtrl)
		if err != nil {
			ipc.WriteError(w, http.StatusBadGateway, err.Error())
			return
		}
		ipc.WriteJSON(w, http.StatusOK, rec)
	})
	mux.HandleFunc("/v1/discover", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		var req struct {
			TimeoutMs int `json:"timeout_ms"`
		}
		_ = ipc.ReadJSON(r, &req)
		timeout := 1500 * time.Millisecond
		if req.TimeoutMs > 0 {
			timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		}
		d.mu.Lock()
		peers := append([]config.PeerRecord(nil), d.cfg.Peers...)
		d.mu.Unlock()
		found, err := discovery.DiscoverPeer(r.Context(), d.id, peers, "", discovery.DiscoverOptions{
			DiscoveryPort: d.discoveryPort(),
			Timeout:       timeout,
			ExtraTargets:  d.extraDiscoveryTargets(),
		})
		if err != nil {
			ipc.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ipc.WriteJSON(w, http.StatusOK, found)
	})
	mux.HandleFunc("/v1/layout", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		var req struct {
			Peer        string `json:"peer"`
			Position    string `json:"position"`
			SwapCmdCtrl *bool  `json:"swap_cmd_ctrl"`
		}
		if err := ipc.ReadJSON(r, &req); err != nil || req.Peer == "" || req.Position == "" {
			ipc.WriteError(w, http.StatusBadRequest, "peer and position are required")
			return
		}
		if err := d.SetLayout(req.Peer, req.Position, req.SwapCmdCtrl); err != nil {
			ipc.WriteError(w, http.StatusBadRequest, err.Error())
			return
		}
		ipc.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/v1/peer/add", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		var p config.PeerRecord
		if err := ipc.ReadJSON(r, &p); err != nil {
			ipc.WriteError(w, http.StatusBadRequest, "invalid json body")
			return
		}
		pub, err := crypto.ParsePublicKeyBase64(p.PublicKey)
		if err != nil {
			ipc.WriteError(w, http.StatusBadRequest, "invalid public_key: "+err.Error())
			return
		}
		if p.NodeID == "" || p.NodeID != crypto.NodeIDFromPubKey(pub) {
			ipc.WriteError(w, http.StatusBadRequest, "node_id does not match public_key")
			return
		}
		if fpBytes, err := hex.DecodeString(strings.ToLower(p.Fingerprint)); err != nil || len(fpBytes) != 32 {
			ipc.WriteError(w, http.StatusBadRequest, "invalid SHA-256 fingerprint hex")
			return
		}
		if p.Position == "" {
			p.Position = "right"
		}
		if !validPosition(p.Position) {
			ipc.WriteError(w, http.StatusBadRequest, "invalid position")
			return
		}
		p.Fingerprint = strings.ToLower(p.Fingerprint)
		p.Enabled = true
		if err := d.AddPeer(p); err != nil {
			ipc.WriteError(w, http.StatusInternalServerError, err.Error())
			return
		}
		ipc.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("/v1/peer/remove", func(w http.ResponseWriter, r *http.Request) {
		if !ipc.RequireMethod(w, r, http.MethodPost) {
			return
		}
		var req struct {
			Peer string `json:"peer"`
		}
		if err := ipc.ReadJSON(r, &req); err != nil || req.Peer == "" {
			ipc.WriteError(w, http.StatusBadRequest, "peer is required")
			return
		}
		if err := d.RemovePeer(req.Peer); err != nil {
			ipc.WriteError(w, http.StatusNotFound, err.Error())
			return
		}
		ipc.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	return mux
}
