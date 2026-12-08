# 监控后台（只读）

日期：2026-12-08 · 状态：已实现（M6 的只读部分）

监控后台与数据面共用同一个监听端口，挂在 `/admin/` 下；另在根路径提供 `/llms.txt` 与 `/capabilities.txt`。它只读：除既有的 `POST /admin/routes/reload` 外没有任何写操作，也不参与缓存主路径。

## 1. 入口

| 路径 | 内容 |
|---|---|
| `GET /admin/` | HTML 监控页，概览每 2 秒轮询、缓存清单每 15 秒刷新；含最近完成 20 条 |
| `GET /admin/api/overview` | 实时任务、挂载点用量、本次运行计数（JSON） |
| `GET /admin/api/catalog?mount=<挂载点>` | 指定挂载点的缓存对象清单（JSON）；不写 `mount` 返回全部 |
| `GET /llms.txt` | 面向 AI 的项目使用说明（按当前配置动态生成） |
| `GET /capabilities.txt` | 机器可读能力清单（键值行） |
| `POST /admin/routes/reload` | 重读 `routes.json`；校验失败保留旧表并返回 400 |

- 只接受 `GET / HEAD`（reload 只接受 POST），其余方法返回 405。
- 所有响应 `Cache-Control: no-store`。
- 后台请求不写访问日志，避免 2 秒一次的轮询把包流量日志淹没；后台自身的错误用 WARN 日志记录。
- 同端口意味着 Docker 不需要新增端口映射，也不需要独立进程；后台代码与数据面在同一个二进制里，但 handler 独立，后台故障不影响缓存主路径。
- 表格里的 User-Agent、请求 URI、缓存键、上游地址、缓存目录等长字段压成单行省略，悬停显示完整内容。

## 2. 数据来源

| 数据 | 来源 | 说明 |
|---|---|---|
| 正在进行的客户端请求 | `internal/stats` 进程内任务表 | 请求进入时登记，响应结束时移出活跃表并进入最近完成 |
| 正在进行的上游下载 | `internal/fetch.Downloader` + `internal/stats` | 按缓存键单飞；结束时移出活跃表并进入最近完成 |
| 客户端字节数 | `httpx.Recorder` 的原子计数器 | 监控页可并发读取，不阻塞 `Write` |
| 上游字节数 | `fetch.Download` 已写入磁盘的字节数 | 不读响应体副本，不额外占内存 |
| 挂载点用量 / 配额 | `cache.Alias.DirUsage()` 目录扫描 / `Quota()` | 扫描结果缓存 10 秒，包含所有文件与目录项 |
| 对象清单 | 扫描 `cache.Alias` 目录 + `.pvmeta` | 扫描结果缓存 15 秒 |
| 对象命中次数 | 对象的 `.pvmeta` 的 `hits` 字段 | 进程内累加后每 10 秒合并写入 |
| 本次运行命中 / 未命中 | `internal/stats` 计数器 | 进程启动后累计，重启归零 |
| 最近完成的任务 | `internal/stats` 完成列表 | 客户端与上游下载合计保留最近 20 条，进程内，重启清空 |

## 3. 指标口径

### 3.1 速率与剩余时间

- 速率在监控页每次轮询时计算：`(本次字节 - 上次字节) / 两次采样间隔`。
- 第一次采样没有历史增量，用「开始至今的平均速率」兜底，避免刚打开页面全是 0。
- 没人打开页面时不产生采样，也不启动后台定时器。
- 剩余时间 `eta_seconds = (total - bytes) / rate`；`total` 未知或速率为 0 时为负数（页面显示 `—`）。
- 因此页面上的速率是**轮询间隔内的瞬时值**，不是长期平均，也不构成历史曲线。
- 已完成任务的 `rate` 改为**全程平均速率**（总字节 / 总耗时），因为任务已经结束，没有“两次采样”可言。

### 3.2 任务

