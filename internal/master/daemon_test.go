package master

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"dflink/internal/config"
	"dflink/internal/crypto"
	"dflink/internal/ipc"
	"dflink/internal/kvm"
	"dflink/internal/proto"
	"dflink/internal/slave"
)

func newTestSlave(t *testing.T, dir string) (*slave.Agent, *kvm.MockInjector, *kvm.MockClipboard) {
	t.Helper()
	cfg, err := config.LoadSlaveConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Name = "slave-mac"
	cfg.ListenAddr = "127.0.0.1:0"
	if err := config.SaveSlaveConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	inj := kvm.NewMockInjector(1920, 1080)
	clip := &kvm.MockClipboard{}
	agent, err := slave.New(slave.Options{
		ConfigDir:           dir,
		DisableIPC:          true,
		DiscoveryListenAddr: "127.0.0.1:0",
		PingInterval:        100 * time.Millisecond,
		PongTimeout:         1 * time.Second,
		Logger:              log.New(io.Discard, "", 0),
		Injector:            inj,
		Clipboard:           clip,
	})
	if err != nil {
		t.Fatal(err)
	}
	return agent, inj, clip
}

func newTestMaster(t *testing.T, dir string, discTarget string) (*Daemon, *kvm.MockCapturer, *kvm.MockClipboard) {
	t.Helper()
	cfg, err := config.LoadMasterConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Name = "master-win"
	if err := config.SaveMasterConfig(dir, cfg); err != nil {
		t.Fatal(err)
	}
	var extras []string
	if discTarget != "" {
		extras = []string{discTarget}
	}
	cap := kvm.NewMockCapturer(2560, 1440)
	clip := &kvm.MockClipboard{}
	d, err := New(Options{
		ConfigDir:             dir,
		DisableIPC:            true,
		DisableAutoReconnect:  true,
		ExtraDiscoveryTargets: extras,
		PingInterval:          100 * time.Millisecond,
		PongTimeout:           1 * time.Second,
		Logger:                log.New(io.Discard, "", 0),
		Capturer:              cap,
		Clipboard:             clip,
	})
	if err != nil {
		t.Fatal(err)
	}
	return d, cap, clip
}

func waitForCondition(t *testing.T, timeout time.Duration, fn func() bool, msg string) {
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

func TestEndToEndPairInputClipboardLeaveAndRecovery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slaveDir := t.TempDir()
	masterDir := t.TempDir()

	// 1. Start Slave #1 and Master
	s1, inj1, sClip1 := newTestSlave(t, slaveDir)
	if err := s1.Start(ctx); err != nil {
		t.Fatal(err)
	}
	m, mCap, mClip := newTestMaster(t, masterDir, s1.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// 2. Pair without IP via signed UDP discovery (with SwapCmdCtrl enabled!)
	pairResp := s1.StartPairingWindow(2 * time.Minute)
	peer, err := m.Pair(ctx, pairResp.Token, "", "right", "macbook", true)
	if err != nil {
		t.Fatalf("Pair via discovery failed: %v", err)
	}
	if peer.Name != "macbook" || !peer.SwapCmdCtrl || peer.ControlPort != s1.ControlPort() {
		t.Fatalf("unexpected paired peer: %+v", peer)
	}

	// 3. Cross right edge -> Master clipboard syncs to Slave & focus switches to Slave
	_ = mClip.WriteText("copied-on-master")
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEdgeHit, Edge: kvm.EdgeRight, NormPos: 0.4})
	waitForCondition(t, 2*time.Second, func() bool {
		return mCap.IsRemoteActive() && m.Status().ActiveFocus == "macbook"
	}, "focus switch to macbook")
	waitForCondition(t, 2*time.Second, func() bool {
		txt, _ := sClip1.ReadText()
		return txt == "copied-on-master"
	}, "master->slave clipboard sync")

	// 4. Send mouse move + click + LeftCtrl key (must swap to LeftMeta on Slave!)
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputMouseMoveRel, DX: 25, DY: -10}})
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputMouseButton, Button: kvm.ButtonLeft, Down: true}})
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputKey, Code: kvm.KeyLeftCtrl, Down: true}})

	waitForCondition(t, 2*time.Second, func() bool {
		return len(inj1.Events()) >= 3
	}, "input events injected on slave")
	evs := inj1.Events()
	if evs[0].Type != kvm.InputMouseMoveRel || evs[0].DX != 25 || evs[0].DY != -10 {
		t.Fatalf("unexpected move event: %+v", evs[0])
	}
	if evs[1].Type != kvm.InputMouseButton || evs[1].Button != kvm.ButtonLeft || !evs[1].Down {
		t.Fatalf("unexpected button event: %+v", evs[1])
	}
	if evs[2].Type != kvm.InputKey || evs[2].Code != kvm.KeyLeftMeta || !evs[2].Down {
		t.Fatalf("expected LeftCtrl swapped to LeftMeta, got %+v", evs[2])
	}

	// 5. Slave leaves left edge -> Slave clipboard syncs back to Master & focus returns local
	_ = sClip1.WriteText("copied-on-slave")
	inj1.TriggerLeave(kvm.EdgeLeft, 0.4)
	waitForCondition(t, 2*time.Second, func() bool {
		return !mCap.IsRemoteActive() && m.Status().ActiveFocus == "local"
	}, "return to local focus")
	waitForCondition(t, 2*time.Second, func() bool {
		txt, _ := mClip.ReadText()
		return txt == "copied-on-slave"
	}, "slave->master clipboard sync")

	// 6. Test disconnect while focused snaps focus back to local immediately!
	if err := m.FocusPeer("macbook"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool { return mCap.IsRemoteActive() }, "remote focus active")
	s1.Close()
	waitForCondition(t, 2*time.Second, func() bool {
		return !mCap.IsRemoteActive() && m.Status().ActiveFocus == "local"
	}, "focus snap back to local on slave drop")

	// 7. IP change auto-recovery via L1 signed UDP discovery
	s2, inj2, _ := newTestSlave(t, slaveDir)
	if err := s2.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s2.Close()

	m.mu.Lock()
	m.cfg.Peers[0].LastIP = "127.0.0.1"
	m.cfg.Peers[0].ControlPort = 1 // dead port
	m.mu.Unlock()
	m.setExtraDiscoveryTargets([]string{s2.DiscoveryAddr()})

	statuses, err := m.Reconnect(ctx, "macbook", ReconnectOptions{})
	if err != nil || len(statuses) != 1 || statuses[0].State != "connected" {
		t.Fatalf("Reconnect after IP change failed: statuses=%+v err=%v", statuses, err)
	}
	if statuses[0].RecoveryTier != "L1:udp_discovery" {
		t.Fatalf("expected L1:udp_discovery, got %s", statuses[0].RecoveryTier)
	}

	// 8. Fallback direct IP connect (without peer name) + hard reset + LastIP update
	_ = m.Disconnect("macbook")
	m.mu.Lock()
	m.cfg.Peers[0].LastIP = "198.51.100.99"
	m.cfg.Peers[0].ControlPort = 1
	m.mu.Unlock()
	m.setExtraDiscoveryTargets(nil)

	st, err := m.ConnectDirect(ctx, s2.ControlAddr(), "", true)
	if err != nil {
		t.Fatalf("Fallback ConnectDirect failed: %v", err)
	}
	if st.Name != "macbook" || st.State != "connected" || st.RecoveryTier != "direct:ip" {
		t.Fatalf("unexpected fallback status: %+v", st)
	}
	if inj2.ResetCount() < 1 {
		t.Fatalf("expected hard_reset to reset slave injector")
	}
	pCopy, _ := m.getPeerCopy(peer.NodeID)
	if gotAddr := fmt.Sprintf("%s:%d", pCopy.LastIP, pCopy.ControlPort); gotAddr != s2.ControlAddr() {
		t.Fatalf("expected saved addr %s, got %s", s2.ControlAddr(), gotAddr)
	}

	// Verify input still flows after fallback recovery.
	inj2.ClearEvents()
	if err := m.FocusPeer("macbook"); err != nil {
		t.Fatal(err)
	}
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputKey, Code: kvm.KeyA, Down: true}})
	waitForCondition(t, 2*time.Second, func() bool { return len(inj2.Events()) >= 1 }, "input after fallback")
}

