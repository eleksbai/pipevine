# 监控后台

日期：2026-12-19 · 状态：已实现（M6 的监控与配置读写部分）

监控后台与数据面共用同一个监听端口，根路径 `/` 与 `/admin/` 是同一个监控页（不跳转）；另在根路径提供 `/llms.txt` 与 `/capabilities.txt`。数据面只读，后台除了既有的 `POST /admin/config/reload`，现在还提供**配置读写**（读生效那份、整份覆写保存、读出厂那份）——它能改线上行为，且无鉴权，暴露范围由部署方把关。后台不参与缓存主路径：handler 独立，故障只影响页面与这些接口。

## 1. 入口

| 路径 | 内容 |
|---|---|
| `GET /`、`GET /admin/` | HTML 监控页（**给人看**；Agent 不解析页面 HTML，机器入口是 `/llms.txt`、`/capabilities.txt` 与下面的 JSON 接口）：最近任务、挂载点与包列表；顶栏唯一的齿轮按钮打开设置面板（见第 7 节）；任务每 1 秒轮询，包列表每 15 秒刷新 |
| `GET /admin/api/overview` | 实时任务、挂载点用量、配置生效状态、本次运行计数（JSON） |
| `GET /admin/api/access?limit=<n>&mount=<挂载点>` | 最近访问（JSON）；内存保留最近 1000 条，默认 100，最大 1000 |
| `GET /admin/api/catalog?mount=<挂载点>` | 指定挂载点的缓存对象清单（JSON）；不写 `mount` 返回全部。对象按最近访问降序，单挂载点最多 1000 条，计数为全量 |
| `GET /llms.txt` | 面向客户端 Agent 的接入说明（按当前配置动态生成）；含接入约定：**直接写进客户端配置、不做探测/试装等预验证**，是否走缓存由部署方变量（约定 `PIPEVINE_BASE`，挂载地址 = `$PIPEVINE_BASE/<挂载点>`）控制，变量为空即直连官方源 |
| `GET /capabilities.txt` | 机器可读能力清单（键值行） |
| `POST /admin/config/reload` | 手动重读 `config.json`（日常改动由每 1 秒的内容检查自动生效，这条用来立即生效或拿错误列表）；校验失败保留旧表、返回 400，并把当前生效那份吐成 `config.inuse.json` |
| `GET /admin/config` | 当前**生效**那份 `config.json` 的原始内容 `{path, content}`（不是磁盘那份，磁盘上可能正躺着被拒绝的新内容） |
| `PUT /admin/config` | 请求体 `{"content": "<整份 JSON>"}`（上限 1 MiB）→ 校验 → 备份 `config.json.bak` → 原子写盘 → 立即应用，返回 `{path, mounts, proxy}`；校验不过 400 列出全部定位错误且磁盘不动；写盘/应用失败 500 |
| `GET /admin/config/default` | 出厂那份 `config.json`（默认路径，忽略 flag 与环境变量），供面板「加载默认配置」 |

- 只接受 `GET / HEAD`；reload 只接受 POST；`/admin/config` 接受 `GET / HEAD / PUT`——方法不对一律 405 并带 `Allow` 头。
- 所有响应 `Cache-Control: no-store`。
- 后台请求不写访问日志，避免页面轮询（任务 1 秒、包列表 15 秒）把包流量日志淹没；后台自身的错误用 WARN 日志记录。
- 同端口意味着 Docker 不需要新增端口映射，也不需要独立进程；后台代码与数据面在同一个二进制里，但 handler 独立，后台故障不影响缓存主路径。
- 长字段一律单行省略，不换行撑高行：最近任务与包列表的挂载点、包、资源列改为点击展开可复制浮层（见 3.2），挂载点表格的数值单元格与表头说明仍用 `title` 悬停提示。
- 挂载点表格固定为协议、挂载点、占用/配额、包数、命中/未命中（单元格只放两个数，完整「命中 · 未命中 · 失败 · 断开」放悬停提示）、下发/回源、TTL、404 策略、旧副本回退（stale_on_error，尚未生效，表头悬停看说明）、上游与三个无标题操作列（前两个是带复制图标的「源站直连」「使用缓存」按钮，第三个是普通「使用说明」按钮）；运行数据每列一项、单元格只放数值；除上游外各列单行完整展示。上游单元格每个上游一行、超长截断，点击单元格在下方展示完整内容；点击「使用说明」向左上方展开说明面板，命令行单行展示、不折行；点击空白处或按 Esc 关闭。
- 顶部概览卡固定为缓存占用、命中/未命中（命中率 = 命中 / (命中 + 未命中 + 失败)，第二行小字追加失败与断开计数，为 0 时不显示）、在途任务三张：挂载点数量与缓存根目录写在页面顶部说明行，该行的「更新」与「缓存根」之后追加一段 `配置 <path> 生效 <time>`——说的是进程正在用的那份 `config.json`（每 1 秒按路径重读一次，连续两轮内容一致才采纳）。最近一次重载被拒绝时整行转成警示色，悬停提示给全：拒绝原因全文（可能多行）、当前生效配置被吐成的 `config.inuse.json` 路径、累计拒绝次数；没被拒绝时悬停显示生效内容的 sha256 与检查周期。下方挂载点表已给出每个挂载点的信息，不再重复成卡。

