package master

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"dflink/internal/config"
	"dflink/internal/crypto"
	"dflink/internal/discovery"
	"dflink/internal/kvm"
	"dflink/internal/proto"
	"dflink/internal/tunnel"
)

// PeerStatus describes the live status of a paired slave peer.
type PeerStatus struct {
	NodeID         string            `json:"node_id"`
	Name           string            `json:"name"`
	OS             string            `json:"os,omitempty"`
	Version        string            `json:"version,omitempty"`
	Position       string            `json:"position"`
	PosX           int               `json:"pos_x"`
	PosY           int               `json:"pos_y"`
	SwapCmdCtrl    bool              `json:"swap_cmd_ctrl,omitempty"`
	KeyMap         map[string]string `json:"key_map,omitempty"`
	CoordScale     float64           `json:"coord_scale,omitempty"`
	MouseScale     float64           `json:"mouse_scale,omitempty"`
	EffectiveScale float64           `json:"effective_scale,omitempty"`
	ScrollScale    float64           `json:"scroll_scale,omitempty"`
	InvertScroll   bool              `json:"invert_scroll,omitempty"`
	Fingerprint    string            `json:"fingerprint"`
	LastIP         string            `json:"last_ip"`
	ControlPort    int               `json:"control_port"`
	Hostname       string            `json:"hostname,omitempty"`
	Enabled        bool              `json:"enabled"`
	State          string            `json:"state"` // connected | connecting | disconnected
	ConnectedAddr  string            `json:"connected_addr,omitempty"`
	RTTMs          int64             `json:"rtt_ms"`
	ScreenWidth    int               `json:"screen_width,omitempty"`
	ScreenHeight   int               `json:"screen_height,omitempty"`
	InputReady     bool              `json:"input_ready"`
	Elevated       *bool             `json:"elevated,omitempty"`
	System         *bool             `json:"system,omitempty"`
	RecoveryTier   string            `json:"recovery_tier,omitempty"`
	LastError      string            `json:"last_error,omitempty"`
	ClipStatus     string            `json:"clip_status,omitempty"`
	LastSeen       string            `json:"last_seen,omitempty"`
}

// ReconnectOptions controls recovery ladder behavior.
type ReconnectOptions struct {
	ScanSubnet bool
	HardReset  bool
}

type peerController struct {
	daemon *Daemon
	nodeID string

	connectMu     sync.Mutex // serializes connect/attach attempts per peer
	mu            sync.Mutex
	state         string
	connectedAddr string
	recoveryTier  string
	lastError     string
	clipStatus    string
	osName        string
	appVersion    string
	screenW       int
	screenH       int
	coordScale    float64
	inputReady    bool
	elevated      *bool
	system        *bool
	capabilities  []string
	sess          *tunnel.Session
	manualPause   atomic.Bool

	wakeCh    chan struct{}
	stopCh    chan struct{}
	stopOnce  sync.Once
	loopStart sync.Once
}

func newPeerController(d *Daemon, nodeID string) *peerController {
	return &peerController{
		daemon: d,
		nodeID: nodeID,
		state:  "disconnected",
		wakeCh: make(chan struct{}, 1),
		stopCh: make(chan struct{}),
	}
}

func (pc *peerController) startAutoLoop(ctx context.Context) {
	pc.loopStart.Do(func() {
		go pc.autoLoop(ctx)
	})
}

func (pc *peerController) stop() {
	pc.stopOnce.Do(func() {
		close(pc.stopCh)
	})
	pc.disconnect(errors.New("peer removed"))
}

func (pc *peerController) wake() {
	select {
	case pc.wakeCh <- struct{}{}:
	default:
	}
}

func (pc *peerController) activeSession() *tunnel.Session {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.sess
}

func (pc *peerController) isConnected() bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.sess != nil && !pc.sess.IsClosed()
}

func (pc *peerController) isInputReady() bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.sess != nil && !pc.sess.IsClosed() && pc.inputReady
}

func (pc *peerController) lastErrorString() string {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return pc.lastError
}

func (pc *peerController) supportsFileTransfer() bool {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	return proto.HasCapability(pc.capabilities, proto.CapFileTransfer)
}

