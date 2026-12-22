package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"dflink/internal/config"
	"dflink/internal/crypto"
	"dflink/internal/discovery"
	"dflink/internal/filexfer"
	"dflink/internal/ipc"
	"dflink/internal/kvm"
	"dflink/internal/master"
	"dflink/internal/priority"
	"dflink/internal/proto"
	"dflink/internal/selfinstall"
	"dflink/internal/selfupdate"
	"dflink/internal/service"
	"dflink/internal/slave"
	"dflink/internal/version"
)

func main() {
	selfupdate.CleanupOldBinary()

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	var err error
	cmd := os.Args[1]
	args := os.Args[2:]

	switch cmd {
	case "-h", "--help", "help":
		printUsage()
		return
	case "-v", "--version", "version":
		fmt.Printf("dflink %s\n", version.String())
		return
	case "update":
		err = cmdUpdate(args)
	case "id":
		err = cmdID(args)
	case "install":
		err = cmdInstall(args)
	case "uninstall":
		err = cmdUninstall(args)
	case "master":
		err = cmdMaster(args)
	case "slave":
		err = cmdSlave(args)
	case "pair":
		err = cmdPair(args)
	case "status":
		err = cmdStatus(args)
	case "discover":
		err = cmdDiscover(args)
	case "reconnect":
		err = cmdReconnect(args)
	case "connect":
		err = cmdConnect(args)
	case "disconnect":
		err = cmdDisconnect(args)
	case "focus":
		err = cmdFocus(args)
	case "cp":
		err = cmdCp(args)
	case "reset":
		err = cmdReset(args)
	case "layout":
		err = cmdLayout(args)
	case "peer":
		err = cmdPeer(args)
	case "_win-clip":
		err = kvm.RunWinClipHelper(args)
	default:
		printUsage()
		err = fmt.Errorf("unknown command: %s", cmd)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`dflink - Standalone cross-platform software KVM (zero external dependencies)

Usage:
  dflink version
  dflink update [--check] [--version vX.Y.Z] [--repo owner/repo] [--web-base-url URL] [--force] [--no-restart] [--no-verify]
  dflink id [--config-dir DIR]
  dflink install [--dir PATH] [--system] [--update-shell] [--no-path] [--no-restart] [--config-dir DIR]
  dflink uninstall [--dir PATH] [--system] [--no-path]
  dflink master run [--name NAME] [--headless] [--config-dir DIR]
  dflink master service <install|restart|uninstall|status> [--config-dir DIR]
  dflink slave run [--name NAME] [--listen ADDR] [--config-dir DIR]
  dflink slave pair [--ttl 5m] [--config-dir DIR]
  dflink slave status [--json] [--config-dir DIR]
  dflink slave trust --id ID --fp FP --pubkey B64 [--name NAME] [--config-dir DIR]
  dflink slave service <install|restart|uninstall|status> [--config-dir DIR]

Master CLI commands (talk to running master daemon):
  dflink pair <token> [--addr IP[:PORT]] [--position right|left|up|down|x,y] [--name NAME] [--swap-cmd-ctrl] [--mouse-scale N] [--scroll-scale N] [--invert-scroll]
  dflink status [--json]
  dflink discover [--timeout 2s]
  dflink reconnect [peer-name] [--scan] [--hard-reset]
  dflink connect <ip[:port]> [--peer NAME] [--hard-reset]   # fallback by known IP
  dflink disconnect [peer-name]
  dflink focus <peer-name|local>
  dflink cp <src...> <dst> [--addr IP[:PORT]] [--config-dir DIR] # copy files/dirs (unlimited)
  dflink reset <peer-name> [--hard]
  dflink layout show                                        # show 2D coordinate grid (master is (0,0))
  dflink layout set <peer-name> [left|right|up|down|x,y] [--swap-cmd-ctrl=true|false] [--mouse-scale N] [--scroll-scale N] [--invert-scroll=true|false]
  dflink peer <list|add|remove>
`)
}

