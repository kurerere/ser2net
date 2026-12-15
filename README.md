# ser2net

将串口设备（如 usb2ttl、CH340）暴露为 TCP telnet 服务，支持多客户端共享、串口参数自动探测与设备热插拔重连。

## 构建

```sh
go build -o ser2net ./cmd/ser2net
```

Windows 交叉编译：

```sh
GOOS=windows GOARCH=amd64 go build -o ser2net.exe ./cmd/ser2net
```

## Release

推送 `v*` 格式的 tag 即触发 [release workflow](.github/workflows/release.yml)：先在 ubuntu/windows/macos 三个 runner 上跑 `go vet` 与 `go test -race ./...`，通过后交叉编译并发布六个平台的压缩包（Linux/macOS 为 tar.gz，Windows 为 zip，附 `ser2net_sha256sums.txt`）：

| 平台 | x86-64 | arm64 |
| --- | --- | --- |
| Linux | `ser2net_<版本>_linux_amd64.tar.gz` | `ser2net_<版本>_linux_arm64.tar.gz` |
| macOS | `ser2net_<版本>_darwin_amd64.tar.gz` | `ser2net_<版本>_darwin_arm64.tar.gz` |
| Windows | `ser2net_<版本>_windows_amd64.zip` | `ser2net_<版本>_windows_arm64.zip` |

```sh
git tag v0.1.0 && git push origin v0.1.0
```

发布包内二进制通过 `-ldflags -X main.version` 写入版本号，启动日志的 `version` 字段可核对；本地构建显示 `dev`。

## 用法

```sh
# 自动扫描串口并自动探测串口参数
./ser2net -listen :2000

# 自动扫描串口、自动探测串口参数并开启 Web 控制页面
./ser2net -listen :2000 -web 127.0.0.1:2001

# 显式指定串口设备
./ser2net -device /dev/ttyUSB0 -listen :2000

# 固定参数
./ser2net -device /dev/ttyUSB0 -listen :2000 -serial 115200:8N1

# 关闭 telnet 协商与 IAC 转义
./ser2net -device /dev/ttyUSB0 -listen :2000 -raw
nc 127.0.0.1 2000
```

telnet 客户端直接连接监听端口，例如 `telnet 127.0.0.1 2000`。浏览器访问 `http://127.0.0.1:2001` 查看状态并调整串口参数。

Windows 下直接运行即自动扫描 COM 口；`-device` 也可显式指定 COM 端口，写 `COM4` 或 `\\.\COM4` 均可，缺少 `\\.\` 前缀时自动补齐：

```powershell
.\ser2net.exe -listen :2000
.\ser2net.exe -device COM4 -listen :2000
.\ser2net.exe -device COM4 -listen :2000 -serial 115200:8N1
```

Windows 后端使用 overlapped I/O，读取超时由 `SetReadDeadline` 控制（写入超时 5s）。串口错误计数取自 `ClearCommError` 返回的帧、校验、溢出与 break 标志；Win32 只提供粘性标志而非累计计数，每条读取批次按本次读取字节数累计，空闲期间每个置位标志计 1，用于保持自动探测的错误阈值语义。

| 参数 | 默认值 | 含义 |
| --- | --- | --- |
| `-device` | `auto` | 串口设备路径；auto 自动扫描可用串口 |
| `-listen` | `:2000` | TCP 监听地址 |
| `-web` | `127.0.0.1:2001` | Web 控制页面监听地址，留空禁用 |
| `-serial` | 空 | 固定串口参数，如 `115200:8N1`；留空为自动探测 |
| `-candidates` | `115200:8N1,9600:8N1,57600:8N1,38400:8N1,19200:8N1,4800:8N1,230400:8N1,460800:8N1,921600:8N1,1500000:8N1` | 自动探测候选列表，按顺序轮询 |
| `-dwell` | `200ms` | 自动探测时每个候选的停留时间 |
| `-raw` | 关闭 | 禁用 telnet 协商与 IAC 转义 |
| `-guard` | 开启 | 输入保护，拦截 `exit` 与 Ctrl-D |
| `-v` | 关闭 | 输出调试日志 |

串口参数格式为 `波特率` 或 `波特率:数据位校验位停止位`，例如 `115200`、`115200:8N1`、`9600:7E2`。数据位 5-8，校验 N/E/O/M/S，停止位 1/2。支持的波特率：1200、2400、4800、9600、19200、38400、57600、115200、230400、460800、500000、576000、921600、1000000、1152000、1500000、2000000、2500000、3000000、3500000、4000000。

## 串口选择

`-device` 默认 `auto`，启动和每次重连时自动扫描串口：

- Linux 扫描 `/dev/ttyUSB*` 与 `/dev/ttyACM*`。
- macOS 扫描 `/dev/cu.usbserial*`（FTDI）、`/dev/cu.usbmodem*`（CDC ACM）、`/dev/cu.wchusbserial*`（CH340/CH341）、`/dev/cu.SLAB_USBtoUART*`（CP210x）与 `/dev/cu.PL2303*`（Prolific）；使用 cu.* callout 设备，打开不阻塞载波检测。
- Windows 枚举当前存在的 COM 口，存在 USB 串口时优先使用 USB 串口，否则使用全部 COM 口；按 COM 号升序排列。
- 打开失败、连接断开或 USB 重新枚举后，按重试间隔重新扫描，可跟随 COM 号变化。
- 存在多个串口设备时按顺序选用第一个能打开的；需要固定设备时显式指定 `-device`，显式指定时不扫描。
- Web 状态显示实际打开的端口路径，打开前显示“自动扫描”。

## Docker 部署

镜像基于 `scratch`，只包含静态二进制。容器内默认监听 `:2000` 和 `:2001`，镜像 `CMD` 仍显式传 `-device /dev/ttyUSB0`；映射设备后也可改用 `-device auto` 在容器内扫描串口。

```sh
docker build -t ser2net .
docker run -d --name ser2net --restart unless-stopped \
  --device /dev/ttyUSB0:/dev/ttyUSB0 \
  -p 2000:2000 -p 127.0.0.1:2001:2001 \
  ser2net
