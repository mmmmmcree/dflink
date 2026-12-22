package filexfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"dflink/internal/proto"
)

const (
	ChunkSize          = 256 << 10 // 256 KiB per FrameFileChunk
	streamFrameTimeout = 30 * time.Second
)

// Progress reports live file transfer progress.
type Progress struct {
	CurrentFile      string
	BytesTransferred int64
	TotalBytes       int64
	FilesDone        int
	TotalFiles       int
}

// ProgressFunc receives progress snapshots during push/pull transfers.
type ProgressFunc func(Progress)

// ReceiveResult summarizes staged/written files from ReceivePlan.
type ReceiveResult struct {
	StagedTopPaths []string
	FileCount      int
	TotalBytes     int64
}

func watchCancel(ctx context.Context, conn net.Conn) func() {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetDeadline(time.Now())
		case <-done:
		}
	}()
	return func() { close(done) }
}

func setWriteDeadline(conn net.Conn) {
	_ = conn.SetWriteDeadline(time.Now().Add(streamFrameTimeout))
}

func setReadDeadline(conn net.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(streamFrameTimeout))
}

// SendPlan streams all entries in plan over conn, verifying the peer's final FrameFileBatchAck.
func SendPlan(ctx context.Context, conn net.Conn, plan *Plan, onProgress ProgressFunc) error {
	if plan == nil {
		return errors.New("nil transfer plan")
	}
	stopWatch := watchCancel(ctx, conn)
	defer stopWatch()

	buf := make([]byte, ChunkSize)
	var totalSent int64
	var filesDone int

	for _, e := range plan.Entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		entryMsg := proto.FileEntryMsg{
			RelPath: e.RelPath,
			IsDir:   e.IsDir,
			Size:    e.Size,
			Mode:    e.Mode,
			ModTime: e.ModTime.UnixNano(),
		}
		setWriteDeadline(conn)
		if err := proto.WriteJSON(conn, proto.FrameFileEntry, entryMsg); err != nil {
			return err
		}
		if e.IsDir {
			continue
		}

		f, err := os.Open(e.FullPath)
		if err != nil {
			setWriteDeadline(conn)
			_ = proto.WriteJSON(conn, proto.FrameFileBatchDone, proto.FileBatchDoneMsg{
				OK:    false,
				Error: err.Error(),
			})
			return err
		}
		h := sha256.New()
		var fileBytes int64
		for {
			if ctx.Err() != nil {
				_ = f.Close()
				return ctx.Err()
			}
			n, rerr := f.Read(buf)
			if n > 0 {
				h.Write(buf[:n])
				setWriteDeadline(conn)
				if werr := proto.WriteFrame(conn, proto.FrameFileChunk, buf[:n]); werr != nil {
					_ = f.Close()
					return werr
				}
				fileBytes += int64(n)
				totalSent += int64(n)
				if onProgress != nil {
					onProgress(Progress{
						CurrentFile:      e.RelPath,
						BytesTransferred: totalSent,
						TotalBytes:       plan.TotalBytes,
						FilesDone:        filesDone,
						TotalFiles:       plan.FileCount,
					})
				}
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				_ = f.Close()
				setWriteDeadline(conn)
				_ = proto.WriteJSON(conn, proto.FrameFileBatchDone, proto.FileBatchDoneMsg{
					OK:    false,
					Error: rerr.Error(),
				})
				return rerr
			}
		}
		_ = f.Close()

		setWriteDeadline(conn)
		if err := proto.WriteJSON(conn, proto.FrameFileEntryDone, proto.FileEntryDoneMsg{
			SHA256: hex.EncodeToString(h.Sum(nil)),
			Bytes:  fileBytes,
		}); err != nil {
			return err
		}
		filesDone++
		if onProgress != nil {
			onProgress(Progress{
				CurrentFile:      e.RelPath,
				BytesTransferred: totalSent,
				TotalBytes:       plan.TotalBytes,
				FilesDone:        filesDone,
				TotalFiles:       plan.FileCount,
			})
		}
	}

	setWriteDeadline(conn)
	if err := proto.WriteJSON(conn, proto.FrameFileBatchDone, proto.FileBatchDoneMsg{
		OK:         true,
		FileCount:  plan.FileCount,
		TotalBytes: totalSent,
	}); err != nil {
		return err
	}

	setReadDeadline(conn)
	typ, payload, err := proto.ReadFrameLimit(conn, 64<<10)
	if err != nil {
		return fmt.Errorf("read batch ack: %w", err)
	}
	if typ != proto.FrameFileBatchAck {
		return fmt.Errorf("unexpected frame %d waiting for batch ack", typ)
	}
	var ack proto.FileBatchAckMsg
	if err := proto.UnmarshalJSON(payload, &ack); err != nil {
		return err
	}
	if !ack.OK {
		if ack.Error != "" {
			return errors.New(ack.Error)
		}
		return errors.New("peer rejected file transfer batch")
	}
	return nil
}

