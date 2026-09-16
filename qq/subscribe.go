package qq

import (
	"fmt"
	"sort"
	"strings"
)

// intent 位。名字照抄官方文档，方便对着文档看
//
// 只收群聊和单聊这一路。频道（guild / channel / 论坛 / 音频 / 频道私信）那套是另一个
// 产品形态，robot 不碰 —— 不是漏了，是故意不要。
const (
	IntentGroupMember  = 1 << 24 // 群成员进出、入群申请
	IntentGroupAndC2C  = 1 << 25 // 群聊和单聊，主要吃这一位
	IntentInteraction  = 1 << 26 // 按钮互动回调
	IntentMessageAudit = 1 << 27 // 主动消息审核结果
)

// table 事件 → 它属于哪个 intent 位
//
// 抄自官方文档的「事件订阅 Intents」那一节，外加几个只在各自事件文档页上出现、
// 汇总页还没收录的：1<<24 那一组、GROUP_MESSAGE_CREATE、SUBSCRIBE_MESSAGE_STATUS。
// 其中 GROUP_MESSAGE_CREATE 落在 1<<25 是实连验证过的。
//
// 腾讯出了新事件就往这儿加一行，配置那边只管写名字。
var table = map[string]int{
	// ── GROUP_AND_C2C_EVENT (1<<25) 要申请。群机器人主要吃这一位 ──
	"GROUP_AT_MESSAGE_CREATE":  IntentGroupAndC2C, // 群里 @ 机器人
	"GROUP_MESSAGE_CREATE":     IntentGroupAndC2C, // 全量群消息，不需要 @。另需单独申请
	"C2C_MESSAGE_CREATE":       IntentGroupAndC2C, // 单聊消息
	"GROUP_ADD_ROBOT":          IntentGroupAndC2C, // 机器人被拉进群
	"GROUP_DEL_ROBOT":          IntentGroupAndC2C, // 机器人被移出群，名册靠它划掉
	"FRIEND_ADD":               IntentGroupAndC2C, // 用户添加机器人
	"FRIEND_DEL":               IntentGroupAndC2C, // 用户删除机器人
	"GROUP_MSG_REJECT":         IntentGroupAndC2C, // 群管理关掉了主动消息推送
	"GROUP_MSG_RECEIVE":        IntentGroupAndC2C, // 群管理打开了主动消息推送
	"C2C_MSG_REJECT":           IntentGroupAndC2C, // 用户在资料卡关掉了主动消息
	"C2C_MSG_RECEIVE":          IntentGroupAndC2C, // 用户在资料卡打开了主动消息
	"SUBSCRIBE_MESSAGE_STATUS": IntentGroupAndC2C, // 订阅消息模板的授权状态变了

	// ── GROUP_MEMBER_EVENT (1<<24) 要申请 ──
	"GROUP_MEMBER_ADD":    IntentGroupMember, // 有人进群
	"GROUP_MEMBER_REMOVE": IntentGroupMember, // 有人退群
	"GROUP_JOIN_REQUEST":  IntentGroupMember, // 入群申请，要机器人是群管理员

	// ── INTERACTION (1<<26) 要申请 ──
	"INTERACTION_CREATE": IntentInteraction, // 按钮之类的互动回调

	// ── MESSAGE_AUDIT (1<<27) 要申请 ──
	"MESSAGE_AUDIT_PASS":   IntentMessageAudit, // 主动消息审核通过
	"MESSAGE_AUDIT_REJECT": IntentMessageAudit, // 主动消息审核被拒
}

// Subscription 订了哪些事件，以及为此要向 QQ 要哪些 intent 位
//
// 两件事，别混：
//
//   - **intent 位掩码**发给 QQ，它只认这个数字，粒度粗到一个位覆盖一整组事件
//   - **名字白名单**是纯本地的，把 QQ 多推过来的挡掉
type Subscription struct {
	// 握手时发给 QQ 的位掩码
	Intents int

	names map[string]bool
}

// Subscribe 把配置里的事件名折成位掩码和白名单
//
// 名字不认识就报错 —— 那基本都是拼错了。真碰上腾讯新出的事件，往 table 里加一行。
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
