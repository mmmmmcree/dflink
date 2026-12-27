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

func connectTestMaster(t *testing.T, agent *Agent, masterID *crypto.Identity, name string) *tls.Conn {
	t.Helper()
	if err := agent.TrustMaster(config.TrustedMaster{
		NodeID:      masterID.NodeID,
		Name:        name,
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
	if err := tc.Handshake(); err != nil {
		_ = tc.Close()
		t.Fatal(err)
	}
	_ = tc.SetDeadline(time.Now().Add(5 * time.Second))
	if err := proto.WriteJSON(tc, proto.FrameHello, proto.HelloMsg{
		Version: proto.ProtocolVersion,
		NodeID:  masterID.NodeID,
		Name:    name,
	}); err != nil {
		_ = tc.Close()
		t.Fatal(err)
	}
	typ, pl, err := proto.ReadFrame(tc)
	if err != nil || typ != proto.FrameHelloAck {
		_ = tc.Close()
		t.Fatalf("%s expected HelloAck, got typ=%v err=%v", name, typ, err)
	}
	var ack proto.HelloAckMsg
	if err := proto.UnmarshalJSON(pl, &ack); err != nil || !ack.OK {
		_ = tc.Close()
		t.Fatalf("%s bad HelloAck: %+v err=%v", name, ack, err)
	}
	return tc
}

func waitSlaveCond(t *testing.T, timeout time.Duration, fn func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out: %s", msg)
}

func readLeaveFrame(t *testing.T, tc *tls.Conn, label string) proto.LeaveMsg {
	t.Helper()
	_ = tc.SetReadDeadline(time.Now().Add(3 * time.Second))
	for i := 0; i < 16; i++ {
		ft, fpl, err := proto.ReadFrame(tc)
		if err != nil {
			t.Fatalf("%s waiting for FrameLeave failed: %v", label, err)
		}
		if ft == proto.FrameLeave {
			var lv proto.LeaveMsg
			if err := proto.UnmarshalJSON(fpl, &lv); err != nil {
				t.Fatalf("%s unmarshal LeaveMsg failed: %v", label, err)
			}
			return lv
		}
	}
	t.Fatalf("%s did not receive FrameLeave", label)
	return proto.LeaveMsg{}
}

func TestSlaveMultiMasterConcurrentAndPreempt(t *testing.T) {
	dir := t.TempDir()
	cfg := config.DefaultSlaveConfig()
	cfg.ListenAddr = "127.0.0.1:0"
	if err := config.SaveSlaveConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}

	inj := kvm.NewMockInjector(1920, 1080)
	agent, err := New(Options{
		ConfigDir:           dir,
		DisableIPC:          true,
		DiscoveryListenAddr: "127.0.0.1:0",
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

	masterAID, err := crypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	masterBID, err := crypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}

	connA := connectTestMaster(t, agent, masterAID, "master-a")
	defer connA.Close()
	connB := connectTestMaster(t, agent, masterBID, "master-b")
	defer connB.Close()

	// Both masters must remain concurrently connected.
	waitSlaveCond(t, 2*time.Second, func() bool {
		st := agent.Status()
		return st.MasterConnected && len(st.ConnectedMasters) == 2
	}, "both masters connected concurrently")

	// masterA enters and injects KeyA.
	if err := proto.WriteJSON(connA, proto.FrameEnter, proto.EnterMsg{Edge: "left", Pos: 0.5, Seq: 101}); err != nil {
		t.Fatal(err)
	}
	waitSlaveCond(t, 2*time.Second, func() bool {
		st := agent.Status()
		return st.RemoteControlled && st.FocusedMaster == masterAID.NodeID
	}, "masterA holds focus")

	if err := proto.WriteFrame(connA, proto.FrameInput, kvm.EncodeInputEvent(kvm.InputEvent{
		Type: kvm.InputKey, Code: kvm.KeyA, Down: true,
	})); err != nil {
		t.Fatal(err)
	}
	waitSlaveCond(t, 2*time.Second, func() bool {
		for _, ev := range inj.Events() {
			if ev.Type == kvm.InputKey && ev.Code == kvm.KeyA && ev.Down {
				return true
			}
		}
		return false
	}, "masterA KeyA injected")

	// While masterA holds focus, masterB's input and ReleaseAll must be ignored.
	if err := proto.WriteFrame(connB, proto.FrameInput, kvm.EncodeInputEvent(kvm.InputEvent{
		Type: kvm.InputKey, Code: kvm.KeyB, Down: true,
	})); err != nil {
		t.Fatal(err)
	}
	if err := proto.WriteFrame(connB, proto.FrameReleaseAll, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if st := agent.Status(); !st.RemoteControlled || st.FocusedMaster != masterAID.NodeID {
		t.Fatalf("expected masterA to keep focus, got %+v", st)
	}
	for _, ev := range inj.Events() {
		if ev.Type == kvm.InputKey && ev.Code == kvm.KeyB {
			t.Fatalf("expected unfocused masterB KeyB to be ignored, got %+v", ev)
		}
	}

	// masterB sends Enter -> preempts masterA (masterA receives FrameLeave) and KeyB IS injected.
	if err := proto.WriteJSON(connB, proto.FrameEnter, proto.EnterMsg{Edge: "up", Pos: 0.5, Seq: 202}); err != nil {
		t.Fatal(err)
	}
	lvA := readLeaveFrame(t, connA, "masterA preempt")
	if lvA.Seq != 101 || lvA.Edge != "" {
		t.Fatalf("unexpected preempt LeaveMsg to masterA: %+v", lvA)
	}
	waitSlaveCond(t, 2*time.Second, func() bool {
		st := agent.Status()
		return st.RemoteControlled && st.FocusedMaster == masterBID.NodeID
	}, "masterB holds focus after preempt")

	if err := proto.WriteFrame(connB, proto.FrameInput, kvm.EncodeInputEvent(kvm.InputEvent{
		Type: kvm.InputKey, Code: kvm.KeyB, Down: true,
	})); err != nil {
		t.Fatal(err)
	}
	waitSlaveCond(t, 2*time.Second, func() bool {
		for _, ev := range inj.Events() {
			if ev.Type == kvm.InputKey && ev.Code == kvm.KeyB && ev.Down {
				return true
			}
		}
		return false
	}, "masterB KeyB injected after preempt")

	// Closing unfocused masterA must NOT disrupt masterB's focus or injection.
	_ = connA.Close()
	waitSlaveCond(t, 2*time.Second, func() bool {
		return len(agent.Status().ConnectedMasters) == 1
	}, "connected masters drops to 1 after masterA disconnect")
	if st := agent.Status(); !st.RemoteControlled || st.FocusedMaster != masterBID.NodeID {
		t.Fatalf("expected masterB to retain focus after masterA disconnect, got %+v", st)
	}
	inj.ClearEvents()
	if err := proto.WriteFrame(connB, proto.FrameInput, kvm.EncodeInputEvent(kvm.InputEvent{
		Type: kvm.InputKey, Code: kvm.KeyC, Down: true,
	})); err != nil {
		t.Fatal(err)
	}
	waitSlaveCond(t, 2*time.Second, func() bool {
		for _, ev := range inj.Events() {
			if ev.Type == kvm.InputKey && ev.Code == kvm.KeyC && ev.Down {
				return true
			}
		}
		return false
	}, "masterB KeyC injected after masterA disconnect")

	// Trigger local leave -> masterB receives FrameLeave and RemoteControlled returns false.
	inj.TriggerLeave(kvm.EdgeUp, 0.5)
	lvB := readLeaveFrame(t, connB, "masterB leave")
	if lvB.Seq != 202 || lvB.Edge != "up" {
		t.Fatalf("unexpected LeaveMsg to masterB: %+v", lvB)
	}
	waitSlaveCond(t, 2*time.Second, func() bool {
		st := agent.Status()
		return !st.RemoteControlled && st.FocusedMaster == ""
	}, "RemoteControlled false after leave")
}
