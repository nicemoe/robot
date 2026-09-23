package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"robot/book"
	"robot/logs"
	"robot/qq"
	"robot/wire"
)

// Relay 把 QQ 的事件转给后端，顺手维护群名册和被动回复凭据
type Relay struct {
	client  *qq.Client
	gateway *qq.Gateway
	sub     *qq.Subscription
	book    *book.Book
	self    *book.Identity
	credits *book.Credits
	down    *wire.Client

	// 正在回查的项，键是 "info:群" 或 "state:群"
	mu       sync.Mutex
	inFlight map[string]bool
}

// once 起一个回查协程，同名的还没回来就不重复起
func (r *Relay) once(key string, job func()) {
	r.mu.Lock()
	if r.inFlight == nil {
		r.inFlight = map[string]bool{}
	}
	if r.inFlight[key] {
		r.mu.Unlock()
		return
	}
	r.inFlight[key] = true
	r.mu.Unlock()

	go func() {
		defer func() {
			r.mu.Lock()
			delete(r.inFlight, key)
			r.mu.Unlock()
		}()
		job()
	}()
}

// Handle 收到一条 QQ 事件
//
// 订了才转。转的时候整帧原样带过去 —— 这一层不翻译，`observe` 只读不改。
func (r *Relay) Handle(frame *qq.Payload) {
	if !r.sub.Want(frame.Type) {
		logs.Debug("事件", "没订 %s，丢掉", frame.Type)
		return
	}

	r.heard(frame)
	r.observe(frame)

	if err := r.down.Send(wire.NewEvent(frame)); err != nil {
		logs.Error("事件", "转发 %s 失败: %v", frame.Type, err)
	}
}

// heard 打一行接收日志
//
//	群聊：接收 <- 群聊 [群名(群openid)] [用户名(用户openid)] 内容
//	单聊：接收 <- 单聊 [用户名(用户openid)] 内容
//
// 收到什么按 INFO 打。这是 robot 的主要工作内容，不打的话出问题时第一个问题
// 「到底收到没有」就答不了。没有正文的事件（进群退群、开关推送）报事件名。
func (r *Relay) heard(frame *qq.Payload) {
	var body struct {
		GroupOpenID string `json:"group_openid"`
		Content     string `json:"content"`
		Author      struct {
			ID       string `json:"id"`
			Username string `json:"username"`
		} `json:"author"`
	}
	if json.Unmarshal(frame.Data, &body) != nil || body.Content == "" {
		logs.Info(logs.Bot(), "接收 <- %s %s",
			frame.Type, logs.Brief(string(frame.Data), 110))
		return
	}

	who := label(body.Author.Username, body.Author.ID)
	if body.GroupOpenID == "" {
		logs.Info(logs.Bot(), "接收 <- 单聊 [%s] %s", who, body.Content)
		return
	}
	logs.Info(logs.Bot(), "接收 <- 群聊 [%s] [%s] %s",
		label(r.book.Name(body.GroupOpenID), body.GroupOpenID), who, body.Content)
}

// label 折成 `名字(openid)`，没名字就只有 openid
func label(name, openid string) string {
	if name == "" {
		return openid
	}
	return fmt.Sprintf("%s(%s)", name, openid)
}

// short openid 太长，日志里取前八位就够认人
func short(openid string) string {
	if len(openid) > 8 {
		return openid[:8]
	}
	return openid
}