- **客户端任务**：一个 HTTP 请求一条。`client` 是 TCP 对端 IP（不做 X-Forwarded-For 解析），`agent` 是 User-Agent，`label` 是 pip 的 `包名@版本` 或 apt 的仓库内路径，`uri` 是完整请求路径。
- **上游下载任务**：一个缓存键一条。同一对象的并发请求共享一条下载（单飞），因此可能同时有多个客户端任务、但只有一个下载任务。
- 客户端中途断开后，下载仍在后台完成并入缓存（设计取舍，见 `design.md` 15.5），所以页面上可能出现「没有客户端任务、但仍有下载任务」。
- 任务结束（`Access.End` 或下载完成/失败）时记录 `finished_at`，并进入「最近完成」列表；客户端任务与上游下载合计只保留最近 20 条，按完成时间倒序，只存在进程内，重启清空。
- 客户端完成状态为 `hit` / `miss` / `stale` / `bypass`（未走到缓存判定时记为 `done`）；上游下载成功记 `done`，失败记 `failed`。
- 挂载点的 `misses` 包含最终状态为 `miss` 与 `stale` 的请求：`stale` 也尝试过回源，只是失败后退回了旧副本；这样「命中 + 未命中」能对上客户端任务数。
- `stale` 当前是无条件行为：上游失败且本地有旧副本就返回旧副本；`routes.json` 的 `stale_on_error` 字段已解析，但代码尚未按它分支（见 `design.md` 15.2）。

### 3.3 命中次数

- 每次命中调用 `cache.Alias.Touch`，内存里累加；后台协程每 10 秒把增量合并进对象的 `.pvmeta`。
- 进程退出时 `Server.Close` 会再刷一次；`kill -9` 最多丢最后 10 秒的计数。
- 对象被配额淘汰或手工删除时，`.pvmeta` 一起删除，命中次数随之消失。
- 可变对象刷新（200 覆盖）时保留原有命中数；304 只刷新 `fetched_at`。
- 监控页显示的是已落盘值，最多比实时值晚约 10 秒。

### 3.4 占用与配额

- `used_bytes` 由 `cache.Alias.DirUsage()` 扫描整个挂载点目录得到，口径类似 `du -sb`：统计目录内所有条目（缓存对象、`.pvmeta`、`_maps`、`_tmp/` 中正在下载的文件、目录本身）的表观大小。
- 扫描结果缓存 10 秒：页面每 2 秒轮询，但不会每 2 秒 walk 一遍缓存盘；两次刷新之间显示的是上一次扫描值。
- 用量不是增量维护值，落盘、删除、下载中的临时文件增长都会在下一轮扫描中体现。
- `quota_bytes` 为 0 表示不限制；非 0 时按最近访问时间（mtime，近似 LRU）淘汰。
- 淘汰仍使用 `Alias.Used()` 的增量账，与监控页展示的目录扫描值是两套口径；监控页不参与配额计算。
- 淘汰单位是**缓存对象**（当前实现）；pip 目标态的「按版本目录淘汰」尚未落地，见 `cache.md`。

### 3.5 对象清单

- 清单由 `cache.Alias.Objects()` 扫描得到：排除 `_tmp/`、`.pvmeta`、`.pvmeta.tmp`。
- pip 对象的 `label` 由 `pip.Label` 推导：索引页 `_index/six/index.html` → `six@*`，wheel → `six@1.5.0`；`_maps/` 标为 `internal`。
- apt 对象按后缀分类：`InRelease` / `Release` / `Packages*` / `Sources*` / `.gpg` / `.asc` 为 `metadata`，`.deb` / `.udeb` 为 `package`，其余为 `file`。
- `kind` 取值：`index`、`file`、`metadata`、`package`、`internal`。
- 每个挂载点另给一份按包聚合的 `packages[]`：包名、真实版本数（不含索引页的 `*`）、对象数、总大小、命中总数、最近访问。空包名（apt 仓库元数据、pip 的 `_maps`）归到 `(未归类)`。
- 扫描失败（目录不可读、`WalkDir` 出错）返回 500，不返回半份清单；单个 `.pvmeta` 损坏只在对象上标 `meta_error`，对象本身仍然展示。
- 页面最多渲染 1000 行（按大小降序），超出时提示用搜索或类型过滤收窄；接口本身不截断。

## 4. `/admin/api/overview`

请求：

```bash
curl -s http://127.0.0.1:6181/admin/api/overview
```

响应（节选）：

