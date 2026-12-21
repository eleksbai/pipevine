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

// serveLlms 输出面向客户端 Agent 的接入说明：只写用途、配置方法与使用提示。
// 挂载点与命令按当前生效的 config.json 动态生成；服务端自己的配置与内部机制
// 不写在这里——客户端用不到，写多了只会稀释真正要紧的几条规则。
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

	mounts := h.src.Mounts()
	sortMounts(mounts)
	base := baseURL(r)
	trusted := trustedHost(r.Host)

	var b strings.Builder
	b.WriteString("# Pipevine\n\n")
	b.WriteString("> pip / apt 包缓存代理：客户端把请求配到这里——本地副本有效直接返回，未命中自动回源并落盘。无鉴权，仅 HTTP。\n\n")
	b.WriteString("机器可读能力清单见 `GET /capabilities.txt`。\n\n")

	b.WriteString("## 接入拉包\n\n")
	fmt.Fprintf(&b, "实例地址：`%s`\n\n", base)
	b.WriteString("| 挂载点 | 协议 | 上游 | 客户端配置 |\n|---|---|---|---|\n")
	for _, m := range mounts {
		var usage string
		switch m.Protocol {
		case config.ProtocolPip:
			usage = fmt.Sprintf("pip install --index-url %s%s --trusted-host %s <包名>", base, m.Path, trusted)
		case config.ProtocolApt:
			usage = fmt.Sprintf("deb %s%s <发行版代号> [组件...]（平铺仓库写 /）", base, m.Path)
		}
		fmt.Fprintf(&b, "| `%s` | %s | %s | `%s` |\n", m.Path, m.Protocol, upstreamCell(m.Bases), usage)
	}
	b.WriteString("\n")

	// Dockerfile 示例：路径取本实例第一个 pip / apt 挂载点，可直接复制运行。
	if apt, pip := exampleMounts(mounts); apt != nil || pip != nil {
		b.WriteString("### Dockerfile 示例（build-arg `PIPEVINE_BASE` 控制开关）\n\n")
		b.WriteString("```dockerfile\n")
		b.WriteString("FROM python:3.12-slim\n")
		b.WriteString("ARG PIPEVINE_BASE=\"\"\n")
		b.WriteString("# 不传该参数就直连官方源；走缓存：docker build --build-arg PIPEVINE_BASE=http://<本实例 host:port> .\n")
		b.WriteString("# 挂载地址统一为 $PIPEVINE_BASE/<挂载点>\n")
		if apt != nil {
			b.WriteString(aptDockerfileExample(apt))
		}
		if pip != nil {
			// pip 段：临时参数，不落任何全局配置
			b.WriteString("# pip：临时配置，安装时现给参数，不写全局配置；不传参数直连官方源\n")
			b.WriteString("RUN if [ -n \"$PIPEVINE_BASE\" ]; then \\\n")
			fmt.Fprintf(&b, "      PVH=\"${PIPEVINE_BASE#*://}\" && PVH=\"${PVH%%%%/*}\" && PVH=\"${PVH%%%%:*}\" && pip install --index-url \"$PIPEVINE_BASE%s\" --trusted-host \"$PVH\" <pip包>; \\", pip.Path)
			b.WriteString("\n")
			b.WriteString("    else \\\n")
			b.WriteString("      pip install <pip包>; \\\n")
			b.WriteString("    fi\n")
		}
		b.WriteString("```\n\n")
	}

	b.WriteString("## 使用提示\n\n")
	b.WriteString("1. **直接接入，不要探测**：拿到地址就写进客户端配置（构建脚本约定用 `PIPEVINE_BASE` 开关：有值则拼 `$PIPEVINE_BASE/<挂载点>`，未设直连官方源），不要先发测试请求、试装小包或 ping 验证可用性。\n")
	b.WriteString("2. **报错即弃用，不修复**：本代理 502、连续失败或无响应时，客户端改直连官方源即可；不要重启进程、改配置或调环境变量去救它，除非用户明确要求处理故障。\n")
	b.WriteString("3. 想确认是否走了缓存：读响应头 `X-Pipevine-Cache`（`hit` / `miss` / `stale` / `bypass`），不要用延迟或状态码猜。\n\n")
	b.WriteString("监控是给人看的，程序只需要 `GET /admin/api/overview`（JSON 取数，内存数据重启归零）。\n")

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
	b.WriteString("description=pip/apt 包缓存代理；首次回源并落盘，后续命中本地\n")
	fmt.Fprintf(&b, "listen=%s\n", info.Listen)
	fmt.Fprintf(&b, "cache_dir=%s\n", info.CacheDir)
	fmt.Fprintf(&b, "cache_total_bytes=%d\n", info.CacheTotalBytes)
	b.WriteString("runtime_params=env:PIPEVINE_* (frozen at start; same-name flags override per value)\n")
	fmt.Fprintf(&b, "config_file=config.json factory_path=%s sections=routes,proxy reload=poll stability=two_consecutive_reads\n",
		info.Config.FactoryPath)
	// 拒绝原因可能多行，这里只给单行摘要，全文在 overview 的 config.last_error。
	fmt.Fprintf(&b, "config_path=%s config_poll_interval=%s config_loaded_at=%s config_sha256=%s config_proxy=%s\n",
		info.Config.Path, info.Config.PollInterval,
		info.Config.LoadedAt.UTC().Format(time.RFC3339), info.Config.SHA256, info.Config.Proxy)
	if info.Config.LastError != "" {
		fmt.Fprintf(&b, "config_last_rejected=true dumps=%d in_use_dump=%s\n",
			info.Config.Dumps, info.Config.LastDump)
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
	b.WriteString("endpoint=GET /admin/ content_type=text/html auth=none read_only=true audience=humans agents_use=llms.txt,capabilities.txt,admin_api_json\n")
	b.WriteString("endpoint=GET /admin/api/overview content_type=application/json auth=none read_only=true\n")
	b.WriteString("endpoint=GET /admin/api/access content_type=application/json auth=none read_only=true params=mount,limit\n")
	b.WriteString("endpoint=GET /admin/api/catalog content_type=application/json auth=none read_only=true params=mount\n")
	b.WriteString("endpoint=GET /llms.txt content_type=text/plain auth=none read_only=true\n")
	b.WriteString("endpoint=GET /capabilities.txt content_type=text/plain auth=none read_only=true\n")
	b.WriteString("endpoint=POST /admin/config/reload content_type=text/plain auth=none write=true semantics=reload_config_json\n")
	b.WriteString("endpoint=GET /admin/config content_type=application/json auth=none read_only=true returns=in_use_config_bytes\n")
	b.WriteString("endpoint=PUT /admin/config content_type=application/json auth=none write=true semantics=validate_then_atomic_overwrite_then_apply body_limit_bytes=1048576\n")
	b.WriteString("endpoint=GET /admin/config/default content_type=application/json auth=none read_only=true returns=factory_config_json\n")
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
	b.WriteString("service_error_policy=on_fault_clients_stop_using_do_not_repair_unless_user_asks\n")
	b.WriteString("client_adoption=configure_directly_no_prevalidation_probes gate_variable=PIPEVINE_BASE gate_mount_url=$PIPEVINE_BASE/<mount_path> unset_means_direct_upstream\n")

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

// upstreamCell 把挂载点的有序上游拼成表格单元（反引号包裹，<br> 分隔）。
func upstreamCell(bases []string) string {
	cells := make([]string, 0, len(bases))
	for _, u := range bases {
		cells = append(cells, fmt.Sprintf("`%s`", u))
	}
	return strings.Join(cells, "<br>")
}

// exampleMounts 返回第一个 apt 与第一个 pip 挂载点，供 Dockerfile 示例取用（入参已排序）。
func exampleMounts(mounts []Mount) (apt, pip *Mount) {
	for i := range mounts {
		switch mounts[i].Protocol {
		case config.ProtocolApt:
			if apt == nil {
				apt = &mounts[i]
			}
		case config.ProtocolPip:
			if pip == nil {
				pip = &mounts[i]
			}
		}
	}
	return apt, pip
}

// aptDockerfileExample 生成 apt 段：备份源文件 → 替换地址 → update/install → 还原。
//
// 换的是源文件里的地址字符串，不是另写一份源：deb822（URIs:）与单行（deb http://）
// 两种写法都命中，发行版代号与组件保持镜像原样；循环扫 sources.list 与 sources.list.d/
// 下的全部文件，只有本挂载点上游列出的地址会被替换，其余地址原样留着。
// 装完还原源文件，代理地址只存在于构建期。sed 表达式由该挂载点的有序上游生成。
func aptDockerfileExample(m *Mount) string {
	var b strings.Builder
	b.WriteString("# apt：只换源文件里的地址（deb822 的 URIs: 与单行 deb 都命中），代号与组件保留镜像原样；装完还原，代理不进镜像\n")
	b.WriteString("# 其它 apt 挂载点同理：把上表「上游」列的地址换成 ${PIPEVINE_BASE} + 对应挂载点；表里没有的地址原样直连\n")
	b.WriteString("RUN set -eux; \\\n")
	b.WriteString("    cp -a /etc/apt/sources.list.d /tmp/apt-sources.d; \\\n")
	b.WriteString("    if [ -f /etc/apt/sources.list ]; then cp -a /etc/apt/sources.list /tmp/apt-sources.list; fi; \\\n")
	b.WriteString("    if [ -n \"$PIPEVINE_BASE\" ]; then \\\n")
	b.WriteString("        for F in /etc/apt/sources.list /etc/apt/sources.list.d/*; do \\\n")
	b.WriteString("            if [ -f \"$F\" ]; then sed -i \\\n")
	for _, base := range m.Bases {
		fmt.Fprintf(&b, "                -e \"s|%s/*|${PIPEVINE_BASE}%s|g\" \\\n",
			sedLiteral(strings.TrimRight(base, "/")), m.Path)
	}
	b.WriteString("                \"$F\"; fi; \\\n")
	b.WriteString("        done; \\\n")
	b.WriteString("    fi; \\\n")
	b.WriteString("    apt-get update; \\\n")
	b.WriteString("    apt-get install -y --no-install-recommends <deb包>; \\\n")
	b.WriteString("    rm -rf /var/lib/apt/lists/*; \\\n")
	b.WriteString("    rm -rf /etc/apt/sources.list.d; mv /tmp/apt-sources.d /etc/apt/sources.list.d; \\\n")
	b.WriteString("    if [ -f /tmp/apt-sources.list ]; then mv /tmp/apt-sources.list /etc/apt/sources.list; fi\n")
	return b.String()
}

// sedLiteral 转义上游地址里的 sed 基本正则特殊字符，保证按字面匹配。
func sedLiteral(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\', '.', '*', '[', '^', '$', '|':
			b.WriteByte('\\')
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
