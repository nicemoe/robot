// Package book 手工维护的群名册。
//
// QQ 官方没有「列出机器人加入了哪些群」的接口，只能自己记：有人在群里说话就记上，
// 机器人被移出就划掉。名册落在一个 JSON 文件里，进程重启不丢。
package book

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"robot/logs"
)

// Group 名册里的一个群
type Group struct {
	OpenID   string `json:"openid"`
	Name     string `json:"name,omitempty"`
	Members  int    `json:"members,omitempty"`
	JoinedAt int64  `json:"joined_at"`
	ActiveAt int64  `json:"active_at"`
	NamedAt  int64  `json:"named_at,omitempty"`
}

// 群名会改，隔这么久回查一次
const nameTTL = 24 * 60 * 60

// Book 群名册
type Book struct {
	path string

	mu    sync.Mutex
	items map[string]*Group
	dirty bool
}

// Open 读一份名册，文件不存在就从空的开始
func Open(path string) (*Book, error) {
	book := &Book{path: path, items: map[string]*Group{}}

	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return book, nil
	}
	if err != nil {
		return nil, err
	}

	var list []*Group
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, err
	}
	for _, one := range list {
		book.items[one.OpenID] = one
	}
	return book, nil
}

// Touch 这个群有动静，不在名册里就加进去
//
// 返回要不要去查一次群信息：新群要查，名字过了 TTL 也要 —— 消息载荷里没有群名，
// 群改了名只能靠回查跟上。
func (b *Book) Touch(openid string) bool {
	if openid == "" {
		return false
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	now := time.Now().Unix()
	one, ok := b.items[openid]
	if !ok {
		b.items[openid] = &Group{OpenID: openid, JoinedAt: now, ActiveAt: now}
		b.dirty = true
		return true
	}

	one.ActiveAt = now
	b.dirty = true
	return now-one.NamedAt > nameTTL
}

// Describe 补上群名和人数，查过一次接口就记着
func (b *Book) Describe(openid, name string, members int) {
	b.mu.Lock()
	defer b.mu.Unlock()

	one, ok := b.items[openid]
	if !ok {
		return
	}
	one.Name, one.Members = name, members
	one.NamedAt, b.dirty = time.Now().Unix(), true
}

// Remove 机器人被移出这个群，从名册里划掉
func (b *Book) Remove(openid string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if _, ok := b.items[openid]; ok {
		delete(b.items, openid)
		b.dirty = true
	}
}

// Name 群名，没查到给空串
func (b *Book) Name(openid string) string {
	b.mu.Lock()
	defer b.mu.Unlock()

	if one, ok := b.items[openid]; ok {
		return one.Name
	}
	return ""
}

// List 名册里的所有群，按最后活跃时间倒序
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

// Flush 落盘，没改动过就什么都不做
func (b *Book) Flush() error {
	b.mu.Lock()
	if !b.dirty {
		b.mu.Unlock()
		return nil
	}

	// 复制值再出锁。存指针的话 Touch 和 Describe 会在下面序列化的同时改这些字段
	list := make([]Group, 0, len(b.items))
	for _, one := range b.items {
		list = append(list, *one)
	}
	b.dirty = false
	b.mu.Unlock()

	if err := b.save(list); err != nil {
		// 没落成就标回脏的，下一轮重试
		b.mu.Lock()
		b.dirty = true
		b.mu.Unlock()
		return err
	}
	return nil
}

// save 把快照写进文件
func (b *Book) save(list []Group) error {
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(b.path), 0o755); err != nil {
		return err
	}

	// 先写临时文件再改名，中途断电不会留下半截 JSON
	temp := b.path + ".tmp"
	if err := os.WriteFile(temp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(temp, b.path)
}

// report 落盘没成就说一声
func (b *Book) report(err error) {
	if err != nil {
		logs.Error("名册", "落盘失败: %v", err)
	}
}

// Run 每隔一段时间落一次盘，退出前再落一次
func (b *Book) Run(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			b.report(b.Flush())
			return
		case <-ticker.C:
			b.report(b.Flush())
		}
	}
}
