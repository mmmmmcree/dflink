package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
)

const maxDaemonLogBytes = 2 << 20 // 2 MiB

type rotatingLogWriter struct {
	mu   sync.Mutex
	path string
	f    *os.File
	size int64
}

func newRotatingLogWriter(path string) (*rotatingLogWriter, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	var size int64
	if st, err := f.Stat(); err == nil {
		size = st.Size()
	}
	return &rotatingLogWriter{path: path, f: f, size: size}, nil
}

func (w *rotatingLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return len(p), nil
	}
	if w.size+int64(len(p)) > maxDaemonLogBytes {
		_ = w.f.Close()
		w.f = nil
		oldPath := w.path + ".old"
		_ = os.Remove(oldPath)
		_ = os.Rename(w.path, oldPath)
		f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return len(p), nil
		}
		w.f = f
		w.size = 0
	}
	n, err := w.f.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *rotatingLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// openDaemonLogger tees daemon logs to both stdout and <configDir>/runtime/<role>.log
// so hidden background services (e.g. Windows wscript.exe) keep diagnostic traces.
func openDaemonLogger(configDir, role string) (*log.Logger, func()) {
	prefix := fmt.Sprintf("[dflink-%s] ", role)
	runtimeDir := filepath.Join(configDir, "runtime")
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		return log.New(os.Stdout, prefix, log.LstdFlags), func() {}
	}
	rot, err := newRotatingLogWriter(filepath.Join(runtimeDir, role+".log"))
	if err != nil {
		return log.New(os.Stdout, prefix, log.LstdFlags), func() {}
	}
	return log.New(io.MultiWriter(os.Stdout, rot), prefix, log.LstdFlags), func() { _ = rot.Close() }
}
