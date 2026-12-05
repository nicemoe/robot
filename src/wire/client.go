package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"robot/src/logs"
)

// Dispatch 处理后端的一次调用。
type Dispatch func(ctx context.Context, call *Call) *Result

// Options 反向 WebSocket 的连接和并发配置。
type Options struct {
	URL          string        // 后端地址。
	BotID        string        // 机器人账号。
	Version      string        // robot 版本，写入 User-Agent。
	Token        string        // 后端鉴权令牌。
	Buffer       int           // 断线期间最多缓存的事件帧数。
	Concurrency  int           // 同时处理的调用数。
	PingInterval time.Duration // 心跳间隔，留空默认 30 秒。
}

type outbound struct {
	id      uint64
	raw     []byte
	durable bool            // true 表示事件帧，断线保留；false 表示回执或实时状态帧，断线即丢。
	conn    *websocket.Conn // 非空时仅允许发往指定连接。
}

// Client 连接后端，转发事件并接收接口调用。
type Client struct {
	url          string
	botID        string
	version      string
	token        string
	limit        int
	pingInterval time.Duration
	handle       Dispatch
	greet        func() []any
	slots        chan struct{}

	mu       sync.Mutex
	conn     *websocket.Conn
	queue    []outbound
	buffered int
	dropped  int
	nextID   uint64
	wake     chan struct{}
}

// New 使用 opts 配置连接，由 handle 处理后端调用。
func New(opts Options, handle Dispatch) *Client {
	if opts.Buffer <= 0 {
		opts.Buffer = 1000
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = 64
	}
	if opts.PingInterval <= 0 {
		opts.PingInterval = 30 * time.Second
	}

	return &Client{
		url:          opts.URL,
		botID:        opts.BotID,
		version:      opts.Version,
		token:        opts.Token,
		limit:        opts.Buffer,
		pingInterval: opts.PingInterval,
		handle:       handle,
		slots:        make(chan struct{}, opts.Concurrency),
		wake:         make(chan struct{}, 1),
	}
}

// Greet 注册连接建立时生成初始状态帧的回调，返回帧排在积压事件之后、新事件之前。
func (c *Client) Greet(hook func() []any) { c.greet = hook }

// Run 保持连接，失败后等待 delay 重试，ctx 取消时退出。
func (c *Client) Run(ctx context.Context, delay time.Duration) error {
	for ctx.Err() == nil {
		if err := c.once(ctx); err != nil && ctx.Err() == nil {
			logs.Warn("服务", "连接断开: %v，%s 后重连", err, delay)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	return ctx.Err()
}

// once 建立一次连接，并在断开时取消、等待本次连接的写协程和调用结束。
func (c *Client) once(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)

	header := http.Header{}
	header.Set("X-Bot-Id", c.botID)
	header.Set("X-Protocol", "robot/1")
	userAgent := "robot"
	if c.version != "" {
		userAgent = "robot/" + c.version
	}
	header.Set("User-Agent", userAgent)
	if c.token != "" {
		header.Set("Authorization", "Bearer "+c.token)
	}

	conn, _, err := websocket.DefaultDialer.DialContext(ctx, c.url, header)
	if err != nil {
		cancel()
		return fmt.Errorf("dial %s: %w", c.url, err)
	}

	readTimeout := 2*c.pingInterval + c.pingInterval/2
	if err := conn.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
		cancel()
		conn.Close()
		return err
	}
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(readTimeout))
	})

	stop := context.AfterFunc(ctx, func() { conn.Close() })
	var jobs sync.WaitGroup
	writerDone := make(chan struct{})
	defer func() {
		stop()
		cancel()
		conn.Close()
		c.detach(conn)
		<-writerDone
		jobs.Wait()
	}()

	logs.Info("服务", "已连接: %s", c.url)
	c.attach(conn)
	go func() {
		defer close(writerDone)
		c.writer(ctx, conn)
	}()

	for {
		var call Call
		if err := conn.ReadJSON(&call); err != nil {
			return err
		}
		if err := conn.SetReadDeadline(time.Now().Add(readTimeout)); err != nil {
			return err
		}
		if call.Type != KindCall {
			return fmt.Errorf("expected call frame, got %q", call.Type)
		}

		select {
		case c.slots <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}

		jobs.Go(func() {
			defer func() { <-c.slots }()
			c.serve(ctx, conn, &call)
		})
	}
}

// attach 绑定当前连接，并在持锁期间把 greet 帧排在积压事件之后、新事件之前。
func (c *Client) attach(conn *websocket.Conn) {
	c.mu.Lock()
	if c.dropped > 0 {
		logs.Warn("服务", "断线期间队列溢出，已丢弃 %d 条事件", c.dropped)
		c.dropped = 0
	}
	if c.buffered > 0 {
		logs.Info("服务", "转发积压事件，共 %d 条", c.buffered)
	}
	c.conn = conn
	if c.greet != nil {
		for _, frame := range c.greet() {
			raw, err := json.Marshal(frame)
			if err != nil {
				logs.Error("服务", "初始状态帧序列化失败: %v", err)
				continue
			}
			c.enqueueLiveLocked(conn, raw)
		}
	}
	c.mu.Unlock()
	c.signal()
}

