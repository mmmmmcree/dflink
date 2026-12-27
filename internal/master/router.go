package master

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"dflink/internal/config"
	"dflink/internal/filexfer"
	"dflink/internal/ipc"
	"dflink/internal/kvm"
	"dflink/internal/proto"
	"dflink/internal/tunnel"
)

const maxQueuedMasterEvents = 2048

type routerPendingEvent struct {
	peerID string
	seq    uint64
	ev     kvm.InputEvent
}

// Router routes Master's captured mouse/keyboard/clipboard events either locally
// or to the currently focused remote Slave peer.
type Router struct {
	daemon    *Daemon
	capturer  kvm.Capturer
	clipboard kvm.Clipboard

	focusMu        sync.Mutex // serializes switchToPeer / returnToLocal OS capture transitions
	mu             sync.Mutex
	activePeerID   string // "" = local master
	enterSeq       uint64
	activeEnterSeq uint64
	captureReady   bool
	captureErr     string
	pendingRelease map[string]chan struct{}

	sendMu     sync.Mutex
	sendNotify chan struct{}
	sendEvents []routerPendingEvent
	sendPeerID string
	sendSeq    uint64
	hasMove    bool
	moveDX     int
	moveDY     int
	startOnce  sync.Once
	stopCh     chan struct{}
	stopOnce   sync.Once

	clipMu             sync.Mutex
	clipPushCancel     context.CancelFunc
	clipPullCancel     context.CancelFunc
	lastLocalClipPaths []string
	lastLocalClipSig   string
	lastLocalClipText  string
	syncedPeerSigs     map[string]string
	syncedPeerTexts    map[string]string
	clipNote           string

	clipWriter kvm.AsyncTextWriter
	slaveIPC   ipc.CoLocatedCaller
}

func newRouter(d *Daemon, cap kvm.Capturer, clip kvm.Clipboard) *Router {
	return &Router{
		daemon:          d,
		capturer:        cap,
		clipboard:       clip,
		pendingRelease:  make(map[string]chan struct{}),
		sendNotify:      make(chan struct{}, 1),
		stopCh:          make(chan struct{}),
		syncedPeerSigs:  make(map[string]string),
		syncedPeerTexts: make(map[string]string),
	}
}

func (r *Router) clipStatus() string {
	r.clipMu.Lock()
	defer r.clipMu.Unlock()
	return r.clipNote
}

func (r *Router) setClipNote(note string) {
	r.clipMu.Lock()
	r.clipNote = note
	r.clipMu.Unlock()
}

func (r *Router) startClipPushCtx() (context.Context, context.CancelFunc) {
	base := r.daemon.lifecycleCtx()
	ctx, cancel := context.WithCancel(base)
	r.clipMu.Lock()
	prev := r.clipPushCancel
	r.clipPushCancel = cancel
	r.clipMu.Unlock()
	if prev != nil {
		prev()
	}
	return ctx, func() {
		cancel()
	}
}

func (r *Router) startClipPullCtx() (context.Context, context.CancelFunc) {
	base := r.daemon.lifecycleCtx()
	ctx, cancel := context.WithCancel(base)
	r.clipMu.Lock()
	prev := r.clipPullCancel
	r.clipPullCancel = cancel
	r.clipMu.Unlock()
	if prev != nil {
		prev()
	}
	return ctx, func() {
		cancel()
	}
}

func (r *Router) ensureSenderStarted() {
	r.startOnce.Do(func() {
		go r.inputSendLoop()
	})
}

func (r *Router) start(ctx context.Context) {
	r.ensureSenderStarted()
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
	r.syncMasterEdgeMask()
}

func (r *Router) stop() {
	_ = r.returnToLocal(kvm.EdgeNone, 0.5)
	r.clipMu.Lock()
	pushCancel := r.clipPushCancel
	pullCancel := r.clipPullCancel
	r.clipPushCancel = nil
	r.clipPullCancel = nil
	r.clipMu.Unlock()
	if pushCancel != nil {
		pushCancel()
	}
	if pullCancel != nil {
		pullCancel()
	}
	r.stopOnce.Do(func() { close(r.stopCh) })
	if r.capturer != nil {
		_ = r.capturer.Stop()
	}
	if c, ok := r.clipboard.(io.Closer); ok {
		_ = c.Close()
	}
}

