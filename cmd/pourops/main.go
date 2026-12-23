package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"pourops/internal/app"
	"pourops/internal/auth"
	"pourops/internal/catalog"
	"pourops/internal/event"
	"pourops/internal/lookup"
	"pourops/internal/platform"
	"pourops/internal/screen"
	"pourops/internal/settings"
	"pourops/migrations"
)

func main() {
	dsn := platform.Env("DATABASE_URL", "postgres://localhost:5432/bar?sslmode=disable")
	addr := platform.Env("ADDR", ":8080")
	brand := platform.Env("BRAND", "PourOps")
	posterDir := platform.Env("POSTER_DIR", "posters")
	secret := []byte(platform.Env("SESSION_SECRET", platform.RandomHex(32)))
	if platform.Env("SESSION_SECRET", "") != "" && len(secret) < 32 {
		log.Fatalf("SESSION_SECRET 长度至少需要 32 字节")
	}
	jiuheBaseURL := lookup.DefaultJiuheBaseURL
	if envBase, ok := os.LookupEnv("JIUHE_API_BASE"); ok {
		jiuheBaseURL = envBase
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		log.Fatalf("解析数据库连接配置失败: %v", err)
	}
	poolCfg.MaxConns = int32(max(16, runtime.NumCPU()*4))
	poolCfg.MinConns = 2
	poolCfg.MaxConnLifetime = 30 * time.Minute
	poolCfg.MaxConnIdleTime = 5 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		log.Fatalf("连接数据库失败: %v", err)
	}
	defer pool.Close()

	if err := platform.Migrate(ctx, pool, migrations.FS); err != nil {
		log.Fatalf("迁移失败: %v", err)
	}
	if err := auth.SeedBoss(ctx, pool); err != nil {
		log.Fatalf("初始化 BOSS 账号失败: %v", err)
	}
	if err := auth.ValidateTwoFactorStartup(ctx, pool); err != nil {
		log.Fatalf("两步验证配置校验失败: %v", err)
	}

	settingsStore := settings.NewSettingsStore(pool, brand)
	if err := settingsStore.Refresh(ctx); err != nil {
		log.Fatalf("加载系统设置失败: %v", err)
	}

	bus := event.NewEventBus()
	webhooks := event.NewWebhookDispatcher(settingsStore, nil)
	webhooks.Attach(bus)
	screenHub := screen.NewHub(bus)

	posterStore, err := catalog.NewPosterStore(posterDir)
	if err != nil {
		log.Fatalf("初始化酒标存储失败: %v", err)
	}

	assets, err := app.NewAssets()
	if err != nil {
		log.Fatalf("构建静态资源清单失败: %v", err)
	}
	renderer := app.NewRenderer(assets, settingsStore.Brand)

	handler := app.NewHandler(app.Deps{
		Pool:         pool,
		Settings:     settingsStore,
		Bus:          bus,
		Webhooks:     webhooks,
		ScreenHub:    screenHub,
		Assets:       assets,
		Renderer:     renderer,
		Posters:      posterStore,
		Secret:       secret,
		JiuheBaseURL: jiuheBaseURL,
	})

	startupCtx, startupCancel := context.WithCancel(ctx)
	defer startupCancel()
	var startupWG sync.WaitGroup
	startupWG.Add(1)
	go func() {
		defer startupWG.Done()
		locCtx, cancel := context.WithTimeout(startupCtx, 2*time.Minute)
		defer cancel()
		if n := catalog.LocalizeAllPosters(locCtx, pool, posterStore); n > 0 {
			log.Printf("已将 %d 个远程酒标本地化保存到 %s", n, posterStore.Dir())
		}
	}()

	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	srv.RegisterOnShutdown(screenHub.Close)
	go func() {
		log.Printf("监听 %s（后台 /admin，点餐 /pos，电视酒单 /screen/）", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	<-ctx.Done()
	stop()

	httpCtx, httpCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer httpCancel()
	if err := srv.Shutdown(httpCtx); err != nil {
		log.Printf("HTTP 服务关闭异常: %v", err)
	}
	busCtx, busCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer busCancel()
	if err := bus.Close(busCtx); err != nil {
		log.Printf("事件总线队列排空异常: %v", err)
	}
	// 先取消并等待启动期的远程酒标批量本地化退出，再关闭 posterStore，避免在途写盘与 Close 倒挂。
	startupCancel()
	waitDone := make(chan struct{})
	go func() {
		startupWG.Wait()
		close(waitDone)
	}()
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		log.Printf("等待启动酒标本地化任务退出超时")
	}
	posterCtx, posterCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer posterCancel()
	if err := posterStore.Close(posterCtx); err != nil {
		log.Printf("酒标存储关闭异常: %v", err)
	}
}