```

使用 `docker-compose.yml` 时，`SERIAL_DEVICE` 指定宿主串口路径，容器内固定映射为 `/dev/ttyUSB0`：

```sh
SERIAL_DEVICE=/dev/ttyUSB0 docker compose up -d --build
```

覆盖镜像 `CMD` 时需写全所需的 flags，例如：

```sh
docker run -d --name ser2net --restart unless-stopped \
  --device /dev/ttyUSB0:/dev/ttyUSB0 \
  -p 2000:2000 -p 127.0.0.1:2001:2001 \
  ser2net -device /dev/ttyUSB0 -listen :2000 -web :2001 -serial 115200:8N1
```

Web 页面默认只发布到宿主 `127.0.0.1:2001`；需要远程访问时改为 `-p 2001:2001`（容器内已监听 `:2001`）。Web 无鉴权，自行控制网络暴露。串口设备需在宿主存在且容器启动时可访问；USB 重新枚举后如设备节点变化，需要重启容器或使用稳定路径（如 `/dev/serial/by-id/...`）。

Windows 下 Docker Desktop 的 Linux 容器不能直接映射 COM 口，直接运行原生 `ser2net.exe`。如确需容器化，先用 usbipd-win 将串口转发到 WSL2，再在该 WSL2 内使用 Docker Engine 映射 `/dev/ttyUSB0`；普通 Docker Desktop 跨 WSL 发行版无法直接看到该设备。

## Web 控制

浏览器访问 `http://127.0.0.1:2001`，可查看设备连接状态、当前参数、自动探测锁定状态、客户端数及已连接客户端列表（IP 地址、端口与连接时长）。修改参数即进入手动模式并立即生效（运行期，重启后按启动参数恢复），点击“自动探测”从首个候选重新扫描。

页面右上角的总开关控制串口服务：关闭时立即断开所有客户端并拒绝新连接，并结束串口会话、释放串口（正在进行的串口写入完成或超时后关闭设备）；再次开启后重新打开串口（自动探测模式下从首个候选重新扫描）。开关状态仅运行期有效，重启后默认开启。

默认仅监听本机且无鉴权。需要远程访问时设置 `-web :2001`，并自行限制网络暴露。

## 自动探测

未指定 `-serial` 时，按 `-candidates` 顺序逐个配置串口，每个候选停留 `-dwell`。

锁定依据来自当前窗口内的接收内容和串口错误计数:

- 驱动支持 `TIOCGICOUNT` 时，读取帧错误和校验错误计数增量；至少收到 4 字节、可打印字节比例不低于 90%，且满足 `errs*16 <= total` 时锁定。
- 驱动不支持 `TIOCGICOUNT` 时，仅按文本比例判断：至少 8 字节，可打印字节比例不低于 95%。
- 可打印字节为 `0x20-0x7E`、`\r`、`\n`、`\t`、`\b`、`0x07`、`0x1b`。
- 锁定前收到的字节暂存（最多 4096 字节），锁定后直接补发给客户端。

锁定后每 500ms 检查一次；出现持续帧/校验错误时失锁（驱动不支持计数时按文本比例判断），切换到下一个候选重新扫描。设备打开失败或读取断开时按 1s 间隔重试，期间已连接的客户端保持连接。

自动探测依赖设备输出。设备静默时，启动自动探测和点击 Web 页面“自动探测”都会主动发送一次回车探测，探测内容在候选切换时重放；在 telnet 中按一次回车也可触发扫描。扫描期收到的客户端输入会在当前及后续候选参数上重放以触发设备输出，锁定后停止；错误波特率下可能向设备发送若干乱码字符。

自动探测面向文本控制台输出（shell、日志）。二进制协议、固定帧格式或需要可靠双向传输的场景请使用 `-serial` 固定参数。macOS 无串口错误计数接口，且 termios 不支持 M/S 校验（指定时报错）；macOS 下自动探测始终按文本比例判断。macOS 高于 230400 的波特率通过 `IOSSIOSPEED` ioctl 下发，取决于 USB 串口驱动是否实现该 ioctl（WCH/FTDI/Silicon Labs/Prolific 驱动均支持；CDC ACM 的波特率仅作 advisory 由固件忽略）。5-7 数据位、M/S 校验、`TIOCGICOUNT` 计数是否生效取决于串口驱动；部分 USB 串口驱动不提供计数，此时退回文本比例判断。

## 多客户端

- 串口输出广播给所有客户端，客户端输入合并写入串口。
- 每个客户端有 256 块发送队列；队列写满的慢客户端会被断开，不阻塞串口读取。
- telnet 模式下连接后发送 WILL ECHO、WILL SGA、DO SGA、WILL BINARY、DO BINARY 协商；串口输出中的 `0xFF` 双写为 `0xFF 0xFF`，客户端输入按 telnet 规则解码。
- 设备路径建议使用 `/dev/serial/by-id/...`，USB 设备重新枚举后路径保持不变。

## 输入保护

默认开启，每个客户端独立维护输入状态：

- 行首（可带空白）的 `exit` 命令与 Ctrl-D 只断开触发它的客户端，不写入串口。
- 丢弃控制字符或超长行时，只向当前客户端发送提示，按回车开始新行。
- 使用 `-guard=false` 关闭输入保护。

## 测试

```sh
go test -race ./...
```

## 许可证

[MIT](LICENSE)
