// Package app 装配并运行 robot 网关、后端连接与定时任务。
package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"robot/src/book"
	"robot/src/config"
	"robot/src/logs"
	"robot/src/qq"
	"robot/src/wire"
)

// sweep 按 every 间隔清理 credits，ctx 取消时退出。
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

// Run 按 cfg 启动网关、后端连接和定时任务，在 ctx 取消或网关退出后等待所有任务结束。
func Run(ctx context.Context, cfg *config.Config, version string) error {
	if version == "" {
		version = "dev"
	}
	logs.Info("运行", "服务已启动 (%s)，账号 %s", version, cfg.Auth.BotID)

	sub, err := qq.Subscribe(cfg.Events)
	if err != nil {
		return err
	}
	logs.Debug("运行", "已订阅 %d 个事件", len(sub.Names()))

	store, err := book.Open(
		filepath.Join(cfg.Data.Dir, "data.json"),
		cfg.Auth.AppID,
		time.Duration(cfg.Group.Cache)*time.Hour,
	)
	if err != nil {
		return fmt.Errorf("read data file: %w", err)
	}
	logs.Info("统计", "共计 %d 个群", len(store.List()))

	client := qq.New(cfg)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	relay := &Relay{
		ctx:         runCtx,
		appID:       cfg.Auth.AppID,
		version:     version,
		botMessages: cfg.Author.Bot,
		client:      client,
		sub:         sub,
		book:        store,
		credits:     book.NewCredits(cfg.Group.Admin...),
		inFlight:    map[string]bool{},
		retryAfter:  map[string]time.Time{},
	}

	relay.down = wire.New(wire.Options{
		URL:         cfg.WS.URL,
		BotID:       cfg.Auth.BotID,
		Version:     version,
		Token:       cfg.WS.AccessToken,
		Buffer:      cfg.WS.Queue,
		Concurrency: cfg.WS.Workers,
	}, relay.Dispatch)

	readyFrame := func() *wire.Notice {
		name, id := relay.gateway.Self()
		return wire.Ready(map[string]any{
			"bot":        cfg.Auth.BotID,
			"app_id":     cfg.Auth.AppID,
			"name":       name,
			"gateway_id": id,
			"openid":     store.OpenID(),
			"version":    version,
		})
	}
	relay.onIdentity = func() {
		if !relay.gateway.Up() {
			return
		}
		if err := relay.down.SendLive(readyFrame()); err != nil {
			logs.Error("网关", "就绪通知发送失败: %v", err)
		}
	}

	var wasDown bool
	relay.gateway = qq.NewGateway(
		client,
		sub.Intents,
		relay.Handle,
		func(up bool, reason string) {
			if !up {
				wasDown = true
				if err := relay.down.SendLive(wire.GatewayState(false, reason)); err != nil {
					logs.Error("网关", "通断状态发送失败: %v", err)
				}
				return
			}
			if err := relay.down.SendLive(readyFrame()); err != nil {
				logs.Error("网关", "就绪通知发送失败: %v", err)
			}
			if store.OpenID() == "" {
				if groups := store.List(); len(groups) > 0 {
					group := groups[0].OpenID
					relay.once("state", func() bool { return relay.learn(group) })
				}
			}
			if wasDown {
				wasDown = false
				if err := relay.down.SendLive(wire.GatewayState(true, "")); err != nil {
					logs.Error("网关", "通断状态发送失败: %v", err)
				}
			}
		},
	)

	relay.down.Greet(func() []any {
		if !relay.gateway.Up() {
			return nil
		}
		return []any{readyFrame()}
	})

	delay := time.Duration(cfg.WS.Reconnect) * time.Second
	var jobs sync.WaitGroup
	jobs.Go(func() { relay.down.Run(runCtx, delay) })
	jobs.Go(func() { sweep(runCtx, relay.credits, time.Minute) })

	err = relay.gateway.Run(runCtx, delay)
	cancel()
	jobs.Wait()
	relay.jobs.Wait()

	if errors.Is(err, context.Canceled) {
		err = nil
	}
	return errors.Join(err, store.Flush())
}