// parseFlagsWithPositionals allows flags both before AND after positional arguments
// (e.g., both `dflink connect --hard-reset 192.168.1.50` and `dflink connect 192.168.1.50 --hard-reset`).
func parseFlagsWithPositionals(fs *flag.FlagSet, args []string) ([]string, error) {
	var positionals []string
	var flagArgs []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positionals = append(positionals, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			// Treat negative numbers/coordinates (e.g. -1,0 or -2) as positional arguments, not flags.
			if len(a) >= 2 && a[1] >= '0' && a[1] <= '9' {
				positionals = append(positionals, a)
				continue
			}
			flagArgs = append(flagArgs, a)
			name := strings.TrimLeft(a, "-")
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				continue
			}
			f := fs.Lookup(name)
			if f == nil {
				// Let fs.Parse emit standard unknown flag error.
				continue
			}
			// Check whether this flag is a bool flag (does not consume the next arg).
			type boolFlag interface {
				IsBoolFlag() bool
			}
			if bf, ok := f.Value.(boolFlag); ok && bf.IsBoolFlag() {
				continue
			}
			if i+1 < len(args) {
				flagArgs = append(flagArgs, args[i+1])
				i++
			}
		} else {
			positionals = append(positionals, a)
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	return positionals, nil
}

func signalContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	go func() {
		select {
		case <-ch:
			cancel()
		case <-ctx.Done():
		}
		signal.Stop(ch)
	}()
	return ctx, cancel
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func cmdUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	checkOnly := fs.Bool("check", false, "only check whether a newer release is available")
	targetVer := fs.String("version", "", "install a specific release version (e.g. v0.2.0)")
	repo := fs.String("repo", version.DefaultRepo, "GitHub repository (owner/repo)")
	webBaseURL := fs.String("web-base-url", "", "optional GitHub web base URL/mirror (default https://github.com)")
	force := fs.Bool("force", false, "reinstall even if current version matches latest")
	noRestart := fs.Bool("no-restart", false, "do not restart installed master/slave services after updating")
	noVerify := fs.Bool("no-verify", false, "skip SHA256SUMS.txt checksum verification")
	cfgDirFlag := fs.String("config-dir", "", "config directory (used when restarting Windows services)")
	pos, err := parseFlagsWithPositionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("unexpected argument: %s", pos[0])
	}

	ctx, cancel := signalContext()
	defer cancel()
	res, err := selfupdate.Update(ctx, selfupdate.Options{
		CurrentVersion: version.Version,
		TargetVersion:  *targetVer,
		Repo:           *repo,
		WebBaseURL:     *webBaseURL,
		CheckOnly:      *checkOnly,
		Force:          *force,
		SkipChecksum:   *noVerify,
	})
	if err != nil {
		return err
	}

	if res.AlreadyLatest {
		fmt.Printf("Already up to date: %s (latest %s)\n", res.CurrentVersion, res.LatestVersion)
		return nil
	}
	if *checkOnly {
		fmt.Printf("Update available: %s -> %s (%s)\n", res.CurrentVersion, res.LatestVersion, res.AssetName)
		if res.ReleaseURL != "" {
			fmt.Printf("Release: %s\n", res.ReleaseURL)
		}
		return nil
	}

	checksumLabel := "skipped"
	if res.ChecksumOK {
		checksumLabel = "verified"
	}
	fmt.Printf("Updated %s -> %s (%s, sha256=%s)\n", res.CurrentVersion, res.LatestVersion, res.TargetPath, checksumLabel)

	if res.Updated && !*noRestart {
		dir, _ := config.DefaultConfigDir(*cfgDirFlag)
		for _, role := range []string{"master", "slave"} {
			restarted, rerr := service.RestartIfInstalled(role, dir)
			if rerr != nil {
				fmt.Fprintf(os.Stderr, "warning: failed to restart %s service: %v\n", role, rerr)
			} else if restarted {
				fmt.Printf("Restarted dflink %s service.\n", role)
			}
		}
	}
	if res.Note != "" {
		fmt.Println(res.Note)
	}
	return nil
}

func cmdID(args []string) error {
	fs := flag.NewFlagSet("id", flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	pos, err := parseFlagsWithPositionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("unexpected argument: %s", pos[0])
	}
	dir, err := config.DefaultConfigDir(*cfgDirFlag)
	if err != nil {
		return err
	}
	id, err := crypto.LoadOrCreateIdentity(dir)
	if err != nil {
		return err
	}
	fmt.Printf("node_id:     %s\n", id.NodeID)
	fmt.Printf("fingerprint: %s\n", id.Fingerprint)
	fmt.Printf("public_key:  %s\n", id.PublicKeyBase64())
	fmt.Printf("config_dir:  %s\n", dir)
	return nil
}

func cmdInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	dirFlag := fs.String("dir", "", "custom install directory")
	systemFlag := fs.Bool("system", false, "install system-wide (requires admin/root)")
	updateShell := fs.Bool("update-shell", false, "unix: add PATH export block to shell profile if missing")
	noPath := fs.Bool("no-path", false, "only copy binary without modifying PATH")
	noRestart := fs.Bool("no-restart", false, "do not restart installed master/slave services after installing")
	cfgDirFlag := fs.String("config-dir", "", "config directory (used when restarting Windows services)")
	pos, err := parseFlagsWithPositionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("unexpected argument: %s", pos[0])
	}
	res, err := selfinstall.Install(selfinstall.Options{
		Dir:         *dirFlag,
		System:      *systemFlag,
		UpdateShell: *updateShell,
		NoPath:      *noPath,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Installed: %s\n", res.InstalledPath)
	if res.PathUpdated {
		fmt.Printf("PATH updated: %s\n", res.BinDir)
	} else if res.AlreadyInPath {
		fmt.Printf("PATH already contains: %s\n", res.BinDir)
	}
	if !*noRestart {
		dir, _ := config.DefaultConfigDir(*cfgDirFlag)
		for _, role := range []string{"master", "slave"} {
			restarted, rerr := service.RestartIfInstalled(role, dir)
			if rerr != nil {
				fmt.Fprintf(os.Stderr, "warning: failed to restart %s service: %v\n", role, rerr)
			} else if restarted {
				fmt.Printf("Restarted dflink %s service.\n", role)
			}
		}
	}
	if res.Note != "" {
		fmt.Println(res.Note)
	}
	return nil
}

func cmdUninstall(args []string) error {
	fs := flag.NewFlagSet("uninstall", flag.ContinueOnError)
	dirFlag := fs.String("dir", "", "custom install directory")
	systemFlag := fs.Bool("system", false, "uninstall system-wide copy")
	noPath := fs.Bool("no-path", false, "only remove binary without modifying PATH")
	pos, err := parseFlagsWithPositionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		return fmt.Errorf("unexpected argument: %s", pos[0])
	}
	res, err := selfinstall.Uninstall(selfinstall.Options{
		Dir:    *dirFlag,
		System: *systemFlag,
		NoPath: *noPath,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Removed: %s\n", res.InstalledPath)
	if res.PathUpdated {
		fmt.Printf("Removed from PATH: %s\n", res.BinDir)
	}
	if res.Note != "" {
		fmt.Println(res.Note)
	}
	return nil
}

func cmdMaster(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("expected subcommand: run | service")
	}
	switch args[0] {
	case "run":
		fs := flag.NewFlagSet("master run", flag.ContinueOnError)
		cfgDirFlag := fs.String("config-dir", "", "config directory")
		nameFlag := fs.String("name", "", "set master name in master.json")
		headless := fs.Bool("headless", false, "disable local OS input capture hook")
		if _, err := parseFlagsWithPositionals(fs, args[1:]); err != nil {
			return err
		}
		dir, err := config.DefaultConfigDir(*cfgDirFlag)
		if err != nil {
			return err
		}
		if *nameFlag != "" {
			cfg, err := config.LoadMasterConfig(dir)
			if err != nil {
				return err
			}
			cfg.Name = *nameFlag
			if err := config.SaveMasterConfig(dir, cfg); err != nil {
				return err
			}
		}
		priority.Boost()
		logger, closeLog := openDaemonLogger(dir, "master")
		defer closeLog()
		d, err := master.New(master.Options{ConfigDir: dir, Headless: *headless, Logger: logger})
		if err != nil {
			return err
		}
		ctx, cancel := signalContext()
		defer cancel()
		return d.Run(ctx)

	case "service":
		return cmdService("master", args[1:])
	default:
		return fmt.Errorf("unknown master subcommand: %s", args[0])
	}
}

func cmdSlave(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("expected subcommand: run | pair | trust | service | status")
	}
	switch args[0] {
	case "run":
		fs := flag.NewFlagSet("slave run", flag.ContinueOnError)
		cfgDirFlag := fs.String("config-dir", "", "config directory")
		nameFlag := fs.String("name", "", "set slave name in slave.json")
		listenFlag := fs.String("listen", "", "set control listen address in slave.json (e.g. 0.0.0.0:24801)")
		if _, err := parseFlagsWithPositionals(fs, args[1:]); err != nil {
			return err
		}
		dir, err := config.DefaultConfigDir(*cfgDirFlag)
		if err != nil {
			return err
		}
		if *nameFlag != "" || *listenFlag != "" {
			cfg, err := config.LoadSlaveConfig(dir)
			if err != nil {
				return err
			}
			if *nameFlag != "" {
				cfg.Name = *nameFlag
			}
			if *listenFlag != "" {
				cfg.ListenAddr = *listenFlag
			}
			if err := config.SaveSlaveConfig(dir, cfg); err != nil {
				return err
			}
		}
		priority.Boost()
		logger, closeLog := openDaemonLogger(dir, "slave")
		defer closeLog()
		a, err := slave.New(slave.Options{ConfigDir: dir, Logger: logger})
		if err != nil {
			return err
		}
		ctx, cancel := signalContext()
		defer cancel()
		return a.Run(ctx)

	case "pair":
		fs := flag.NewFlagSet("slave pair", flag.ContinueOnError)
		cfgDirFlag := fs.String("config-dir", "", "config directory")
		ttlFlag := fs.Duration("ttl", 5*time.Minute, "pairing window duration (>= 1s)")
		if _, err := parseFlagsWithPositionals(fs, args[1:]); err != nil {
			return err
		}
		if *ttlFlag < time.Second {
			return fmt.Errorf("--ttl must be at least 1s")
		}
		dir, err := config.DefaultConfigDir(*cfgDirFlag)
		if err != nil {
			return err
		}
		if cli, err := ipc.NewClient(dir, "slave"); err == nil {
			var resp slave.PairStartResponse
			err = cli.Post(context.Background(), "/v1/pair/start", map[string]int{
				"ttl_seconds": int(ttlFlag.Seconds()),
			}, &resp)
			if err == nil {
				fmt.Printf("Pairing window open until %s\n", resp.Expires)
				fmt.Printf("Pair token: %s\n", resp.Token)
				fmt.Printf("Run on master:\n  dflink pair %s --position right\n", resp.Token)
				return nil
			}
		}
		a, err := slave.New(slave.Options{ConfigDir: dir, DisableIPC: true})
		if err != nil {
			return err
		}
		ctx, cancel := signalContext()
		defer cancel()
		if err := a.Start(ctx); err != nil {
			return err
		}
		defer a.Close()
		beforeCount := len(a.Status().TrustedMasters)
		resp := a.StartPairingWindow(*ttlFlag)
		fmt.Printf("Standalone pairing listener active until %s\n", resp.Expires)
		fmt.Printf("Pair token: %s\n", resp.Token)
		fmt.Printf("Run on master:\n  dflink pair %s --position right\n", resp.Token)
		fmt.Println("Press Ctrl+C to cancel...")
		ticker := time.NewTicker(300 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				st := a.Status()
				if !st.PairingActive {
					if len(st.TrustedMasters) > beforeCount {
						fmt.Println("Pairing complete.")
						return nil
					}
					return fmt.Errorf("pairing window expired")
				}
			}
		}

	case "trust":
		fs := flag.NewFlagSet("slave trust", flag.ContinueOnError)
		cfgDirFlag := fs.String("config-dir", "", "config directory")
		nodeID := fs.String("id", "", "master node_id")
		fp := fs.String("fp", "", "master TLS SHA-256 fingerprint")
		pub := fs.String("pubkey", "", "master Ed25519 public key (base64)")
		name := fs.String("name", "master", "friendly master name")
		if _, err := parseFlagsWithPositionals(fs, args[1:]); err != nil {
			return err
		}
		if *nodeID == "" || *fp == "" || *pub == "" {
			return fmt.Errorf("--id, --fp, and --pubkey are required")
		}
		dir, err := config.DefaultConfigDir(*cfgDirFlag)
		if err != nil {
			return err
		}
		m := config.TrustedMaster{
			NodeID:      *nodeID,
			Name:        *name,
			Fingerprint: strings.ToLower(*fp),
			PublicKey:   *pub,
			PairedAt:    time.Now().Format(time.RFC3339),
		}
		if cli, err := ipc.NewClient(dir, "slave"); err == nil {
			var out map[string]bool
			if err := cli.Post(context.Background(), "/v1/trust", m, &out); err == nil {
				fmt.Printf("Trusted master %q (%s)\n", m.Name, m.NodeID)
				return nil
			}
		}
		cfg, err := config.LoadSlaveConfig(dir)
		if err != nil {
			return err
		}
		cfg.UpsertTrustedMaster(m)
		if err := config.SaveSlaveConfig(dir, cfg); err != nil {
			return err
		}
		fmt.Printf("Trusted master %q (%s) saved to slave.json\n", m.Name, m.NodeID)
		return nil

	case "status":
		fs := flag.NewFlagSet("slave status", flag.ContinueOnError)
		cfgDirFlag := fs.String("config-dir", "", "config directory")
		jsonOut := fs.Bool("json", false, "output JSON")
		if _, err := parseFlagsWithPositionals(fs, args[1:]); err != nil {
			return err
		}
		dir, err := config.DefaultConfigDir(*cfgDirFlag)
		if err != nil {
			return err
		}
		cli, err := ipc.NewClient(dir, "slave")
		if err != nil {
			return err
		}
		var st slave.StatusSnapshot
		if err := cli.Get(context.Background(), "/v1/status", &st); err != nil {
			return err
		}
		if *jsonOut {
			return printJSON(st)
		}
		fmt.Printf("Slave: %s (%s) os=%s ver=%s screen=%dx%d\n", st.Name, st.NodeID, st.OS, st.Version, st.ScreenWidth, st.ScreenHeight)
		elevStr := ""
		if st.System != nil && *st.System {
			elevStr = " | Admin: SYSTEM (UAC-ready)"
		} else if st.Elevated != nil {
			elevStr = fmt.Sprintf(" | Admin: %v", *st.Elevated)
		}
		fmt.Printf("Control port: %d | Discovery port: %d | Input ready: %v%s\n", st.ControlPort, st.DiscoveryPort, st.InputReady, elevStr)
		if st.InputError != "" {
			fmt.Printf("Input error: %s\n", st.InputError)
		}
		if st.ClipStatus != "" {
			fmt.Printf("Clipboard: %s\n", st.ClipStatus)
		}
		remoteStr := ""
		if st.RemoteControlled {
			remoteStr = " | Remote controlled: true"
		}
		fmt.Printf("Master connected: %v%s | Trusted masters: %d | Pairing active: %v\n", st.MasterConnected, remoteStr, len(st.TrustedMasters), st.PairingActive)
		return nil

	case "service-host":
		fs := flag.NewFlagSet("slave service-host", flag.ContinueOnError)
		cfgDirFlag := fs.String("config-dir", "", "config directory")
		if _, err := parseFlagsWithPositionals(fs, args[1:]); err != nil {
			return err
		}
		dir, err := config.DefaultConfigDir(*cfgDirFlag)
		if err != nil {
			return err
		}
		return service.RunWindowsServiceHost("slave", dir)

	case "service":
		return cmdService("slave", args[1:])
	default:
		return fmt.Errorf("unknown slave subcommand: %s", args[0])
	}
}

