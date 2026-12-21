package crypto

import (
	"crypto/tls"
	"net"
	"testing"
)

func TestIdentityPersistenceAndSignature(t *testing.T) {
	dir := t.TempDir()
	id1, err := LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatalf("create identity: %v", err)
	}
	id2, err := LoadOrCreateIdentity(dir)
	if err != nil {
		t.Fatalf("reload identity: %v", err)
	}
	if id1.NodeID != id2.NodeID || id1.Fingerprint != id2.Fingerprint {
		t.Fatalf("identity mismatch after reload")
	}

	msg := []byte("dflink-discovery-test")
	sig := Sign(id1.PrivateKey, msg)
	if !Verify(id2.PublicKey, msg, sig) {
		t.Fatalf("signature verify failed")
	}
	if Verify(id2.PublicKey, []byte("tampered"), sig) {
		t.Fatalf("tampered message should not verify")
	}
}

func TestMTLSHandshakePinnedAndEKM(t *testing.T) {
	master, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	slave, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	other, err := GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", SlaveTLSConfig(slave))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	done := make(chan []byte, 1)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				tc := conn.(*tls.Conn)
				if err := tc.Handshake(); err != nil {
					return
				}
				ekm, err := ExportPairChannelBinding(tc)
				if err != nil {
					return
				}
				select {
				case done <- ekm:
				default:
				}
			}(c)
		}
	}()

	// Trusted pin succeeds
	trusted := map[string]struct{}{slave.Fingerprint: {}}
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	mc := tls.Client(raw, MasterTLSConfig(master, trusted))
	if err := mc.Handshake(); err != nil {
		t.Fatalf("trusted handshake failed: %v", err)
	}
	clientEKM, err := ExportPairChannelBinding(mc)
	if err != nil {
		t.Fatal(err)
	}
	serverEKM := <-done
	_ = mc.Close()

	token := GeneratePairToken()
	macC := ComputePairMAC(token, "master", clientEKM, master.Fingerprint, slave.Fingerprint)
	macS := ComputePairMAC(token, "master", serverEKM, master.Fingerprint, slave.Fingerprint)
	if !EqualMAC(macC, macS) {
		t.Fatalf("EKM-bound pairing MAC mismatch")
	}

	// Wrong pin must fail handshake
	wrongPin := map[string]struct{}{other.Fingerprint: {}}
	raw2, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	mc2 := tls.Client(raw2, MasterTLSConfig(master, wrongPin))
	if err := mc2.Handshake(); err == nil {
		_ = mc2.Close()
		t.Fatalf("expected untrusted slave fingerprint to be rejected")
	}
	_ = mc2.Close()
}
