package discovery

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"dflink/internal/config"
	"dflink/internal/crypto"
	"dflink/internal/proto"
)

const (
	MaxTimestampSkew   = 60 * time.Second
	maxUDPPacketSize   = 4096
	maxSeenNonceCache  = 1024
)

// InterfaceInfo describes an active IPv4 network interface and its directed broadcast address.
type InterfaceInfo struct {
	Name      string
	IP        net.IP
	Mask      net.IPMask
	Broadcast net.IP
}

// DiscoveredPeer represents a verified slave reply from LAN discovery or pairing discovery.
type DiscoveredPeer struct {
	NodeID      string
	Name        string
	Hostname    string
	OS          string
	ControlPort int
	IPs         []string
	SourceIP    string
}

// BestIP returns SourceIP if non-empty, otherwise the first advertised IP.
func (d DiscoveredPeer) BestIP() string {
	if d.SourceIP != "" {
		return d.SourceIP
	}
	if len(d.IPs) > 0 {
		return d.IPs[0]
	}
	return ""
}

// CandidateIPs returns deduplicated candidate IP addresses (SourceIP first, then advertised IPs).
func (d DiscoveredPeer) CandidateIPs() []string {
	seen := make(map[string]struct{}, len(d.IPs)+1)
	var out []string
	add := func(ip string) {
		ip = strings.TrimSpace(ip)
		if ip == "" {
			return
		}
		if _, ok := seen[ip]; !ok {
			seen[ip] = struct{}{}
			out = append(out, ip)
		}
	}
	add(d.SourceIP)
	for _, ip := range d.IPs {
		add(ip)
	}
	return out
}

// ActiveIPv4Interfaces enumerates up, non-loopback IPv4 interfaces with broadcast capability.
func ActiveIPv4Interfaces() ([]InterfaceInfo, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var out []InterfaceInfo
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if iface.Flags&net.FlagBroadcast == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipNet.IP.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			mask := ipNet.Mask
			if len(mask) == 16 {
				mask = mask[12:]
			}
			if len(mask) != 4 {
				continue
			}
			bcast := make(net.IP, 4)
			for i := 0; i < 4; i++ {
				bcast[i] = ip4[i] | ^mask[i]
			}
			out = append(out, InterfaceInfo{
				Name:      iface.Name,
				IP:        ip4,
				Mask:      mask,
				Broadcast: bcast,
			})
		}
	}
	return out, nil
}

