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