func (r *Router) clearPendingInput() {
	r.sendMu.Lock()
	r.sendEvents = nil
	r.sendPeerID = ""
	r.sendSeq = 0
	r.hasMove = false
	r.moveDX = 0
	r.moveDY = 0
	r.sendMu.Unlock()
}

func (r *Router) flushPendingMoveLocked() {
	if !r.hasMove {
		return
	}
	dx, dy := r.moveDX, r.moveDY
	pid, seq := r.sendPeerID, r.sendSeq
	r.hasMove = false
	r.moveDX = 0
	r.moveDY = 0
	if dx == 0 && dy == 0 || pid == "" {
		return
	}
	if len(r.sendEvents) < maxQueuedMasterEvents {
		r.sendEvents = append(r.sendEvents, routerPendingEvent{
			peerID: pid,
			seq:    seq,
			ev: kvm.InputEvent{
				Type: kvm.InputMouseMoveRel,
				DX:   kvm.ClampInt16(dx),
				DY:   kvm.ClampInt16(dy),
			},
		})
	}
}

func (r *Router) enqueueRemoteInput(peerID string, seq uint64, ev kvm.InputEvent) {
	r.ensureSenderStarted()
	r.sendMu.Lock()
	if r.sendPeerID != peerID || r.sendSeq != seq {
		r.sendEvents = nil
		r.hasMove = false
		r.moveDX = 0
		r.moveDY = 0
		r.sendPeerID = peerID
		r.sendSeq = seq
	}
	if ev.Type == kvm.InputMouseMoveRel {
		r.moveDX += int(ev.DX)
		r.moveDY += int(ev.DY)
		r.hasMove = true
	} else {
		r.flushPendingMoveLocked()
		if len(r.sendEvents) < maxQueuedMasterEvents {
			r.sendEvents = append(r.sendEvents, routerPendingEvent{
				peerID: peerID,
				seq:    seq,
				ev:     ev,
			})
		}
	}
	r.sendMu.Unlock()
	select {
	case r.sendNotify <- struct{}{}:
	default:
	}
}

func (r *Router) popPendingInput() (routerPendingEvent, bool) {
	r.sendMu.Lock()
	defer r.sendMu.Unlock()
	if len(r.sendEvents) > 0 {
		it := r.sendEvents[0]
		r.sendEvents[0] = routerPendingEvent{}
		r.sendEvents = r.sendEvents[1:]
		if len(r.sendEvents) == 0 {
			r.sendEvents = nil
		}
		return it, true
	}
	if r.hasMove && r.sendPeerID != "" {
		dx, dy := r.moveDX, r.moveDY
		pid, seq := r.sendPeerID, r.sendSeq
		r.hasMove = false
		r.moveDX = 0
		r.moveDY = 0
		if dx != 0 || dy != 0 {
			return routerPendingEvent{
				peerID: pid,
				seq:    seq,
				ev: kvm.InputEvent{
					Type: kvm.InputMouseMoveRel,
					DX:   kvm.ClampInt16(dx),
					DY:   kvm.ClampInt16(dy),
				},
			}, true
		}
	}
	return routerPendingEvent{}, false
}

