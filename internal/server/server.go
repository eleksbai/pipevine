// Package server 组装挂载点路由并提供数据面 HTTP 服务。
package server

import (
	"context"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/eleksbai/pipevine/internal/admin"
	"github.com/eleksbai/pipevine/internal/apt"
	"github.com/eleksbai/pipevine/internal/cache"
	"github.com/eleksbai/pipevine/internal/config"
	"github.com/eleksbai/pipevine/internal/fetch"
	"github.com/eleksbai/pipevine/internal/httpx"
	"github.com/eleksbai/pipevine/internal/pip"
	"github.com/eleksbai/pipevine/internal/stats"
	"github.com/eleksbai/pipevine/internal/upstream"
)

type route struct {
	path    string
	handler http.Handler
	mount   *config.Mount
	alias   *cache.Alias
}

// Server 持有数据面全部状态。
type Server struct {
	cfg   *config.Config
	store *cache.Store
	dl    *fetch.Downloader
	log   *slog.Logger
	slow  int64 // 访问日志慢阈值：带宽 × 2s

	// routes 是可原子替换的路由表：热重载换新快照，在途请求继续用旧快照。
	routes     atomic.Pointer[[]route]
	routesPath string
	reloadMu   sync.Mutex

	tracker *stats.Tracker
	admin   *admin.Handler
	started time.Time

	ctx    context.Context
	cancel context.CancelFunc
}

// New 按配置装配挂载点。
func New(cfg *config.Config, log *slog.Logger) (*Server, error) {
	store, err := cache.Open(cfg.CacheDir, log)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	tracker := stats.New()
	s := &Server{
		cfg:        cfg,
		store:      store,
		log:        log,
		slow:       cfg.SlowBytes(),
		routesPath: cfg.RoutesPath,
		tracker:    tracker,
		started:    time.Now(),
		ctx:        ctx,
		cancel:     cancel,
	}
	s.dl = fetch.New(ctx, cfg.UpstreamIdleTimeout.Duration(), tracker)
	s.admin = admin.New(s)
	if err := s.applyMounts(cfg.Mounts); err != nil {
		cancel()
		return nil, err
	}
	return s, nil
}

// ReloadRoutes 重新读取 routes.json，校验通过后原子替换路由表。
//
// 不做文件监听：半写入的中间状态容易读到，改为写完后显式调用。
// 校验或构建失败时旧表继续服务，错误原样返回给调用方（SIGHUP / 管理接口）。
func (s *Server) ReloadRoutes() error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	mounts, err := config.LoadRoutes(s.routesPath)
	if err != nil {
		return err
	}
	s.cfg.FillMountDefaults(mounts)
	if err := s.applyMounts(mounts); err != nil {
		return err
	}
	s.log.Info(fmt.Sprintf("routes reloaded: %s (%d mount)", s.routesPath, len(mounts)))
	return nil
}

// applyMounts 用给定挂载点重建路由表；全部构建成功后才原子替换。
func (s *Server) applyMounts(mounts []config.Mount) error {
	n := int64(len(mounts))
	if n == 0 {
		return fmt.Errorf("没有挂载点")
	}

	routes := make([]route, 0, len(mounts))
	for i := range mounts {
		m := &mounts[i]

		// 配额：显式配置优先，否则在挂载点间均分总配额；总配额为 0 表示不限，quota=0 时不做淘汰。
		quota := m.QuotaBytes
		if quota <= 0 {
			quota = s.cfg.CacheTotalBytes / n
		}
		alias, err := s.store.Alias(m.Protocol, m.ID, quota)
		if err != nil {
			return err
		}
		alias.SetQuota(quota) // 热重载后按新配额淘汰
		alias.StartTrimmer(5*time.Minute, s.ctx.Done())
		alias.StartHitFlusher(10*time.Second, s.ctx.Done())

		pool := upstream.New(m.Bases, upstream.Options{
			HeaderTimeout:      s.cfg.UpstreamHeaderTimeout.Duration(),
			Cooldown:           s.cfg.FallbackCooldown.Duration(),
			FallbackOnNotFound: m.FallbackOnNotFound,
			Proxy:              s.cfg.UpstreamProxy,
			Mount:              m.Path,
			Logger:             s.log,
		})

		var h http.Handler
		switch m.Protocol {
		case config.ProtocolPip:
			h = pip.New(m, alias, pool, s.dl, s.tracker, m.MetadataTTL.Duration(), s.slow, s.log)
		case config.ProtocolApt:
			h = apt.New(m, alias, pool, s.dl, s.tracker, m.MetadataTTL.Duration(), s.slow, s.log)
		default:
			return fmt.Errorf("未知协议 %q", m.Protocol)
		}

		routes = append(routes, route{path: m.Path, handler: h, mount: m, alias: alias})
		s.log.Info(fmt.Sprintf("mount %s %s (partition %s, %d upstream, %d MiB)",
			m.Path, m.Protocol, m.ID, len(m.Bases), quota>>20))
	}

	// 长前缀优先，避免 /pip/pypi-extra/ 被 /pip/pypi/ 抢走。
	sort.Slice(routes, func(i, j int) bool { return len(routes[i].path) > len(routes[j].path) })
	s.routes.Store(&routes)
	return nil
}

// Close 取消后台下载与淘汰协程，并把尚未落盘的命中计数刷进 .pvmeta。
func (s *Server) Close() {
	s.cancel()
	s.store.FlushHits()
}

