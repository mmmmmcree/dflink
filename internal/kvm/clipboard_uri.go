package kvm

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

func formatFileURIList(paths []string) string {
	var lines []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		slash := filepath.ToSlash(p)
		if !strings.HasPrefix(slash, "/") {
			slash = "/" + slash
		}
		u := url.URL{Scheme: "file", Path: slash}
		lines = append(lines, u.String())
	}
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\r\n") + "\r\n"
}

// formatGnomeCopiedFiles encodes paths in the GTK x-special/gnome-copied-files format
// required by Nautilus, Nemo, Caja, and Thunar for Ctrl+V file paste.
func formatGnomeCopiedFiles(paths []string) string {
	var uris []string
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		slash := filepath.ToSlash(p)
		if !strings.HasPrefix(slash, "/") {
			slash = "/" + slash
		}
		u := url.URL{Scheme: "file", Path: slash}
		uris = append(uris, u.String())
	}
	if len(uris) == 0 {
		return ""
	}
	return "copy\n" + strings.Join(uris, "\n")
}

func parseFileURIList(raw string) []string {
	localHost, _ := os.Hostname()
	var out []string
	for i, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i == 0 && (strings.EqualFold(line, "copy") || strings.EqualFold(line, "cut")) {
			continue
		}
		u, err := url.Parse(line)
		if err != nil || !strings.EqualFold(u.Scheme, "file") {
			continue
		}
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") &&
			(localHost == "" || !strings.EqualFold(u.Host, localHost)) {
			continue
		}
		p := u.Path
		if p == "" {
			continue
		}
		// Handle Windows-style file:///C:/foo URLs when parsed cross-platform.
		if len(p) >= 3 && p[0] == '/' && ((p[1] >= 'A' && p[1] <= 'Z') || (p[1] >= 'a' && p[1] <= 'z')) && p[2] == ':' {
			p = p[1:]
		}
		out = append(out, filepath.FromSlash(p))
	}
	return out
}
