// Package config 读配置文件。
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Auth 机器人账号与开放平台鉴权凭证。
type Auth struct {
	// 机器人账号，用于向后端标识机器人，与开放平台 app_id 不同。
	BotID  string `yaml:"bot_id"`
	AppID  string `yaml:"app_id"`
	Secret string `yaml:"secret"`
}

// Group 群相关配置。
type Group struct {
	// 群信息缓存时长（小时），未设置或非正数时默认 24。
	Cache int `yaml:"cache"`
	// 机器人账号管理员兼任群主或群管理员的群 OpenID（单条群消息可被动回复 50 次）。
	Admin []string `yaml:"admin"`
}

// Author 发送者过滤配置。
type Author struct {
	// 是否上报 author.bot 为 true 的机器人消息到后端，默认 false。
	Bot bool `yaml:"bot"`
}

// WS 反向 WebSocket 连接参数。
type WS struct {
	// 反向 WebSocket 地址，robot 主动拨过去
	URL string `yaml:"url"`
	// 后端那边设了就填上，留空表示不带
	AccessToken string `yaml:"access_token"`
	// 断线后隔几秒重连
	Reconnect int `yaml:"reconnect"`
	// 后端不在时最多攒多少条事件，超了丢最老的并记一笔
	Queue int `yaml:"queue"`
	// 同时处理多少次后端调用，满了就先不读下一帧
	Workers int `yaml:"workers"`
}

// Data 运行数据落盘配置。
type Data struct {
	// 运行数据文件（data.json）落在哪个目录
	Dir string `yaml:"dir"`
}

// Log 日志的级别和落盘
type Log struct {
	// debug / info / warn / error
	Level string `yaml:"level"`
	// 日志目录，按天一个文件；相对路径基于 data.dir 解析，留空时只写控制台。
	Dir string `yaml:"dir"`
	// 保留几天，0 表示不删
	Days int `yaml:"days"`
}

// Config 整份配置
type Config struct {
	Auth Auth `yaml:"auth"`
	// 订阅哪些事件，写官方的事件名。intent 位 robot 查表算，不用你操心
	Events []string `yaml:"events"`
	Group  Group    `yaml:"group"`
	Author Author   `yaml:"author"`
	WS     WS       `yaml:"ws"`
	Data   Data     `yaml:"data"`
	Log    Log      `yaml:"log"`
}

// Load 从 yaml 文件读一份配置
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var cfg Config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	if cfg.Auth.AppID == "" || cfg.Auth.Secret == "" {
		return nil, fmt.Errorf("auth.app_id and auth.secret must not be empty")
	}
	if cfg.Auth.BotID == "" {
		return nil, fmt.Errorf("auth.bot_id must not be empty: set the robot account ID, not app_id")
	}
	if cfg.WS.URL == "" {
		return nil, fmt.Errorf("ws.url must not be empty")
	}

	if cfg.Group.Cache <= 0 {
		cfg.Group.Cache = 24
	}
	cfg.Data.Dir = strings.TrimSpace(cfg.Data.Dir)
	if cfg.Data.Dir == "" {
		cfg.Data.Dir = "data"
	}
	if cfg.Log.Level == "" {
		cfg.Log.Level = "info"
	}
	cfg.Log.Dir = strings.TrimSpace(cfg.Log.Dir)
	if cfg.Log.Dir != "" && !filepath.IsAbs(cfg.Log.Dir) {
		cfg.Log.Dir = filepath.Join(cfg.Data.Dir, cfg.Log.Dir)
	}
	if cfg.WS.Reconnect <= 0 {
		cfg.WS.Reconnect = 5
	}
	if cfg.WS.Queue <= 0 {
		cfg.WS.Queue = 1000
	}
	if cfg.WS.Workers <= 0 {
		cfg.WS.Workers = 64
	}
	return &cfg, nil
}
