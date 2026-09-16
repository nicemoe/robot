// Package wire 是 robot 和后端之间那条反向 WebSocket 上跑的东西。
//
// 四种帧，靠 `type` 区分。除了信封，里面装的都是 QQ 的原文 —— 这一层不翻译。
package wire

import (
	"encoding/json"

	"robot/qq"
)

// 帧类型
const (
	KindEvent  = "event"
	KindCall   = "call"
	KindResult = "result"
	KindRobot  = "robot"
)

// Event QQ 的事件（robot → 后端）
//
// Payload 是网关下行帧的完整原文，一个字节没动 —— 包括最外层的 `id`，通知类事件
// 被动回复要的 `event_id` 就是它。
type Event struct {
	Type    string      `json:"type"`
	Payload *qq.Payload `json:"payload"`
}

// NewEvent 包一个事件帧
func NewEvent(frame *qq.Payload) *Event {
	return &Event{Type: KindEvent, Payload: frame}
}

// Call 调官方接口（后端 → robot）
//
// Echo 用 RawMessage 装：后端爱塞什么就塞什么，数字、字符串、对象都原样回得去。
type Call struct {
	Type   string          `json:"type"`
	Echo   json.RawMessage `json:"echo,omitempty"`
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Body   json.RawMessage `json:"body,omitempty"`
	// 写 "auto" 让 robot 补上这个会话还没过期的被动回复凭据
	//
	// 在**信封上而不是 body 里**：body 永远是纯 QQ 格式，这是给 robot 的指令，
	// 不是给 QQ 的字段。不写就一个字节不改。
	Passive string `json:"passive,omitempty"`
}

// Passive 这次调用有没有用上被动回复凭据
//
// Used 为 false 表示这条烧的是主动消息额度 —— 要额度，也要过审。做推送的盯着它。
type Passive struct {
	Used    bool   `json:"used"`
	Seq     int    `json:"seq,omitempty"`
	MsgID   string `json:"msg_id,omitempty"`
	EventID string `json:"event_id,omitempty"`
}

// Result 回执（robot → 后端）
//
// Status 是 HTTP 状态码。**QQ 的 4xx/5xx 照样原样给过去**，不折成 robot 自己的
// 错误码 —— 折了后端就看不见 `err_code` 了。robot 自己出错（网关没连上、path 不
// 合法）才给 0。
type Result struct {
	Type   string          `json:"type"`
	Echo   json.RawMessage `json:"echo,omitempty"`
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body,omitempty"`
	Trace  string          `json:"trace,omitempty"`
	// 只有请求里写了 passive:"auto" 才有，如实说这条走的哪条路
	Passive *Passive `json:"passive,omitempty"`
}

// OK 一次成功转发的回执
func OK(echo json.RawMessage, resp *qq.Response) *Result {
	return &Result{
		Type: KindResult, Echo: echo,
		Status: resp.Status, Body: resp.Body, Trace: resp.Trace,
	}
}

// Failed robot 自己没办成，status 给 0
func Failed(echo json.RawMessage, reason string) *Result {
	body, _ := json.Marshal(map[string]string{"error": reason})
	return &Result{Type: KindResult, Echo: echo, Status: 0, Body: body}
}

// Notice robot 自己的状态（robot → 后端）
type Notice struct {
	Type  string `json:"type"`
	Event string `json:"event"`
	Data  any    `json:"data,omitempty"`
}

// Ready 网关就绪
func Ready(data any) *Notice {
	return &Notice{Type: KindRobot, Event: "ready", Data: data}
}

// GatewayState 网关通断
func GatewayState(up bool, reason string) *Notice {
	data := map[string]any{"up": up}
	if reason != "" {
		data["reason"] = reason
	}
	return &Notice{Type: KindRobot, Event: "gateway", Data: data}
}
