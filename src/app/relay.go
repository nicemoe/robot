package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"robot/src/book"
	"robot/src/logs"
	"robot/src/qq"
	"robot/src/wire"
)

const lookupCooldown = 5 * time.Minute

// Relay 转发 QQ 事件，维护群名册和被动回复凭据。
type Relay struct {
	ctx         context.Context
	jobs        sync.WaitGroup
	appID       string
	version     string
	botMessages bool
	client      *qq.Client
	gateway     *qq.Gateway
	sub         *qq.Subscription
	book        *book.Book
	credits     *book.Credits
	down        *wire.Client
	onIdentity  func()

	// 正在回查的项与失败冷却时间（键是 "info:群" 或 "state"），以及私聊用户的内存昵称缓存
	mu         sync.Mutex
	inFlight   map[string]bool
	retryAfter map[string]time.Time
	users      map[string]string
}

type eventBody struct {
	GroupOpenID string `json:"group_openid"`
	OpenID      string `json:"openid"`
	MsgID       string `json:"id"`
	Content     string `json:"content"`
	Author      struct {
		ID             string `json:"id"`
		UserOpenID     string `json:"user_openid"`
		MemberOpenID   string `json:"member_openid"`
		Username       string `json:"username"`
		Nickname       string `json:"nickname"`
		MemberNickname string `json:"member_nickname"`
		Bot            bool   `json:"bot"`
	} `json:"author"`
	Mentions []struct {
		ID           string `json:"id"`
		MemberOpenID string `json:"member_openid"`
		IsYou        bool   `json:"is_you"`
	} `json:"mentions"`
}

func (b *eventBody) mentionedSelfID() string {
	for _, m := range b.Mentions {
		if m.IsYou {
			return firstNonEmpty(m.MemberOpenID, m.ID)
		}
	}
	return ""
}

