package qq

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestPayloadPreservesUnknownFields(t *testing.T) {
	raw := `{"op":0,"s":0,"t":"EVENT","id":"outer","d":{"number":9007199254740993},"new_field":{"x":true}}`
	var payload Payload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != raw {
		t.Fatalf("payload changed:\n%s\n%s", raw, encoded)
	}
}

func TestInvalidReadyIsRejected(t *testing.T) {
	for _, raw := range []string{`{`, `{}`, `{"session_id":"session","user":{}}`} {
		gateway := &Gateway{}
		if err := gateway.online(json.RawMessage(raw)); err == nil {
			t.Errorf("invalid READY accepted: %s", raw)
		}
		if gateway.Up() {
			t.Error("invalid READY marked gateway ready")
		}
	}
}

func TestInvalidHeartbeatIntervalIsRejected(t *testing.T) {
	for _, interval := range []int{0, -1} {
		upgrader := websocket.Upgrader{}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			conn.WriteJSON(map[string]any{"op": opHello, "d": map[string]int{"heartbeat_interval": interval}})
			conn.ReadMessage()
		}))
		client := testClient(200, `{"url":"ws`+strings.TrimPrefix(server.URL, "http")+`"}`)
		client.token, client.expire = "token", time.Now().Add(time.Hour)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err := NewGateway(client, 1, nil, nil).once(ctx)
		cancel()
		server.Close()
		if err == nil || !strings.Contains(err.Error(), "heartbeat_interval") {
			t.Fatalf("interval=%d: %v", interval, err)
		}
	}
}

func TestGatewayResumesAndStopsCleanly(t *testing.T) {
	upgrader := websocket.Upgrader{}
	var connections atomic.Int32
	resumed := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		number := connections.Add(1)
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if err := conn.WriteJSON(map[string]any{"op": opHello, "d": map[string]int{"heartbeat_interval": 50}}); err != nil {
			t.Error(err)
			return
		}
		handshake, err := receive(conn)
		if err != nil {
			t.Error(err)
			return
		}
		if number == 1 {
			if handshake.OP != opIdentify {
				t.Errorf("first handshake op=%d", handshake.OP)
			}
			conn.WriteJSON(Payload{
				OP: opDispatch, Seq: 42, Type: "READY",
				Data: json.RawMessage(`{"session_id":"session","user":{"id":"bot","username":"test"}}`),
			})
		} else {
			if handshake.OP != opResume || !strings.Contains(string(handshake.Data), `"seq":42`) {
				t.Errorf("resume handshake: %+v", handshake)
			}
			// RESUMED 不带 s 字段（Seq == 0）不应将已有 seq 覆盖归零
			conn.WriteJSON(Payload{OP: opDispatch, Type: "RESUMED"})
		}

		for {
			frame, err := receive(conn)
			if err != nil {
				return
			}
			if frame.OP != opHeartbeat {
				t.Errorf("unexpected frame: %+v", frame)
				return
			}
			if number == 1 {
				conn.WriteJSON(Payload{OP: opReconnect})
				return
			}
			if string(frame.Data) != "42" {
				t.Errorf("heartbeat sequence: %s, want 42", frame.Data)
			}
			select {
			case resumed <- struct{}{}:
			default:
			}
			if err := conn.WriteJSON(Payload{OP: opHeartbeatACK}); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	client := testClient(200, `{"url":"ws`+strings.TrimPrefix(server.URL, "http")+`"}`)
	client.token, client.expire = "token", time.Now().Add(time.Hour)
	gateway := NewGateway(client, 1, nil, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- gateway.Run(ctx, time.Millisecond) }()
	select {
	case <-resumed:
	case <-ctx.Done():
		t.Fatal("gateway did not resume")
	}
	if !gateway.Up() {
		t.Fatal("resumed gateway was not ready")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("gateway did not stop")
	}
	if gateway.Up() {
		t.Fatal("stopped gateway stayed ready")
	}
}
