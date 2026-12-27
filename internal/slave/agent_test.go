package slave

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"dflink/internal/config"
	"dflink/internal/crypto"
	"dflink/internal/kvm"
	"dflink/internal/proto"
)

func TestSlavePairingAndRejectUntrusted(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultSlaveConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	if err := config.SaveSlaveConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}

	inj := kvm.NewMockInjector(1920, 1080)
	clip := &kvm.MockClipboard{}
	agent, err := New(Options{
		ConfigDir:           dir,
		DisableIPC:          true,
		DiscoveryListenAddr: "127.0.0.1:0",
		Injector:            inj,
		Clipboard:           clip,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := agent.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer agent.Close()

	masterID, err := crypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}

	// Untrusted hello must be rejected.
	raw, err := net.Dial("tcp", agent.ControlAddr())
	if err != nil {
		t.Fatal(err)
	}
	tc := tls.Client(raw, crypto.MasterTLSConfig(masterID, map[string]struct{}{agent.Identity().Fingerprint: {}}))
	if err := tc.Handshake(); err != nil {
		t.Fatal(err)
	}
	_ = proto.WriteJSON(tc, proto.FrameHello, proto.HelloMsg{Version: proto.ProtocolVersion, NodeID: masterID.NodeID, Name: "m"})
	typ, pl, err := proto.ReadFrame(tc)
	_ = tc.Close()
	if err != nil || typ != proto.FrameHelloAck {
		t.Fatalf("expected HelloAck rejection, got typ=%v err=%v", typ, err)
	}
	var ack proto.HelloAckMsg
	_ = proto.UnmarshalJSON(pl, &ack)
	if ack.OK {
		t.Fatalf("expected untrusted master rejection")
	}

	// Open pairing window and pair with valid EKM-bound HMAC.
	pairInfo := agent.StartPairingWindow(2 * time.Minute)
	raw2, err := net.Dial("tcp", agent.ControlAddr())
	if err != nil {
		t.Fatal(err)
	}
	tc2 := tls.Client(raw2, crypto.MasterTLSConfig(masterID, nil))
	if err := tc2.Handshake(); err != nil {
		t.Fatal(err)
	}
	ekm, err := crypto.ExportPairChannelBinding(tc2)
	if err != nil {
		t.Fatal(err)
	}
	mac := crypto.ComputePairMAC(pairInfo.Token, "master", ekm, masterID.Fingerprint, agent.Identity().Fingerprint)
	_ = proto.WriteJSON(tc2, proto.FramePairReq, proto.PairReqMsg{
		MasterNodeID: masterID.NodeID,
		MasterName:   "test-master",
		MAC:          hex.EncodeToString(mac),
	})
	typ2, pl2, err := proto.ReadFrame(tc2)
	_ = tc2.Close()
	if err != nil || typ2 != proto.FramePairAck {
		t.Fatalf("expected PairAck, got typ=%v err=%v", typ2, err)
	}
	var pack proto.PairAckMsg
	_ = proto.UnmarshalJSON(pl2, &pack)
	if !pack.OK || pack.SlaveNodeID != agent.Identity().NodeID {
		t.Fatalf("pairing failed: %+v", pack)
	}
	if agent.Status().PairingActive {
		t.Fatalf("pairing window should close after single use")
	}
	if len(agent.Status().TrustedMasters) != 1 {
		t.Fatalf("expected 1 trusted master")
	}
}

