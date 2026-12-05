package wire

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// TestConcurrencyIsCapped 后端一次灌一批调用，同时在跑的不超过配置的上限
func TestConcurrencyIsCapped(t *testing.T) {
	const limit = 4
	const flood = limit * 5

	var running, peak atomic.Int32
	release := make(chan struct{})

	client := New(Options{Buffer: 10, Concurrency: limit},
		func(ctx context.Context, call *Call) *Result {
			now := running.Add(1)
			for {
				high := peak.Load()
				if now <= high || peak.CompareAndSwap(high, now) {
					break
				}
			}

			<-release
			running.Add(-1)
			return nil
		})

	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()

			for i := 0; i < flood; i++ {
				call := Call{Type: KindCall, Method: http.MethodGet, Path: "/v2/users/me"}
				if conn.WriteJSON(call) != nil {
					return
				}
			}
			conn.ReadMessage()
		}))
	defer server.Close()

	client.url = "ws" + strings.TrimPrefix(server.URL, "http")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.once(ctx) }()

	// 让读循环把它能占的位子全占满，剩下的会卡在 slots 上
	deadline := time.Now().Add(2 * time.Second)
	for running.Load() < limit && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	if got := running.Load(); got != limit {
		t.Fatalf("应该正好占满 %d 个位子，实际 %d", limit, got)
	}

	close(release)
	cancel()
	receiveTest(t, done)

	if got := peak.Load(); got > limit {
		t.Errorf("同时在跑 %d 个，超过上限 %d", got, limit)
	}
}

// TestDefaultsFillIn 不给 Buffer 和 Concurrency 时用兜底值，不是 0
func TestDefaultsFillIn(t *testing.T) {
	client := New(Options{URL: "ws://x"}, nil)

	if client.limit <= 0 {
		t.Errorf("Buffer 兜底没生效，limit=%d", client.limit)
	}
	if cap(client.slots) <= 0 {
		t.Errorf("Concurrency 兜底没生效，slots 容量=%d", cap(client.slots))
	}
	if client.pingInterval <= 0 {
		t.Errorf("PingInterval 兜底没生效，pingInterval=%v", client.pingInterval)
	}
}

func socketPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		accepted <- conn
	}))
	t.Cleanup(server.Close)

	client, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	peer := receiveTest(t, accepted)
	t.Cleanup(func() {
		client.Close()
		peer.Close()
	})
	return client, peer
}

func receiveTest[T any](t *testing.T, channel <-chan T) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for test operation")
		var zero T
		return zero
	}
}

func readFrame(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	_, raw, err := conn.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestReplayFailureKeepsQueue(t *testing.T) {
	client := New(Options{Buffer: 3}, nil)
	for _, value := range []string{"first", "second"} {
		if err := client.Send(value); err != nil {
			t.Fatal(err)
		}
	}

	broken, _ := socketPair(t)
	broken.Close()
	client.attach(broken)
	if client.flush(broken) {
		t.Fatal("closed socket accepted replay")
	}
	if client.conn != nil || len(client.queue) != 2 {
		t.Fatalf("failed replay lost queue: conn=%v queued=%d", client.conn, len(client.queue))
	}

	conn, peer := socketPair(t)
	client.attach(conn)
	if err := client.Send("third"); err != nil {
		t.Fatal(err)
	}
	if !client.flush(conn) {
		t.Fatal("flush failed on healthy socket")
	}
	for _, want := range []string{`"first"`, `"second"`, `"third"`} {
		if got := readFrame(t, peer); got != want {
			t.Fatalf("replay order: got %s, want %s", got, want)
		}
	}
}

func TestFailedSendIsBuffered(t *testing.T) {
	client := New(Options{}, nil)
	conn, _ := socketPair(t)
	client.attach(conn)
	conn.Close()
	if err := client.Send("event"); err != nil {
		t.Fatal(err)
	}
	if client.flush(conn) {
		t.Fatal("closed socket accepted event")
	}
	if client.conn != nil || len(client.queue) != 1 || client.buffered != 1 {
		t.Fatalf("failed send was not buffered: conn=%v queued=%d buffered=%d",
			client.conn, len(client.queue), client.buffered)
	}
}

func TestOldReplyDoesNotReachNewConnection(t *testing.T) {
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	client := New(Options{}, func(ctx context.Context, call *Call) *Result {
		close(started)
		<-release
		return Failed(call.Echo, "old reply")
	})
	old, _ := socketPair(t)
	client.attach(old)
	go func() {
		defer close(done)
		client.serve(context.Background(), old, &Call{Echo: json.RawMessage(`"same-echo"`)})
	}()
	receiveTest(t, started)
	client.detach(old)

	conn, peer := socketPair(t)
	client.attach(conn)
	close(release)
	receiveTest(t, done)
	if err := client.Send("new event"); err != nil {
		t.Fatal(err)
	}
	if !client.flush(conn) {
		t.Fatal("flush failed on new connection")
	}
	if got := readFrame(t, peer); got != `"new event"` {
		t.Fatalf("old reply crossed connections: %s", got)
	}
}

func TestDisconnectCancelsAndWaitsForCalls(t *testing.T) {
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	client := New(Options{}, func(ctx context.Context, call *Call) *Result {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		return nil
	})
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if err := conn.WriteJSON(Call{Type: KindCall, Method: http.MethodGet, Path: "/test"}); err != nil {
			t.Error(err)
			return
		}
		conn.ReadMessage()
	}))
	defer server.Close()
	client.url = "ws" + strings.TrimPrefix(server.URL, "http")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.once(ctx) }()
	receiveTest(t, started)
	cancel()
	receiveTest(t, canceled)
	select {
	case err := <-done:
		t.Fatalf("connection returned before its call finished: %v", err)
	default:
	}
	close(release)
	receiveTest(t, done)
	if client.conn != nil || len(client.slots) != 0 {
		t.Fatal("connection resources were not released")
	}
}