## 2. 数据来源

| 数据 | 来源 | 说明 |
|---|---|---|
| 正在进行的客户端请求 | `internal/stats` 进程内任务表 | 请求进入时登记，响应结束时移出活跃表并进入最近完成 |
| 正在进行的上游下载 | `internal/fetch.Downloader` + `internal/stats` | 按缓存键单飞；结束时移出活跃表并进入最近完成 |
| 客户端字节数 | `httpx.Recorder` 的原子计数器 | 监控页可并发读取，不阻塞 `Write` |
| 上游字节数 | `fetch.Download` 已写入磁盘的字节数 | 不读响应体副本，不额外占内存 |
| 挂载点用量 / 配额 | `cache.Alias.DirUsage()`（`du -sk`）/ `Quota()` | 扫描结果缓存 10 秒，包含所有文件与目录项 |
| 配置生效状态 | `internal/server` 的 reload 状态（`configStatus`，随热重载整体替换） | 生效时间、内容 sha256、正在生效的回源代理（密码脱敏）、最近一次拒绝的原因与落盘证据；纯内存，重启回到启动时那一份 |
| 配置内容本身 | `GET /admin/config` 取 `loaded.raw`（启动或应用时留下的原始字节）；`GET /admin/config/default` 取 `config.FactoryConfigPath()` | 面板表单的初值来自前者，绝不用 overview 的脱敏代理串回填（那会把密码写成 `******`） |
| 磁盘容量 / 可用空间 | `syscall.Statfs(缓存目录)` | 每次 overview 请求实时读取，不缓存；`free_bytes` 取非特权可用空间 |
| 对象清单 | `cache.Alias` 的内存清单 | 启动时扫描一次目录，之后由写入 / 命中 / 删除 / 淘汰增量维护；监控请求不扫盘 |
| 包列表 | `GET /admin/api/catalog` 的 `objects[]` | 按挂载点、包名、版本聚合缓存对象；pip 取 `file`，apt 取 `package`；命中数求和，最近访问取最大值；页面 15 秒刷新 |
| 最近访问（仅 API） | `internal/stats` 的进程内环形缓冲 | 每次对象访问结束时登记；保留最近 1000 条，重启清空；页面已不再展示 |
| 对象命中次数 | `cache.Alias` 内存清单 | 命中时累加，不写磁盘；重启归零 |
| 本次运行命中 / 未命中 / 失败 / 断开 | `internal/stats` 计数器 | 进程启动后累计，请求结束时按终态累加，重启归零 |
| 最近完成的任务 | `internal/stats` 完成列表 | 客户端与上游下载合计保留最近 100 条，进程内，重启清空 |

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
- **包列只显示包名版本或子资源名，绝不显示路径**：`label` 不含 `/`（如 `six@1.10.0`）时整段就是答案；`label` 为空（apt 客户端行、pip 根索引）或是 apt 的仓库内路径时取去掉尾部 `/` 后最后一段，`index.html` 统一写「索引页」。页面不复刻 Go 侧的 `describeKey` 一类口径函数，只做这一层截取，完整值在浮层里。
- **长字段用点击浮层而不是 `title` 提示**：挂载点、包、资源三列与包列表的包名/挂载点列被单行省略后，点击就地展开 `.cell-pop` 浮层，逐行列出「标签：完整值」并各带复制按钮；点浮层外、按 Esc 关闭，鼠标移开不关。浮层复用挂载点上游浮层那套 `openMountPop`（fixed 定位、按内容撑宽、超出视口翻转）；宽度封顶 `min(720px, 100vw - 24px)`——客户端 UA 与请求 URI 是一整行 JSON，纯 `max-content` 会把浮层撑到接近整屏宽、盖住两张表，长值改由 `word-break` 折行；`popCell` 收的是取值函数而不是值，所以内容在点击那一刻才取（任务行会被复用，传死值就把浮层冻在建行的那一帧），位置则是那一刻的快照——不跟随单元格移动。
- **上游下载任务**：一个缓存键一条。同一对象的并发请求共享一条下载（单飞），因此可能同时有多个客户端任务、但只有一个下载任务。
- 页面把 `clients[]`、`downloads[]` 与 `finished[]` 合并，按任务 `id` 去重，分成**两个 `<tbody>`**：进行中的任务单独一段钉在表头下方（`position: sticky`，偏移按表头实测高度由 JS 写入，窄屏表头隐藏即 0），滚动时不动；已完成段照常滚动。两组内部各自按 `started_at` 倒序；任务完成后不换行、不消失，只把状态从过程态改成终态，同时从钉住段移到已完成段。
- 进行中任务**不整行换底色**：只保留左侧 3px 色条提示与「速率」一列的加粗着色。钉住段的单元格必须自带不透明底色并提升层级（`background: var(--panel)` + `position: relative; z-index: 1`）——表格绘制顺序里行组背景排在后面行之下，只给 `<tbody>` 上底色会被滚上来的已完成行透过来的。
- **任务行按 `id` 复用，不整表重建**：一行拆成「骨架建一次（`buildTaskRow`）+ 每秒刷会动的格子（`updateTaskRow`）」，顺序错时才把那个节点 `insertBefore` 到该在的位置（`syncRows`），多余的尾巴删掉。整表重建会把正在读的行连文字选中一起打掉，也让浏览器的滚动锚定失去锚点。分界线（`split`）因此每次重判落点进行中的最后一行，不能像整表重建那样只写一次 `className`。
- **列宽按 1440 宽下左列的实测可用宽 1016 预算**：任务表固定列合计 884、挂载点表 948，剩下的给自适应列（资源 / 上游，两者都是单行省略 + 点击浮层）。「时间」「进度」「速率」「状态」是不换行的数字与状态词，宽度按最长渲染值取（`12-11 18:31:55`、`149.9 MB / 15.0 MB`、`本地读盘失败`）——窄一格就折行，行高从 44 涨到 64，可见行数砍掉三分之一。
- **「状态」列钉在右边缘**（`position: sticky; right: 0`，不透明底色 + 左侧分隔线，表头层级压过钉住的表头），这样在 1280 一档必须横向滚动时，唯一要盯的一列不会被推走；卡片布局（≤900）没有横向滚动，整条撤掉。
- **左列两块的高度按 6:5 分给任务表与挂载点表**，`flex` 的 basis 必须是 0——用 `auto` 时内容高做基数，几行就到底的静态挂载点表会把每秒在变的任务表压到只剩两行。
- 钉住段与已完成段之间画一条分割线（表格布局用最后一行单元格的 `inset 0 -2px` 阴影，卡片布局改为该行的 `border-bottom`，两种布局都只出现一条线）。
- 客户端中途断开后，下载仍在后台完成并入缓存（设计取舍，见 `design.md` 15.5），所以页面上可能出现「没有客户端任务、但仍有下载任务」。
- 任务结束（`Access.End` 或下载完成/失败）时记录 `finished_at`，并进入「最近完成」列表；客户端任务与上游下载合计只保留最近 100 条，按完成时间倒序，只存在进程内，重启清空。
- 状态词分两套。**过程态**只出现在进行中的行（`clients[]` / `downloads[]`）：`running`（已登记、还没判定）、`refetching`（本请求发起上游下载）、`revalidating`（副本过期，带 ETag 复验）、`waiting`（单飞复用他人下载）、`bypassing`（HEAD / Range / 条件请求透传）、`stale_serving`（上游失败，正在发旧副本）。
- **终态**出现在 `finished[]` 的客户端行、访问日志 `END` 行与最近访问：成功 `hit` / `hit_revalidated`（复验得 304，仍发本地副本）/ `miss_fetched` / `served_stale` / `bypass`，失败 `upstream_error` / `not_found` / `local_error` / `client_abort` / `bad_request`；取值规则见 [logging.md](logging.md)「END 行的终态词」。上游下载行不代表请求结果，只写那条下载本身的 `done` / `failed`。
- 计数在请求结束时定格，不在判定瞬间累加：`hits` = `hit` + `hit_revalidated`，`misses` = `miss_fetched` + `served_stale`（复验问过上游却没拿到新数据，算未命中，免得命中率虚高），`fails` = `upstream_error` + `not_found` + `local_error`，`aborts` = `client_abort`。`bypass` 与 `bad_request` 两边都不计，因此「命中 + 未命中 + 失败」只等于真正读过缓存对象的请求数，不再等于客户端任务数。
- 页面把过程态统一染蓝、终态按结果染绿 / 琥珀 / 红 / 灰，一眼可分「还在跑」与「跑成什么样」。
- `served_stale` 当前是无条件行为：上游失败且本地有旧副本就返回旧副本；`config.json` 的 `routes.mounts[i].stale_on_error` 字段已解析，但代码尚未按它分支（见 `design.md` 15.2）。

