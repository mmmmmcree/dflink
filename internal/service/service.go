package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"dflink/internal/ipc"
)

// Options configures background service installation.
type Options struct {
	Role          string // "master" or "slave"
	BinaryPath    string
	ConfigDir     string
	ControlPort   int
	DiscoveryPort int
	System        bool   // Linux: install /etc/systemd/system unit (pre-login / logout-safe)
	User          string // Linux --system: account to run daemon as
}

func validateRole(role string) (string, error) {
	r := strings.ToLower(strings.TrimSpace(role))
	if r != "master" && r != "slave" {
		return "", fmt.Errorf("invalid role %q (expected master or slave)", role)
	}
	return r, nil
}

func sendIPCShutdown(role, configDir string) {
	if configDir == "" {
		return
	}
	cli, cerr := ipc.NewClient(configDir, role)
	if cerr != nil {
		return
	}
	var out map[string]bool
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	_ = cli.Post(ctx, "/v1/shutdown", map[string]any{}, &out)
	cancel()
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		var st map[string]any
		pctx, pcancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		gerr := cli.Get(pctx, "/v1/status", &st)
		pcancel()
		if gerr != nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// Each platform file implements:
//   func Install(opts Options) error
//   func Uninstall(role string) error
//   func Status(role string) (string, error)
//   func IsInstalled(role string) bool
//   func RestartIfInstalled(role string, configDir string) (restarted bool, err error)
