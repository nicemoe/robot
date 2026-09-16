package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"robot/book"
	"robot/logs"
	"robot/qq"
	"robot/wire"
)

// Relay 把 QQ 的事件转给后端，顺手维护群名册
type Relay struct {
	client  *qq.Client
	gateway *qq.Gateway
	sub     *qq.Subscription
	book    *book.Book
	self    *book.Identity
	down    *wire.Client
}

// Handle 收到一条 QQ 事件
//
// 订了才转。转的时候整帧原样带过去 —— 这一层不翻译，`observe` 只读不改。
func (r *Relay) Handle(frame *qq.Payload) {
	if !r.sub.Want(frame.Type) {
		logs.Debug("事件", "没订 %s，丢掉", frame.Type)
		return
	}

	r.observe(frame)

	if err := r.down.Send(wire.NewEvent(frame)); err != nil {
		logs.Error("事件", "转发 %s 失败: %v", frame.Type, err)
	}
}

// observe 从事件里捞群名册要的东西
//
// **只读**。载荷原样转给后端，这里解出来的只喂给名册。
//
// 判据尽量不依赖事件名：任何带 group_openid 的事件都算「这个群有动静」，所以腾讯出
// 新事件时名册照样跟得上。只有「机器人被移出」这一件必须认名字 —— 那是唯一能告诉
// 我们该划掉的信号。
func (r *Relay) observe(frame *qq.Payload) {
	var body struct {
		GroupOpenID string `json:"group_openid"`
	}
	if json.Unmarshal(frame.Data, &body) != nil || body.GroupOpenID == "" {
		return
	}

	if frame.Type == "GROUP_DEL_ROBOT" {
		r.book.Remove(body.GroupOpenID)
		logs.Info("名册", "被移出 %s，划掉", body.GroupOpenID)
		return
	}

	if r.book.Touch(body.GroupOpenID) {
		go r.describe(body.GroupOpenID)
	}
	if r.self.OpenID() == "" {
		go r.learn(body.GroupOpenID)
	}
}

// describe 查一次群信息，把群名和人数补进名册
//
// 消息载荷里不带群名，只能回查。新群查一次，之后隔一天再查，因为群会改名。
func (r *Relay) describe(group string) {
	resp, err := r.client.Do(context.Background(), http.MethodGet,
		"/v2/groups/"+group+"/info", nil)
	if err != nil || resp.Status != http.StatusOK {
		logs.Debug("名册", "查 %s 群信息没成: %v %v", group, err, resp)
		return
	}

	var info struct {
		GroupName string `json:"group_name"`
		Members   int    `json:"group_member_num"`
	}
	if json.Unmarshal(resp.Body, &info) != nil {
		return
	}

	r.book.Describe(group, info.GroupName, info.Members)
	logs.Info("名册", "%s = %s (%d 人)", group, info.GroupName, info.Members)
}

// learn 拿这个群问一次机器人自己的 openid
//
// bot_state 是个群接口，所以得等第一条带群的事件进来才问得了。问到就落盘，之后不再问。
func (r *Relay) learn(group string) {
	resp, err := r.client.Do(context.Background(), http.MethodGet,
		"/v2/groups/"+group+"/bot_state", nil)
	if err != nil || resp.Status != http.StatusOK {
		logs.Debug("身份", "问 %s 要机器人 openid 没成: %v", group, err)
		return
	}

	var state struct {
		MemberOpenID string `json:"member_openid"`
	}
	if json.Unmarshal(resp.Body, &state) != nil {
		return
	}

	if r.self.Learn(state.MemberOpenID) {
		logs.Info("身份", "机器人 openid = %s", state.MemberOpenID)
	}
}

// Dispatch 处理后端的一次调用
//
// `/robot/` 开头的 robot 自己答，其余一律原样打到开放接口。
func (r *Relay) Dispatch(ctx context.Context, call *wire.Call) *wire.Result {
	if strings.HasPrefix(call.Path, "/robot/") {
		return r.internal(call)
	}

	resp, err := r.client.Do(ctx, call.Method, call.Path, call.Body)
	if err != nil {
		logs.Error("调用", "%s %s 失败: %v", call.Method, call.Path, err)
		return wire.Failed(call.Echo, err.Error())
	}

	if resp.Status >= http.StatusBadRequest {
		logs.Warn("调用", "%s %s → HTTP %d %s",
			call.Method, call.Path, resp.Status, logs.Brief(string(resp.Body), 120))
	} else {
		logs.Debug("调用", "%s %s → HTTP %d", call.Method, call.Path, resp.Status)
	}

	// HTTP 错误不折成 robot 的错误：后端要看见 QQ 的 err_code
	return wire.OK(call.Echo, resp)
}

// internal robot 自己的接口，装 QQ 没有的东西
func (r *Relay) internal(call *wire.Call) *wire.Result {
	switch strings.TrimSuffix(call.Path, "/") {
	case "/robot/groups":
		return reply(call.Echo, map[string]any{"groups": r.book.List()})

	case "/robot/status":
		name, id := r.gateway.Self()
		return reply(call.Echo, map[string]any{
			"version":        version,
			"gateway_up":     r.gateway.Up(),
			"bot_name":       name,
			"bot_gateway_id": id,
			"bot_openid":     r.self.OpenID(),
			"token_expires":  r.client.Expiry().Unix(),
			"groups":         len(r.book.List()),
		})

	default:
		return wire.Failed(call.Echo, "unknown robot endpoint: "+call.Path)
	}
}

// reply 把一个内部接口的结果折成回执
func reply(echo json.RawMessage, data any) *wire.Result {
	raw, err := json.Marshal(data)
	if err != nil {
		return wire.Failed(echo, err.Error())
	}
	return &wire.Result{
		Type: wire.KindResult, Echo: echo,
		Status: http.StatusOK, Body: raw,
	}
}
