// Package wire 定义 robot 与后端之间的事件、调用、回执和状态帧。
package wire

import (
	"bytes"
	"encoding/json"

	"robot/src/qq"
)

// 帧类型
const (
	KindEvent  = "event"
	KindCall   = "call"
	KindResult = "result"
	KindRobot  = "robot"
)

// Event 携带应用 ID 和完整 QQ 事件载荷，包括未知字段。
type Event struct {
	Type      string      `json:"type"`
	AppID     string      `json:"app_id"`
	Payload   *qq.Payload `json:"payload"`
	groupName string
}

// NewEvent 包一个事件帧
func NewEvent(appID string, frame *qq.Payload) *Event {
	return &Event{Type: KindEvent, AppID: appID, Payload: frame}
}

// WithGroupName 为带 group_openid 的群事件补充本地已知群名。
func (e *Event) WithGroupName(name string) *Event {
	e.groupName = name
	return e
}

func isEmptyJSONString(raw json.RawMessage) bool {
	switch string(bytes.TrimSpace(raw)) {
	case "", "null", `""`:
		return true
	default:
		return false
	}
}

// MarshalJSON 以 nickname 上报消息发送者的 QQ 昵称，并为带 group_openid 的事件补充已知群名。
func (e Event) MarshalJSON() ([]byte, error) {
	type fields Event
	if e.Payload == nil {
		return json.Marshal(fields(e))
	}

	normalizeAuthor := false
	switch e.Payload.Type {
	case "GROUP_AT_MESSAGE_CREATE", "GROUP_MESSAGE_CREATE", "C2C_MESSAGE_CREATE":
		normalizeAuthor = true
	}
	if !normalizeAuthor && e.groupName == "" {
		return json.Marshal(fields(e))
	}

	var data map[string]json.RawMessage
	if err := json.Unmarshal(e.Payload.Data, &data); err != nil || data == nil {
		return json.Marshal(fields(e))
	}

	changed := false
	if normalizeAuthor {
		var author map[string]json.RawMessage
		if err := json.Unmarshal(data["author"], &author); err == nil && author != nil {
			if username, exists := author["username"]; exists {
				if isEmptyJSONString(author["nickname"]) {
					author["nickname"] = username
				}
				delete(author, "username")
				updatedAuthor, err := json.Marshal(author)
				if err != nil {
					return nil, err
				}
				data["author"] = updatedAuthor
				changed = true
			}
		}
	}

	if e.groupName != "" && !isEmptyJSONString(data["group_openid"]) && isEmptyJSONString(data["group_name"]) {
		rawName, err := json.Marshal(e.groupName)
		if err != nil {
			return nil, err
		}
		data["group_name"] = rawName
		changed = true
	}

	if !changed {
		return json.Marshal(fields(e))
	}
	updatedData, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	e.Payload, err = e.Payload.WithData(updatedData)
	if err != nil {
		return nil, err
	}
	return json.Marshal(fields(e))
}

// Call 使用官方接口路径和请求体，Echo 保存调用方传入的任意 JSON 标识。
type Call struct {
	Type   string          `json:"type"`
	Echo   json.RawMessage `json:"echo,omitempty"`
	Method string          `json:"method"`
	Path   string          `json:"path"`
	Body   json.RawMessage `json:"body,omitempty"`
	// Passive 为 auto 时由 robot 管理消息的被动回复凭据。
	Passive string `json:"passive,omitempty"`
}

// Passive 记录消息是否使用被动凭据，以及凭据类型和回复序号。
type Passive struct {
	Used    bool   `json:"used"`
	Seq     int    `json:"seq,omitempty"`
	MsgID   string `json:"msg_id,omitempty"`
	EventID string `json:"event_id,omitempty"`
}

// Result 保留 QQ 接口的 HTTP 状态和 JSON 响应体，代理失败时状态为零。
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
