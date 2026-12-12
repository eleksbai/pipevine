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
		b.WriteString("- 缓存总配额：不限（不设 `PIPEVINE_CACHE_TOTAL_BYTES` 时不做配额淘汰）\n")
	}
	b.WriteString("- 鉴权：无；只读；仅限内网\n")
	fmt.Fprintf(&b, "- 挂载点：%d 个\n", len(mounts))
	fmt.Fprintf(&b, "- 路由文件：`%s`，生效于 %s（每 %s 检查一次内容，连续两次一致才生效）\n",
		info.Routes.Path, info.Routes.LoadedAt.Format(time.RFC3339), info.Routes.PollInterval)
	if info.Routes.LastError != "" {
		fmt.Fprintf(&b, "- ⚠ 最近一次路由被拒绝，仍在用旧表：`%s` 生效（拒绝 %d 次，证据 `%s`）\n",
			info.Routes.SHA256[:min(len(info.Routes.SHA256), 12)], info.Routes.Dumps, info.Routes.LastDump)
	}
	b.WriteString("\n")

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

	b.WriteString("## 配置\n\n")
	b.WriteString("只有两类配置，没有第三个来源：\n")
	b.WriteString("1. **运行参数**：全部来自环境变量 `PIPEVINE_*`，启动即冻结，改这些值要重启进程。" +
		"同名命令行 flag（`-listen` / `-cache-dir` / `-routes` / `-log-level`）是一次性覆盖，优先级 flag > 环境变量 > 默认值。" +
		"可选项：`PIPEVINE_LISTEN`、`PIPEVINE_CACHE_DIR`、`PIPEVINE_CACHE_TOTAL_BYTES`、`PIPEVINE_METADATA_TTL`、" +
		"`PIPEVINE_FALLBACK_COOLDOWN`、`PIPEVINE_UPSTREAM_HEADER_TIMEOUT`、`PIPEVINE_UPSTREAM_IDLE_TIMEOUT`、" +
		"`PIPEVINE_LOG_LEVEL`、`PIPEVINE_ROUTES`、`PIPEVINE_BANDWIDTH`、`PIPEVINE_PROXY`。" +
		"显式给了非法值直接启动失败并一次列完全部错误，不静默回落成默认。\n")
	b.WriteString("2. **路由映射**：`routes.json`，唯一可修改、可热更新的持久配置（字段契约见仓库 `docs/routing.md`）。" +
		"进程按固定周期重读该路径（间隔见 overview 的 `routes.poll_interval`）：校验通过才换表，失败保留旧表；没写完的中间态（连续两次读到的内容不一致）不会进校验。\n")
	b.WriteString("   被拒绝时在进程当前目录吐一份 `routes.inuse.json`——那是**正在生效**那份的原始字节，" +
		"用来对照你改坏的文件；原因同时记进日志与本页页头。等不及一个周期就 `kill -HUP <pid>` 或 `POST /admin/routes/reload`。\n\n")

	b.WriteString("## 缓存语义\n\n")
	b.WriteString("- 响应头 `X-Pipevine-Cache`：`hit`（本地有效副本）、`miss`（本次回源并写盘）、`stale`（上游失败退回旧副本；**当前代码总是这样**，配置里的 `stale_on_error` 已解析但尚未生效）、`bypass`（HEAD / Range / 条件请求透传，不落盘）。\n")
	b.WriteString("- 上面四值是**判定**（这次准备怎么给），只写响应头；监控接口与访问日志 END 行的 `state` 是**终态**（最后真给成了什么，见下节词表），两者不是同一套词。\n")
	b.WriteString("- pip 文件 URL 必须由上游索引页登记；客户端直接拼接未登记的文件路径会得到 404，不会回源。\n")
	b.WriteString("- 可变对象（pip 索引页、apt Release/Packages）按该挂载点的 `index_ttl` 复验；不可变对象（wheel、.deb）长期缓存。\n")
	b.WriteString("- 配额 0 表示不限制；非 0 时超限按对象的写入时间（先进先出）淘汰，淘汰单位是缓存对象。\n")
	b.WriteString("- 监控页的 `used_bytes` 由 `du -sk <挂载点目录>` 统计（10 秒缓存），按 1024 字节换算；包含缓存对象、`.pvmeta`、`_maps`、`_tmp/` 与目录项，是磁盘块占用而非表观大小；配额淘汰仍使用缓存区的增量账，两者口径不同。\n")
	b.WriteString("- 同一对象的并发请求单飞合并：一条上游下载同时喂给多个客户端，客户端中途断开后后台仍会下完并入缓存。\n\n")

	b.WriteString("## 只读监控接口\n\n")
	b.WriteString("| 接口 | 说明 |\n|---|---|\n")
	b.WriteString("| `GET /`（同 `/admin/`） | HTML 监控页：最近任务、挂载点与包列表；任务每 1 秒轮询，包列表每 15 秒刷新 |\n")
	b.WriteString("| `GET /admin/api/overview` | 实时任务、挂载点用量与本次运行计数（JSON） |\n")
	b.WriteString("| `GET /admin/api/access?limit=<n>&mount=<挂载点>` | 最近访问；进程内保留最近 1000 条，默认 100，最大 1000（JSON） |\n")
	b.WriteString("| `GET /admin/api/catalog?mount=<挂载点>` | 指定挂载点的缓存对象清单（JSON）；不写 mount 返回全部。对象按最近访问降序，单挂载点最多 1000 条，计数为全量 |\n")
	b.WriteString("| `GET /llms.txt` | 本文 |\n")
	b.WriteString("| `GET /capabilities.txt` | 机器可读能力清单 |\n")
	b.WriteString("| `POST /admin/routes/reload` | 手动重读并校验 routes.json（日常改动由周期检查自动完成，这条用来立即生效或拿错误列表）；校验失败保留旧表、吐 `routes.inuse.json` 并返回 400。唯一的写接口 |\n\n")

	b.WriteString("### 状态词\n\n")
	b.WriteString("- 过程态（只出现在 `clients[]` / `downloads[]` 的进行中行）：`running`（已登记、还没判定）、`refetching`（本请求发起上游下载）、`revalidating`（副本过期，带 ETag 复验）、`waiting`（单飞复用他人下载）、`bypassing`（HEAD / Range / 条件请求透传）、`stale_serving`（上游失败，正在发旧副本）。\n")
	b.WriteString("- 终态（`finished[]`、访问日志 END 行、`/admin/api/access` 的 `state`）：成功 `hit` / `hit_revalidated`（复验得 304，用本地副本）/ `miss_fetched` / `served_stale` / `bypass`；失败 `upstream_error` / `not_found` / `local_error` / `client_abort` / `bad_request`。\n")
	b.WriteString("- `done` / `failed` 只属于上游下载任务本身（该行的开始/结束由 `internal/fetch` 记），不代表请求结果；`-` 表示没走到任何缓存判定（仅出现在不登记任务的路径，如补斜杠 301）。\n")
	b.WriteString("- 计数口径：`hits` = `hit` + `hit_revalidated`，`misses` = `miss_fetched` + `served_stale`，`fails` = `upstream_error` + `not_found` + `local_error`，`aborts` = `client_abort`；`bypass` 与 `bad_request` 两边都不计，命中率按 `hits / (hits + misses + fails)`。\n\n")

	b.WriteString("### overview JSON 字段\n\n")
	b.WriteString("- `routes`：当前生效的路由文件状态——`path`、`loaded_at`、`sha256`、`poll_interval`、`mount_count`；" +
		"最近一次被拒绝时另有 `last_error`（原因全文，可能多行）、`last_dump`（吐出的生效配置路径）、`dumps`（累计拒绝次数）；新配置生效或文件改回生效那份后 `last_error` 清空，后两者留作历史。\n")
	b.WriteString("- `disk`：缓存目录所在文件系统的 `path`、`total_bytes`、`free_bytes`（非特权可用空间）、`used_percent`（保留一位小数）、`warning`（`used_percent > 90` 且 `free_bytes < 10 GiB`）。\n")
	b.WriteString("- `mounts[]`：`path`、`protocol`、`dir`、`used_bytes`、`quota_bytes`、`upstreams[]`、`metadata_ttl`、`stale_on_error`、`packages`（去重包名数）、`hits` / `misses` / `fails` / `aborts`（本次运行）、`bytes_served` / `upstream_bytes`（本次运行）、`client_tasks` / `download_tasks`、`client_rate` / `download_rate`（字节/秒）。\n")
	b.WriteString("- `clients[]`：正在进行的客户端请求，`state` 是过程态词；`client` 是客户端 IP，`label` 是包名@版本（pip）或仓库内路径（apt），`uri` 是请求路径，`bytes` / `total` / `rate` / `eta_seconds` 是传输进度。\n")
	b.WriteString("- `downloads[]`：正在进行的上游下载，`state` 是过程态词；按缓存键单飞，多个客户端共享一条时只出现一条；`upstream` 是实际回源地址。\n")
	b.WriteString("- `finished[]`：最近完成的任务，客户端与上游下载合计最多 100 条，按 `finished_at` 倒序；`state` 是终态词（客户端行）或 `done` / `failed`（上游下载行），含 `started_at` / `finished_at` / `elapsed_seconds`，`rate` 为全程平均速率。\n")
	b.WriteString("- `totals`：全部挂载点汇总；`quota_limited` 为 false 表示所有挂载点都不限配额。\n\n")

	b.WriteString("### catalog JSON 字段\n\n")
	b.WriteString("- 每个挂载点：`path`、`protocol`、`dir`、`used_bytes`、`quota_bytes`、`object_count`（清单条目数）、`package_count`（去重包名数，pip 算 wheel/sdist、apt 算 `.deb`）、`total_bytes`（清单对象表观大小之和）、`objects[]`。\n")
	b.WriteString("- `objects[]`：`key`（缓存键）、`label`（包@版本或路径）、`package`、`version`、`kind`（`index` / `file` / `metadata` / `package` / `internal`）、`size`、`hits`、`last_access`、`upstream`、`mutable`、`fetched_at`；按 `last_access` 倒序，单挂载点最多 1000 条。\n")
	b.WriteString("- 三个计数是遍历全量清单得出的，不受 1000 条截断影响；`used_bytes` 是 `du -sk` 的磁盘占用，与 `total_bytes` 口径不同。\n")
	b.WriteString("- `hits` 只在进程内统计（随缓存清单维护），重启归零；对象被淘汰时计数一起消失。\n")
	b.WriteString("- 清单来自内存：启动时扫描一次缓存目录，之后由写入、命中、删除与淘汰增量维护，监控请求不再触发磁盘遍历。\n\n")

	b.WriteString("### access JSON 字段\n\n")
	b.WriteString("- `items[]`：按时间倒序的最近访问；`time`、`mount`、`protocol`、`package`、`version`、`label`、`kind`、`key`、`size`、`state`（终态词：`hit` / `hit_revalidated` / `miss_fetched` / `served_stale` / `upstream_error` / `not_found` / `local_error`）、`client`、`upstream`。\n")
	b.WriteString("- 失败也登记：回源失败、上游 404、本地读盘失败都会出现，只过滤 `bypass`（HEAD / Range 透传）、`client_abort` 与 `bad_request`——它们不是对象访问结果。\n")
	b.WriteString("- `total` 是匹配当前 `mount` 的全部条数（最多 1000）；`limit` 是本次请求的上限，默认 100，超过 1000 按 1000 处理。\n")
	b.WriteString("- 数据只在进程内，重启清空；没有历史存储。\n\n")

	b.WriteString("## 给 AI 的使用规则\n\n")
	b.WriteString("1. 读包：按上表配置 pip / apt 客户端，不要绕过索引页直接构造文件 URL。\n")
	b.WriteString("2. 判断缓存：读 `X-Pipevine-Cache`，不要用延迟或状态码猜测。\n")
	b.WriteString("3. 监控接口只读；除 `POST /admin/routes/reload` 外不要尝试任何写操作。\n")
	b.WriteString("4. 速率是监控页轮询间隔内的瞬时值：首次采样用平均速率，之后用两次采样的增量；`eta_seconds` 为负数表示总长度未知或速率为 0。\n")
	b.WriteString("5. 页面不保存历史曲线，不能当账单或流量审计使用；需要长期数据请自己采集 `/admin/api/overview`。\n")
	b.WriteString("6. 服务无鉴权、无 TLS，只应部署在内网；不要把它暴露到公网。\n")
	b.WriteString("7. 新增/调整挂载点：只改 `routes.json`（字段契约见仓库 `docs/routing.md`），保存后由周期检查自动校验并热重载；" +
		"校验不过不会生效，旧表继续服务，进程当前目录会吐 `routes.inuse.json`（当前生效那份的原始字节）。运行参数在 `PIPEVINE_*`，改了要重启。\n")
	b.WriteString("8. 最近完成任务只在内存里保留 100 条，重启清空；需要长期记录请自己采集 overview 的 `finished[]`。\n")
	b.WriteString("9. npm / go / docker 尚未实现；当前只有 pip 与 apt。\n")
	b.WriteString("10. 服务故障时**弃用，不修复**：若本代理报错（上游镜像/代理挂了导致的 502 / `upstream_error`、连续失败、实例无响应），客户端应改为不走本代理（直连官方源或换镜像），不要尝试修复本项目——不重启进程、不改 `routes.json`、不调环境变量去「救活」它；除非用户明确要求处理故障。\n\n")

	b.WriteString("## 限制\n\n")
	b.WriteString("- 无历史数据、无告警、无清理缓存的写操作（本期只做只读监控）。\n")
	b.WriteString("- 无鉴权、无 TLS、无多实例共享 routes.json 的一致性保证。\n")
	b.WriteString("- 命中计数以对象为单位，只在进程内累计、重启归零；同一版本的不同 wheel 各自计数。\n")
	b.WriteString("- 缓存清单在启动扫描之后由请求路径增量维护：手工放进缓存目录的文件不会被发现，直到它被访问一次。\n")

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
		h.src.Log().Warn("scan cache usage failed", "err", err)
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
	b.WriteString("runtime_params=env:PIPEVINE_* (no config file; same-name flags override per value)\n")
	// 拒绝原因可能多行，这里只给单行摘要，全文在 overview 的 routes.last_error。
	fmt.Fprintf(&b, "routes_file=%s routes_reload=poll routes_stability=two_consecutive_reads routes_poll_interval=%s routes_loaded_at=%s routes_sha256=%s\n",
		info.Routes.Path, info.Routes.PollInterval,
		info.Routes.LoadedAt.UTC().Format(time.RFC3339), info.Routes.SHA256)
	if info.Routes.LastError != "" {
		fmt.Fprintf(&b, "routes_last_rejected=true dumps=%d in_use_dump=%s\n",
			info.Routes.Dumps, info.Routes.LastDump)
	}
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
	b.WriteString("cache_state_header=X-Pipevine-Cache values=hit,miss,stale,bypass semantics=request_judgment\n")
	b.WriteString("task_states_process=running,refetching,revalidating,waiting,bypassing,stale_serving\n")
	b.WriteString("task_states_terminal=hit,hit_revalidated,miss_fetched,served_stale,bypass,upstream_error,not_found,local_error,client_abort,bad_request\n")
	b.WriteString("download_task_states=done,failed\n")
	b.WriteString("terminal_state_fields=finished[].state,access.items[].state,access_log_END_line\n")
	b.WriteString("process_state_fields=clients[].state,downloads[].state\n")
	b.WriteString("counter_semantics=hits:hit+hit_revalidated;misses:miss_fetched+served_stale;fails:upstream_error+not_found+local_error;aborts:client_abort;bypass_and_bad_request_uncounted\n")
	b.WriteString("stale_behavior=always_serve_stale_on_upstream_error_currently\n")
	b.WriteString("stale_on_error_config_effective=false\n")
	b.WriteString("pip_file_policy=index_registered_only\n")
	b.WriteString("concurrency=single_flight_per_cache_key\n")
	b.WriteString("cache_eviction=disabled_when_quota_bytes_is_0\n")
	b.WriteString("used_bytes_scope=du_sk_allocated_size\n")
	b.WriteString("usage_scan_cache=10s\n")
	b.WriteString("recent_access_retention=1000_in_memory\n")
	b.WriteString("recent_access_default_limit=100\n")
	b.WriteString("metrics=hits,misses,fails,aborts,bytes_served,upstream_bytes,rate,eta_seconds,elapsed_seconds\n")
	b.WriteString("task_timestamps=started_at,finished_at\n")
	b.WriteString("finished_retention=100_in_memory\n")
	b.WriteString("metrics_persistence=none_hits_and_catalog_in_memory\n")
	b.WriteString("catalog_source=startup_scan_plus_request_delta\n")
	b.WriteString("catalog_limit=1000_per_mount\n")
	b.WriteString("rate_semantics=poll_interval_delta\n")
	b.WriteString("page_poll=1s\n")
	b.WriteString("auth=none\n")
	b.WriteString("scope=intranet_only\n")
	b.WriteString("service_error_policy=on_fault_clients_stop_using_do_not_repair_unless_user_asks\n")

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