func renameOverwrite(tmpPath, finalPath string) error {
	var lastErr error
	for i := 0; i < 3; i++ {
		if err := os.Rename(tmpPath, finalPath); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Windows cannot overwrite an existing file via os.Rename; replace via backup-swap.
	bakPath := finalPath + ".dflink.bak"
	_ = os.Remove(bakPath)
	hadOrig := false
	if err := os.Rename(finalPath, bakPath); err == nil {
		hadOrig = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return lastErr
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		if hadOrig {
			_ = os.Rename(bakPath, finalPath)
		}
		return err
	}
	if hadOrig {
		_ = os.Remove(bakPath)
	}
	return nil
}

func fileModeForWrite(mode uint32) os.FileMode {
	perm := os.FileMode(mode) & 0o777
	if perm == 0 {
		return 0o644
	}
	// Keep readable/writable by owner and preserve executable bit where set.
	if perm&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

// ReceivePlan receives a streamed batch into destRoot (or singleFileDest when non-empty for single-file cp),
// strictly enforcing limits, verifying SHA-256 per file, and sending FrameFileBatchAck.
func ReceivePlan(
	ctx context.Context,
	conn net.Conn,
	destRoot string,
	limits PlanLimits,
	singleFileDest string,
	onProgress ProgressFunc,
) (*ReceiveResult, error) {
	stopWatch := watchCancel(ctx, conn)
	defer stopWatch()

	sendAck := func(ok bool, count int, total int64, msg string) {
		setWriteDeadline(conn)
		_ = proto.WriteJSON(conn, proto.FrameFileBatchAck, proto.FileBatchAckMsg{
			OK:         ok,
			FileCount:  count,
			TotalBytes: total,
			Error:      msg,
		})
	}

	if singleFileDest == "" {
		if err := os.MkdirAll(destRoot, 0o755); err != nil {
			sendAck(false, 0, 0, err.Error())
			return nil, err
		}
	} else {
		if err := os.MkdirAll(filepath.Dir(singleFileDest), 0o755); err != nil {
			sendAck(false, 0, 0, err.Error())
			return nil, err
		}
	}

	var (
		res           ReceiveResult
		entryCount    int
		seenTop       = make(map[string]struct{})
		curEntry      *proto.FileEntryMsg
		curFinalPath  string
		curTmpFile    *os.File
		curTmpPath    string
		curHash       = sha256.New()
		curBytes      int64
		expectedTotal int64
	)

	cleanupCurrent := func() {
		if curTmpFile != nil {
			_ = curTmpFile.Close()
			curTmpFile = nil
		}
		if curTmpPath != "" {
			_ = os.Remove(curTmpPath)
			curTmpPath = ""
		}
	}
	defer cleanupCurrent()

	recordTop := func(rel string, finalPath string) {
		top := TopRelComponent(rel)
		if singleFileDest != "" {
			top = filepath.Base(singleFileDest)
			if _, ok := seenTop[top]; !ok {
				seenTop[top] = struct{}{}
				res.StagedTopPaths = append(res.StagedTopPaths, finalPath)
			}
			return
		}
		if _, ok := seenTop[top]; !ok {
			seenTop[top] = struct{}{}
			res.StagedTopPaths = append(res.StagedTopPaths, filepath.Join(destRoot, filepath.FromSlash(top)))
		}
	}

	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		setReadDeadline(conn)
		typ, payload, err := proto.ReadFrameLimit(conn, proto.MaxFramePayload)
		if err != nil {
			return nil, err
		}

		switch typ {
		case proto.FrameFileEntry:
			if curEntry != nil {
				err := errors.New("protocol error: received new file entry before previous finished")
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			var e proto.FileEntryMsg
			if err := proto.UnmarshalJSON(payload, &e); err != nil {
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			cleanRel, err := SanitizeRelPath(e.RelPath)
			if err != nil {
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			e.RelPath = cleanRel

			entryCount++
			if limits.MaxEntries > 0 && entryCount > limits.MaxEntries {
				err := fmt.Errorf("%w (limit %d)", ErrTooManyFiles, limits.MaxEntries)
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}

			var target string
			if singleFileDest != "" {
				if e.IsDir || entryCount > 1 {
					err := errors.New("expected single file transfer")
					sendAck(false, res.FileCount, res.TotalBytes, err.Error())
					return nil, err
				}
				target = singleFileDest
			} else {
				target, err = JoinSafe(destRoot, e.RelPath)
				if err != nil {
					sendAck(false, res.FileCount, res.TotalBytes, err.Error())
					return nil, err
				}
			}

			if e.IsDir {
				if err := os.MkdirAll(target, 0o755); err != nil {
					sendAck(false, res.FileCount, res.TotalBytes, err.Error())
					return nil, err
				}
				if e.ModTime > 0 {
					mt := time.Unix(0, e.ModTime)
					_ = os.Chtimes(target, mt, mt)
				}
				recordTop(e.RelPath, target)
				continue
			}

			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			tmp, err := os.CreateTemp(filepath.Dir(target), ".dflink-*.part")
			if err != nil {
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			curEntry = &e
			curFinalPath = target
			curTmpFile = tmp
			curTmpPath = tmp.Name()
			curHash.Reset()
			curBytes = 0
			if expectedTotal < res.TotalBytes+e.Size {
				expectedTotal = res.TotalBytes + e.Size
			}

		case proto.FrameFileChunk:
			if curEntry == nil || curTmpFile == nil {
				err := errors.New("protocol error: received file chunk without active entry")
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			chunkLen := int64(len(payload))
			if limits.MaxBytes > 0 && res.TotalBytes+chunkLen > limits.MaxBytes {
				err := fmt.Errorf("%w (limit %d bytes)", ErrTooLarge, limits.MaxBytes)
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			if _, err := curTmpFile.Write(payload); err != nil {
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			curHash.Write(payload)
			curBytes += chunkLen
			res.TotalBytes += chunkLen
			if onProgress != nil {
				onProgress(Progress{
					CurrentFile:      curEntry.RelPath,
					BytesTransferred: res.TotalBytes,
					TotalBytes:       expectedTotal,
					FilesDone:        res.FileCount,
				})
			}

		case proto.FrameFileEntryDone:
			if curEntry == nil || curTmpFile == nil {
				err := errors.New("protocol error: received entry done without active entry")
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			var done proto.FileEntryDoneMsg
			if err := proto.UnmarshalJSON(payload, &done); err != nil {
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			gotSHA := hex.EncodeToString(curHash.Sum(nil))
			if curBytes != done.Bytes || !strings.EqualFold(gotSHA, done.SHA256) {
				err := fmt.Errorf("checksum mismatch for %s", curEntry.RelPath)
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			if err := curTmpFile.Close(); err != nil {
				curTmpFile = nil
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			curTmpFile = nil
			_ = os.Chmod(curTmpPath, fileModeForWrite(curEntry.Mode))
			if err := renameOverwrite(curTmpPath, curFinalPath); err != nil {
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			curTmpPath = ""
			if curEntry.ModTime > 0 {
				mt := time.Unix(0, curEntry.ModTime)
				_ = os.Chtimes(curFinalPath, mt, mt)
			}
			recordTop(curEntry.RelPath, curFinalPath)
			res.FileCount++
			if onProgress != nil {
				onProgress(Progress{
					CurrentFile:      curEntry.RelPath,
					BytesTransferred: res.TotalBytes,
					TotalBytes:       expectedTotal,
					FilesDone:        res.FileCount,
				})
			}
			curEntry = nil
			curFinalPath = ""

		case proto.FrameFileBatchDone:
			if curEntry != nil {
				err := errors.New("protocol error: incomplete file entry at batch end")
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			var done proto.FileBatchDoneMsg
			if err := proto.UnmarshalJSON(payload, &done); err != nil {
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			if !done.OK {
				err := errors.New(done.Error)
				if done.Error == "" {
					err = errors.New("sender aborted file transfer")
				}
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			if done.FileCount != res.FileCount || done.TotalBytes != res.TotalBytes {
				err := fmt.Errorf("batch total mismatch (sender=%d/%d receiver=%d/%d)",
					done.FileCount, done.TotalBytes, res.FileCount, res.TotalBytes)
				sendAck(false, res.FileCount, res.TotalBytes, err.Error())
				return nil, err
			}
			sendAck(true, res.FileCount, res.TotalBytes, "")
			return &res, nil

		default:
			err := fmt.Errorf("unexpected file transfer frame type %d", typ)
			sendAck(false, res.FileCount, res.TotalBytes, err.Error())
			return nil, err
		}
	}
}