func isMessageEvent(kind string) bool {
	switch strings.ToUpper(kind) {
	case "GROUP_AT_MESSAGE_CREATE", "GROUP_MESSAGE_CREATE", "C2C_MESSAGE_CREATE":
		return true
	default:
		return false
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// once 起一个回查协程，同名的在途或处于失败冷却期时不重复起。
func (r *Relay) once(key string, job func() bool) {
	now := time.Now()

	r.mu.Lock()
	if r.inFlight == nil {
		r.inFlight = map[string]bool{}
	}
	if r.retryAfter == nil {
		r.retryAfter = map[string]time.Time{}
	}
	if r.inFlight[key] || now.Before(r.retryAfter[key]) {
		r.mu.Unlock()
		return
	}
	r.inFlight[key] = true
	r.mu.Unlock()

	r.jobs.Go(func() {
		ok := false
		defer func() {
			r.mu.Lock()
			delete(r.inFlight, key)
			if ok {
				delete(r.retryAfter, key)
			} else if r.ctx == nil || r.ctx.Err() == nil {
				r.retryAfter[key] = time.Now().Add(lookupCooldown)
			}
			r.mu.Unlock()
		}()
		ok = job()
	})
}

// Handle 观察并转发已订阅的 frame。
func (r *Relay) Handle(frame *qq.Payload) {
	if !r.sub.Want(frame.Type) {
		logs.Debug("事件", "忽略未订阅事件: %s", frame.Type)
		return
	}

	var body eventBody
	ok := json.Unmarshal(frame.Data, &body) == nil
	if ok && isMessageEvent(frame.Type) && body.Author.Bot && !r.botMessages {
		logs.Debug("接收", "忽略机器人消息 <- %s | %s: %s",
			label(r.groupName(body.GroupOpenID), body.GroupOpenID),
			senderLabel(&body), logs.Brief(body.Content, 80))
		return
	}
	groupName := ""
	if ok {
		groupName = r.groupName(body.GroupOpenID)
	}
	r.heardBody(frame, &body, ok)
	if ok {
		r.observeBody(frame, &body)
	}

	event := wire.NewEvent(r.appID, frame)
	if groupName != "" {
		event.WithGroupName(groupName)
	}
	if err := r.down.Send(event); err != nil {
		logs.Error("事件", "事件转发失败 (%s): %v", frame.Type, err)
	}
}

// heard 根据 frame 的会话和正文记录接收日志。
func (r *Relay) heard(frame *qq.Payload) {
	var body eventBody
	ok := json.Unmarshal(frame.Data, &body) == nil
	r.heardBody(frame, &body, ok)
}

func (r *Relay) heardBody(frame *qq.Payload, body *eventBody, ok bool) {
	if !ok || body.Content == "" {
		logs.Info("接收", "事件 <- %s %s",
			frame.Type, logs.Brief(string(frame.Data), 110))
		return
	}

	who := senderLabel(body)
	if body.Author.Bot {
		who = "[机器人] " + who
	}
	if body.GroupOpenID == "" {
		logs.Info("接收", "私聊 <- %s: %s", who, body.Content)
		return
	}
	logs.Info("接收", "群聊 <- %s | %s: %s",
		label(r.groupName(body.GroupOpenID), body.GroupOpenID), who, body.Content)
}

func senderLabel(body *eventBody) string {
	name := firstNonEmpty(body.Author.Nickname, body.Author.Username)
	if body.GroupOpenID != "" && body.Author.MemberNickname != "" {
		name = body.Author.MemberNickname
	}
	authorID := firstNonEmpty(body.Author.ID, body.Author.MemberOpenID, body.Author.UserOpenID)
	return label(name, authorID)
}

// label 折成 `名字(openid)`，没名字就只有 openid。
func label(name, openid string) string {
	if name == "" {
		return openid
	}
	return fmt.Sprintf("%s(%s)", name, openid)
}

// observeBody 从解析好的事件中读取会话和凭据，更新本地名册。
func (r *Relay) observeBody(frame *qq.Payload, body *eventBody) {
	eventType := strings.ToUpper(frame.Type)

	// 群聊按群 openid 记会话，单聊按发送者/用户 openid 记会话。
	kind, scene := "groups", body.GroupOpenID
	if scene == "" {
		kind = "users"
		scene = firstNonEmpty(body.Author.ID, body.Author.UserOpenID, body.OpenID)
	}

	switch eventType {
	case "GROUP_DEL_ROBOT", "FRIEND_DEL", "GROUP_MSG_REJECT", "C2C_MSG_REJECT":
	default:
		if isMessageEvent(eventType) && body.MsgID != "" {
			r.credits.Message(kind, scene, body.MsgID)
		} else {
			r.credits.Event(kind, scene, frame.ID)
		}
	}

	if body.GroupOpenID == "" {
		r.rememberUser(
			firstNonEmpty(body.Author.UserOpenID, body.Author.ID),
			firstNonEmpty(body.Author.Nickname, body.Author.Username),
		)
		return
	}

	if eventType == "GROUP_DEL_ROBOT" {
		r.book.Remove(body.GroupOpenID)
		logs.Info("名册", "被移出群聊: %s", body.GroupOpenID)
		return
	}

	group := body.GroupOpenID
	if r.book.Touch(group) && r.client != nil {
		r.once("info:"+group, func() bool { return r.describe(group) })
	}
	if r.book != nil && r.book.OpenID() == "" {
		if openid := body.mentionedSelfID(); openid != "" {
			r.applyIdentity(openid)
		}
		if r.book.OpenID() == "" && r.client != nil {
			r.once("state", func() bool { return r.learn(group) })
		}
	}
}

// describe 查询 group 的名称和人数，更新名册。
func (r *Relay) describe(group string) bool {
	resp, err := r.client.Do(
		r.ctx,
		http.MethodGet,
		"/v2/groups/"+group+"/info",
		nil,
	)
	if err != nil {
		logs.Debug("名册", "群信息查询失败 (%s): %v", group, err)
		return false
	}
	if resp.Status != http.StatusOK {
		logs.Debug("名册", "群信息查询失败 (%s): HTTP %d %s",
			group, resp.Status, logs.Brief(string(resp.Body), 120))
		return false
	}

	var info struct {
		GroupName string `json:"group_name"`
		Members   int    `json:"group_member_num"`
	}
	if err := json.Unmarshal(resp.Body, &info); err != nil {
		logs.Error("名册", "群信息解析失败: %v", err)
		return false
	}

	r.book.Describe(group, info.GroupName, info.Members)
	logs.Info("名册", "群信息已更新: %s = %s (%d 人)", group, info.GroupName, info.Members)
	return true
}

// learn 通过 group 查询并保存机器人的 openid。
func (r *Relay) learn(group string) bool {
	resp, err := r.client.Do(
		r.ctx,
		http.MethodGet,
		"/v2/groups/"+group+"/bot_state",
		nil,
	)
	if err != nil {
		logs.Debug("身份", "机器人身份查询失败 (%s): %v", group, err)
		return false
	}
	if resp.Status != http.StatusOK {
		logs.Debug("身份", "机器人身份查询失败 (%s): HTTP %d %s",
			group, resp.Status, logs.Brief(string(resp.Body), 120))
		return false
	}

	var state struct {
		MemberOpenID string `json:"member_openid"`
	}
	if err := json.Unmarshal(resp.Body, &state); err != nil {
		logs.Error("身份", "机器人身份解析失败: %v", err)
		return false
	}

	return r.applyIdentity(state.MemberOpenID)
}

// applyIdentity 保存机器人 openid，首次记录或变更时通知调用方刷新就绪状态。
func (r *Relay) applyIdentity(openid string) bool {
	if r.book == nil {
		return false
	}
	changed, err := r.book.Learn(openid)
	if err != nil {
		logs.Error("身份", "机器人身份保存失败: %v", err)
		return false
	}
	if changed {
		logs.Info("身份", "机器人身份已记录: %s", openid)
		if r.onIdentity != nil {
			r.onIdentity()
		}
	}
	return true
}

// Dispatch 在 ctx 内执行 call，返回接口结果或明确的错误。
func (r *Relay) Dispatch(ctx context.Context, call *wire.Call) *wire.Result {
	if strings.HasPrefix(call.Path, "/robot/") {
		return r.internal(call)
	}

	body, used, err := r.borrow(call)
	if err != nil {
		return wire.Failed(call.Echo, err.Error())
	}

	resp, err := r.client.Do(ctx, call.Method, call.Path, body)
	if err != nil {
		logs.Error("调用", "接口调用失败: %s %s: %v", call.Method, call.Path, err)
		return wire.Failed(call.Echo, err.Error())
	}

	switch kind, scene := target(call.Path); {
	case resp.Status >= http.StatusBadRequest:
		logs.Warn("调用", "接口返回异常: %s %s (HTTP %d) %s",
			call.Method, call.Path, resp.Status, logs.Brief(string(resp.Body), 120))

	case scene != "" && call.Method == http.MethodPost:
		r.sent(kind, scene, body, used)

	default:
		logs.Debug("调用", "接口调用成功: %s %s (HTTP %d)", call.Method, call.Path, resp.Status)
	}

	out := wire.OK(call.Echo, resp)
	out.Passive = used
	return out
}

// borrow 为 POST 消息选择被动回复凭据，并分配回复序号。
func (r *Relay) borrow(call *wire.Call) (json.RawMessage, *wire.Passive, error) {
	if call.Passive != "auto" || call.Method != http.MethodPost {
		return call.Body, nil, nil
	}

	kind, scene := target(call.Path)
	if scene == "" {
		return call.Body, nil, nil
	}

	body := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(call.Body)) > 0 {
		if err := json.Unmarshal(call.Body, &body); err != nil {
			return nil, nil, fmt.Errorf("decode message body: %w", err)
		}
		if body == nil {
			return nil, nil, fmt.Errorf("decode message body: expected JSON object")
		}
	}

	msgID, err := optionalString(body, "msg_id")
	if err != nil {
		return nil, nil, fmt.Errorf("decode message credentials: %w", err)
	}
	eventID, err := optionalString(body, "event_id")
	if err != nil {
		return nil, nil, fmt.Errorf("decode message credentials: %w", err)
	}

	mine := msgID
	if mine == "" {
		mine = eventID
	} else {
		eventID = ""
	}
	seq := r.credits.Stamp(kind, scene, mine)
	if seq == 0 {
		msgID, eventID, seq = r.credits.Take(kind, scene)
	}

	used := &wire.Passive{Used: seq > 0, Seq: seq, MsgID: msgID, EventID: eventID}
	_, hasMsgID := body["msg_id"]
	_, hasEventID := body["event_id"]
	_, hasSeq := body["msg_seq"]
	if seq == 0 && !hasMsgID && !hasEventID && !hasSeq {
		return call.Body, used, nil
	}

	delete(body, "msg_id")
	delete(body, "event_id")
	delete(body, "msg_seq")
	if seq > 0 {
		if msgID != "" {
			body["msg_id"], _ = json.Marshal(msgID)
		} else {
			body["event_id"], _ = json.Marshal(eventID)
		}
		body["msg_seq"], _ = json.Marshal(seq)
	}

	raw, err := json.Marshal(body)
	return raw, used, err
}

func optionalString(body map[string]json.RawMessage, key string) (string, error) {
	raw, ok := body[key]
	if !ok || isJSONNull(raw) {
		return "", nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	return value, nil
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func (r *Relay) rememberUser(openid, name string) {
	if openid == "" || name == "" {
		return
	}
	r.mu.Lock()
	if r.users == nil {
		r.users = map[string]string{}
	}
	r.users[openid] = name
	r.mu.Unlock()
}

func (r *Relay) userName(openid string) string {
	r.mu.Lock()
	name := r.users[openid]
	r.mu.Unlock()
	return name
}

func (r *Relay) groupName(openid string) string {
	if openid == "" || r.book == nil {
		return ""
	}
	return r.book.Name(openid)
}

// sent 记录 kind、scene 对应会话的消息 raw 和凭据使用情况 used。
func (r *Relay) sent(kind, scene string, raw json.RawMessage, used *wire.Passive) {
	summary, manualPassive, manualSeq := payload(raw)

	how := "(主动)"
	switch {
	case used != nil && used.Used:
		how = fmt.Sprintf("(被动 #%d)", used.Seq)
	case used == nil && manualPassive && manualSeq > 0:
		how = fmt.Sprintf("(被动 #%d)", manualSeq)
	case used == nil && manualPassive:
		how = "(被动)"
	}

	if kind != "groups" {
		logs.Info("发送", "私聊 -> %s %s: %s", label(r.userName(scene), scene), how, summary)
		return
	}
	logs.Info("发送", "群聊 -> %s %s: %s",
		label(r.groupName(scene), scene), how, summary)
}

// payload 将消息 raw 中的正文、媒体和模板整理成日志摘要，同时返回手动携带的被动信息。
func payload(raw json.RawMessage) (summary string, passive bool, seq int) {
	var body struct {
		MsgType  int    `json:"msg_type"`
		Content  string `json:"content"`
		MsgID    string `json:"msg_id"`
		EventID  string `json:"event_id"`
		MsgSeq   int    `json:"msg_seq"`
		Markdown *struct {
			Content          string `json:"content"`
			CustomTemplateID string `json:"custom_template_id"`
		} `json:"markdown"`
		Keyboard json.RawMessage `json:"keyboard"`
		Media    json.RawMessage `json:"media"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return logs.Brief(string(raw), 80), false, 0
	}

	passive = body.MsgID != "" || body.EventID != ""
	seq = body.MsgSeq

	unit, text := "", body.Content
	if body.Markdown != nil {
		unit = "[卡片]"
		if !isJSONNull(body.Keyboard) {
			unit = "[按钮卡片]"
		}
		if text = body.Markdown.Content; text == "" {
			text = body.Markdown.CustomTemplateID
		}
	}
	if !isJSONNull(body.Media) {
		unit += "[图片]"
	}

	brief := logs.Brief(text, 80)
	switch {
	case unit == "":
		return brief, passive, seq
	case brief == "":
		return unit, passive, seq
	default:
		return unit + " " + brief, passive, seq
	}
}

// target 从消息接口 path 中读取会话类型和 openid。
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
			Kind  string `json:"kind"`
			Scene string `json:"scene"`
		}
		if err := json.Unmarshal(call.Body, &in); err != nil {
			return wire.Failed(call.Echo, "decode passive query: "+err.Error())
		}
		if in.Scene == "" {
			return wire.Failed(call.Echo, "要给 scene：群 openid 或者单聊对方的 openid")
		}

		left, expires := r.credits.Left(in.Kind, in.Scene)
		out := map[string]any{"scene": in.Scene, "left": left}
		if !expires.IsZero() {
			out["expires_at"] = expires.Unix()
		}
		return reply(call.Echo, out)

	case "/robot/status":
		name, id := r.gateway.Self()
		var tokenExpires int64
		if expires := r.client.Expiry(); !expires.IsZero() {
			tokenExpires = expires.Unix()
		}
		ver := r.version
		if ver == "" {
			ver = "dev"
		}
		return reply(call.Echo, map[string]any{
			"version":        ver,
			"gateway_up":     r.gateway.Up(),
			"bot_name":       name,
			"bot_gateway_id": id,
			"bot_openid":     r.book.OpenID(),
			"token_expires":  tokenExpires,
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