### 3.3 命中次数

- 命中数只在内存清单里累加：`cache.Alias.Touch` 给对应条目 `Hits++` 并把 `LastAccess` 置为当前时间，不写磁盘、不刷 mtime。
- 重启归零。对象被配额淘汰或显式删除时条目从清单移除，计数随之消失。
- 可变对象刷新（200 覆盖）保留原有命中数；304 只刷新 `fetched_at`。
- 因此监控页的命中数是实时值，不再有「最多晚 10 秒」的落盘延迟。

### 3.4 占用与配额

- `used_bytes` 由 `cache.Alias.DirUsage()` 执行 `du -sk <挂载点目录>` 得到：统计目录内所有条目（缓存对象、`.pvmeta`、`_maps`、`_tmp/` 中正在下载的文件、目录本身）占用的磁盘块，按 1024 字节换算。
- `-sk` 是 GNU 与 BusyBox 都支持的组合，容器里不依赖 GNU 专有参数；因此这是**磁盘块占用**，不是 `du -sb` 式的表观大小，小文件会按块对齐。
- 扫描结果缓存 10 秒：页面每 1 秒轮询，但不会每秒执行一次 `du`；两次刷新之间显示的是上一次扫描值。多个页面同时轮询时由 `scanMu` 串行化，同一时刻最多一个 `du` 在跑，其余请求直接吃缓存。
- 用量不是增量维护值，落盘、删除、下载中的临时文件增长都会在下一轮扫描中体现。
- `quota_bytes` 为 0 表示不限制；非 0 时按 mtime 淘汰。命中不再刷 mtime，所以淘汰实际是**按写入时间的先进先出**：热对象不会因为被反复命中而躲过淘汰。
- 淘汰仍使用 `Alias.Used()` 的增量账，与监控页展示的目录扫描值是两套口径；监控页不参与配额计算。
- 淘汰单位是**缓存对象**（当前实现）；pip 目标态的「按版本目录淘汰」尚未落地，见 `cache.md`。
- 缓存目录所在文件系统由 `syscall.Statfs` 实时读取（每次 overview 请求，不缓存）：`total_bytes = Blocks × Bsize`，`free_bytes = Bavail × Bsize`（非特权可用），`used_percent = (Blocks − Bfree) / (Blocks − Bfree + Bavail) × 100`（保留一位小数，与 `df` 口径一致）。这是缓存目录所在分区的容量，不是整个容器或宿主机的容量。
- 页面在「缓存占用」卡的第二行小字显示「磁盘已用 x% · 剩余 y」，着色只看磁盘还剩多少：**剩余 < 10 GiB 变红加粗；已用 ≥95% 且剩余 < 20 GiB 变黄**。API 的 `disk.warning` 是另一个条件（`used_percent > 90` **且** `free_bytes < 10 GiB`），在几百 GB 的卷上几乎永远为假，页面只用它决定「磁盘空间不足」这个前缀——不能因为它是假就把已经很紧的磁盘显示成最弱的次级灰。

