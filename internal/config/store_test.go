package config

import (
	"os"
	"testing"
)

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

func TestParsePositionAndCoords(t *testing.T) {
	cases := []struct {
		in    string
		x, y  int
		canon string
	}{
		{"left", -1, 0, "(-1,0)"},
		{"right", 1, 0, "(1,0)"},
		{"up", 0, 1, "(0,1)"},
		{"down", 0, -1, "(0,-1)"},
		{"-1,0", -1, 0, "(-1,0)"},
		{"(2, -3)", 2, -3, "(2,-3)"},
		{"0:2", 0, 2, "(0,2)"},
	}
	for _, tc := range cases {
		x, y, c, err := ParsePosition(tc.in)
		if err != nil {
			t.Errorf("ParsePosition(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if x != tc.x || y != tc.y || c != tc.canon {
			t.Errorf("ParsePosition(%q) = (%d,%d,%q), want (%d,%d,%q)", tc.in, x, y, c, tc.x, tc.y, tc.canon)
		}
	}
	for _, bad := range []string{"0,0", "(0,0)", "101,0", "abc", "1,2,3"} {
		if _, _, _, err := ParsePosition(bad); err == nil {
			t.Errorf("ParsePosition(%q) expected error, got nil", bad)
		}
	}
}

func TestMasterConfigLegacyPositionMigrationAndScaleRoundTrip(t *testing.T) {
	dir := t.TempDir()
	raw := `{
  "name": "legacy-master",
  "peers": [
    {
      "node_id": "node1",
      "name": "mac",
      "fingerprint": "aabb",
      "public_key": "pub",
      "position": "left",
      "mouse_scale": 1.25,
      "scroll_scale": 1.5,
      "invert_scroll": true,
      "enabled": true
    }
  ]
}`
	if err := os.WriteFile(MasterConfigPath(dir), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadMasterConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.Peers[0]
	x, y := p.Coord()
	if x != -1 || y != 0 || p.Position != "(-1,0)" {
		t.Fatalf("legacy position not migrated properly: x=%d y=%d pos=%q", x, y, p.Position)
	}
	if p.MouseScale != 1.25 || p.ScrollScale != 1.5 || !p.InvertScroll {
		t.Fatalf("scale fields not preserved: %+v", p)
	}
}