func TestSlavePairingLockoutAndOversizedPreAuth(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultSlaveConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	if err := config.SaveSlaveConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}

	agent, err := New(Options{
		ConfigDir:           dir,
		DisableIPC:          true,
		DiscoveryListenAddr: "127.0.0.1:0",
		Injector:            kvm.NewMockInjector(1920, 1080),
		Clipboard:           &kvm.MockClipboard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := agent.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer agent.Close()

	masterID, err := crypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}

	// Oversized pre-auth header must be rejected immediately without allocating 4 MiB.
	raw0, err := net.Dial("tcp", agent.ControlAddr())
	if err != nil {
		t.Fatal(err)
	}
	tc0 := tls.Client(raw0, crypto.MasterTLSConfig(masterID, nil))
	if err := tc0.Handshake(); err != nil {
		t.Fatal(err)
	}
	var hdr [proto.HeaderSize]byte
	hdr[0] = byte(proto.FrameHello)
	binary.BigEndian.PutUint32(hdr[1:], maxPreAuthPayload+1024)
	_, _ = tc0.Write(hdr[:])
	_, _, readErr := proto.ReadFrame(tc0)
	_ = tc0.Close()
	if readErr == nil {
		t.Fatalf("expected connection close on oversized pre-auth frame")
	}

	// 5 failed pairing attempts must lock the pairing window.
	agent.StartPairingWindow(2 * time.Minute)
	for i := 0; i < maxPairFailures; i++ {
		raw, err := net.Dial("tcp", agent.ControlAddr())
		if err != nil {
			t.Fatal(err)
		}
		tc := tls.Client(raw, crypto.MasterTLSConfig(masterID, nil))
		if err := tc.Handshake(); err != nil {
			t.Fatal(err)
		}
		_ = proto.WriteJSON(tc, proto.FramePairReq, proto.PairReqMsg{
			MasterNodeID: masterID.NodeID,
			MasterName:   "attacker",
			MAC:          "deadbeef",
		})
		_, _, _ = proto.ReadFrame(tc)
		_ = tc.Close()
	}
	if agent.Status().PairingActive {
		t.Fatalf("expected pairing window locked after %d failed attempts", maxPairFailures)
	}
}

func TestSlaveUnreadyBouncesEnterAndReportsHelloError(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultSlaveConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	if err := config.SaveSlaveConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}

	inj := kvm.NewMockInjector(1920, 1080)
	inj.SetStartError(errors.New("open /dev/uinput: permission denied"))
	agent, err := New(Options{
		ConfigDir:           dir,
		DisableIPC:          true,
		DiscoveryListenAddr: "127.0.0.1:0",
		InputRetryInterval:  10 * time.Second,
		Injector:            inj,
		Clipboard:           &kvm.MockClipboard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := agent.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer agent.Close()

	masterID, err := crypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.TrustMaster(config.TrustedMaster{
		NodeID:      masterID.NodeID,
		Name:        "test-master",
		Fingerprint: masterID.Fingerprint,
		PublicKey:   masterID.PublicKeyBase64(),
		PairedAt:    time.Now().Format(time.RFC3339),
	}); err != nil {
		t.Fatal(err)
	}

	raw, err := net.Dial("tcp", agent.ControlAddr())
	if err != nil {
		t.Fatal(err)
	}
	tc := tls.Client(raw, crypto.MasterTLSConfig(masterID, map[string]struct{}{agent.Identity().Fingerprint: {}}))
	defer tc.Close()
	if err := tc.Handshake(); err != nil {
		t.Fatal(err)
	}
	_ = tc.SetDeadline(time.Now().Add(3 * time.Second))

	if err := proto.WriteJSON(tc, proto.FrameHello, proto.HelloMsg{
		Version: proto.ProtocolVersion,
		NodeID:  masterID.NodeID,
		Name:    "test-master",
	}); err != nil {
		t.Fatal(err)
	}
	typ, pl, err := proto.ReadFrame(tc)
	if err != nil || typ != proto.FrameHelloAck {
		t.Fatalf("expected HelloAck, got typ=%v err=%v", typ, err)
	}
	var ack proto.HelloAckMsg
	if err := proto.UnmarshalJSON(pl, &ack); err != nil {
		t.Fatal(err)
	}
	if !ack.OK || ack.InputReady || !strings.Contains(ack.ErrorMessage, "permission denied") {
		t.Fatalf("unexpected HelloAck: %+v", ack)
	}

	if err := proto.WriteJSON(tc, proto.FrameEnter, proto.EnterMsg{
		Edge: "right",
		Pos:  0.5,
		Seq:  7,
	}); err != nil {
		t.Fatal(err)
	}

	var gotLeave *proto.LeaveMsg
	for i := 0; i < 8; i++ {
		ft, fpl, rerr := proto.ReadFrame(tc)
		if rerr != nil {
			t.Fatalf("waiting for FrameLeave failed: %v", rerr)
		}
		if ft == proto.FrameLeave {
			var lv proto.LeaveMsg
			if err := proto.UnmarshalJSON(fpl, &lv); err != nil {
				t.Fatal(err)
			}
			gotLeave = &lv
			break
		}
	}
	if gotLeave == nil {
		t.Fatalf("expected FrameLeave bounce when slave injector is not ready")
	}
	if gotLeave.Seq != 7 || gotLeave.Edge != "" {
		t.Fatalf("unexpected bounce LeaveMsg: %+v", *gotLeave)
	}
	if agent.Status().RemoteControlled {
		t.Fatalf("expected RemoteControlled to remain false when Enter is bounced")
	}
}
