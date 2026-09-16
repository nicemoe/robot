package wire

import (
	"context"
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
				call := Call{Method: http.MethodGet, Path: "/v2/users/me"}
				if conn.WriteJSON(call) != nil {
					return
				}
			}
			<-r.Context().Done()
		}))
	defer server.Close()

	client.url = "ws" + strings.TrimPrefix(server.URL, "http")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go client.once(ctx)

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
}