func TestPairRejectsWrongToken(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, _, _ := newTestSlave(t, t.TempDir())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, _, _ := newTestMaster(t, t.TempDir(), s.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	_ = s.StartPairingWindow(2 * time.Minute)
	if _, err := m.Pair(ctx, "BAD-CODE", s.ControlAddr(), "right", "bad", false); err == nil {
		t.Fatalf("expected pairing with wrong token to fail")
	}
}

// TestIPCEndToEndTunnelsSurviveHTTPResponse guards Critical Bug #1 (binding tunnel ctx to HTTP r.Context())
// and verifies Hostname population and IPC peer removal without resurrection.
func TestIPCEndToEndTunnelsSurviveHTTPResponse(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slaveDir := t.TempDir()
	masterDir := t.TempDir()

	scfg, _ := config.LoadSlaveConfig(slaveDir)
	scfg.Name = "slave-ipc"
	scfg.ListenAddr = "127.0.0.1:0"
	scfg.IPCPort = 0
	_ = config.SaveSlaveConfig(slaveDir, scfg)

	s, inj, _ := newTestSlave(t, slaveDir)
	s.Close() // unused helper
	s, err := slave.New(slave.Options{
		ConfigDir:           slaveDir,
		DisableIPC:          false,
		DiscoveryListenAddr: "127.0.0.1:0",
		PingInterval:        100 * time.Millisecond,
		PongTimeout:         1 * time.Second,
		Logger:              log.New(io.Discard, "", 0),
		Injector:            inj,
		Clipboard:           &kvm.MockClipboard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	mcfg, _ := config.LoadMasterConfig(masterDir)
	mcfg.Name = "master-ipc"
	mcfg.IPCPort = 0
	_ = config.SaveMasterConfig(masterDir, mcfg)

	mCap := kvm.NewMockCapturer(1920, 1080)
	m, err := New(Options{
		ConfigDir:             masterDir,
		DisableIPC:            false,
		DisableAutoReconnect:  true,
		ExtraDiscoveryTargets: []string{s.DiscoveryAddr()},
		PingInterval:          100 * time.Millisecond,
		PongTimeout:           1 * time.Second,
		Logger:                log.New(io.Discard, "", 0),
		Capturer:              mCap,
		Clipboard:             &kvm.MockClipboard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	sCLI, err := ipc.NewClient(slaveDir, "slave")
	if err != nil {
		t.Fatal(err)
	}
	mCLI, err := ipc.NewClient(masterDir, "master")
	if err != nil {
		t.Fatal(err)
	}

	var pResp slave.PairStartResponse
	if err := sCLI.Post(ctx, "/v1/pair/start", map[string]int{"ttl_seconds": 60}, &pResp); err != nil {
		t.Fatal(err)
	}

	// Pair over IPC (HTTP request context cancels immediately on return).
	var rec config.PeerRecord
	if err := mCLI.Post(ctx, "/v1/pair", map[string]any{
		"token":    pResp.Token,
		"addr":     s.ControlAddr(),
		"position": "right",
		"name":     "ipcpeer",
	}, &rec); err != nil {
		t.Fatalf("IPC pair failed: %v", err)
	}
	if rec.Hostname == "" {
		t.Fatalf("expected Hostname to be populated after pairing")
	}

	// Wait past HTTP return — tunnel MUST remain connected!
	time.Sleep(250 * time.Millisecond)
	var st StatusSnapshot
	if err := mCLI.Get(ctx, "/v1/status", &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Peers) != 1 || st.Peers[0].State != "connected" {
		t.Fatalf("tunnel died after IPC /v1/pair returned: %+v", st.Peers)
	}

	// Direct connect over IPC and verify tunnel stays alive after HTTP return.
	var dst PeerStatus
	if err := mCLI.Post(ctx, "/v1/connect", map[string]any{
		"addr":       s.ControlAddr(),
		"hard_reset": true,
	}, &dst); err != nil {
		t.Fatalf("IPC connect failed: %v", err)
	}
	time.Sleep(250 * time.Millisecond)
	if err := mCLI.Get(ctx, "/v1/status", &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Peers) != 1 || st.Peers[0].State != "connected" {
		t.Fatalf("tunnel died after IPC /v1/connect returned: %+v", st.Peers)
	}

	// Focus and remove via IPC; verify peer is gone from both memory and disk.
	var focusResp map[string]any
	if err := mCLI.Post(ctx, "/v1/focus", map[string]string{"target": "ipcpeer"}, &focusResp); err != nil {
		t.Fatalf("IPC focus failed: %v", err)
	}
	var rmResp map[string]bool
	if err := mCLI.Post(ctx, "/v1/peer/remove", map[string]string{"peer": "ipcpeer"}, &rmResp); err != nil {
		t.Fatalf("IPC peer remove failed: %v", err)
	}
	if err := mCLI.Get(ctx, "/v1/status", &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Peers) != 0 || st.ActiveFocus != "local" {
		t.Fatalf("expected removed peer and local focus, got %+v", st)
	}
	loaded, err := config.LoadMasterConfig(masterDir)
	if err != nil || len(loaded.Peers) != 0 {
		t.Fatalf("expected peer removed from disk, got %+v err=%v", loaded.Peers, err)
	}
}

func TestAutoReconnectRespectsManualDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slaveDir := t.TempDir()
	masterDir := t.TempDir()

	s, _, _ := newTestSlave(t, slaveDir)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	mcfg := config.DefaultMasterConfig()
	mcfg.Name = "master-auto"
	mcfg.AutoReconnect = true
	_ = config.SaveMasterConfig(masterDir, mcfg)

	m, err := New(Options{
		ConfigDir:             masterDir,
		DisableIPC:            true,
		DisableAutoReconnect:  false,
		ExtraDiscoveryTargets: []string{s.DiscoveryAddr()},
		PingInterval:          100 * time.Millisecond,
		PongTimeout:           1 * time.Second,
		Logger:                log.New(io.Discard, "", 0),
		Capturer:              kvm.NewMockCapturer(1920, 1080),
		Clipboard:             &kvm.MockClipboard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	pResp := s.StartPairingWindow(2 * time.Minute)
	if _, err := m.Pair(ctx, pResp.Token, s.ControlAddr(), "right", "auto", false); err != nil {
		t.Fatal(err)
	}
	if err := m.Disconnect("auto"); err != nil {
		t.Fatal(err)
	}
	// Manual disconnect must NOT be overridden by autoLoop.
	time.Sleep(1500 * time.Millisecond)
	st := m.Status()
	if len(st.Peers) != 1 || st.Peers[0].State != "disconnected" {
		t.Fatalf("autoLoop overrode manual disconnect: %+v", st.Peers)
	}
}

type slowClipboard struct {
	delay time.Duration
	text  string
}

func (c *slowClipboard) ReadText() (string, error) {
	time.Sleep(c.delay)
	return c.text, nil
}

func (c *slowClipboard) WriteText(text string) error {
	c.text = text
	return nil
}

func TestSessionReplaceWhileFocusedSnapsToLocal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, _, _ := newTestSlave(t, t.TempDir())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, mCap, _ := newTestMaster(t, t.TempDir(), s.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	pairResp := s.StartPairingWindow(2 * time.Minute)
	if _, err := m.Pair(ctx, pairResp.Token, s.ControlAddr(), "right", "mac-focus", false); err != nil {
		t.Fatal(err)
	}

	if err := m.FocusPeer("mac-focus"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return mCap.IsRemoteActive() && m.Status().ActiveFocus == "mac-focus"
	}, "focus active on mac-focus")

	// Replacing the live session must snap focus back to local immediately instead of leaving cursor captured.
	if _, err := m.ConnectDirect(ctx, s.ControlAddr(), "", false); err != nil {
		t.Fatalf("ConnectDirect replace failed: %v", err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return !mCap.IsRemoteActive() && m.Status().ActiveFocus == "local"
	}, "focus snapped back to local on session replace")
}

func TestReleaseAllAndStaleLeaveCannotTrapFocus(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, inj, _ := newTestSlave(t, t.TempDir())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, mCap, _ := newTestMaster(t, t.TempDir(), s.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	pairResp := s.StartPairingWindow(2 * time.Minute)
	peer, err := m.Pair(ctx, pairResp.Token, s.ControlAddr(), "right", "mac-seq", false)
	if err != nil {
		t.Fatal(err)
	}

	// First enter (seq 1): ReleaseAll on slave must not prevent leave from returning focus.
	if err := m.FocusPeer("mac-seq"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return mCap.IsRemoteActive() && m.Status().ActiveFocus == "mac-seq"
	}, "first enter active")
	_ = inj.ReleaseAll()
	inj.TriggerLeave(kvm.EdgeLeft, 0.5)
	waitForCondition(t, 2*time.Second, func() bool {
		return !mCap.IsRemoteActive() && m.Status().ActiveFocus == "local"
	}, "leave after ReleaseAll returns focus local")

	// Second enter (seq 2): wait for TCP delivery of Enter(seq=2) via an ordered Input barrier.
	inj.ClearEvents()
	if err := m.FocusPeer("mac-seq"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return mCap.IsRemoteActive() && m.Status().ActiveFocus == "mac-seq"
	}, "second enter active")
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputMouseMoveRel, DX: 1, DY: 0}})
	waitForCondition(t, 2*time.Second, func() bool {
		return len(inj.Events()) >= 1
	}, "slave processed second Enter before leave")

	// Stale leave with seq 1 must be ignored.
	m.router.onPeerLeave(peer.NodeID, kvm.EdgeLeft, 0.5, 1)
	if !mCap.IsRemoteActive() || m.Status().ActiveFocus != "mac-seq" {
		t.Fatalf("stale leave with old seq should have been ignored, got focus=%s active=%v", m.Status().ActiveFocus, mCap.IsRemoteActive())
	}

	// Real leave carries current seq (2) and returns focus cleanly.
	inj.TriggerLeave(kvm.EdgeLeft, 0.5)
	waitForCondition(t, 2*time.Second, func() bool {
		return !mCap.IsRemoteActive() && m.Status().ActiveFocus == "local"
	}, "current leave returns focus local")
}

func TestGridMultiHopSlaveToSlaveAndOriginFallback(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sA, injA, _ := newTestSlave(t, t.TempDir())
	if err := sA.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer sA.Close()

	sB, injB, _ := newTestSlave(t, t.TempDir())
	if err := sB.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer sB.Close()

	m, mCap, _ := newTestMaster(t, t.TempDir(), "")
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// Place SlaveA at (1,0) and SlaveB at (2,0) with Master at (0,0).
	pA := sA.StartPairingWindow(2 * time.Minute)
	if _, err := m.PairWithOptions(ctx, PairOptions{Token: pA.Token, Addr: sA.ControlAddr(), Position: "1,0", Name: "slaveA"}); err != nil {
		t.Fatal(err)
	}
	pB := sB.StartPairingWindow(2 * time.Minute)
	if _, err := m.PairWithOptions(ctx, PairOptions{Token: pB.Token, Addr: sB.ControlAddr(), Position: "2,0", Name: "slaveB"}); err != nil {
		t.Fatal(err)
	}

	// Master -> right -> SlaveA (must have leave edges [left, right]).
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEdgeHit, Edge: kvm.EdgeRight, NormPos: 0.5})
	waitForCondition(t, 2*time.Second, func() bool {
		return mCap.IsRemoteActive() && m.Status().ActiveFocus == "slaveA"
	}, "master -> slaveA")
	waitForCondition(t, 2*time.Second, func() bool {
		e := injA.LastEnter()
		return kvm.HasLeaveEdge(kvm.EdgesToMask(e.LeaveEdges), kvm.EdgeLeft) &&
			kvm.HasLeaveEdge(kvm.EdgesToMask(e.LeaveEdges), kvm.EdgeRight)
	}, "slaveA has left and right leave edges")

	// SlaveA -> right -> SlaveB directly (Master stays remoteActive=true!).
	injA.TriggerLeave(kvm.EdgeRight, 0.4)
	waitForCondition(t, 2*time.Second, func() bool {
		return mCap.IsRemoteActive() && m.Status().ActiveFocus == "slaveB"
	}, "slaveA -> slaveB direct hop")

	// Verify input now routes to SlaveB.
	injB.ClearEvents()
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputKey, Code: kvm.KeyA, Down: true}})
	waitForCondition(t, 2*time.Second, func() bool {
		return len(injB.Events()) >= 1
	}, "input routes to slaveB after hop")

	// Island fallback: disconnect bridge SlaveA while focused on SlaveB; leaving left returns to Master!
	_ = m.Disconnect("slaveA")
	waitForCondition(t, 2*time.Second, func() bool {
		cfg := injB.LastConfig()
		return kvm.HasLeaveEdge(kvm.EdgesToMask(cfg.LeaveEdges), kvm.EdgeLeft)
	}, "slaveB keeps left fallback edge toward origin")
	injB.TriggerLeave(kvm.EdgeLeft, 0.4)
	waitForCondition(t, 2*time.Second, func() bool {
		return !mCap.IsRemoteActive() && m.Status().ActiveFocus == "local"
	}, "slaveB island fallback returns focus to local master")
}

