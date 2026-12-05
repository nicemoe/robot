# robot

QQ 官方机器人连接层：负责连接 QQ 官方 WSS 网关、管理访问凭证与断线重连，通过反向 WebSocket 将官方事件原样透传给业务后端，并代理后端发起的开放接口调用。

```text
QQ 官方  <── WSS ──>  robot  ── 反向 WebSocket ──>  业务后端（任意语言）
```

配套 Go 应用端框架见 [nicemoe/moemoe](https://github.com/nicemoe/moemoe)。

---

## 核心特性

- **原样透传**：事件携带 QQ 网关下行完整载荷（保留全部未知字段），调用直接使用官方 API 路径与请求体；仅无侵入规整消息发送者昵称（`author.username` → `author.nickname`）并补齐本地缓存的 `group_name`。
- **反向 WebSocket**：由 `robot` 主动拨号连接后端，支持断线重连、有界事件积压缓存、并发调用限流与心跳保活；后端重启不影响 QQ 网关长连。
- **自动被动回复凭据**：在调用信封中传入 `"passive": "auto"` 时，由 `robot` 统一管理 `msg_id` / `event_id` 与 `msg_seq` 递增，避免多处回复或推送撞号去重。
- **群名册与身份持久化**：机器人自身 `openid` 与本地群名册按 `app_id` 统一保存在 `data/data.json`，关键变更即时原子落盘。
- **机器人消息过滤**：通过 `author.bot` 开关控制是否将其他机器人的发言上报给后端，默认过滤防互回。
- **单文件部署**：静态编译无外部运行依赖，支持 Linux 与 Windows。

---

## 快速开始

### 1. 获取程序

从 [Releases](https://github.com/nicemoe/robot/releases) 下载对应平台的可执行文件：

- Linux (amd64)：`robot-linux-amd64`
- Windows (amd64)：`robot-windows-amd64.exe`

Linux 下赋予执行权限：

```bash
chmod +x robot-linux-amd64
```

### 2. 生成并填写配置

首次运行未找到 `config.yml` 时会自动在当前目录生成默认配置模板，填写完成后重新启动即可：

```bash
./robot-linux-amd64 -c config.yml
```

常用命令行参数：

| 参数 | 说明 | 默认值 |
|---|---|---|
| `-c <path>` | 指定配置文件路径 | `config.yml` |
| `-v` | 打印程序版本号并退出 | — |

---

## 配置说明

完整模板见 [config.example.yml](config.example.yml)，结构按功能分组：

```yaml
auth:
  bot_id: ''                       # 机器人账号（用于 X-Bot-Id 与后端标识）
  app_id: ''                       # QQ 开放平台 AppID
  secret: ''                       # QQ 开放平台 AppSecret

events:                            # 仅启用已在开放平台获批的事件
  - GROUP_AT_MESSAGE_CREATE
  - C2C_MESSAGE_CREATE
  - GROUP_ADD_ROBOT
  - GROUP_DEL_ROBOT

group:
  cache: 24                        # 群信息缓存时长（小时），留空或 <= 0 默认 24
  admin: []                        # 机器人管理员任群主/群管的群 OpenID（支持 50 次被动回复）

author:
  bot: false                       # 是否上报其他机器人的消息到后端，默认 false

ws:
  url: 'ws://127.0.0.1:8000/ws'    # 后端反向 WebSocket 地址
  access_token: ''                 # 鉴权令牌（Authorization: Bearer <token>），留空不带
  reconnect: 5                     # 断线重连间隔（秒）
  queue: 1000                      # 断线期间事件最大缓存条数
  workers: 64                      # 同时处理后端接口调用的最大并发数

data:
  dir: 'data'                      # 运行数据目录（存放 data.json）

log:
  level: 'info'                    # 日志级别：debug / info / warn / error
  dir: 'logs'                      # 日志目录（相对 data.dir，支持绝对路径，留空仅控制台）
  days: 14                         # 日志保留天数，0 表示不清理
```

---

## 协议速览

详细字段、被动回复退让规则与错误处理见 [PROTOCOL.md](PROTOCOL.md)。

### 帧类型

| `type` | 方向 | 说明 |
|---|---|---|
| `event` | `robot` → 后端 | QQ 网关下发的事件原文，信封携带 `app_id` |
| `call` | 后端 → `robot` | 代理请求 QQ 开放接口或 `/robot/*` 内部接口 |
| `result` | `robot` → 后端 | 对应 `call` 的 HTTP 状态码、响应体与 `trace` |
| `robot` | `robot` → 后端 | 机器人自身状态通知（`ready` / `gateway` 通断） |

### 内置接口（`/robot/*`）

非 `/robot/` 路径一律原样转发至 `https://api.bot.qq.com`；以下三个路径由 `robot` 本地响应：

| 路径 | 说明 |
|---|---|
| `GET /robot/groups` | 获取本地维护的群名册列表（按最后活跃时间倒序） |
| `GET /robot/passive` | 查询指定会话当前被动回复剩余次数与过期时间 |
| `GET /robot/status` | 查询网关状态、版本号、机器人 `openid` 与凭证过期时间 |

---

## 运行目录结构

```text
.
├── robot                  # 可执行文件
├── config.yml             # 运行配置（切勿提交到版本库）
└── data/
    ├── data.json          # 机器人身份（bot）与群名册（groups）
    └── logs/
        └── YYYY-MM-DD.log # 按天切分的日志文件
```

---

## 本地构建与发布

需要 Go 1.25+（默认遵循 [go.mod](go.mod)）：

```bash
# 运行检查与测试
go vet ./...
go test -race -count=1 ./...

# Linux amd64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=v0.1.0" -o build/robot .

# Windows amd64
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=v0.1.0" -o build/robot.exe .
```

Windows 下也可以直接运行 [build.ps1](build.ps1) 同时编译双平台二进制到 `build/` 目录。

### 自动构建（GitHub Actions）

工作流定义在 [.github/workflows/build.yml](.github/workflows/build.yml)：

- **推送到 `main`**：自动运行 `go vet` 与 `go test -race`，构建双平台二进制并上传到 Actions Artifacts。
- **推送 `v*` 标签**：自动注入版本号并发布到 GitHub [Releases](https://github.com/nicemoe/robot/releases)，附带 Windows `.exe`、Linux 二进制、`config.example.yml` 与 `SHA256SUMS.txt`：

```bash
git tag -a v0.2.0 -m "v0.2.0"
git push origin v0.2.0
```

---

## 相关文档

- 协议规范：[PROTOCOL.md](PROTOCOL.md)
- 设计说明：[docs/design.md](docs/design.md)
- 开源协议：[LICENSE](LICENSE)