// detach 移除已结束的 conn，并清理仅属于旧连接的非持久化帧。
func (c *Client) detach(conn *websocket.Conn) {
	c.mu.Lock()
	c.detachLocked(conn)
	c.mu.Unlock()
}

func (c *Client) detachLocked(conn *websocket.Conn) {
	if c.conn != conn {
		return
	}
	c.conn = nil

	kept := c.queue[:0]
	for _, item := range c.queue {
		if item.durable {
			kept = append(kept, item)
		}
	}
	for i := len(kept); i < len(c.queue); i++ {
		c.queue[i] = outbound{}
	}
	if len(kept) == 0 {
		c.queue = nil
	} else {
		c.queue = kept
	}
}

// writer 独占 conn 的全部写入与心跳 Ping，避免在锁内执行网络 I/O。
func (c *Client) writer(ctx context.Context, conn *websocket.Conn) {
	if !c.flush(conn) {
		return
	}

	ticker := time.NewTicker(c.pingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.wake:
			if !c.flush(conn) {
				return
			}
		case <-ticker.C:
			if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second)); err != nil {
				conn.Close()
				c.detach(conn)
				return
			}
		}
	}
}

// flush 顺序写出待发队列，写入失败时关闭连接并保留未完成的持久化事件帧。
func (c *Client) flush(conn *websocket.Conn) bool {
	for {
		c.mu.Lock()
		if c.conn != conn || len(c.queue) == 0 {
			active := c.conn == conn
			c.mu.Unlock()
			return active
		}
		head := c.queue[0]
		if head.conn != nil && head.conn != conn {
			c.popFrontLocked()
			c.mu.Unlock()
			continue
		}
		c.mu.Unlock()

		if err := c.write(conn, head.raw); err != nil {
			c.detach(conn)
			return false
		}

		c.mu.Lock()
		if len(c.queue) > 0 && c.queue[0].id == head.id {
			c.popFrontLocked()
		}
		c.mu.Unlock()
	}
}

// serve 在原连接 conn 上返回 call 的执行结果。
func (c *Client) serve(ctx context.Context, conn *websocket.Conn, call *Call) {
	result := c.handle(ctx, call)
	if result == nil || !hasEcho(call.Echo) || ctx.Err() != nil {
		return
	}

	raw, err := json.Marshal(result)
	if err != nil {
		logs.Error("服务", "调用回执序列化失败: %v", err)
		return
	}

	c.mu.Lock()
	if c.conn != conn || ctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	c.enqueueLiveLocked(conn, raw)
	c.mu.Unlock()
	c.signal()
}

// Send 发送事件帧，未连接或写入失败时按顺序保留在有界缓存中。
func (c *Client) Send(frame any) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return err
	}

	c.mu.Lock()
	c.enqueueDurableLocked(raw)
	c.mu.Unlock()
	c.signal()
	return nil
}

// SendLive 发送仅对当前连接有效的实时状态帧，未连接时不缓存。
func (c *Client) SendLive(frame any) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return err
	}

	c.mu.Lock()
	if c.conn == nil {
		c.mu.Unlock()
		return nil
	}
	c.enqueueLiveLocked(c.conn, raw)
	c.mu.Unlock()
	c.signal()
	return nil
}

func (c *Client) enqueueDurableLocked(raw []byte) {
	for c.buffered >= c.limit {
		if !c.dropOldestDurableLocked() {
			break
		}
		if c.dropped == 0 && c.conn != nil {
			logs.Warn("服务", "发送队列已满，开始丢弃最早事件")
		}
		c.dropped++
	}
	c.nextID++
	c.queue = append(c.queue, outbound{id: c.nextID, raw: raw, durable: true})
	c.buffered++
}

func (c *Client) enqueueLiveLocked(conn *websocket.Conn, raw []byte) {
	c.nextID++
	c.queue = append(c.queue, outbound{id: c.nextID, raw: raw, durable: false, conn: conn})
}

func (c *Client) dropOldestDurableLocked() bool {
	for i, item := range c.queue {
		if !item.durable {
			continue
		}
		copy(c.queue[i:], c.queue[i+1:])
		c.queue[len(c.queue)-1] = outbound{}
		c.queue = c.queue[:len(c.queue)-1]
		c.buffered--
		return true
	}
	return false
}

func (c *Client) popFrontLocked() {
	if len(c.queue) == 0 {
		return
	}
	if c.queue[0].durable {
		c.buffered--
	}
	c.queue[0] = outbound{}
	c.queue = c.queue[1:]
	if len(c.queue) == 0 {
		c.queue = nil
	}
}

func (c *Client) signal() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

func hasEcho(echo json.RawMessage) bool {
	trimmed := bytes.TrimSpace(echo)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

// write 向 conn 写入 raw，写入失败时关闭连接。
func (c *Client) write(conn *websocket.Conn, raw []byte) error {
	if err := conn.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		conn.Close()
		return err
	}
	if err := conn.WriteMessage(websocket.TextMessage, raw); err != nil {
		conn.Close()
		return err
	}
	return nil
}
