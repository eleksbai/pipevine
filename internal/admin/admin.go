// Package admin 提供只读监控后台。
//
// 与数据面共用同一个监听端口，挂在 /admin/ 下；另在根路径提供 /llms.txt 与
// /capabilities.txt 供 AI 读取。后台只读：除已有的 POST /admin/routes/reload
// 之外不接受任何写操作，也不参与缓存主路径。
package admin

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/eleksbai/pipevine/internal/cache"
	"github.com/eleksbai/pipevine/internal/httpx"
	"github.com/eleksbai/pipevine/internal/stats"
)

// Info 是后台需要的运行参数快照。
type Info struct {
	Listen          string
	CacheDir        string
	CacheTotalBytes int64
	Bandwidth       int64
	StartedAt       time.Time
}

// Mount 是一个挂载点及其缓存区；Alias 用于扫描磁盘对象。
type Mount struct {
	Path               string
	Protocol           string
	ID                 string
	Dir                string
	QuotaBytes         int64
	Bases              []string
	MetadataTTL        time.Duration
	StaleOnError       bool
	FallbackOnNotFound bool
	Alias              *cache.Alias
}

// Source 由 server 实现，后台不反向依赖 server。
type Source interface {
	Info() Info
	Mounts() []Mount
	Tracker() *stats.Tracker
	ReloadRoutes() error
	Log() *slog.Logger
}

// Handler 服务监控页与只读接口。
type Handler struct {
	src     Source
	catalog *catalogCache
	usage   *usageCache
}

// New 创建后台处理器。
func New(src Source) *Handler {
	return &Handler{src: src, catalog: newCatalogCache(), usage: newUsageCache()}
}

// usageTTL 是目录占用扫描结果的缓存时间。
// 页面每 1 秒轮询，但不能每 1 秒 walk 一遍整个缓存盘。
const usageTTL = 10 * time.Second

type usageEntry struct {
	at    time.Time
	bytes int64
}

type usageCache struct {
	mu      sync.Mutex
	scanMu  sync.Mutex
	entries map[string]usageEntry
}

func newUsageCache() *usageCache {
	return &usageCache{entries: map[string]usageEntry{}}
}

func (c *usageCache) get(mount string) (int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[mount]
	if !ok || time.Since(e.at) > usageTTL {
		return 0, false
	}
	return e.bytes, true
}

func (c *usageCache) put(mount string, n int64) {
	c.mu.Lock()
	c.entries[mount] = usageEntry{at: time.Now(), bytes: n}
	c.mu.Unlock()
}

// mountUsages 按挂载点扫描目录占用，返回值与 mounts 一一对应。
// 扫描结果缓存 10 秒；任一个目录读失败即整体报错，不返回半套数据。
func (h *Handler) mountUsages(mounts []Mount) ([]int64, error) {
	// 串行化扫描：多个页面同时刷新时只 walk 一遍，后来的请求直接吃缓存。
	h.usage.scanMu.Lock()
	defer h.usage.scanMu.Unlock()

	out := make([]int64, len(mounts))
	for i := range mounts {
		m := &mounts[i]
		if m.Alias == nil {
			continue
		}
		if n, ok := h.usage.get(m.Path); ok {
			out[i] = n
			continue
		}
		n, err := m.Alias.DirUsage()
		if err != nil {
			return nil, fmt.Errorf("统计 %s 目录占用失败: %w", m.Path, err)
		}
		h.usage.put(m.Path, n)
		out[i] = n
	}
	return out, nil
}

// ServeHTTP 按路径分发；/admin/ 与两份 AI 文档都在这里。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case p == "/admin":
		if !allowGet(w, r) {
			return
		}
		http.Redirect(w, r, "/admin/", http.StatusMovedPermanently)
	case p == "/" || p == "/admin/":
		h.servePage(w, r)
	case p == "/admin/api/overview":
		h.serveOverview(w, r)
	case p == "/admin/api/access":
		h.serveAccess(w, r)
	case p == "/admin/api/catalog":
		h.serveCatalog(w, r)
	case p == "/admin/routes/reload":
		h.serveReload(w, r)
	case p == "/llms.txt":
		h.serveLlms(w, r)
	case p == "/capabilities.txt":
		h.serveCapabilities(w, r)
	default:
		httpx.Error(w, http.StatusNotFound, "未知管理路径: %s", p)
	}
}

func (h *Handler) servePage(w http.ResponseWriter, r *http.Request) {
	if !allowGet(w, r) {
		return
	}
	noStore(w)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write([]byte(pageHTML))
}