func (r *Router) inputSendLoop() {
	for {
		for {
			select {
			case <-r.stopCh:
				return
			default:
			}
			it, ok := r.popPendingInput()
			if !ok {
				break
			}
			r.mu.Lock()
			stillActive := r.activePeerID == it.peerID && r.activeEnterSeq == it.seq
			r.mu.Unlock()
			if !stillActive {
				continue
			}
			pc := r.daemon.getController(it.peerID)
			if pc == nil {
				_ = r.returnToLocalIfMatch(it.peerID, it.seq, kvm.EdgeNone, 0.5)
				continue
			}
			if err := pc.sendInput(it.ev); err != nil {
				_ = r.returnToLocalIfMatch(it.peerID, it.seq, kvm.EdgeNone, 0.5)
			}
		}
		select {
		case <-r.stopCh:
			return
		case <-r.sendNotify:
		}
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
		peer, isLocal, ok := r.daemon.findConnectedNeighbor(0, 0, ev.Edge)
		if !ok || isLocal {
			return
		}
		pos := ev.NormPos
		overDX, overDY := ev.OvershootDX, ev.OvershootDY
		if ev.Kind == kvm.CaptureSwitchDir {
			pos = 0.5
			overDX, overDY = 0, 0
		}
		_ = r.switchToPeer(peer.NodeID, ev.Edge, pos, overDX, overDY)

	case kvm.CaptureInput:
		r.mu.Lock()
		pid := r.activePeerID
		seq := r.activeEnterSeq
		r.mu.Unlock()
		if pid == "" {
			return
		}
		r.enqueueRemoteInput(pid, seq, ev.Input)
	}
}

func (r *Router) buildEnterMsg(peer config.PeerRecord, pc *peerController, entryEdge kvm.Edge, normPos float64, seq uint64) proto.EnterMsg {
	leaveEdges := r.daemon.leaveEdgesForPeer(peer)
	leaveStrs := make([]string, 0, len(leaveEdges))
	for _, e := range leaveEdges {
		leaveStrs = append(leaveStrs, string(e))
	}
	retEdge := string(entryEdge)
	if len(leaveStrs) > 0 {
		retEdge = leaveStrs[0]
	}
	return proto.EnterMsg{
		Edge:         string(entryEdge),
		Pos:          normPos,
		ReturnEdge:   retEdge,
		LeaveEdges:   leaveStrs,
		SwapCmdCtrl:  peer.SwapCmdCtrl,
		KeyMap:       kvm.CloneKeyMapNames(peer.KeyMap),
		MouseScale:   pc.effectiveMouseScale(peer),
		ScrollScale:  peer.ScrollScale,
		InvertScroll: peer.InvertScroll,
		Seq:          seq,
	}
}

func (r *Router) syncMasterEdgeMask() {
	es, ok := r.capturer.(kvm.EdgeMaskSetter)
	if !ok || es == nil {
		return
	}
	var edges []kvm.Edge
	for _, dir := range []kvm.Edge{kvm.EdgeLeft, kvm.EdgeRight, kvm.EdgeUp, kvm.EdgeDown} {
		if _, isLocal, found := r.daemon.findConnectedNeighbor(0, 0, dir); found && !isLocal {
			edges = append(edges, dir)
		}
	}
	es.SetEdgeMask(kvm.EdgesToMask(edges))
}

// yieldLocalSlave notifies a co-located Slave daemon (if running) to release any incoming
// remote control BEFORE this Master takes focusMutex and enters remote capture.
func (r *Router) yieldLocalSlave() {
	if r.daemon.opts.YieldLocalSlave != nil {
		r.daemon.opts.YieldLocalSlave()
		return
	}
	if r.daemon.opts.DisableIPC {
		return
	}
	var resp struct {
		Yielded bool `json:"yielded"`
	}
	if ok, _ := r.slaveIPC.Post(r.daemon.configDir, "slave", "/v1/yield", map[string]any{}, &resp); ok && resp.Yielded {
		r.daemon.logger.Printf("yielded co-located slave remote focus before switching focus")
	}
}

func (r *Router) releasePeerAsync(peerID string, sess *tunnel.Session) {
	if peerID == "" || sess == nil || sess.IsClosed() {
		return
	}
	ch := make(chan struct{})
	r.mu.Lock()
	r.pendingRelease[peerID] = ch
	r.mu.Unlock()
	go func(s *tunnel.Session, pid string, done chan struct{}) {
		defer func() {
			r.mu.Lock()
			if r.pendingRelease[pid] == done {
				delete(r.pendingRelease, pid)
			}
			r.mu.Unlock()
			close(done)
		}()
		_ = s.SendReleaseAll()
	}(sess, peerID, ch)
}

