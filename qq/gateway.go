package qq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"robot/logs"
)

// 网关 op 码
//
// 12（HTTP Callback ACK）和 13（回调地址验证）是 webhook 专用的，robot 只走 WSS，
// 这两个永远不会出现。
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

// errReconnect 服务端主动要求重连。它在做负载均衡或滚动更新，不是故障
var errReconnect = errors.New("server requested reconnect")

// Payload 网关收发的帧，上下行同一个结构
//
// 字段名就是 QQ 的。转发给后端时整个原样带过去 —— 包括最外层的 `id`，通知类事件
// 被动回复要的 `event_id` 就是它，不在 `d` 里面。
type Payload struct {
	ID   string          `json:"id,omitempty"`
	OP   int             `json:"op"`
	Data json.RawMessage `json:"d,omitempty"`
	Seq  uint32          `json:"s,omitempty"`
	Type string          `json:"t,omitempty"`
}

// Handler 收到一个事件，frame 是原样的下行帧
type Handler func(frame *Payload)

// State 网关连没连上，断了告诉后端一声，省得它往一条死连接上发东西
type State func(up bool, reason string)

// Gateway 一条到 QQ 的 WSS 长连，断了自己重连
type Gateway struct {
	client  *Client
	intents int
	handle  Handler
	notify  State

	// session 和 seq 留着断线后 resume，被 InvalidSession 清掉就重新 identify
	session string
	seq     uint32
	// 上一次是异常断开。续连成功要不要出声看它 —— 服务端例行要求的重连很频繁，
	// 那种成功了不值得打扰人；异常断开之后不给个「连回来了」却会让人以为还挂着
	broke bool

	mu     sync.Mutex
	conn   *websocket.Conn
	ready  bool
	name   string
	selfID string
}

// NewGateway 建一条网关连接，intents 决定订哪些事件
func NewGateway(client *Client, intents int, handle Handler, notify State) *Gateway {
	return &Gateway{client: client, intents: intents, handle: handle, notify: notify}
}

