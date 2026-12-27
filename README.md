# dflink

English | [简体中文](README.zh-CN.md)

Standalone, zero-GUI, zero-third-party-dependency, cross-platform (**Windows / macOS / Linux**) software KVM written in Go (100% stdlib + native OS APIs).

## Features

- **Master-initiated encrypted tunnel**: TLS 1.3 + Ed25519 pinned-cert single TCP connection (`:24801`, `TCP_NODELAY`), compact 3–5 byte binary input frames, and fast heartbeat (`1.5s` ping / `4.5s` timeout) with automatic focus return and key release on disconnect.
- **Zero-touch IP recovery**: After one-time setup, reconnect recovers automatically via `L0` last IP → `L1` signed LAN UDP broadcast (`:24802`) → `L2` fresh hostname lookup → `L3` optional `/24` TLS scan (`--scan`). Direct IP fallback: `dflink connect <ip>`.
- **2D coordinate layout & unified sensitivity**: Master sits at `(0,0)` (left `(-1,0)`, right `(1,0)`, up `(0,1)`, down `(0,-1)`) with multi-hop routing and automatic DPI/scale conversion (preserving native acceleration without double acceleration).
- **Unified text & file clipboard**: Press `Ctrl+C` -> switch screen -> `Ctrl+V` transparently; plain text stays in-band while files/folders automatically stream over an independent mTLS connection (SHA-256 verified, default limit `512 MiB / 2000 files`, configurable via `clip_file_max_mb` / `clip_file_max_files`). Use `dflink cp` for arbitrarily large files.
- **Mutual Master/Slave**: Both roles can run on the same host with automatic anti-deadlock focus yield.
- **Native input & self-update**: Windows (pure Go LL hooks + Raw Input fallback + `SendInput`), Linux (pure Go `evdev` + `uinput`), macOS (CoreGraphics CGO), plus rate-limit-free `dflink update` with SHA-256 verification.

## Install

Download the latest release binary from [GitHub Releases](https://github.com/mmmmmcree/dflink/releases/latest) and run `install`:

```powershell
# Windows (PowerShell)
Invoke-WebRequest -Uri https://github.com/mmmmmcree/dflink/releases/latest/download/dflink-windows-amd64.exe -OutFile dflink-windows-amd64.exe
.\dflink-windows-amd64.exe install
```

```bash
# Linux (amd64; use dflink-darwin-arm64 / dflink-darwin-amd64 on macOS)
curl -fLO https://github.com/mmmmmcree/dflink/releases/latest/download/dflink-linux-amd64
chmod +x dflink-linux-amd64
./dflink-linux-amd64 install --update-shell
```

Or build and register from source (requires Go):

```bash
go run ./scripts/build.go -install
```

## Quick Start

### 1. Slave

```bash
dflink slave service install
dflink slave pair              # opens a 5-min window and prints pairing token
```

### 2. Master

```bash
dflink master service install
dflink pair <token> --position right
# Options: --addr <ip> (if broadcast is blocked), --swap-cmd-ctrl (Win <-> macOS), --name <alias>
```

### Platform Permissions

- **Windows**: Run `service install` / `update` in an **Administrator PowerShell** to configure firewall rules (TCP `24801`, UDP `24802`) and run at `RunLevel: Highest` (required so Slave can control elevated windows without UIPI blocking).
- **Linux**: Grant `/dev/uinput` and `input` group access (required once on each new Linux machine; Slave takes effect immediately via `uaccess`, while Master `/dev/input/event*` requires re-login for the `input` group):
  ```bash
  echo 'KERNEL=="uinput", MODE="0660", GROUP="input", TAG+="uaccess", OPTIONS+="static_node=uinput"' | sudo tee /etc/udev/rules.d/99-dflink-uinput.rules
  sudo modprobe uinput
  sudo udevadm control --reload-rules && sudo udevadm trigger /dev/uinput
  sudo usermod -aG input $USER
  ```
  To keep Linux Slave connected across logout and controllable on the login screen (GDM) before sign-in, install it as a system-level systemd service instead (automatically writes `uinput` boot/udev rules, runs as your user with `SupplementaryGroups=input`, reuses `~/.config/dflink`, and disables any old user-level unit):
  ```bash
  sudo dflink slave service install --system
  ```
  Default user-level units now use `WantedBy=default.target` (no longer tied to `graphical-session.target`), so `sudo loginctl enable-linger $USER` also keeps them alive after logout (use `--system` if you need pre-login / GDM control without waiting for session login). Clipboard sync dynamically detects live Wayland/X11 sessions and skips gracefully at the login screen.
- **macOS**: Grant **Accessibility** and **Input Monitoring** to `dflink` in *System Settings → Privacy & Security*.

## Common Commands

```bash
dflink status                                  # status, version, admin flag, coords, scale, RTT, errors
dflink reconnect [peer] [--scan]               # L0 -> L1 -> L2 (-> L3) recovery
dflink connect <ip> [--hard-reset]             # direct IP fallback
dflink focus <peer-name|local>                 # switch focus manually
dflink cp ./file.zip <peer>:~/Downloads/       # copy large files/dirs directly (no size limit)
dflink cp <peer>:~/logs/app.log ./             # pull files/dirs from slave
dflink layout show                             # show 2D grid around Master (0,0)
dflink layout set <peer> <x,y>                 # e.g. -1,0 | 1,0 | 0,1 | 0,-1 | 2,0
dflink layout set <peer> --mouse-scale 1.2     # fine-tune speed (0 = auto)
dflink layout set <peer> --scroll-scale 1.5 --invert-scroll=true --swap-cmd-ctrl=true
dflink update [--check]                        # update binary, verify SHA-256, restart services
dflink master service <install|restart|uninstall|status> [--system] [--user USER]
dflink slave service <install|restart|uninstall|status> [--system] [--user USER]
dflink slave status
dflink version
dflink uninstall
```

## Hotkeys & Mutual Control

- **`ScrollLock`** or **`Ctrl + Alt + Shift + Esc`**: Force-return focus to local Master.
- **`Ctrl + Alt + Arrow`**: Switch focus to adjacent screen.
- **Mutual Master/Slave**: Install both `master` and `slave` services on each host and pair with opposite coordinates (e.g. `(-1,0)` and `(1,0)`). Co-located daemons coordinate via loopback IPC to prevent mutual focus deadlock.

## Build, Test & Logs

```bash
go run ./scripts/build.go -target all          # cross-compile release targets to dist/
go run ./scripts/build.go -target current      # native build (enables CGO on macOS)
go test ./...
```

Daemon logs rotate automatically at `<config-dir>/runtime/{master,slave}.log` (2 MiB):
- Windows: `%APPDATA%\dflink`
- macOS: `~/Library/Application Support/dflink`
- Linux: `~/.config/dflink`
