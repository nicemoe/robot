package qq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"robot/src/logs"
)

// 网关 WebSocket 操作码。
const (
	opDispatch       = 0
	opHeartbeat      = 1
	opIdentify       = 2
	opResume         = 6
	opReconnect      = 7
	opInvalidSession = 9
	opHello          = 10
	opHeartbeatACK   = 11
)

// errReconnect 表示服务端要求立即重新连接。
var errReconnect = errors.New("server requested reconnect")

// Payload 保存完整网关帧，并提供路由和会话管理使用的字段。
type Payload struct {
	ID   string          `json:"id,omitempty"`
	OP   int             `json:"op"`
	Data json.RawMessage `json:"d,omitempty"`
	Seq  uint32          `json:"s,omitempty"`
	Type string          `json:"t,omitempty"`
	raw  json.RawMessage
}

// UnmarshalJSON 解析 data 中的网关字段，同时保存完整载荷。
func (p *Payload) UnmarshalJSON(data []byte) error {
	type fields Payload
	var frame fields
	if err := json.Unmarshal(data, &frame); err != nil {
		return err
	}
	*p = Payload(frame)
	p.raw = append(json.RawMessage(nil), data...)
	return nil
}

// MarshalJSON 转发收到的完整载荷，或编码本地构造的帧。
func (p Payload) MarshalJSON() ([]byte, error) {
	if p.raw != nil {
		return p.raw, nil
	}
	type fields Payload
	return json.Marshal(fields(p))
}

// WithData 返回替换了 d 的副本，并保留网关帧的其余字段。
func (p Payload) WithData(data json.RawMessage) (*Payload, error) {
	p.Data = data
	if p.raw != nil {
		var frame map[string]json.RawMessage
		if err := json.Unmarshal(p.raw, &frame); err != nil {
			return nil, err
		}
		if frame == nil {
			return nil, errors.New("null gateway frame")
		}
		frame["d"] = data
		raw, err := json.Marshal(frame)
		if err != nil {
			return nil, err
		}
		p.raw = raw
	}
	return &p, nil
}

// Handler 收到一个事件，frame 是原样的下行帧
type Handler func(frame *Payload)

// State 网关通断的回调
type State func(up bool, reason string)

// Gateway 一条到 QQ 的 WSS 长连，断了自己重连
type Gateway struct {
	client  *Client
	intents int
	handle  Handler
	notify  State

	// session 和 seq 用于断线续连，seq 由读循环更新、心跳任务读取。
	session string
	seq     atomic.Uint32
	// broke 标记上次是否异常断开。
	broke bool

	mu     sync.Mutex
	ready  bool
	name   string
	selfID string
}

// NewGateway 使用 client 请求接口，订阅 intents，由 handle 接收事件、notify 接收连接状态。
func NewGateway(
	client *Client,
	intents int,
	handle Handler,
	notify State,
) *Gateway {
	return &Gateway{
		client:  client,
		intents: intents,
		handle:  handle,
		notify:  notify,
	}
}