```json
{
  "now": "2026-12-08T18:02:28+08:00",
  "started_at": "2026-12-08T18:01:20+08:00",
  "uptime_seconds": 68,
  "listen": ":6181",
  "cache_dir": "/app/cache",
  "cache_total_bytes": 0,
  "bandwidth": 204800,
  "totals": {
    "used_bytes": 942757,
    "quota_bytes": 0,
    "quota_limited": false,
    "client_tasks": 1,
    "download_tasks": 2,
    "client_rate": 32728,
    "download_rate": 65992,
    "hits": 0,
    "misses": 1,
    "bytes_served": 973844,
    "upstream_bytes": 1021239
  },
  "mounts": [
    {
      "path": "/pip/pypi/",
      "protocol": "pip",
      "id": "pypi",
      "dir": "/app/cache/pip/pypi",
      "used_bytes": 942757,
      "quota_bytes": 0,
      "upstreams": ["https://pypi.org/simple/"],
      "metadata_ttl": "5m0s",
      "stale_on_error": false,
      "fallback_on_not_found": false,
      "objects": -1,
      "hits": 0,
      "misses": 1,
      "bytes_served": 973844,
      "upstream_bytes": 1021239,
      "client_tasks": 1,
      "download_tasks": 2,
      "client_rate": 32728,
      "download_rate": 65992
    }
  ],
  "clients": [
    {
      "id": 3,
      "kind": "client",
      "mount": "/pip/pypi/",
      "client": "127.0.0.1",
      "agent": "curl/7.81.0",
      "uri": "/pip/pypi/packages/.../numpy-1.5.1-....whl",
      "label": "numpy@1.5.1",
      "key": "packages/.../numpy-1.5.1-....whl",
      "upstream": "",
      "state": "miss",
      "started_at": "2026-12-08T18:02:23+08:00",
      "elapsed_seconds": 5.1,
      "bytes": 167739,
      "total": 10720015,
      "rate": 32728,
      "eta_seconds": 322.4
    }
  ],
  "downloads": [],
  "finished": [
    {
      "id": 2,
      "kind": "download",
      "mount": "/pip/pypi/",
      "client": "127.0.0.1",
      "agent": "pip/24.0",
      "uri": "/pip/pypi/six/",
      "label": "six@*",
      "key": "_index/six/index.html",
      "upstream": "https://pypi.org/simple/",
      "state": "done",
      "started_at": "2026-12-08T18:00:34+08:00",
      "finished_at": "2026-12-08T18:00:35+08:00",
      "elapsed_seconds": 0.908,
      "bytes": 16337,
      "total": 16337,
      "rate": 17992,
      "eta_seconds": 0
    }
  ]
}
```

字段说明：

- `mounts[].objects`：`-1` 表示还没有扫描过该挂载点；扫描后会显示上一次扫描的数量（可能已过期）。
- `mounts[].hits` / `misses` / `bytes_served` / `upstream_bytes`：本次进程启动后的累计值。
- `mounts[].client_tasks` / `download_tasks` / `client_rate` / `download_rate`：当前活跃任务数与合计速率。
- `clients[].state`：`running`（进行中）、`hit`、`miss`、`stale`、`bypass`。
- `clients[].total`：上游声明的 `Content-Length`；索引页流式改写等场景未知时为 `-1`。
- `finished[]`：最近完成的任务，客户端与上游下载合计最多 20 条，按 `finished_at` 倒序；字段与进行中任务相同，另有 `finished_at`，`rate` 为全程平均速率。
- `downloads[]` 的字段与 `clients[]` 相同，`client` 是首个发起该缓存键请求的客户端。

## 5. `/admin/api/catalog`

请求：

```bash
curl -s 'http://127.0.0.1:6181/admin/api/catalog?mount=/pip/pypi/'
```

响应（节选）：

