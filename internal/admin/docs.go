package admin

import (
	"fmt"
	"net"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/eleksbai/pipevine/internal/config"
	"github.com/eleksbai/pipevine/internal/httpx"
)

// serveLlms 输出面向 AI 的项目使用说明。内容按当前挂载点与运行参数动态生成，
// 不内置任何上游地址，避免与 routes.json 漂移。
func (h *Handler) serveLlms(w http.ResponseWriter, r *http.Request) {
	if !allowGet(w, r) {
		return
	}
	noStore(w)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	info := h.src.Info()
	mounts := h.src.Mounts()
	sortMounts(mounts)
	base := baseURL(r)
	trusted := trustedHost(r.Host)

	var b strings.Builder
	b.WriteString("# Pipevine\n\n")
	b.WriteString("> 内网 pip / apt 包缓存代理：首次请求回源并落盘，后续命中本地。单二进制、单进程、只读数据面。\n\n")
	b.WriteString("仓库：https://github.com/eleksbai/pipevine\n\n")

	b.WriteString("## 当前实例\n\n")
	fmt.Fprintf(&b, "- 地址：%s\n", base)
	fmt.Fprintf(&b, "- 监听：%s\n", info.Listen)
	fmt.Fprintf(&b, "- 缓存根：%s\n", info.CacheDir)
	fmt.Fprintf(&b, "- 已运行：%s\n", time.Since(info.StartedAt).Truncate(time.Second))
	if info.CacheTotalBytes > 0 {
		fmt.Fprintf(&b, "- 缓存总配额：%d 字节（各挂载点可单独覆盖）\n", info.CacheTotalBytes)
	} else {
		b.WriteString("- 缓存总配额：不限（不写 cache_total_bytes 时不做配额淘汰）\n")
	}
	b.WriteString("- 鉴权：无；只读；仅限内网\n")
	fmt.Fprintf(&b, "- 挂载点：%d 个\n\n", len(mounts))

	b.WriteString("## 挂载点与客户端配置\n\n")
	b.WriteString("| 客户端前缀 | 协议 | 缓存目录 | 配额 | 上游（按优先级） | 客户端配置 |\n")
	b.WriteString("|---|---|---|---|---|---|\n")
	for _, m := range mounts {
		quota := "不限"
		if m.QuotaBytes > 0 {
			quota = fmt.Sprintf("%d B", m.QuotaBytes)
		}
		ups := make([]string, 0, len(m.Bases))
		for _, u := range m.Bases {
			ups = append(ups, u)
		}
		var usage string
		switch m.Protocol {
		case config.ProtocolPip:
			usage = fmt.Sprintf("pip install --index-url %s%s --trusted-host %s <包名>", base, m.Path, trusted)
		case config.ProtocolApt:
			usage = fmt.Sprintf("deb %s%s <发行版代号> [组件...]（平铺仓库写 /）", base, m.Path)
		}
		fmt.Fprintf(&b, "| `%s` | %s | `%s` | %s | %s | `%s` |\n",
			m.Path, m.Protocol, m.Dir, quota, strings.Join(ups, "<br>"), usage)
	}
	b.WriteString("\n各挂载点的复验窗口与回源策略：\n")
	for _, m := range mounts {
		fmt.Fprintf(&b, "- `%s`：index_ttl=%s，stale_on_error=%t（当前未生效，失败时总是给旧副本），fallback_on_not_found=%t\n",
			m.Path, m.MetadataTTL.String(), m.StaleOnError, m.FallbackOnNotFound)
	}
	b.WriteString("\n")

	b.WriteString("## 缓存语义\n\n")
	b.WriteString("- 响应头 `X-Pipevine-Cache`：`hit`（本地有效副本）、`miss`（本次回源并写盘）、`stale`（上游失败退回旧副本；**当前代码总是这样**，配置里的 `stale_on_error` 已解析但尚未生效）、`bypass`（HEAD / Range / 条件请求透传，不落盘）。\n")
	b.WriteString("- pip 文件 URL 必须由上游索引页登记；客户端直接拼接未登记的文件路径会得到 404，不会回源。\n")
	b.WriteString("- 可变对象（pip 索引页、apt Release/Packages）按该挂载点的 `index_ttl` 复验；不可变对象（wheel、.deb）长期缓存。\n")
	b.WriteString("- 配额 0 表示不限制；非 0 时超限按最近访问时间（近似 LRU）淘汰，淘汰单位是缓存对象。\n")
	b.WriteString("- 监控页的 `used_bytes` 由 `du -sk <挂载点目录>` 统计（10 秒缓存），按 1024 字节换算；包含缓存对象、`.pvmeta`、`_maps`、`_tmp/` 与目录项，是磁盘块占用而非表观大小；配额淘汰仍使用缓存区的增量账，两者口径不同。\n")
	b.WriteString("- 同一对象的并发请求单飞合并：一条上游下载同时喂给多个客户端，客户端中途断开后后台仍会下完并入缓存。\n\n")

	b.WriteString("## 只读监控接口\n\n")
	b.WriteString("| 接口 | 说明 |\n|---|---|\n")
	b.WriteString("| `GET /`（同 `/admin/`） | HTML 监控页：最近任务、挂载点与包列表；任务每 1 秒轮询，包列表每 15 秒刷新 |\n")
	b.WriteString("| `GET /admin/api/overview` | 实时任务、挂载点用量与本次运行计数（JSON） |\n")
	b.WriteString("| `GET /admin/api/access?limit=<n>&mount=<挂载点>` | 最近访问；进程内保留最近 1000 条，默认 100，最大 1000（JSON） |\n")
	b.WriteString("| `GET /admin/api/catalog?mount=<挂载点>` | 指定挂载点的缓存对象清单（JSON）；不写 mount 返回全部 |\n")
	b.WriteString("| `GET /llms.txt` | 本文 |\n")
	b.WriteString("| `GET /capabilities.txt` | 机器可读能力清单 |\n")
	b.WriteString("| `POST /admin/routes/reload` | 重新读取 routes.json；校验失败保留旧表并返回 400。唯一的写接口 |\n\n")

	b.WriteString("### overview JSON 字段\n\n")
	b.WriteString("- `disk`：缓存目录所在文件系统的 `path`、`total_bytes`、`free_bytes`（非特权可用空间）、`used_percent`（保留一位小数）、`warning`（`used_percent > 90` 且 `free_bytes < 10 GiB`）。\n")
	b.WriteString("- `mounts[]`：`path`、`protocol`、`dir`、`used_bytes`、`quota_bytes`、`upstreams[]`、`metadata_ttl`、`stale_on_error`、`objects`（-1 表示尚未扫描）、`hits` / `misses`（本次运行）、`bytes_served` / `upstream_bytes`（本次运行）、`client_tasks` / `download_tasks`、`client_rate` / `download_rate`（字节/秒）。\n")
	b.WriteString("- `clients[]`：正在进行的客户端请求；`client` 是客户端 IP，`label` 是包名@版本（pip）或仓库内路径（apt），`uri` 是请求路径，`bytes` / `total` / `rate` / `eta_seconds` 是传输进度。\n")
	b.WriteString("- `downloads[]`：正在进行的上游下载；按缓存键单飞，多个客户端共享一条时只出现一条；`upstream` 是实际回源地址。\n")
	b.WriteString("- `finished[]`：最近完成的任务，客户端与上游下载合计最多 20 条，按 `finished_at` 倒序；含 `started_at` / `finished_at` / `elapsed_seconds`，`rate` 为全程平均速率。\n")
	b.WriteString("- `totals`：全部挂载点汇总；`quota_limited` 为 false 表示所有挂载点都不限配额。\n\n")

	b.WriteString("### catalog JSON 字段\n\n")
	b.WriteString("- `packages[]`：按包聚合的 `name`、`versions`（真实版本数，不含索引页的 `*`）、`objects`（对象数）、`size`、`hits`（该包所有对象命中数之和）、`last_access`。\n")
	b.WriteString("- `objects[]`：`key`（缓存键）、`label`（包@版本或路径）、`package`、`version`、`kind`（`index` / `file` / `metadata` / `package` / `internal`）、`size`、`hits`、`last_access`、`upstream`、`mutable`、`fetched_at`。\n")
	b.WriteString("- `hits` 来自对象的 `.pvmeta`：进程内累加后每 10 秒写入，最多延迟约 10 秒；对象被淘汰时计数一起删除。\n")
	b.WriteString("- 清单扫描结果缓存 15 秒；`mounts[].objects` 由 catalog 扫描填充，未扫描时为 -1。\n\n")

	b.WriteString("### access JSON 字段\n\n")
	b.WriteString("- `items[]`：按时间倒序的最近访问；`time`、`mount`、`protocol`、`package`、`version`、`label`、`kind`、`key`、`size`、`state`（`hit` / `miss` / `stale`）、`client`、`upstream`。\n")
	b.WriteString("- `total` 是匹配当前 `mount` 的全部条数（最多 1000）；`limit` 是本次请求的上限，默认 100，超过 1000 按 1000 处理。\n")
	b.WriteString("- 数据只在进程内，重启清空；没有历史存储。\n\n")

	b.WriteString("## 给 AI 的使用规则\n\n")
	b.WriteString("1. 读包：按上表配置 pip / apt 客户端，不要绕过索引页直接构造文件 URL。\n")
	b.WriteString("2. 判断缓存：读 `X-Pipevine-Cache`，不要用延迟或状态码猜测。\n")
	b.WriteString("3. 监控接口只读；除 `POST /admin/routes/reload` 外不要尝试任何写操作。\n")
	b.WriteString("4. 速率是监控页轮询间隔内的瞬时值：首次采样用平均速率，之后用两次采样的增量；`eta_seconds` 为负数表示总长度未知或速率为 0。\n")
	b.WriteString("5. 页面不保存历史曲线，不能当账单或流量审计使用；需要长期数据请自己采集 `/admin/api/overview`。\n")
	b.WriteString("6. 服务无鉴权、无 TLS，只应部署在内网；不要把它暴露到公网。\n")
	b.WriteString("7. 新增/调整挂载点：修改 `routes.json`（字段契约见仓库 `docs/routing.md`），再 `POST /admin/routes/reload` 或 `kill -HUP <pid>`。\n")
	b.WriteString("8. 最近完成任务只在内存里保留 20 条，重启清空；需要长期记录请自己采集 overview 的 `finished[]`。\n")
	b.WriteString("9. npm / go / docker 尚未实现；当前只有 pip 与 apt。\n\n")

	b.WriteString("## 限制\n\n")
	b.WriteString("- 无历史数据、无告警、无清理缓存的写操作（本期只做只读监控）。\n")
	b.WriteString("- 无鉴权、无 TLS、无多实例共享 routes.json 的一致性保证。\n")
	b.WriteString("- 命中计数以对象为单位；同一版本的不同 wheel 各自计数。\n")

	_, _ = w.Write([]byte(b.String()))
}