func TestBufferDropsOldest(t *testing.T) {
	client := New(Options{Buffer: 2}, nil)
	for _, frame := range []string{"one", "two", "three"} {
		if err := client.Send(frame); err != nil {
			t.Fatal(err)
		}
	}
	if client.dropped != 1 || len(client.queue) != 2 || string(client.queue[0].raw) != `"two"` {
		t.Fatalf("unexpected buffer: %+v, dropped=%d", client.queue, client.dropped)
	}
}

func TestGreetOrdersAfterQueuedAndLiveIsNotBuffered(t *testing.T) {
	client := New(Options{Buffer: 5}, nil)
	client.Greet(func() []any { return []any{"ready"} })

	// 断线期间：SendLive 不缓存，Send 缓存
	if err := client.SendLive("stale-state"); err != nil {
		t.Fatal(err)
	}
	if err := client.Send("queued-1"); err != nil {
		t.Fatal(err)
	}

	conn, peer := socketPair(t)
	client.attach(conn)
	if err := client.Send("live-2"); err != nil {
		t.Fatal(err)
	}
	if !client.flush(conn) {
		t.Fatal("flush failed")
	}

	for _, want := range []string{`"queued-1"`, `"ready"`, `"live-2"`} {
		if got := readFrame(t, peer); got != want {
			t.Fatalf("order mismatch: got %s, want %s", got, want)
		}
	}
}

func TestNullEchoDoesNotReplyAndUserAgentHasVersion(t *testing.T) {
	var gotUA atomic.Value
	replySeen := make(chan string, 1)
	called := make(chan struct{}, 1)

	client := New(Options{Version: "v1.2.3"}, func(ctx context.Context, call *Call) *Result {
		called <- struct{}{}
		return Failed(call.Echo, "should not be sent")
	})

	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA.Store(r.Header.Get("User-Agent"))
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if err := conn.WriteMessage(websocket.TextMessage,
			[]byte(`{"type":"call","echo":null,"method":"GET","path":"/test"}`)); err != nil {
			return
		}
		conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if _, raw, err := conn.ReadMessage(); err == nil {
			replySeen <- string(raw)
		}
	}))
	defer server.Close()

	client.url = "ws" + strings.TrimPrefix(server.URL, "http")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.once(ctx) }()

	receiveTest(t, called)
	select {
	case raw := <-replySeen:
		t.Fatalf("null echo produced reply: %s", raw)
	case <-time.After(150 * time.Millisecond):
	}
	cancel()
	receiveTest(t, done)

	if ua, _ := gotUA.Load().(string); ua != "robot/v1.2.3" {
		t.Fatalf("User-Agent = %q, want robot/v1.2.3", ua)
	}
}

func TestReadTimeoutDisconnectsSilentPeer(t *testing.T) {
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// 故意不读帧，因此不会自动回复 Pong，模拟静默死链
		time.Sleep(time.Second)
	}))
	defer server.Close()

	client := New(Options{
		URL:          "ws" + strings.TrimPrefix(server.URL, "http"),
		PingInterval: 30 * time.Millisecond,
	}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := client.once(ctx); err == nil {
		t.Fatal("silent peer did not time out")
	}
}
