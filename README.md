# dflink

**完全独立**、零 GUI、零第三方依赖、跨平台（Windows / macOS / Linux）的自研软件 KVM 工具。

不依赖任何第三方 Go 模块（100% Go 标准库 + 各平台原生系统 API）。

## 核心特性

1. **主机主动发起连接（控制权在主机）**：
   - 主机器（Master）主动向从属机（Slave `:24801`）建立 **TLS 1.3 + Ed25519 双向证书固定** 单连接（开启 `TCP_NODELAY`）。
   - 所有鼠标/键盘/滚轮/剪贴板事件以 **紧凑二进制帧（3~5 字节）** 直接走该加密连接，低延迟且零 JSON 热点开销。
   - 应用层高频心跳（`1.5s` ping / `4.5s` 超时判死链），断联时主机焦点**自动瞬时回到本机**，从属端**自动释放所有按键/鼠标**防止卡键。
2. **IP 变了也无需再操作从属机**：
   - 一次性安装服务 + 一次性配对后，主路径 `dflink reconnect` 与后台自动重连按层级恢复：
     - `L0`：直连上次已知 IP
     - `L1`：同局域网签名 UDP 广播发现（`:24802`，遍历每张活跃 IPv4 网卡的定向子网广播 + `255.255.255.255`）
     - `L2`：实时重解析主机名（无旧 IP 缓存）
     - `L3`（可选 `--scan`）：并发扫描本地 `/24` 网段并用 TLS 证书指纹确认身份
3. **Fallback 路径**：
   - 只要知道从属机 IP，在主机执行 `dflink connect <ip>` 即可直接恢复连接（自动通过 TLS 指纹识别已配对从属机，支持 `--hard-reset` 远程重置输入注入器）。
4. **跨平台原生键鼠与剪贴板**：
   - **Windows**（纯 Go，零 CGO）：`WH_MOUSE_LL` / `WH_KEYBOARD_LL` + `SendInput`（物理扫描码）+ 原生 UTF-16LE 剪贴板。
   - **Linux**（纯 Go，零 CGO，支持 X11 与 Wayland）：`/dev/input/event*` (`evdev` + `EVIOCGRAB`) + `/dev/uinput` 虚拟键鼠 + `wl-clipboard`/`xclip`/`xsel`。
   - **macOS**（原生 CoreGraphics CGO）：`CGEventTapCreate` + `CGEventPost` + `pbpaste`/`pbcopy`（支持 `--swap-cmd-ctrl` 跨 Win/Mac 互换 Ctrl 与 Cmd）。
5. **应急退出与热键**：
   - `ScrollLock` 或 `Ctrl + Alt + Shift + Esc`：强制立即释放远端控制回到主机本机。
   - `Ctrl + Alt + 方向键`：按方向快速切换屏幕。

---

## 跨平台构建（无需 PowerShell / bash / Makefile）

使用纯 Go 构建脚本 `scripts/build.go`，在 Windows / macOS / Linux 上命令完全一致：

```bash
# 构建全部 5 个平台目标到 dist/
go run ./scripts/build.go

# 仅构建当前系统原生二进制（在 macOS 上会自动启用 CGO_ENABLED=1 编译 CoreGraphics）
go run ./scripts/build.go -target current

# 构建指定目标
go run ./scripts/build.go -target linux/amd64
```

> 说明：Windows 和 Linux 都是 100% 纯 Go 零 CGO，可在任意系统交叉编译出完整可用二进制。macOS 依赖 Apple CoreGraphics 系统框架，请在 macOS 上执行 `go run ./scripts/build.go -target current` 生成完整原生输入版二进制。

---

## 注册 `dflink` 全局命令（推荐先执行）

二进制不直接提交进 Git 仓库。项目内置跨平台自注册子命令（无需额外 `.ps1` / `.sh` 脚本），可避免后台服务引用 `dist/` 或 `Downloads/` 等临时路径。获取并注册有 3 种方式：

### 方式一：从 GitHub Releases 下载单文件并自注册（推荐无 Go 机器）

```bash
# Windows (PowerShell)：
Invoke-WebRequest -Uri https://github.com/mmmmmcree/dflink/releases/latest/download/dflink-windows-amd64.exe -OutFile dflink-windows-amd64.exe
.\dflink-windows-amd64.exe install                # 安装到 %LOCALAPPDATA%\dflink\bin 并写入用户 PATH（免管理员）

# Linux (amd64)：
curl -fLO https://github.com/mmmmmcree/dflink/releases/latest/download/dflink-linux-amd64
chmod +x dflink-linux-amd64
./dflink-linux-amd64 install --update-shell       # 安装到 ~/.local/bin 并按需写入 shell 配置

# macOS (Apple Silicon / Intel 可换为 dflink-darwin-amd64)：
curl -fLO https://github.com/mmmmmcree/dflink/releases/latest/download/dflink-darwin-arm64
chmod +x dflink-darwin-arm64
./dflink-darwin-arm64 install --update-shell      # 安装到 ~/.local/bin 并按需写入 shell 配置
```

