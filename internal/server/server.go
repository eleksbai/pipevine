// Package server 组装挂载点路由并提供数据面 HTTP 服务。
package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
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
	routes   atomic.Pointer[[]route]
	cfgPath  string
	reloadMu sync.Mutex

	// loaded 是最后一次成功生效的配置（原始字节），status 是它的监控视图。
	loaded atomic.Pointer[loadedConfig]
	status atomic.Pointer[configStatus]

	tracker *stats.Tracker
	admin   *admin.Handler
	started time.Time

	ctx    context.Context
	cancel context.CancelFunc
}

// New 按运行参数与 config.json 的解析结果装配数据面。
//
// 挂载点与回源代理都来自 f：它是可热更新那份配置文件的内容，会随热重载替换，
// 不存在 Config 里（Config 是启动即冻结的运行参数）。
func New(cfg *config.Config, f *config.File, log *slog.Logger) (*Server, error) {
	store, err := cache.Open(cfg.CacheDir, log)
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	tracker := stats.New()
	s := &Server{
		cfg:     cfg,
		store:   store,
		log:     log,
		slow:    cfg.SlowBytes(),
		cfgPath: cfg.ConfigPath,
		tracker: tracker,
		started: time.Now(),
		ctx:     ctx,
		cancel:  cancel,
	}
	s.status.Store(&configStatus{path: cfg.ConfigPath, proxy: config.ProxyDisplay(f.Proxy)})
	s.dl = fetch.New(ctx, cfg.UpstreamIdleTimeout.Duration(), tracker)
	s.admin = admin.New(s)
	if err := s.applyMounts(f.Mounts, f.Proxy); err != nil {
		cancel()
		return nil, err
	}
	s.markLoaded(cfg.ConfigRaw, s.started, config.ProxyDisplay(f.Proxy))
	return s, nil
}

// applyMounts 用给定挂载点与回源代理重建路由表；全部构建成功后才原子替换。
func (s *Server) applyMounts(mounts []config.Mount, proxy *url.URL) error {
	if len(mounts) == 0 {
		return fmt.Errorf("no mount")
	}

	routes := make([]route, 0, len(mounts))
	for i := range mounts {
		m := &mounts[i]

		// 配额：显式配置优先，否则在挂载点间均分总配额；总配额为 0 表示不限，quota=0 时不做淘汰。
		quota := s.cfg.Quota(m, len(mounts))
		alias, err := s.store.Alias(m.Protocol, m.ID, quota)
		if err != nil {
			return err
		}
		alias.SetQuota(quota) // 热重载后按新配额淘汰
		alias.StartTrimmer(5*time.Minute, s.ctx.Done())

		pool := upstream.New(m.Bases, upstream.Options{
			HeaderTimeout:      s.cfg.UpstreamHeaderTimeout.Duration(),
			Cooldown:           s.cfg.FallbackCooldown.Duration(),
			FallbackOnNotFound: m.FallbackOnNotFound,
			Proxy:              proxy,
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
			return fmt.Errorf("unknown protocol %q", m.Protocol)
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

// Close 取消后台下载与淘汰协程。
func (s *Server) Close() {
	s.cancel()
}

// ServeHTTP 按挂载前缀分发。根路径直接给监控后台；挂载点内请求的访问日志由各协议处理器输出。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.EscapedPath()

	// 监控后台直接占首页（/ 与 /admin/ 同页），连带两份 AI 文档：
	// 不记访问日志，避免轮询淹没包流量日志。
	if p == "" || p == "/" || p == "/admin" || strings.HasPrefix(p, "/admin/") ||
		p == "/llms.txt" || p == "/capabilities.txt" {
		s.admin.ServeHTTP(w, r)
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
		httpx.Error(w, http.StatusNotFound, "unknown mount: %s", p)
	})
}

// serveLocal 处理不涉及挂载点的响应（补斜杠重定向、未知挂载点 404），同样记一行访问日志。
func (s *Server) serveLocal(w http.ResponseWriter, r *http.Request, fn func(http.ResponseWriter)) {
	a := httpx.Begin(s.log, w, r, s.slow, sourceOf(r.URL.EscapedPath()), nil, "")
	defer a.End()
	fn(a.Writer())
}

// sourceOf 按路径首段判定访问日志来源：pip / apt 等协议前缀视为客户端（包管理器），
// 其余（补斜杠重定向、未知挂载点 404）视为浏览器；监控页与管理接口在此之前已分流，不记日志。
func sourceOf(p string) string {
	seg, _, _ := strings.Cut(strings.TrimPrefix(p, "/"), "/")
	switch seg {
	case config.ProtocolPip, config.ProtocolApt:
		return httpx.SourceClient
	}
	return httpx.SourceBrowser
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
		Config:          s.ConfigState(),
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