// Overview 是 /admin/api/overview 的响应。
type Overview struct {
	Now             time.Time        `json:"now"`
	StartedAt       time.Time        `json:"started_at"`
	UptimeSeconds   int64            `json:"uptime_seconds"`
	Listen          string           `json:"listen"`
	CacheDir        string           `json:"cache_dir"`
	CacheTotalBytes int64            `json:"cache_total_bytes"`
	Bandwidth       int64            `json:"bandwidth"`
	Disk            DiskView         `json:"disk"`
	Totals          Totals           `json:"totals"`
	Mounts          []MountView      `json:"mounts"`
	Clients         []stats.TaskView `json:"clients"`
	Downloads       []stats.TaskView `json:"downloads"`
	Finished        []stats.TaskView `json:"finished"`
}

// DiskView 是缓存目录所在文件系统的容量。
type DiskView struct {
	Path        string  `json:"path"`
	TotalBytes  int64   `json:"total_bytes"`
	FreeBytes   int64   `json:"free_bytes"`
	UsedPercent float64 `json:"used_percent"`
	Warning     bool    `json:"warning"`
}

// 磁盘告警阈值：使用率超过 90% 且可用空间不足 10 GiB。
const (
	diskWarnPercent = 90
	diskWarnFree    = 10 << 30
)

func diskUsage(path string) (DiskView, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return DiskView{}, fmt.Errorf("statfs %s: %w", path, err)
	}
	total := int64(st.Blocks) * int64(st.Bsize)
	free := int64(st.Bavail) * int64(st.Bsize)
	used := int64(st.Blocks-st.Bfree) * int64(st.Bsize)
	pct := 0.0
	if used+free > 0 {
		pct = math.Round(float64(used)/float64(used+free)*1000) / 10
	}
	return DiskView{
		Path:        path,
		TotalBytes:  total,
		FreeBytes:   free,
		UsedPercent: pct,
		Warning:     pct > diskWarnPercent && free < diskWarnFree,
	}, nil
}

// Totals 是所有挂载点的汇总。
type Totals struct {
	UsedBytes     int64 `json:"used_bytes"`
	QuotaBytes    int64 `json:"quota_bytes"`
	QuotaLimited  bool  `json:"quota_limited"`
	ClientTasks   int   `json:"client_tasks"`
	DownloadTasks int   `json:"download_tasks"`
	ClientRate    int64 `json:"client_rate"`
	DownloadRate  int64 `json:"download_rate"`
	Hits          int64 `json:"hits"`
	Misses        int64 `json:"misses"`
	BytesServed   int64 `json:"bytes_served"`
	UpstreamBytes int64 `json:"upstream_bytes"`
}

// MountView 是一个挂载点在监控页上的全部信息。
type MountView struct {
	Path               string     `json:"path"`
	Protocol           string     `json:"protocol"`
	ID                 string     `json:"id"`
	Dir                string     `json:"dir"`
	UsedBytes          int64      `json:"used_bytes"`
	QuotaBytes         int64      `json:"quota_bytes"`
	Upstreams          []string   `json:"upstreams"`
	MetadataTTL        string     `json:"metadata_ttl"`
	StaleOnError       bool       `json:"stale_on_error"`
	FallbackOnNotFound bool       `json:"fallback_on_not_found"`
	Objects            int64      `json:"objects"` // -1 表示尚未扫描
	CatalogAt          *time.Time `json:"catalog_at,omitempty"`
	stats.MountView
}

