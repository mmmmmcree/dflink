package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"dflink/internal/config"
	"dflink/internal/discovery"
	"dflink/internal/filexfer"
	"dflink/internal/ipc"
	"dflink/internal/kvm"
	"dflink/internal/master"
	"dflink/internal/proto"
)

func cmdPair(args []string) error {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	addrFlag := fs.String("addr", "", "optional explicit slave IP[:port]")
	posFlag := fs.String("position", "", "position relative to master (left|right|up|down or x,y; default auto next right)")
	nameFlag := fs.String("name", "", "friendly alias for slave")
	swapFlag := fs.Bool("swap-cmd-ctrl", false, "swap Ctrl and Cmd/Meta keys for this peer")
	keymapFlag := fs.String("keymap", "", "key remapping preset/rules (e.g. mac, mac-pos, alt<->meta,capslock=lctrl, none)")
	mouseScale := fs.Float64("mouse-scale", 0, "mouse speed multiplier on top of auto DPI scale (0 = auto)")
	scrollScale := fs.Float64("scroll-scale", 0, "scroll wheel speed multiplier (0 = default 1.0)")
	invertScroll := fs.Bool("invert-scroll", false, "invert scroll wheel direction for this peer")
	pos, err := parseFlagsWithPositionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || pos[0] == "" {
		return fmt.Errorf("usage: dflink pair <token> [--addr IP] [--position right|left|up|down|x,y] [--name NAME] [--swap-cmd-ctrl] [--keymap SPEC] [--mouse-scale N] [--scroll-scale N] [--invert-scroll]")
	}
	var keyMap map[string]string
	if strings.TrimSpace(*keymapFlag) != "" {
		keyMap, err = kvm.ParseKeyMapSpec(*keymapFlag)
		if err != nil {
			return err
		}
	}
	token := pos[0]
	dir, err := config.DefaultConfigDir(*cfgDirFlag)
	if err != nil {
		return err
	}
	cli, err := ipc.NewClient(dir, "master")
	if err != nil {
		return err
	}
	body := map[string]any{
		"token":         token,
		"addr":          *addrFlag,
		"position":      *posFlag,
		"name":          *nameFlag,
		"swap_cmd_ctrl": *swapFlag,
		"mouse_scale":   *mouseScale,
		"scroll_scale":  *scrollScale,
		"invert_scroll": *invertScroll,
	}
	if len(keyMap) > 0 {
		body["key_map"] = keyMap
	}
	var rec config.PeerRecord
	err = cli.Post(context.Background(), "/v1/pair", body, &rec)
	if err != nil {
		return err
	}
	kmStr := ""
	if len(rec.KeyMap) > 0 {
		kmStr = ", keymap=" + kvm.FormatKeyMap(rec.KeyMap)
	}
	fmt.Printf("Paired with %q (%s) at %s:%d (pos=%s, swap_cmd_ctrl=%v%s, mouse_scale=%.2f)\n",
		rec.Name, rec.NodeID, rec.LastIP, rec.ControlPort, rec.Position, rec.SwapCmdCtrl, kmStr, rec.MouseScale)
	return nil
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	jsonOut := fs.Bool("json", false, "output JSON")
	if _, err := parseFlagsWithPositionals(fs, args); err != nil {
		return err
	}
	dir, err := config.DefaultConfigDir(*cfgDirFlag)
	if err != nil {
		return err
	}
	cli, err := ipc.NewClient(dir, "master")
	if err != nil {
		return err
	}
	var st master.StatusSnapshot
	if err := cli.Get(context.Background(), "/v1/status", &st); err != nil {
		return err
	}
	if *jsonOut {
		return printJSON(st)
	}
	masterAdmin := ""
	if st.Elevated != nil {
		masterAdmin = fmt.Sprintf(" admin=%v", *st.Elevated)
	}
	fmt.Printf("Master: %s (%s) | ver=%s | focus=%s | capture_ready=%v%s\n", st.Name, st.NodeID, st.Version, st.ActiveFocus, st.CaptureReady, masterAdmin)
	if st.CaptureError != "" {
		fmt.Printf("  capture_error: %s\n", st.CaptureError)
	}
	if st.ClipStatus != "" {
		fmt.Printf("  clipboard: %s\n", st.ClipStatus)
	}
	if len(st.Peers) == 0 {
		fmt.Println("No paired peers yet. Run `dflink slave pair` on slave, then `dflink pair <token>` here.")
		return nil
	}
	for _, p := range st.Peers {
		ver := p.Version
		if ver == "" {
			ver = "unknown"
		}
		peerAdmin := ""
		if p.System != nil && *p.System {
			peerAdmin = " admin=SYSTEM"
		} else if p.Elevated != nil {
			peerAdmin = fmt.Sprintf(" admin=%v", *p.Elevated)
		}
		fmt.Printf("  - %-14s os=%-7s ver=%-16s pos=%-7s state=%-12s addr=%-21s screen=%dx%d scale=%.2fx rtt=%dms input=%v%s tier=%s\n",
			p.Name, p.OS, ver, p.Position, p.State, fmt.Sprintf("%s:%d", p.LastIP, p.ControlPort),
			p.ScreenWidth, p.ScreenHeight, p.EffectiveScale, p.RTTMs, p.InputReady, peerAdmin, p.RecoveryTier)
		if len(p.KeyMap) > 0 {
			fmt.Printf("      keymap: %s\n", kvm.FormatKeyMap(p.KeyMap))
		}
		if p.LastError != "" {
			fmt.Printf("      last_error: %s\n", p.LastError)
		}
		if p.ClipStatus != "" {
			fmt.Printf("      clip_status: %s\n", p.ClipStatus)
		}
	}
	return nil
}

