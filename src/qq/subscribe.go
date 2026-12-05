package qq

import (
	"fmt"
	"sort"
	"strings"
)

// 群聊、单聊和互动事件对应的 intent 位。
const (
	IntentGroupMember = 1 << 24 // 群成员进出、入群申请
	IntentGroupAndC2C = 1 << 25 // 群聊和单聊，主要吃这一位
	IntentInteraction = 1 << 26 // 按钮互动回调
)

// table 将官方事件名映射到对应的 intent 位。
var table = map[string]int{
	// ── GROUP_AND_C2C_EVENT (1<<25) 要申请。群机器人主要吃这一位 ──
	"GROUP_AT_MESSAGE_CREATE":  IntentGroupAndC2C, // 群里 @ 机器人
	"GROUP_MESSAGE_CREATE":     IntentGroupAndC2C, // 全量群消息，不需要 @。另需单独申请
	"C2C_MESSAGE_CREATE":       IntentGroupAndC2C, // 单聊消息
	"GROUP_ADD_ROBOT":          IntentGroupAndC2C, // 机器人被拉进群
	"GROUP_DEL_ROBOT":          IntentGroupAndC2C, // 机器人被移出群，名册靠它划掉
	"GROUP_MSG_REJECT":         IntentGroupAndC2C, // 群管理员关闭主动消息推送
	"GROUP_MSG_RECEIVE":        IntentGroupAndC2C, // 群管理员开启主动消息推送
	"FRIEND_ADD":               IntentGroupAndC2C, // 用户添加机器人
	"FRIEND_DEL":               IntentGroupAndC2C, // 用户删除机器人
	"C2C_MSG_REJECT":           IntentGroupAndC2C, // 用户关闭单聊主动消息推送
	"C2C_MSG_RECEIVE":          IntentGroupAndC2C, // 用户开启单聊主动消息推送
	"SUBSCRIBE_MESSAGE_STATUS": IntentGroupAndC2C, // 订阅消息模板的授权状态变了

	// ── GROUP_MEMBER_EVENT (1<<24) 要申请 ──
	"GROUP_MEMBER_ADD":    IntentGroupMember, // 有人进群
	"GROUP_MEMBER_REMOVE": IntentGroupMember, // 有人退群
	"GROUP_JOIN_REQUEST":  IntentGroupMember, // 入群申请，要机器人是群管理员

	// ── INTERACTION (1<<26) 要申请 ──
	"INTERACTION_CREATE": IntentInteraction, // 按钮之类的互动回调
}

// Subscription 保存网关订阅位掩码和本地事件白名单。
type Subscription struct {
	// 握手时发给 QQ 的位掩码
	Intents int

	names map[string]bool
}

// Subscribe 将 events 中的事件名转换为位掩码和白名单。
func Subscribe(events []string) (*Subscription, error) {
	sub := &Subscription{names: map[string]bool{}}

	for _, one := range events {
		name := strings.ToUpper(strings.TrimSpace(one))
		if name == "" {
			continue
		}

		intent, ok := table[name]
		if !ok {
			return nil, fmt.Errorf("不认识的事件 %q。拼错了？还是腾讯新出的？"+
				"新事件往 qq/subscribe.go 的 table 里加一行就行", one)
		}

		sub.names[name] = true
		sub.Intents |= intent
	}

	if len(sub.names) == 0 {
		return nil, fmt.Errorf("events 是空的，至少订一个事件")
	}
	return sub, nil
}

// Want 这个事件要不要往后端转
func (s *Subscription) Want(kind string) bool {
	return s.names[strings.ToUpper(kind)]
}

// Names 订了的事件名，排过序，启动时打日志用
func (s *Subscription) Names() []string {
	list := make([]string, 0, len(s.names))
	for name := range s.names {
		list = append(list, name)
	}

	sort.Strings(list)
	return list
}
