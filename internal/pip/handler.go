// Package pip 实现 PEP 503 简单索引的缓存代理。
//
// 路由（挂载前缀已由上层剥离）：
//
//	<挂载>/                 根索引
//	<挂载>/<项目>/          项目索引页（重写链接后返回）
//	<挂载>/<文件路径>       文件下载（只允许命中索引页登记过的映射）
package pip

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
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

// Handler 服务一个 pip 挂载点。
type Handler struct {
	mount *config.Mount
	alias *cache.Alias
	pool  *upstream.Pool
	dl    *fetch.Downloader
	reg   *Registry
	tr    *stats.Tracker
	ttl   time.Duration
	slow  int64 // 访问日志的慢阈值：命中超过它才多打一行 REQ
	log   *slog.Logger
}

// New 创建 pip 挂载点处理器。
func New(m *config.Mount, a *cache.Alias, pool *upstream.Pool, dl *fetch.Downloader, tr *stats.Tracker, ttl time.Duration, slowBytes int64, log *slog.Logger) *Handler {
	return &Handler{
		mount: m,
		alias: a,
		pool:  pool,
		dl:    dl,
		reg:   NewRegistry(a, log),
		tr:    tr,
		ttl:   ttl,
		slow:  slowBytes,
		log:   log,
	}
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
	a.Label(Label(rel))
	if rel == "" || strings.HasSuffix(rel, "/") {
		h.serveIndex(w, r, rel, a)
		return
	}
	h.serveFile(w, r, rel, a)
}

// indexKey 把索引页路径映射为缓存键。
func indexKey(rel string) string { return "_index/" + rel + "index.html" }