### 3.5 对象清单

- 清单是 `cache.Alias` 的内存索引：启动时 `buildIndex` 扫描目录建立基线（排除 `_tmp/`、`_maps/`、`.pvmeta`、`.pvmeta.tmp`），之后由 `Commit`（写入）、`Touch`（命中时补建漏项）、`Delete` 与配额淘汰增量维护。监控请求只读这张表，不触发磁盘遍历。
- 启动扫描顺带读出每个对象的 `upstream` / `fetched_at` / `mutable`；单个 `.pvmeta` 读不出来只打 WARN、该对象的物理信息留空，对象本身仍在清单里。
- 重启后没有访问记录，条目的 `last_access` 先用文件 mtime 垫上，清单一开始就有顺序。
- pip 对象的 `label` 由 `pip.Label` 推导：索引页 `_index/six/index.html` → `six@*`，wheel → `six@1.5.0`；`_maps/` 标为 `internal`。
- apt 对象按后缀分类：`InRelease` / `Release` / `Packages*` / `Sources*` / `.gpg` / `.asc` 为 `metadata`，`.deb` / `.udeb` 为 `package`，其余为 `file`。
- `kind` 取值：`index`、`file`、`metadata`、`package`、`internal`。
- 挂载点级只给计数，不再给按包聚合的列表：`object_count` 是清单条目数，`package_count` 是去重包名数（pip 取 `file`、apt 取 `package`，索引页与仓库元数据不算包），`total_bytes` 是对象表观大小之和。
- 对象列表按 `last_access` 降序，单挂载点截断到 1000 条；三个计数在截断前算完，始终是全量口径。
- 手工往缓存目录放文件不会立刻进清单，要等它被访问一次；周期检查只读 `config.json` 这一个路径，不扫缓存目录。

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
  "config": {
    "path": "/data/conf/config.json",
    "factory_path": "/app/config.json",
    "loaded_at": "2026-12-08T18:01:20+08:00",
    "sha256": "9f2c1b…",
    "poll_interval": "1s",
    "proxy": "http://10.0.0.9:7890",
    "mount_count": 5
  },
  "disk": {
    "path": "/app/cache",
    "total_bytes": 1073741824000,
    "free_bytes": 812345678901,
    "used_percent": 24.3,
    "warning": false
  },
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
    "fails": 0,
    "aborts": 0,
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
      "packages": 155,
      "hits": 0,
      "misses": 1,
      "fails": 0,
      "aborts": 0,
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
      "state": "refetching",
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