// LocalIPv4Strings returns all active non-loopback IPv4 addresses as strings.
func LocalIPv4Strings() []string {
	ifaces, err := ActiveIPv4Interfaces()
	if err != nil {
		return nil
	}
	seen := map[string]struct{}{}
	var out []string
	for _, iface := range ifaces {
		s := iface.IP.String()
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}

func randomNonce() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func timestampValid(ts int64) bool {
	diff := time.Since(time.Unix(ts, 0))
	if diff < 0 {
		diff = -diff
	}
	return diff <= MaxTimestampSkew
}

// DiscoverOptions configures DiscoverPeer / DiscoverPairingSlaves.
type DiscoverOptions struct {
	DiscoveryPort    int
	Timeout          time.Duration
	ExtraTargets     []string // optional unicast targets (e.g., 127.0.0.1:port for testing)
	SkipLANBroadcast bool     // skip real NIC broadcasts (useful for isolated unit tests)
}

// DiscoverPeer broadcasts a signed DISCOVER packet and verifies ANNOUNCE replies against
// trustedPeers (keyed by NodeID). If targetNodeID is non-empty, exits early once matched.
func DiscoverPeer(
	ctx context.Context,
	id *crypto.Identity,
	trustedPeers []config.PeerRecord,
	targetNodeID string,
	opts DiscoverOptions,
) ([]DiscoveredPeer, error) {
	if opts.DiscoveryPort <= 0 {
		opts.DiscoveryPort = config.DefaultDiscoveryPort
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 1500 * time.Millisecond
	}

	peerMap := make(map[string]config.PeerRecord, len(trustedPeers))
	for _, p := range trustedPeers {
		if targetNodeID != "" && p.NodeID != targetNodeID {
			continue
		}
		peerMap[p.NodeID] = p
	}
	if len(peerMap) == 0 {
		return nil, nil
	}

	nonce := randomNonce()
	pkt := proto.DiscoveryPacket{
		Type:         proto.DiscoveryTypeDiscover,
		NodeID:       id.NodeID,
		TargetNodeID: targetNodeID,
		Nonce:        nonce,
		Timestamp:    time.Now().Unix(),
	}
	sig := crypto.Sign(id.PrivateKey, pkt.DiscoverySignBytes())
	pkt.Sig = base64.StdEncoding.EncodeToString(sig)
	raw, err := json.Marshal(pkt)
	if err != nil {
		return nil, err
	}

	stopEarly := targetNodeID != ""
	return broadcastAndCollect(ctx, raw, opts, stopEarly, func(resp proto.DiscoveryPacket, srcIP string) (DiscoveredPeer, bool) {
		if resp.Type != proto.DiscoveryTypeAnnounce {
			return DiscoveredPeer{}, false
		}
		if resp.Nonce != nonce || !timestampValid(resp.Timestamp) {
			return DiscoveredPeer{}, false
		}
		peer, ok := peerMap[resp.NodeID]
		if !ok {
			return DiscoveredPeer{}, false
		}
		pub, err := crypto.ParsePublicKeyBase64(peer.PublicKey)
		if err != nil {
			return DiscoveredPeer{}, false
		}
		sigBytes, err := base64.StdEncoding.DecodeString(resp.Sig)
		if err != nil {
			return DiscoveredPeer{}, false
		}
		if !crypto.Verify(pub, resp.DiscoverySignBytes(), sigBytes) {
			return DiscoveredPeer{}, false
		}
		return DiscoveredPeer{
			NodeID:      resp.NodeID,
			Name:        resp.Name,
			Hostname:    resp.Hostname,
			OS:          resp.OS,
			ControlPort: resp.ControlPort,
			IPs:         resp.IPs,
			SourceIP:    srcIP,
		}, true
	})
}

// DiscoverPairingSlaves broadcasts an HMAC-authenticated PAIR_DISCOVER packet using a
// KDF-stretched key to locate slaves currently holding an open pairing window with pairToken.
func DiscoverPairingSlaves(ctx context.Context, pairToken string, opts DiscoverOptions) ([]DiscoveredPeer, error) {
	if opts.DiscoveryPort <= 0 {
		opts.DiscoveryPort = config.DefaultDiscoveryPort
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 2000 * time.Millisecond
	}
	nonce := randomNonce()
	key := crypto.DerivePairKey(pairToken, []byte(nonce))
	pkt := proto.DiscoveryPacket{
		Type:      proto.DiscoveryTypePairDiscover,
		Nonce:     nonce,
		Timestamp: time.Now().Unix(),
	}
	pkt.MAC = hex.EncodeToString(crypto.ComputeHMAC(key, pkt.DiscoverySignBytes()))
	raw, err := json.Marshal(pkt)
	if err != nil {
		return nil, err
	}

	return broadcastAndCollect(ctx, raw, opts, false, func(resp proto.DiscoveryPacket, srcIP string) (DiscoveredPeer, bool) {
		if resp.Type != proto.DiscoveryTypePairAnnounce {
			return DiscoveredPeer{}, false
		}
		if resp.Nonce != nonce || !timestampValid(resp.Timestamp) {
			return DiscoveredPeer{}, false
		}
		wantMAC := crypto.ComputeHMAC(key, resp.DiscoverySignBytes())
		gotMAC, err := hex.DecodeString(resp.MAC)
		if err != nil || !crypto.EqualMAC(wantMAC, gotMAC) {
			return DiscoveredPeer{}, false
		}
		return DiscoveredPeer{
			NodeID:      resp.NodeID,
			Name:        resp.Name,
			Hostname:    resp.Hostname,
			OS:          resp.OS,
			ControlPort: resp.ControlPort,
			IPs:         resp.IPs,
			SourceIP:    srcIP,
		}, true
	})
}

func broadcastAndCollect(
	ctx context.Context,
	payload []byte,
	opts DiscoverOptions,
	stopOnFirst bool,
	verify func(resp proto.DiscoveryPacket, srcIP string) (DiscoveredPeer, bool),
) ([]DiscoveredPeer, error) {
	deadline := time.Now().Add(opts.Timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}

	type sender struct {
		conn    *net.UDPConn
		targets []*net.UDPAddr
	}
	var senders []sender

	if !opts.SkipLANBroadcast {
		ifaces, _ := ActiveIPv4Interfaces()
		for _, iface := range ifaces {
			pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: iface.IP, Port: 0})
			if err != nil {
				continue
			}
			targets := []*net.UDPAddr{
				{IP: iface.Broadcast, Port: opts.DiscoveryPort},
				{IP: net.IPv4bcast, Port: opts.DiscoveryPort},
			}
			senders = append(senders, sender{conn: pc, targets: targets})
		}
	}

	if len(opts.ExtraTargets) > 0 || (len(senders) == 0 && !opts.SkipLANBroadcast) {
		pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
		if err == nil {
			var targets []*net.UDPAddr
			if len(opts.ExtraTargets) > 0 {
				for _, t := range opts.ExtraTargets {
					if addr, err := net.ResolveUDPAddr("udp4", t); err == nil {
						targets = append(targets, addr)
					}
				}
			} else {
				targets = append(targets, &net.UDPAddr{IP: net.IPv4bcast, Port: opts.DiscoveryPort})
			}
			senders = append(senders, sender{conn: pc, targets: targets})
		}
	}

	if len(senders) == 0 {
		return nil, fmt.Errorf("failed to open any UDP discovery socket")
	}

	localCtx, localCancel := context.WithCancel(ctx)
	defer localCancel()

	var mu sync.Mutex
	results := make(map[string]DiscoveredPeer)
	var wg sync.WaitGroup

	closeAll := func() {
		for _, s := range senders {
			_ = s.conn.Close()
		}
	}

	for _, s := range senders {
		for _, tgt := range s.targets {
			_, _ = s.conn.WriteToUDP(payload, tgt)
		}
		wg.Add(1)
		go func(c *net.UDPConn, tgts []*net.UDPAddr) {
			defer wg.Done()
			timer := time.NewTimer(250 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
				for _, tgt := range tgts {
					_, _ = c.WriteToUDP(payload, tgt)
				}
			case <-localCtx.Done():
			}
		}(s.conn, s.targets)

		wg.Add(1)
		go func(c *net.UDPConn) {
			defer wg.Done()
			buf := make([]byte, maxUDPPacketSize)
			for {
				_ = c.SetReadDeadline(deadline)
				n, raddr, err := c.ReadFromUDP(buf)
				if err != nil {
					return
				}
				var resp proto.DiscoveryPacket
				if err := json.Unmarshal(buf[:n], &resp); err != nil {
					continue
				}
				peer, ok := verify(resp, raddr.IP.String())
				if !ok {
					continue
				}
				mu.Lock()
				if _, exists := results[peer.NodeID]; !exists {
					results[peer.NodeID] = peer
				}
				mu.Unlock()
				if stopOnFirst {
					localCancel()
					return
				}
			}
		}(s.conn)
	}

	// Ensure sockets unblock promptly when context cancels or early-exit triggers.
	stopperDone := make(chan struct{})
	go func() {
		defer close(stopperDone)
		<-localCtx.Done()
		closeAll()
	}()

	wg.Wait()
	localCancel()
	<-stopperDone
	closeAll()

	out := make([]DiscoveredPeer, 0, len(results))
	for _, p := range results {
		out = append(out, p)
	}
	return out, nil
}