func TestAutoCoordScaleAndLiveMouseScaleUpdate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, inj, _ := newTestSlave(t, t.TempDir())
	inj.SetCoordScale(1.0) // e.g. macOS Retina logical points
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, mCap, _ := newTestMaster(t, t.TempDir(), "")
	mCap.SetCoordScale(2.0) // e.g. Windows 4K @ 200% DPI
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	pResp := s.StartPairingWindow(2 * time.Minute)
	if _, err := m.PairWithOptions(ctx, PairOptions{Token: pResp.Token, Addr: s.ControlAddr(), Position: "right", Name: "retina"}); err != nil {
		t.Fatal(err)
	}

	if err := m.FocusPeer("retina"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		e := inj.LastEnter()
		return e.MouseScale > 0.49 && e.MouseScale < 0.51
	}, "expected auto mouse_scale=0.5 (1.0/2.0)")

	// Live hot-update multiplier to 1.4 -> effective scale = 0.5 * 1.4 = 0.7.
	mult := 1.4
	if err := m.SetLayout("retina", LayoutUpdate{MouseScale: &mult}); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		cfg := inj.LastConfig()
		return cfg.MouseScale > 0.69 && cfg.MouseScale < 0.71
	}, "expected live updated mouse_scale=0.7")
}

type laggingInjector struct {
	*kvm.MockInjector
	delay time.Duration
}

func (l *laggingInjector) Inject(ev kvm.InputEvent) error {
	if ev.Type == kvm.InputMouseMoveRel {
		time.Sleep(l.delay)
	}
	return l.MockInjector.Inject(ev)
}

func TestEscapeDropsBacklogAndReentersCleanlyUnderSlowSlave(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slaveDir := t.TempDir()
	scfg, err := config.LoadSlaveConfig(slaveDir)
	if err != nil {
		t.Fatal(err)
	}
	scfg.Name = "slave-busy"
	scfg.ListenAddr = "127.0.0.1:0"
	if err := config.SaveSlaveConfig(slaveDir, scfg); err != nil {
		t.Fatal(err)
	}
	baseInj := kvm.NewMockInjector(1920, 1080)
	s, err := slave.New(slave.Options{
		ConfigDir:           slaveDir,
		DisableIPC:          true,
		DiscoveryListenAddr: "127.0.0.1:0",
		PingInterval:        100 * time.Millisecond,
		PongTimeout:         1 * time.Second,
		Logger:              log.New(io.Discard, "", 0),
		Injector:            &laggingInjector{MockInjector: baseInj, delay: 15 * time.Millisecond},
		Clipboard:           &kvm.MockClipboard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, mCap, _ := newTestMaster(t, t.TempDir(), "")
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	pResp := s.StartPairingWindow(2 * time.Minute)
	if _, err := m.Pair(ctx, pResp.Token, s.ControlAddr(), "right", "busy", false); err != nil {
		t.Fatal(err)
	}
	if err := m.FocusPeer("busy"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return mCap.IsRemoteActive() && m.Status().ActiveFocus == "busy"
	}, "focus active on busy")

	// Flood 300 moves while Slave lags 15ms per move (4.5s uncoalesced!).
	for i := 0; i < 300; i++ {
		mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputMouseMoveRel, DX: 10, DY: 0}})
	}

	// Emergency Escape must restore local focus almost immediately (<200ms).
	start := time.Now()
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEscape})
	waitForCondition(t, 200*time.Millisecond, func() bool {
		return !mCap.IsRemoteActive() && m.Status().ActiveFocus == "local"
	}, "escape returns local immediately under slave load")
	if elapsed := time.Since(start); elapsed >= 200*time.Millisecond {
		t.Fatalf("escape took too long (%v)", elapsed)
	}

	// Re-enter cleanly and verify stale backlog did NOT replay as dozens of separate moves.
	baseInj.ClearEvents()
	if err := m.FocusPeer("busy"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 500*time.Millisecond, func() bool {
		return mCap.IsRemoteActive() && m.Status().ActiveFocus == "busy"
	}, "re-enter busy cleanly")
	time.Sleep(80 * time.Millisecond)
	if got := len(baseInj.Events()); got > 2 {
		t.Fatalf("expected stale pre-Escape moves to be coalesced/dropped, got %d events after re-enter", got)
	}
}