func cmdDiscover(args []string) error {
	fs := flag.NewFlagSet("discover", flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	timeout := fs.Duration("timeout", 2*time.Second, "discovery timeout")
	if _, err := parseFlagsWithPositionals(fs, args); err != nil {
		return err
	}
	dir, err := config.DefaultConfigDir(*cfgDirFlag)
	if err != nil {
		return err
	}
	cli, err := ipc.NewClient(dir, "master")
	if err != nil {
		return err
	}
	var found []discovery.DiscoveredPeer
	err = cli.Post(context.Background(), "/v1/discover", map[string]int{
		"timeout_ms": int(timeout.Milliseconds()),
	}, &found)
	if err != nil {
		return err
	}
	if len(found) == 0 {
		fmt.Println("No paired slaves responded to LAN broadcast.")
		return nil
	}
	for _, p := range found {
		fmt.Printf("%-14s os=%-7s id=%s ip=%s:%d ips=%v\n", p.Name, p.OS, p.NodeID, p.SourceIP, p.ControlPort, p.IPs)
	}
	return nil
}

func cmdReconnect(args []string) error {
	fs := flag.NewFlagSet("reconnect", flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	scan := fs.Bool("scan", false, "enable /24 subnet TLS-fingerprint scan fallback")
	hardReset := fs.Bool("hard-reset", false, "force reset input injector on slave")
	pos, err := parseFlagsWithPositionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("usage: dflink reconnect [peer-name] [--scan] [--hard-reset]")
	}
	peerName := ""
	if len(pos) == 1 {
		peerName = pos[0]
	}
	dir, err := config.DefaultConfigDir(*cfgDirFlag)
	if err != nil {
		return err
	}
	cli, err := ipc.NewClient(dir, "master")
	if err != nil {
		return err
	}
	var resp struct {
		Peers []master.PeerStatus `json:"peers"`
		Error string              `json:"error"`
	}
	err = cli.Post(context.Background(), "/v1/reconnect", map[string]any{
		"peer":       peerName,
		"scan":       *scan,
		"hard_reset": *hardReset,
	}, &resp)
	for _, p := range resp.Peers {
		fmt.Printf("%-14s state=%s addr=%s tier=%s input_ready=%v\n", p.Name, p.State, p.ConnectedAddr, p.RecoveryTier, p.InputReady)
	}
	return err
}

func cmdConnect(args []string) error {
	fs := flag.NewFlagSet("connect", flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	peerName := fs.String("peer", "", "optional peer name to restrict fingerprint match")
	hardReset := fs.Bool("hard-reset", false, "force reset input injector on slave")
	pos, err := parseFlagsWithPositionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || pos[0] == "" {
		return fmt.Errorf("usage: dflink connect <ip[:port]> [--peer NAME] [--hard-reset]")
	}
	addr := pos[0]
	dir, err := config.DefaultConfigDir(*cfgDirFlag)
	if err != nil {
		return err
	}
	cli, err := ipc.NewClient(dir, "master")
	if err != nil {
		return err
	}
	var st master.PeerStatus
	err = cli.Post(context.Background(), "/v1/connect", map[string]any{
		"addr":       addr,
		"peer":       *peerName,
		"hard_reset": *hardReset,
	}, &st)
	if err != nil {
		return err
	}
	fmt.Printf("Connected to %q (%s) via %s (os=%s screen=%dx%d input_ready=%v rtt=%dms)\n",
		st.Name, st.ConnectedAddr, st.RecoveryTier, st.OS, st.ScreenWidth, st.ScreenHeight, st.InputReady, st.RTTMs)
	return nil
}

func cmdDisconnect(args []string) error {
	fs := flag.NewFlagSet("disconnect", flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	pos, err := parseFlagsWithPositionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("usage: dflink disconnect [peer-name]")
	}
	peerName := ""
	if len(pos) == 1 {
		peerName = pos[0]
	}
	dir, err := config.DefaultConfigDir(*cfgDirFlag)
	if err != nil {
		return err
	}
	cli, err := ipc.NewClient(dir, "master")
	if err != nil {
		return err
	}
	var out map[string]bool
	if err := cli.Post(context.Background(), "/v1/disconnect", map[string]string{"peer": peerName}, &out); err != nil {
		return err
	}
	fmt.Println("Disconnected.")
	return nil
}

func cmdCp(args []string) error {
	fs := flag.NewFlagSet("cp", flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	addrFlag := fs.String("addr", "", "optional explicit slave IP[:port]")
	pos, err := parseFlagsWithPositionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return fmt.Errorf("usage: dflink cp <src...> <dst> [--addr IP[:PORT]] [--config-dir DIR]")
	}
	srcArgs := pos[:len(pos)-1]
	dstArg := pos[len(pos)-1]

	ctx, cancel := signalContext()
	defer cancel()

	start := time.Now()
	lastPrint := time.Time{}
	printedProgress := false
	onProgress := func(p filexfer.Progress) {
		now := time.Now()
		if !lastPrint.IsZero() && now.Sub(lastPrint) < 100*time.Millisecond && (p.TotalBytes <= 0 || p.BytesTransferred < p.TotalBytes) {
			return
		}
		lastPrint = now
		elapsed := now.Sub(start).Seconds()
		rate := ""
		if elapsed > 0.05 {
			rate = fmt.Sprintf(" (%s/s)", formatBytes(int64(float64(p.BytesTransferred)/elapsed)))
		}
		if p.TotalBytes > 0 {
			pct := float64(p.BytesTransferred) * 100 / float64(p.TotalBytes)
			if pct > 100 {
				pct = 100
			}
			fmt.Fprintf(os.Stderr, "\r%5.1f%%  %s / %s%s  %s", pct, formatBytes(p.BytesTransferred), formatBytes(p.TotalBytes), rate, p.CurrentFile)
		} else {
			fmt.Fprintf(os.Stderr, "\r%s%s  %s", formatBytes(p.BytesTransferred), rate, p.CurrentFile)
		}
		printedProgress = true
	}

	sum, err := master.Copy(ctx, srcArgs, dstArg, master.CopyOptions{
		ConfigDir:    *cfgDirFlag,
		AddrOverride: *addrFlag,
		OnProgress:   onProgress,
	})
	if printedProgress {
		fmt.Fprintln(os.Stderr)
	}
	if err != nil {
		return err
	}
	elapsed := time.Since(start)
	if sum.Direction == "push" {
		fmt.Printf("Copied %d file(s) (%s) -> %s (%s) in %s\n", sum.FileCount, formatBytes(sum.TotalBytes), sum.PeerName, sum.PeerAddr, elapsed.Truncate(10*time.Millisecond))
	} else {
		fmt.Printf("Copied %d file(s) (%s) <- %s (%s) in %s\n", sum.FileCount, formatBytes(sum.TotalBytes), sum.PeerName, sum.PeerAddr, elapsed.Truncate(10*time.Millisecond))
	}
	return nil
}

func cmdFocus(args []string) error {
	fs := flag.NewFlagSet("focus", flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	pos, err := parseFlagsWithPositionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 {
		return fmt.Errorf("usage: dflink focus <peer-name|local>")
	}
	target := "local"
	if len(pos) == 1 && pos[0] != "" {
		target = pos[0]
	}
	dir, err := config.DefaultConfigDir(*cfgDirFlag)
	if err != nil {
		return err
	}
	cli, err := ipc.NewClient(dir, "master")
	if err != nil {
		return err
	}
	var resp struct {
		OK          bool   `json:"ok"`
		ActiveFocus string `json:"active_focus"`
	}
	if err := cli.Post(context.Background(), "/v1/focus", map[string]string{"target": target}, &resp); err != nil {
		return err
	}
	fmt.Printf("Active focus: %s\n", resp.ActiveFocus)
	return nil
}

func cmdReset(args []string) error {
	fs := flag.NewFlagSet("reset", flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	hard := fs.Bool("hard", false, "force full reset of slave input injector")
	pos, err := parseFlagsWithPositionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || pos[0] == "" {
		return fmt.Errorf("usage: dflink reset <peer-name> [--hard]")
	}
	peerName := pos[0]
	dir, err := config.DefaultConfigDir(*cfgDirFlag)
	if err != nil {
		return err
	}
	cli, err := ipc.NewClient(dir, "master")
	if err != nil {
		return err
	}
	var res proto.CmdResultMsg
	if err := cli.Post(context.Background(), "/v1/reset", map[string]any{"peer": peerName, "hard": *hard}, &res); err != nil {
		return err
	}
	fmt.Printf("Reset result: ok=%v input_ready=%v message=%s\n", res.OK, res.InputReady, res.Message)
	return nil
}

func cmdLayout(args []string) error {
	if len(args) == 0 || args[0] == "show" {
		fs := flag.NewFlagSet("layout show", flag.ContinueOnError)
		cfgDirFlag := fs.String("config-dir", "", "config directory")
		subArgs := args
		if len(args) > 0 && args[0] == "show" {
			subArgs = args[1:]
		}
		if _, err := parseFlagsWithPositionals(fs, subArgs); err != nil {
			return err
		}
		dir, err := config.DefaultConfigDir(*cfgDirFlag)
		if err != nil {
			return err
		}
		nodes := []layoutNode{{label: "[Master (0,0)]", x: 0, y: 0}}
		if cli, err := ipc.NewClient(dir, "master"); err == nil {
			var st master.StatusSnapshot
			if gerr := cli.Get(context.Background(), "/v1/status", &st); gerr == nil {
				for _, p := range st.Peers {
					stateMark := "○"
					if p.State == "connected" {
						stateMark = "●"
					}
					nodes = append(nodes, layoutNode{
						label: fmt.Sprintf("%s %s %s %.2fx", stateMark, p.Name, p.Position, p.EffectiveScale),
						x:     p.PosX,
						y:     p.PosY,
					})
				}
				printLayoutGrid(nodes)
				return nil
			}
		}
		cfg, err := config.LoadMasterConfig(dir)
		if err != nil {
			return err
		}
		for _, p := range cfg.Peers {
			px, py := p.Coord()
			nodes = append(nodes, layoutNode{
				label: fmt.Sprintf("%s %s", p.Name, config.FormatCoord(px, py)),
				x:     px,
				y:     py,
			})
		}
		printLayoutGrid(nodes)
		return nil
	}
	if args[0] != "set" {
		return fmt.Errorf("usage: dflink layout <show|set> ...")
	}
	fs := flag.NewFlagSet("layout set", flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	var swapSet, swapVal bool
	var keymapSet bool
	var keymapVal map[string]string
	var invertSet, invertVal bool
	var mouseScaleSet bool
	var mouseScaleVal float64
	var scrollScaleSet bool
	var scrollScaleVal float64

	parseBool := func(s string) (bool, error) {
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true", "1", "yes":
			return true, nil
		case "false", "0", "no":
			return false, nil
		default:
			return false, fmt.Errorf("invalid bool %q", s)
		}
	}
	fs.Func("swap-cmd-ctrl", "swap Ctrl and Cmd/Meta keys (true|false)", func(s string) error {
		v, err := parseBool(s)
		if err != nil {
			return err
		}
		swapSet, swapVal = true, v
		return nil
	})
	fs.Func("keymap", "key remapping preset/rules (e.g. mac, mac-pos, alt<->meta,capslock=lctrl, none)", func(s string) error {
		m, err := kvm.ParseKeyMapSpec(s)
		if err != nil {
			return err
		}
		keymapSet = true
		keymapVal = m
		return nil
	})
	fs.Func("invert-scroll", "invert scroll wheel direction (true|false)", func(s string) error {
		v, err := parseBool(s)
		if err != nil {
			return err
		}
		invertSet, invertVal = true, v
		return nil
	})
	fs.Func("mouse-scale", "mouse speed multiplier (0 = auto DPI scale, or 0.1..10.0)", func(s string) error {
		var v float64
		if _, err := fmt.Sscanf(strings.TrimSpace(s), "%f", &v); err != nil {
			return fmt.Errorf("invalid mouse-scale %q", s)
		}
		mouseScaleSet, mouseScaleVal = true, v
		return nil
	})
	fs.Func("scroll-scale", "scroll wheel speed multiplier (0 = default 1.0, or 0.1..10.0)", func(s string) error {
		var v float64
		if _, err := fmt.Sscanf(strings.TrimSpace(s), "%f", &v); err != nil {
			return fmt.Errorf("invalid scroll-scale %q", s)
		}
		scrollScaleSet, scrollScaleVal = true, v
		return nil
	})
	pos, err := parseFlagsWithPositionals(fs, args[1:])
	if err != nil {
		return err
	}
	if len(pos) < 1 || len(pos) > 2 {
		return fmt.Errorf("usage: dflink layout set <peer-name> [left|right|up|down|x,y] [--swap-cmd-ctrl=true|false] [--keymap SPEC] [--mouse-scale N] [--scroll-scale N] [--invert-scroll=true|false]")
	}
	peerName := pos[0]
	position := ""
	if len(pos) == 2 {
		position = pos[1]
	}
	dir, err := config.DefaultConfigDir(*cfgDirFlag)
	if err != nil {
		return err
	}
	cli, err := ipc.NewClient(dir, "master")
	if err != nil {
		return err
	}
	body := map[string]any{
		"peer": peerName,
	}
	if position != "" {
		body["position"] = position
	}
	if swapSet {
		body["swap_cmd_ctrl"] = swapVal
	}
	if keymapSet {
		if keymapVal == nil {
			body["key_map"] = map[string]string{}
		} else {
			body["key_map"] = keymapVal
		}
	}
	if mouseScaleSet {
		body["mouse_scale"] = mouseScaleVal
	}
	if scrollScaleSet {
		body["scroll_scale"] = scrollScaleVal
	}
	if invertSet {
		body["invert_scroll"] = invertVal
	}
	var out map[string]bool
	if err := cli.Post(context.Background(), "/v1/layout", body, &out); err != nil {
		return err
	}
	fmt.Printf("Updated layout for %s.\n", peerName)
	return nil
}

type layoutNode struct {
	label string
	x, y  int
}

func printLayoutGrid(nodes []layoutNode) {
	minX, maxX, minY, maxY := 0, 0, 0, 0
	cell := make(map[[2]int]string, len(nodes))
	colW := 18
	for _, n := range nodes {
		if n.x < minX {
			minX = n.x
		}
		if n.x > maxX {
			maxX = n.x
		}
		if n.y < minY {
			minY = n.y
		}
		if n.y > maxY {
			maxY = n.y
		}
		cell[[2]int{n.x, n.y}] = n.label
		if len(n.label)+2 > colW {
			colW = len(n.label) + 2
		}
	}
	fmt.Println("Coordinate layout (Master is (0,0), right=+X, left=-X, up=+Y, down=-Y):")
	for y := maxY; y >= minY; y-- {
		for x := minX; x <= maxX; x++ {
			lbl := cell[[2]int{x, y}]
			if lbl == "" {
				lbl = "."
			}
			fmt.Printf("%-*s", colW, lbl)
		}
		fmt.Println()
	}
}

func cmdPeer(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("expected subcommand: list | add | remove")
	}
	switch args[0] {
	case "list":
		fs := flag.NewFlagSet("peer list", flag.ContinueOnError)
		cfgDirFlag := fs.String("config-dir", "", "config directory")
		if _, err := parseFlagsWithPositionals(fs, args[1:]); err != nil {
			return err
		}
		dir, err := config.DefaultConfigDir(*cfgDirFlag)
		if err != nil {
			return err
		}
		cfg, err := config.LoadMasterConfig(dir)
		if err != nil {
			return err
		}
		for _, p := range cfg.Peers {
			kmStr := ""
			if len(p.KeyMap) > 0 {
				kmStr = " keymap=" + kvm.FormatKeyMap(p.KeyMap)
			}
			fmt.Printf("%-14s id=%s pos=%-7s swap=%v mscale=%.2f sscale=%.2f inv=%v last=%s:%d host=%s enabled=%v%s\n",
				p.Name, p.NodeID, p.Position, p.SwapCmdCtrl, p.MouseScale, p.ScrollScale, p.InvertScroll, p.LastIP, p.ControlPort, p.Hostname, p.Enabled, kmStr)
		}
		return nil

	case "add":
		fs := flag.NewFlagSet("peer add", flag.ContinueOnError)
		cfgDirFlag := fs.String("config-dir", "", "config directory")
		nodeID := fs.String("id", "", "slave node_id")
		fp := fs.String("fp", "", "slave TLS SHA-256 fingerprint")
		pub := fs.String("pubkey", "", "slave Ed25519 public key (base64)")
		name := fs.String("name", "", "friendly peer name")
		pos := fs.String("position", "right", "screen position (left|right|up|down or x,y)")
		lastIP := fs.String("ip", "", "last known IP")
		hostname := fs.String("hostname", "", "hostname for L2 resolution recovery")
		port := fs.Int("port", config.DefaultControlPort, "control port")
		swap := fs.Bool("swap-cmd-ctrl", false, "swap Ctrl and Cmd/Meta keys")
		keymapFlag := fs.String("keymap", "", "key remapping preset/rules (e.g. mac, mac-pos, alt<->meta,capslock=lctrl, none)")
		if _, err := parseFlagsWithPositionals(fs, args[1:]); err != nil {
			return err
		}
		if *nodeID == "" || *fp == "" || *pub == "" || *name == "" {
			return fmt.Errorf("--id, --fp, --pubkey, and --name are required")
		}
		var keyMap map[string]string
		if strings.TrimSpace(*keymapFlag) != "" {
			var kerr error
			keyMap, kerr = kvm.ParseKeyMapSpec(*keymapFlag)
			if kerr != nil {
				return kerr
			}
		}
		dir, err := config.DefaultConfigDir(*cfgDirFlag)
		if err != nil {
			return err
		}
		x, y, _, err := config.ParsePosition(*pos)
		if err != nil {
			return err
		}
		rec := config.PeerRecord{
			NodeID:      *nodeID,
			Name:        *name,
			Fingerprint: strings.ToLower(*fp),
			PublicKey:   *pub,
			SwapCmdCtrl: *swap,
			KeyMap:      keyMap,
			LastIP:      *lastIP,
			Hostname:    *hostname,
			ControlPort: *port,
			Enabled:     true,
		}
		rec.SetCoord(x, y)
		if cli, err := ipc.NewClient(dir, "master"); err == nil {
			var out map[string]bool
			if err := cli.Post(context.Background(), "/v1/peer/add", rec, &out); err == nil {
				fmt.Printf("Added peer %q (%s)\n", rec.Name, rec.NodeID)
				return nil
			}
		}
		cfg, err := config.LoadMasterConfig(dir)
		if err != nil {
			return err
		}
		cfg.UpsertPeer(rec)
		if err := config.SaveMasterConfig(dir, cfg); err != nil {
			return err
		}
		fmt.Printf("Added peer %q (%s) to master.json\n", rec.Name, rec.NodeID)
		return nil

	case "remove":
		fs := flag.NewFlagSet("peer remove", flag.ContinueOnError)
		cfgDirFlag := fs.String("config-dir", "", "config directory")
		pos, err := parseFlagsWithPositionals(fs, args[1:])
		if err != nil {
			return err
		}
		if len(pos) != 1 || pos[0] == "" {
			return fmt.Errorf("usage: dflink peer remove <name-or-id> [--config-dir DIR]")
		}
		key := pos[0]
		dir, err := config.DefaultConfigDir(*cfgDirFlag)
		if err != nil {
			return err
		}
		if cli, err := ipc.NewClient(dir, "master"); err == nil {
			var out map[string]bool
			err = cli.Post(context.Background(), "/v1/peer/remove", map[string]string{"peer": key}, &out)
			if err == nil {
				fmt.Printf("Removed peer %q\n", key)
				return nil
			}
			// If daemon is reachable and returned a real error (e.g. not found), surface it.
			if !strings.Contains(err.Error(), "daemon unreachable") {
				return err
			}
		}
		cfg, err := config.LoadMasterConfig(dir)
		if err != nil {
			return err
		}
		if !cfg.RemovePeer(key) {
			return fmt.Errorf("peer %q not found", key)
		}
		if err := config.SaveMasterConfig(dir, cfg); err != nil {
			return err
		}
		fmt.Printf("Removed peer %q\n", key)
		return nil
	default:
		return fmt.Errorf("unknown peer subcommand: %s", args[0])
	}
}
