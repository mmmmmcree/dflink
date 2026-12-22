package master

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"dflink/internal/config"
	"dflink/internal/crypto"
	"dflink/internal/filexfer"
	"dflink/internal/ipc"
	"dflink/internal/proto"
)

// CopyOptions configures the explicit `dflink cp` streaming transfer fallback.
type CopyOptions struct {
	ConfigDir    string
	AddrOverride string
	OnProgress   filexfer.ProgressFunc
}

// CopySummary reports the outcome of a `dflink cp` transfer.
type CopySummary struct {
	Direction  string // "push" | "pull"
	PeerName   string
	PeerAddr   string
	FileCount  int
	TotalBytes int64
	DestPaths  []string
}

func resolveLivePeerAddr(configDir, peerNodeID string) string {
	cli, err := ipc.NewClient(configDir, "master")
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var st StatusSnapshot
	if err := cli.Get(ctx, "/v1/status", &st); err != nil {
		return ""
	}
	for _, p := range st.Peers {
		if p.NodeID == peerNodeID && p.ConnectedAddr != "" {
			return p.ConnectedAddr
		}
	}
	return ""
}

// Copy performs a direct, unlimited, SHA-256-verified mTLS file/directory copy
// between local paths and a paired slave (`peer:remotePath`), independent of the IPC timeout.
func Copy(ctx context.Context, srcArgs []string, dstArg string, opts CopyOptions) (*CopySummary, error) {
	if len(srcArgs) == 0 || strings.TrimSpace(dstArg) == "" {
		return nil, errors.New("usage: dflink cp <src...> <dst>")
	}

	var remoteSrcCount int
	var srcPeer, srcRemotePath string
	for _, s := range srcArgs {
		p, rp, isRem := filexfer.ParseEndpoint(s)
		if isRem {
			remoteSrcCount++
			srcPeer = p
			srcRemotePath = rp
		}
	}
	dstPeer, dstRemotePath, dstIsRemote := filexfer.ParseEndpoint(dstArg)

	var (
		direction  string
		peerKey    string
		remotePath string
	)
	switch {
	case remoteSrcCount == 0 && dstIsRemote:
		direction = "push"
		peerKey = dstPeer
		remotePath = dstRemotePath
	case remoteSrcCount == 1 && len(srcArgs) == 1 && !dstIsRemote:
		direction = "pull"
		peerKey = srcPeer
		remotePath = srcRemotePath
	case remoteSrcCount > 0 && dstIsRemote:
		return nil, errors.New("remote-to-remote copy is not supported; specify one local side and one remote side")
	case remoteSrcCount > 1:
		return nil, errors.New("only one remote source path is supported per pull command")
	default:
		return nil, errors.New("specify a remote endpoint as <peer>:<path> on either source or destination")
	}

	cfgDir, err := config.DefaultConfigDir(opts.ConfigDir)
	if err != nil {
		return nil, err
	}
	id, err := crypto.LoadOrCreateIdentity(cfgDir)
	if err != nil {
		return nil, err
	}
	cfg, err := config.LoadMasterConfig(cfgDir)
	if err != nil {
		return nil, err
	}
	idx, ok := cfg.FindPeerByNameOrID(peerKey)
	if !ok {
		return nil, fmt.Errorf("peer %q not found in master.json", peerKey)
	}
	peer := cfg.Peers[idx]

	defaultPort := peer.ControlPort
	if defaultPort <= 0 {
		defaultPort = cfg.ControlPort
	}
	if defaultPort <= 0 {
		defaultPort = config.DefaultControlPort
	}

	target := ""
	if strings.TrimSpace(opts.AddrOverride) != "" {
		target = normalizeAddr(opts.AddrOverride, defaultPort)
	} else if live := resolveLivePeerAddr(cfgDir, peer.NodeID); live != "" {
		target = live
	} else if peer.LastIP != "" {
		target = net.JoinHostPort(peer.LastIP, strconv.Itoa(defaultPort))
	}
	if target == "" {
		return nil, fmt.Errorf("no known address for peer %q; pass --addr <ip[:port]>", peer.Name)
	}

	dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
	dialer := &net.Dialer{}
	raw, err := dialer.DialContext(dctx, "tcp", target)
	dcancel()
	if err != nil {
		return nil, fmt.Errorf("dial %s (%s): %w", peer.Name, target, err)
	}
	crypto.SetTCPNoDelay(raw)

	allowed := map[string]struct{}{strings.ToLower(peer.Fingerprint): {}}
	tc := tls.Client(raw, crypto.MasterTLSConfig(id, allowed))
	hctx, hcancel := context.WithTimeout(ctx, 6*time.Second)
	err = tc.HandshakeContext(hctx)
	hcancel()
	if err != nil {
		_ = tc.Close()
		return nil, fmt.Errorf("tls handshake %s (%s): %w", peer.Name, target, err)
	}
	defer tc.Close()

	if direction == "push" {
		plan, err := filexfer.BuildPlan(srcArgs, filexfer.PlanLimits{})
		if err != nil {
			return nil, err
		}
		res, err := filexfer.Push(ctx, tc, proto.FileTransferReqMsg{
			Version:    proto.ProtocolVersion,
			Mode:       proto.FileTransferModeCPPush,
			RemotePath: remotePath,
		}, plan, opts.OnProgress)
		if err != nil {
			return nil, err
		}
		return &CopySummary{
			Direction:  "push",
			PeerName:   peer.Name,
			PeerAddr:   target,
			FileCount:  res.FileCount,
			TotalBytes: res.TotalBytes,
		}, nil
	}

	res, err := filexfer.Pull(ctx, tc, proto.FileTransferReqMsg{
		Version:    proto.ProtocolVersion,
		Mode:       proto.FileTransferModeCPPull,
		RemotePath: remotePath,
	}, dstArg, filexfer.PlanLimits{}, opts.OnProgress)
	if err != nil {
		return nil, err
	}
	return &CopySummary{
		Direction:  "pull",
		PeerName:   peer.Name,
		PeerAddr:   target,
		FileCount:  res.FileCount,
		TotalBytes: res.TotalBytes,
		DestPaths:  res.DestPaths,
	}, nil
}