func (r *Router) waitPendingRelease(peerID string) {
	r.mu.Lock()
	ch := r.pendingRelease[peerID]
	r.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case <-ch:
	case <-time.After(200 * time.Millisecond):
	}
}

func (r *Router) switchToPeer(peerID string, fromEdge kvm.Edge, normPos float64, overDX, overDY int16) error {
	r.yieldLocalSlave()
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
	if !pc.isInputReady() {
		if detail := pc.lastErrorString(); detail != "" {
			return fmt.Errorf("peer %q input is not ready: %s", peer.Name, detail)
		}
		return fmt.Errorf("peer %q input is not ready", peer.Name)
	}

	// If switching directly from peerA -> peerB, release held keys on peerA first.
	r.mu.Lock()
	prev := r.activePeerID
	r.mu.Unlock()
	if prev != "" && prev != peerID {
		if prevPC := r.daemon.getController(prev); prevPC != nil {
			r.releasePeerAsync(prev, prevPC.activeSession())
		}
	}

	// Ensure any prior async ReleaseAll for peerID is written on TCP BEFORE this new Enter.
	r.waitPendingRelease(peerID)

	slaveEdge := kvm.OppositeEdge(fromEdge)
	if slaveEdge == kvm.EdgeNone {
		slaveEdge = kvm.EdgeLeft
	}
	r.clearPendingInput()
	r.mu.Lock()
	r.enterSeq++
	seq := r.enterSeq
	r.mu.Unlock()

	if err := sess.SendEnter(r.buildEnterMsg(peer, pc, slaveEdge, normPos, seq)); err != nil {
		return err
	}

	r.mu.Lock()
	r.activePeerID = peerID
	r.activeEnterSeq = seq
	r.mu.Unlock()

	// Enqueue crossing overshoot BEFORE enabling remote capture so local hook events
	// captured right after entry never overtake the overshoot delta.
	if overDX != 0 || overDY != 0 {
		r.enqueueRemoteInput(peerID, seq, kvm.InputEvent{
			Type: kvm.InputMouseMoveRel,
			DX:   overDX,
			DY:   overDY,
		})
	}
	if r.capturer != nil {
		_ = r.capturer.SetRemoteCapture(true, kvm.EdgeNone, 0)
	}
	if r.daemon.clipboardSyncEnabled() && r.clipboard != nil {
		go r.syncClipboardToPeer(peerID, sess)
	}
	r.daemon.logger.Printf("focus -> slave %q (%s) pos=%s", peer.Name, peerID, peer.Position)
	return nil
}

func (r *Router) enqueueClipboardWriteText(text string) {
	r.clipWriter.Enqueue(text, r.clipboard.WriteText, func(err error) {
		r.daemon.logger.Printf("clipboard write text failed: %v", err)
	})
}

