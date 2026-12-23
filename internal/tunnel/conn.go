package tunnel

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"dflink/internal/crypto"
	"dflink/internal/kvm"
	"dflink/internal/proto"
)

const (
	DefaultPingInterval = 1500 * time.Millisecond
	DefaultPongTimeout  = 4500 * time.Millisecond
	DefaultWriteTimeout = 5 * time.Second
	maxPingEchoBytes    = 64
)

// Options configures a multiplexed control + KVM input tunnel Session.
type Options struct {
	PingInterval time.Duration
	PongTimeout  time.Duration
	WriteTimeout time.Duration
	SendPings    bool

	OnInput          func(ev kvm.InputEvent)
	OnEnter          func(msg proto.EnterMsg)
	OnLeave          func(msg proto.LeaveMsg)
	OnReleaseAll     func()
	OnInputConfig    func(msg proto.InputConfigMsg)
	OnClipboard      func(text string)
	OnClipFilesOffer func(msg proto.ClipFilesOfferMsg)
	OnScreenInfo     func(msg proto.ScreenInfoMsg)
	OnCmdReset       func(msg proto.CmdResetMsg) proto.CmdResultMsg
	OnStatus         func(msg proto.StatusMsg)
}

// Session wraps a TLS 1.3 connection with length-prefixed framing, monotonic keepalive pings,
// non-blocking close, and direct low-latency KVM input/clipboard multiplexing.
type Session struct {
	conn      *tls.Conn
	opts      Options
	startTime time.Time

	writeMu sync.Mutex
	closed  atomic.Bool
	done    chan struct{}
	pongCh  chan []byte

	lastRecvOffsetNs atomic.Int64
	lastRTTNano      atomic.Int64
	lastPingOffsetNs atomic.Int64

	nextReqID atomic.Uint64
	waitMu    sync.Mutex
	waiters   map[uint64]chan proto.CmdResultMsg

	closeOnce sync.Once
	closeErr  error
	errMu     sync.Mutex
}

// NewSession initializes a Session around an already-handshaked TLS connection.
func NewSession(conn *tls.Conn, opts Options) *Session {
	crypto.SetTCPNoDelay(conn.NetConn())
	if opts.PingInterval <= 0 {
		opts.PingInterval = DefaultPingInterval
	}
	if opts.PongTimeout <= 0 {
		opts.PongTimeout = DefaultPongTimeout
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = DefaultWriteTimeout
	}
	s := &Session{
		conn:      conn,
		opts:      opts,
		startTime: time.Now(),
		done:      make(chan struct{}),
		pongCh:    make(chan []byte, 1),
		waiters:   make(map[uint64]chan proto.CmdResultMsg),
	}
	return s
}

func (s *Session) monotonicNowNs() int64 {
	return time.Since(s.startTime).Nanoseconds()
}

// RemoteAddr returns the underlying remote address.
func (s *Session) RemoteAddr() net.Addr {
	return s.conn.RemoteAddr()
}

// LastRTT returns the most recently measured heartbeat round-trip time.
func (s *Session) LastRTT() time.Duration {
	return time.Duration(s.lastRTTNano.Load())
}

// Done returns a channel closed when the session terminates.
func (s *Session) Done() <-chan struct{} {
	return s.done
}

// Err returns the terminal error that closed the session, if any.
func (s *Session) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.closeErr
}

// IsClosed reports whether the session has been closed.
func (s *Session) IsClosed() bool {
	return s.closed.Load()
}

// Close aborts the underlying TCP socket immediately (never blocking on TLS close_notify
// when send buffers are stalled) and unblocks all waiters.
func (s *Session) Close(err error) {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.errMu.Lock()
		if err != nil {
			s.closeErr = err
		} else {
			s.closeErr = io.EOF
		}
		s.errMu.Unlock()

		// Abort underlying NetConn directly so blocked WriteFrame calls unblock immediately.
		if nc := s.conn.NetConn(); nc != nil {
			_ = nc.SetDeadline(time.Now())
			_ = nc.Close()
		} else {
			_ = s.conn.Close()
		}
		close(s.done)

		s.waitMu.Lock()
		for id, ch := range s.waiters {
			close(ch)
			delete(s.waiters, id)
		}
		s.waitMu.Unlock()
	})
}

