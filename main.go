// robot 连接 QQ 网关，向后端转发事件并代理开放接口调用。
package main

import (
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"robot/src/app"
	"robot/src/config"
	"robot/src/logs"
)

//go:embed config.example.yml
var sampleConfig []byte

// version 由 CI 从 git tag 注入：-ldflags "-X main.version=v1.2.3"
var version = "dev"

func main() {
	if code := run(); code != 0 {
		os.Exit(code)
	}
}

func run() int {
	conf := flag.String("c", "config.yml", "config file")
	showVersion := flag.Bool("v", false, "print version")
	flag.Parse()

	if *showVersion {
		fmt.Printf("robot %s\n", version)
		return 0
	}

	cfg, err := config.Load(*conf)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(*conf, sampleConfig, 0o644); err != nil {
			logs.Error("配置", "写入配置模板失败: %v", err)
			return 1
		}
		logs.Error("配置", "配置文件不存在，已生成，请填写后重新运行")
		return 1
	}
	if err != nil {
		logs.Error("配置", "配置加载失败: %v", err)
		return 1
	}

	logs.Setup(cfg.Log.Level, cfg.Log.Dir, cfg.Log.Days)
	defer logs.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := app.Run(ctx, cfg, version); err != nil {
		logs.Error("退出", "服务异常退出: %v", err)
		return 1
	}
	return 0
}