func (r *Router) syncClipboardToPeer(peerID string, sess *tunnel.Session) {
	if !r.daemon.clipboardSyncEnabled() || r.clipboard == nil || sess == nil || sess.IsClosed() {
		return
	}
	pc := r.daemon.getController(peerID)
	if pc == nil {
		return
	}
	maxBytes := r.daemon.clipFileMaxBytes()
	maxFiles := r.daemon.clipFileMaxFiles()

	if fc, ok := r.clipboard.(kvm.FileClipboard); ok && pc.supportsFileTransfer() && maxBytes > 0 {
		files, err := fc.ReadFiles()
		if err != nil {
			note := fmt.Sprintf("clipboard read files failed: %v", err)
			r.setClipNote(note)
			r.daemon.logger.Printf("%s", note)
			return
		}
		if len(files) > 0 {
			r.clipMu.Lock()
			samePaths := filexfer.EqualPathSets(files, r.lastLocalClipPaths)
			lastSig := r.lastLocalClipSig
			peerSig := r.syncedPeerSigs[peerID]
			r.clipMu.Unlock()

			if samePaths && lastSig != "" && peerSig == lastSig {
				return
			}
			plan, perr := filexfer.BuildPlan(files, filexfer.PlanLimits{MaxBytes: maxBytes, MaxEntries: maxFiles})
			if perr != nil {
				note := fmt.Sprintf("clipboard files skipped (%v); use `dflink cp`", perr)
				r.setClipNote(note)
				r.daemon.logger.Printf("%s", note)
				return
			}
			r.clipMu.Lock()
			alreadySynced := r.syncedPeerSigs[peerID] == plan.Signature
			if !samePaths || r.lastLocalClipSig != plan.Signature {
				r.lastLocalClipPaths = append([]string(nil), files...)
				r.lastLocalClipSig = plan.Signature
			}
			r.clipMu.Unlock()
			if alreadySynced {
				return
			}

			xferCtx, done := r.startClipPushCtx()
			defer done()
			tc, err := pc.dialFileStream(xferCtx)
			if err != nil {
				note := fmt.Sprintf("clipboard file push dial failed: %v", err)
				r.setClipNote(note)
				r.daemon.logger.Printf("%s", note)
				return
			}
			defer tc.Close()
			_, err = filexfer.Push(xferCtx, tc, proto.FileTransferReqMsg{
				Version:   proto.ProtocolVersion,
				Mode:      proto.FileTransferModeClipPush,
				Signature: plan.Signature,
			}, plan, nil)
			if err != nil {
				note := fmt.Sprintf("clipboard file push failed: %v", err)
				r.setClipNote(note)
				r.daemon.logger.Printf("%s", note)
				return
			}
			r.clipMu.Lock()
			if r.syncedPeerSigs == nil {
				r.syncedPeerSigs = make(map[string]string)
			}
			r.syncedPeerSigs[peerID] = plan.Signature
			delete(r.syncedPeerTexts, peerID)
			r.lastLocalClipText = ""
			r.clipNote = ""
			r.clipMu.Unlock()
			r.daemon.logger.Printf("synced %d clipboard file(s) (%d bytes) -> peer %s", plan.FileCount, plan.TotalBytes, peerID)
			return
		}
	}

	if text, err := r.clipboard.ReadText(); err == nil && text != "" {
		r.clipMu.Lock()
		alreadySent := r.syncedPeerTexts[peerID] == text && len(r.lastLocalClipPaths) == 0
		r.clipMu.Unlock()
		if alreadySent {
			return
		}
		if err := sess.SendClipboard(text); err != nil {
			note := fmt.Sprintf("clipboard text sync failed: %v", err)
			r.setClipNote(note)
			r.daemon.logger.Printf("%s", note)
			return
		}
		r.clipMu.Lock()
		if r.syncedPeerTexts == nil {
			r.syncedPeerTexts = make(map[string]string)
		}
		r.lastLocalClipPaths = nil
		r.lastLocalClipSig = ""
		r.lastLocalClipText = text
		r.syncedPeerSigs = make(map[string]string)
		r.syncedPeerTexts[peerID] = text
		r.clipNote = ""
		r.clipMu.Unlock()
	}
}