func (pc *peerController) dialFileStream(ctx context.Context) (*tls.Conn, error) {
	peer, ok := pc.daemon.getPeerCopy(pc.nodeID)
	if !ok {
		return nil, fmt.Errorf("unknown peer %s", pc.nodeID)
	}
	pc.mu.Lock()
	addr := pc.connectedAddr
	pc.mu.Unlock()
	if addr == "" && peer.LastIP != "" {
		addr = net.JoinHostPort(peer.LastIP, strconv.Itoa(peer.ControlPort))
	}
	if addr == "" {
		return nil, fmt.Errorf("no reachable address for peer %s", peer.Name)
	}
	dctx, dcancel := context.WithTimeout(ctx, 4*time.Second)
	defer dcancel()
	dialer := &net.Dialer{}
	raw, err := dialer.DialContext(dctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial file stream %s: %w", addr, err)
	}
	crypto.SetTCPNoDelay(raw)
	allowed := map[string]struct{}{strings.ToLower(peer.Fingerprint): {}}
	tc := tls.Client(raw, crypto.MasterTLSConfig(pc.daemon.id, allowed))
	hctx, hcancel := context.WithTimeout(ctx, 5*time.Second)
	err = tc.HandshakeContext(hctx)
	hcancel()
	if err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("file stream tls handshake %s: %w", addr, err)
	}
	return tc, nil
}

func (pc *peerController) sendInput(ev kvm.InputEvent) error {
	sess := pc.activeSession()
	if sess == nil || sess.IsClosed() {
		return errors.New("peer not connected")
	}
	return sess.SendInput(ev)
}

func (pc *peerController) autoLoop(ctx context.Context) {
	backoffs := []time.Duration{1 * time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 15 * time.Second}
	attempt := 0
	pc.wake()

	for {
		select {
		case <-ctx.Done():
			return
		case <-pc.stopCh:
			return
		case <-pc.wakeCh:
			attempt = 0
		}

		for {
			if ctx.Err() != nil {
				return
			}
			select {
			case <-pc.stopCh:
				return
			default:
			}

			peer, ok := pc.daemon.getPeerCopy(pc.nodeID)
			if !ok || !peer.Enabled || !pc.daemon.autoReconnectEnabled() || pc.manualPause.Load() {
				break
			}
			if pc.isConnected() {
				break
			}

			_, err := pc.reconnect(ctx, ReconnectOptions{}, true)
			if err == nil {
				attempt = 0
				break
			}

			delay := backoffs[attempt]
			if attempt < len(backoffs)-1 {
				attempt++
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-pc.stopCh:
				timer.Stop()
				return
			case <-pc.wakeCh:
				timer.Stop()
				attempt = 0
			case <-timer.C:
			}
		}
	}
}

func (pc *peerController) disconnect(reason error) {
	pc.mu.Lock()
	sess := pc.sess
	pc.sess = nil
	pc.state = "disconnected"
	pc.connectedAddr = ""
	pc.inputReady = false
	pc.mu.Unlock()
	if sess != nil {
		sess.Close(reason)
	}
	pc.daemon.router.onPeerDisconnected(pc.nodeID)
}

func (pc *peerController) effectiveMouseScale(peer config.PeerRecord) float64 {
	masterScale := pc.daemon.masterCoordScale()
	if masterScale <= 0 {
		masterScale = 1.0
	}
	pc.mu.Lock()
	slaveScale := pc.coordScale
	pc.mu.Unlock()
	if slaveScale <= 0 {
		slaveScale = 1.0
	}
	auto := kvm.NormalizeScale(slaveScale / masterScale)
	mult := peer.MouseScale
	if mult <= 0 {
		mult = 1.0
	}
	return kvm.NormalizeScale(auto * mult)
}

