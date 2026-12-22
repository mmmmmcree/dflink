package filexfer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"dflink/internal/proto"
)

// TransferResult summarizes a completed Push or Pull operation.
type TransferResult struct {
	FileCount  int
	TotalBytes int64
	DestPaths  []string
}

func sendReqReadAck(ctx context.Context, conn net.Conn, req proto.FileTransferReqMsg) (proto.FileTransferAckMsg, error) {
	stopWatch := watchCancel(ctx, conn)
	defer stopWatch()

	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err := proto.WriteJSON(conn, proto.FrameFileTransferReq, req); err != nil {
		return proto.FileTransferAckMsg{}, err
	}
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	typ, payload, err := proto.ReadFrameLimit(conn, 64<<10)
	if err != nil {
		return proto.FileTransferAckMsg{}, fmt.Errorf("read file transfer ack: %w", err)
	}
	if typ != proto.FrameFileTransferAck {
		return proto.FileTransferAckMsg{}, fmt.Errorf("unexpected frame %d waiting for file transfer ack", typ)
	}
	var ack proto.FileTransferAckMsg
	if err := proto.UnmarshalJSON(payload, &ack); err != nil {
		return proto.FileTransferAckMsg{}, err
	}
	if !ack.OK {
		if ack.Error != "" {
			return ack, errors.New(ack.Error)
		}
		return ack, errors.New("peer rejected file transfer request")
	}
	return ack, nil
}

// Push negotiates a push request (clip_push or cp_push) and streams plan over conn.
func Push(ctx context.Context, conn net.Conn, req proto.FileTransferReqMsg, plan *Plan, onProgress ProgressFunc) (*TransferResult, error) {
	if req.Version == 0 {
		req.Version = proto.ProtocolVersion
	}
	req.FileCount = plan.FileCount
	req.TotalBytes = plan.TotalBytes
	req.SingleFile = plan.SingleFile
	req.RootName = plan.RootName
	if req.Signature == "" {
		req.Signature = plan.Signature
	}

	if _, err := sendReqReadAck(ctx, conn, req); err != nil {
		return nil, err
	}
	if err := SendPlan(ctx, conn, plan, onProgress); err != nil {
		return nil, err
	}
	return &TransferResult{
		FileCount:  plan.FileCount,
		TotalBytes: plan.TotalBytes,
	}, nil
}

// Pull negotiates a pull request (clip_pull or cp_pull) and writes received entries into destPath.
// For clip_pull, destPath must be a batch directory; for cp_pull, standard scp-style file/dir rules apply.
func Pull(ctx context.Context, conn net.Conn, req proto.FileTransferReqMsg, destPath string, limits PlanLimits, onProgress ProgressFunc) (*TransferResult, error) {
	if req.Version == 0 {
		req.Version = proto.ProtocolVersion
	}
	ack, err := sendReqReadAck(ctx, conn, req)
	if err != nil {
		return nil, err
	}

	destRoot := destPath
	singleFileDest := ""
	if req.Mode == proto.FileTransferModeCPPull {
		trailingSep := HasTrailingSep(destPath)
		cleanDest := filepath.Clean(destPath)
		info, statErr := os.Stat(cleanDest)
		if ack.SingleFile {
			if (statErr == nil && info.IsDir()) || trailingSep {
				destRoot = cleanDest
			} else {
				singleFileDest = cleanDest
				destRoot = filepath.Dir(cleanDest)
			}
		} else {
			if statErr == nil && !info.IsDir() {
				return nil, fmt.Errorf("destination %q is a file, cannot receive directory/multiple items", destPath)
			}
			destRoot = cleanDest
		}
	}

	wrapProgress := onProgress
	if onProgress != nil && ack.TotalBytes > 0 {
		wrapProgress = func(p Progress) {
			p.TotalBytes = ack.TotalBytes
			p.TotalFiles = ack.FileCount
			onProgress(p)
		}
	}

	recv, err := ReceivePlan(ctx, conn, destRoot, limits, singleFileDest, wrapProgress)
	if err != nil {
		return nil, err
	}
	return &TransferResult{
		FileCount:  recv.FileCount,
		TotalBytes: recv.TotalBytes,
		DestPaths:  recv.StagedTopPaths,
	}, nil
}
