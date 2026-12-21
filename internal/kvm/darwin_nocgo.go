//go:build darwin && !cgo

package kvm

import (
	"context"
	"errors"
)

var errDarwinNeedsCgo = errors.New("macOS native CoreGraphics capture/injection requires compiling on macOS with CGO_ENABLED=1 (run `go run ./scripts/build.go -target current`)")

type darwinStubCapturer struct{}

func NewCapturer() Capturer { return &darwinStubCapturer{} }

func (d *darwinStubCapturer) Start(context.Context, func(CaptureEvent)) error {
	return errDarwinNeedsCgo
}
func (d *darwinStubCapturer) SetRemoteCapture(bool, Edge, float64) error { return errDarwinNeedsCgo }
func (d *darwinStubCapturer) ScreenBounds() Rect                         { return Rect{W: 1920, H: 1080} }
func (d *darwinStubCapturer) CoordScale() float64                        { return 1.0 }
func (d *darwinStubCapturer) Stop() error                                { return nil }

type darwinStubInjector struct{ bounds Rect }

func NewInjector(cfgW, cfgH int) Injector {
	if cfgW <= 0 {
		cfgW = 1920
	}
	if cfgH <= 0 {
		cfgH = 1080
	}
	return &darwinStubInjector{bounds: Rect{W: cfgW, H: cfgH}}
}

func (d *darwinStubInjector) Start(context.Context, func(Edge, float64)) error {
	return errDarwinNeedsCgo
}
func (d *darwinStubInjector) Enter(EnterParams) error                 { return errDarwinNeedsCgo }
func (d *darwinStubInjector) UpdateConfig(InjectorConfig) error         { return errDarwinNeedsCgo }
func (d *darwinStubInjector) Inject(InputEvent) error                   { return errDarwinNeedsCgo }
func (d *darwinStubInjector) ReleaseAll() error                         { return nil }
func (d *darwinStubInjector) ScreenBounds() Rect                        { return d.bounds }
func (d *darwinStubInjector) CoordScale() float64                       { return 1.0 }
func (d *darwinStubInjector) Reset(context.Context) error               { return errDarwinNeedsCgo }
func (d *darwinStubInjector) Stop() error                               { return nil }
