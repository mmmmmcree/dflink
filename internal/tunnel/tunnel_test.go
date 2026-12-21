package tunnel

import (
	"context"
	"crypto/tls"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"dflink/internal/crypto"
	"dflink/internal/kvm"
	"dflink/internal/proto"
)

func makeTLSPair(t *testing.T) (*tls.Conn, *tls.Conn) {
	t.Helper()
	mID, err := crypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	sID, err := crypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", crypto.SlaveTLSConfig(sID))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	srvCh := make(chan *tls.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		tc := c.(*tls.Conn)
		if err := tc.Handshake(); err != nil {
			_ = tc.Close()
			return
		}
		srvCh <- tc
	}()

	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cli := tls.Client(raw, crypto.MasterTLSConfig(mID, map[string]struct{}{sID.Fingerprint: {}}))
	if err := cli.Handshake(); err != nil {
		t.Fatal(err)
	}
	srv := <-srvCh
	return cli, srv
}

func TestTunnelKVMFramesAndReset(t *testing.T) {
	cliTLS, srvTLS := makeTLSPair(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gotEnter := make(chan proto.EnterMsg, 1)
	gotInput := make(chan kvm.InputEvent, 1)
	gotClip := make(chan string, 1)
	gotRelease := make(chan struct{}, 1)
	gotLeave := make(chan proto.LeaveMsg, 1)
	var resetCount atomic.Int32

	mSess := NewSession(cliTLS, Options{
		PingInterval: 100 * time.Millisecond,
		PongTimeout:  1 * time.Second,
		SendPings:    true,
		OnLeave: func(msg proto.LeaveMsg) {
			gotLeave <- msg
		},
	})
	sSess := NewSession(srvTLS, Options{
		PingInterval: 100 * time.Millisecond,
		PongTimeout:  1 * time.Second,
		SendPings:    false,
		OnEnter: func(msg proto.EnterMsg) {
			gotEnter <- msg
		},
		OnInput: func(ev kvm.InputEvent) {
			gotInput <- ev
		},
		OnClipboard: func(text string) {
			gotClip <- text
		},
		OnReleaseAll: func() {
			gotRelease <- struct{}{}
		},
		OnCmdReset: func(msg proto.CmdResetMsg) proto.CmdResultMsg {
			resetCount.Add(1)
			return proto.CmdResultMsg{OK: true, Message: "reset ok", InputReady: true}
		},
	})

	go func() { _ = mSess.Run(ctx) }()
	go func() { _ = sSess.Run(ctx) }()

	if err := mSess.SendEnter(proto.EnterMsg{Edge: "left", Pos: 0.3, ReturnEdge: "left", SwapCmdCtrl: true}); err != nil {
		t.Fatal(err)
	}
	if err := mSess.SendClipboard("hello-clip"); err != nil {
		t.Fatal(err)
	}
	if err := mSess.SendInput(kvm.InputEvent{Type: kvm.InputKey, Code: kvm.KeyC, Down: true}); err != nil {
		t.Fatal(err)
	}
	if err := mSess.SendReleaseAll(); err != nil {
		t.Fatal(err)
	}
	if err := sSess.SendLeave(proto.LeaveMsg{Edge: "left", Pos: 0.3}); err != nil {
		t.Fatal(err)
	}

	if e := <-gotEnter; e.Edge != "left" || !e.SwapCmdCtrl {
		t.Fatalf("unexpected enter: %+v", e)
	}
	if c := <-gotClip; c != "hello-clip" {
		t.Fatalf("unexpected clipboard: %q", c)
	}
	if ev := <-gotInput; ev.Type != kvm.InputKey || ev.Code != kvm.KeyC || !ev.Down {
		t.Fatalf("unexpected input event: %+v", ev)
	}
	select {
	case <-gotRelease:
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for release_all")
	}
	if l := <-gotLeave; l.Edge != "left" {
		t.Fatalf("unexpected leave: %+v", l)
	}

	res, err := mSess.SendReset(ctx, true)
	if err != nil || !res.OK || !res.InputReady || resetCount.Load() != 1 {
		t.Fatalf("SendReset failed: res=%+v err=%v count=%d", res, err, resetCount.Load())
	}
}

func TestHeartbeatTimeoutClosesDeadLink(t *testing.T) {
	cliTLS, srvTLS := makeTLSPair(t)
	defer srvTLS.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sess := NewSession(cliTLS, Options{
		PingInterval: 50 * time.Millisecond,
		PongTimeout:  160 * time.Millisecond,
		SendPings:    true,
	})
	start := time.Now()
	err := sess.Run(ctx)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected timeout error")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("heartbeat timeout took too long: %v", elapsed)
	}
}

func TestSlaveSideTimeoutAndCloseUnblocks(t *testing.T) {
	cliTLS, srvTLS := makeTLSPair(t)
	defer cliTLS.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srvSess := NewSession(srvTLS, Options{
		PingInterval: 40 * time.Millisecond,
		PongTimeout:  140 * time.Millisecond,
		SendPings:    false,
	})
	err := srvSess.Run(ctx)
	if err == nil {
		t.Fatalf("expected slave-side heartbeat timeout")
	}

	// Verify Close returns quickly even when no reader drains peer.
	c2, s2 := makeTLSPair(t)
	defer s2.Close()
	sess2 := NewSession(c2, Options{WriteTimeout: 5 * time.Second})
	go func() { _ = sess2.Run(ctx) }()
	start := time.Now()
	sess2.Close(nil)
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("Close blocked too long: %v", time.Since(start))
	}
}
