package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"dflink/internal/kvm"
	"dflink/internal/selfupdate"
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
  dflink master service <install|restart|uninstall|status> [--system] [--user USER] [--config-dir DIR]
  dflink slave run [--name NAME] [--listen ADDR] [--config-dir DIR]
  dflink slave pair [--ttl 5m] [--config-dir DIR]
  dflink slave status [--json] [--config-dir DIR]
  dflink slave trust --id ID --fp FP --pubkey B64 [--name NAME] [--config-dir DIR]
  dflink slave service <install|restart|uninstall|status> [--system] [--user USER] [--config-dir DIR]

Master CLI commands (talk to running master daemon):
  dflink pair <token> [--addr IP[:PORT]] [--position right|left|up|down|x,y] [--name NAME] [--swap-cmd-ctrl] [--keymap SPEC] [--mouse-scale N] [--scroll-scale N] [--invert-scroll]
  dflink status [--json]
  dflink discover [--timeout 2s]
  dflink reconnect [peer-name] [--scan] [--hard-reset]
  dflink connect <ip[:port]> [--peer NAME] [--hard-reset]   # fallback by known IP
  dflink disconnect [peer-name]
  dflink focus <peer-name|local>
  dflink cp <src...> <dst> [--addr IP[:PORT]] [--config-dir DIR] # copy files/dirs (unlimited)
  dflink reset <peer-name> [--hard]
  dflink layout show                                        # show 2D coordinate grid (master is (0,0))
  dflink layout set <peer-name> [left|right|up|down|x,y] [--swap-cmd-ctrl=true|false] [--keymap SPEC] [--mouse-scale N] [--scroll-scale N] [--invert-scroll=true|false]
  dflink peer <list|add|remove>

Keymap presets & rules (--keymap SPEC):
  win-compat                         full Windows keyboard/shortcut logic on macOS (Ctrl+C/V everywhere, Win+C/Ctrl+Shift+C=SIGINT, Alt+Tab, Home/End, Win+*)
  mac | win-to-mac | swap-cmd-ctrl   swap Ctrl <-> Cmd/Meta (semantic shortcuts)
  mac-pos | swap-alt-meta            swap Alt/Opt <-> Cmd/Meta (physical thumb key)
  none                               clear custom keymap
  A<->B, C=D                         swap or remap individual keys (e.g. "mac-pos,capslock=lctrl")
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