func cmdService(role string, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("expected subcommand: install | restart | uninstall | status")
	}
	action := args[0]
	fs := flag.NewFlagSet(role+" service "+action, flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	if _, err := parseFlagsWithPositionals(fs, args[1:]); err != nil {
		return err
	}
	dir, err := config.DefaultConfigDir(*cfgDirFlag)
	if err != nil {
		return err
	}

	switch action {
	case "install":
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil {
			exe = resolved
		}
		opts := service.Options{
			Role:       role,
			BinaryPath: exe,
			ConfigDir:  dir,
		}
		if role == "slave" {
			scfg, err := config.LoadSlaveConfig(dir)
			if err == nil {
				opts.DiscoveryPort = scfg.DiscoveryPort
				if idx := strings.LastIndexByte(scfg.ListenAddr, ':'); idx >= 0 {
					_, _ = fmt.Sscanf(scfg.ListenAddr[idx+1:], "%d", &opts.ControlPort)
				}
			}
		}
		if err := service.Install(opts); err != nil {
			return err
		}
		fmt.Printf("dflink %s service installed and started (config_dir=%s)\n", role, dir)
		if userDir, err := selfinstall.DefaultInstallDir(false); err == nil {
			sysDir, _ := selfinstall.DefaultInstallDir(true)
			exeDir := filepath.Dir(exe)
			if !strings.EqualFold(exeDir, userDir) && (sysDir == "" || !strings.EqualFold(exeDir, sysDir)) {
				fmt.Printf("tip: service points to %s; run `dflink install` first so it uses a stable installed path.\n", exe)
			}
		}
		return nil
	case "restart":
		restarted, err := service.RestartIfInstalled(role, dir)
		if err != nil {
			return err
		}
		if !restarted {
			return fmt.Errorf("dflink %s service is not installed", role)
		}
		fmt.Printf("dflink %s service restarted\n", role)
		return nil
	case "uninstall":
		if err := service.Uninstall(role); err != nil {
			return err
		}
		fmt.Printf("dflink %s service uninstalled\n", role)
		return nil
	case "status":
		out, err := service.Status(role)
		if err != nil {
			return err
		}
		fmt.Println(out)
		return nil
	default:
		return fmt.Errorf("unknown service action: %s", action)
	}
}

