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
	"net"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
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
	log.Info("上游代理 " + cfg.ProxyDisplay())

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

	// 先绑定再打印地址：端口被占时直接失败，打印出来的地址一定是真实在监听的。
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	log.Info(fmt.Sprintf("listening on %s (cache %s)", cfg.Listen, cfg.CacheDir))
	for _, u := range networkURLs(ln.Addr()) {
		log.Info("Network " + u)
	}

	errCh := make(chan error, 1)
	go func() {
		if lerr := httpSrv.Serve(ln); lerr != nil && !errors.Is(lerr, http.ErrServerClosed) {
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

// networkURLs 给出监听地址对应的客户端可访问地址。
//
// 监听通配地址（:6181、0.0.0.0:6181、[::]:6181）时展开为本机各网卡的
// IPv4 地址；监听具体地址时只给这一个。
func networkURLs(addr net.Addr) []string {
	tcp, ok := addr.(*net.TCPAddr)
	if !ok {
		return nil
	}
	port := strconv.Itoa(tcp.Port)
	if !tcp.IP.IsUnspecified() {
		return []string{"http://" + net.JoinHostPort(tcp.IP.String(), port)}
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	urls := make([]string, 0, len(ifaces))
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagLoopback != 0 || virtualIface(ifi.Name) {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			return nil
		}
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip4 := ipnet.IP.To4()
			if ip4 == nil || ip4.IsLoopback() || ip4.IsLinkLocalUnicast() {
				continue
			}
			urls = append(urls, "http://"+net.JoinHostPort(ip4.String(), port))
		}
	}
	sort.Strings(urls)
	return urls
}

// virtualIface 判断是否为容器 / 虚拟机的网桥与隧道接口。
//
// 这些地址（172.17.0.1 之类）其它机器连不上，列出来只会淹没真正的局域网地址。
func virtualIface(name string) bool {
	for _, prefix := range []string{"docker", "br-", "veth", "virbr", "cni", "flannel", "tun", "tap"} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// dumpConfig 输出解析后的挂载点，便于改配置后干跑校验。
func dumpConfig(cfg *config.Config) {
	fmt.Printf("listen: %s\n", cfg.Listen)
	fmt.Printf("routes: %s\n", cfg.RoutesPath)
	fmt.Printf("cache_dir: %s\n", cfg.CacheDir)
	if cfg.CacheTotalBytes > 0 {
		fmt.Printf("cache_total: %d MiB\n", cfg.CacheTotalBytes>>20)
	} else {
		fmt.Printf("cache_total: 不限（不做配额淘汰）\n")
	}
	fmt.Printf("metadata_ttl: %s\n", cfg.MetadataTTL.Duration())
	fmt.Printf("fallback_cooldown: %s\n", cfg.FallbackCooldown.Duration())
	fmt.Printf("upstream_header_timeout: %s\n", cfg.UpstreamHeaderTimeout.Duration())
	fmt.Printf("upstream_idle_timeout: %s\n", cfg.UpstreamIdleTimeout.Duration())
	fmt.Printf("bandwidth: %dKB/s (slow threshold %dKB)\n", cfg.Bandwidth>>10, cfg.SlowBytes()>>10)
	fmt.Printf("upstream_proxy: %s\n", cfg.ProxyDisplay())
	fmt.Printf("mounts: %d\n", len(cfg.Mounts))
	for i := range cfg.Mounts {
		m := &cfg.Mounts[i]
		fmt.Printf("  - %s  %-4s  %-22s quota=%d MiB  ttl=%s  stale=%t  fallback=%t\n",
			m.Path, m.Protocol, m.ID, cfg.Quota(m)>>20, m.MetadataTTL.Duration(), m.StaleOnError, m.FallbackOnNotFound)
		for _, u := range m.Bases {
			fmt.Printf("      upstream: %s\n", u)
		}
	}
}