// ServeHTTP 按挂载前缀分发。挂载点内请求的访问日志由各协议处理器输出。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.EscapedPath()

	// 监控后台与两份 AI 文档：不记访问日志，避免轮询淹没包流量日志。
	if p == "/admin" || strings.HasPrefix(p, "/admin/") || p == "/llms.txt" || p == "/capabilities.txt" {
		s.admin.ServeHTTP(w, r)
		return
	}

	if p == "" || p == "/" {
		s.serveLocal(w, r, func(w http.ResponseWriter) { s.landing(w, r) })
		return
	}

	routes := *s.routes.Load()
	for _, rt := range routes {
		if strings.HasPrefix(p, rt.path) {
			rt.handler.ServeHTTP(w, r)
			return
		}
	}

	// 便于人工访问：/pip/pypi 补斜杠后重定向。
	if !strings.HasSuffix(p, "/") {
		for _, rt := range routes {
			if rt.path == p+"/" {
				s.serveLocal(w, r, func(w http.ResponseWriter) {
					http.Redirect(w, r, rt.path, http.StatusMovedPermanently)
				})
				return
			}
		}
	}

	s.serveLocal(w, r, func(w http.ResponseWriter) {
		httpx.Error(w, http.StatusNotFound, "未知挂载点: %s", p)
	})
}

// serveLocal 处理不涉及挂载点的响应（落地页、重定向、404），同样记一行访问日志。
func (s *Server) serveLocal(w http.ResponseWriter, r *http.Request, fn func(http.ResponseWriter)) {
	a := httpx.Begin(s.log, w, r, s.slow, sourceOf(r.URL.EscapedPath()), nil, "")
	defer a.End()
	fn(a.Writer())
}

// sourceOf 按路径首段判定访问日志来源：pip / apt 等协议前缀视为客户端（包管理器），
// 其余（落地页、补斜杠重定向、未知挂载点 404、管理接口）视为浏览器。
func sourceOf(p string) string {
	seg, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	switch seg {
	case config.ProtocolPip, config.ProtocolApt:
		return httpx.SourceClient
	}
	return httpx.SourceBrowser
}

// landing 输出挂载点清单与客户端接入方式。
func (s *Server) landing(w http.ResponseWriter, r *http.Request) {
	host := r.Host
	// --trusted-host 只写主机名：不带端口的条目对同一主机的任意端口生效，换端口不必改客户端命令。
	trustedHost := host
	if h, _, err := net.SplitHostPort(host); err == nil {
		trustedHost = h
	}
	var b strings.Builder
	b.WriteString("<!doctype html><meta charset=\"utf-8\"><title>Pipevine</title>")
	b.WriteString("<h1>Pipevine</h1><p>包缓存服务，可用挂载点：</p><table border=1 cellpadding=6 cellspacing=0>")
	b.WriteString("<tr><th>挂载点</th><th>协议</th><th>上游</th><th>客户端配置</th></tr>")

	routes := append([]route(nil), (*s.routes.Load())...)
	sort.Slice(routes, func(i, j int) bool { return routes[i].path < routes[j].path })
	for _, rt := range routes {
		base := "http://" + host + rt.path
		var usage string
		switch rt.mount.Protocol {
		case config.ProtocolPip:
			usage = "--index-url " + base + " --trusted-host " + trustedHost
		case config.ProtocolApt:
			usage = "deb " + base + " noble main"
		}
		ups := make([]string, 0, len(rt.mount.Bases))
		for _, u := range rt.mount.Bases {
			ups = append(ups, u.String())
		}
		fmt.Fprintf(&b, "<tr><td>%s</td><td>%s</td><td>%s</td><td><code>%s</code></td></tr>",
			html.EscapeString(rt.path), html.EscapeString(rt.mount.Protocol),
			html.EscapeString(strings.Join(ups, "<br>")), html.EscapeString(usage))
	}
	b.WriteString("</table>")
	b.WriteString("<p><a href=\"/admin/\">监控后台</a> · <a href=\"/llms.txt\">llms.txt</a> · <a href=\"/capabilities.txt\">capabilities.txt</a></p>")

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write([]byte(b.String()))
}

// Store 暴露缓存根（后续管理后台与诊断复用）。
func (s *Server) Store() *cache.Store { return s.store }

// Info 实现 admin.Source。
func (s *Server) Info() admin.Info {
	return admin.Info{
		Listen:          s.cfg.Listen,
		CacheDir:        s.store.Root(),
		CacheTotalBytes: s.cfg.CacheTotalBytes,
		Bandwidth:       s.cfg.Bandwidth,
		StartedAt:       s.started,
	}
}

// Mounts 实现 admin.Source：按当前路由快照给出挂载点与缓存区。
func (s *Server) Mounts() []admin.Mount {
	routes := *s.routes.Load()
	mounts := make([]admin.Mount, 0, len(routes))
	for _, rt := range routes {
		m := rt.mount
		bases := make([]string, 0, len(m.Bases))
		for _, u := range m.Bases {
			bases = append(bases, u.String())
		}
		am := admin.Mount{
			Path:               m.Path,
			Protocol:           m.Protocol,
			ID:                 m.ID,
			Bases:              bases,
			MetadataTTL:        m.MetadataTTL.Duration(),
			StaleOnError:       m.StaleOnError,
			FallbackOnNotFound: m.FallbackOnNotFound,
			Alias:              rt.alias,
		}
		if rt.alias != nil {
			am.Dir = rt.alias.Dir()
			am.QuotaBytes = rt.alias.Quota()
		}
		mounts = append(mounts, am)
	}
	return mounts
}

// Tracker 实现 admin.Source。
func (s *Server) Tracker() *stats.Tracker { return s.tracker }

// Log 实现 admin.Source。
func (s *Server) Log() *slog.Logger { return s.log }