func (h *Handler) serveOverview(w http.ResponseWriter, r *http.Request) {
	if !allowGet(w, r) {
		return
	}

	info := h.src.Info()
	disk, err := diskUsage(info.CacheDir)
	if err != nil {
		h.src.Log().Warn("read filesystem usage failed", "err", err)
		httpx.Error(w, http.StatusInternalServerError, "%v", err)
		return
	}
	snap := stats.Snapshot{Now: time.Now(), Mounts: map[string]stats.MountView{}}
	if tr := h.src.Tracker(); tr != nil {
		snap = tr.Snapshot()
	}

	ov := Overview{
		Now:             snap.Now,
		StartedAt:       info.StartedAt,
		UptimeSeconds:   int64(snap.Now.Sub(info.StartedAt).Seconds()),
		Listen:          info.Listen,
		CacheDir:        info.CacheDir,
		CacheTotalBytes: info.CacheTotalBytes,
		Bandwidth:       info.Bandwidth,
		Disk:            disk,
		Clients:         snap.Clients,
		Downloads:       snap.Downloads,
		Finished:        snap.Finished,
	}
	if ov.Clients == nil {
		ov.Clients = []stats.TaskView{}
	}
	if ov.Downloads == nil {
		ov.Downloads = []stats.TaskView{}
	}
	if ov.Finished == nil {
		ov.Finished = []stats.TaskView{}
	}

	mounts := h.src.Mounts()
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].Path < mounts[j].Path })
	usages, err := h.mountUsages(mounts)
	if err != nil {
		h.src.Log().Warn("统计缓存目录占用失败", "err", err)
		httpx.Error(w, http.StatusInternalServerError, "%v", err)
		return
	}
	ov.Mounts = make([]MountView, 0, len(mounts))
	for i, m := range mounts {
		v := MountView{
			Path:               m.Path,
			Protocol:           m.Protocol,
			ID:                 m.ID,
			Dir:                m.Dir,
			UsedBytes:          usages[i],
			QuotaBytes:         m.QuotaBytes,
			Upstreams:          m.Bases,
			MetadataTTL:        m.MetadataTTL.String(),
			StaleOnError:       m.StaleOnError,
			FallbackOnNotFound: m.FallbackOnNotFound,
			Objects:            -1,
		}
		if mv, ok := snap.Mounts[m.Path]; ok {
			v.MountView = mv
		}
		if n, at, ok := h.catalog.count(m.Path); ok {
			v.Objects = int64(n)
			t := at
			v.CatalogAt = &t
		}

		ov.Totals.UsedBytes += usages[i]
		if m.QuotaBytes > 0 {
			ov.Totals.QuotaBytes += m.QuotaBytes
			ov.Totals.QuotaLimited = true
		}
		ov.Totals.Hits += v.Hits
		ov.Totals.Misses += v.Misses
		ov.Totals.BytesServed += v.BytesServed
		ov.Totals.UpstreamBytes += v.UpstreamBytes
		ov.Totals.ClientRate += v.ClientRate
		ov.Totals.DownloadRate += v.DownloadRate
		ov.Mounts = append(ov.Mounts, v)
	}
	ov.Totals.ClientTasks = len(ov.Clients)
	ov.Totals.DownloadTasks = len(ov.Downloads)

	writeJSON(w, r, ov)
}

// RecentAccess 是「最近访问」里的一条记录。
type RecentAccess struct {
	Time     time.Time `json:"time"`
	Mount    string    `json:"mount"`
	Protocol string    `json:"protocol"`
	Package  string    `json:"package"`
	Version  string    `json:"version"`
	Label    string    `json:"label"`
	Kind     string    `json:"kind"`
	Key      string    `json:"key"`
	Size     int64     `json:"size"`
	State    string    `json:"state"`
	Client   string    `json:"client"`
	Upstream string    `json:"upstream,omitempty"`
}

// RecentResponse 是 /admin/api/access 的响应。
type RecentResponse struct {
	GeneratedAt time.Time      `json:"generated_at"`
	Total       int            `json:"total"`
	Limit       int            `json:"limit"`
	Items       []RecentAccess `json:"items"`
}

const (
	defaultAccessLimit = 100
	maxAccessLimit     = 1000
)

// serveAccess 返回进程启动后最近的对象访问，按时间倒序。
// 内存缓冲最多 1000 条；limit 默认 100，超过 1000 按 1000 处理。
func (h *Handler) serveAccess(w http.ResponseWriter, r *http.Request) {
	if !allowGet(w, r) {
		return
	}

	limit := defaultAccessLimit
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			httpx.Error(w, http.StatusBadRequest, "invalid limit: %q", raw)
			return
		}
		if n > maxAccessLimit {
			n = maxAccessLimit
		}
		limit = n
	}

	mounts := h.src.Mounts()
	protocols := make(map[string]string, len(mounts))
	for _, m := range mounts {
		protocols[m.Path] = m.Protocol
	}
	want := strings.TrimSpace(r.URL.Query().Get("mount"))
	if want != "" {
		if _, ok := protocols[want]; !ok {
			httpx.Error(w, http.StatusBadRequest, "unknown mount: %s", want)
			return
		}
	}

	var recent []stats.AccessRecord
	if tr := h.src.Tracker(); tr != nil {
		recent = tr.RecentAccess()
	}

	resp := RecentResponse{
		GeneratedAt: time.Now(),
		Limit:       limit,
		Items:       make([]RecentAccess, 0, limit),
	}
	for _, rec := range recent {
		if want != "" && rec.Mount != want {
			continue
		}
		resp.Total++
		if len(resp.Items) >= limit {
			continue
		}
		kind, label, pkg, ver := describeKey(protocols[rec.Mount], rec.Key)
		resp.Items = append(resp.Items, RecentAccess{
			Time:     rec.Time,
			Mount:    rec.Mount,
			Protocol: protocols[rec.Mount],
			Package:  pkg,
			Version:  ver,
			Label:    label,
			Kind:     kind,
			Key:      rec.Key,
			Size:     rec.Size,
			State:    rec.State,
			Client:   rec.Client,
			Upstream: rec.Upstream,
		})
	}
	writeJSON(w, r, resp)
}