```json
{
  "generated_at": "2026-12-08T18:02:28+08:00",
  "mounts": [
    {
      "path": "/pip/pypi/",
      "protocol": "pip",
      "dir": "/app/cache/pip/pypi",
      "used_bytes": 35738,
      "quota_bytes": 0,
      "object_count": 3,
      "total_bytes": 35738,
      "packages": [
        {"name": "six", "versions": 1, "objects": 2, "size": 24523, "hits": 2, "last_access": "2026-12-08T18:00:43+08:00"},
        {"name": "(未归类)", "versions": 0, "objects": 1, "size": 11215, "hits": 0, "last_access": "2026-12-08T18:00:35+08:00"}
      ],
      "objects": [
        {
          "key": "_index/six/index.html",
          "label": "six@*",
          "package": "six",
          "version": "*",
          "kind": "index",
          "size": 16337,
          "hits": 1,
          "last_access": "2026-12-08T18:00:35+08:00",
          "fetched_at": "2026-12-08T18:00:35+08:00",
          "upstream": "https://pypi.org/simple/",
          "mutable": true
        }
      ]
    }
  ]
}
```

示例数值仅示意；真实 `used_bytes` 会包含 `.pvmeta`、`_maps`、`_tmp/` 与目录项，通常大于 `total_bytes`。

- `mount` 必须是当前 `routes.json` 里的挂载点，否则 400。
- `packages[]` 是按包名聚合的汇总；`hits` 为该包所有对象命中数之和，索引页的命中也会计入对应包。
- `total_bytes` 是清单里对象大小之和（不含 `.pvmeta` 与 `_tmp/`）；`used_bytes` 是目录扫描的实际占用（含 `.pvmeta`、`_maps`、`_tmp/` 与目录项），因此通常大于 `total_bytes`。
- `hits` 为 `.pvmeta.hits` 的已落盘值。
- `meta_error` 只在 `.pvmeta` 损坏时出现。

## 6. llms.txt 与 capabilities.txt

两者都由当前 `routes.json` 与运行参数动态生成，不内置上游地址：

- `/llms.txt`：Markdown，说明项目是什么、当前挂载点与客户端命令、缓存语义、监控接口、数据口径、给 AI 的使用规则与限制。
- `/capabilities.txt`：键值行，包含 `service`、`api_version`、`mount=...` 列表、`endpoint=...`、缓存头语义、计数持久化方式与鉴权范围；适合程序解析。

修改挂载点或配额后，两者随 `routes.json` 热重载自动变化，不需要改代码。

## 7. 实现位置

| 文件 | 改动 |
|---|---|
| `internal/stats/stats.go`（新增） | 活跃任务、挂载点计数、速率采样与快照 |
| `internal/admin/admin.go`（新增） | 路径分发、overview / catalog / reload 接口 |
| `internal/admin/catalog.go`（新增） | 缓存对象扫描、包名分类、扫描结果缓存 |
| `internal/admin/docs.go`（新增） | llms.txt / capabilities.txt 生成 |
| `internal/admin/page.html` + `page.go`（新增） | 监控页静态外壳（`go:embed`） |
| `internal/httpx/access.go`、`recorder.go` | 请求任务埋点、原子字节计数、命中计数 |
| `internal/fetch/download.go` | 上游下载任务登记、进度与状态 |
| `internal/cache/store.go` | `Objects()` 扫描、命中计数落盘、`_maps` 用量补账 |
| `internal/server/server.go` | `/admin/*`、`/llms.txt`、`/capabilities.txt` 路由与 `admin.Source` 实现 |

## 8. 明确不做

- 独立端口 / 独立进程：同端口已能满足「后台挂掉不影响数据面」，且 Docker 不需要新增映射。
- 鉴权：沿用「能进入内网即视为可信」；需要更强边界时在反向代理层加认证，不在本项目内置。
- 历史曲线与告警：页面只显示当前快照；需要长期数据请自行采集 overview 接口。
- 最近完成任务只在内存里保留 20 条，重启清空；不做持久化，也不做完整审计日志。
- 目录占用按 10 秒缓存展示，不是实时值；需要精确瞬时占用请直接对 `cache_dir` 执行 `du`。
- 清理缓存、修改路由的写操作：除既有 reload 外不提供；`routes.json` 的 PUT / validate 仍是设计稿（见 `routing.md` 第 8 节）。
- X-Forwarded-For 解析：客户端 id 取 TCP 对端，避免伪造。
- 容器磁盘剩余容量：页面只展示目录扫描用量与配额，不读取宿主机文件系统总量（容量由使用者管理）。