func TestSlowClipboardDoesNotBlockLeave(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slaveDir := t.TempDir()
	scfg, err := config.LoadSlaveConfig(slaveDir)
	if err != nil {
		t.Fatal(err)
	}
	scfg.Name = "slave-slow-clip"
	scfg.ListenAddr = "127.0.0.1:0"
	if err := config.SaveSlaveConfig(slaveDir, scfg); err != nil {
		t.Fatal(err)
	}
	inj := kvm.NewMockInjector(1920, 1080)
	s, err := slave.New(slave.Options{
		ConfigDir:           slaveDir,
		DisableIPC:          true,
		DiscoveryListenAddr: "127.0.0.1:0",
		PingInterval:        100 * time.Millisecond,
		PongTimeout:         1 * time.Second,
		Logger:              log.New(io.Discard, "", 0),
		Injector:            inj,
		Clipboard:           &slowClipboard{delay: 1 * time.Second, text: "slow"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, mCap, _ := newTestMaster(t, t.TempDir(), s.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	pairResp := s.StartPairingWindow(2 * time.Minute)
	if _, err := m.Pair(ctx, pairResp.Token, s.ControlAddr(), "right", "slow-slave", false); err != nil {
		t.Fatal(err)
	}
	if err := m.FocusPeer("slow-slave"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return mCap.IsRemoteActive() && m.Status().ActiveFocus == "slow-slave"
	}, "focus active on slow-slave")

	start := time.Now()
	inj.TriggerLeave(kvm.EdgeLeft, 0.5)
	waitForCondition(t, 400*time.Millisecond, func() bool {
		return !mCap.IsRemoteActive() && m.Status().ActiveFocus == "local"
	}, "leave must return focus immediately despite slow clipboard")
	if elapsed := time.Since(start); elapsed >= 400*time.Millisecond {
		t.Fatalf("leave took too long (%v); clipboard blocked SendLeave", elapsed)
	}
}

type dualRoleNode struct {
	dir  string
	m    *Daemon
	mCap *kvm.MockCapturer
	s    *slave.Agent
	sInj *kvm.MockInjector
}

func startDualRoleNode(t *testing.T, ctx context.Context, name string) *dualRoleNode {
	t.Helper()
	dir := t.TempDir()

	scfg, err := config.LoadSlaveConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	scfg.Name = name
	scfg.ListenAddr = "127.0.0.1:0"
	scfg.IPCPort = 0
	if err := config.SaveSlaveConfig(dir, scfg); err != nil {
		t.Fatal(err)
	}
	sInj := kvm.NewMockInjector(1920, 1080)
	s, err := slave.New(slave.Options{
		ConfigDir:           dir,
		DisableIPC:          false,
		DiscoveryListenAddr: "127.0.0.1:0",
		PingInterval:        200 * time.Millisecond,
		PongTimeout:         2 * time.Second,
		Logger:              log.New(io.Discard, "", 0),
		Injector:            sInj,
		Clipboard:           &kvm.MockClipboard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}

	mcfg, err := config.LoadMasterConfig(dir)
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	mcfg.Name = name
	mcfg.IPCPort = 0
	mcfg.AutoReconnect = false
	if err := config.SaveMasterConfig(dir, mcfg); err != nil {
		s.Close()
		t.Fatal(err)
	}
	mCap := kvm.NewMockCapturer(1920, 1080)
	m, err := New(Options{
		ConfigDir:            dir,
		DisableIPC:           false,
		DisableAutoReconnect: true,
		Capturer:             mCap,
		Clipboard:            &kvm.MockClipboard{},
		PingInterval:         200 * time.Millisecond,
		PongTimeout:          2 * time.Second,
		Logger:               log.New(io.Discard, "", 0),
	})
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	if err := m.Start(ctx); err != nil {
		m.Close()
		s.Close()
		t.Fatal(err)
	}
	return &dualRoleNode{dir: dir, m: m, mCap: mCap, s: s, sInj: sInj}
}

func (n *dualRoleNode) close() {
	n.m.Close()
	n.s.Close()
}

func TestMutualMasterSlaveYieldPreventsDeadlock(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nodeA := startDualRoleNode(t, ctx, "nodeA")
	defer nodeA.close()
	nodeB := startDualRoleNode(t, ctx, "nodeB")
	defer nodeB.close()

	tokB := nodeB.s.StartPairingWindow(2 * time.Minute)
	if _, err := nodeA.m.Pair(ctx, tokB.Token, nodeB.s.ControlAddr(), "-1,0", "nodeB", false); err != nil {
		t.Fatal(err)
	}
	tokA := nodeA.s.StartPairingWindow(2 * time.Minute)
	if _, err := nodeB.m.Pair(ctx, tokA.Token, nodeA.s.ControlAddr(), "1,0", "nodeA", false); err != nil {
		t.Fatal(err)
	}

	// nodeA controls nodeB.
	if err := nodeA.m.FocusPeer("nodeB"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return nodeA.mCap.IsRemoteActive() && nodeA.m.Status().ActiveFocus == "nodeB" && nodeB.s.Status().RemoteControlled
	}, "nodeA controls nodeB")

	// While nodeA controls nodeB, nodeB takes focus toward nodeA -> nodeA must gracefully yield back to local.
	if err := nodeB.m.FocusPeer("nodeA"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return !nodeA.mCap.IsRemoteActive() && nodeA.m.Status().ActiveFocus == "local" &&
			nodeB.mCap.IsRemoteActive() && nodeB.m.Status().ActiveFocus == "nodeA" && nodeA.s.Status().RemoteControlled
	}, "nodeA yielded to local while nodeB controls nodeA")

	// Reverse back: nodeA takes focus toward nodeB -> nodeB must gracefully yield back to local.
	if err := nodeA.m.FocusPeer("nodeB"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return !nodeB.mCap.IsRemoteActive() && nodeB.m.Status().ActiveFocus == "local" &&
			nodeA.mCap.IsRemoteActive() && nodeA.m.Status().ActiveFocus == "nodeB" && nodeB.s.Status().RemoteControlled
	}, "nodeB yielded to local while nodeA controls nodeB")
}

func TestMutualMasterSlaveSimultaneousSwitchNeverDeadlocks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	nodeA := startDualRoleNode(t, ctx, "nodeA")
	defer nodeA.close()
	nodeB := startDualRoleNode(t, ctx, "nodeB")
	defer nodeB.close()

	tokB := nodeB.s.StartPairingWindow(2 * time.Minute)
	if _, err := nodeA.m.Pair(ctx, tokB.Token, nodeB.s.ControlAddr(), "-1,0", "nodeB", false); err != nil {
		t.Fatal(err)
	}
	tokA := nodeA.s.StartPairingWindow(2 * time.Minute)
	if _, err := nodeB.m.Pair(ctx, tokA.Token, nodeA.s.ControlAddr(), "1,0", "nodeA", false); err != nil {
		t.Fatal(err)
	}

	for round := 0; round < 3; round++ {
		_ = nodeA.m.FocusPeer("local")
		_ = nodeB.m.FocusPeer("local")
		start := make(chan struct{})
		done := make(chan struct{}, 2)
		go func() {
			<-start
			_ = nodeA.m.FocusPeer("nodeB")
			done <- struct{}{}
		}()
		go func() {
			<-start
			_ = nodeB.m.FocusPeer("nodeA")
			done <- struct{}{}
		}()
		close(start)
		<-done
		<-done
		waitForCondition(t, 2*time.Second, func() bool {
			return !(nodeA.mCap.IsRemoteActive() && nodeB.mCap.IsRemoteActive())
		}, "both nodes must never stay locked in remote capture simultaneously")
	}
}

func TestReconnectErrorPreservesAllTierErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Bind and immediately close an ephemeral TCP port so L0 dial is guaranteed refused.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	m, _, _ := newTestMaster(t, t.TempDir(), "127.0.0.1:1")
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	peer := config.PeerRecord{
		NodeID:      "deadbeefdeadbeef",
		Name:        "offline-peer",
		Fingerprint: strings.Repeat("a", 64),
		PublicKey:   "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		LastIP:      "127.0.0.1",
		ControlPort: closedPort,
		Hostname:    "nonexistent.dflink.invalid",
		Enabled:     true,
	}
	peer.SetCoord(-1, 0)
	if err := m.AddPeer(peer); err != nil {
		t.Fatal(err)
	}

	statuses, err := m.Reconnect(ctx, "offline-peer", ReconnectOptions{})
	if err == nil {
		t.Fatalf("expected reconnect error for offline peer")
	}
	if len(statuses) != 1 {
		t.Fatalf("expected 1 peer status, got %d", len(statuses))
	}
	msg := err.Error()
	for _, want := range []string{"L0(", "L1(udp)", "L2(nonexistent.dflink.invalid)"} {
		if !strings.Contains(msg, want) {
			t.Errorf("expected reconnect error to contain %q, got %q", want, msg)
		}
		if !strings.Contains(statuses[0].LastError, want) {
			t.Errorf("expected peer LastError to contain %q, got %q", want, statuses[0].LastError)
		}
	}
}

func TestClipboardAutoDispatchTextAndFilesBidirectional(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slaveDir := t.TempDir()
	masterDir := t.TempDir()

	s1, inj1, sClip1 := newTestSlave(t, slaveDir)
	if err := s1.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s1.Close()

	m, mCap, mClip := newTestMaster(t, masterDir, s1.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	pairResp := s1.StartPairingWindow(2 * time.Minute)
	if _, err := m.Pair(ctx, pairResp.Token, s1.ControlAddr(), "right", "pc1", false); err != nil {
		t.Fatal(err)
	}

	// Prepare single file + nested folder on Master
	srcRoot := t.TempDir()
	f1 := filepath.Join(srcRoot, "doc.txt")
	folder := filepath.Join(srcRoot, "assets")
	if err := os.MkdirAll(filepath.Join(folder, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f1, []byte("master-doc-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "sub", "data.bin"), []byte("nested-binary-123"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Master -> Slave file + folder auto-dispatch
	_ = mClip.WriteFiles([]string{f1, folder})
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEdgeHit, Edge: kvm.EdgeRight, NormPos: 0.5})
	waitForCondition(t, 3*time.Second, func() bool {
		files, _ := sClip1.ReadFiles()
		return len(files) == 2
	}, "master->slave clipboard files staged")
	sFiles, _ := sClip1.ReadFiles()
	var gotDoc, gotNested []byte
	for _, p := range sFiles {
		switch filepath.Base(p) {
		case "doc.txt":
			gotDoc, _ = os.ReadFile(p)
		case "assets":
			gotNested, _ = os.ReadFile(filepath.Join(p, "sub", "data.bin"))
		}
	}
	if string(gotDoc) != "master-doc-content" || string(gotNested) != "nested-binary-123" {
		t.Fatalf("staged files mismatch: doc=%q nested=%q paths=%v", gotDoc, gotNested, sFiles)
	}

	// 2. Return to Master without changing Slave clipboard -> NO echo back!
	inj1.TriggerLeave(kvm.EdgeLeft, 0.5)
	waitForCondition(t, 2*time.Second, func() bool {
		return m.Status().ActiveFocus == "local"
	}, "return to local")
	time.Sleep(150 * time.Millisecond)
	mFilesAfterEcho, _ := mClip.ReadFiles()
	if len(mFilesAfterEcho) != 2 || filepath.Clean(mFilesAfterEcho[0]) != filepath.Clean(f1) {
		t.Fatalf("expected no echo back to master clipboard, got %v", mFilesAfterEcho)
	}

	// 3. Slave copies a new file -> leaves to Master -> pulled via FrameClipFilesOffer + clip_pull
	if err := m.FocusPeer("pc1"); err != nil {
		t.Fatal(err)
	}
	slaveSrc := filepath.Join(t.TempDir(), "from-slave.txt")
	if err := os.WriteFile(slaveSrc, []byte("slave-file-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = sClip1.WriteFiles([]string{slaveSrc})
	inj1.TriggerLeave(kvm.EdgeLeft, 0.5)
	waitForCondition(t, 3*time.Second, func() bool {
		files, _ := mClip.ReadFiles()
		return len(files) == 1 && filepath.Base(files[0]) == "from-slave.txt"
	}, "slave->master clipboard file pulled")
	mFiles, _ := mClip.ReadFiles()
	gotSlaveFile, err := os.ReadFile(mFiles[0])
	if err != nil || string(gotSlaveFile) != "slave-file-payload" {
		t.Fatalf("pulled file mismatch: err=%v body=%q", err, gotSlaveFile)
	}

	// 4. Plain text still routes via FrameClipboard
	_ = mClip.WriteText("plain-text-again")
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEdgeHit, Edge: kvm.EdgeRight, NormPos: 0.5})
	waitForCondition(t, 2*time.Second, func() bool {
		txt, _ := sClip1.ReadText()
		return txt == "plain-text-again"
	}, "plain text sync after file sync")
	inj1.TriggerLeave(kvm.EdgeLeft, 0.5)
	waitForCondition(t, 2*time.Second, func() bool { return m.Status().ActiveFocus == "local" }, "back local")

	// 5. Oversized file skipped gracefully with ClipStatus set while KVM input still works
	m.mu.Lock()
	m.cfg.ClipFileMaxMB = 1
	m.mu.Unlock()
	bigPath := filepath.Join(t.TempDir(), "huge.bin")
	if err := os.WriteFile(bigPath, make([]byte, 2<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = mClip.WriteFiles([]string{bigPath})
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEdgeHit, Edge: kvm.EdgeRight, NormPos: 0.5})
	waitForCondition(t, 2*time.Second, func() bool {
		return strings.Contains(m.Status().ClipStatus, "dflink cp")
	}, "oversized clip status note")
	inj1.ClearEvents()
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputKey, Code: kvm.KeyA, Down: true}})
	waitForCondition(t, 2*time.Second, func() bool { return len(inj1.Events()) == 1 }, "kvm input works despite skipped clip file")
}

