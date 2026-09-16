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

	"robot/config"
	"robot/logs"
)

// Client 开放接口的调用入口，access token 自己续
//
// 这里**没有一个类型化的接口方法** —— 不是偷懒，是设计：路径和请求体由后端按官方
// 文档给，robot 只补域名和鉴权头。QQ 加接口、改字段，robot 都不用动。
type Client struct {
	cfg  *config.Config
	http *http.Client

	mu     sync.Mutex
	token  string
	expire time.Time
}

// New 建一个调用入口
func New(cfg *config.Config) *Client {
	return &Client{cfg: cfg, http: &http.Client{Timeout: 30 * time.Second}}
}

// Token 拿一个没过期的 access token，剩不到一分钟就换新的
func (c *Client) Token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.token != "" && time.Until(c.expire) > time.Minute {
		return c.token, nil
	}

	in, err := json.Marshal(map[string]string{
		"appId":        c.cfg.AppID,
		"clientSecret": c.cfg.ClientSecret,
	})
	if err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		"https://bots.qq.com/app/getAppAccessToken", bytes.NewReader(in))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch access token: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	var out struct {
		AccessToken string      `json:"access_token"`
		ExpiresIn   json.Number `json:"expires_in"`
		Code        int         `json:"code"`
		Message     string      `json:"message"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("fetch access token: response is not JSON: %s", raw)
	}
	if out.AccessToken == "" {
		return "", fmt.Errorf("fetch access token: HTTP %d code=%d %s",
			resp.StatusCode, out.Code, out.Message)
	}

	seconds, err := out.ExpiresIn.Int64()
	if err != nil {
		return "", fmt.Errorf("fetch access token: expires_in is not a number: %s", out.ExpiresIn)
	}

	c.token = out.AccessToken
	c.expire = time.Now().Add(time.Duration(seconds) * time.Second)
	logs.Debug("凭证", "换了 access token，%d 秒后过期 (%s)",
		seconds, c.expire.Format("15:04:05"))
	return c.token, nil
}

// Expiry access token 还剩多久，没取过就是零值
func (c *Client) Expiry() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.expire
}

// Response 一次转发的结果
//
// HTTP 错误**不折成 Go 的 error**：QQ 回 403 时后端要看到它的原始响应体（`err_code`
// 就在里面），折掉就看不见了。只有连不上、读不完这种才算 error。
type Response struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body,omitempty"`
	Trace  string          `json:"trace,omitempty"`
}

// Do 把一次调用原样打到开放接口
//
// path 和 body 是后端按官方文档给的，这里只补域名和 Authorization，别的一律不碰。
func (c *Client) Do(
	ctx context.Context, method, path string, body json.RawMessage,
) (*Response, error) {

	if err := check(method, path); err != nil {
		return nil, err
	}

	token, err := c.Token(ctx)
	if err != nil {
		return nil, err
	}

	var reader io.Reader
	if len(body) > 0 && !bytes.Equal(body, []byte("null")) {
		reader = bytes.NewReader(body)
	}

	req, err := http.NewRequestWithContext(
		ctx, method, "https://"+c.cfg.Domain()+path, reader)
	if err != nil {
		return nil, err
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

	// 空包体（204 那种）不塞进去，免得后端拿到一个不是 JSON 的 body
	if len(bytes.TrimSpace(raw)) > 0 {
		out.Body = json.RawMessage(raw)
	}
	if out.Trace == "" {
		out.Trace = traceOf(out.Body)
	}
	return out, nil
}

// check 挡住明显不对的调用
//
// path 必须是开放接口上的绝对路径。`//` 开头会被拼成协议相对地址，把请求带去别的
// 主机；带协议头的整个 URL 拼出来是个畸形地址。两种都拦下，报错比发出去强。
func check(method, path string) error {
	if method == "" {
		return fmt.Errorf("method is empty")
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("path must start with /, got %q", path)
	}
	if strings.HasPrefix(path, "//") || strings.Contains(path, "://") {
		return fmt.Errorf("path must be a path on the open API, got %q", path)
	}
	return nil
}

// traceOf 响应体里的 trace_id，没有就空串
//
// 官方两处都给：`X-Tps-trace-ID` 头和 body 里的 `trace_id`。头里没有时兜一下 —— 报障
// 要附这个号，缺了就得重现一次。
func traceOf(body json.RawMessage) string {
	if len(body) == 0 {
		return ""
	}

	var out struct {
		TraceID string `json:"trace_id"`
	}
	json.Unmarshal(body, &out)
	return out.TraceID
}
