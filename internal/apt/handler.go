// Package apt 实现 apt 仓库文件的缓存代理。
//
// 一个上游仓库一个挂载点，sources.list 的 URI 即挂载前缀：
//
//	deb http://127.0.0.1:6181/apt/ubuntu/ noble main
//
// 完整性由上游 GPG 签名保证（InRelease/Release → Packages 哈希链），
// 中间缓存只做字节透传，不破坏安全模型。
package apt

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/eleksbai/pipevine/internal/cache"
	"github.com/eleksbai/pipevine/internal/config"
	"github.com/eleksbai/pipevine/internal/fetch"
	"github.com/eleksbai/pipevine/internal/httpx"
	"github.com/eleksbai/pipevine/internal/stats"
	"github.com/eleksbai/pipevine/internal/upstream"
)

// Handler 服务一个 apt 挂载点。
type Handler struct {
	mount *config.Mount
	alias *cache.Alias
	pool  *upstream.Pool
	dl    *fetch.Downloader
	tr    *stats.Tracker
	ttl   time.Duration
	slow  int64 // 访问日志的慢阈值：命中超过它才多打一行 REQ
	log   *slog.Logger
}

// New 创建 apt 挂载点处理器。
func New(m *config.Mount, a *cache.Alias, pool *upstream.Pool, dl *fetch.Downloader, tr *stats.Tracker, ttl time.Duration, slowBytes int64, log *slog.Logger) *Handler {
	return &Handler{mount: m, alias: a, pool: pool, dl: dl, tr: tr, ttl: ttl, slow: slowBytes, log: log}
}

// ServeHTTP 实现 http.Handler。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a := httpx.Begin(h.log, w, r, h.slow, httpx.SourceClient, h.tr, h.mount.Path)
	defer a.End()
	w = a.Writer()

	switch r.Method {
	case http.MethodGet, http.MethodHead:
	default:
		w.Header().Set("Allow", "GET, HEAD")
		httpx.Error(w, http.StatusMethodNotAllowed, "GET / HEAD only")
		return
	}

	rel := strings.TrimPrefix(r.URL.EscapedPath(), h.mount.Path)
	if rel == "" {
		httpx.Error(w, http.StatusNotFound, "mount root serves no index: %s", h.mount.Path)
		return
	}
	if err := cache.ValidKey(rel); err != nil {
		httpx.Error(w, http.StatusBadRequest, "illegal path: %v", err)
		return
	}
	a.Key(rel)

	mutable := !immutable(rel)

	f, meta, err := h.alias.Open(rel)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "cache read failed: %v", err)
		return
	}
	if f != nil {
		if !mutable || meta.Fresh(h.ttl) {
			defer f.Close()
			h.alias.Touch(rel, meta)
			a.Hit(meta.Upstream, meta.Size)
			w.Header().Set("X-Pipevine-Cache", "hit")
			h.serveCached(w, r, rel, f, meta)
			return
		}
		h.revalidate(w, r, rel, f, meta, a)
		return
	}

	h.miss(w, r, rel, mutable, a)
}

