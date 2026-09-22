package book

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"

	"robot/logs"
)

// Identity 机器人自己在群里的 openid
//
// QQ 只有 bot_state 一个出处，那是个**群接口**，得带一个群才问得出来。值本身跟群无关，
// 所有群里同一个。落盘是为了重启不用再问一遍，更是为了机器人被踢光群之后还认得自己
// —— 那时候没有群可以拿来问了。
type Identity struct {
	path  string
	appID string

	mu     sync.Mutex
	openid string
}

// stored 落盘的内容
//
// 记着 appID 是为了防串：同一个 data 目录换了机器人，读出来的 openid 就是别人的。
type stored struct {
	AppID  string `json:"app_id"`
	OpenID string `json:"openid"`
}

// OpenIdentity 读一份身份，文件不在或者不是这个机器人的就从空的开始
func OpenIdentity(path, appID string) *Identity {
	self := &Identity{path: path, appID: appID}

	raw, err := os.ReadFile(path)
	if err != nil {
		return self
	}

	var one stored
	if json.Unmarshal(raw, &one) == nil && one.AppID == appID {
		self.openid = one.OpenID
	}
	return self
}

// OpenID 机器人的 openid，还没问到给空串
func (i *Identity) OpenID() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.openid
}

// Learn 记下问到的 openid，已经有了就不动
//
// 返回是不是这次才学到的，调用方拿它决定要不要打日志。
func (i *Identity) Learn(openid string) bool {
	if openid == "" {
		return false
	}

	i.mu.Lock()
	if i.openid == openid {
		i.mu.Unlock()
		return false
	}
	i.openid = openid
	i.mu.Unlock()

	if err := i.save(openid); err != nil {
		logs.Error("身份", "openid 落盘失败: %v", err)
	}
	return true
}

// save 落盘，先写临时文件再改名
func (i *Identity) save(openid string) error {
	raw, err := json.MarshalIndent(stored{AppID: i.appID, OpenID: openid}, "", "  ")
	if err != nil {
		return err
	}

	if err := os.MkdirAll(filepath.Dir(i.path), 0o755); err != nil {
		return err
	}

	temp := i.path + ".tmp"
	if err := os.WriteFile(temp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(temp, i.path)
}
