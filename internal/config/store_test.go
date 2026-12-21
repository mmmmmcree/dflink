package config

import "testing"

func TestMasterConfigRoundTripAndDefaults(t *testing.T) {
	dir := t.TempDir()

	cfg, err := LoadMasterConfig(dir)
	if err != nil {
		t.Fatalf("LoadMasterConfig missing file failed: %v", err)
	}
	if cfg.ControlPort != DefaultControlPort || cfg.DiscoveryPort != DefaultDiscoveryPort {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
	if !cfg.AutoReconnect || !cfg.ClipboardSync {
		t.Fatalf("expected AutoReconnect=true and ClipboardSync=true by default")
	}

	cfg.UpsertPeer(PeerRecord{
		NodeID:      "abcdef0123456789",
		Name:        "MacBook",
		Fingerprint: "AABBCCDD",
		PublicKey:   "pub1",
		Position:    "right",
		SwapCmdCtrl: true,
		LastIP:      "192.168.1.20",
		Enabled:     true,
	})
	if err := SaveMasterConfig(dir, cfg); err != nil {
		t.Fatalf("SaveMasterConfig failed: %v", err)
	}

	// Overwrite save test (important on Windows)
	cfg.Peers[0].LastIP = "192.168.1.21"
	if err := SaveMasterConfig(dir, cfg); err != nil {
		t.Fatalf("second SaveMasterConfig failed: %v", err)
	}

	loaded, err := LoadMasterConfig(dir)
	if err != nil {
		t.Fatalf("reload failed: %v", err)
	}
	if len(loaded.Peers) != 1 {
		t.Fatalf("expected 1 peer, got %d", len(loaded.Peers))
	}
	if idx, ok := loaded.FindPeerByNameOrID("macbook"); !ok || idx != 0 {
		t.Fatalf("FindPeerByNameOrID failed")
	}
	if idx, ok := loaded.FindPeerByFingerprint("aabbccdd"); !ok || idx != 0 {
		t.Fatalf("FindPeerByFingerprint failed")
	}
	if !loaded.Peers[0].SwapCmdCtrl || loaded.Peers[0].LastIP != "192.168.1.21" {
		t.Fatalf("unexpected peer state: %+v", loaded.Peers[0])
	}
	if !loaded.RemovePeer("MacBook") || len(loaded.Peers) != 0 {
		t.Fatalf("RemovePeer failed")
	}
}

func TestSlaveConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()

	cfg, err := LoadSlaveConfig(dir)
	if err != nil {
		t.Fatalf("LoadSlaveConfig missing file failed: %v", err)
	}
	if cfg.DiscoveryPort != DefaultDiscoveryPort || !cfg.ClipboardSync {
		t.Fatalf("unexpected slave defaults: %+v", cfg)
	}
	cfg.UpsertTrustedMaster(TrustedMaster{
		NodeID:      "1111222233334444",
		Name:        "Workstation",
		Fingerprint: "DEADBEEF",
		PublicKey:   "pubmaster",
	})
	if err := SaveSlaveConfig(dir, cfg); err != nil {
		t.Fatalf("SaveSlaveConfig failed: %v", err)
	}

	loaded, err := LoadSlaveConfig(dir)
	if err != nil {
		t.Fatalf("reload slave failed: %v", err)
	}
	m, ok := loaded.FindTrustedMasterByFingerprint("deadbeef")
	if !ok || m.Name != "Workstation" {
		t.Fatalf("FindTrustedMasterByFingerprint failed: %+v %v", m, ok)
	}
	m2, ok := loaded.FindTrustedMasterByID("1111222233334444")
	if !ok || m2.Fingerprint != "deadbeef" {
		t.Fatalf("FindTrustedMasterByID failed: %+v %v", m2, ok)
	}
}