// revalidate 对过期的可变对象做条件回源。
func (h *Handler) revalidate(w http.ResponseWriter, r *http.Request, rel string, f *os.File, meta *cache.Meta, a *httpx.Access) {
	hdr := http.Header{}
	if meta.ETag != "" {
		hdr.Set("If-None-Match", meta.ETag)
	}
	if meta.LastModified != "" {
		hdr.Set("If-Modified-Since", meta.LastModified)
	}

	a.Revalidate(h.upstreamHint())
	d, err := h.dl.Fetch(r.Context(), h.alias, fetch.Request{
		Key:     rel,
		Mutable: true,
		Mount:   h.mount.Path,
		Client:  a.Client(),
		Agent:   a.Agent(),
		URI:     a.RequestURI(),
		Label:   rel,
		OnJoin:  a.Waiting,
		Source: func(ctx context.Context) (*http.Response, string, error) {
			res, ferr := h.pool.Do(ctx, http.MethodGet, hdr, rel, func(base *url.URL) (string, error) {
				return upstream.Join(base, rel), nil
			})
			if ferr != nil {
				return nil, "", ferr
			}
			return res.Resp, res.Upstream, nil
		},
	})
	if err != nil {
		var se *fetch.StatusError
		if errors.As(err, &se) {
			switch se.Code {
			case http.StatusNotModified:
				// 上游确认未变：刷新 TTL 后继续用本地副本。
				meta.FetchedAt = time.Now()
				meta.Mutable = true
				_ = h.alias.SaveMeta(rel, meta)
				defer f.Close()
				h.alias.Touch(rel, meta)
				a.Hit(meta.Upstream, meta.Size)
				a.UpstreamResponse(se.Code)
				w.Header().Set("X-Pipevine-Cache", "hit")
				h.serveCached(w, r, rel, f, meta)
				return
			case http.StatusNotFound, http.StatusGone:
				f.Close()
				h.alias.Delete(rel)
				a.UpstreamResponse(se.Code)
				httpx.Error(w, se.Code, "gone upstream: %s", rel)
				return
			}
			a.UpstreamResponse(se.Code)
		}
		h.log.Warn("apt fetch failed, serving stale copy", "mount", h.mount.ID, "path", rel, "err", err)
		defer f.Close()
		h.alias.Touch(rel, meta)
		if se == nil {
			// 状态码已知时保留具体的上游状态，而不是只写 failed。
			a.Fail(err)
		}
		a.SetSource(meta.Upstream)
		a.Stale()
		w.Header().Set("X-Pipevine-Cache", "stale")
		h.serveCached(w, r, rel, f, meta)
		return
	}
	f.Close()
	defer d.Release()

	a.SetSource(d.Meta().Upstream)
	a.UpstreamResponse(http.StatusOK)
	w.Header().Set("X-Pipevine-Cache", "miss")
	if length := d.ContentLength(); length >= 0 {
		a.Total(length)
	}
	h.sendDownload(w, d, a)
	a.UpstreamBytes(d.Meta().Size)
}

// miss 处理未命中：带条件/Range 的请求直接透传，其余走「边下边发」并落盘。
func (h *Handler) miss(w http.ResponseWriter, r *http.Request, rel string, mutable bool, a *httpx.Access) {
	if r.Method == http.MethodHead || hasConditional(r) || r.Header.Get("Range") != "" {
		h.passthrough(w, r, rel, a)
		return
	}

	a.Upstream(h.upstreamHint())
	d, err := h.dl.Fetch(r.Context(), h.alias, fetch.Request{
		Key:     rel,
		Mutable: mutable,
		Mount:   h.mount.Path,
		Client:  a.Client(),
		Agent:   a.Agent(),
		URI:     a.RequestURI(),
		Label:   rel,
		OnJoin:  a.Waiting,
		Source: func(ctx context.Context) (*http.Response, string, error) {
			res, ferr := h.pool.Do(ctx, http.MethodGet, nil, rel, func(base *url.URL) (string, error) {
				return upstream.Join(base, rel), nil
			})
			if ferr != nil {
				return nil, "", ferr
			}
			return res.Resp, res.Upstream, nil
		},
	})
	if err != nil {
		var se *fetch.StatusError
		if errors.As(err, &se) {
			a.UpstreamResponse(se.Code)
			httpx.Error(w, se.Code, "upstream returned %d: %s", se.Code, rel)
			return
		}
		a.Fail(err)
		httpx.Error(w, http.StatusBadGateway, "upstream request failed: %v", err)
		return
	}
	defer d.Release()

	a.SetSource(d.Meta().Upstream)
	a.UpstreamResponse(http.StatusOK)
	w.Header().Set("X-Pipevine-Cache", "miss")
	if length := d.ContentLength(); length >= 0 {
		a.Total(length)
	}
	h.sendDownload(w, d, a)
	a.UpstreamBytes(d.Meta().Size)
}

// upstreamHint 返回挂载点的主上游，用作访问日志里预计的源站。
func (h *Handler) upstreamHint() string {
	if len(h.mount.Bases) > 0 {
		return h.mount.Bases[0].String()
	}
	return ""
}