// serveCapabilities 输出机器可读的能力清单，键值行便于 grep / 解析。
func (h *Handler) serveCapabilities(w http.ResponseWriter, r *http.Request) {
	if !allowGet(w, r) {
		return
	}
	noStore(w)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}

	info := h.src.Info()
	mounts := h.src.Mounts()
	sortMounts(mounts)
	usages, err := h.mountUsages(mounts)
	if err != nil {
		h.src.Log().Warn("统计缓存目录占用失败", "err", err)
		httpx.Error(w, http.StatusInternalServerError, "%v", err)
		return
	}

	var b strings.Builder
	b.WriteString("service=pipevine\n")
	b.WriteString("repository=https://github.com/eleksbai/pipevine\n")
	b.WriteString("api_version=1\n")
	b.WriteString("description=内网 pip/apt 包缓存代理；首次回源并落盘，后续命中本地\n")
	fmt.Fprintf(&b, "listen=%s\n", info.Listen)
	fmt.Fprintf(&b, "cache_dir=%s\n", info.CacheDir)
	fmt.Fprintf(&b, "cache_total_bytes=%d\n", info.CacheTotalBytes)
	fmt.Fprintf(&b, "uptime_seconds=%d\n", int64(time.Since(info.StartedAt).Seconds()))
	fmt.Fprintf(&b, "mounts=%d\n", len(mounts))
	for i, m := range mounts {
		ups := make([]string, 0, len(m.Bases))
		for _, u := range m.Bases {
			ups = append(ups, u)
		}
		fmt.Fprintf(&b,
			"mount=%s protocol=%s cache_dir=%s used_bytes=%d quota_bytes=%d upstreams=%s index_ttl=%s stale_on_error=%t fallback_on_not_found=%t\n",
			m.Path, m.Protocol, m.Dir, usages[i], m.QuotaBytes,
			strings.Join(ups, ","), m.MetadataTTL.String(), m.StaleOnError, m.FallbackOnNotFound)
	}
	b.WriteString("endpoint=GET /admin/ content_type=text/html auth=none read_only=true\n")
	b.WriteString("endpoint=GET /admin/api/overview content_type=application/json auth=none read_only=true\n")
	b.WriteString("endpoint=GET /admin/api/access content_type=application/json auth=none read_only=true params=mount,limit\n")
	b.WriteString("endpoint=GET /admin/api/catalog content_type=application/json auth=none read_only=true params=mount\n")
	b.WriteString("endpoint=GET /llms.txt content_type=text/plain auth=none read_only=true\n")
	b.WriteString("endpoint=GET /capabilities.txt content_type=text/plain auth=none read_only=true\n")
	b.WriteString("endpoint=POST /admin/routes/reload content_type=text/plain auth=none write=true semantics=reload_routes_json\n")
	b.WriteString("cache_state_header=X-Pipevine-Cache values=hit,miss,stale,bypass\n")
	b.WriteString("stale_behavior=always_serve_stale_on_upstream_error_currently\n")
	b.WriteString("stale_on_error_config_effective=false\n")
	b.WriteString("pip_file_policy=index_registered_only\n")
	b.WriteString("concurrency=single_flight_per_cache_key\n")
	b.WriteString("cache_eviction=disabled_when_quota_bytes_is_0\n")
	b.WriteString("used_bytes_scope=du_sk_allocated_size\n")
	b.WriteString("usage_scan_cache=10s\n")
	b.WriteString("recent_access_retention=1000_in_memory\n")
	b.WriteString("recent_access_default_limit=100\n")
	b.WriteString("metrics=hits,misses,bytes_served,upstream_bytes,rate,eta_seconds,elapsed_seconds\n")
	b.WriteString("task_timestamps=started_at,finished_at\n")
	b.WriteString("finished_retention=20_in_memory\n")
	b.WriteString("metrics_persistence=hits_in_pvmeta_flush_10s\n")
	b.WriteString("catalog_scan_cache=15s\n")
	b.WriteString("rate_semantics=poll_interval_delta\n")
	b.WriteString("page_poll=1s\n")
	b.WriteString("auth=none\n")
	b.WriteString("scope=intranet_only\n")

	_, _ = w.Write([]byte(b.String()))
}

func baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func trustedHost(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return host
}

func sortMounts(mounts []Mount) {
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].Path < mounts[j].Path })
}
