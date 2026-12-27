# dflink

[English](README.md) | 简体中文

完全独立、零 GUI、零第三方依赖、跨平台（**Windows / macOS / Linux**）的自研软件 KVM（100% Go 标准库 + 各平台原生系统 API）。

## 核心特性

- **主机主动加密连接**：主机器（Master）主动连接从属机（Slave `:24801/TCP`），采用 **TLS 1.3 + Ed25519 双向证书固定**、`TCP_NODELAY`、3–5 字节紧凑二进制帧，以及高频心跳（`1.5s` ping / `4.5s` 超时），断联时自动释放焦点与按键防卡键。
- **IP 变动免操作从属机**：一次安装和配对后自动按 `L0` 上次 IP → `L1` 签名局域网 UDP 广播（`:24802`）→ `L2` 实时主机名解析 → `L3` 可选 `/24` TLS 扫描（`--scan`）恢复；兜底直接执行 `dflink connect <ip>`。
- **二维坐标网格与统一灵敏度**：Master 位于 `(0,0)`（左 `(-1,0)`、右 `(1,0)`、上 `(0,1)`、下 `(0,-1)`），支持多机串联路由与自动 DPI 倍率换算（保留系统加速曲线，避免双重加速）。
- **统一文本与文件剪贴板**：无感 `Ctrl+C` → 切屏 → `Ctrl+V`；纯文本走现有 KVM 隧道，文件/文件夹自动切换到独立 mTLS 数据流并做 SHA-256 校验（默认上限 `512 MiB / 2000 文件`，可通过 `clip_file_max_mb` / `clip_file_max_files` 调整）；超大文件可直接用 `dflink cp`。
- **互为 Master/Slave**：同一台机器可同时运行双角色服务，内置防互锁焦点退让机制。
- **原生键鼠与自动更新**：Windows（纯 Go 低级钩子 + Raw Input 回退 + `SendInput`）、Linux（纯 Go `evdev` + `uinput`）、macOS（CoreGraphics CGO），内置免 API 限流的 `dflink update`（SHA-256 校验）。

## 安装

从 [GitHub Releases](https://github.com/mmmmmcree/dflink/releases/latest) 下载单文件并执行 `install`：

```powershell
# Windows (PowerShell)
Invoke-WebRequest -Uri https://github.com/mmmmmcree/dflink/releases/latest/download/dflink-windows-amd64.exe -OutFile dflink-windows-amd64.exe
.\dflink-windows-amd64.exe install
```

```bash
# Linux (amd64；macOS 请替换为 dflink-darwin-arm64 / dflink-darwin-amd64)
curl -fLO https://github.com/mmmmmcree/dflink/releases/latest/download/dflink-linux-amd64
chmod +x dflink-linux-amd64
./dflink-linux-amd64 install --update-shell
```

或从源码直接编译并注册（需安装 Go）：

```bash
go run ./scripts/build.go -install
```

## 快速开始

### 1. 从属机（Slave）

```bash
dflink slave service install
dflink slave pair              # 开启 5 分钟配对窗口并输出配对码
```

### 2. 主机器（Master）

```bash
dflink master service install
dflink pair <token> --position right
# 可选参数：--addr <ip>（广播被隔离时）、--swap-cmd-ctrl（Win/macOS 互换）、--name <别名>
```

### 平台权限

- **Windows**：请在**管理员 PowerShell** 中运行 `service install` / `update`，以自动放行防火墙（TCP `24801`、UDP `24802`）并以 `RunLevel: Highest` 运行（防止管理员窗口被 UIPI 静默拦截）。
- **Linux**：每台新 Linux 机器需执行一次，配置 `/dev/uinput` 与 `input` 用户组权限（Slave 凭借 `uaccess` 立即生效，Master 读取 `/dev/input/event*` 需重新登录使 `input` 组生效）：
  ```bash
  echo 'KERNEL=="uinput", MODE="0660", GROUP="input", TAG+="uaccess", OPTIONS+="static_node=uinput"' | sudo tee /etc/udev/rules.d/99-dflink-uinput.rules
  sudo modprobe uinput
  sudo udevadm control --reload-rules && sudo udevadm trigger /dev/uinput
  sudo usermod -aG input $USER
  ```
  如果需要在**退出登录、锁屏以及开机后的登录界面（GDM）**继续控制 Linux Slave，请安装为系统级 systemd 服务（会自动写入 `uinput` 开机加载与 udev 规则、以当前用户 + `SupplementaryGroups=input` 运行、复用原有 `~/.config/dflink` 配对信息，并自动停用旧的用户级服务）：
  ```bash
  sudo dflink slave service install --system
  ```
  默认用户级服务也已改为 `WantedBy=default.target`（不再绑定 `graphical-session.target`），配合 `sudo loginctl enable-linger $USER` 可在退出登录后保活；需要登录前/登录界面直接可控请使用 `--system`。剪贴板同步会在每次操作时动态探测当前活跃的 Wayland/X11 会话，在登录界面自动跳过、重新登录后自动恢复。
- **macOS**：在 *系统设置 → 隐私与安全性* 中为 `dflink` 授权**辅助功能**与**输入监控**。

## 常用命令

```bash
dflink status                                  # 状态、版本、管理员标识、坐标、倍率、RTT 与错误
dflink reconnect [peer] [--scan]               # 按 L0 -> L1 -> L2 (-> L3) 恢复连接
dflink connect <ip> [--hard-reset]             # 已知 IP 直接恢复连接（Fallback）
dflink focus <peer|local>                      # 手动切换焦点
dflink cp ./file.zip <peer>:~/Downloads/       # 大文件/目录直传（无大小限制）
dflink cp <peer>:~/logs/app.log ./             # 从从属机拉取文件/目录
dflink layout show                             # 查看以 Master(0,0) 为中心的二维网格
dflink layout set <peer> <x,y>                 # 如 -1,0 | 1,0 | 0,1 | 0,-1 | 2,0
dflink layout set <peer> --mouse-scale 1.2     # 微调灵敏度倍率（0=自动）
dflink layout set <peer> --scroll-scale 1.5 --invert-scroll=true --swap-cmd-ctrl=true
dflink update [--check]                        # 自动更新、校验 SHA-256 并重启已安装服务
dflink master service <install|restart|uninstall|status> [--system] [--user USER]
dflink slave service <install|restart|uninstall|status> [--system] [--user USER]
dflink slave status
dflink version
dflink uninstall
```

## 热键与双向互控

- **`ScrollLock`** 或 **`Ctrl + Alt + Shift + Esc`**：强制将焦点释放回本机 Master。
- **`Ctrl + Alt + 方向键`**：按方向快速切换屏幕。
- **互为 Master/Slave**：两台机器各自安装 `master` 和 `slave` 服务并互设反方向坐标（如 `(-1,0)` 与 `(1,0)`）；同机双守护进程通过本地 IPC 自动联动，避免互锁。

## 构建、测试与日志

```bash
go run ./scripts/build.go -target all          # 交叉编译产物到 dist/
go run ./scripts/build.go -target current      # 编译当前平台（macOS 自动启用 CGO）
go test ./...
```

守护进程日志自动轮转保存于 `<config-dir>/runtime/{master,slave}.log`（2 MiB）：
- Windows：`%APPDATA%\dflink`
- macOS：`~/Library/Application Support/dflink`
- Linux：`~/.config/dflink`