func cmdPair(args []string) error {
	fs := flag.NewFlagSet("pair", flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	addrFlag := fs.String("addr", "", "optional explicit slave IP[:port]")
	posFlag := fs.String("position", "", "position relative to master (left|right|up|down or x,y; default auto next right)")
	nameFlag := fs.String("name", "", "friendly alias for slave")
	swapFlag := fs.Bool("swap-cmd-ctrl", false, "swap Ctrl and Cmd/Meta keys for this peer")
	mouseScale := fs.Float64("mouse-scale", 0, "mouse speed multiplier on top of auto DPI scale (0 = auto)")
	scrollScale := fs.Float64("scroll-scale", 0, "scroll wheel speed multiplier (0 = default 1.0)")
	invertScroll := fs.Bool("invert-scroll", false, "invert scroll wheel direction for this peer")
	pos, err := parseFlagsWithPositionals(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 || pos[0] == "" {
		return fmt.Errorf("usage: dflink pair <token> [--addr IP] [--position right|left|up|down|x,y] [--name NAME] [--swap-cmd-ctrl] [--mouse-scale N] [--scroll-scale N] [--invert-scroll]")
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
	var rec config.PeerRecord
	err = cli.Post(context.Background(), "/v1/pair", map[string]any{
		"token":         token,
		"addr":          *addrFlag,
		"position":      *posFlag,
		"name":          *nameFlag,
		"swap_cmd_ctrl": *swapFlag,
		"mouse_scale":   *mouseScale,
		"scroll_scale":  *scrollScale,
		"invert_scroll": *invertScroll,
	}, &rec)
	if err != nil {
		return err
	}
	fmt.Printf("Paired with %q (%s) at %s:%d (pos=%s, swap_cmd_ctrl=%v, mouse_scale=%.2f)\n",
		rec.Name, rec.NodeID, rec.LastIP, rec.ControlPort, rec.Position, rec.SwapCmdCtrl, rec.MouseScale)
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

func formatBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.2f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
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
		return fmt.Errorf("usage: dflink layout set <peer-name> [left|right|up|down|x,y] [--swap-cmd-ctrl=true|false] [--mouse-scale N] [--scroll-scale N] [--invert-scroll=true|false]")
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
			fmt.Printf("%-14s id=%s pos=%-7s swap=%v mscale=%.2f sscale=%.2f inv=%v last=%s:%d host=%s enabled=%v\n",
				p.Name, p.NodeID, p.Position, p.SwapCmdCtrl, p.MouseScale, p.ScrollScale, p.InvertScroll, p.LastIP, p.ControlPort, p.Hostname, p.Enabled)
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
		if _, err := parseFlagsWithPositionals(fs, args[1:]); err != nil {
			return err
		}
		if *nodeID == "" || *fp == "" || *pub == "" || *name == "" {
			return fmt.Errorf("--id, --fp, --pubkey, and --name are required")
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