func (r *Router) switchPeerToPeer(fromPeerID string, expectedSeq uint64, toPeerID string, leaveEdge kvm.Edge, normPos float64) {
	r.focusMu.Lock()
	defer r.focusMu.Unlock()

	r.mu.Lock()
	if r.activePeerID != fromPeerID || (expectedSeq != 0 && expectedSeq != r.activeEnterSeq) {
		r.mu.Unlock()
		return
	}
	r.mu.Unlock()

	toPC := r.daemon.getController(toPeerID)
	toSess := (*tunnel.Session)(nil)
	if toPC != nil {
		toSess = toPC.activeSession()
	}
	toPeer, ok := r.daemon.getPeerCopy(toPeerID)
	if !ok || toSess == nil || toSess.IsClosed() || !toPC.isInputReady() {
		r.mu.Lock()
		r.activePeerID = ""
		r.activeEnterSeq = 0
		r.mu.Unlock()
		if r.capturer != nil {
			_ = r.capturer.SetRemoteCapture(false, kvm.OppositeEdge(leaveEdge), normPos)
		}
		return
	}

	if fromPC := r.daemon.getController(fromPeerID); fromPC != nil {
		r.releasePeerAsync(fromPeerID, fromPC.activeSession())
	}
	r.waitPendingRelease(toPeerID)

	entryEdge := kvm.OppositeEdge(leaveEdge)
	if entryEdge == kvm.EdgeNone {
		entryEdge = kvm.EdgeLeft
	}
	r.clearPendingInput()
	r.mu.Lock()
	r.enterSeq++
	newSeq := r.enterSeq
	r.mu.Unlock()

	if err := toSess.SendEnter(r.buildEnterMsg(toPeer, toPC, entryEdge, normPos, newSeq)); err != nil {
		r.mu.Lock()
		r.activePeerID = ""
		r.activeEnterSeq = 0
		r.mu.Unlock()
		if r.capturer != nil {
			_ = r.capturer.SetRemoteCapture(false, kvm.EdgeNone, 0.5)
		}
		return
	}

	r.mu.Lock()
	r.activePeerID = toPeerID
	r.activeEnterSeq = newSeq
	r.mu.Unlock()
	r.daemon.logger.Printf("focus -> slave %q (%s) [from %s]", toPeer.Name, toPeerID, fromPeerID)
}

func (r *Router) syncActivePeerConfig() {
	r.syncMasterEdgeMask()
	r.mu.Lock()
	pid := r.activePeerID
	r.mu.Unlock()
	if pid == "" {
		return
	}
	pc := r.daemon.getController(pid)
	if pc == nil {
		return
	}
	sess := pc.activeSession()
	if sess == nil || sess.IsClosed() {
		return
	}
	peer, ok := r.daemon.getPeerCopy(pid)
	if !ok {
		return
	}
	leaveEdges := r.daemon.leaveEdgesForPeer(peer)
	leaveStrs := make([]string, 0, len(leaveEdges))
	for _, e := range leaveEdges {
		leaveStrs = append(leaveStrs, string(e))
	}
	cfg := proto.InputConfigMsg{
		LeaveEdges:   leaveStrs,
		SwapCmdCtrl:  peer.SwapCmdCtrl,
		KeyMap:       kvm.CloneKeyMapNames(peer.KeyMap),
		MouseScale:   pc.effectiveMouseScale(peer),
		ScrollScale:  peer.ScrollScale,
		InvertScroll: peer.InvertScroll,
	}
	go func(s *tunnel.Session, msg proto.InputConfigMsg) {
		_ = s.SendInputConfig(msg)
	}(sess, cfg)
}

func (r *Router) returnToLocal(warpEdge kvm.Edge, normPos float64) error {
	return r.returnToLocalIfMatch("", 0, warpEdge, normPos)
}

func (r *Router) returnToLocalIfMatch(expectedPeerID string, expectedSeq uint64, warpEdge kvm.Edge, normPos float64) error {
	r.focusMu.Lock()
	defer r.focusMu.Unlock()

	r.mu.Lock()
	if expectedPeerID != "" {
		if r.activePeerID != expectedPeerID || (expectedSeq != 0 && expectedSeq != r.activeEnterSeq) {
			r.mu.Unlock()
			return nil
		}
	}
	prev := r.activePeerID
	r.activePeerID = ""
	r.activeEnterSeq = 0
	r.mu.Unlock()
	r.clearPendingInput()

	// Restore local capture and cursor visibility FIRST so a stalled TCP write can never trap focus.
	if r.capturer != nil {
		_ = r.capturer.SetRemoteCapture(false, warpEdge, normPos)
	}
	if prev != "" {
		if pc := r.daemon.getController(prev); pc != nil {
			r.releasePeerAsync(prev, pc.activeSession())
		}
		r.daemon.logger.Printf("focus -> local")
	}
	return nil
}

