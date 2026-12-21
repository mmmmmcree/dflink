package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultControlPort   = 24801
	DefaultDiscoveryPort = 24802
	DefaultMasterIPCPort = 24809
	DefaultSlaveIPCPort  = 24810
)

// PeerRecord stores a paired slave machine on the master side.
type PeerRecord struct {
	NodeID      string `json:"node_id"`
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
	PublicKey   string `json:"public_key"`
	Position    string `json:"position,omitempty"` // left | right | up | down
	SwapCmdCtrl bool   `json:"swap_cmd_ctrl,omitempty"`
	LastIP      string `json:"last_ip,omitempty"`
	ControlPort int    `json:"control_port"`
	Hostname    string `json:"hostname,omitempty"`
	Enabled     bool   `json:"enabled"`
	LastSeen    string `json:"last_seen,omitempty"`
}

// MasterConfig holds persistent master configuration.
type MasterConfig struct {
	Name          string       `json:"name"`
	ControlPort   int          `json:"control_port"`
	DiscoveryPort int          `json:"discovery_port"`
	IPCPort       int          `json:"ipc_port"`
	AutoReconnect bool         `json:"auto_reconnect"`
	ClipboardSync bool         `json:"clipboard_sync"`
	Peers         []PeerRecord `json:"peers"`
}

// TrustedMaster stores a paired master machine on the slave side.
type TrustedMaster struct {
	NodeID      string `json:"node_id"`
	Name        string `json:"name"`
	Fingerprint string `json:"fingerprint"`
	PublicKey   string `json:"public_key"`
	PairedAt    string `json:"paired_at,omitempty"`
}

// SlaveConfig holds persistent slave configuration.
type SlaveConfig struct {
	Name           string          `json:"name"`
	ListenAddr     string          `json:"listen_addr"`
	DiscoveryPort  int             `json:"discovery_port"`
	IPCPort        int             `json:"ipc_port"`
	ClipboardSync  bool            `json:"clipboard_sync"`
	ScreenWidth    int             `json:"screen_width,omitempty"`  // 0 = auto detect
	ScreenHeight   int             `json:"screen_height,omitempty"` // 0 = auto detect
	TrustedMasters []TrustedMaster `json:"trusted_masters"`
}

func defaultHostName() string {
	h, err := os.Hostname()
	if err != nil || strings.TrimSpace(h) == "" {
		return "dflink-node"
	}
	if i := strings.IndexByte(h, '.'); i > 0 {
		h = h[:i]
	}
	return h
}

func applyMasterDefaults(cfg *MasterConfig) {
	if cfg.Name == "" {
		cfg.Name = defaultHostName()
	}
	if cfg.ControlPort <= 0 {
		cfg.ControlPort = DefaultControlPort
	}
	if cfg.DiscoveryPort <= 0 {
		cfg.DiscoveryPort = DefaultDiscoveryPort
	}
	if cfg.IPCPort <= 0 {
		cfg.IPCPort = DefaultMasterIPCPort
	}
	if cfg.Peers == nil {
		cfg.Peers = []PeerRecord{}
	}
	for i := range cfg.Peers {
		if cfg.Peers[i].ControlPort <= 0 {
			cfg.Peers[i].ControlPort = cfg.ControlPort
		}
		cfg.Peers[i].Fingerprint = strings.ToLower(cfg.Peers[i].Fingerprint)
	}
}

func applySlaveDefaults(cfg *SlaveConfig) {
	if cfg.Name == "" {
		cfg.Name = defaultHostName()
	}
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = fmt.Sprintf("0.0.0.0:%d", DefaultControlPort)
	}
	if cfg.DiscoveryPort <= 0 {
		cfg.DiscoveryPort = DefaultDiscoveryPort
	}
	if cfg.IPCPort <= 0 {
		cfg.IPCPort = DefaultSlaveIPCPort
	}
	if cfg.TrustedMasters == nil {
		cfg.TrustedMasters = []TrustedMaster{}
	}
	for i := range cfg.TrustedMasters {
		cfg.TrustedMasters[i].Fingerprint = strings.ToLower(cfg.TrustedMasters[i].Fingerprint)
	}
}

// DefaultMasterConfig returns a MasterConfig with sensible defaults.
func DefaultMasterConfig() *MasterConfig {
	cfg := &MasterConfig{
		AutoReconnect: true,
		ClipboardSync: true,
	}
	applyMasterDefaults(cfg)
	return cfg
}

// DefaultSlaveConfig returns a SlaveConfig with sensible defaults.
func DefaultSlaveConfig() *SlaveConfig {
	cfg := &SlaveConfig{
		ClipboardSync: true,
	}
	applySlaveDefaults(cfg)
	return cfg
}

// LoadMasterConfig loads master.json from configDir, returning defaults if it does not exist.
func LoadMasterConfig(configDir string) (*MasterConfig, error) {
	path := MasterConfigPath(configDir)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultMasterConfig(), nil
		}
		return nil, fmt.Errorf("read master config: %w", err)
	}
	cfg := &MasterConfig{AutoReconnect: true, ClipboardSync: true}
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse master config %s: %w", path, err)
	}
	applyMasterDefaults(cfg)
	return cfg, nil
}

// SaveMasterConfig atomically writes master.json inside configDir.
func SaveMasterConfig(configDir string, cfg *MasterConfig) error {
	applyMasterDefaults(cfg)
	return SaveJSON(MasterConfigPath(configDir), cfg)
}