func TestClipboardFilesRelaySlaveToSlave(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sA, injA, clipA := newTestSlave(t, t.TempDir())
	if err := sA.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer sA.Close()

	sB, _, clipB := newTestSlave(t, t.TempDir())
	if err := sB.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer sB.Close()

	m, _, _ := newTestMaster(t, t.TempDir(), "")
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	tokA := sA.StartPairingWindow(2 * time.Minute).Token
	if _, err := m.Pair(ctx, tokA, sA.ControlAddr(), "-1,0", "slaveA", false); err != nil {
		t.Fatal(err)
	}
	tokB := sB.StartPairingWindow(2 * time.Minute).Token
	if _, err := m.Pair(ctx, tokB, sB.ControlAddr(), "-2,0", "slaveB", false); err != nil {
		t.Fatal(err)
	}

	if err := m.FocusPeer("slaveA"); err != nil {
		t.Fatal(err)
	}
	relaySrc := filepath.Join(t.TempDir(), "relay.txt")
	if err := os.WriteFile(relaySrc, []byte("from-A-to-B"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = clipA.WriteFiles([]string{relaySrc})
	injA.TriggerLeave(kvm.EdgeLeft, 0.5)

	waitForCondition(t, 3*time.Second, func() bool {
		return m.Status().ActiveFocus == "slaveB"
	}, "focus switched slaveA -> slaveB")
	waitForCondition(t, 3*time.Second, func() bool {
		files, _ := clipB.ReadFiles()
		return len(files) == 1 && filepath.Base(files[0]) == "relay.txt"
	}, "clipboard file relayed slaveA -> slaveB")
	bFiles, _ := clipB.ReadFiles()
	got, err := os.ReadFile(bFiles[0])
	if err != nil || string(got) != "from-A-to-B" {
		t.Fatalf("relay mismatch: err=%v body=%q", err, got)
	}
}

func TestCopyCommandPushAndPull(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slaveDir := t.TempDir()
	masterDir := t.TempDir()

	s, _, _ := newTestSlave(t, slaveDir)
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, _, _ := newTestMaster(t, masterDir, s.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	tok := s.StartPairingWindow(2 * time.Minute).Token
	if _, err := m.Pair(ctx, tok, s.ControlAddr(), "right", "pc1", false); err != nil {
		t.Fatal(err)
	}

	localSrc := t.TempDir()
	remoteDst := t.TempDir()
	pullDst := t.TempDir()

	f1 := filepath.Join(localSrc, "hello.txt")
	f2 := filepath.Join(localSrc, "extra.txt")
	subDir := filepath.Join(localSrc, "pkg")
	if err := os.MkdirAll(filepath.Join(subDir, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f1, []byte("hello-copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("extra-copy"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "item.bin"), []byte("pkg-item"), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := CopyOptions{ConfigDir: masterDir, AddrOverride: s.ControlAddr()}

	// Push single file with rename
	renamed := filepath.Join(remoteDst, "renamed.txt")
	sum, err := Copy(ctx, []string{f1}, "pc1:"+renamed, opts)
	if err != nil || sum.FileCount != 1 {
		t.Fatalf("push single rename failed: sum=%+v err=%v", sum, err)
	}
	if b, _ := os.ReadFile(renamed); string(b) != "hello-copy" {
		t.Fatalf("renamed file content mismatch: %q", b)
	}

	// Push nested directory
	if _, err := Copy(ctx, []string{subDir}, "pc1:"+remoteDst+string(filepath.Separator), opts); err != nil {
		t.Fatalf("push dir failed: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(remoteDst, "pkg", "item.bin")); string(b) != "pkg-item" {
		t.Fatalf("pushed dir item mismatch: %q", b)
	}
	if fi, err := os.Stat(filepath.Join(remoteDst, "pkg", "empty")); err != nil || !fi.IsDir() {
		t.Fatalf("expected empty dir on slave")
	}

	// Push multiple files
	multiDst := filepath.Join(remoteDst, "multi")
	if _, err := Copy(ctx, []string{f1, f2}, "pc1:"+multiDst, opts); err != nil {
		t.Fatalf("push multi failed: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(multiDst, "extra.txt")); string(b) != "extra-copy" {
		t.Fatalf("multi push extra.txt mismatch: %q", b)
	}

	// Pull single file
	pulledFile := filepath.Join(pullDst, "got.txt")
	if _, err := Copy(ctx, []string{"pc1:" + renamed}, pulledFile, opts); err != nil {
		t.Fatalf("pull single failed: %v", err)
	}
	if b, _ := os.ReadFile(pulledFile); string(b) != "hello-copy" {
		t.Fatalf("pulled file mismatch: %q", b)
	}

	// Pull nested directory
	if _, err := Copy(ctx, []string{"pc1:" + filepath.Join(remoteDst, "pkg")}, pullDst, opts); err != nil {
		t.Fatalf("pull dir failed: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(pullDst, "pkg", "item.bin")); string(b) != "pkg-item" {
		t.Fatalf("pulled dir item mismatch: %q", b)
	}
}

func TestFileTransferRejectsUntrustedMaster(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, _, _ := newTestSlave(t, t.TempDir())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	evilID, err := crypto.LoadOrCreateIdentity(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	for _, mode := range []string{proto.FileTransferModeClipPush, proto.FileTransferModeCPPull} {
		raw, err := net.DialTimeout("tcp", s.ControlAddr(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		tc := tls.Client(raw, crypto.MasterTLSConfig(evilID, nil))
		if err := tc.Handshake(); err != nil {
			_ = tc.Close()
			t.Fatal(err)
		}
		_ = proto.WriteJSON(tc, proto.FrameFileTransferReq, proto.FileTransferReqMsg{
			Version:    proto.ProtocolVersion,
			Mode:       mode,
			RemotePath: "secret.txt",
		})
		typ, payload, err := proto.ReadFrameLimit(tc, 64<<10)
		_ = tc.Close()
		if err != nil || typ != proto.FrameFileTransferAck {
			t.Fatalf("mode=%s expected FrameFileTransferAck, got typ=%d err=%v", mode, typ, err)
		}
		var ack proto.FileTransferAckMsg
		if err := proto.UnmarshalJSON(payload, &ack); err != nil {
			t.Fatal(err)
		}
		if ack.OK {
			t.Fatalf("mode=%s expected untrusted master to be rejected", mode)
		}
	}
}

func TestLegacyPeerWithoutFileCapabilityFallsBackToText(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, _, sClip := newTestSlave(t, t.TempDir())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, mCap, mClip := newTestMaster(t, t.TempDir(), s.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	tok := s.StartPairingWindow(2 * time.Minute).Token
	peer, err := m.Pair(ctx, tok, s.ControlAddr(), "right", "legacy", false)
	if err != nil {
		t.Fatal(err)
	}

	// Simulate an older v0.1.7 slave that did not advertise CapFileTransfer.
	pc := m.getController(peer.NodeID)
	pc.mu.Lock()
	pc.capabilities = nil
	pc.mu.Unlock()

	f := filepath.Join(t.TempDir(), "should-not-push.txt")
	_ = os.WriteFile(f, []byte("skip-me"), 0o644)
	// Populate BOTH files and text (like macOS Finder) and verify legacy peer falls back to text!
	_ = mClip.WriteFiles([]string{f})
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEdgeHit, Edge: kvm.EdgeRight, NormPos: 0.5})
	waitForCondition(t, 2*time.Second, func() bool { return m.Status().ActiveFocus == "legacy" }, "focus legacy")
	time.Sleep(100 * time.Millisecond)
	if files, _ := sClip.ReadFiles(); len(files) != 0 {
		t.Fatalf("expected no file push to legacy peer, got %v", files)
	}
	_ = m.FocusPeer("local")
	_ = mClip.WriteText("fallback-text")
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEdgeHit, Edge: kvm.EdgeRight, NormPos: 0.5})
	waitForCondition(t, 2*time.Second, func() bool {
		txt, _ := sClip.ReadText()
		return txt == "fallback-text"
	}, "legacy peer text fallback")
}

func TestHotkeyReturnSyncsSlaveClipboardFiles(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, _, sClip := newTestSlave(t, t.TempDir())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, mCap, mClip := newTestMaster(t, t.TempDir(), s.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	tok := s.StartPairingWindow(2 * time.Minute).Token
	if _, err := m.Pair(ctx, tok, s.ControlAddr(), "left", "pc1", false); err != nil {
		t.Fatal(err)
	}
	if err := m.FocusPeer("pc1"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool { return m.Status().ActiveFocus == "pc1" }, "focus pc1")

	src := filepath.Join(t.TempDir(), "hotkey-file.txt")
	if err := os.WriteFile(src, []byte("from-hotkey-return"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = sClip.WriteFiles([]string{src})

	// Return via escape hotkey (sends FrameReleaseAll, not FrameLeave).
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEscape})
	waitForCondition(t, 2*time.Second, func() bool { return m.Status().ActiveFocus == "local" }, "returned local")
	waitForCondition(t, 3*time.Second, func() bool {
		files, _ := mClip.ReadFiles()
		return len(files) == 1 && filepath.Base(files[0]) == "hotkey-file.txt"
	}, "slave clipboard file synced on hotkey return")
	files, _ := mClip.ReadFiles()
	got, err := os.ReadFile(files[0])
	if err != nil || string(got) != "from-hotkey-return" {
		t.Fatalf("content mismatch: err=%v body=%q", err, got)
	}
}

type slowCountingClipboard struct {
	kvm.MockClipboard
	writes atomic.Int32
	delay  time.Duration
}

func (c *slowCountingClipboard) WriteText(text string) error {
	c.writes.Add(1)
	if c.delay > 0 {
		time.Sleep(c.delay)
	}
	return c.MockClipboard.WriteText(text)
}

func TestClipboardTextDedupAndNonBlockingInput(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sDir := t.TempDir()
	scfg, err := config.LoadSlaveConfig(sDir)
	if err != nil {
		t.Fatal(err)
	}
	scfg.Name = "slave-slow-clip"
	scfg.ListenAddr = "127.0.0.1:0"
	if err := config.SaveSlaveConfig(sDir, scfg); err != nil {
		t.Fatal(err)
	}
	inj := kvm.NewMockInjector(1920, 1080)
	sClip := &slowCountingClipboard{delay: 300 * time.Millisecond}
	s, err := slave.New(slave.Options{
		ConfigDir:           sDir,
		DisableIPC:          true,
		DiscoveryListenAddr: "127.0.0.1:0",
		PingInterval:        100 * time.Millisecond,
		PongTimeout:         2 * time.Second,
		Logger:              log.New(io.Discard, "", 0),
		Injector:            inj,
		Clipboard:           sClip,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, mCap, mClip := newTestMaster(t, t.TempDir(), s.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	tok := s.StartPairingWindow(2 * time.Minute).Token
	if _, err := m.Pair(ctx, tok, s.ControlAddr(), "left", "pc1", false); err != nil {
		t.Fatal(err)
	}

	// 1. Slow WriteText (300ms) on Slave MUST NOT block FrameInput arriving right after FrameEnter.
	_ = mClip.WriteText("same-text")
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEdgeHit, Edge: kvm.EdgeLeft, NormPos: 0.5})
	waitForCondition(t, 2*time.Second, func() bool { return m.Status().ActiveFocus == "pc1" }, "focus pc1")
	start := time.Now()
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputKey, Code: kvm.KeyA, Down: true}})
	waitForCondition(t, 200*time.Millisecond, func() bool { return len(inj.Events()) == 1 }, "input delivered while WriteText is sleeping")
	if elapsed := time.Since(start); elapsed >= 250*time.Millisecond {
		t.Fatalf("input was blocked by WriteText: elapsed=%s", elapsed)
	}
	// Wait for the initial WriteText to finish.
	waitForCondition(t, 2*time.Second, func() bool {
		txt, _ := sClip.ReadText()
		return txt == "same-text" && sClip.writes.Load() == 1
	}, "initial clipboard write completed")

	// 2. Repeatedly crossing back and forth with unchanged text must NOT trigger additional WriteText calls.
	for i := 0; i < 3; i++ {
		waitForCondition(t, 2*time.Second, func() bool { return s.Status().RemoteControlled }, "slave received enter")
		inj.TriggerLeave(kvm.EdgeRight, 0.5)
		waitForCondition(t, 2*time.Second, func() bool { return m.Status().ActiveFocus == "local" }, "returned local")
		mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEdgeHit, Edge: kvm.EdgeLeft, NormPos: 0.5})
		waitForCondition(t, 2*time.Second, func() bool { return m.Status().ActiveFocus == "pc1" }, "entered pc1 again")
	}
	time.Sleep(100 * time.Millisecond)
	if got := sClip.writes.Load(); got != 1 {
		t.Fatalf("expected unchanged text clipboard to write only once, got %d writes", got)
	}
}

func TestMasterEdgeMaskAndOvershootCarryOver(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, inj, _ := newTestSlave(t, t.TempDir())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, mCap, _ := newTestMaster(t, t.TempDir(), s.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	// No connected peer yet -> edge mask should be 0.
	waitForCondition(t, 2*time.Second, func() bool {
		return mCap.EdgeMask() == 0
	}, "initial empty edge mask")

	tok := s.StartPairingWindow(2 * time.Minute).Token
	if _, err := m.Pair(ctx, tok, s.ControlAddr(), "left", "pc1", false); err != nil {
		t.Fatal(err)
	}

	// Connected peer at left -> edge mask should contain only EdgeLeft.
	waitForCondition(t, 2*time.Second, func() bool {
		return mCap.EdgeMask() == kvm.EdgeBit(kvm.EdgeLeft)
	}, "edge mask updated to EdgeLeft")

	inj.ClearEvents()
	mCap.Emit(kvm.CaptureEvent{
		Kind:        kvm.CaptureEdgeHit,
		Edge:        kvm.EdgeLeft,
		NormPos:     0.5,
		OvershootDX: -24,
	})
	waitForCondition(t, 2*time.Second, func() bool {
		return m.Status().ActiveFocus == "pc1"
	}, "focus switched to pc1")
	waitForCondition(t, 2*time.Second, func() bool {
		evs := inj.Events()
		return len(evs) == 1 && evs[0].Type == kvm.InputMouseMoveRel && evs[0].DX == -24 && evs[0].DY == 0
	}, "overshoot delta carried over to slave")

	// Disconnecting peer clears master edge mask back to 0.
	if err := m.Disconnect("pc1"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return mCap.EdgeMask() == 0
	}, "edge mask cleared after disconnect")
}

func TestPeerKeyMapConfigAndHotUpdate(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, inj, _ := newTestSlave(t, t.TempDir())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, mCap, _ := newTestMaster(t, t.TempDir(), s.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	km, err := kvm.ParseKeyMapSpec("mac-pos")
	if err != nil {
		t.Fatal(err)
	}
	tok := s.StartPairingWindow(2 * time.Minute).Token
	if _, err := m.PairWithOptions(ctx, PairOptions{
		Token:    tok,
		Addr:     s.ControlAddr(),
		Position: "right",
		Name:     "macbook",
		KeyMap:   km,
	}); err != nil {
		t.Fatal(err)
	}

	if err := m.FocusPeer("macbook"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return m.Status().ActiveFocus == "macbook" && s.Status().RemoteControlled
	}, "focused macbook")

	// Under mac-pos, LeftAlt maps to LeftMeta and LeftMeta maps to LeftAlt.
	inj.ClearEvents()
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputKey, Code: kvm.KeyLeftAlt, Down: true}})
	waitForCondition(t, 2*time.Second, func() bool { return len(inj.Events()) == 1 }, "key injected")
	if got := inj.Events()[0].Code; got != kvm.KeyLeftMeta {
		t.Fatalf("expected LeftAlt remapped to LeftMeta (%d), got %d", kvm.KeyLeftMeta, got)
	}

	// Hot-update to capslock=lctrl while focused.
	customKM, err := kvm.ParseKeyMapSpec("capslock=lctrl")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.SetLayout("macbook", LayoutUpdate{KeyMap: &customKM}); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		cfg := inj.LastConfig()
		return cfg.KeyMap[kvm.KeyCapsLock] == kvm.KeyLeftCtrl && cfg.KeyMap[kvm.KeyLeftAlt] == 0
	}, "hot key_map updated on slave")
	inj.ClearEvents()
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputKey, Code: kvm.KeyCapsLock, Down: true}})
	waitForCondition(t, 2*time.Second, func() bool { return len(inj.Events()) == 1 }, "capslock injected")
	if got := inj.Events()[0].Code; got != kvm.KeyLeftCtrl {
		t.Fatalf("expected CapsLock remapped to LeftCtrl (%d), got %d", kvm.KeyLeftCtrl, got)
	}

	// Clear key_map with empty map.
	empty := map[string]string{}
	if err := m.SetLayout("macbook", LayoutUpdate{KeyMap: &empty}); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return len(inj.LastConfig().KeyMap) == 0
	}, "key_map cleared on slave")
	inj.ClearEvents()
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputKey, Code: kvm.KeyCapsLock, Down: true}})
	waitForCondition(t, 2*time.Second, func() bool { return len(inj.Events()) == 1 }, "unmapped capslock injected")
	if got := inj.Events()[0].Code; got != kvm.KeyCapsLock {
		t.Fatalf("expected unmapped CapsLock (%d), got %d", kvm.KeyCapsLock, got)
	}
}

