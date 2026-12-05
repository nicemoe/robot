// Package qq 连 QQ 官方网关，并把后端的调用原样转发到开放接口。
package qq

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"robot/src/config"
	"robot/src/logs"
)

const apiDomain = "api.bot.qq.com"

type tokenCall struct {
	done  chan struct{}
	token string
	err   error
}

// Client 管理 access token，并代理后端提供的接口路径和请求体。
type Client struct {
	cfg  *config.Config
	http *http.Client

	mu         sync.Mutex
	token      string
	expire     time.Time
	refreshing *tokenCall
}

// New 建一个调用入口
func New(cfg *config.Config) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = 128
	transport.MaxIdleConnsPerHost = 64
	return &Client{
		cfg:  cfg,
		http: &http.Client{Timeout: 30 * time.Second, Transport: transport},
	}
}

// Token 拿一个没过期的 access token，剩不到一分钟就换新的。
// 并发刷新合并为单次请求，调用方在等待期间可响应各自的 ctx 取消。
func (c *Client) Token(ctx context.Context) (string, error) {
	c.mu.Lock()
	if c.token != "" && time.Until(c.expire) > time.Minute {
		token := c.token
		c.mu.Unlock()
		return token, nil
	}
	if c.refreshing == nil {
		call := &tokenCall{done: make(chan struct{})}
		c.refreshing = call
		go c.refresh(call)
	}
	call := c.refreshing
	c.mu.Unlock()

	select {
	case <-call.done:
		return call.token, call.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (c *Client) refresh(call *tokenCall) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	token, expire, err := c.fetchToken(ctx)

	c.mu.Lock()
	if err == nil {
		c.token = token
		c.expire = expire
	}
	if c.refreshing == call {
		c.refreshing = nil
	}
	c.mu.Unlock()

	call.token = token
	call.err = err
	close(call.done)
}

func (c *Client) fetchToken(ctx context.Context) (string, time.Time, error) {
	in, err := json.Marshal(map[string]string{
		"appId":        c.cfg.Auth.AppID,
		"clientSecret": c.cfg.Auth.Secret,
	})
	if err != nil {
		return "", time.Time{}, err
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		"https://bots.qq.com/app/getAppAccessToken",
		bytes.NewReader(in),
	)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("fetch access token: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", time.Time{}, err
	}

	var out struct {
		AccessToken string      `json:"access_token"`
		ExpiresIn   json.Number `json:"expires_in"`
		Code        int         `json:"code"`
		Message     string      `json:"message"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", time.Time{}, fmt.Errorf("fetch access token: response is not JSON: %s", raw)
	}
	if resp.StatusCode != http.StatusOK || out.AccessToken == "" {
		return "", time.Time{}, fmt.Errorf("fetch access token: HTTP %d code=%d %s",
			resp.StatusCode, out.Code, out.Message)
	}

	seconds, err := out.ExpiresIn.Int64()
	if err != nil {
		return "", time.Time{}, fmt.Errorf("fetch access token: expires_in is not a number: %s", out.ExpiresIn)
	}
	if seconds <= 0 {
		return "", time.Time{}, fmt.Errorf("fetch access token: expires_in must be positive, got %d", seconds)
	}

	expire := time.Now().Add(time.Duration(seconds) * time.Second)
	logs.Debug("凭证", "凭证已刷新，%d 秒后过期 (%s)",
		seconds, expire.Format("15:04:05"))
	return out.AccessToken, expire, nil
}

// invalidateToken 仅当缓存仍是 failed 时清掉，避免误清其他协程刚刷新的 token。
func (c *Client) invalidateToken(failed string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == failed {
		c.token = ""
		c.expire = time.Time{}
	}
}

// Expiry access token 的过期时间，没取过就是零值
func (c *Client) Expiry() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.expire
}

// Response 保留接口的 HTTP 状态、JSON 响应体和追踪号。
type Response struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body,omitempty"`
	Trace  string          `json:"trace,omitempty"`
}

// Do 在 ctx 内以 method 请求 path，发送 body 并补充鉴权头。
// 若返回 401，会失效缓存 token 并使用新 token 重试一次。
func (c *Client) Do(
	ctx context.Context,
	method string,
	path string,
	body json.RawMessage,
) (*Response, error) {
	if err := check(method, path); err != nil {
		return nil, err
	}

	token, err := c.Token(ctx)
	if err != nil {
		return nil, err
	}

	resp, err := c.doOnce(ctx, method, path, body, token)
	if err != nil || resp.Status != http.StatusUnauthorized {
		return resp, err
	}

	c.invalidateToken(token)
	fresh, refreshErr := c.Token(ctx)
	if refreshErr != nil || fresh == token {
		return resp, nil
	}
	return c.doOnce(ctx, method, path, body, fresh)
}

func (c *Client) doOnce(
	ctx context.Context,
	method string,
	path string,
	body json.RawMessage,
	token string,
) (*Response, error) {
	var reader io.Reader
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		reader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(
		ctx,
		method,
		"https://"+apiDomain+path,
		reader,
	)
	if err != nil {
		return nil, err
	}
	if req.URL.Host != apiDomain {
		return nil, fmt.Errorf("path must be a path on the open API, got %q", path)
	}
	req.Header.Set("Authorization", "QQBot "+token)
	if reader != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%s %s: read response: %w", method, path, err)
	}

	out := &Response{Status: resp.StatusCode, Trace: resp.Header.Get("X-Tps-trace-ID")}

	// 空包体（204 那种）不塞进去
	if len(bytes.TrimSpace(raw)) > 0 {
		if !json.Valid(raw) {
			return nil, fmt.Errorf("%s %s: HTTP %d response is not JSON: %s",
				method, path, resp.StatusCode, logs.Brief(string(raw), 200))
		}
		out.Body = json.RawMessage(raw)
	}
	if out.Trace == "" {
		out.Trace = traceOf(out.Body)
	}
	return out, nil
}

// check 验证 method 非空，path 是开放接口的绝对路径。
func check(method, path string) error {
	if method == "" {
		return fmt.Errorf("method is empty")
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("path must start with /, got %q", path)
	}
	if strings.HasPrefix(path, "//") || strings.HasPrefix(path, `/\`) {
		return fmt.Errorf("path must be a path on the open API, got %q", path)
	}
	return nil
}

// traceOf 读取 JSON 响应体 body 中的 trace_id。
func traceOf(body json.RawMessage) string {
	if len(body) == 0 {
		return ""
	}

	var out struct {
		TraceID string `json:"trace_id"`
	}
	_ = json.Unmarshal(body, &out)
	return out.TraceID
}