// sendDownload 把下载通道的数据边到达边写给客户端。
// 正文读到一半失败时掐断连接：已经按 200 发出去的头不能盖住「这份文件只有一半」。
func (h *Handler) sendDownload(w http.ResponseWriter, d *fetch.Download, a *httpx.Access) {
	ctype := d.ContentType()
	if ctype == "" {
		ctype = contentTypeByPath(d.Key())
	}
	if ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}
	if length := d.ContentLength(); length >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	}
	if err := d.CopyTo(w, func() { httpx.Flush(w) }); err != nil {
		h.log.Warn("apt stream interrupted", "mount", h.mount.ID, "err", err)
		a.Fail(err)
		httpx.Abort()
	}
}

// serveCached 用 http.ServeContent 提供 Range / If-Modified-Since / 304。
func (h *Handler) serveCached(w http.ResponseWriter, r *http.Request, rel string, f *os.File, meta *cache.Meta) {
	modTime := time.Now()
	if meta.LastModified != "" {
		if t, err := http.ParseTime(meta.LastModified); err == nil {
			modTime = t
		}
	}
	if meta.ETag != "" {
		w.Header().Set("ETag", meta.ETag)
	}
	if ct := meta.ContentType; ct != "" {
		w.Header().Set("Content-Type", ct)
	} else if ct := contentTypeByPath(rel); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	http.ServeContent(w, r, path.Base(rel), modTime, f)
}

// passthrough 直接转发上游响应，不落盘（HEAD / 条件请求 / Range 续传）。
func (h *Handler) passthrough(w http.ResponseWriter, r *http.Request, rel string, a *httpx.Access) {
	hdr := http.Header{}
	for _, name := range []string{"Range", "If-Range", "If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since"} {
		if v := r.Header.Get(name); v != "" {
			hdr.Set(name, v)
		}
	}

	a.Bypass()
	a.Upstream(h.upstreamHint())
	res, err := h.pool.Do(r.Context(), r.Method, hdr, rel, func(base *url.URL) (string, error) {
		return upstream.Join(base, rel), nil
	})
	if err != nil {
		a.Fail(err)
		httpx.Error(w, http.StatusBadGateway, "upstream request failed: %v", err)
		return
	}
	resp := res.Resp
	defer resp.Body.Close()
	a.SetSource(res.Upstream)
	a.UpstreamResponse(resp.StatusCode)
	if resp.ContentLength >= 0 {
		a.Total(resp.ContentLength)
	}

	for _, name := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if v := resp.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	w.Header().Set("X-Pipevine-Cache", "bypass")
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return
	}

	buf := make([]byte, 32<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			httpx.Flush(w)
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				h.log.Warn("apt passthrough interrupted", "mount", h.mount.ID, "path", rel, "err", rerr)
				a.Fail(rerr)
				httpx.Abort()
			}
			return
		}
	}
}

func hasConditional(r *http.Request) bool {
	for _, name := range []string{"If-None-Match", "If-Modified-Since", "If-Match", "If-Unmodified-Since", "If-Range"} {
		if r.Header.Get(name) != "" {
			return true
		}
	}
	return false
}

// immutable 判断对象是否内容不可变（可长期缓存）。
//
// by-hash 目录是按内容寻址的固定 URL；包文件（.deb 等)按版本不可变。
// InRelease / Release / Packages / Sources 会随仓库更新而变，走短 TTL。
func immutable(rel string) bool {
	if strings.Contains(rel, "/by-hash/") {
		return true
	}
	switch {
	case strings.HasSuffix(rel, ".deb"), strings.HasSuffix(rel, ".udeb"):
		return true
	case strings.HasSuffix(rel, ".dsc"), strings.HasSuffix(rel, ".tar.gz"),
		strings.HasSuffix(rel, ".tar.xz"), strings.HasSuffix(rel, ".tar.bz2"),
		strings.HasSuffix(rel, ".tar.zst"):
		return true
	case strings.HasSuffix(rel, ".diff.gz"), strings.HasSuffix(rel, ".debian.tar.xz"):
		return true
	}
	return false
}

func contentTypeByPath(rel string) string {
	switch filepath.Ext(rel) {
	case ".gz":
		return "application/gzip"
	case ".xz":
		return "application/x-xz"
	case ".bz2":
		return "application/x-bzip2"
	case ".zst":
		return "application/zstd"
	case ".deb", ".udeb":
		return "application/vnd.debian.binary-package"
	case ".asc", ".gpg":
		return "text/plain; charset=utf-8"
	}
	return ""
}