func (pc *peerController) status() PeerStatus {
	peer, _ := pc.daemon.getPeerCopy(pc.nodeID)
	px, py := peer.Coord()
	eff := pc.effectiveMouseScale(peer)
	pc.mu.Lock()
	defer pc.mu.Unlock()
	rttMs := int64(0)
	if pc.sess != nil && !pc.sess.IsClosed() {
		rttMs = pc.sess.LastRTT().Milliseconds()
	}
	cs := pc.coordScale
	if cs <= 0 {
		cs = 1.0
	}
	return PeerStatus{
		NodeID:         peer.NodeID,
		Name:           peer.Name,
		OS:             pc.osName,
		Version:        pc.appVersion,
		Position:       config.FormatCoord(px, py),
		PosX:           px,
		PosY:           py,
		SwapCmdCtrl:    peer.SwapCmdCtrl,
		KeyMap:         kvm.CloneKeyMapNames(peer.KeyMap),
		CoordScale:     cs,
		MouseScale:     peer.MouseScale,
		EffectiveScale: eff,
		ScrollScale:    peer.ScrollScale,
		InvertScroll:   peer.InvertScroll,
		Fingerprint:    peer.Fingerprint,
		LastIP:         peer.LastIP,
		ControlPort:    peer.ControlPort,
		Hostname:       peer.Hostname,
		Enabled:        peer.Enabled,
		State:          pc.state,
		ConnectedAddr:  pc.connectedAddr,
		RTTMs:          rttMs,
		ScreenWidth:    pc.screenW,
		ScreenHeight:   pc.screenH,
		InputReady:     pc.inputReady,
		Elevated:       pc.elevated,
		System:         pc.system,
		RecoveryTier:   pc.recoveryTier,
		LastError:      pc.lastError,
		ClipStatus:     pc.clipStatus,
		LastSeen:       peer.LastSeen,
	}
}