- `config`：当前生效那份配置的状态。`path` 是实际加载的路径（查找顺序 `-config` > `PIPEVINE_CONFIG` > `./config.json`），`factory_path` 是镜像里出厂那份（`/app/config.json`，忽略 flag 与环境变量，设置面板的「加载默认配置」读它；两者相同时面板会警告「运行文件就是出厂文件本身，容器重建会丢失改动」），`loaded_at` 是这份内容生效的时刻（启动即有一次，之后每次热重载或保存刷新），`sha256` 是生效内容的哈希（用来判断「跑的是哪一份」），`poll_interval` 是按路径重读内容的周期（连续两轮内容一致才算写完并送校验，见 [routing.md](routing.md) 第 7 节），`proxy` 是**正在生效**的回源代理（`config.ProxyDisplay` 脱敏，密码写作 `******`，未配置时是 `direct (HTTP_PROXY / HTTPS_PROXY are not read)`；只在成功应用时更新，被拒绝的新配置不会把它改掉），`mount_count` 是当前挂载点数。最近一次被拒绝时另有三个字段：`last_error`（原因全文，可能多行）、`last_dump`（吐在进程工作目录的 `config.inuse.json`，即当前生效那份的原始字节，固定名会被下一次拒绝覆盖）、`dumps`（累计拒绝次数）；成功生效新配置后、或磁盘内容退回当前生效那份后，`last_error` 会被清掉（`omitempty`，正常时根本不出现），`last_dump` 与 `dumps` 留着作历史证据。同一份坏内容只判一次、只落一份证据——否则每秒的检查都会重复拒绝一遍。
- `config.proxy` 只用于展示：设置面板的表单初值一律取自 `GET /admin/config` 返回的原始字节，不会拿这里的脱敏串回填代理输入框（那会把密码写成 `******`）。
- `disk`：缓存目录所在文件系统（`path` 即 `cache_dir`）的 `total_bytes`、`free_bytes`、`used_percent`（一位小数）与 `warning`（已用 > 90% 且可用 < 10 GiB）。
- `mounts[].packages`：内存缓存清单里去重后的包名数，进程启动即有值（扫描目录建立），之后随写入、删除、淘汰增减；命中与最近访问的变化不影响它。
- `mounts[].hits` / `misses` / `fails` / `aborts` / `bytes_served` / `upstream_bytes`：本次进程启动后的累计值，按请求的终态定格（口径见 3.2）。
- `mounts[].client_tasks` / `download_tasks` / `client_rate` / `download_rate`：当前活跃任务数与合计速率。
- `clients[].state` / `downloads[].state`：进行中行是过程态词 `running` / `refetching` / `revalidating` / `waiting` / `bypassing` / `stale_serving`。
- `clients[].total`：上游声明的 `Content-Length`；索引页流式改写等场景未知时为 `-1`。
- `finished[]`：最近完成的任务，客户端与上游下载合计最多 100 条，按 `finished_at` 倒序；字段与进行中任务相同，另有 `finished_at`，`rate` 为全程平均速率；`state` 换成终态词（客户端行）或 `done` / `failed`（上游下载行）。
- `downloads[]` 的字段与 `clients[]` 相同，`client` 是首个发起该缓存键请求的客户端。