func (h *Handler) serveIndex(w http.ResponseWriter, r *http.Request, rel string, a *httpx.Access) {
	key := indexKey(rel)
	a.Key(key)

	f, meta, err := h.alias.Open(key)
	if err != nil {
		httpx.Error(w, http.StatusInternalServerError, "cache read failed: %v", err)
		return
	}
	if f != nil {
		defer f.Close()
	}

	if f != nil && meta.Fresh(h.ttl) {
		h.alias.Touch(key, meta)
		base := h.mountBase(meta.Upstream)
		a.Hit(meta.Upstream, meta.Size)
		w.Header().Set("X-Pipevine-Cache", "hit")
		h.streamRewritten(w, a, f, base, rel, nil)
		return
	}

	if r.Method == http.MethodHead {
		h.proxyHead(w, r, rel, a)
		return
	}

	hdr := http.Header{}
	hdr.Set("Accept", "text/html")
	if f != nil {
		if meta.ETag != "" {
			hdr.Set("If-None-Match", meta.ETag)
		}
		if meta.LastModified != "" {
			hdr.Set("If-Modified-Since", meta.LastModified)
		}
	}

	a.Revalidate(h.upstreamHint())
	d, err := h.dl.Fetch(r.Context(), h.alias, fetch.Request{
		Key:     key,
		Mutable: true,
		Mount:   h.mount.Path,
		Client:  a.Client(),
		Agent:   a.Agent(),
		URI:     a.RequestURI(),
		Label:   Label(rel),
		OnJoin:  a.Waiting,
		Source: func(ctx context.Context) (*http.Response, string, error) {
			res, ferr := h.pool.Do(ctx, http.MethodGet, hdr, Label(rel), func(base *url.URL) (string, error) {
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
			if se.Code == http.StatusNotModified && f != nil {
				// 上游确认未变：只刷新 TTL，继续用本地副本。
				meta.FetchedAt = time.Now()
				meta.Mutable = true
				_ = h.alias.SaveMeta(key, meta)
				a.Hit(meta.Upstream, meta.Size)
				a.UpstreamResponse(se.Code)
				w.Header().Set("X-Pipevine-Cache", "hit")
				h.streamRewritten(w, a, f, h.mountBase(meta.Upstream), rel, nil)
				return
			}
			a.UpstreamResponse(se.Code)
			if se.Code == http.StatusNotFound || se.Code == http.StatusGone {
				httpx.Error(w, se.Code, "upstream has no such index page: %s", rel)
				return
			}
			httpx.Error(w, http.StatusBadGateway, "upstream returned %d: %s", se.Code, rel)
			return
		}
		if f != nil {
			// 回源失败时退化为过期副本，弱网下比空等更有用。
			h.log.Warn("index fetch failed, serving stale copy", "mount", h.mount.ID, "path", rel, "err", err)
			a.Fail(err)
			a.SetSource(meta.Upstream)
			a.Stale()
			w.Header().Set("X-Pipevine-Cache", "stale")
			h.streamRewritten(w, a, f, h.mountBase(meta.Upstream), rel, nil)
			return
		}
		a.Fail(err)
		httpx.Error(w, http.StatusBadGateway, "upstream request failed: %v", err)
		return
	}
	defer d.Release()

	base := h.mountBase(d.Meta().Upstream)
	entries := map[string]string{}
	a.SetSource(d.Meta().Upstream)
	a.UpstreamResponse(http.StatusOK)
	w.Header().Set("X-Pipevine-Cache", "miss")
	h.streamRewritten(w, a, d.Reader(), base, rel, entries)
	a.UpstreamBytes(d.Meta().Size)

	if len(entries) > 0 {
		if serr := h.reg.Save(key, entries); serr != nil {
			h.log.Warn("save filename map failed", "mount", h.mount.ID, "path", rel, "err", serr)
		}
	}
}

// mountBase 返回该对象所属上游的挂载 base（带末尾 /）。
// 缓存元数据记录的是实际命中的上游，重启后也能从同一上游取文件。
func (h *Handler) mountBase(upstreamBase string) *url.URL {
	if u, err := url.Parse(upstreamBase); err == nil && u.Host != "" {
		if !strings.HasSuffix(u.Path, "/") {
			u.Path += "/"
		}
		return u
	}
	if len(h.mount.Bases) > 0 {
		return h.mount.Bases[0]
	}
	return &url.URL{}
}

// indexURL 由挂载 base 与挂载点内相对路径拼出索引页的绝对 URL。
func indexURL(base *url.URL, rel string) (*url.URL, error) {
	u, err := url.Parse(upstream.Join(base, rel))
	if err != nil {
		return nil, err
	}
	return u, nil
}

// upstreamHint 返回挂载点的主上游，用作访问日志里预计的源站。
func (h *Handler) upstreamHint() string {
	if len(h.mount.Bases) > 0 {
		return h.mount.Bases[0].String()
	}
	return ""
}

// proxyHead 透传 HEAD（索引页无法在改写前得知长度，不做本地缓存）。
func (h *Handler) proxyHead(w http.ResponseWriter, r *http.Request, rel string, a *httpx.Access) {
	a.Bypass()
	a.Upstream(h.upstreamHint())
	res, err := h.pool.Do(r.Context(), http.MethodHead, http.Header{"Accept": {"text/html"}}, Label(rel), func(base *url.URL) (string, error) {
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
	copyHeader(w.Header(), resp.Header, "Content-Type", "Content-Length", "ETag", "Last-Modified")
	w.Header().Set("X-Pipevine-Cache", "bypass")
	w.WriteHeader(resp.StatusCode)
}

// streamRewritten 逐行改写索引页并流式发送，同时登记文件映射。
//
// 逐行处理而非整体缓冲：PyPI 根索引有数十 MB，低配设备上不应整页进内存。
// 读到一半失败时掐断连接：一张不完整的页不能披着 200 发出去，否则客户端
// 看到的是「这个包就是没有这些版本」，重试也拿不到正确答案。
func (h *Handler) streamRewritten(w http.ResponseWriter, a *httpx.Access, src io.Reader, base *url.URL, rel string, entries map[string]string) {
	doc, err := indexURL(base, rel)
	if err != nil {
		http.Error(w, "invalid index page URL", http.StatusBadGateway)
		return
	}
	basePath := base.EscapedPath()

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)

	br := bufio.NewReaderSize(src, 64<<10)
	for {
		line, rerr := br.ReadString('\n')
		if len(line) > 0 {
			out := h.rewriteLine(line, doc, basePath, entries)
			if _, werr := io.WriteString(w, out); werr != nil {
				return
			}
			httpx.Flush(w)
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				h.log.Warn("index stream interrupted", "mount", h.mount.ID, "err", rerr)
				a.Fail(rerr)
				httpx.Abort()
			}
			return
		}
	}
}

var hrefRe = regexp.MustCompile(`href\s*=\s*(?:"([^"]*)"|'([^']*)')`)

// rewriteLine 把一行 HTML 里的 href 改写到本挂载前缀，并登记文件映射。
func (h *Handler) rewriteLine(line string, doc *url.URL, basePath string, entries map[string]string) string {
	matches := hrefRe.FindAllStringSubmatchIndex(line, -1)
	if len(matches) == 0 {
		return line
	}

	var b strings.Builder
	last := 0
	changed := false
	for _, m := range matches {
		var vs, ve int
		if m[2] >= 0 {
			vs, ve = m[2], m[3]
		} else {
			vs, ve = m[4], m[5]
		}
		newHref, upURL, key, ok := h.mapHref(line[vs:ve], doc, basePath)
		if !ok {
			continue
		}
		if key != "" {
			if entries != nil {
				entries[key] = upURL
			}
			h.reg.Set(key, upURL)
		}
		b.WriteString(line[last:vs])
		b.WriteString(newHref)
		last = ve
		changed = true
	}
	if !changed {
		return line
	}
	b.WriteString(line[last:])
	return b.String()
}

// mapHref 计算本服务下的新链接与对应的上游 URL。
// 返回的 key 仅对文件类链接非空（索引类链接不登记，避免污染映射表）。
func (h *Handler) mapHref(raw string, doc *url.URL, basePath string) (newHref, upURL, key string, ok bool) {
	if raw == "" || strings.HasPrefix(raw, "#") {
		return "", "", "", false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", "", false
	}
	if u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https" {
		return "", "", "", false
	}

	abs := doc.ResolveReference(u)
	esc := abs.EscapedPath()
	if esc == "" {
		return "", "", "", false
	}

	// 链接回到挂载 base 下的路径时按 base 剥离；文件 CDN（如 files.pythonhosted.org）
	// 不在 base 下，直接用它的路径作为缓存键。CDN 主机名与索引主机名可能不同
	// （如 PyTorch 的 download-r2.pytorch.org），所以不按主机名判断。
	if strings.HasPrefix(esc, basePath) {
		key = strings.TrimPrefix(esc, basePath)
	} else {
		key = strings.TrimPrefix(esc, "/")
	}

	newHref = h.mount.Path + key
	if abs.RawQuery != "" {
		newHref += "?" + abs.RawQuery
	}
	if u.Fragment != "" {
		newHref += "#" + u.Fragment
	}

	if key == "" || strings.HasSuffix(key, "/") {
		return newHref, "", "", true
	}

	upURL = abs.Scheme + "://" + abs.Host + esc
	if abs.RawQuery != "" {
		upURL += "?" + abs.RawQuery
	}
	return newHref, upURL, key, true
}

func (h *Handler) serveFile(w http.ResponseWriter, r *http.Request, key string, a *httpx.Access) {
	a.Key(key)
	if err := cache.ValidKey(key); err != nil {
		httpx.Error(w, http.StatusBadRequest, "illegal path: %v", err)
		return
	}

	if f, meta, err := h.alias.Open(key); err != nil {
		httpx.Error(w, http.StatusInternalServerError, "cache read failed: %v", err)
		return
	} else if f != nil {
		defer f.Close()
		h.alias.Touch(key, meta)
		a.Hit(meta.Upstream, meta.Size)
		w.Header().Set("X-Pipevine-Cache", "hit")
		h.serveCached(w, r, key, f, meta)
		return
	}

	upURL, ok := h.reg.Lookup(key)
	if !ok && strings.HasSuffix(key, ".metadata") {
		// PEP 658：pip 会请求 "<wheel>.metadata"，它不在索引页里，按所属 wheel 推导。
		if u, hit := h.reg.Lookup(strings.TrimSuffix(key, ".metadata")); hit {
			upURL, ok = u+".metadata", true
		}
	}
	if !ok {
		// 设计 3.3：未登记的文件名直接 404，不信任客户端拼接的 URL。
		httpx.Error(w, http.StatusNotFound, "file not listed by any index page: %s", key)
		return
	}

	if r.Method == http.MethodHead {
		h.proxyHeadURL(w, r, upURL, a)
		return
	}

	a.Upstream(upURL)
	d, err := h.dl.Fetch(r.Context(), h.alias, fetch.Request{
		Key:    key,
		Mount:  h.mount.Path,
		Client: a.Client(),
		Agent:  a.Agent(),
		URI:    a.RequestURI(),
		Label:  Label(key),
		OnJoin: a.Waiting,
		Source: func(ctx context.Context) (*http.Response, string, error) {
			resp, gerr := h.pool.GetURL(ctx, http.MethodGet, upURL, nil)
			if gerr != nil {
				return nil, "", gerr
			}
			return resp, upURL, nil
		},
	})
	if err != nil {
		var se *fetch.StatusError
		if errors.As(err, &se) {
			a.UpstreamResponse(se.Code)
			httpx.Error(w, se.Code, "upstream returned %d: %s", se.Code, key)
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
	setFileHeaders(w, d.ContentType(), d.ContentLength())
	if length := d.ContentLength(); length >= 0 {
		a.Total(length)
	}
	if err := d.CopyTo(w, func() { httpx.Flush(w) }); err != nil {
		h.log.Warn("file stream interrupted", "mount", h.mount.ID, "key", key, "err", err)
		a.Fail(err)
		httpx.Abort()
	}
	a.UpstreamBytes(d.Meta().Size)
}

func (h *Handler) serveCached(w http.ResponseWriter, r *http.Request, key string, f *os.File, meta *cache.Meta) {
	modTime := time.Now()
	if meta.LastModified != "" {
		if t, err := http.ParseTime(meta.LastModified); err == nil {
			modTime = t
		}
	}
	if meta.ETag != "" {
		w.Header().Set("ETag", meta.ETag)
	}
	if meta.ContentType != "" {
		w.Header().Set("Content-Type", meta.ContentType)
	}
	http.ServeContent(w, r, path.Base(key), modTime, f)
}

func (h *Handler) proxyHeadURL(w http.ResponseWriter, r *http.Request, raw string, a *httpx.Access) {
	a.Bypass()
	a.Upstream(raw)
	resp, err := h.pool.GetURL(r.Context(), http.MethodHead, raw, nil)
	if err != nil {
		a.Fail(err)
		httpx.Error(w, http.StatusBadGateway, "upstream request failed: %v", err)
		return
	}
	defer resp.Body.Close()
	a.SetSource(raw)
	a.UpstreamResponse(resp.StatusCode)
	copyHeader(w.Header(), resp.Header, "Content-Type", "Content-Length", "ETag", "Last-Modified")
	w.Header().Set("X-Pipevine-Cache", "bypass")
	w.WriteHeader(resp.StatusCode)
}

func setFileHeaders(w http.ResponseWriter, contentType string, length int64) {
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	w.Header().Set("Accept-Ranges", "none")
	if length >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	}
}

func copyHeader(dst, src http.Header, names ...string) {
	for _, n := range names {
		if v := src.Get(n); v != "" {
			dst.Set(n, v)
		}
	}
}
