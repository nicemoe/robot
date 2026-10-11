// Package config 读配置文件。
package config

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// Backend 连后端用的参数
type Backend struct {
	// 反向 WebSocket 地址，robot 主动拨过去
	URL string `yaml:"url"`
	// 后端那边设了就填上，留空表示不带
	AccessToken string `yaml:"access_token"`
	// 断线后隔几秒重连
	Reconnect int `yaml:"reconnect"`
	// 后端不在时最多攒多少条事件，超了丢最老的并记一笔
	Buffer int `yaml:"buffer"`
	// 同时处理多少次后端调用，满了就先不读下一帧
	Concurrency int `yaml:"concurrency"`
}

// Log 日志的级别和落盘
type Log struct {
	// debug / info / warn / error
	Level string `yaml:"level"`
	// 日志目录，按天一个文件；留空就只写控制台。别指到 logs/，那是包目录
	Dir string `yaml:"dir"`
	// 保留几天，0 表示不删
	Keep int `yaml:"keep"`
}

// Config 整份配置
type Config struct {
	// 机器人账号，用于向后端标识机器人，与开放平台 app_id 不同。
	BotID        string `yaml:"bot_id"`
	AppID        string `yaml:"app_id"`
	ClientSecret string `yaml:"client_secret"`
	// 订阅哪些事件，写官方的事件名。intent 位 robot 查表算，不用你操心
	Events  []string `yaml:"events"`
	Backend Backend  `yaml:"backend"`
	// 机器人 openid 和群名册落在哪个目录
	DataDir string `yaml:"data_dir"`
	Log     Log    `yaml:"log"`
	// 开放接口域名，留空走默认
	//
	// 2026-08-10 起官方把所有接口的域名统一到 api.bot.qq.com。留这个口子是为了
	// 平台哪天再改时不用等新版本，填上就能先跑着。
	APIDomain string `yaml:"api_domain"`
}

// Domain 开放接口的域名
func (c *Config) Domain() string {
	if c.APIDomain != "" {
		return c.APIDomain
	}
	return "api.bot.qq.com"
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

	if cfg.AppID == "" || cfg.ClientSecret == "" {
		return nil, fmt.Errorf("app_id and client_secret must not be empty")
	}
	if cfg.BotID == "" {
		return nil, fmt.Errorf("bot_id must not be empty: set the robot account ID, not app_id")
	}
	if cfg.Backend.URL == "" {
		return nil, fmt.Errorf("backend.url must not be empty")
	}
	if len(cfg.Events) == 0 {
		return nil, fmt.Errorf("events must not be empty, subscribe at least one")
	}

	if cfg.DataDir == "" {
		cfg.DataDir = "data"
	}
	if cfg.Log.Level == "" {
		cfg.Log.Level = "info"
	}
	if cfg.Backend.Reconnect <= 0 {
		cfg.Backend.Reconnect = 5
	}
	if cfg.Backend.Buffer <= 0 {
		cfg.Backend.Buffer = 1000
	}
	if cfg.Backend.Concurrency <= 0 {
		cfg.Backend.Concurrency = 64
	}
	return &cfg, nil
}