// WriteFrame serializes and writes one frame with a bounded write deadline.
func (s *Session) WriteFrame(typ proto.FrameType, payload []byte) error {
	if s.closed.Load() {
		return errors.New("session closed")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed.Load() {
		return errors.New("session closed")
	}
	_ = s.conn.SetWriteDeadline(time.Now().Add(s.opts.WriteTimeout))
	if err := proto.WriteFrame(s.conn, typ, payload); err != nil {
		s.Close(err)
		return err
	}
	return nil
}

// WriteJSON marshals v as JSON and writes it as a frame.
func (s *Session) WriteJSON(typ proto.FrameType, v any) error {
	if s.closed.Load() {
		return errors.New("session closed")
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.closed.Load() {
		return errors.New("session closed")
	}
	_ = s.conn.SetWriteDeadline(time.Now().Add(s.opts.WriteTimeout))
	if err := proto.WriteJSON(s.conn, typ, v); err != nil {
		s.Close(err)
		return err
	}
	return nil
}

// SendInput sends a compact binary KVM input event.
func (s *Session) SendInput(ev kvm.InputEvent) error {
	return s.WriteFrame(proto.FrameInput, kvm.EncodeInputEvent(ev))
}

// SendEnter tells the slave that focus entered from edge at normalized pos.
func (s *Session) SendEnter(msg proto.EnterMsg) error {
	return s.WriteJSON(proto.FrameEnter, msg)
}

// SendLeave tells the master that focus left the slave across edge at normalized pos.
func (s *Session) SendLeave(msg proto.LeaveMsg) error {
	return s.WriteJSON(proto.FrameLeave, msg)
}

// SendReleaseAll instructs the slave to release all held keys and mouse buttons.
func (s *Session) SendReleaseAll() error {
	return s.WriteFrame(proto.FrameReleaseAll, nil)
}

// SendInputConfig pushes updated leave edges and sensitivity settings to the focused slave.
func (s *Session) SendInputConfig(msg proto.InputConfigMsg) error {
	return s.WriteJSON(proto.FrameInputConfig, msg)
}

// SendClipboard syncs UTF-8 text to the peer clipboard.
func (s *Session) SendClipboard(text string) error {
	payload := proto.EncodeClipboardText(text)
	if len(payload) > proto.MaxFramePayload {
		return proto.ErrFrameTooLarge
	}
	return s.WriteFrame(proto.FrameClipboard, payload)
}

// SendClipFilesOffer advertises staged clipboard files for out-of-band mTLS pull.
func (s *Session) SendClipFilesOffer(msg proto.ClipFilesOfferMsg) error {
	return s.WriteJSON(proto.FrameClipFilesOffer, msg)
}

// SendScreenInfo reports slave screen dimensions and OS to the master.
func (s *Session) SendScreenInfo(msg proto.ScreenInfoMsg) error {
	return s.WriteJSON(proto.FrameScreenInfo, msg)
}

// SendStatus pushes an updated status message to the peer.
func (s *Session) SendStatus(msg proto.StatusMsg) error {
	return s.WriteJSON(proto.FrameStatus, msg)
}

// SendReset sends a CMD_RESET command and waits for CMD_RESULT.
func (s *Session) SendReset(ctx context.Context, hard bool) (proto.CmdResultMsg, error) {
	reqID := s.nextReqID.Add(1)
	ch := make(chan proto.CmdResultMsg, 1)

	s.waitMu.Lock()
	if s.closed.Load() {
		s.waitMu.Unlock()
		return proto.CmdResultMsg{}, errors.New("session closed")
	}
	s.waiters[reqID] = ch
	s.waitMu.Unlock()

	defer func() {
		s.waitMu.Lock()
		delete(s.waiters, reqID)
		s.waitMu.Unlock()
	}()

	err := s.WriteJSON(proto.FrameCmdReset, proto.CmdResetMsg{
		RequestID: reqID,
		Hard:      hard,
	})
	if err != nil {
		return proto.CmdResultMsg{}, err
	}

	select {
	case res, ok := <-ch:
		if !ok {
			return proto.CmdResultMsg{}, fmt.Errorf("session closed waiting for reset result: %w", s.Err())
		}
		return res, nil
	case <-ctx.Done():
		return proto.CmdResultMsg{}, ctx.Err()
	case <-s.done:
		return proto.CmdResultMsg{}, fmt.Errorf("session closed: %w", s.Err())
	}
}

// Run executes the read loop, async pong sender, and monotonic heartbeat watchdog.
func (s *Session) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		select {
		case <-ctx.Done():
			s.Close(ctx.Err())
		case <-s.done:
		}
	}()

	go s.pongLoop(ctx)
	go s.heartbeatLoop(ctx)

	for {
		typ, payload, err := proto.ReadFrame(s.conn)
		if err != nil {
			s.Close(err)
			return s.Err()
		}
		s.lastRecvOffsetNs.Store(s.monotonicNowNs())

		switch typ {
		case proto.FramePing:
			// Cap echoed ping payload and queue asynchronously so read loop never blocks on writes.
			echo := payload
			if len(echo) > maxPingEchoBytes {
				echo = echo[:maxPingEchoBytes]
			}
			cp := append([]byte(nil), echo...)
			select {
			case s.pongCh <- cp:
			default:
				select {
				case <-s.pongCh:
				default:
				}
				select {
				case s.pongCh <- cp:
				default:
				}
			}

		case proto.FramePong:
			nowOff := s.monotonicNowNs()
			if len(payload) == 8 {
				sentOff := int64(binary.BigEndian.Uint64(payload))
				if rtt := nowOff - sentOff; rtt >= 0 {
					s.lastRTTNano.Store(rtt)
				}
			} else if lastSent := s.lastPingOffsetNs.Load(); lastSent > 0 {
				if rtt := nowOff - lastSent; rtt >= 0 {
					s.lastRTTNano.Store(rtt)
				}
			}

		case proto.FrameInput:
			ev, err := kvm.DecodeInputEvent(payload)
			if err == nil && s.opts.OnInput != nil {
				s.opts.OnInput(ev)
			}

		case proto.FrameEnter:
			var msg proto.EnterMsg
			if err := proto.UnmarshalJSON(payload, &msg); err == nil && s.opts.OnEnter != nil {
				s.opts.OnEnter(msg)
			}

		case proto.FrameLeave:
			var msg proto.LeaveMsg
			if err := proto.UnmarshalJSON(payload, &msg); err == nil && s.opts.OnLeave != nil {
				s.opts.OnLeave(msg)
			}

		case proto.FrameReleaseAll:
			if s.opts.OnReleaseAll != nil {
				s.opts.OnReleaseAll()
			}

		case proto.FrameInputConfig:
			var msg proto.InputConfigMsg
			if err := proto.UnmarshalJSON(payload, &msg); err == nil && s.opts.OnInputConfig != nil {
				s.opts.OnInputConfig(msg)
			}

		case proto.FrameClipboard:
			text, err := proto.DecodeClipboardText(payload)
			if err == nil && s.opts.OnClipboard != nil {
				s.opts.OnClipboard(text)
			}

		case proto.FrameClipFilesOffer:
			var msg proto.ClipFilesOfferMsg
			if err := proto.UnmarshalJSON(payload, &msg); err == nil && s.opts.OnClipFilesOffer != nil {
				s.opts.OnClipFilesOffer(msg)
			}

		case proto.FrameScreenInfo:
			var msg proto.ScreenInfoMsg
			if err := proto.UnmarshalJSON(payload, &msg); err == nil && s.opts.OnScreenInfo != nil {
				s.opts.OnScreenInfo(msg)
			}

		case proto.FrameCmdReset:
			var msg proto.CmdResetMsg
			if err := proto.UnmarshalJSON(payload, &msg); err != nil {
				continue
			}
			go func(req proto.CmdResetMsg) {
				var res proto.CmdResultMsg
				if s.opts.OnCmdReset != nil {
					res = s.opts.OnCmdReset(req)
					res.RequestID = req.RequestID
				} else {
					res = proto.CmdResultMsg{RequestID: req.RequestID, OK: false, Message: "reset not supported"}
				}
				_ = s.WriteJSON(proto.FrameCmdResult, res)
			}(msg)

		case proto.FrameCmdResult:
			var res proto.CmdResultMsg
			if err := proto.UnmarshalJSON(payload, &res); err != nil {
				continue
			}
			s.waitMu.Lock()
			if ch, ok := s.waiters[res.RequestID]; ok {
				select {
				case ch <- res:
				default:
				}
				delete(s.waiters, res.RequestID)
			}
			s.waitMu.Unlock()

		case proto.FrameStatus:
			var st proto.StatusMsg
			if err := proto.UnmarshalJSON(payload, &st); err != nil {
				continue
			}
			if s.opts.OnStatus != nil {
				s.opts.OnStatus(st)
			}
		}
	}
}

func (s *Session) pongLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case payload := <-s.pongCh:
			if err := s.WriteFrame(proto.FramePong, payload); err != nil {
				return
			}
		}
	}
}

func (s *Session) heartbeatLoop(ctx context.Context) {
	ticker := time.NewTicker(s.opts.PingInterval)
	defer ticker.Stop()
	var ts [8]byte

	for {
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-ticker.C:
			elapsed := time.Duration(s.monotonicNowNs() - s.lastRecvOffsetNs.Load())
			if elapsed > s.opts.PongTimeout {
				s.Close(fmt.Errorf("heartbeat timeout (%s since last frame)", elapsed.Truncate(time.Millisecond)))
				return
			}
			if s.opts.SendPings {
				nowOff := s.monotonicNowNs()
				s.lastPingOffsetNs.Store(nowOff)
				binary.BigEndian.PutUint64(ts[:], uint64(nowOff))
				if err := s.WriteFrame(proto.FramePing, ts[:]); err != nil {
					return
				}
			}
		}
	}
}