// LoadSlaveConfig loads slave.json from configDir, returning defaults if it does not exist.
func LoadSlaveConfig(configDir string) (*SlaveConfig, error) {
	path := SlaveConfigPath(configDir)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return DefaultSlaveConfig(), nil
		}
		return nil, fmt.Errorf("read slave config: %w", err)
	}
	cfg := &SlaveConfig{ClipboardSync: true}
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("parse slave config %s: %w", path, err)
	}
	applySlaveDefaults(cfg)
	return cfg, nil
}

// SaveSlaveConfig atomically writes slave.json inside configDir.
func SaveSlaveConfig(configDir string, cfg *SlaveConfig) error {
	applySlaveDefaults(cfg)
	return SaveJSON(SlaveConfigPath(configDir), cfg)
}

// SaveJSON writes v as pretty-printed JSON to path atomically (mode 0600).
// Handles Windows rename overwrite semantics gracefully.
func SaveJSON(path string, v any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal json: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	var renameErr error
	for attempt := 0; attempt < 3; attempt++ {
		renameErr = os.Rename(tmpName, path)
		if renameErr == nil {
			cleanup = false
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	// Windows fallback using backup-swap so an interrupted rename never loses the original file.
	bakPath := path + ".bak"
	_ = os.Remove(bakPath)
	hadOrig := false
	if err := os.Rename(path, bakPath); err == nil {
		hadOrig = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("rename %s -> %s: %w", tmpName, path, renameErr)
	}
	if err2 := os.Rename(tmpName, path); err2 != nil {
		if hadOrig {
			_ = os.Rename(bakPath, path)
		}
		return fmt.Errorf("rename fallback %s -> %s: %w", tmpName, path, err2)
	}
	if hadOrig {
		_ = os.Remove(bakPath)
	}
	cleanup = false
	return nil
}

// UpsertPeer updates an existing peer matched by NodeID or Fingerprint, or appends it.
// Duplicate names belonging to a different NodeID are disambiguated with a short ID suffix.
func (c *MasterConfig) UpsertPeer(p PeerRecord) {
	p.Fingerprint = strings.ToLower(p.Fingerprint)
	if p.ControlPort <= 0 {
		if c.ControlPort > 0 {
			p.ControlPort = c.ControlPort
		} else {
			p.ControlPort = DefaultControlPort
		}
	}
	matchIdx := -1
	for i := range c.Peers {
		if (p.NodeID != "" && c.Peers[i].NodeID == p.NodeID) ||
			(p.Fingerprint != "" && strings.EqualFold(c.Peers[i].Fingerprint, p.Fingerprint)) {
			matchIdx = i
			break
		}
	}
	// Prevent duplicate case-insensitive names across distinct peers.
	if p.Name != "" {
		for i := range c.Peers {
			if i == matchIdx {
				continue
			}
			if strings.EqualFold(c.Peers[i].Name, p.Name) {
				suffix := p.NodeID
				if len(suffix) > 4 {
					suffix = suffix[:4]
				}
				p.Name = p.Name + "-" + suffix
				break
			}
		}
	}
	if matchIdx >= 0 {
		c.Peers[matchIdx] = p
		return
	}
	c.Peers = append(c.Peers, p)
}

// FindPeerByNameOrID looks up a peer by Name (case-insensitive) or NodeID.
func (c *MasterConfig) FindPeerByNameOrID(key string) (int, bool) {
	for i := range c.Peers {
		if c.Peers[i].NodeID == key || strings.EqualFold(c.Peers[i].Name, key) {
			return i, true
		}
	}
	return -1, false
}

// FindPeerByFingerprint looks up a peer by TLS certificate SHA-256 fingerprint.
func (c *MasterConfig) FindPeerByFingerprint(fp string) (int, bool) {
	fp = strings.ToLower(fp)
	for i := range c.Peers {
		if strings.ToLower(c.Peers[i].Fingerprint) == fp {
			return i, true
		}
	}
	return -1, false
}

// RemovePeer deletes a peer by Name or NodeID. Returns true if removed.
func (c *MasterConfig) RemovePeer(key string) bool {
	idx, ok := c.FindPeerByNameOrID(key)
	if !ok {
		return false
	}
	c.Peers = append(c.Peers[:idx], c.Peers[idx+1:]...)
	return true
}

// UpsertTrustedMaster inserts or updates a trusted master matched by NodeID or Fingerprint.
func (c *SlaveConfig) UpsertTrustedMaster(m TrustedMaster) {
	m.Fingerprint = strings.ToLower(m.Fingerprint)
	for i := range c.TrustedMasters {
		if (m.NodeID != "" && c.TrustedMasters[i].NodeID == m.NodeID) ||
			(m.Fingerprint != "" && strings.EqualFold(c.TrustedMasters[i].Fingerprint, m.Fingerprint)) {
			c.TrustedMasters[i] = m
			return
		}
	}
	c.TrustedMasters = append(c.TrustedMasters, m)
}

// FindTrustedMasterByFingerprint returns the matching trusted master if present.
func (c *SlaveConfig) FindTrustedMasterByFingerprint(fp string) (TrustedMaster, bool) {
	fp = strings.ToLower(fp)
	for _, m := range c.TrustedMasters {
		if strings.ToLower(m.Fingerprint) == fp {
			return m, true
		}
	}
	return TrustedMaster{}, false
}

// FindTrustedMasterByID returns the matching trusted master by NodeID.
func (c *SlaveConfig) FindTrustedMasterByID(nodeID string) (TrustedMaster, bool) {
	for _, m := range c.TrustedMasters {
		if m.NodeID == nodeID {
			return m, true
		}
	}
	return TrustedMaster{}, false
}