func TestUnreadySlaveBlocksFocusAndAutoRecovers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slaveDir := t.TempDir()
	scfg, err := config.LoadSlaveConfig(slaveDir)
	if err != nil {
		t.Fatal(err)
	}
	scfg.Name = "slave-linux"
	scfg.ListenAddr = "127.0.0.1:0"
	if err := config.SaveSlaveConfig(slaveDir, scfg); err != nil {
		t.Fatal(err)
	}

	inj := kvm.NewMockInjector(3840, 2400)
	inj.SetStartError(errors.New("open /dev/uinput: permission denied"))
	s, err := slave.New(slave.Options{
		ConfigDir:           slaveDir,
		DisableIPC:          true,
		DiscoveryListenAddr: "127.0.0.1:0",
		PingInterval:        100 * time.Millisecond,
		PongTimeout:         1 * time.Second,
		InputRetryInterval:  40 * time.Millisecond,
		Logger:              log.New(io.Discard, "", 0),
		Injector:            inj,
		Clipboard:           &kvm.MockClipboard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, mCap, _ := newTestMaster(t, t.TempDir(), s.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	pairResp := s.StartPairingWindow(2 * time.Minute)
	if _, err := m.Pair(ctx, pairResp.Token, s.ControlAddr(), "left", "linux-slave", false); err != nil {
		t.Fatalf("pair failed: %v", err)
	}

	st := m.Status()
	if len(st.Peers) != 1 {
		t.Fatalf("expected 1 peer, got %d", len(st.Peers))
	}
	p := st.Peers[0]
	if p.State != "connected" || p.InputReady {
		t.Fatalf("expected connected & input_ready=false, got state=%s input_ready=%v", p.State, p.InputReady)
	}
	if !strings.Contains(p.LastError, "permission denied") {
		t.Fatalf("expected initial last_error to contain 'permission denied', got %q", p.LastError)
	}
	if kvm.HasLeaveEdge(mCap.EdgeMask(), kvm.EdgeLeft) {
		t.Fatalf("expected EdgeLeft to be excluded from edge mask while slave input is unready, mask=%08b", mCap.EdgeMask())
	}

	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEdgeHit, Edge: kvm.EdgeLeft, NormPos: 0.5})
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureSwitchDir, Edge: kvm.EdgeLeft})
	time.Sleep(80 * time.Millisecond)
	if m.Status().ActiveFocus != "local" || mCap.IsRemoteActive() {
		t.Fatalf("expected focus to stay local on edge/hotkey switch when slave unready, focus=%s active=%v", m.Status().ActiveFocus, mCap.IsRemoteActive())
	}

	err = m.FocusPeer("linux-slave")
	if err == nil || !strings.Contains(err.Error(), "input is not ready") || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("expected FocusPeer error describing unready input and cause, got: %v", err)
	}
	if m.Status().ActiveFocus != "local" || mCap.IsRemoteActive() {
		t.Fatalf("expected focus to stay local after rejected FocusPeer")
	}

	// Simulate /dev/uinput permissions becoming available; slave retries and master updates automatically.
	inj.SetStartError(nil)
	waitForCondition(t, 3*time.Second, func() bool {
		cur := m.Status()
		return len(cur.Peers) == 1 && cur.Peers[0].InputReady && cur.Peers[0].LastError == "" && kvm.HasLeaveEdge(mCap.EdgeMask(), kvm.EdgeLeft)
	}, "slave auto-recovery to input_ready=true and EdgeLeft enabled")

	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEdgeHit, Edge: kvm.EdgeLeft, NormPos: 0.5})
	waitForCondition(t, 2*time.Second, func() bool {
		return mCap.IsRemoteActive() && m.Status().ActiveFocus == "linux-slave"
	}, "focus switches to recovered linux-slave")
	mCap.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputKey, Code: kvm.KeyA, Down: true}})
	waitForCondition(t, 2*time.Second, func() bool {
		return len(inj.Events()) >= 1
	}, "input event reaches recovered slave")
}