// Run 保持网关连接，异常时等待 delay 重试，ctx 取消时退出。
func (g *Gateway) Run(ctx context.Context, delay time.Duration) error {
	for {
		err := g.once(ctx)
		g.down(err)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		wait := delay
		switch {
		case errors.Is(err, errReconnect):
			wait = 0
			logs.Debug("网关", "服务端要求重连，立即续连")
		case err != nil:
			g.broke = true
			logs.Warn("网关", "连接断开: %v，%s 后重连", err, delay)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// down 标记连接断了，并告诉后端一声
func (g *Gateway) down(err error) {
	g.mu.Lock()
	was := g.ready
	g.ready = false
	g.mu.Unlock()

	if was && g.notify != nil {
		reason := ""
		if err != nil {
			reason = err.Error()
		}
		g.notify(false, reason)
	}
}

// Up 网关现在通不通
func (g *Gateway) Up() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.ready
}

// Self 机器人的显示名和网关给的 id，READY 之后才有
func (g *Gateway) Self() (name, id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.name, g.selfID
}

// once 完整跑一次连接的生命周期，返回就是这条连接结束了
func (g *Gateway) once(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	address, err := g.address(ctx)
	if err != nil {
		return err
	}

	conn, _, err := websocket.DefaultDialer.DialContext(ctx, address, nil)
	if err != nil {
		return fmt.Errorf("dial %s: %w", address, err)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	var beatDone chan struct{}
	defer func() {
		stop()
		cancel()
		conn.Close()
		if beatDone != nil {
			<-beatDone
		}
	}()

	if err := conn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}

	hello, err := receive(conn)
	if err != nil {
		return err
	}
	if hello.OP != opHello {
		return fmt.Errorf("first frame is not Hello, op=%d", hello.OP)
	}

	var greeting struct {
		HeartbeatInterval int `json:"heartbeat_interval"`
	}
	if err := json.Unmarshal(hello.Data, &greeting); err != nil {
		return err
	}

	interval := time.Duration(greeting.HeartbeatInterval) * time.Millisecond
	if interval <= 0 {
		return fmt.Errorf("invalid heartbeat_interval: %d", greeting.HeartbeatInterval)
	}
	if err := g.handshake(ctx, conn); err != nil {
		return err
	}

	beatDone = make(chan struct{})
	go func() {
		defer close(beatDone)
		g.beat(ctx, conn, interval)
	}()

	return g.pump(conn, interval)
}

// handshake 有会话就续，没有就重新鉴权
func (g *Gateway) handshake(ctx context.Context, conn *websocket.Conn) error {
	token, err := g.client.Token(ctx)
	if err != nil {
		return err
	}
	bearer := "QQBot " + token

	if g.session != "" {
		logs.Debug("网关", "发起续连 (session=%s, seq=%d)", g.session, g.seq.Load())
		return g.send(conn, opResume, map[string]any{
			"token":      bearer,
			"session_id": g.session,
			"seq":        g.seq.Load(),
		})
	}

	logs.Debug("网关", "发起鉴权 (0x%X)", g.intents)
	return g.send(conn, opIdentify, map[string]any{
		"token":   bearer,
		"intents": g.intents,
		"shard":   []int{0, 1},
	})
}

// pump 从 conn 接收事件，读超时为两个心跳间隔 interval。
func (g *Gateway) pump(conn *websocket.Conn, interval time.Duration) error {
	idle := 2 * interval

	for {
		if err := conn.SetReadDeadline(time.Now().Add(idle)); err != nil {
			return err
		}

		frame, err := receive(conn)
		if err != nil {
			return err
		}

		logs.Debug("网关", "收到帧 (op=%d, t=%q, s=%d, id=%q)", frame.OP, frame.Type, frame.Seq, frame.ID)

		switch frame.OP {
		case opDispatch:
			if frame.Seq > 0 {
				g.seq.Store(frame.Seq)
			}
			switch frame.Type {
			case "READY":
				if err := g.online(frame.Data); err != nil {
					return err
				}
			case "RESUMED":
				g.resumed()
			default:
				if g.handle != nil {
					g.handle(frame)
				}
			}

		case opHeartbeatACK:
			logs.Debug("网关", "心跳应答 (seq=%d)", g.seq.Load())

		case opReconnect:
			return errReconnect

		case opInvalidSession:
			// 手上有 session 就说明刚才发的是 Resume
			resuming := g.session != ""
			g.session = ""
			g.seq.Store(0)
			if resuming {
				return fmt.Errorf("resume rejected, will re-identify")
			}

			logs.Error("网关", "鉴权被拒 (0x%X)", g.intents)
			return fmt.Errorf("identify rejected, check intents")

		default:
			logs.Debug("网关", "未处理的指令 (op=%d)", frame.OP)
		}
	}
}

// online 记下 session_id，断线后靠它续连
func (g *Gateway) online(data json.RawMessage) error {
	var info struct {
		SessionID string `json:"session_id"`
		User      struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		} `json:"user"`
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return fmt.Errorf("decode READY: %w", err)
	}

	if info.SessionID == "" || info.User.ID == "" {
		return fmt.Errorf("READY is missing session_id or user.id")
	}

	g.session = info.SessionID
	g.broke = false

	g.mu.Lock()
	g.name, g.selfID = info.User.Username, info.User.ID
	g.ready = true
	g.mu.Unlock()

	logs.Info("网关", "%s (%s) 已就绪", info.User.Username, info.User.ID)
	if g.notify != nil {
		g.notify(true, "")
	}
	return nil
}

// resumed 续连成功
func (g *Gateway) resumed() {
	g.mu.Lock()
	g.ready = true
	g.mu.Unlock()

	if g.broke {
		g.broke = false
		logs.Info("网关", "续连成功，正在同步遗漏事件")
	} else {
		logs.Debug("网关", "续连成功")
	}
	if g.notify != nil {
		g.notify(true, "")
	}
}

// beat 按服务端给的间隔发心跳，带上收到的最后一个序号
func (g *Gateway) beat(ctx context.Context, conn *websocket.Conn, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := g.send(conn, opHeartbeat, g.seq.Load()); err != nil {
				conn.Close()
				return
			}
		}
	}
}

// send 向 conn 写入操作码 op 和载荷 data，握手完成后由心跳任务独占写入。
func (g *Gateway) send(conn *websocket.Conn, op int, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}

	if err := conn.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return err
	}
	return conn.WriteJSON(Payload{OP: op, Data: raw})
}

// address 问一次网关地址
func (g *Gateway) address(ctx context.Context) (string, error) {
	resp, err := g.client.Do(ctx, http.MethodGet, "/gateway", nil)
	if err != nil {
		return "", err
	}
	if resp.Status != http.StatusOK {
		return "", fmt.Errorf("get gateway: HTTP %d %s", resp.Status, resp.Body)
	}

	var out struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return "", err
	}
	if out.URL == "" {
		return "", fmt.Errorf("gateway url is empty")
	}
	return out.URL, nil
}

// receive 读一帧
func receive(conn *websocket.Conn) (*Payload, error) {
	var frame Payload
	if err := conn.ReadJSON(&frame); err != nil {
		return nil, err
	}
	return &frame, nil
}
