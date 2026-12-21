package master

import (
	"context"
	"fmt"
	"sync"

	"dflink/internal/kvm"
	"dflink/internal/proto"
)

// Router routes Master's captured mouse/keyboard/clipboard events either locally
// or to the currently focused remote Slave peer.
type Router struct {
	daemon    *Daemon
	capturer  kvm.Capturer
	clipboard kvm.Clipboard

	focusMu      sync.Mutex // serializes switchToPeer / returnToLocal OS capture transitions
	mu           sync.Mutex
	activePeerID string // "" = local master
	captureReady bool
	captureErr   string
}

func newRouter(d *Daemon, cap kvm.Capturer, clip kvm.Clipboard) *Router {
	return &Router{
		daemon:    d,
		capturer:  cap,
		clipboard: clip,
	}
}

func (r *Router) start(ctx context.Context) {
	if r.capturer == nil {
		return
	}
	if err := r.capturer.Start(ctx, r.onCaptureEvent); err != nil {
		r.mu.Lock()
		r.captureReady = false
		r.captureErr = err.Error()
		r.mu.Unlock()
		r.daemon.logger.Printf("warning: local input capture not ready (CLI/network still available): %v", err)
		return
	}
	r.mu.Lock()
	r.captureReady = true
	r.captureErr = ""
	r.mu.Unlock()
}

func (r *Router) stop() {
	_ = r.returnToLocal(kvm.EdgeNone, 0.5)
	if r.capturer != nil {
		_ = r.capturer.Stop()
	}
}

func (r *Router) activeFocus() (peerID string, ready bool, capErr string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.activePeerID, r.captureReady, r.captureErr
}

func (r *Router) onCaptureEvent(ev kvm.CaptureEvent) {
	switch ev.Kind {
	case kvm.CaptureEscape:
		_ = r.returnToLocal(kvm.EdgeNone, 0.5)

	case kvm.CaptureEdgeHit, kvm.CaptureSwitchDir:
		r.mu.Lock()
		cur := r.activePeerID
		r.mu.Unlock()
		if cur != "" {
			return
		}
		peer, ok := r.daemon.findConnectedPeerByPosition(ev.Edge)
		if !ok {
			return
		}
		pos := ev.NormPos
		if ev.Kind == kvm.CaptureSwitchDir {
			pos = 0.5
		}
		_ = r.switchToPeer(peer.NodeID, ev.Edge, pos)

	case kvm.CaptureInput:
		r.mu.Lock()
		pid := r.activePeerID
		r.mu.Unlock()
		if pid == "" {
			return
		}
		pc := r.daemon.getController(pid)
		if pc == nil {
			_ = r.returnToLocal(kvm.EdgeNone, 0.5)
			return
		}
		if err := pc.sendInput(ev.Input); err != nil {
			_ = r.returnToLocal(kvm.EdgeNone, 0.5)
		}
	}
}

func (r *Router) switchToPeer(peerID string, masterEdge kvm.Edge, normPos float64) error {
	r.focusMu.Lock()
	defer r.focusMu.Unlock()

	pc := r.daemon.getController(peerID)
	if pc == nil {
		return fmt.Errorf("peer %s controller missing", peerID)
	}
	sess := pc.activeSession()
	if sess == nil || sess.IsClosed() {
		return fmt.Errorf("peer %s is not connected", peerID)
	}
	peer, ok := r.daemon.getPeerCopy(peerID)
	if !ok {
		return fmt.Errorf("peer %s not found", peerID)
	}

	// If switching directly from peerA -> peerB, release held keys on peerA first.
	r.mu.Lock()
	prev := r.activePeerID
	r.mu.Unlock()
	if prev != "" && prev != peerID {
		if prevPC := r.daemon.getController(prev); prevPC != nil {
			if prevSess := prevPC.activeSession(); prevSess != nil && !prevSess.IsClosed() {
				_ = prevSess.SendReleaseAll()
			}
		}
	}

	if r.daemon.clipboardSyncEnabled() && r.clipboard != nil {
		if text, err := r.clipboard.ReadText(); err == nil && text != "" {
			_ = sess.SendClipboard(text)
		}
	}

	slaveEdge := kvm.OppositeEdge(masterEdge)
	if slaveEdge == kvm.EdgeNone {
		slaveEdge = kvm.EdgeLeft
	}
	if err := sess.SendEnter(proto.EnterMsg{
		Edge:        string(slaveEdge),
		Pos:         normPos,
		ReturnEdge:  string(slaveEdge),
		SwapCmdCtrl: peer.SwapCmdCtrl,
	}); err != nil {
		return err
	}

	r.mu.Lock()
	r.activePeerID = peerID
	r.mu.Unlock()

	if r.capturer != nil {
		_ = r.capturer.SetRemoteCapture(true, kvm.EdgeNone, 0)
	}
	r.daemon.logger.Printf("focus -> slave %q (%s)", peer.Name, peerID)
	return nil
}

func (r *Router) returnToLocal(warpEdge kvm.Edge, normPos float64) error {
	r.focusMu.Lock()
	defer r.focusMu.Unlock()

	r.mu.Lock()
	prev := r.activePeerID
	r.activePeerID = ""
	r.mu.Unlock()

	if prev != "" {
		if pc := r.daemon.getController(prev); pc != nil {
			if sess := pc.activeSession(); sess != nil && !sess.IsClosed() {
				_ = sess.SendReleaseAll()
			}
		}
	}
	if r.capturer != nil {
		_ = r.capturer.SetRemoteCapture(false, warpEdge, normPos)
	}
	if prev != "" {
		r.daemon.logger.Printf("focus -> local")
	}
	return nil
}

func (r *Router) onPeerLeave(peerID string, slaveEdge kvm.Edge, normPos float64) {
	r.mu.Lock()
	active := r.activePeerID == peerID
	r.mu.Unlock()
	if !active {
		return
	}
	masterEdge := kvm.OppositeEdge(slaveEdge)
	_ = r.returnToLocal(masterEdge, normPos)
}

func (r *Router) onPeerClipboard(_ string, text string) {
	if !r.daemon.clipboardSyncEnabled() || r.clipboard == nil {
		return
	}
	_ = r.clipboard.WriteText(text)
}

func (r *Router) onPeerDisconnected(peerID string) {
	r.mu.Lock()
	active := r.activePeerID == peerID
	r.mu.Unlock()
	if active {
		r.daemon.logger.Printf("active peer %s disconnected; snapping focus back to local", peerID)
		_ = r.returnToLocal(kvm.EdgeNone, 0.5)
	}
}

// FocusPeer explicitly switches KVM focus to peerKey (name or nodeID).
func (r *Router) FocusPeer(peerKey string) error {
	peer, err := r.daemon.findPeer(peerKey)
	if err != nil {
		return err
	}
	edge := kvm.ParseEdge(peer.Position)
	if edge == kvm.EdgeNone {
		edge = kvm.EdgeRight
	}
	return r.switchToPeer(peer.NodeID, edge, 0.5)
}

// FocusLocal returns KVM focus immediately to the local Master machine.
func (r *Router) FocusLocal() error {
	return r.returnToLocal(kvm.EdgeNone, 0.5)
}