## 5. `/admin/api/access`

请求：

```bash
curl -s 'http://127.0.0.1:6181/admin/api/access?limit=100&mount=/pip/pypi/'
```

响应（节选）：

```json
{
  "generated_at": "2026-12-09T16:51:39+08:00",
  "total": 1,
  "limit": 100,
  "items": [
    {
      "time": "2026-12-09T16:51:39+08:00",
      "mount": "/pip/pypi/",
      "protocol": "pip",
      "package": "six",
      "version": "*",
      "label": "six@*",
      "kind": "index",
      "key": "_index/six/index.html",
      "size": 95,
      "state": "hit",
      "client": "127.0.0.1",
      "upstream": "pypi.org"
    }
  ]
}
```

- 数据由 `httpx.Access.End` 在请求结束时登记，`state` 是终态词；成功（`hit` / `hit_revalidated` / `miss_fetched` / `served_stale`）与失败（`upstream_error` / `not_found` / `local_error`）都进入——失败的请求同样说明「有人在要这个对象」。`bypass`（HEAD / Range 透传）、`client_abort` 与 `bad_request` 不算对象访问结果，不登记；根路径监控页与管理接口也不登记。
- 只在内存保留最近 1000 条；写满后环形覆盖最旧记录，重启清空。没有历史存储。
- `limit` 默认 100；非正整数返回 400；超过 1000 按 1000 处理。`mount` 必须是当前挂载点，否则 400。
- `total` 是匹配 `mount` 的全部条数（最多 1000），`items` 最多 `limit` 条；页面用「显示更多」按 100 递增到 1000。
- `package` / `version` / `kind` 与 catalog 共用 `describeKey` 口径；`upstream` 取实际回源主机或上游提示。
- 页面已不再轮询该接口（最近任务改由 overview 的活跃与已完成任务合并）；接口保留给外部采集。

## 6. `/admin/api/catalog`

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
      "package_count": 1,
      "total_bytes": 35738,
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

- `mount` 必须是当前 `config.json` 里的挂载点，否则 400。
- `objects[]` 按 `last_access` 降序，单挂载点最多 1000 条；`object_count` / `package_count` / `total_bytes` 在截断前算完，是全量口径。
- `package_count` 是去重包名数，口径与页面包列表一致：pip 只算 `kind=file`，apt 只算 `kind=package`；索引页、仓库元数据与 `_maps` 登记表不计入。
- `total_bytes` 是清单里对象大小之和（不含 `.pvmeta` 与 `_tmp/`）；`used_bytes` 是 `du -sk` 统计的磁盘占用（含 `.pvmeta`、`_maps`、`_tmp/` 与目录项），因此通常大于 `total_bytes`。
- `hits` 只在内存清单里累计，重启归零。

## 7. 设置面板（config.json 在线编辑）

顶栏**只有一个**齿轮按钮（`#settings`，与暂停 / 主题同一排），点开居中的悬浮面板 `.settings`；页面其它地方不另设配置入口。面板是结构化表单，不是 JSON 文本编辑器：

