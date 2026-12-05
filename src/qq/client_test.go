package qq

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"robot/src/config"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func testClient(status int, body string) *Client {
	client := New(&config.Config{Auth: config.Auth{AppID: "app", Secret: "secret"}})
	client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    req,
		}, nil
	})
	return client
}

func TestAPIResponses(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		bad    bool
	}{
		{"user-info", 200, `{"username":"小明","avatar":"https://example.com/avatar.png"}`, false},
		{"json-error", 403, `{"err_code":123,"trace_id":"trace"}`, false},
		{"empty", 204, "", false},
		{"html-error", 503, "<html>unavailable</html>", true},
		{"broken-json", 200, `{`, true},
	}
	for _, one := range cases {
		t.Run(one.name, func(t *testing.T) {
			client := testClient(one.status, one.body)
			client.token, client.expire = "token", time.Now().Add(time.Hour)
			resp, err := client.Do(context.Background(), http.MethodGet, "/v2/users/user/info", nil)
			if one.bad {
				if err == nil || !strings.Contains(err.Error(), "response is not JSON") {
					t.Fatalf("invalid response accepted: %+v %v", resp, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if resp.Status != one.status || string(resp.Body) != one.body {
				t.Fatalf("response changed: %+v", resp)
			}
			if _, err := json.Marshal(resp); err != nil {
				t.Fatalf("response cannot be forwarded: %v", err)
			}
			if one.status == 403 && resp.Trace != "trace" {
				t.Fatal("trace_id was lost")
			}
		})
	}
}

func TestTokenRejectsInvalidResponses(t *testing.T) {
	cases := []struct {
		status int
		body   string
	}{
		{503, `{"access_token":"token","expires_in":7200}`},
		{200, `{"access_token":"token","expires_in":0}`},
		{200, `{"access_token":"token","expires_in":-1}`},
		{200, `{"access_token":"token"}`},
	}
	for _, one := range cases {
		client := testClient(one.status, one.body)
		if _, err := client.Token(context.Background()); err == nil {
			t.Errorf("accepted HTTP %d: %s", one.status, one.body)
		}
		if client.token != "" || !client.expire.IsZero() {
			t.Error("invalid token was cached")
		}
	}
}

func TestTokenAcceptsStringAndNumericExpiry(t *testing.T) {
	for _, expiry := range []string{`"7200"`, `7200`} {
		client := testClient(200, `{"access_token":"token","expires_in":`+expiry+`}`)
		token, err := client.Token(context.Background())
		if err != nil || token != "token" || time.Until(client.Expiry()) < time.Hour {
			t.Errorf("expiry=%s token=%q err=%v", expiry, token, err)
		}
	}
}

func TestTokenSingleflightAndCancelable(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	client := New(&config.Config{Auth: config.Auth{AppID: "app", Secret: "secret"}})
	client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh","expires_in":7200}`)),
			Request:    req,
		}, nil
	})

	ctx1, cancel1 := context.WithCancel(context.Background())
	errCh1 := make(chan error, 1)
	go func() {
		_, err := client.Token(ctx1)
		errCh1 <- err
	}()
	<-started

	// 刷新进行中时，Expiry() 不应被阻塞
	expiryDone := make(chan time.Time, 1)
	go func() { expiryDone <- client.Expiry() }()
	select {
	case <-expiryDone:
	case <-time.After(time.Second):
		t.Fatal("Expiry() blocked during token refresh")
	}

	// 第二个调用方等待同一个刷新，先取消第一个调用方不应影响第二个
	var wg sync.WaitGroup
	wg.Add(1)
	var token2 string
	var err2 error
	go func() {
		defer wg.Done()
		token2, err2 = client.Token(context.Background())
	}()

	cancel1()
	select {
	case err := <-errCh1:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("canceled caller did not unblock")
	}

	close(release)
	wg.Wait()
	if err2 != nil || token2 != "fresh" {
		t.Fatalf("second caller failed: token=%q err=%v", token2, err2)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("expected 1 token fetch, got %d", got)
	}
}

func TestDoRetriesOnceOnUnauthorized(t *testing.T) {
	var tokenFetches, apiCalls atomic.Int32
	client := New(&config.Config{Auth: config.Auth{AppID: "app", Secret: "secret"}})
	client.token, client.expire = "stale", time.Now().Add(time.Hour)
	client.http.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "bots.qq.com" {
			tokenFetches.Add(1)
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(`{"access_token":"fresh","expires_in":7200}`)),
				Request:    req,
			}, nil
		}
		apiCalls.Add(1)
		if req.Header.Get("Authorization") == "QQBot stale" {
			return &http.Response{
				StatusCode: http.StatusUnauthorized,
				Header:     http.Header{},
				Body:       io.NopCloser(strings.NewReader(`{"code":11244,"message":"token expired"}`)),
				Request:    req,
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(`{"ok":true}`)),
			Request:    req,
		}, nil
	})

	resp, err := client.Do(context.Background(), http.MethodGet, "/v2/users/u/info", nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != http.StatusOK || string(resp.Body) != `{"ok":true}` {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if tokenFetches.Load() != 1 || apiCalls.Load() != 2 {
		t.Fatalf("tokenFetches=%d apiCalls=%d", tokenFetches.Load(), apiCalls.Load())
	}
}

func TestCheckAllowsURLInQueryAndBlocksHostOverride(t *testing.T) {
	if err := check(http.MethodGet, "/v2/something?redirect=https://example.com"); err != nil {
		t.Fatalf("valid query URL rejected: %v", err)
	}
	for _, bad := range []string{"", "v2/a", "//evil.com/a", `/\evil.com/a`} {
		if err := check(http.MethodGet, bad); err == nil {
			t.Errorf("bad path accepted: %q", bad)
		}
	}
}

func TestNewConfiguresIdlePool(t *testing.T) {
	client := New(&config.Config{Auth: config.Auth{AppID: "app", Secret: "secret"}})
	transport, ok := client.http.Transport.(*http.Transport)
	if !ok || transport.MaxIdleConnsPerHost < 64 {
		t.Fatalf("unexpected transport idle pool: %+v", client.http.Transport)
	}
}