// CatalogObject 是缓存里的一个对象。
type CatalogObject struct {
	Key        string     `json:"key"`
	Label      string     `json:"label"`
	Package    string     `json:"package"`
	Version    string     `json:"version"`
	Kind       string     `json:"kind"` // index / file / metadata / package / internal
	Size       int64      `json:"size"`
	Hits       int64      `json:"hits"`
	LastAccess time.Time  `json:"last_access"`
	FetchedAt  *time.Time `json:"fetched_at,omitempty"`
	Upstream   string     `json:"upstream,omitempty"`
	Mutable    bool       `json:"mutable"`
	MetaError  string     `json:"meta_error,omitempty"`
}

// CatalogPackage 是按包聚合后的汇总。
type CatalogPackage struct {
	Name       string    `json:"name"`
	Versions   int       `json:"versions"`
	Objects    int       `json:"objects"`
	Size       int64     `json:"size"`
	Hits       int64     `json:"hits"`
	LastAccess time.Time `json:"last_access"`
}

// CatalogMount 是一个挂载点的缓存清单。
type CatalogMount struct {
	Path        string           `json:"path"`
	Protocol    string           `json:"protocol"`
	Dir         string           `json:"dir"`
	UsedBytes   int64            `json:"used_bytes"`
	QuotaBytes  int64            `json:"quota_bytes"`
	ObjectCount int              `json:"object_count"`
	TotalBytes  int64            `json:"total_bytes"`
	Packages    []CatalogPackage `json:"packages"`
	Objects     []CatalogObject  `json:"objects"`
}

// CatalogResponse 是 /admin/api/catalog 的响应。
type CatalogResponse struct {
	GeneratedAt time.Time      `json:"generated_at"`
	Mounts      []CatalogMount `json:"mounts"`
}

func (h *Handler) serveCatalog(w http.ResponseWriter, r *http.Request) {
	if !allowGet(w, r) {
		return
	}
	mounts := h.src.Mounts()
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].Path < mounts[j].Path })

	want := strings.TrimSpace(r.URL.Query().Get("mount"))
	if want != "" {
		found := false
		for _, m := range mounts {
			if m.Path == want {
				mounts = []Mount{m}
				found = true
				break
			}
		}
		if !found {
			httpx.Error(w, http.StatusBadRequest, "未知挂载点: %s", want)
			return
		}
	}

	resp := CatalogResponse{GeneratedAt: time.Now(), Mounts: make([]CatalogMount, 0, len(mounts))}
	usages, err := h.mountUsages(mounts)
	if err != nil {
		h.src.Log().Warn("统计缓存目录占用失败", "err", err)
		httpx.Error(w, http.StatusInternalServerError, "%v", err)
		return
	}
	for i, m := range mounts {
		cm, err := h.catalogMount(m, usages[i])
		if err != nil {
			h.src.Log().Warn("扫描缓存目录失败", "mount", m.Path, "err", err)
			httpx.Error(w, http.StatusInternalServerError, "扫描缓存目录失败 %s: %v", m.Path, err)
			return
		}
		resp.Mounts = append(resp.Mounts, cm)
	}
	writeJSON(w, r, resp)
}

func (h *Handler) catalogMount(m Mount, used int64) (CatalogMount, error) {
	if m.Alias == nil {
		return CatalogMount{}, nil
	}
	entry, ok := h.catalog.get(m.Path)
	if !ok {
		objects, err := scanMount(m)
		if err != nil {
			return CatalogMount{}, err
		}
		entry = catalogEntry{at: time.Now(), objects: objects}
		for _, o := range objects {
			entry.total += o.Size
		}
		h.catalog.put(m.Path, entry)
	}

	return CatalogMount{
		Path:        m.Path,
		Protocol:    m.Protocol,
		Dir:         m.Dir,
		UsedBytes:   used,
		QuotaBytes:  m.QuotaBytes,
		ObjectCount: len(entry.objects),
		TotalBytes:  entry.total,
		Packages:    summarizePackages(entry.objects),
		Objects:     entry.objects,
	}, nil
}

func (h *Handler) serveReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		httpx.Error(w, http.StatusMethodNotAllowed, "热重载只接受 POST")
		return
	}
	if err := h.src.ReloadRoutes(); err != nil {
		h.src.Log().Warn("重载路由失败，继续使用旧路由表", "err", err)
		httpx.Error(w, http.StatusBadRequest, "路由文件校验失败:\n%v", err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte("reloaded " + strconv.Itoa(len(h.src.Mounts())) + " mounts\n"))
}

// allowGet 限制只读接口只接受 GET / HEAD。
func allowGet(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", "GET, HEAD")
	httpx.Error(w, http.StatusMethodNotAllowed, "只支持 GET / HEAD")
	return false
}

func writeJSON(w http.ResponseWriter, r *http.Request, v any) {
	noStore(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
}
