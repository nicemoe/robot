package book

import (
	"sync"
	"time"
)

// 被动回复凭据的有效期和本地分配的次数上限。
const (
	groupMessageWindow = 60 * time.Minute
	groupEventWindow   = 5 * time.Minute
	groupLimit         = 5
	groupExtendedLimit = 50
	privateWindow      = 60 * time.Minute
	privateLimit       = 4
)

type sceneKey struct {
	kind  string
	scene string
}

// credit 一条消息或事件留下的被动回复凭据
type credit struct {
	kind    string
	scene   string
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

// Credits 在内存中记录各会话的凭据和已分配的回复序号。
type Credits struct {
	mu                  sync.Mutex
	latest              map[sceneKey]*credit // 会话 → 最近可用凭据
	byID                map[string]*credit   // msg_id / event_id → 同一个对象
	groupsWith50Replies map[string]bool
}

// NewCredits 创建凭据表，groupsWith50Replies 指定可回复 50 次的群。
func NewCredits(groupsWith50Replies ...string) *Credits {
	groups := make(map[string]bool, len(groupsWith50Replies))
	for _, openID := range groupsWith50Replies {
		groups[openID] = true
	}
	return &Credits{
		latest:              map[sceneKey]*credit{},
		byID:                map[string]*credit{},
		groupsWith50Replies: groups,
	}
}

// budget 返回凭据的有效期和回复次数上限。
func (c *Credits) budget(one *credit) (time.Duration, int) {
	switch {
	case one.kind == "users":
		return privateWindow, privateLimit
	case one.msgID == "":
		return groupEventWindow, groupLimit
	case one.kind == "groups" && c.groupsWith50Replies[one.scene]:
		return groupMessageWindow, groupExtendedLimit
	default:
		return groupMessageWindow, groupLimit
	}
}

// take 分配回复序号，由持锁的调用方使用。
func (c *Credits) take(one *credit) int {
	window, limit := c.budget(one)
	if time.Since(one.when) > window || one.seq >= limit {
		return 0
	}
	one.seq++
	return one.seq
}

// prefer 判断是否保留旧凭据 prev 而不被短命事件凭据 next 覆盖。
func (c *Credits) prefer(prev, next *credit) bool {
	if prev == nil || prev.msgID == "" || next.msgID != "" {
		return false
	}
	prevWindow, prevLimit := c.budget(prev)
	if time.Since(prev.when) > prevWindow || prev.seq >= prevLimit {
		return false
	}
	nextWindow, _ := c.budget(next)
	return prev.when.Add(prevWindow).After(next.when.Add(nextWindow))
}

// Message 保存 kind、scene 会话收到的消息凭据 msgID。
func (c *Credits) Message(kind, scene, msgID string) {
	c.remember(&credit{kind: kind, scene: scene, msgID: msgID, when: time.Now()})
}

// Event 保存 kind、scene 会话收到的事件凭据 eventID。
func (c *Credits) Event(kind, scene, eventID string) {
	c.remember(&credit{kind: kind, scene: scene, eventID: eventID, when: time.Now()})
}

// remember 记下一张新凭据，并按需更新该会话的 latest。
func (c *Credits) remember(one *credit) {
	if one.kind == "" || one.scene == "" || one.id() == "" {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.byID[one.id()]; exists {
		return
	}

	key := sceneKey{kind: one.kind, scene: one.scene}
	if !c.prefer(c.latest[key], one) {
		c.latest[key] = one
	}
	c.byID[one.id()] = one
}

// Take 获取 kind、scene 最新凭据的下一序号，过期或用完时返回空值。
func (c *Credits) Take(kind, scene string) (msgID, eventID string, seq int) {
	c.mu.Lock()
	defer c.mu.Unlock()

	last := c.latest[sceneKey{kind: kind, scene: scene}]
	if last == nil {
		return "", "", 0
	}
	if seq = c.take(last); seq == 0 {
		return "", "", 0
	}
	return last.msgID, last.eventID, seq
}

// Stamp 为 kind、scene 会话的凭据 id 分配下一序号，不可用时返回零。
func (c *Credits) Stamp(kind, scene, id string) int {
	if id == "" {
		return 0
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	one := c.byID[id]
	if one == nil || one.kind != kind || one.scene != scene {
		return 0
	}
	return c.take(one)
}

// Left 查询 kind、scene 最新凭据的剩余次数和到期时间。
// kind 为空时在 groups 与 users 中按顺序匹配。
func (c *Credits) Left(kind, scene string) (left int, expires time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if kind != "" {
		return c.leftOf(c.latest[sceneKey{kind: kind, scene: scene}])
	}
	for _, candidate := range []string{"groups", "users"} {
		if last := c.latest[sceneKey{kind: candidate, scene: scene}]; last != nil {
			if l, exp := c.leftOf(last); !exp.IsZero() {
				return l, exp
			}
		}
	}
	return 0, time.Time{}
}

func (c *Credits) leftOf(last *credit) (int, time.Time) {
	if last == nil {
		return 0, time.Time{}
	}
	window, limit := c.budget(last)
	deadline := last.when.Add(window)
	if time.Now().After(deadline) {
		return 0, time.Time{}
	}
	if last.seq >= limit {
		return 0, deadline
	}
	return limit - last.seq, deadline
}

// Sweep 从会话索引和凭据索引中移除过期项。
func (c *Credits) Sweep() {
	c.mu.Lock()
	defer c.mu.Unlock()

	for key, last := range c.latest {
		if window, _ := c.budget(last); time.Since(last.when) > window {
			delete(c.latest, key)
		}
	}
	for id, one := range c.byID {
		if window, _ := c.budget(one); time.Since(one.when) > window {
			delete(c.byID, id)
		}
	}
}