func (pc *peerController) reset(ctx context.Context, hard bool) (proto.CmdResultMsg, error) {
	sess := pc.activeSession()
	if sess == nil || sess.IsClosed() {
		return proto.CmdResultMsg{}, errors.New("peer is not connected")
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	res, err := sess.SendReset(rctx, hard)
	if err == nil {
		pc.mu.Lock()
		prevReady := pc.inputReady
		pc.inputReady = res.InputReady
		if res.InputReady {
			pc.lastError = ""
		} else if res.Message != "" {
			pc.lastError = res.Message
		}
		pc.mu.Unlock()
		if prevReady != res.InputReady {
			pc.daemon.router.onPeerInputReadyChanged(pc.nodeID, res.InputReady)
		}
	}
	return res, err
}

// reconnect runs the L0 -> L1 -> L2 -> (optional L3) recovery ladder.
// When fromAutoLoop is true, it respects manualPause and does not clear it.
func (pc *peerController) reconnect(dialCtx context.Context, opts ReconnectOptions, fromAutoLoop bool) (PeerStatus, error) {
	pc.connectMu.Lock()
	defer pc.connectMu.Unlock()

	if fromAutoLoop && pc.manualPause.Load() {
		return pc.status(), errors.New("paused manually")
	}
	if !fromAutoLoop {
		pc.manualPause.Store(false)
	}

	peer, ok := pc.daemon.getPeerCopy(pc.nodeID)
	if !ok {
		return PeerStatus{}, fmt.Errorf("unknown peer %s", pc.nodeID)
	}
	pc.mu.Lock()
	if pc.sess == nil || pc.sess.IsClosed() {
		pc.state = "connecting"
	}
	pc.mu.Unlock()

	var tierErrs []string

	// L0: Direct dial last known IP
	if peer.LastIP != "" {
		addr := net.JoinHostPort(peer.LastIP, strconv.Itoa(peer.ControlPort))
		if st, err := pc.dialAndAttachLocked(dialCtx, addr, peer, opts.HardReset, "L0:last_ip", 1500*time.Millisecond, fromAutoLoop); err == nil {
			return st, nil
		} else {
			tierErrs = append(tierErrs, fmt.Sprintf("L0(%s): %v", addr, err))
		}
	}

	if fromAutoLoop && pc.manualPause.Load() {
		return pc.status(), errors.New("paused manually")
	}

	// L1: Signed LAN UDP broadcast discovery
	discOpts := discovery.DiscoverOptions{
		DiscoveryPort: pc.daemon.discoveryPort(),
		Timeout:       1200 * time.Millisecond,
		ExtraTargets:  pc.daemon.extraDiscoveryTargets(),
	}
	found, err := discovery.DiscoverPeer(dialCtx, pc.daemon.id, []config.PeerRecord{peer}, peer.NodeID, discOpts)
	if err != nil {
		tierErrs = append(tierErrs, fmt.Sprintf("L1(udp): %v", err))
	} else if len(found) == 0 {
		tierErrs = append(tierErrs, "L1(udp): no reply")
	} else {
		var l1Err error
		for _, f := range found {
			port := f.ControlPort
			if port <= 0 {
				port = peer.ControlPort
			}
			for _, ip := range f.CandidateIPs() {
				addr := net.JoinHostPort(ip, strconv.Itoa(port))
				if st, err := pc.dialAndAttachLocked(dialCtx, addr, peer, opts.HardReset, "L1:udp_discovery", 1500*time.Millisecond, fromAutoLoop); err == nil {
					return st, nil
				} else {
					l1Err = err
				}
			}
		}
		if l1Err != nil {
			tierErrs = append(tierErrs, fmt.Sprintf("L1(udp): %v", l1Err))
		}
	}

	if fromAutoLoop && pc.manualPause.Load() {
		return pc.status(), errors.New("paused manually")
	}

	// L2: Fresh hostname / mDNS resolution
	if peer.Hostname != "" {
		ips, err := discovery.FreshResolveIPv4(dialCtx, peer.Hostname)
		if err != nil {
			tierErrs = append(tierErrs, fmt.Sprintf("L2(%s): %v", peer.Hostname, err))
		} else if len(ips) == 0 {
			tierErrs = append(tierErrs, fmt.Sprintf("L2(%s): no IPv4 address", peer.Hostname))
		} else {
			var l2Err error
			for _, ip := range ips {
				addr := net.JoinHostPort(ip, strconv.Itoa(peer.ControlPort))
				if st, err := pc.dialAndAttachLocked(dialCtx, addr, peer, opts.HardReset, "L2:hostname", 1500*time.Millisecond, fromAutoLoop); err == nil {
					return st, nil
				} else {
					l2Err = err
				}
			}
			if l2Err != nil {
				tierErrs = append(tierErrs, fmt.Sprintf("L2(%s): %v", peer.Hostname, l2Err))
			}
		}
	}

	// L3: Optional /24 subnet TLS-fingerprint scan (includes peer.LastIP's /24 first)
	if opts.ScanSubnet {
		fps := map[string]struct{}{strings.ToLower(peer.Fingerprint): {}}
		if addr, _, err := discovery.ScanSubnetForPeer(dialCtx, pc.daemon.id, fps, peer.ControlPort, 64, peer.LastIP); err == nil {
			if st, err := pc.dialAndAttachLocked(dialCtx, addr, peer, opts.HardReset, "L3:subnet_scan", 2000*time.Millisecond, fromAutoLoop); err == nil {
				return st, nil
			} else {
				tierErrs = append(tierErrs, fmt.Sprintf("L3(scan %s): %v", addr, err))
			}
		} else {
			tierErrs = append(tierErrs, fmt.Sprintf("L3(scan): %v", err))
		}
	}

	var finalErr error
	if len(tierErrs) > 0 {
		finalErr = errors.New(strings.Join(tierErrs, "; "))
	} else {
		finalErr = fmt.Errorf("peer %s unreachable via L0/L1/L2", peer.Name)
	}
	pc.mu.Lock()
	if pc.sess == nil || pc.sess.IsClosed() {
		pc.state = "disconnected"
	}
	pc.lastError = finalErr.Error()
	pc.mu.Unlock()
	return pc.status(), finalErr
}

func (pc *peerController) dialAndAttach(
	dialCtx context.Context,
	addr string,
	peer config.PeerRecord,
	hardReset bool,
	tier string,
	dialTimeout time.Duration,
) (PeerStatus, error) {
	pc.connectMu.Lock()
	defer pc.connectMu.Unlock()
	return pc.dialAndAttachLocked(dialCtx, addr, peer, hardReset, tier, dialTimeout, false)
}

func (pc *peerController) dialAndAttachLocked(
	dialCtx context.Context,
	addr string,
	peer config.PeerRecord,
	hardReset bool,
	tier string,
	dialTimeout time.Duration,
	fromAutoLoop bool,
) (PeerStatus, error) {
	if fromAutoLoop && pc.manualPause.Load() {
		return pc.status(), errors.New("paused manually")
	}
	dctx, dcancel := context.WithTimeout(dialCtx, dialTimeout)
	defer dcancel()
	dialer := &net.Dialer{}
	raw, err := dialer.DialContext(dctx, "tcp", addr)
	if err != nil {
		return PeerStatus{}, fmt.Errorf("dial %s: %w", addr, err)
	}
	crypto.SetTCPNoDelay(raw)

	allowed := map[string]struct{}{strings.ToLower(peer.Fingerprint): {}}
	tc := tls.Client(raw, crypto.MasterTLSConfig(pc.daemon.id, allowed))
	hctx, hcancel := context.WithTimeout(dialCtx, 4*time.Second)
	err = tc.HandshakeContext(hctx)
	hcancel()
	if err != nil {
		_ = tc.Close()
		return PeerStatus{}, fmt.Errorf("tls handshake %s: %w", addr, err)
	}
	return pc.attachHandshakedConn(dialCtx, tc, addr, peer, hardReset, tier, fromAutoLoop)
}

// attachHandshakedConn completes Hello/HelloAck under dialCtx (e.g. an HTTP request ctx),
// then runs the long-lived tunnel under pc.daemon.lifecycleCtx() so returning from an IPC
// call never cancels the tunnel!
func (pc *peerController) attachHandshakedConn(
	dialCtx context.Context,
	tc *tls.Conn,
	addr string,
	peer config.PeerRecord,
	hardReset bool,
	tier string,
	fromAutoLoop bool,
) (PeerStatus, error) {
	if fromAutoLoop && pc.manualPause.Load() {
		_ = tc.Close()
		return pc.status(), errors.New("paused manually")
	}

	_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
	if d, ok := dialCtx.Deadline(); ok {
		_ = tc.SetDeadline(d)
	}
	err := proto.WriteJSON(tc, proto.FrameHello, proto.HelloMsg{
		Version:      proto.ProtocolVersion,
		NodeID:       pc.daemon.id.NodeID,
		Name:         pc.daemon.masterName(),
		HardReset:    hardReset,
		Capabilities: []string{proto.CapFileTransfer},
	})
	if err != nil {
		_ = tc.Close()
		return PeerStatus{}, err
	}
	typ, payload, err := proto.ReadFrameLimit(tc, 64<<10)
	if err != nil {
		_ = tc.Close()
		return PeerStatus{}, fmt.Errorf("read hello ack: %w", err)
	}
	if typ != proto.FrameHelloAck {
		_ = tc.Close()
		return PeerStatus{}, fmt.Errorf("unexpected frame %d waiting for hello ack", typ)
	}
	var ack proto.HelloAckMsg
	if err := proto.UnmarshalJSON(payload, &ack); err != nil {
		_ = tc.Close()
		return PeerStatus{}, err
	}
	if !ack.OK {
		_ = tc.Close()
		return PeerStatus{}, fmt.Errorf("slave rejected connection: %s", ack.ErrorMessage)
	}
	if ack.Version != proto.ProtocolVersion {
		_ = tc.Close()
		return PeerStatus{}, fmt.Errorf("protocol version mismatch (master=%d slave=%d)", proto.ProtocolVersion, ack.Version)
	}
	_ = tc.SetDeadline(time.Time{})

	if fromAutoLoop && pc.manualPause.Load() {
		_ = tc.Close()
		return pc.status(), errors.New("paused manually")
	}

	sess := tunnel.NewSession(tc, tunnel.Options{
		PingInterval: pc.daemon.opts.PingInterval,
		PongTimeout:  pc.daemon.opts.PongTimeout,
		SendPings:    true,
		OnLeave: func(msg proto.LeaveMsg) {
			pc.daemon.router.onPeerLeave(peer.NodeID, kvm.ParseEdge(msg.Edge), msg.Pos, msg.Seq)
		},
		OnClipboard: func(text string) {
			pc.daemon.router.onPeerClipboard(peer.NodeID, text)
		},
		OnClipFilesOffer: func(msg proto.ClipFilesOfferMsg) {
			pc.daemon.router.onPeerClipFilesOffer(peer.NodeID, msg)
		},
		OnScreenInfo: func(msg proto.ScreenInfoMsg) {
			pc.mu.Lock()
			pc.screenW = msg.Width
			pc.screenH = msg.Height
			pc.osName = msg.OS
			if msg.CoordScale > 0 {
				pc.coordScale = msg.CoordScale
			}
			pc.mu.Unlock()
			pc.daemon.router.syncActivePeerConfig()
		},
		OnStatus: func(st proto.StatusMsg) {
			pc.mu.Lock()
			prevReady := pc.inputReady
			pc.inputReady = st.InputReady
			if st.Elevated != nil {
				v := *st.Elevated
				pc.elevated = &v
			}
			if st.System != nil {
				v := *st.System
				pc.system = &v
			}
			if st.ScreenWidth > 0 {
				pc.screenW = st.ScreenWidth
			}
			if st.ScreenHeight > 0 {
				pc.screenH = st.ScreenHeight
			}
			pc.lastError = st.LastError
			pc.clipStatus = st.ClipStatus
			pc.mu.Unlock()
			if prevReady != st.InputReady {
				pc.daemon.router.onPeerInputReadyChanged(peer.NodeID, st.InputReady)
			}
		},
	})

	host, portStr, _ := net.SplitHostPort(addr)
	port, _ := strconv.Atoi(portStr)
	// Always store the resolved remote IP in LastIP, preserving Hostname separately for L2 recovery.
	saveIP := host
	if net.ParseIP(host) == nil {
		if rHost, _, rerr := net.SplitHostPort(tc.RemoteAddr().String()); rerr == nil && net.ParseIP(rHost) != nil {
			saveIP = rHost
		}
	}

	// Atomically swap session so concurrent attaches can never leak an orphaned running session.
	pc.mu.Lock()
	oldSess := pc.sess
	pc.sess = sess
	pc.state = "connected"
	pc.connectedAddr = addr
	pc.recoveryTier = tier
	pc.osName = ack.OS
	pc.appVersion = ack.AppVersion
	pc.screenW = ack.ScreenWidth
	pc.screenH = ack.ScreenHeight
	if ack.CoordScale > 0 {
		pc.coordScale = ack.CoordScale
	} else {
		pc.coordScale = 1.0
	}
	pc.inputReady = ack.InputReady
	pc.capabilities = append([]string(nil), ack.Capabilities...)
	if ack.Elevated != nil {
		v := *ack.Elevated
		pc.elevated = &v
	} else {
		pc.elevated = nil
	}
	if ack.System != nil {
		v := *ack.System
		pc.system = &v
	} else {
		pc.system = nil
	}
	pc.lastError = ack.ErrorMessage
	pc.clipStatus = ""
	pc.mu.Unlock()

	if oldSess != nil {
		oldSess.Close(errors.New("replaced by newer connection"))
	}
	// Slave resets injector state on HELLO, so always snap focus back to local on session attach/replace.
	pc.daemon.router.onPeerDisconnected(peer.NodeID)
	pc.daemon.router.syncActivePeerConfig()

	pc.daemon.updatePeerEndpoint(peer.NodeID, saveIP, port, ack.Hostname, !fromAutoLoop)
	pc.daemon.logger.Printf("connected to peer %q (%s) via %s (os=%s screen=%dx%d input_ready=%v)",
		peer.Name, addr, tier, ack.OS, ack.ScreenWidth, ack.ScreenHeight, ack.InputReady)

	runCtx := pc.daemon.lifecycleCtx()
	go func(s *tunnel.Session) {
		_ = s.Run(runCtx)
		pc.mu.Lock()
		isCurrent := pc.sess == s
		if isCurrent {
			pc.sess = nil
			pc.state = "disconnected"
			pc.connectedAddr = ""
			pc.inputReady = false
			pc.capabilities = nil
			pc.clipStatus = ""
			pc.lastError = fmt.Sprintf("%v", s.Err())
		}
		pc.mu.Unlock()
		if isCurrent {
			pc.daemon.router.onPeerDisconnected(peer.NodeID)
			pc.daemon.router.syncActivePeerConfig()
			pc.daemon.logger.Printf("peer %q disconnected: %v", peer.Name, s.Err())
			if !pc.manualPause.Load() {
				pc.wake()
			}
		}
	}(sess)

	return pc.status(), nil
}

func normalizeAddr(addr string, defaultPort int) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if host, port, err := net.SplitHostPort(addr); err == nil {
		if strings.TrimSpace(port) == "" {
			return net.JoinHostPort(host, strconv.Itoa(defaultPort))
		}
		return addr
	}
	return net.JoinHostPort(strings.Trim(addr, "[]"), strconv.Itoa(defaultPort))
}
