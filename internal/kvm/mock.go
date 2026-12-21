package kvm

import (
	"context"
	"sync"
	"sync/atomic"
)

// MockCapturer is an in-memory Capturer for deterministic E2E tests.
type MockCapturer struct {
	mu      sync.Mutex
	onEvent func(CaptureEvent)
	active  bool
	bounds  Rect
	warps   []Edge
}

func NewMockCapturer(w, h int) *MockCapturer {
	if w <= 0 {
		w = 1920
	}
	if h <= 0 {
		h = 1080
	}
	return &MockCapturer{bounds: Rect{W: w, H: h}}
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
func (m *MockCapturer) Stop() error        { return nil }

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
	entered     bool
	entryEdge   Edge
	returnEdge  Edge
	swapCmdCtrl bool
	events      []InputEvent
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
	return &MockInjector{bounds: Rect{W: w, H: h}}
}

func (m *MockInjector) Start(_ context.Context, onLeave func(edge Edge, normPos float64)) error {
	m.mu.Lock()
	m.onLeave = onLeave
	m.mu.Unlock()
	return nil
}

func (m *MockInjector) Enter(entryEdge Edge, _ float64, returnEdge Edge, swapCmdCtrl bool) error {
	m.mu.Lock()
	m.entered = true
	m.entryEdge = entryEdge
	m.returnEdge = returnEdge
	m.swapCmdCtrl = swapCmdCtrl
	m.mu.Unlock()
	return nil
}

func (m *MockInjector) Inject(ev InputEvent) error {
	m.mu.Lock()
	if ev.Type == InputKey {
		ev.Code = ApplySwapCmdCtrl(ev.Code, m.swapCmdCtrl)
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

// MockClipboard is an in-memory Clipboard for testing.
type MockClipboard struct {
	mu   sync.Mutex
	text string
}

func (c *MockClipboard) ReadText() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.text, nil
}

func (c *MockClipboard) WriteText(text string) error {
	c.mu.Lock()
	c.text = text
	c.mu.Unlock()
	return nil
}
