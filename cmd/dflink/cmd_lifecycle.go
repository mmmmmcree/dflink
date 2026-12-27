package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"dflink/internal/config"
	"dflink/internal/crypto"
	"dflink/internal/selfinstall"
	"dflink/internal/selfupdate"
	"dflink/internal/service"
	"dflink/internal/version"
)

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
		dir, derr := config.DefaultConfigDir(*cfgDirFlag)
		if derr != nil {
			return derr
		}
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
		dir, derr := config.DefaultConfigDir(*cfgDirFlag)
		if derr != nil {
			return derr
		}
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
	if runtime.GOOS == "darwin" {
		fmt.Println("macOS note: if the installed binary is unsigned, you may need to re-grant Accessibility and Input Monitoring permissions in System Settings.")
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

func cmdService(role string, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("expected subcommand: install | restart | uninstall | status")
	}
	action := args[0]
	fs := flag.NewFlagSet(role+" service "+action, flag.ContinueOnError)
	cfgDirFlag := fs.String("config-dir", "", "config directory")
	systemFlag := fs.Bool("system", false, "linux: install system-level systemd service (pre-login / logout-safe)")
	userFlag := fs.String("user", "", "linux --system: account to run daemon as (default SUDO_USER or current)")
	if _, err := parseFlagsWithPositionals(fs, args[1:]); err != nil {
		return err
	}
	if action == "install" {
		if *systemFlag && runtime.GOOS != "linux" {
			return fmt.Errorf("--system is only supported on Linux")
		}
		if *userFlag != "" && runtime.GOOS != "linux" {
			return fmt.Errorf("--user is only supported on Linux")
		}
	}
	dir, err := service.ResolveConfigDir(*cfgDirFlag, *systemFlag, *userFlag)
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
			System:     *systemFlag,
			User:       *userFlag,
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
