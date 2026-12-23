package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultControlPort      = 24801
	DefaultDiscoveryPort    = 24802
	DefaultMasterIPCPort    = 24809
	DefaultSlaveIPCPort     = 24810
	DefaultClipFileMaxMB    = 512
	DefaultClipFileMaxFiles = 2000
)

// PeerRecord stores a paired slave machine on the master side.
type PeerRecord struct {
	NodeID       string            `json:"node_id"`
	Name         string            `json:"name"`
	Fingerprint  string            `json:"fingerprint"`
	PublicKey    string            `json:"public_key"`
	Position     string            `json:"position,omitempty"` // canonical "(x,y)" or legacy left|right|up|down
	PosX         *int              `json:"pos_x,omitempty"`
	PosY         *int              `json:"pos_y,omitempty"`
	SwapCmdCtrl  bool              `json:"swap_cmd_ctrl,omitempty"`
	KeyMap       map[string]string `json:"key_map,omitempty"`
	MouseScale   float64           `json:"mouse_scale,omitempty"`   // 0 = auto (1.0x multiplier on auto DPI scale)
	ScrollScale  float64           `json:"scroll_scale,omitempty"`  // 0 = 1.0x default
	InvertScroll bool              `json:"invert_scroll,omitempty"` // invert wheel direction
	LastIP       string            `json:"last_ip,omitempty"`
	ControlPort  int               `json:"control_port"`
	Hostname     string            `json:"hostname,omitempty"`
	Enabled      bool              `json:"enabled"`
	LastSeen     string            `json:"last_seen,omitempty"`
}

// FormatCoord formats grid coordinates as "(x,y)".
func FormatCoord(x, y int) string {
	return fmt.Sprintf("(%d,%d)", x, y)
}

// ParsePosition parses either a direction alias (left|right|up|down) or a 2D coordinate
// ("x,y", "(x,y)", "x:y") relative to Master at (0,0).
// Right is (+1,0), left is (-1,0), up is (0,+1), down is (0,-1).
func ParsePosition(s string) (x, y int, canonical string, err error) {
	raw := strings.ToLower(strings.TrimSpace(s))
	switch raw {
	case "left":
		return -1, 0, FormatCoord(-1, 0), nil
	case "right":
		return 1, 0, FormatCoord(1, 0), nil
	case "up", "top":
		return 0, 1, FormatCoord(0, 1), nil
	case "down", "bottom":
		return 0, -1, FormatCoord(0, -1), nil
	}
	trimmed := strings.TrimSpace(raw)
	if strings.HasPrefix(trimmed, "(") && strings.HasSuffix(trimmed, ")") {
		trimmed = strings.TrimSpace(trimmed[1 : len(trimmed)-1])
	}
	sep := ","
	if !strings.Contains(trimmed, ",") && strings.Contains(trimmed, ":") {
		sep = ":"
	}
	parts := strings.Split(trimmed, sep)
	if len(parts) != 2 {
		return 0, 0, "", fmt.Errorf("invalid position %q (expected left|right|up|down or x,y)", s)
	}
	px, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	py, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil {
		return 0, 0, "", fmt.Errorf("invalid position %q (expected integer x,y coordinates)", s)
	}
	if px == 0 && py == 0 {
		return 0, 0, "", errors.New("coordinate (0,0) is reserved for master")
	}
	if px < -100 || px > 100 || py < -100 || py > 100 {
		return 0, 0, "", fmt.Errorf("coordinate (%d,%d) out of range [-100,100]", px, py)
	}
	return px, py, FormatCoord(px, py), nil
}

// Coord returns the peer's 2D grid coordinate relative to Master at (0,0).
func (p PeerRecord) Coord() (int, int) {
	if p.PosX != nil && p.PosY != nil && (*p.PosX != 0 || *p.PosY != 0) {
		return *p.PosX, *p.PosY
	}
	if x, y, _, err := ParsePosition(p.Position); err == nil {
		return x, y
	}
	return 1, 0
}

// SetCoord updates PosX, PosY, and canonical Position string.
func (p *PeerRecord) SetCoord(x, y int) {
	px, py := x, y
	p.PosX = &px
	p.PosY = &py
	p.Position = FormatCoord(x, y)
}

// NormalizePeerCoords migrates legacy direction strings and populates PosX/PosY/Position.
func NormalizePeerCoords(p *PeerRecord) {
	x, y := p.Coord()
	p.SetCoord(x, y)
}

// MasterConfig holds persistent master configuration.
type MasterConfig struct {
	Name             string       `json:"name"`
	ControlPort      int          `json:"control_port"`
	DiscoveryPort    int          `json:"discovery_port"`
	IPCPort          int          `json:"ipc_port"`
	AutoReconnect    bool         `json:"auto_reconnect"`
	ClipboardSync    bool         `json:"clipboard_sync"`
	ClipFileMaxMB    int          `json:"clip_file_max_mb,omitempty"`    // 0 = default 512 MiB, <0 = disabled
	ClipFileMaxFiles int          `json:"clip_file_max_files,omitempty"` // 0 = default 2000
	Peers            []PeerRecord `json:"peers"`
}