// observe 从事件里捞群名册和被动回复凭据要的东西
//
// **只读**。载荷原样转给后端，这里解出来的只喂给 robot 自己的账本。
//
// 判据尽量不依赖事件名：任何带 group_openid 的事件都算「这个群有动静」，所以腾讯出
// 新事件时名册照样跟得上。只有「机器人被移出」这一件必须认名字 —— 那是唯一能告诉
// 我们该划掉的信号。
func (r *Relay) observe(frame *qq.Payload) {
	var body struct {
		GroupOpenID string `json:"group_openid"`
		MsgID       string `json:"id"`
		Author      struct {
			ID string `json:"id"`
		} `json:"author"`
	}
	if json.Unmarshal(frame.Data, &body) != nil {
		return
	}

	// 单聊没有 group_openid，会话标识是发送者的 openid —— 跟发消息时
	// /v2/users/{openid}/messages 那一段对齐，取用时才对得上
	kind, scene := "groups", body.GroupOpenID
	if scene == "" {
		kind, scene = "users", body.Author.ID
	}
	if body.MsgID != "" {
		r.credits.Message(kind, scene, body.MsgID)
	} else {
		r.credits.Event(kind, scene, frame.ID)
	}

	if body.GroupOpenID == "" {
		return
	}

	if frame.Type == "GROUP_DEL_ROBOT" {
		r.book.Remove(body.GroupOpenID)
		logs.Info("名册", "被移出 %s，划掉", body.GroupOpenID)
		return
	}

	group := body.GroupOpenID
	if r.book.Touch(group) {
		r.once("info:"+group, func() { r.describe(group) })
	}
	if r.self.OpenID() == "" {
		r.once("state:"+group, func() { r.learn(group) })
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
//
// 发消息按 INFO 打，那是 robot 的另一半工作内容；别的调用（查名册、问状态）压到
// DEBUG，不然刷屏。
func (r *Relay) Dispatch(ctx context.Context, call *wire.Call) *wire.Result {
	if strings.HasPrefix(call.Path, "/robot/") {
		return r.internal(call)
	}

	body, used := r.borrow(call)

	resp, err := r.client.Do(ctx, call.Method, call.Path, body)
	if err != nil {
		logs.Error("调用", "%s %s 失败: %v", call.Method, call.Path, err)
		return wire.Failed(call.Echo, err.Error())
	}

	switch kind, scene := target(call.Path); {
	case resp.Status >= http.StatusBadRequest:
		logs.Warn("调用", "%s %s → HTTP %d %s",
			call.Method, call.Path, resp.Status, logs.Brief(string(resp.Body), 120))

	case scene != "":
		r.sent(kind, scene, call.Body, used)

	default:
		logs.Debug("调用", "%s %s → HTTP %d", call.Method, call.Path, resp.Status)
	}

	// HTTP 错误不折成 robot 的错误：后端要看见 QQ 的 err_code
	out := wire.OK(call.Echo, resp)
	out.Passive = used
	return out
}

// borrow 决定这条消息怎么发：蹭一条被动凭据，还是烧主动消息额度
//
// 只有后端在信封上写了 `passive: "auto"` 才动用，不写就一个字节不改。写了就是把
// 「怎么发」整个交给 robot —— 后端只管发什么，凭据够不够、该用哪条、第几号，
// robot 看着办。它看得见全部收发，账比后端准。
//
// 三步，依次退让：
//
//  1. body 里写了 msg_id（后端手上有事件，指定了回哪条）→ 还能用就用它
//  2. 那条过期了或者五次用满了（或者后端压根没写）→ 换这个会话最新那条
//  3. 一条能用的都没有 → 把凭据摘掉，走主动消息。要额度也要过审，但至少发得
//     出去 —— 攥着一张必定被拒的凭据发过去，只会换回一个 40054xxx
//
// msg_seq 一律 robot 盖。那串号跟着 msg_id 走，推送和回复取的是同一个池，两边
// 各数各的会撞。走没走成都在回执的 passive 里说明。
func (r *Relay) borrow(call *wire.Call) (json.RawMessage, *wire.Passive) {
	if call.Passive != "auto" {
		return call.Body, nil
	}

	kind, scene := target(call.Path)
	if scene == "" {
		return call.Body, nil
	}

	var body map[string]json.RawMessage
	if len(call.Body) > 0 && json.Unmarshal(call.Body, &body) != nil {
		return call.Body, nil
	}
	if body == nil {
		body = map[string]json.RawMessage{}
	}

	msgID, eventID := text(body["msg_id"]), text(body["event_id"])
	mine := msgID
	if mine == "" {
		mine = eventID
	}

	seq := r.credits.Stamp(mine)

	if seq == 0 {
		if mine != "" {
			logs.Debug("调用", "%s/%s 的 %s 过期或用满，换一条",
				kind, short(scene), short(mine))
		}
		msgID, eventID, seq = r.credits.Take(scene)
	}

	if seq == 0 {
		if mine == "" {
			logs.Debug("调用", "%s/%s 没有可用凭据，这条走主动消息", kind, short(scene))
			return call.Body, &wire.Passive{Used: false}
		}
		delete(body, "msg_id")
		delete(body, "event_id")
		delete(body, "msg_seq")
		logs.Debug("调用", "%s/%s 没有可用凭据，摘掉 %s 走主动消息",
			kind, short(scene), short(mine))
		return remarshal(body, call.Body), &wire.Passive{Used: false}
	}

	// 可能是换过的凭据，旧那条得先清掉
	delete(body, "msg_id")
	delete(body, "event_id")
	if msgID != "" {
		body["msg_id"], _ = json.Marshal(msgID)
	} else {
		body["event_id"], _ = json.Marshal(eventID)
	}
	body["msg_seq"], _ = json.Marshal(seq)

	logs.Debug("调用", "%s/%s 用凭据第 %d 号", kind, short(scene), seq)
	return remarshal(body, call.Body),
		&wire.Passive{Used: true, Seq: seq, MsgID: msgID, EventID: eventID}
}

// remarshal 把改过的 body 序列化回去，序列化不了就退回原文
func remarshal(body map[string]json.RawMessage, fallback json.RawMessage) json.RawMessage {
	patched, err := json.Marshal(body)
	if err != nil {
		return fallback
	}
	return patched
}

// text 取出一个 JSON 字符串字段的值，不是字符串就当没有
func text(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var out string
	if json.Unmarshal(raw, &out) != nil {
		return ""
	}
	return out
}

// sent 打一行发送日志
//
//	群聊：发送 -> 群聊 [群名(群openid)] [机器人名(机器人openid)] [被动 SEQ=2] 内容
//	单聊：发送 -> 单聊 [对方openid] [主动] 内容
//
// 主动还是被动要标出来 —— 被动是免费的，主动烧额度还要过审，出问题时这是第一个
// 要看的东西。被动的带上第几次回复，那关系到 5 次额度还剩多少。
func (r *Relay) sent(kind, scene string, raw json.RawMessage, used *wire.Passive) {
	how := "[主动]"
	if used != nil && used.Used {
		how = fmt.Sprintf("[被动 SEQ=%d]", used.Seq)
	}
	body := how + " " + payload(raw)

	if kind != "groups" {
		logs.Info(logs.Bot(), "发送 -> 单聊 [%s] %s", scene, body)
		return
	}
	logs.Info(logs.Bot(), "发送 -> 群聊 [%s] [%s] %s",
		label(r.book.Name(scene), scene), label(logs.Bot(), r.self.OpenID()), body)
}

// payload 这次发了什么，日志用
//
// robot 是透传的，手上只有原始 JSON，所以按 msg_type 认一下：富媒体标 [图片]、
// markdown 没正文就标模板 id，别在日志里印一整坨 base64 或者 file_info。
func payload(raw json.RawMessage) string {
	var body struct {
		MsgType  int    `json:"msg_type"`
		Content  string `json:"content"`
		Markdown *struct {
			Content          string `json:"content"`
			CustomTemplateID string `json:"custom_template_id"`
		} `json:"markdown"`
		Keyboard json.RawMessage `json:"keyboard"`
		Media    json.RawMessage `json:"media"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return logs.Brief(string(raw), 80)
	}

	unit, text := "", body.Content
	if body.Markdown != nil {
		unit = "[markdown]"
		if len(body.Keyboard) > 0 {
			unit = "[markdown+按钮]"
		}
		if text = body.Markdown.Content; text == "" {
			text = body.Markdown.CustomTemplateID
		}
	}
	if len(body.Media) > 0 {
		unit += "[图片]"
	}

	brief := logs.Brief(text, 80)
	switch {
	case unit == "":
		return brief
	case brief == "":
		return unit
	default:
		return unit + " " + brief
	}
}

// target 从接口路径里认出这是发给哪个会话
//
// 只认发消息那条路径：/v2/groups/{openid}/messages 和 /v2/users/{openid}/messages。
// 别的接口没有「会话」这个概念，也就无从借凭据。
func target(path string) (kind, scene string) {
	rest, ok := strings.CutPrefix(path, "/v2/")
	if !ok {
		return "", ""
	}

	parts := strings.Split(rest, "/")
	if len(parts) != 3 || parts[2] != "messages" {
		return "", ""
	}
	if parts[0] != "groups" && parts[0] != "users" {
		return "", ""
	}
	return parts[0], parts[1]
}

// internal robot 自己的接口，装 QQ 没有的东西
func (r *Relay) internal(call *wire.Call) *wire.Result {
	switch strings.TrimSuffix(call.Path, "/") {
	case "/robot/groups":
		return reply(call.Echo, map[string]any{"groups": r.book.List()})

	case "/robot/passive":
		var in struct {
			Scene string `json:"scene"`
		}
		_ = json.Unmarshal(call.Body, &in)
		if in.Scene == "" {
			return wire.Failed(call.Echo, "要给 scene：群 openid 或者单聊对方的 openid")
		}

		left, expires := r.credits.Left(in.Scene)
		out := map[string]any{"scene": in.Scene, "left": left}
		if !expires.IsZero() {
			out["expires_at"] = expires.Unix()
		}
		return reply(call.Echo, out)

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
