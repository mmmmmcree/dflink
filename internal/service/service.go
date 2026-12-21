package service

import (
	"fmt"
	"strings"
)

// Options configures background service installation.
type Options struct {
	Role          string // "master" or "slave"
	BinaryPath    string
	ConfigDir     string
	ControlPort   int
	DiscoveryPort int
}

func validateRole(role string) (string, error) {
	r := strings.ToLower(strings.TrimSpace(role))
	if r != "master" && r != "slave" {
		return "", fmt.Errorf("invalid role %q (expected master or slave)", role)
	}
	return r, nil
}
