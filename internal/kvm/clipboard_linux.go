//go:build linux

package kvm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const linuxClipboardTimeout = 1500 * time.Millisecond

var linuxX11Dir = "/tmp/.X11-unix"

type linuxClipboard struct{}

type linuxSessionEnv struct {
	runtimeDir     string
	waylandDisplay string
	display        string
	env            []string
}

// NewClipboard auto-detects the live Wayland or X11 session dynamically on each
// clipboard operation so long-running services keep working across logout/login.
func NewClipboard() Clipboard { return &linuxClipboard{} }

func isLiveUnixSocket(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.Mode()&os.ModeSocket == 0 {
		return false
	}
	conn, err := net.DialTimeout("unix", path, 100*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func findLiveWaylandSocket(runtimeDir, preferred string) string {
	if runtimeDir == "" {
		return ""
	}
	if preferred != "" && !strings.Contains(preferred, "/") {
		if isLiveUnixSocket(filepath.Join(runtimeDir, preferred)) {
			return preferred
		}
	}
	entries, err := os.ReadDir(runtimeDir)
	if err != nil {
		return ""
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "wayland-") || strings.HasSuffix(name, ".lock") {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if isLiveUnixSocket(filepath.Join(runtimeDir, name)) {
			return name
		}
	}
	return ""
}

func parseX11DisplayNum(display string) (string, bool) {
	d := strings.TrimSpace(display)
	if !strings.HasPrefix(d, ":") {
		return "", false
	}
	rest := d[1:]
	if dot := strings.IndexByte(rest, '.'); dot >= 0 {
		rest = rest[:dot]
	}
	if rest == "" {
		return "", false
	}
	for i := 0; i < len(rest); i++ {
		if rest[i] < '0' || rest[i] > '9' {
			return "", false
		}
	}
	return rest, true
}

func findLiveX11Display(x11Dir, preferred string, uid int) string {
	if num, ok := parseX11DisplayNum(preferred); ok {
		if isLiveUnixSocket(filepath.Join(x11Dir, "X"+num)) {
			return ":" + num
		}
	}
	entries, err := os.ReadDir(x11Dir)
	if err != nil {
		return ""
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "X") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, name := range names {
		num := name[1:]
		if _, ok := parseX11DisplayNum(":" + num); !ok {
			continue
		}
		full := filepath.Join(x11Dir, name)
		info, err := os.Stat(full)
		if err != nil {
			continue
		}
		if st, ok := info.Sys().(*syscall.Stat_t); ok && uid >= 0 && st.Uid != uint32(uid) {
			continue
		}
		if isLiveUnixSocket(full) {
			return ":" + num
		}
	}
	return ""
}

func isReadableFile(path string) bool {
	if path == "" {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

func findXAuthority(runtimeDir, homeDir, envVal string) string {
	if isReadableFile(envVal) {
		return envVal
	}
	if homeDir != "" {
		p := filepath.Join(homeDir, ".Xauthority")
		if isReadableFile(p) {
			return p
		}
	}
	if runtimeDir != "" {
		p := filepath.Join(runtimeDir, "gdm", "Xauthority")
		if isReadableFile(p) {
			return p
		}
		if matches, err := filepath.Glob(filepath.Join(runtimeDir, ".mutter-Xwaylandauth.*")); err == nil {
			sort.Strings(matches)
			for _, m := range matches {
				if isReadableFile(m) {
					return m
				}
			}
		}
	}
	return ""
}

func mergeEnv(base []string, overrides map[string]string, unset ...string) []string {
	drop := make(map[string]struct{}, len(unset)+len(overrides))
	for _, k := range unset {
		drop[k] = struct{}{}
	}
	for k := range overrides {
		drop[k] = struct{}{}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		k := entry
		if eq := strings.IndexByte(entry, '='); eq >= 0 {
			k = entry[:eq]
		}
		if _, skip := drop[k]; skip {
			continue
		}
		out = append(out, entry)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}

func detectLinuxSessionEnv() linuxSessionEnv {
	runtimeDir := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR"))
	if runtimeDir == "" {
		candidate := fmt.Sprintf("/run/user/%d", os.Getuid())
		if st, err := os.Stat(candidate); err == nil && st.IsDir() {
			runtimeDir = candidate
		}
	}
	wl := findLiveWaylandSocket(runtimeDir, strings.TrimSpace(os.Getenv("WAYLAND_DISPLAY")))
	if wl != "" {
		overrides := map[string]string{"WAYLAND_DISPLAY": wl}
		if runtimeDir != "" {
			overrides["XDG_RUNTIME_DIR"] = runtimeDir
		}
		return linuxSessionEnv{
			runtimeDir:     runtimeDir,
			waylandDisplay: wl,
			env:            mergeEnv(os.Environ(), overrides),
		}
	}
	display := findLiveX11Display(linuxX11Dir, strings.TrimSpace(os.Getenv("DISPLAY")), os.Getuid())
	if display != "" {
		overrides := map[string]string{"DISPLAY": display}
		if runtimeDir != "" {
			overrides["XDG_RUNTIME_DIR"] = runtimeDir
		}
		homeDir, _ := os.UserHomeDir()
		if xauth := findXAuthority(runtimeDir, homeDir, strings.TrimSpace(os.Getenv("XAUTHORITY"))); xauth != "" {
			overrides["XAUTHORITY"] = xauth
		}
		return linuxSessionEnv{
			runtimeDir: runtimeDir,
			display:    display,
			env:        mergeEnv(os.Environ(), overrides, "WAYLAND_DISPLAY"),
		}
	}
	return linuxSessionEnv{runtimeDir: runtimeDir}
}

func isGTKDesktop() bool {
	desk := strings.ToUpper(os.Getenv("XDG_CURRENT_DESKTOP"))
	for _, k := range []string{"GNOME", "XFCE", "CINNAMON", "MATE", "BUDGIE", "PANTHEON"} {
		if strings.Contains(desk, k) {
			return true
		}
	}
	return false
}

func (l *linuxClipboard) ReadText() (string, error) {
	sess := detectLinuxSessionEnv()
	if sess.waylandDisplay == "" && sess.display == "" {
		return "", nil
	}
	foundTool := false
	try := func(bin string, args ...string) (string, bool) {
		p, err := exec.LookPath(bin)
		if err != nil {
			return "", false
		}
		foundTool = true
		ctx, cancel := context.WithTimeout(context.Background(), linuxClipboardTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, p, args...)
		cmd.Env = sess.env
		out, err := cmd.Output()
		if err != nil {
			return "", false
		}
		return string(out), true
	}

	if sess.waylandDisplay != "" {
		if _, err := exec.LookPath("wl-paste"); err == nil {
			// Do not fall through to XWayland xclip/xsel on empty Wayland clipboards.
			if txt, ok := try("wl-paste", "--no-newline"); ok {
				return txt, nil
			}
			return "", nil
		}
	}
	if sess.display != "" {
		if txt, ok := try("xclip", "-selection", "clipboard", "-o"); ok {
			return txt, nil
		}
		if txt, ok := try("xsel", "--clipboard", "--output"); ok {
			return txt, nil
		}
	}
	if foundTool {
		return "", nil
	}
	return "", errors.New("no clipboard utility found (install wl-clipboard or xclip)")
}

func (l *linuxClipboard) WriteText(text string) error {
	sess := detectLinuxSessionEnv()
	if sess.waylandDisplay == "" && sess.display == "" {
		return nil
	}
	writeWith := func(bin string, args ...string) (bool, error) {
		p, err := exec.LookPath(bin)
		if err != nil {
			return false, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), linuxClipboardTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, p, args...)
		cmd.Env = sess.env
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return true, err
		}
		if err := cmd.Start(); err != nil {
			return true, err
		}
		_, _ = stdin.Write([]byte(text))
		_ = stdin.Close()
		return true, cmd.Wait()
	}

	if sess.waylandDisplay != "" {
		if found, err := writeWith("wl-copy"); found {
			return err
		}
	}
	if sess.display != "" {
		if found, err := writeWith("xclip", "-selection", "clipboard"); found && err == nil {
			return nil
		}
		if found, err := writeWith("xsel", "--clipboard", "--input"); found && err == nil {
			return nil
		}
	}
	return errors.New("no working clipboard utility found (install wl-clipboard or xclip)")
}

func (l *linuxClipboard) ReadFiles() ([]string, error) {
	sess := detectLinuxSessionEnv()
	if sess.waylandDisplay == "" && sess.display == "" {
		return nil, nil
	}
	readURI := func(listBin string, listArgs []string, readBin string, readArgsFn func(mime string) []string) ([]string, bool) {
		lp, err := exec.LookPath(listBin)
		if err != nil {
			return nil, false
		}
		rp, err := exec.LookPath(readBin)
		if err != nil {
			return nil, false
		}
		lctx, lcancel := context.WithTimeout(context.Background(), linuxClipboardTimeout)
		lcmd := exec.CommandContext(lctx, lp, listArgs...)
		lcmd.Env = sess.env
		typesOut, err := lcmd.Output()
		lcancel()
		if err != nil {
			return nil, false
		}
		mime := ""
		for _, line := range strings.Split(string(typesOut), "\n") {
			t := strings.TrimSpace(line)
			if t == "x-special/gnome-copied-files" {
				mime = t
				break
			}
			if t == "text/uri-list" && mime == "" {
				mime = t
			}
		}
		if mime == "" {
			return nil, true
		}
		rctx, rcancel := context.WithTimeout(context.Background(), linuxClipboardTimeout)
		rcmd := exec.CommandContext(rctx, rp, readArgsFn(mime)...)
		rcmd.Env = sess.env
		out, err := rcmd.Output()
		rcancel()
		if err != nil {
			return nil, false
		}
		return parseFileURIList(string(out)), true
	}

	if sess.waylandDisplay != "" {
		if _, err := exec.LookPath("wl-paste"); err == nil {
			if files, ok := readURI("wl-paste", []string{"--list-types"}, "wl-paste", func(mime string) []string {
				return []string{"--type", mime}
			}); ok {
				return files, nil
			}
			return nil, nil
		}
	}
	if sess.display != "" {
		if files, ok := readURI("xclip", []string{"-selection", "clipboard", "-t", "TARGETS", "-o"}, "xclip", func(mime string) []string {
			return []string{"-selection", "clipboard", "-t", mime, "-o"}
		}); ok {
			return files, nil
		}
	}
	return nil, nil
}

func (l *linuxClipboard) WriteFiles(paths []string) error {
	sess := detectLinuxSessionEnv()
	if sess.waylandDisplay == "" && sess.display == "" {
		return nil
	}
	mime := "text/uri-list"
	payload := formatFileURIList(paths)
	if isGTKDesktop() {
		mime = "x-special/gnome-copied-files"
		payload = formatGnomeCopiedFiles(paths)
	}
	if payload == "" {
		return errors.New("no file paths to write to clipboard")
	}
	writeWith := func(bin string, args ...string) (bool, error) {
		p, err := exec.LookPath(bin)
		if err != nil {
			return false, nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), linuxClipboardTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, p, args...)
		cmd.Env = sess.env
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return true, err
		}
		if err := cmd.Start(); err != nil {
			return true, err
		}
		_, _ = stdin.Write([]byte(payload))
		_ = stdin.Close()
		return true, cmd.Wait()
	}

	if sess.waylandDisplay != "" {
		if found, err := writeWith("wl-copy", "--type", mime); found {
			return err
		}
	}
	if sess.display != "" {
		if found, err := writeWith("xclip", "-selection", "clipboard", "-t", mime); found && err == nil {
			return nil
		}
	}
	return errors.New("no working clipboard utility for file list (install wl-clipboard or xclip)")
}