// Responder listens for signed DISCOVER and PAIR_DISCOVER UDP packets on a Slave.
type Responder struct {
	id          *crypto.Identity
	listenAddr  string
	controlPort int
	getMeta     func() (name string, osName string)
	getMasters  func() []config.TrustedMaster
	getPairTok  func() string

	conn      *net.UDPConn
	stopCh    chan struct{}
	closeOnce sync.Once

	nonceMu    sync.Mutex
	seenNonces map[string]int64
}

// ResponderConfig configures a Slave UDP discovery responder.
type ResponderConfig struct {
	Identity     *crypto.Identity
	ListenAddr   string
	ControlPort  int
	GetMeta      func() (name string, osName string)
	GetMasters   func() []config.TrustedMaster
	GetPairToken func() string
}

// NewResponder constructs a UDP discovery responder.
func NewResponder(cfg ResponderConfig) *Responder {
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = fmt.Sprintf("0.0.0.0:%d", config.DefaultDiscoveryPort)
	}
	return &Responder{
		id:          cfg.Identity,
		listenAddr:  cfg.ListenAddr,
		controlPort: cfg.ControlPort,
		getMeta:     cfg.GetMeta,
		getMasters:  cfg.GetMasters,
		getPairTok:  cfg.GetPairToken,
		stopCh:      make(chan struct{}),
		seenNonces:  make(map[string]int64),
	}
}

// Start binds the UDP socket and serves discovery packets until Close or ctx cancel.
func (r *Responder) Start(ctx context.Context) error {
	addr, err := net.ResolveUDPAddr("udp4", r.listenAddr)
	if err != nil {
		return err
	}
	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		return err
	}
	r.conn = conn

	go func() {
		defer conn.Close()
		buf := make([]byte, maxUDPPacketSize)
		for {
			n, raddr, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			r.handlePacket(buf[:n], raddr)
		}
	}()

	go func() {
		select {
		case <-ctx.Done():
			_ = r.Close()
		case <-r.stopCh:
		}
	}()
	return nil
}