func (r *Router) onPeerLeave(peerID string, slaveEdge kvm.Edge, normPos float64, seq uint64) {
	peer, ok := r.daemon.getPeerCopy(peerID)
	if !ok {
		_ = r.returnToLocalIfMatch(peerID, seq, kvm.OppositeEdge(slaveEdge), normPos)
		return
	}
	px, py := peer.Coord()
	target, isLocal, found := r.daemon.findConnectedNeighbor(px, py, slaveEdge)
	if !found || isLocal {
		_ = r.returnToLocalIfMatch(peerID, seq, kvm.OppositeEdge(slaveEdge), normPos)
		return
	}
	r.switchPeerToPeer(peerID, seq, target.NodeID, slaveEdge, normPos)
}

func (r *Router) onPeerClipboard(fromPeerID string, text string) {
	if !r.daemon.clipboardSyncEnabled() || r.clipboard == nil {
		return
	}
	r.clipMu.Lock()
	if r.lastLocalClipText == text && r.syncedPeerTexts[fromPeerID] == text && len(r.lastLocalClipPaths) == 0 {
		r.clipMu.Unlock()
		return
	}
	r.lastLocalClipPaths = nil
	r.lastLocalClipSig = ""
	r.lastLocalClipText = text
	r.syncedPeerSigs = make(map[string]string)
	r.syncedPeerTexts = map[string]string{fromPeerID: text}
	r.clipNote = ""
	r.clipMu.Unlock()
	// Write asynchronously so the tunnel read loop never blocks on clipboard I/O.
	r.enqueueClipboardWriteText(text)

	// Relay text clipboard directly when sliding from Slave A -> Slave B.
	r.mu.Lock()
	activeID := r.activePeerID
	r.mu.Unlock()
	if activeID != "" && activeID != fromPeerID {
		if pc := r.daemon.getController(activeID); pc != nil {
			if sess := pc.activeSession(); sess != nil && !sess.IsClosed() {
				go func(s *tunnel.Session, pid, t string) {
					r.clipMu.Lock()
					if r.syncedPeerTexts == nil {
						r.syncedPeerTexts = make(map[string]string)
					}
					r.syncedPeerTexts[pid] = t
					r.clipMu.Unlock()
					_ = s.SendClipboard(t)
				}(sess, activeID, text)
			}
		}
	}
}