func TestActivePeerBecomingUnreadySnapsFocusLocal(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, _, _ := newTestSlave(t, t.TempDir())
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	m, mCap, _ := newTestMaster(t, t.TempDir(), s.DiscoveryAddr())
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	pairResp := s.StartPairingWindow(2 * time.Minute)
	peer, err := m.Pair(ctx, pairResp.Token, s.ControlAddr(), "left", "active-linux", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.FocusPeer("active-linux"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 2*time.Second, func() bool {
		return mCap.IsRemoteActive() && m.Status().ActiveFocus == "active-linux"
	}, "focus active on active-linux")

	pc := m.getController(peer.NodeID)
	pc.mu.Lock()
	pc.inputReady = false
	pc.lastError = "device lost"
	pc.mu.Unlock()
	m.router.onPeerInputReadyChanged(peer.NodeID, false)

	waitForCondition(t, 2*time.Second, func() bool {
		return !mCap.IsRemoteActive() && m.Status().ActiveFocus == "local" && !kvm.HasLeaveEdge(mCap.EdgeMask(), kvm.EdgeLeft)
	}, "focus snapped back to local and EdgeLeft cleared when peer became unready")
}

func TestMultiMasterTwoDMesh(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	slaveWin, injWin, _ := newTestSlave(t, t.TempDir())
	if err := slaveWin.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer slaveWin.Close()

	slaveMac, injMac, _ := newTestSlave(t, t.TempDir())
	if err := slaveMac.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer slaveMac.Close()

	masterWin, capWin, _ := newTestMaster(t, t.TempDir(), slaveMac.DiscoveryAddr())
	if err := masterWin.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer masterWin.Close()

	masterUbuntu, capUbuntu, _ := newTestMaster(t, t.TempDir(), slaveWin.DiscoveryAddr())
	if err := masterUbuntu.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer masterUbuntu.Close()

	// masterWin pairs with slaveMac at down (0,-1).
	p1 := slaveMac.StartPairingWindow(2 * time.Minute)
	if _, err := masterWin.Pair(ctx, p1.Token, slaveMac.ControlAddr(), "down", "slave-mac", false); err != nil {
		t.Fatalf("masterWin pair slaveMac failed: %v", err)
	}

	// masterUbuntu pairs with slaveWin at right (1,0) and slaveMac at 1,-1.
	p2 := slaveWin.StartPairingWindow(2 * time.Minute)
	if _, err := masterUbuntu.Pair(ctx, p2.Token, slaveWin.ControlAddr(), "right", "slave-win", false); err != nil {
		t.Fatalf("masterUbuntu pair slaveWin failed: %v", err)
	}
	p3 := slaveMac.StartPairingWindow(2 * time.Minute)
	if _, err := masterUbuntu.Pair(ctx, p3.Token, slaveMac.ControlAddr(), "1,-1", "slave-mac", false); err != nil {
		t.Fatalf("masterUbuntu pair slaveMac failed: %v", err)
	}

	// Confirm both masters stay concurrently connected on slaveMac without kicking each other.
	waitForCondition(t, 2*time.Second, func() bool {
		return len(slaveMac.Status().ConnectedMasters) == 2
	}, "slaveMac has 2 connected masters")
	time.Sleep(250 * time.Millisecond)
	if got := len(slaveMac.Status().ConnectedMasters); got != 2 {
		t.Fatalf("expected 2 connected masters after dwell, got %d", got)
	}
	for _, st := range masterWin.Status().Peers {
		if st.State != "connected" {
			t.Fatalf("expected masterWin peer connected, got %+v", st)
		}
	}
	for _, st := range masterUbuntu.Status().Peers {
		if st.State != "connected" {
			t.Fatalf("expected masterUbuntu peer connected, got %+v", st)
		}
	}

	// masterUbuntu slides EdgeRight -> slaveWin (1,0) -> Leave(EdgeDown) -> slaveMac (1,-1).
	capUbuntu.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEdgeHit, Edge: kvm.EdgeRight, NormPos: 0.5})
	waitForCondition(t, 2*time.Second, func() bool {
		return capUbuntu.IsRemoteActive() && masterUbuntu.Status().ActiveFocus == "slave-win"
	}, "ubuntu focus on slave-win")

	injWin.TriggerLeave(kvm.EdgeDown, 0.5)
	waitForCondition(t, 2*time.Second, func() bool {
		return capUbuntu.IsRemoteActive() && masterUbuntu.Status().ActiveFocus == "slave-mac"
	}, "ubuntu hops from slave-win down to slave-mac")

	capUbuntu.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputKey, Code: kvm.KeyD, Down: true}})
	waitForCondition(t, 2*time.Second, func() bool {
		for _, ev := range injMac.Events() {
			if ev.Type == kvm.InputKey && ev.Code == kvm.KeyD && ev.Down {
				return true
			}
		}
		return false
	}, "ubuntu injects KeyD on slave-mac")

	// slaveMac Leave(EdgeUp) -> hops back to slaveWin (1,0) -> Leave(EdgeLeft) -> returns to ubuntu local.
	injMac.TriggerLeave(kvm.EdgeUp, 0.5)
	waitForCondition(t, 2*time.Second, func() bool {
		return capUbuntu.IsRemoteActive() && masterUbuntu.Status().ActiveFocus == "slave-win"
	}, "ubuntu hops back up to slave-win")

	injWin.TriggerLeave(kvm.EdgeLeft, 0.5)
	waitForCondition(t, 2*time.Second, func() bool {
		return !capUbuntu.IsRemoteActive() && masterUbuntu.Status().ActiveFocus == "local"
	}, "ubuntu returns to local from slave-win")

	// masterWin slides EdgeDown -> slaveMac (0,-1) -> injects KeyE -> Leave(EdgeUp) -> returns local.
	injMac.ClearEvents()
	capWin.Emit(kvm.CaptureEvent{Kind: kvm.CaptureEdgeHit, Edge: kvm.EdgeDown, NormPos: 0.5})
	waitForCondition(t, 2*time.Second, func() bool {
		return capWin.IsRemoteActive() && masterWin.Status().ActiveFocus == "slave-mac"
	}, "win focus on slave-mac")

	capWin.Emit(kvm.CaptureEvent{Kind: kvm.CaptureInput, Input: kvm.InputEvent{Type: kvm.InputKey, Code: kvm.KeyE, Down: true}})
	waitForCondition(t, 2*time.Second, func() bool {
		for _, ev := range injMac.Events() {
			if ev.Type == kvm.InputKey && ev.Code == kvm.KeyE && ev.Down {
				return true
			}
		}
		return false
	}, "win injects KeyE on slave-mac")

	injMac.TriggerLeave(kvm.EdgeUp, 0.5)
	waitForCondition(t, 2*time.Second, func() bool {
		return !capWin.IsRemoteActive() && masterWin.Status().ActiveFocus == "local"
	}, "win returns to local from slave-mac")
}
