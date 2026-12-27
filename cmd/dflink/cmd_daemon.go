package main

import (
	"context"
	"flag"
	"fmt"
	"strings"
	"time"

	"dflink/internal/config"
	"dflink/internal/ipc"
	"dflink/internal/master"
	"dflink/internal/priority"
	"dflink/internal/service"
	"dflink/internal/slave"
)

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
		connStr := fmt.Sprintf("%v", st.MasterConnected)
		if len(st.ConnectedMasters) > 1 {
			connStr = fmt.Sprintf("true (%d)", len(st.ConnectedMasters))
		}
		fmt.Printf("Master connected: %s%s | Trusted masters: %d | Pairing active: %v\n", connStr, remoteStr, len(st.TrustedMasters), st.PairingActive)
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