// Run 连上去收事件，断线重连，直到 ctx 取消
//
// 服务端主动要求的重连不退避：那是例行动作，而且 resume 会把断开期间的事件补回来，
// 等 delay 只是白白多几秒收不到消息。异常断开才退避，免得对着挂掉的服务端猛打。
func (g *Gateway) Run(ctx context.Context, delay time.Duration) error {
	for {
		err := g.once(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		g.down(err)

		wait := delay
		switch {
		case errors.Is(err, errReconnect):
			wait = 0
			logs.Debug("网关", "服务端要求重连，立刻续连")
		case err != nil:
			g.broke = true
			logs.Warn("网关", "断开: %v，%s 后重连", err, delay)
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
	defer conn.Close()

	// ReadJSON 是阻塞的、不认 ctx，关服时得把连接关掉才叫得醒它
	go func() {
		<-ctx.Done()
		conn.Close()
	}()

	g.mu.Lock()
	g.conn = conn
	g.mu.Unlock()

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

	if err := g.handshake(ctx); err != nil {
		return err
	}

	// 服务端没给间隔就按 30 秒兜底，免得下面的读超时算成 0（等于没有超时）
	interval := time.Duration(greeting.HeartbeatInterval) * time.Millisecond
	if interval <= 0 {
		interval = 30 * time.Second
	}

	go g.beat(ctx, interval)

	return g.pump(conn, interval)
}

// handshake 有会话就续，没有就重新鉴权
func (g *Gateway) handshake(ctx context.Context) error {
	token, err := g.client.Token(ctx)
	if err != nil {
		return err
	}
	bearer := "QQBot " + token

	if g.session != "" {
		logs.Debug("网关", "续连 session=%s seq=%d", g.session, g.seq)
		return g.send(opResume, map[string]any{
			"token":      bearer,
			"session_id": g.session,
			"seq":        g.seq,
		})
	}

	logs.Debug("网关", "鉴权 intents=%d", g.intents)
	return g.send(opIdentify, map[string]any{
		"token":   bearer,
		"intents": g.intents,
		"shard":   []int{0, 1},
	})
}

// pump 读循环，读到连接出错为止
//
// 每读到一帧就把读超时往后推。QQ 至少会按心跳间隔回 ACK，所以连着两个间隔什么都
// 没收到就是这条连接已经死了。不设这个超时的话，中间隔着代理时会很难受：代理把
// 上游断了、本地 socket 还留着，读永远阻塞、心跳写进空气也「成功」，于是 robot
// 以为一切正常，实际上再也收不到任何事件 —— 没有报错，没有重连，就是静悄悄地聋了。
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

		// 排查「连着却收不到事件」时，这一行是唯一能看清 QQ 到底发了什么的地方
		logs.Debug("网关", "收到 op=%d t=%q s=%d id=%q", frame.OP, frame.Type, frame.Seq, frame.ID)

		switch frame.OP {
		case opDispatch:
			g.seq = frame.Seq
			switch frame.Type {
			case "READY":
				g.online(frame.Data)
			case "RESUMED":
				g.resumed()
			default:
				g.handle(frame)
			}

		case opHeartbeatACK:
			// 平时没什么好说的，但排查「连着却收不到事件」时这一行是唯一能证明
			// 连接还活着的证据
			logs.Debug("网关", "心跳 ACK，seq=%d", g.seq)

		case opReconnect:
			return errReconnect

		case opInvalidSession:
			// 手上有 session 就说明刚才发的是 Resume。续连被拒很正常 —— 会话过期了，
			// 下一轮重新鉴权就好，不值得惊动人
			resuming := g.session != ""
			g.session, g.seq = "", 0
			if resuming {
				return fmt.Errorf("resume rejected, will re-identify")
			}

			// Identify 被拒是另一回事：整条连接建不起来，而且最常见的原因很隐蔽
			logs.Error("网关", "鉴权被拒(op 9)，当前 intents=0x%X。"+
				"最常见的原因是订了没获批的 intent —— 群成员进出(1<<24)、全量群消息"+
				"都要平台单独审批。没批就订的后果是**整条连接建不起来**，"+
				"不是只收不到那一类事件。去配置里把没批的位去掉再试", g.intents)
			return fmt.Errorf("identify rejected, check intents")

		default:
			logs.Debug("网关", "未处理的 op=%d", frame.OP)
		}
	}
}

// online 记下 session_id，断线后靠它续连
func (g *Gateway) online(data json.RawMessage) {
	var info struct {
		SessionID string `json:"session_id"`
		User      struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		} `json:"user"`
	}
	if err := json.Unmarshal(data, &info); err != nil {
		logs.Error("网关", "READY 载荷解析失败: %v", err)
		return
	}

	g.mu.Lock()
	g.session, g.name, g.selfID = info.SessionID, info.User.Username, info.User.ID
	g.ready = true
	g.mu.Unlock()

	logs.Info("网关", "%s (%s) 已就绪", info.User.Username, info.User.ID)
	if g.notify != nil {
		g.notify(true, "")
	}
}

// resumed 续连成功
func (g *Gateway) resumed() {
	g.mu.Lock()
	g.ready = true
	g.mu.Unlock()

	if g.broke {
		g.broke = false
		logs.Info("网关", "续连成功，断开期间的消息会补回来")
	} else {
		logs.Debug("网关", "续连成功")
	}
	if g.notify != nil {
		g.notify(true, "")
	}
}

// beat 按服务端给的间隔发心跳，带上收到的最后一个序号
func (g *Gateway) beat(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := g.send(opHeartbeat, g.seq); err != nil {
				return
			}
		}
	}
}

// send 发一帧，gorilla 不许并发写，这里串起来
func (g *Gateway) send(op int, data any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conn == nil {
		return fmt.Errorf("gateway is not connected")
	}
	return g.conn.WriteJSON(Payload{OP: op, Data: raw})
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
