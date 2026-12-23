package proto

import (
	"fmt"
	"sort"
	"strings"
)

const ProtocolVersion = 2

const (
	CapFileTransfer = "file_transfer"

	FileTransferModeClipPush = "clip_push"
	FileTransferModeClipPull = "clip_pull"
	FileTransferModeCPPush   = "cp_push"
	FileTransferModeCPPull   = "cp_pull"
)

// HasCapability reports whether cap is present in caps.
func HasCapability(caps []string, cap string) bool {
	for _, c := range caps {
		if c == cap {
			return true
		}
	}
	return false
}

type HelloMsg struct {
	Version      int      `json:"version"`
	NodeID       string   `json:"node_id"`
	Name         string   `json:"name"`
	HardReset    bool     `json:"hard_reset,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
}

type HelloAckMsg struct {
	OK           bool     `json:"ok"`
	Version      int      `json:"version"`
	AppVersion   string   `json:"app_version,omitempty"`
	NodeID       string   `json:"node_id"`
	Name         string   `json:"name"`
	Hostname     string   `json:"hostname,omitempty"`
	OS           string   `json:"os"`
	ScreenWidth  int      `json:"screen_width"`
	ScreenHeight int      `json:"screen_height"`
	CoordScale   float64  `json:"coord_scale,omitempty"`
	InputReady   bool     `json:"input_ready"`
	Elevated     *bool    `json:"elevated,omitempty"`
	System       *bool    `json:"system,omitempty"`
	Capabilities []string `json:"capabilities,omitempty"`
	ErrorMessage string   `json:"error,omitempty"`
}

type EnterMsg struct {
	Edge         string            `json:"edge"`                  // edge crossed on slave (left|right|up|down)
	Pos          float64           `json:"pos"`                   // normalized 0..1 coordinate along edge
	ReturnEdge   string            `json:"return_edge"`           // legacy single edge on slave that returns to master
	LeaveEdges   []string          `json:"leave_edges,omitempty"` // all connected neighbor edges on slave
	SwapCmdCtrl  bool              `json:"swap_cmd_ctrl,omitempty"`
	KeyMap       map[string]string `json:"key_map,omitempty"`
	MouseScale   float64           `json:"mouse_scale,omitempty"`
	ScrollScale  float64           `json:"scroll_scale,omitempty"`
	InvertScroll bool              `json:"invert_scroll,omitempty"`
	Seq          uint64            `json:"seq,omitempty"`
}

type InputConfigMsg struct {
	LeaveEdges   []string          `json:"leave_edges,omitempty"`
	SwapCmdCtrl  bool              `json:"swap_cmd_ctrl,omitempty"`
	KeyMap       map[string]string `json:"key_map,omitempty"`
	MouseScale   float64           `json:"mouse_scale,omitempty"`
	ScrollScale  float64           `json:"scroll_scale,omitempty"`
	InvertScroll bool              `json:"invert_scroll,omitempty"`
}

type LeaveMsg struct {
	Edge string  `json:"edge"` // edge crossed on slave (left|right|up|down)
	Pos  float64 `json:"pos"`  // normalized 0..1 coordinate along edge
	Seq  uint64  `json:"seq,omitempty"`
}

type ScreenInfoMsg struct {
	Width      int     `json:"width"`
	Height     int     `json:"height"`
	OS         string  `json:"os"`
	CoordScale float64 `json:"coord_scale,omitempty"`
}

type CmdResetMsg struct {
	RequestID uint64 `json:"request_id"`
	Hard      bool   `json:"hard"`
}

type CmdResultMsg struct {
	RequestID  uint64 `json:"request_id"`
	OK         bool   `json:"ok"`
	Message    string `json:"message,omitempty"`
	InputReady bool   `json:"input_ready"`
}

type StatusMsg struct {
	InputReady   bool   `json:"input_ready"`
	ScreenWidth  int    `json:"screen_width,omitempty"`
	ScreenHeight int    `json:"screen_height,omitempty"`
	Elevated     *bool  `json:"elevated,omitempty"`
	System       *bool  `json:"system,omitempty"`
	LastError    string `json:"last_error,omitempty"`
	ClipStatus   string `json:"clip_status,omitempty"`
}

type ClipFilesOfferMsg struct {
	TransferID string   `json:"transfer_id"`
	Signature  string   `json:"signature"`
	FileCount  int      `json:"file_count"`
	TotalBytes int64    `json:"total_bytes"`
	TopNames   []string `json:"top_names,omitempty"`
}

type FileTransferReqMsg struct {
	Version    int    `json:"version"`
	Mode       string `json:"mode"`
	TransferID string `json:"transfer_id,omitempty"`
	Signature  string `json:"signature,omitempty"`
	RemotePath string `json:"remote_path,omitempty"`
	FileCount  int    `json:"file_count,omitempty"`
	TotalBytes int64  `json:"total_bytes,omitempty"`
	SingleFile bool   `json:"single_file,omitempty"`
	RootName   string `json:"root_name,omitempty"`
}

type FileTransferAckMsg struct {
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
	FileCount  int    `json:"file_count,omitempty"`
	TotalBytes int64  `json:"total_bytes,omitempty"`
	SingleFile bool   `json:"single_file,omitempty"`
	RootName   string `json:"root_name,omitempty"`
}

type FileEntryMsg struct {
	RelPath string `json:"rel_path"`
	IsDir   bool   `json:"is_dir,omitempty"`
	Size    int64  `json:"size,omitempty"`
	Mode    uint32 `json:"mode,omitempty"`
	ModTime int64  `json:"mod_time,omitempty"`
}

type FileEntryDoneMsg struct {
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type FileBatchDoneMsg struct {
	OK         bool   `json:"ok"`
	FileCount  int    `json:"file_count"`
	TotalBytes int64  `json:"total_bytes"`
	Error      string `json:"error,omitempty"`
}

type FileBatchAckMsg struct {
	OK         bool   `json:"ok"`
	FileCount  int    `json:"file_count"`
	TotalBytes int64  `json:"total_bytes"`
	Error      string `json:"error,omitempty"`
}

type PairReqMsg struct {
	MasterNodeID string `json:"master_node_id"`
	MasterName   string `json:"master_name"`
	MAC          string `json:"mac"` // hex HMAC-SHA256 bound to EKM
}

type PairAckMsg struct {
	OK          bool   `json:"ok"`
	SlaveNodeID string `json:"slave_node_id,omitempty"`
	SlaveName   string `json:"slave_name,omitempty"`
	Hostname    string `json:"hostname,omitempty"`
	OS          string `json:"os,omitempty"`
	ControlPort int    `json:"control_port,omitempty"`
	MAC         string `json:"mac,omitempty"` // hex HMAC-SHA256 bound to EKM
	Error       string `json:"error,omitempty"`
}

const (
	DiscoveryTypeDiscover     = "discover"
	DiscoveryTypeAnnounce     = "announce"
	DiscoveryTypePairDiscover = "pair_discover"
	DiscoveryTypePairAnnounce = "pair_announce"
)

// DiscoveryPacket is exchanged over LAN UDP broadcast for zero-IP discovery and pairing.
type DiscoveryPacket struct {
	Type         string   `json:"type"`
	NodeID       string   `json:"node_id,omitempty"`
	TargetNodeID string   `json:"target_node_id,omitempty"`
	Name         string   `json:"name,omitempty"`
	Hostname     string   `json:"hostname,omitempty"`
	OS           string   `json:"os,omitempty"`
	ControlPort  int      `json:"control_port,omitempty"`
	IPs          []string `json:"ips,omitempty"`
	Nonce        string   `json:"nonce"`
	Timestamp    int64    `json:"timestamp"`
	Sig          string   `json:"sig,omitempty"` // base64 Ed25519 signature (discover/announce)
	MAC          string   `json:"mac,omitempty"` // hex HMAC-SHA256 (pair_discover/pair_announce)
}

// DiscoverySignBytes returns the canonical length-prefixed byte representation covered by Sig or MAC
// (prevents delimiter injection).
func (p DiscoveryPacket) DiscoverySignBytes() []byte {
	ips := append([]string(nil), p.IPs...)
	sort.Strings(ips)
	fields := []string{
		"dflink-disc-v2",
		p.Type,
		p.NodeID,
		p.TargetNodeID,
		p.Name,
		p.Hostname,
		p.OS,
		fmt.Sprintf("%d", p.ControlPort),
		strings.Join(ips, ","),
		p.Nonce,
		fmt.Sprintf("%d", p.Timestamp),
	}
	var b strings.Builder
	for _, f := range fields {
		fmt.Fprintf(&b, "%d:%s;", len(f), f)
	}
	return []byte(b.String())
}