func effectiveClipFileMaxBytes(enabled bool, maxMB int) int64 {
	if !enabled || maxMB < 0 {
		return 0
	}
	if maxMB == 0 {
		return int64(DefaultClipFileMaxMB) << 20
	}
	return int64(maxMB) << 20
}

func effectiveClipFileMaxFiles(maxFiles int) int {
	if maxFiles <= 0 {
		return DefaultClipFileMaxFiles
	}
	return maxFiles
}

// EffectiveClipFileMaxBytes returns the automatic clipboard file transfer size cap in bytes (0 = disabled).
func (c *MasterConfig) EffectiveClipFileMaxBytes() int64 {
	if c == nil {
		return 0
	}
	return effectiveClipFileMaxBytes(c.ClipboardSync, c.ClipFileMaxMB)
}

// EffectiveClipFileMaxFiles returns the automatic clipboard file count cap.
func (c *MasterConfig) EffectiveClipFileMaxFiles() int {
	if c == nil {
		return DefaultClipFileMaxFiles
	}
	return effectiveClipFileMaxFiles(c.ClipFileMaxFiles)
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
	Name             string          `json:"name"`
	ListenAddr       string          `json:"listen_addr"`
	DiscoveryPort    int             `json:"discovery_port"`
	IPCPort          int             `json:"ipc_port"`
	ClipboardSync    bool            `json:"clipboard_sync"`
	ClipFileMaxMB    int             `json:"clip_file_max_mb,omitempty"`    // 0 = default 512 MiB, <0 = disabled
	ClipFileMaxFiles int             `json:"clip_file_max_files,omitempty"` // 0 = default 2000
	ScreenWidth      int             `json:"screen_width,omitempty"`        // 0 = auto detect
	ScreenHeight     int             `json:"screen_height,omitempty"`       // 0 = auto detect
	TrustedMasters   []TrustedMaster `json:"trusted_masters"`
}

// EffectiveClipFileMaxBytes returns the automatic clipboard file transfer size cap in bytes (0 = disabled).
func (c *SlaveConfig) EffectiveClipFileMaxBytes() int64 {
	if c == nil {
		return 0
	}
	return effectiveClipFileMaxBytes(c.ClipboardSync, c.ClipFileMaxMB)
}

// EffectiveClipFileMaxFiles returns the automatic clipboard file count cap.
func (c *SlaveConfig) EffectiveClipFileMaxFiles() int {
	if c == nil {
		return DefaultClipFileMaxFiles
	}
	return effectiveClipFileMaxFiles(c.ClipFileMaxFiles)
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
		if len(cfg.Peers[i].KeyMap) > 0 {
			norm := make(map[string]string, len(cfg.Peers[i].KeyMap))
			for k, v := range cfg.Peers[i].KeyMap {
				nk := strings.ToLower(strings.TrimSpace(k))
				nv := strings.ToLower(strings.TrimSpace(v))
				if nk != "" && nv != "" {
					norm[nk] = nv
				}
			}
			if len(norm) > 0 {
				cfg.Peers[i].KeyMap = norm
			} else {
				cfg.Peers[i].KeyMap = nil
			}
		} else {
			cfg.Peers[i].KeyMap = nil
		}
		NormalizePeerCoords(&cfg.Peers[i])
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

// RenameOverwrite atomically replaces finalPath with tmpPath, retrying briefly and
// falling back to a backup-swap on Windows where os.Rename cannot overwrite existing files.
func RenameOverwrite(tmpPath, finalPath string) error {
	var renameErr error
	for attempt := 0; attempt < 3; attempt++ {
		renameErr = os.Rename(tmpPath, finalPath)
		if renameErr == nil {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	bakPath := finalPath + ".bak"
	_ = os.Remove(bakPath)
	hadOrig := false
	if err := os.Rename(finalPath, bakPath); err == nil {
		hadOrig = true
	} else if !errors.Is(err, os.ErrNotExist) {
		bakPath = fmt.Sprintf("%s.bak.%d", finalPath, time.Now().UnixNano())
		if err2 := os.Rename(finalPath, bakPath); err2 == nil {
			hadOrig = true
		} else {
			return fmt.Errorf("rename %s -> %s: %w (backup err: %v)", tmpPath, finalPath, renameErr, err2)
		}
	}
	if err2 := os.Rename(tmpPath, finalPath); err2 != nil {
		if hadOrig {
			_ = os.Rename(bakPath, finalPath)
		}
		return fmt.Errorf("rename fallback %s -> %s: %w", tmpPath, finalPath, err2)
	}
	if hadOrig {
		_ = os.Remove(bakPath) // best effort on Windows if target was a running exe
	}
	return nil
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

	if err := RenameOverwrite(tmpName, path); err != nil {
		return err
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
