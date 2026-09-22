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

// credit 一个会话最近那条消息留下的被动回复凭据
type credit struct {
	kind    string
	msgID   string
	eventID string
	when    time.Time
	seq     int
}

// Credits 各会话的被动回复凭据
//
// 这是 robot 唯一记的消息状态，而且是**可选功能**：默认不碰，后端在信封上写了
// `passive: "auto"` 才动用。
//
// 为什么该由 robot 记而不是后端：凭据是「这个会话最近一条消息」，robot 看得见
// 全部收发所以账最准；后端未必订了全部事件，自己记会漏。反过来，「回复我手上
// 这条事件」不需要这张表 —— msg_id 就在事件里，后端原样带回来就行。
//
// 纯内存，不落盘：凭据群聊 5 分钟就过期，存下来读出来也是废的。
type Credits struct {
	mu     sync.Mutex
	latest map[string]*credit
}

// NewCredits 建一张空表
func NewCredits() *Credits {
	return &Credits{latest: map[string]*credit{}}
}

// Message 收到一条消息，它的 msg_id 成为这个会话的新凭据
//
// kind 是 groups / users，跟接口路径里那一段对齐。
func (c *Credits) Message(kind, scene, msgID string) {
	if scene == "" || msgID == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.latest[scene] = &credit{kind: kind, msgID: msgID, when: time.Now()}
}

// Event 收到一条通知或请求事件，它的 event_id 同样能当凭据
//
// event_id 在载荷最外层的 `id`，不在 `d` 里 —— 这点很容易搞错。
func (c *Credits) Event(kind, scene, eventID string) {
	if scene == "" || eventID == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	c.latest[scene] = &credit{kind: kind, eventID: eventID, when: time.Now()}
}

// Take 取一次凭据，取到就把次数记上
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

	window, limit := budget(last.kind)
	if time.Since(last.when) > window || last.seq >= limit {
		return "", "", 0
	}

	last.seq++
	return last.msgID, last.eventID, last.seq
}

// Note 记下后端自己用掉的一个 msg_seq
//
// 后端手上有事件的时候会直接回它 —— body 里自带 msg_id，不走 borrow，robot 这边
// 的计数器也就不动。可那烧掉的是同一张凭据上的号：下次 borrow 又从 1 发，同一个
// (msg_id, msg_seq) 撞上，QQ 回 40054005 消息被去重，那条就没了。
//
// 所以发消息这条路上的调用，借不借都把后端用掉的号记回来。顺带让 Left 报的剩余
// 次数对得上 —— 不然它只数 borrow，把后端自己回的那几条全漏了。
//
// 只认还是当前凭据的那条：别的 msg_id 有它自己的一串号，跟这张表无关。msg_seq
// 不写的时候 QQ 默认当 1，所以 0 也按 1 记。
func (c *Credits) Note(scene, msgID, eventID string, seq int) {
	if scene == "" || (msgID == "" && eventID == "") {
		return
	}
	if seq < 1 {
		seq = 1
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	last := c.latest[scene]
	if last == nil {
		return
	}
	if !(msgID != "" && msgID == last.msgID) &&
		!(eventID != "" && eventID == last.eventID) {
		return
	}
	if seq > last.seq {
		last.seq = seq
	}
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
// 不清的话，机器人待过的每个会话都会在表里留一条，一直涨到进程重启。
func (c *Credits) Sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()

	for scene, last := range c.latest {
		window, _ := budget(last.kind)
		if time.Since(last.when) > window {
			delete(c.latest, scene)
		}
	}
}
