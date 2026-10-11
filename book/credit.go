package book

import (
	"sync"
	"time"
)

// 被动回复的约束，官方定的，群聊和单聊不是一套
const (
	groupWindow   = 5 * time.Minute
	groupLimit    = 5
	privateWindow = 60 * time.Minute
	privateLimit  = 4
)

// budget 这种会话的窗口和次数上限
func budget(kind string) (time.Duration, int) {
	if kind == "users" {
		return privateWindow, privateLimit
	}
	return groupWindow, groupLimit
}

// credit 一条消息留下的被动回复凭据
type credit struct {
	kind    string
	msgID   string
	eventID string
	when    time.Time
	seq     int
}

// id 这张凭据在 byID 里的键
func (c *credit) id() string {
	if c.msgID != "" {
		return c.msgID
	}
	return c.eventID
}

// take 取下一个号，取不到返回 0
func (c *credit) take() int {
	window, limit := budget(c.kind)
	if time.Since(c.when) > window || c.seq >= limit {
		return 0
	}
	c.seq++
	return c.seq
}

// Credits 各会话的被动回复凭据，以及每张凭据上的 msg_seq
//
// 这是 robot 唯一记的消息状态，而且是**可选功能**：默认不碰，后端在信封上写了
// `passive: "auto"` 才动用。
//
// 为什么该由 robot 记而不是后端：
//
//   - 凭据是「这个会话最近一条消息」，robot 看得见全部收发所以账最准；后端未必
//     订了全部事件，自己记会漏。
//   - msg_seq 更要由一家发。它是**跟着 msg_id 走的**，不是跟着「哪次处理」走的：
//     后端回它手上那条事件，和推送借同一条凭据，取的是同一串号。两边各数各的，
//     第三条消息插进来就会发出两个一样的 (msg_id, msg_seq)，QQ 回 40054005 把
//     后一条去重掉。各自加锁也没用 —— 两个进程，两个计数器，本来就不是一个池。
//
// 所以按凭据 id 记，不只按会话：后端可能在回一条已经不是最新的消息（它处理得慢，
// 群里又来了新的），那条有它自己的一串号。
//
// 纯内存，不落盘：凭据群聊 5 分钟就过期，存下来读出来也是废的。robot 自己重启会
// 把号忘光，那之后第一条回复可能跟重启前的撞一次，下一条新消息就恢复了。
type Credits struct {
	mu     sync.Mutex
	latest map[string]*credit // 会话 → 最近那条
	byID   map[string]*credit // msg_id / event_id → 同一个对象
}

// NewCredits 建一张空表
func NewCredits() *Credits {
	return &Credits{latest: map[string]*credit{}, byID: map[string]*credit{}}
}

// Message 收到一条消息，它的 msg_id 成为这个会话的新凭据
//
// kind 是 groups / users，跟接口路径里那一段对齐。
func (c *Credits) Message(kind, scene, msgID string) {
	c.remember(&credit{kind: kind, msgID: msgID, when: time.Now()}, scene)
}

// Event 收到一条通知或请求事件，它的 event_id 同样能当凭据
//
// event_id 在载荷最外层的 `id`，不在 `d` 里 —— 这点很容易搞错。
func (c *Credits) Event(kind, scene, eventID string) {
	c.remember(&credit{kind: kind, eventID: eventID, when: time.Now()}, scene)
}

// remember 记下一张新凭据，它同时成为这个会话的最新一条
func (c *Credits) remember(one *credit, scene string) {
	if scene == "" || one.id() == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.byID[one.id()]; exists {
		return
	}
	c.latest[scene] = one
	c.byID[one.id()] = one
}

// Take 取这个会话最新那张凭据的下一个号
//
// 过了窗口或者用完了次数就返回空 —— 那时候只能发主动消息，拿一个必然失败的凭据
// 去发没有意义。
func (c *Credits) Take(scene string) (msgID, eventID string, seq int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	last := c.latest[scene]
	if last == nil {
		return "", "", 0
	}
	if seq = last.take(); seq == 0 {
		return "", "", 0
	}
	return last.msgID, last.eventID, seq
}

// Stamp 取指定那张凭据的下一个号
//
// 后端明确写了要用哪条 msg_id 时走这儿 —— 用哪条听后端的，号还是 robot 发，
// 这样它跟推送借走的号出自同一个池。
//
// 返回 0 表示这条用不了：过期了、五次用满了，或者 robot 压根没见过它。没见过
// 不猜——observe 不挑事件类型，凡是带会话标识的都记下了，后端手上能有的凭据
// robot 都有。真认不出来只可能是 robot 自己重启过，那时候赌它还活着不如让调用
// 方退一步：换一条新的，或者走主动消息。攥着一张死凭据发过去只会换回 40054xxx。
func (c *Credits) Stamp(id string) int {
	if id == "" {
		return 0
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	one := c.byID[id]
	if one == nil {
		return 0
	}
	return one.take()
}

// Left 这个会话还能被动回复几次，以及凭据什么时候过期
//
// 只看不动，给 /robot/passive 用。剩 0 次表示下一条只能走主动消息。
func (c *Credits) Left(scene string) (left int, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	last := c.latest[scene]
	if last == nil {
		return 0, time.Time{}
	}

	window, limit := budget(last.kind)
	deadline := last.when.Add(window)
	if time.Now().After(deadline) || last.seq >= limit {
		return 0, deadline
	}
	return limit - last.seq, deadline
}

// Sweep 清掉过期的凭据
//
// 不清的话，机器人待过的每个会话都会在表里留一条，一直涨到进程重启。byID 要一起
// 清，它比 latest 长 —— 一个会话来一条新消息就往里加一张，旧的不会被顶掉。
func (c *Credits) Sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()

	for scene, last := range c.latest {
		if window, _ := budget(last.kind); time.Since(last.when) > window {
			delete(c.latest, scene)
		}
	}
	for id, one := range c.byID {
		if window, _ := budget(one.kind); time.Since(one.when) > window {
			delete(c.byID, id)
		}
	}
}
