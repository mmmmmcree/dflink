package discovery

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"testing"
	"time"

	"dflink/internal/config"
	"dflink/internal/crypto"
	"dflink/internal/proto"
)

func TestSignedDiscoveryAndPairDiscover(t *testing.T) {
	masterID, err := crypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	untrustedID, err := crypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	slaveID, err := crypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}

	pairToken := crypto.GeneratePairToken()
	resp := NewResponder(ResponderConfig{
		Identity:    slaveID,
		ListenAddr:  "127.0.0.1:0",
		ControlPort: 24801,
		GetMeta:     func() (string, string) { return "slave-linux", "linux" },
		GetMasters: func() []config.TrustedMaster {
			return []config.TrustedMaster{{
				NodeID:      masterID.NodeID,
				Name:        "master-win",
				Fingerprint: masterID.Fingerprint,
				PublicKey:   masterID.PublicKeyBase64(),
			}}
		},
		GetPairToken: func() string { return pairToken },
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := resp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer resp.Close()

	target := resp.Addr().String()
	opts := DiscoverOptions{
		DiscoveryPort:    24802,
		Timeout:          600 * time.Millisecond,
		ExtraTargets:     []string{target},
		SkipLANBroadcast: true,
	}

	peers := []config.PeerRecord{{
		NodeID:      slaveID.NodeID,
		Name:        "slave-linux",
		Fingerprint: slaveID.Fingerprint,
		PublicKey:   slaveID.PublicKeyBase64(),
	}}

	// Trusted master discovers slave (exits early on target match).
	start := time.Now()
	found, err := DiscoverPeer(ctx, masterID, peers, slaveID.NodeID, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].NodeID != slaveID.NodeID || found[0].ControlPort != 24801 {
		t.Fatalf("expected 1 trusted slave, got %+v", found)
	}
	if time.Since(start) > 400*time.Millisecond {
		t.Logf("note: targeted discovery took %v", time.Since(start))
	}

	// Non-matching targetNodeID returns zero replies.
	miss, err := DiscoverPeer(ctx, masterID, peers, "0000000000000000", opts)
	if err != nil || len(miss) != 0 {
		t.Fatalf("expected 0 replies for wrong targetNodeID, got %+v err=%v", miss, err)
	}

	// Untrusted master must get zero replies.
	found2, err := DiscoverPeer(ctx, untrustedID, peers, slaveID.NodeID, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(found2) != 0 {
		t.Fatalf("untrusted master should receive no replies, got %+v", found2)
	}

	// Pairing discovery with valid token succeeds.
	pfound, err := DiscoverPairingSlaves(ctx, pairToken, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(pfound) != 1 || pfound[0].NodeID != slaveID.NodeID {
		t.Fatalf("expected pairing slave, got %+v", pfound)
	}

	// Pairing discovery with wrong token gets zero replies.
	pwrong, err := DiscoverPairingSlaves(ctx, "WRONG-CODE-HERE", opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(pwrong) != 0 {
		t.Fatalf("wrong token should receive no replies, got %+v", pwrong)
	}

	// Replay & expired timestamp rejection.
	cli, err := net.DialUDP("udp4", nil, resp.Addr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()

	makeSigned := func(nonce string, ts int64) []byte {
		pkt := proto.DiscoveryPacket{
			Type:      proto.DiscoveryTypeDiscover,
			NodeID:    masterID.NodeID,
			Nonce:     nonce,
			Timestamp: ts,
		}
		pkt.Sig = base64.StdEncoding.EncodeToString(crypto.Sign(masterID.PrivateKey, pkt.DiscoverySignBytes()))
		b, _ := json.Marshal(pkt)
		return b
	}

	buf := make([]byte, 2048)
	// Expired timestamp -> ignored.
	_, _ = cli.Write(makeSigned("oldnonce123", time.Now().Add(-5*time.Minute).Unix()))
	_ = cli.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if n, err := cli.Read(buf); err == nil && n > 0 {
		t.Fatalf("expected expired timestamp packet to be ignored")
	}

	// Valid nonce first time -> replied.
	replayPkt := makeSigned("replaynonce1", time.Now().Unix())
	_, _ = cli.Write(replayPkt)
	_ = cli.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if n, err := cli.Read(buf); err != nil || n == 0 {
		t.Fatalf("expected reply to first valid packet: %v", err)
	}

	// Replayed nonce -> ignored.
	_, _ = cli.Write(replayPkt)
	_ = cli.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	if n, err := cli.Read(buf); err == nil && n > 0 {
		t.Fatalf("expected replayed nonce packet to be ignored")
	}
}

func TestBuildScanCandidatesIncludesHintSubnetFirst(t *testing.T) {
	ifaces := []InterfaceInfo{
		{
			Name: "eth0",
			IP:   net.ParseIP("30.19.39.37").To4(),
			Mask: net.CIDRMask(24, 32),
		},
	}
	hints := []string{"30.19.142.52", "127.0.0.1", "169.254.1.2"}
	cands := buildScanCandidates(ifaces, hints, 24801)
	if len(cands) != 254+253 {
		t.Fatalf("expected 507 unique candidates (254 hint + 253 local), got %d", len(cands))
	}
	if cands[0] != "30.19.142.1:24801" {
		t.Fatalf("expected first candidate 30.19.142.1:24801, got %s", cands[0])
	}
	idxHint, idxLocal := -1, -1
	seen := make(map[string]bool, len(cands))
	for i, c := range cands {
		if seen[c] {
			t.Fatalf("duplicate candidate %s", c)
		}
		seen[c] = true
		if c == "30.19.39.37:24801" {
			t.Fatalf("self IP should be excluded from candidates")
		}
		if c == "127.0.0.1:24801" || c == "169.254.1.2:24801" {
			t.Fatalf("loopback/link-local should be excluded, got %s", c)
		}
		if c == "30.19.142.88:24801" {
			idxHint = i
		}
		if c == "30.19.39.1:24801" {
			idxLocal = i
		}
	}
	if idxHint < 0 || idxLocal < 0 || idxHint >= idxLocal {
		t.Fatalf("expected hint subnet before local subnet (idxHint=%d idxLocal=%d)", idxHint, idxLocal)
	}
}
