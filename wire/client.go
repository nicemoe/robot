package wire

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"robot/logs"
)

// Dispatch 处理一次调用
type Dispatch func(ctx context.Context, call *Call) *Result

// Client 连后端的反向 WebSocket 客户端，断了自己重连
type Client struct {
	url    string
	botID  string
	token  string
	limit  int
	handle Dispatch

	// 后端连上时叫一声，让调用方补一帧 ready
	//
	// 网关通断是**事件**，而后端是随时可能重启的。它连上来时网关多半早就就绪了，
	// 不补这一帧的话后端永远等不到 ready，也就不知道机器人自己是谁。
	greet func()

	mu   sync.Mutex
	conn *websocket.Conn
	// 后端不在时攒着的帧，已经序列化好了
	queued [][]byte
	// 攒不下丢掉的条数，后端连回来时报一声 —— 丢了就得说，不能装作没发生
	dropped int
}

// New 建一个反向 WS 客户端。limit 是后端不在时最多攒多少条
func New(url, botID, token string, limit int, handle Dispatch) *Client {
	return &Client{url: url, botID: botID, token: token, limit: limit, handle: handle}
}

// Greet 定后端连上时要补发什么，通常是一帧 ready
func (c *Client) Greet(hook func()) { c.greet = hook }

// Run 连上去收调用，断线按 delay 重连，直到 ctx 取消
func (c *Client) Run(ctx context.Context, delay time.Duration) error {
	for {
		if err := c.once(ctx); err != nil && ctx.Err() == nil {
			logs.Warn("后端", "断开: %v，%s 后重连", err, delay)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// once 连一次，直到这条连接结束
func (c *Client) once(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	header := http.Header{}
	header.Set("X-Bot-Id", c.botID)
	header.Set("X-Protocol", "robot/1")
	header.Set("User-Agent", "robot")
	if c.token != "" {
		header.Set("Authorization", "Bearer "+c.token)
	}

	conn, _, err := websocket.DefaultDialer.DialContext(ctx, c.url, header)
	if err != nil {
		return fmt.Errorf("dial %s: %w", c.url, err)
	}
	defer conn.Close()

	// ReadJSON 是阻塞的、不认 ctx，关服时得把连接关掉才叫得醒它
	go func() {
		<-ctx.Done()
		conn.Close()
	}()

	logs.Info("后端", "已连上 %s", c.url)
	if err := c.attach(conn); err != nil {
		return err
	}
	// 补发 ready 要排在攒着的事件后面：后端先看到「机器人是谁」再处理积压更顺，
	// 但积压那些本来就是更早发生的，顺序不能倒
	if c.greet != nil {
		c.greet()
	}

	for {
		var call Call
		if err := conn.ReadJSON(&call); err != nil {
			c.detach()
			return err
		}

		go c.serve(ctx, &call)
	}
}

// attach 挂上新连接，把攒着的帧补发出去
func (c *Client) attach(conn *websocket.Conn) error {
	c.mu.Lock()
	c.conn = conn
	queued, dropped := c.queued, c.dropped
	c.queued, c.dropped = nil, 0
	c.mu.Unlock()

	if dropped > 0 {
		logs.Warn("后端", "断开期间攒不下，丢了 %d 条事件", dropped)
	}
	if len(queued) == 0 {
		return nil
	}

	logs.Info("后端", "补发断开期间攒的 %d 条事件", len(queued))
	for _, raw := range queued {
		if err := c.write(raw); err != nil {
			return err
		}
	}
	return nil
}

// detach 连接没了
func (c *Client) detach() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.conn = nil
}

// serve 跑一次调用并把回执发回去
func (c *Client) serve(ctx context.Context, call *Call) {
	result := c.handle(ctx, call)
	if result == nil || len(call.Echo) == 0 {
		// 没给 echo 就是不要回执，那种单向调用不用占一趟往返
		return
	}

	raw, err := json.Marshal(result)
	if err != nil {
		logs.Error("后端", "回执序列化失败: %v", err)
		return
	}
	if err := c.write(raw); err != nil {
		logs.Error("后端", "回 %s %s 的响应失败: %v", call.Method, call.Path, err)
	}
}

// Send 往后端发一帧，连接没就绪就先攒着
func (c *Client) Send(frame any) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return err
	}

	c.mu.Lock()
	if c.conn == nil {
		c.hold(raw)
		c.mu.Unlock()
		return nil
	}
	c.mu.Unlock()

	return c.write(raw)
}

// hold 攒一帧。满了丢最老的并计数
//
// 攒着是为了后端重启那几秒不丢消息。给上限是因为后端要是长时间不回来，无限攒下去
// 就是等着被 OOM —— 丢最老的并记一笔，比整个进程死掉强。调用方已经持锁。
func (c *Client) hold(raw []byte) {
	if len(c.queued) >= c.limit {
		drop := len(c.queued) - c.limit + 1
		// 原地前移复用底层数组，`c.queued[drop:]` 那种写法会让老数组一直挂着不回收
		c.queued = append(c.queued[:0], c.queued[drop:]...)
		c.dropped += drop
	}
	c.queued = append(c.queued, raw)
}

// write 发一帧，gorilla 不许并发写，这里串起来
func (c *Client) write(raw []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.conn == nil {
		c.hold(raw)
		return nil
	}
	return c.conn.WriteMessage(websocket.TextMessage, raw)
}
