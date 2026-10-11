// robot —— QQ 官方机器人的连接层。
//
// 它替你连 QQ 的网关、管凭证、扛断线，把官方的事件原样递给后端；后端按官方的字段
// 发动作，robot 打到官方接口上。协议见 PROTOCOL.md。
package main

import (
	_ "embed"

	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"robot/book"
	"robot/config"
	"robot/logs"
	"robot/qq"
	"robot/wire"
)

//go:embed config.example.yml
var sampleConfig []byte

// version 由 CI 从 git tag 注入：-ldflags "-X main.version=v1.2.3"
var version = "dev"

func main() {
	conf := flag.String("c", "config.yml", "config file")
	flag.Parse()

	cfg, err := config.Load(*conf)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.WriteFile(*conf, sampleConfig, 0o644); err != nil {
			log.Fatalf("cannot write %s: %v", *conf, err)
		}
		log.Fatalf("no config found, wrote a template to %s, "+
			"fill in bot_id, app_id and client_secret then run again", *conf)
	}
	if err != nil {
		log.Fatal(err)
	}

	logs.Setup(cfg.Log.Level, cfg.Log.Dir, cfg.Log.Keep)
	defer logs.Close()

	if err := run(cfg); err != nil && !errors.Is(err, context.Canceled) {
		log.Fatal(err)
	}
}

// sweep 定期清掉过期的被动回复凭据
//
// 不清的话，机器人待过的每个会话都会在表里留一条，一直涨到进程重启。
func sweep(ctx context.Context, credits *book.Credits, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			credits.Sweep()
		}
	}
}

// run 三件事一起跑：收 QQ 的事件、连后端、定期把群名册落盘
func run(cfg *config.Config) error {
	logs.SetBot(cfg.BotID)
	logs.Info("开始", "ver=%s, bot=%s", version, cfg.BotID)

	sub, err := qq.Subscribe(cfg.Events)
	if err != nil {
		return err
	}
	logs.Debug("启动", "订了 %d 个事件，intents=0x%X: %s",
		len(sub.Names()), sub.Intents, strings.Join(sub.Names(), " "))

	roster, err := book.Open(filepath.Join(cfg.DataDir, "groups.json"))
	if err != nil {
		return fmt.Errorf("read group book: %w", err)
	}
	logs.Info("统计", "共计 %d 个群", len(roster.List()))

	self := book.OpenIdentity(filepath.Join(cfg.DataDir, "bot.json"), cfg.AppID)
	client := qq.New(cfg)

	relay := &Relay{
		client: client, sub: sub, book: roster, self: self,
		credits: book.NewCredits(),
	}

	relay.down = wire.New(wire.Options{
		URL:         cfg.Backend.URL,
		BotID:       cfg.BotID,
		Token:       cfg.Backend.AccessToken,
		Buffer:      cfg.Backend.Buffer,
		Concurrency: cfg.Backend.Concurrency,
	}, relay.Dispatch)

	ready := func() {
		name, id := relay.gateway.Self()
		if err := relay.down.Send(wire.Ready(map[string]any{
			"bot": cfg.BotID, "name": name, "gateway_id": id,
			"openid": self.OpenID(), "version": version,
		})); err != nil {
			logs.Error("启动", "ready 帧发不出去: %v", err)
		}
	}

	relay.gateway = qq.NewGateway(client, sub.Intents, relay.Handle,
		func(up bool, reason string) {
			if up {
				ready()
				return
			}
			if err := relay.down.Send(wire.GatewayState(false, reason)); err != nil {
				logs.Error("网关", "通断状态发不出去: %v", err)
			}
		})

	relay.down.Greet(func() {
		if relay.gateway.Up() {
			ready()
		}
	})

	ctx, stop := signal.NotifyContext(
		context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	delay := time.Duration(cfg.Backend.Reconnect) * time.Second
	go relay.down.Run(ctx, delay)
	go roster.Run(ctx, 30*time.Second)
	go sweep(ctx, relay.credits, time.Minute)

	err = relay.gateway.Run(ctx, delay)
	if err := roster.Flush(); err != nil {
		logs.Error("名册", "落盘失败: %v", err)
	}
	return err
}
