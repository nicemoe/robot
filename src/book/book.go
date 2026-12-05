// Package book 保存机器人身份、群名册和被动回复凭据。
package book

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"robot/src/logs"
)

const defaultInfoTTL = 24 * time.Hour

// Bot 持久化在 data.json 中的机器人身份。
type Bot struct {
	AppID  string `json:"app_id"`
	OpenID string `json:"openid,omitempty"`
}

// Group 名册里的一个群。
type Group struct {
	OpenID   string `json:"openid"`
	Name     string `json:"name,omitempty"`
	Members  int    `json:"members,omitempty"`
	JoinedAt int64  `json:"joined_at"`
	ActiveAt int64  `json:"active_at"`
	NamedAt  int64  `json:"named_at,omitempty"`
}

// snapshot 是 data.json 的磁盘结构。
type snapshot struct {
	Bot    Bot     `json:"bot"`
	Groups []Group `json:"groups"`
}

// Book 保存同一应用下的机器人身份与群名册，统一落盘到 data.json。
type Book struct {
	path    string
	appID   string
	infoTTL time.Duration

	flush  sync.Mutex
	mu     sync.Mutex
	openid string
	items  map[string]*Group
	ver    uint64
	dirty  bool
}

// Open 从 path 读取 appID 对应的机器人身份与群名册；文件不存在或属于其他应用时从空开始。
// infoTTL 指定群信息缓存有效期，未传或非正数时默认 24 小时。
func Open(path, appID string, infoTTL ...time.Duration) (*Book, error) {
	ttl := defaultInfoTTL
	if len(infoTTL) > 0 && infoTTL[0] > 0 {
		ttl = infoTTL[0]
	}
	book := &Book{
		path:    path,
		appID:   appID,
		infoTTL: ttl,
		items:   map[string]*Group{},
	}

	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return book, nil
	}
	if err != nil {
		return nil, err
	}

	var stored snapshot
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	if stored.Bot.AppID != appID {
		return book, nil
	}

	book.openid = stored.Bot.OpenID
	for i := range stored.Groups {
		one := stored.Groups[i]
		if one.OpenID == "" {
			continue
		}
		book.items[one.OpenID] = &one
	}
	return book, nil
}

// OpenID 机器人的 openid，还没问到给空串。
func (b *Book) OpenID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.openid
}

// Learn 保存机器人 openid，落盘成功后更新内存，返回本次是否发生变更。
func (b *Book) Learn(openid string) (bool, error) {
	if openid == "" {
		return false, fmt.Errorf("bot openid is empty")
	}

	b.flush.Lock()
	defer b.flush.Unlock()

	b.mu.Lock()
	if b.openid == openid {
		b.mu.Unlock()
		return false, nil
	}
	snap, ver := b.snapshotLocked(openid)
	b.mu.Unlock()

	if err := b.save(snap); err != nil {
		return false, err
	}

	b.mu.Lock()
	b.openid = openid
	if b.ver == ver {
		b.dirty = false
	}
	b.mu.Unlock()
	return true, nil
}

// Touch 更新 openid 对应群的活跃时间，返回是否需要查询群信息。
// 首次记录新群时会立即落盘；已有群仅更新内存活跃时间，随后续变更或退出时落盘。
func (b *Book) Touch(openid string) bool {
	if openid == "" {
		return false
	}

	b.mu.Lock()
	now := time.Now().Unix()
	one, ok := b.items[openid]
	if !ok {
		b.items[openid] = &Group{OpenID: openid, JoinedAt: now, ActiveAt: now}
		b.ver++
		b.dirty = true
		b.mu.Unlock()
		b.report(b.Flush())
		return true
	}

	one.ActiveAt = now
	b.ver++
	b.dirty = true
	stale := one.NamedAt == 0 || time.Duration(now-one.NamedAt)*time.Second >= b.infoTTL
	b.mu.Unlock()
	return stale
}

// Describe 补上群名和人数，查过一次接口就记着并立即落盘。
func (b *Book) Describe(openid, name string, members int) {
	b.mu.Lock()
	one, ok := b.items[openid]
	if !ok {
		b.mu.Unlock()
		return
	}
	one.Name, one.Members = name, members
	one.NamedAt = time.Now().Unix()
	b.ver++
	b.dirty = true
	b.mu.Unlock()
	b.report(b.Flush())
}

// Remove 机器人被移出这个群，从名册里划掉并立即落盘。
func (b *Book) Remove(openid string) {
	b.mu.Lock()
	_, ok := b.items[openid]
	if ok {
		delete(b.items, openid)
		b.ver++
		b.dirty = true
	}
	b.mu.Unlock()
	if ok {
		b.report(b.Flush())
	}
}

// Name 群名，没查到给空串。
func (b *Book) Name(openid string) string {
	b.mu.Lock()
	defer b.mu.Unlock()

	if one, ok := b.items[openid]; ok {
		return one.Name
	}
	return ""
}

// List 名册里的所有群，按最后活跃时间倒序。
func (b *Book) List() []*Group {
	b.mu.Lock()
	defer b.mu.Unlock()

	list := make([]*Group, 0, len(b.items))
	for _, one := range b.items {
		copied := *one
		list = append(list, &copied)
	}

	sort.Slice(list, func(i, j int) bool { return list[i].ActiveAt > list[j].ActiveAt })
	return list
}

// Flush 落盘，没改动过就什么都不做。
func (b *Book) Flush() error {
	b.flush.Lock()
	defer b.flush.Unlock()

	b.mu.Lock()
	if !b.dirty {
		b.mu.Unlock()
		return nil
	}
	snap, ver := b.snapshotLocked(b.openid)
	b.mu.Unlock()

	if err := b.save(snap); err != nil {
		return err
	}

	b.mu.Lock()
	if b.ver == ver {
		b.dirty = false
	}
	b.mu.Unlock()
	return nil
}

func (b *Book) snapshotLocked(openid string) (snapshot, uint64) {
	list := make([]Group, 0, len(b.items))
	for _, one := range b.items {
		list = append(list, *one)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].ActiveAt != list[j].ActiveAt {
			return list[i].ActiveAt > list[j].ActiveAt
		}
		return list[i].OpenID < list[j].OpenID
	})
	return snapshot{
		Bot:    Bot{AppID: b.appID, OpenID: openid},
		Groups: list,
	}, b.ver
}

// save 把快照写进文件，先写临时文件再改名。
func (b *Book) save(snap snapshot) error {
	raw, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(b.path), 0o755); err != nil {
		return err
	}

	temp := b.path + ".tmp"
	if err := os.WriteFile(temp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(temp, b.path)
}

// report 落盘没成就说一声。
func (b *Book) report(err error) {
	if err != nil {
		logs.Error("数据", "数据保存失败: %v", err)
	}
}