### 方式二：本机编好 `dist/` 直接拷贝给从属机

```bash
# 在装有 Go 的主机编译全部平台产物到 dist/
go run ./scripts/build.go -target all

# 将 dist/ 中对应单文件拷贝到目标机后执行 install（目标机无需安装 Go）
./dflink-windows-amd64.exe install
./dflink-linux-amd64 install --update-shell
```

### 方式三：有 Go 环境直接从源码一键编译并注册

```bash
go run ./scripts/build.go -install
```

```bash
# 可选参数：--dir PATH 自定义目录，--system 系统级安装（需管理员/root），--no-path 仅复制二进制
# 卸载：
dflink uninstall
```

### 发布新版本（GitHub Releases 自动构建）

推送 `v*` 标签后，[`.github/workflows/release.yml`](.github/workflows/release.yml) 会自动在 Windows / Ubuntu / macOS 三个原生 Runner 上测试并构建全部 6 个平台产物（包含链接 Apple CoreGraphics 的原生 macOS `arm64` / `amd64` 二进制）与 `SHA256SUMS.txt` 并发布到 Releases：

```bash
git tag v0.1.0
git push origin v0.1.0
```

---

## 平台权限说明

- **Windows**：从属机安装服务时若未以管理员运行，请按提示放行防火墙入站规则 TCP `24801`、UDP `24802`。
- **Linux**：运行用户需具备 `/dev/uinput`（注入）与 `/dev/input/event*`（采集）权限：
  ```bash
  echo 'KERNEL=="uinput", MODE="0660", GROUP="input"' | sudo tee /etc/udev/rules.d/99-dflink-uinput.rules
  sudo udevadm control --reload-rules && sudo udevadm trigger /dev/uinput
  sudo usermod -aG input $USER
  # 重新登录后生效
  ```
- **macOS**：首次运行需要在 *系统设置 → 隐私与安全性* 中同时授权 **辅助功能（Accessibility）** 和 **输入监控（Input Monitoring）** 给 `dflink`。

---

## 一次性初始化

### 1. 从属机器（Slave）

```bash
dflink slave service install   # Windows 交互会话计划任务 / macOS LaunchAgent / Linux systemd --user
dflink slave pair              # 开启 5 分钟单次配对窗口，打印 XXXX-XXXX 配对码
```

### 2. 主机器（Master）

```bash
dflink master service install

# 同 Wi-Fi 自动通过签名广播配对（无需填 IP）：
dflink pair XXXX-XXXX --position right

# 如果目标从属机是 macOS 且主机是 Windows，可加 --swap-cmd-ctrl：
# dflink pair XXXX-XXXX --position right --swap-cmd-ctrl

# 如果 Wi-Fi 隔离了广播，可显式指定 IP：
# dflink pair XXXX-XXXX --addr 192.168.1.50 --position right
```

---

## 日常命令行管理（仅需在主机操作）

```bash
dflink status                               # 查看所有从属机状态、坐标、缩放倍率、RTT、当前焦点
dflink reconnect                            # 自动按 L0 -> L1 -> L2 恢复所有断联机器
dflink reconnect macbook --scan             # 启用 /24 网段并发扫描兜底
dflink connect 192.168.1.88                 # Fallback：已知 IP 直接恢复连接
dflink connect 192.168.1.88 --hard-reset    # 同时重置从属机输入注入器
dflink focus macbook                        # 手动把键鼠焦点切到从属机
dflink focus local                          # 手动把键鼠焦点切回本机
dflink reset macbook --hard                 # 远程重置从属机输入注入器
dflink discover                             # 广播探测在线的已配对从属机
dflink layout show                          # 查看二维坐标网格（Master 为 (0,0)）
dflink layout set macbook -1,0              # 设置坐标：左=(-1,0)，右=(1,0)，上=(0,1)，下=(0,-1)，支持任意多机串联
dflink layout set macbook 2,0               # 支持 SlaveA(1,0) <-> SlaveB(2,0) 直接跨屏（经 Master 路由）
dflink layout set macbook --mouse-scale 1.2 # 在自动 DPI 换算基础上微调灵敏度（0=自动）
dflink layout set macbook --scroll-scale 1.5 --invert-scroll=true
dflink layout set macbook right --swap-cmd-ctrl=true
dflink disconnect macbook                   # 暂停自动重连并断开
dflink version                              # 查看当前版本
dflink update --check                       # 检查 GitHub Releases 是否有新版本
dflink update                               # 下载、校验 SHA256SUMS.txt、原子替换并自动重启已安装服务
```

> 鼠标灵敏度说明：Windows / Linux / macOS 会自动交换 `coord_scale`（DPI / 逻辑点缩放比）并按 `slaveScale / masterScale` 自动换算；Windows 从属端采用虚拟桌面绝对坐标注入，避免系统双重鼠标加速曲线；可使用 `--mouse-scale` 在此基础上实时微调。

---

## 测试

```bash
go vet ./...
go test -v ./...
```
