package kvm

import (
	"context"
	"sync"
	"sync/atomic"
)

// MockCapturer is an in-memory Capturer for deterministic E2E tests.
type MockCapturer struct {
	mu         sync.Mutex
	onEvent    func(CaptureEvent)
	active     bool
	bounds     Rect
	coordScale float64
	edgeMask   uint8
	warps      []Edge
}

func NewMockCapturer(w, h int) *MockCapturer {
	if w <= 0 {
		w = 1920
	}
	if h <= 0 {
		h = 1080
	}
	return &MockCapturer{bounds: Rect{W: w, H: h}, coordScale: 1.0, edgeMask: AllEdgesMask}
}

func (m *MockCapturer) Start(_ context.Context, onEvent func(CaptureEvent)) error {
	m.mu.Lock()
	m.onEvent = onEvent
	m.mu.Unlock()
	return nil
}

func (m *MockCapturer) SetRemoteCapture(active bool, warpEdge Edge, _ float64) error {
	m.mu.Lock()
	m.active = active
	if !active && warpEdge != EdgeNone {
		m.warps = append(m.warps, warpEdge)
	}
	m.mu.Unlock()
	return nil
}

func (m *MockCapturer) ScreenBounds() Rect { return m.bounds }

func (m *MockCapturer) CoordScale() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.coordScale <= 0 {
		return 1.0
	}
	return m.coordScale
}

func (m *MockCapturer) SetCoordScale(s float64) {
	m.mu.Lock()
	m.coordScale = s
	m.mu.Unlock()
}

func (m *MockCapturer) SetEdgeMask(mask uint8) {
	m.mu.Lock()
	m.edgeMask = mask
	m.mu.Unlock()
}

func (m *MockCapturer) EdgeMask() uint8 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.edgeMask
}

func (m *MockCapturer) Stop() error { return nil }

func (m *MockCapturer) IsRemoteActive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

func (m *MockCapturer) Emit(ev CaptureEvent) {
	m.mu.Lock()
	cb := m.onEvent
	m.mu.Unlock()
	if cb != nil {
		cb(ev)
	}
}

// MockInjector is an in-memory Injector for deterministic E2E tests.
type MockInjector struct {
	mu          sync.Mutex
	onLeave     func(edge Edge, normPos float64)
	bounds      Rect
	coordScale  float64
	entered     bool
	lastEnter   EnterParams
	lastConfig  InjectorConfig
	swapCmdCtrl bool
	keyMap      map[uint16]uint16
	events      []InputEvent
	startErr    error
	releases    atomic.Int32
	resets      atomic.Int32
}

func NewMockInjector(w, h int) *MockInjector {
	if w <= 0 {
		w = 1920
	}
	if h <= 0 {
		h = 1080
	}
	return &MockInjector{bounds: Rect{W: w, H: h}, coordScale: 1.0}
}

func (m *MockInjector) Start(_ context.Context, onLeave func(edge Edge, normPos float64)) error {
	m.mu.Lock()
	m.onLeave = onLeave
	err := m.startErr
	m.mu.Unlock()
	return err
}

func (m *MockInjector) SetStartError(err error) {
	m.mu.Lock()
	m.startErr = err
	m.mu.Unlock()
}

func (m *MockInjector) LastInputError() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.startErr != nil {
		return m.startErr.Error()
	}
	return ""
}

func (m *MockInjector) Enter(p EnterParams) error {
	m.mu.Lock()
	m.entered = true
	p.LeaveEdges = append([]Edge(nil), p.LeaveEdges...)
	m.lastEnter = p
	m.swapCmdCtrl = p.SwapCmdCtrl
	m.keyMap = cloneKeyMapCodes(p.KeyMap)
	m.lastConfig = InjectorConfig{
		LeaveEdges:   append([]Edge(nil), p.LeaveEdges...),
		SwapCmdCtrl:  p.SwapCmdCtrl,
		KeyMap:       cloneKeyMapCodes(p.KeyMap),
		MouseScale:   p.MouseScale,
		ScrollScale:  p.ScrollScale,
		InvertScroll: p.InvertScroll,
	}
	m.mu.Unlock()
	return nil
}

func (m *MockInjector) UpdateConfig(cfg InjectorConfig) error {
	m.mu.Lock()
	cfg.LeaveEdges = append([]Edge(nil), cfg.LeaveEdges...)
	cfg.KeyMap = cloneKeyMapCodes(cfg.KeyMap)
	m.lastConfig = cfg
	m.swapCmdCtrl = cfg.SwapCmdCtrl
	m.keyMap = cloneKeyMapCodes(cfg.KeyMap)
	m.mu.Unlock()
	return nil
}

func (m *MockInjector) Inject(ev InputEvent) error {
	m.mu.Lock()
	if ev.Type == InputKey {
		ev.Code = ApplyKeyMap(ev.Code, m.swapCmdCtrl, m.keyMap)
	}
	m.events = append(m.events, ev)
	m.mu.Unlock()
	return nil
}

func (m *MockInjector) ReleaseAll() error {
	m.releases.Add(1)
	return nil
}

func (m *MockInjector) ScreenBounds() Rect { return m.bounds }

func (m *MockInjector) CoordScale() float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.coordScale <= 0 {
		return 1.0
	}
	return m.coordScale
}

func (m *MockInjector) SetCoordScale(s float64) {
	m.mu.Lock()
	m.coordScale = s
	m.mu.Unlock()
}

func (m *MockInjector) LastEnter() EnterParams {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := m.lastEnter
	cp.LeaveEdges = append([]Edge(nil), m.lastEnter.LeaveEdges...)
	return cp
}

func (m *MockInjector) LastConfig() InjectorConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := m.lastConfig
	cp.LeaveEdges = append([]Edge(nil), m.lastConfig.LeaveEdges...)
	return cp
}

func (m *MockInjector) Reset(context.Context) error {
	m.resets.Add(1)
	return nil
}

func (m *MockInjector) Stop() error { return nil }

func (m *MockInjector) TriggerLeave(edge Edge, normPos float64) {
	m.mu.Lock()
	cb := m.onLeave
	m.mu.Unlock()
	if cb != nil {
		cb(edge, normPos)
	}
}

func (m *MockInjector) Events() []InputEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]InputEvent(nil), m.events...)
}

func (m *MockInjector) ClearEvents() {
	m.mu.Lock()
	m.events = nil
	m.mu.Unlock()
}

func (m *MockInjector) ResetCount() int32   { return m.resets.Load() }
func (m *MockInjector) ReleaseCount() int32 { return m.releases.Load() }

// MockClipboard is an in-memory Clipboard + FileClipboard for testing.
type MockClipboard struct {
	mu    sync.Mutex
	text  string
	files []string
}

func (c *MockClipboard) ReadText() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.text, nil
}

func (c *MockClipboard) WriteText(text string) error {
	c.mu.Lock()
	c.text = text
	c.files = nil
	c.mu.Unlock()
	return nil
}

func (c *MockClipboard) ReadFiles() ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.files) == 0 {
		return nil, nil
	}
	return append([]string(nil), c.files...), nil
}

func (c *MockClipboard) WriteFiles(paths []string) error {
	c.mu.Lock()
	c.text = ""
	c.files = append([]string(nil), paths...)
	c.mu.Unlock()
	return nil
}