- **回源代理**：一个输入框，对应 `config.json` 的 `proxy` 板块。留空 = 直连，保存时**不写 `proxy` 键**（而不是写 `""`，后者是错误值）。
- **挂载点**：每个挂载点一张卡片，卡片内是协议下拉（`pip` / `apt`）、挂载路径、有序上游列表（名称 + URL，带 ↑ ↓ 排序与删除）与可选字段（索引页 TTL、过期回退、未命中回退、配额字节）。`+ 添加挂载点` / `+ 添加上游` 就地建行。
- 可选字段留空即**从 JSON 里省略该键**，交给服务端按默认值补，不写 `"0"` 或空串冒充显式配置。配额输入框只认整数，非整数字符串原样提交，由服务端报错并定位（表单不做本地改写）。
- 出厂初值：`加载默认配置` 读 `GET /admin/config/default` 并填进表单，**不直接保存**——用户仍要点「保存并生效」才写盘。
- 表单初值来自 `GET /admin/config`（当前生效那份的原始字节），不是磁盘上可能已被手写改坏的那份，也不是 `overview.config`（那里的 `proxy` 已脱敏）。
- 1 秒轮询只刷新面板顶部的生效状态行与挂载点计数，**绝不重写表单字段**，否则用户正在打的字会被轮询冲掉。
- 关闭有护栏：改动过表单（`input` / `change` 置脏）后第一次点关闭只弹「有未保存的改动，再点一次关闭即放弃」，第二次才关。整份覆写意味着关掉就找不回编辑中的内容。
- 保存按钮在表单未就绪（初值没取到、或内容被判定不可解析）时禁用。

三个接口（定义见 `internal/admin/config.go`，写盘与生效见 `routing.md` 第 8 节）：

| 接口 | 响应 |
|---|---|
| `GET /admin/config` | `{"path": "/data/conf/config.json", "content": "<当前生效那份的原始字节>"}`；从没成功加载过时 500 `no config in use` |
| `PUT /admin/config` | 请求体 `{"content": "<整份 JSON>"}`（封顶 1 MiB，超出 413）。成功 200 `{"path": "...", "mounts": 6, "proxy": "http://10.0.0.9:7890"}`，`proxy` 为脱敏展示串 |
| `GET /admin/config/default` | 同 `GET /admin/config` 的形状，`path` 是出厂那份（容器里 `/app/config.json`），只读 |

- `PUT` 的失败分两类：**400** = 校验被拒绝（响应体是全部原因，逐行 `<文件名>: <定位>: <英文说明>`，磁盘一个字节都没动）；**500** = 写盘或「已写盘但没生效」（响应体一条原因）。面板据此在结果条上写「保存失败：…」全文，并把 400 的定位串逐条标红到对应控件（`routes.mounts[i].mount` / `.protocol` / `.index_ttl` / `.quota_bytes` / `.stale_on_error` / `.fallback_on_not_found`、`routes.mounts[i].upstreams[j].name` / `.url`、`proxy`）；文件名不写死，定位串本身才是匹配依据。
- 保存成功后面板立刻重新拉 overview，页头与面板顶部的生效时间 / sha256 同步刷新；数据面下一次请求即用新的挂载点表与回源代理。
- 没有 `If-Match` / etag：两人同时编辑后保存的赢，唯一的退路是同目录那份 `config.json.bak`（见 `routing.md` 第 8 节）。

## 8. llms.txt 与 capabilities.txt

两者都由当前 `config.json` 与运行参数动态生成，不内置上游地址：

- `/llms.txt`：Markdown，只写客户端需要的内容：用途、机器可读入口指引（capabilities.txt）、按当前 `config.json` 生成的挂载点表（含上游与客户端配置命令）、`PIPEVINE_BASE` 开关控制的 Dockerfile 接入示例（pip + apt）、使用提示（直接接入不探测、报错即弃用、`X-Pipevine-Cache`）与一句带过的监控取数；服务端自身的配置与内部机制不写在这里。
- Dockerfile 示例的 apt 段取排序后第一个 apt 挂载点，写法是「备份源文件 → 替换源地址 → `apt-get update` / `install` → 还原源文件」：改的是源文件里的地址字符串而非另写一份源，deb822（`URIs:`）与单行（`deb http://`）都命中，发行版代号与组件保持镜像原样，代理地址不进最终镜像；`sed` 表达式由该挂载点的有序上游生成（地址末尾写成 `/*`，源里带不带尾斜杠都匹配），其余 apt 挂载点由读者按表格自行增补。pip 段仍是不落全局配置的命令行参数。
- `/capabilities.txt`：键值行，包含 `service`、`repository`、`api_version`、`config_file=config.json` 与 `factory_path=...`、`sections=routes,proxy`、`mount=...` 列表、`endpoint=...`（含第 7 节的三个配置接口与 `POST /admin/config/reload`，各自标 `read_only` / `write=true`）、缓存头语义（`cache_state_header`，仍是判定四值）、过程态与终态词表（`task_states_process` / `task_states_terminal`）、计数口径（`counter_semantics`）、计数持久化方式与鉴权范围；适合程序解析。