// Addr returns the bound UDP address (useful when listening on port 0 in tests).
func (r *Responder) Addr() net.Addr {
	if r.conn == nil {
		return nil
	}
	return r.conn.LocalAddr()
}

// Close stops the responder safely and releases its context watcher goroutine.
func (r *Responder) Close() error {
	var err error
	r.closeOnce.Do(func() {
		close(r.stopCh)
		if r.conn != nil {
			err = r.conn.Close()
		}
	})
	return err
}

func (r *Responder) checkAndRecordNonce(key string) bool {
	now := time.Now().Unix()
	cutoff := now - int64(2*MaxTimestampSkew.Seconds())
	r.nonceMu.Lock()
	defer r.nonceMu.Unlock()
	if exp, exists := r.seenNonces[key]; exists && exp >= cutoff {
		return false
	}
	if len(r.seenNonces) >= maxSeenNonceCache {
		for k, ts := range r.seenNonces {
			if ts < cutoff {
				delete(r.seenNonces, k)
			}
		}
		if len(r.seenNonces) >= maxSeenNonceCache {
			return false
		}
	}
	r.seenNonces[key] = now
	return true
}

func localHostname() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(h)
}

func (r *Responder) handlePacket(data []byte, raddr *net.UDPAddr) {
	var pkt proto.DiscoveryPacket
	if err := json.Unmarshal(data, &pkt); err != nil {
		return
	}
	if !timestampValid(pkt.Timestamp) || pkt.Nonce == "" || len(pkt.Nonce) > 64 {
		return
	}

	switch pkt.Type {
	case proto.DiscoveryTypeDiscover:
		if r.getMasters == nil {
			return
		}
		if pkt.TargetNodeID != "" && pkt.TargetNodeID != r.id.NodeID {
			return
		}
		masters := r.getMasters()
		var matched *config.TrustedMaster
		for i := range masters {
			if masters[i].NodeID == pkt.NodeID {
				matched = &masters[i]
				break
			}
		}
		if matched == nil {
			return
		}
		pub, err := crypto.ParsePublicKeyBase64(matched.PublicKey)
		if err != nil {
			return
		}
		sigBytes, err := base64.StdEncoding.DecodeString(pkt.Sig)
		if err != nil {
			return
		}
		if !crypto.Verify(pub, pkt.DiscoverySignBytes(), sigBytes) {
			return
		}
		if !r.checkAndRecordNonce("d:" + pkt.NodeID + ":" + pkt.Nonce) {
			return
		}

		name, osName := "", ""
		if r.getMeta != nil {
			name, osName = r.getMeta()
		}
		reply := proto.DiscoveryPacket{
			Type:        proto.DiscoveryTypeAnnounce,
			NodeID:      r.id.NodeID,
			Name:        name,
			Hostname:    localHostname(),
			OS:          osName,
			ControlPort: r.controlPort,
			IPs:         LocalIPv4Strings(),
			Nonce:       pkt.Nonce,
			Timestamp:   time.Now().Unix(),
		}
		replySig := crypto.Sign(r.id.PrivateKey, reply.DiscoverySignBytes())
		reply.Sig = base64.StdEncoding.EncodeToString(replySig)
		if raw, err := json.Marshal(reply); err == nil {
			_, _ = r.conn.WriteToUDP(raw, raddr)
		}

	case proto.DiscoveryTypePairDiscover:
		if r.getPairTok == nil {
			return
		}
		tok := r.getPairTok()
		if tok == "" {
			return
		}
		if !r.checkAndRecordNonce("p:" + pkt.Nonce) {
			return
		}
		key := crypto.DerivePairKey(tok, []byte(pkt.Nonce))
		want := crypto.ComputeHMAC(key, pkt.DiscoverySignBytes())
		got, err := hex.DecodeString(strings.TrimSpace(pkt.MAC))
		if err != nil || !crypto.EqualMAC(want, got) {
			return
		}

		name, osName := "", ""
		if r.getMeta != nil {
			name, osName = r.getMeta()
		}
		reply := proto.DiscoveryPacket{
			Type:        proto.DiscoveryTypePairAnnounce,
			NodeID:      r.id.NodeID,
			Name:        name,
			Hostname:    localHostname(),
			OS:          osName,
			ControlPort: r.controlPort,
			IPs:         LocalIPv4Strings(),
			Nonce:       pkt.Nonce,
			Timestamp:   time.Now().Unix(),
		}
		reply.MAC = hex.EncodeToString(crypto.ComputeHMAC(key, reply.DiscoverySignBytes()))
		if raw, err := json.Marshal(reply); err == nil {
			_, _ = r.conn.WriteToUDP(raw, raddr)
		}
	}
}