func (r *Router) onPeerClipFilesOffer(fromPeerID string, msg proto.ClipFilesOfferMsg) {
	// Spawn immediately so the tunnel read loop never blocks on disk or file stream I/O.
	go func() {
		if !r.daemon.clipboardSyncEnabled() || r.clipboard == nil {
			return
		}
		fc, ok := r.clipboard.(kvm.FileClipboard)
		if !ok {
			return
		}
		maxBytes := r.daemon.clipFileMaxBytes()
		maxFiles := r.daemon.clipFileMaxFiles()
		if maxBytes <= 0 {
			return
		}
		if msg.TotalBytes > maxBytes {
			note := fmt.Sprintf("clipboard files skipped (%d bytes > limit %d); use `dflink cp`", msg.TotalBytes, maxBytes)
			r.setClipNote(note)
			r.daemon.logger.Printf("%s", note)
			return
		}
		if msg.FileCount > maxFiles {
			note := fmt.Sprintf("clipboard files skipped (%d files > limit %d); use `dflink cp`", msg.FileCount, maxFiles)
			r.setClipNote(note)
			r.daemon.logger.Printf("%s", note)
			return
		}
		r.clipMu.Lock()
		dup := msg.Signature != "" && r.lastLocalClipSig == msg.Signature
		r.clipMu.Unlock()
		if dup {
			return
		}

		fromPC := r.daemon.getController(fromPeerID)
		if fromPC == nil {
			return
		}
		xferCtx, done := r.startClipPullCtx()
		defer done()
		tc, err := fromPC.dialFileStream(xferCtx)
		if err != nil {
			note := fmt.Sprintf("clipboard file pull dial failed: %v", err)
			r.setClipNote(note)
			r.daemon.logger.Printf("%s", note)
			return
		}
		defer tc.Close()

		batchDir, err := r.daemon.clipCache.PrepareBatchDir()
		if err != nil {
			note := fmt.Sprintf("clipboard cache dir failed: %v", err)
			r.setClipNote(note)
			r.daemon.logger.Printf("%s", note)
			return
		}
		limits := filexfer.PlanLimits{MaxBytes: maxBytes, MaxEntries: maxFiles}
		res, err := filexfer.Pull(xferCtx, tc, proto.FileTransferReqMsg{
			Version:    proto.ProtocolVersion,
			Mode:       proto.FileTransferModeClipPull,
			TransferID: msg.TransferID,
			Signature:  msg.Signature,
		}, batchDir, limits, nil)
		if err != nil {
			_ = os.RemoveAll(batchDir)
			note := fmt.Sprintf("clipboard file pull failed: %v", err)
			r.setClipNote(note)
			r.daemon.logger.Printf("%s", note)
			return
		}
		if len(res.DestPaths) > 0 {
			if err := fc.WriteFiles(res.DestPaths); err != nil {
				note := fmt.Sprintf("clipboard write files failed: %v", err)
				r.setClipNote(note)
				r.daemon.logger.Printf("%s", note)
				return
			}
			r.clipMu.Lock()
			r.lastLocalClipPaths = append([]string(nil), res.DestPaths...)
			r.lastLocalClipSig = msg.Signature
			r.lastLocalClipText = ""
			r.syncedPeerSigs = map[string]string{fromPeerID: msg.Signature}
			r.syncedPeerTexts = make(map[string]string)
			r.clipNote = ""
			r.clipMu.Unlock()
		}
		r.daemon.clipCache.Prune()
		r.daemon.logger.Printf("received %d clipboard file(s) (%d bytes) <- peer %s", res.FileCount, res.TotalBytes, fromPeerID)

		// Relay directly to another focused Slave when sliding from Slave A -> Slave B.
		r.mu.Lock()
		activeID := r.activePeerID
		r.mu.Unlock()
		if activeID != "" && activeID != fromPeerID {
			if targetPC := r.daemon.getController(activeID); targetPC != nil {
				if targetSess := targetPC.activeSession(); targetSess != nil && !targetSess.IsClosed() {
					go r.syncClipboardToPeer(activeID, targetSess)
				}
			}
		}
	}()
}

func (r *Router) onPeerInputReadyChanged(peerID string, ready bool) {
	if !ready {
		r.mu.Lock()
		active := r.activePeerID == peerID
		r.mu.Unlock()
		if active {
			r.daemon.logger.Printf("active peer %s input became unavailable; snapping focus back to local", peerID)
			_ = r.returnToLocalIfMatch(peerID, 0, kvm.EdgeNone, 0.5)
		}
	}
	r.syncActivePeerConfig()
}

func (r *Router) onPeerDisconnected(peerID string) {
	r.syncMasterEdgeMask()
	r.clipMu.Lock()
	delete(r.syncedPeerSigs, peerID)
	delete(r.syncedPeerTexts, peerID)
	r.clipMu.Unlock()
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
	px, py := peer.Coord()
	// Enter from the edge facing toward Master (0,0).
	fromEdge := kvm.OppositeEdge(kvm.EdgeTowardOrigin(px, py))
	if fromEdge == kvm.EdgeNone {
		fromEdge = kvm.EdgeRight
	}
	return r.switchToPeer(peer.NodeID, fromEdge, 0.5, 0, 0)
}

// FocusLocal returns KVM focus immediately to the local Master machine.
func (r *Router) FocusLocal() error {
	return r.returnToLocal(kvm.EdgeNone, 0.5)
}

// FocusLocalIfRemote returns KVM focus to local only if Master is currently focused on a remote peer.
func (r *Router) FocusLocalIfRemote() error {
	r.mu.Lock()
	active := r.activePeerID != ""
	r.mu.Unlock()
	if !active {
		return nil
	}
	return r.returnToLocal(kvm.EdgeNone, 0.5)
}
