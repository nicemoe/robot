# robot

QQ 官方机器人连接层：负责连接 QQ 网关、维护访问凭证、扛断线重连，通过反向 WebSocket 将官方事件透传给业务后端，并代理后端发起的开放接口调用。

配套 Go 应用端框架见 [nicemoe/moemoe](https://github.com/nicemoe/moemoe)。

## 特性

- **原样透传**：事件携带 QQ 网关下行完整载荷（保留未知字段），调用直接使用官方 API 路径与请求体；仅对消息发送者昵称（`username` → `nickname`）和群名（`group_name`）做无侵入补齐。
- **反向 WebSocket**：由 `robot` 主动拨号连接后端，支持断线自动重连、有界事件积压缓存、并发调用限流与心跳保活；后端重启不影响 QQ 网关长连。
- **被动回复凭据管理**：请求信封写 `passive: "auto"` 时自动管理 `msg_id` / `event_id` 与 `msg_seq` 序号分配，避免并发回复和推送撞号去重。
- **统一数据持久化**：机器人自身 `openid` 与本地群名册统一按 `app_id` 存储在 `data/data.json`，关键变更即时原子落盘。
- **机器人消息过滤**：通过 `author.bot` 开关控制是否将其他机器人的消息上报给后端。
- **零外部运行依赖**：静态编译单文件，仅依赖 `gorilla/websocket` 与 `yaml.v3`。

## 文档

- 协议规范：[PROTOCOL.md](PROTOCOL.md)
- 设计取舍：[docs/design.md](docs/design.md)
- 配置模板：[config.example.yml](config.example.yml)

## 快速开始

1. 从 [Releases](../../releases) 或 Actions 构建产物下载对应平台的二进制文件（`robot-windows-amd64.exe` / `robot-linux-amd64`）。
2. 首次运行未找到 `config.yml` 时会自动生成默认配置模板；填写 `auth`、`events`、`ws` 等配置后重新启动：

```bash
./robot -c config.yml
```

查看版本号：

```bash
./robot -v
```

## 本地构建

需要 Go 1.25+（默认按 `go.mod` 构建）：

```bash
# Linux amd64
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=v1.0.0" -o build/robot .

# Windows amd64
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=v1.0.0" -o build/robot.exe .
```

## 自动构建与发布

仓库配置了 [.github/workflows/build.yml](.github/workflows/build.yml)：

- 推送到 `main` 分支：自动执行 `go vet` 与 `go test -race`，构建带提交版本号的 Windows `.exe` 与 Linux 二进制并上传到 Actions Artifacts。
- 推送 `v*` 标签（例如 `v1.0.0`）：自动注入对应版本号并创建 GitHub Release，附带 `robot-windows-amd64.exe`、`robot-linux-amd64`、`config.example.yml` 和 `SHA256SUMS.txt`：

```bash
git tag v1.0.0
git push origin v1.0.0
```
