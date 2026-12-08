// Command pipevine 是内网包缓存服务的数据面进程。
//
// 单进程、单二进制，按配置挂载 pip / apt 上游（npm / go / docker 待实现）。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/eleksbai/pipevine/internal/config"
	"github.com/eleksbai/pipevine/internal/logging"
	"github.com/eleksbai/pipevine/internal/server"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "pipevine:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		configPath = flag.String("config", "config.yaml", "配置文件路径（只含运行参数）")
		routesPath = flag.String("routes", "", "路由文件路径，覆盖 PIPEVINE_ROUTES 与 ./routes.json")
		listen     = flag.String("listen", "", "监听地址，覆盖配置里的 listen")
		cacheDir   = flag.String("cache-dir", "", "缓存根目录，覆盖配置里的 cache_dir")
		dump       = flag.Bool("dump", false, "只打印解析后的配置并退出（不监听、不落盘）")
		logLevel   = flag.String("log-level", "info", "日志级别：debug / info / warn / error")
	)
	flag.Parse()

	level := slog.LevelInfo
	switch *logLevel {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}
	log := logging.New(os.Stdout, level)

	cfg, err := config.Load(*configPath, *routesPath)
	if err != nil {
		return err
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *cacheDir != "" {
		cfg.CacheDir = *cacheDir
	}

	if *dump {
		dumpConfig(cfg)
		return nil
	}

	log.Info(fmt.Sprintf("下行带宽 %dKB/s 慢阈值 %dKB", cfg.Bandwidth>>10, cfg.SlowBytes()>>10))

	srv, err := server.New(cfg, log)
	if err != nil {
		return err
	}
	defer srv.Close()

	// SIGHUP 热重载 routes.json：校验失败保留旧表，只打 warn。
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	go func() {
		for range hup {
			if err := srv.ReloadRoutes(); err != nil {
				log.Warn("reload routes failed, keeping current table", "err", err)
			}
		}
	}()

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv,
		ReadHeaderTimeout: 15 * time.Second,
		IdleTimeout:       120 * time.Second,
		// 不设 WriteTimeout：大文件按客户端速度流式发送，不应被写超时掐断。
		ErrorLog: slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		log.Info(fmt.Sprintf("listening on %s (cache %s)", cfg.Listen, cfg.CacheDir))
		if lerr := httpSrv.ListenAndServe(); lerr != nil && !errors.Is(lerr, http.ErrServerClosed) {
			errCh <- lerr
			return
		}
		errCh <- nil
	}()

	select {
	case lerr := <-errCh:
		return lerr
	case <-ctx.Done():
		log.Info("shutting down")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		log.Warn("shutdown timed out, forcing exit", "err", err)
	}
	<-errCh
	log.Info("stopped")
	return nil
}

// dumpConfig 输出解析后的挂载点，便于改配置后干跑校验。
func dumpConfig(cfg *config.Config) {
	fmt.Printf("listen: %s\n", cfg.Listen)
	fmt.Printf("routes: %s\n", cfg.RoutesPath)
	fmt.Printf("cache_dir: %s\n", cfg.CacheDir)
	fmt.Printf("cache_total: %d MiB\n", cfg.CacheTotalBytes>>20)
	fmt.Printf("metadata_ttl: %s\n", cfg.MetadataTTL.Duration())
	fmt.Printf("fallback_cooldown: %s\n", cfg.FallbackCooldown.Duration())
	fmt.Printf("upstream_header_timeout: %s\n", cfg.UpstreamHeaderTimeout.Duration())
	fmt.Printf("upstream_idle_timeout: %s\n", cfg.UpstreamIdleTimeout.Duration())
	fmt.Printf("bandwidth: %dKB/s (slow threshold %dKB)\n", cfg.Bandwidth>>10, cfg.SlowBytes()>>10)
	fmt.Printf("mounts: %d\n", len(cfg.Mounts))
	for i := range cfg.Mounts {
		m := &cfg.Mounts[i]
		fmt.Printf("  - %s  %-4s  %-22s quota=%d MiB  ttl=%s  stale=%t\n",
			m.Path, m.Protocol, m.ID, cfg.Quota(m)>>20, m.MetadataTTL.Duration(), m.StaleOnError)
		for _, u := range m.Bases {
			fmt.Printf("      upstream: %s\n", u)
		}
	}
}