修改挂载点或配额后，两者随 `config.json` 的自动热重载一起变化（保存即生效，见 `routing.md` 第 7 节），不需要改代码，也不需要重启。

## 9. 实现位置

| 文件 | 改动 |
|---|---|
| `internal/stats/stats.go`（新增） | 活跃任务、挂载点计数、速率采样、快照与最近访问环形缓冲 |
| `internal/admin/admin.go`（新增） | 路径分发、overview / access / catalog / reload 接口 |
| `internal/admin/config.go`（新增） | `GET / PUT /admin/config`、`GET /admin/config/default`，400 / 500 分流与 1 MiB 封顶 |
| `internal/admin/catalog.go`（新增） | 内存清单 → 展示条目的翻译（包名 / 版本 / 类型）、按最近访问排序、挂载点级计数 |
| `internal/admin/docs.go`（新增） | llms.txt / capabilities.txt 生成 |
| `internal/admin/page.html` + `page.go`（新增） | 监控页（`go:embed`）：1 秒轮询、渠道筛选、挂载点示例与复制、设置面板（结构化表单 + 保存反馈 + 加载默认配置） |
| `internal/httpx/access.go`、`recorder.go` | 请求任务埋点、过程态与终态词、原子字节计数与写失败检测、计数与访问记录在 `End` 定格 |
| `internal/fetch/download.go` | 上游下载任务登记、进度与状态 |
| `internal/cache/store.go` | 启动扫描建立的内存缓存清单（`Index` / `StructRev` / `Touch`）、`du -sk` 用量、`_maps` 用量补账 |
| `internal/server/server.go` | 根路径与 `/admin/*`、`/llms.txt`、`/capabilities.txt` 路由与 `admin.Source` 实现 |
| `internal/server/reload.go`（新增） | 唯一的 reload 路径、生效内容与状态（页头与面板的 `config`、失败时的固定名 `config.inuse.json`） |
| `internal/server/save.go`（新增） | 配置读写：`ReadConfig` / `ReadFactoryConfig` / `SaveConfig`（校验 → `.bak` → `.tmp` → fsync → rename → 目录 fsync → 立即生效） |
| `internal/config/poll.go`（新增） | `config.json` 的内容轮询：`poll_interval` 与「连续两轮一致才校验」的来源 |

## 10. 明确不做

- 独立端口 / 独立进程：同端口已能满足「后台挂掉不影响数据面」，且 Docker 不需要新增映射。
- 鉴权：进程内置零鉴权，能连到监听端口即视为可用；部署在内网还是公网由部署方决定，需要更强边界时在反向代理层加认证，不在本项目内置。
- 历史曲线与告警：页面只显示当前快照；需要长期数据请自行采集 overview 接口。
- 最近任务在内存里保留活跃任务与最近完成 100 条，最近访问 API 在内存保留 1000 条；重启清空，不做持久化，也不做完整审计日志。
- 缓存清单与命中计数都只在内存：启动扫描建基线，重启后命中归零；对象数与包数重启即恢复，命中数不恢复。
- 目录占用按 10 秒缓存展示，不是实时值；需要精确瞬时占用请直接对 `cache_dir` 执行 `du`。
- 清理缓存的写操作：不提供。配置的写入口只有「整份覆写 `config.json`」一条（第 7 节），没有单挂载点的增删接口、没有「只校验不写盘」的 validate 端点、没有 etag / 乐观锁（见 `routing.md` 第 8、13 节）。
- X-Forwarded-For 解析：客户端 id 取 TCP 对端，避免伪造。
- 容器磁盘剩余容量：页面按缓存目录所在文件系统读取总量与可用空间（`statfs`），只做展示与着色（剩余 <10 GiB 红、已用 ≥95% 且剩余 <20 GiB 黄），不据此淘汰缓存；配额淘汰仍只认 `cache_total_bytes` 与挂载点配额。
