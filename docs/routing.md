# 路径与源站映射设计

本文定义「客户端路径前缀 ↔ 上游源站」的配置文件 `routes.json`。它是数据面唯一的可写映射来源，后续 WebUI 的编辑、校验、保存都围绕这一个文件完成。

## 1. 目标与边界

- **声明式**：源站地址只出现在 `routes.json`，代码不内置任何上游（沿用 design.md 2.2）。
- **单写者友好**：文件是标准 JSON，能被程序整份读、整份写、整份校验，写回不会丢格式。
- **可人工维护**：人能直接改、能 `git diff`、能 grep；说明性文字写进文档而不是配置（不设 `note` 字段）。
- 不做：源站健康探测、权重/随机分流、多源合并、per-mount 鉴权（留待后续）。

## 2. 为什么拆出单独文件

| | 运行参数（环境变量 `PIPEVINE_*`） | `routes.json` |
|---|---|---|
| 内容 | `PIPEVINE_LISTEN`、`PIPEVINE_CACHE_DIR`、`PIPEVINE_CACHE_TOTAL_BYTES`、各类超时、`PIPEVINE_BANDWIDTH`、`PIPEVINE_LOG_LEVEL`、回源代理 `PIPEVINE_PROXY` | 只放 `mounts`：路径、协议、源站列表、索引页 TTL、配额覆盖、回源失败策略（`stale_on_error`） |
| 谁改 | 运维改环境时，改了要重启 | WebUI / 管理员改业务映射，改完自动生效 |
| 写回 | 进程只读，启动即冻结 | 程序也要写，必须可整份重写 |

映射单独放一个 JSON 而不是塞进 YAML：YAML 不适合机器写回（注释、缩进、块标量会丢）。运行参数**没有任何配置文件**——全部来自环境变量（回源代理同按 `PIPEVINE_PROXY` 走环境变量，`http://[user:pass@]host:port`，只接受 http / https；不设即直连，不读 `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY`；写错直接启动失败），WebUI 本期也不提供这些入口。

## 3. 文件位置

查找顺序（前者覆盖后者）：

1. 命令行 `-routes <path>`
2. 环境变量 `PIPEVINE_ROUTES`
3. 默认 `./routes.json`

相对路径按进程工作目录解析。运行参数没有文件载体，只有 `PIPEVINE_*` 环境变量（见第 2 节）。

## 4. 文件结构

映射的具体取值只维护在仓库根的 [`routes.json`](../routes.json)；本文只解释字段契约，下文片段仅示意字段组合，一切以该文件为准。

```json
{
  "mounts": [
    {
      "protocol": "pip",
      "mount": "/pip/pypi/",
      "upstreams": [
        { "name": "tuna", "url": "https://pypi.tuna.tsinghua.edu.cn/simple/" },
        { "name": "official", "url": "https://pypi.org/simple/" }
      ]
    },
    {
      "protocol": "pip",
      "mount": "/pip/pytorch/",
      "upstreams": [
        { "name": "official", "url": "https://download.pytorch.org/whl/" }
      ],
      "quota_bytes": 2147483648,
      "stale_on_error": true
    },
    {
      "protocol": "apt",
      "mount": "/apt/ubuntu/",
      "upstreams": [
        { "name": "official", "url": "http://archive.ubuntu.com/ubuntu/" },
        { "name": "aliyun", "url": "http://mirrors.aliyun.com/ubuntu/" }
      ]
    }
  ]
}
```

顶层只有 `mounts`，没有 `version`、没有 `id`；`upstreams[]` 只有 `name` + `url`，没有 `enabled`、没有 `note`。URL 三段关系与目录布局定稿的理由见 [index-url-simple.md](index-url-simple.md)，本节只给契约。

### 4.1 顶层

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `mounts` | array | 是 | 至少一项；顶层无其他字段 |

### 4.2 mounts[]

| 字段 | 类型 | 必填 | 默认 | 约束 |
|---|---|---|---|---|
| `protocol` | string | 是 | — | `pip` / `apt`（其余协议未实现）；决定路径解析与落盘规则，**不参与拼目录** |
| `mount` | string | 是 | — | 以 `/` 开头和结尾，只允许一个结尾斜杠，字符集 `[A-Za-z0-9._/-]`，全局唯一；**同时是缓存库目录名**（`/pip/pypi/` → `<cache_dir>/pip/pypi/`），改 `mount` 等于换库。命名跟随上游是否按版本分仓：上游 URL 里含版本目录（NVIDIA `…/ubuntu2204/x86_64/`）时 `mount` 必须带同一个版本后缀（`/apt/nvidia-cuda-2204/`）；上游不按版本分仓（`archive.ubuntu.com/ubuntu/`、`pypi.org/simple/`、`download.pytorch.org/whl/`）时 `mount` 不带版本，版本由客户端 URL 的 rel 段表达（`dists/noble`、`cu130`） |
| `upstreams` | array | 是 | — | 至少一项；顺序即优先级 |
| `index_ttl` | string | 否 | 跟随上游 | `60s` / `5m` 写法，仅管该挂载点的**索引页**复验窗口；不写则按上游响应的 `Cache-Control` 判定新鲜度，上游没发头时兜底 `5m`（见 index-url-simple.md 第 8 节） |
| `stale_on_error` | bool | 否 | `false` | 上游超时 / 连不上 / 回 5xx 时怎么办：`false` 如实返回 502 告知客户端异常，`true` 退化为本地过期副本并回 `X-Pipevine-Cache: stale`。**按挂载点取值**，不同挂载点可不同（pypi 不给旧数据、pytorch 给），见 index-url-simple.md 第 8 节。**当前代码尚未按此字段分支：上游失败时总是返回旧副本。** |
| `fallback_on_not_found` | bool | 否 | `false` | 为 true 时 404/410 也算「这个上游没有」，继续问下一个源站，用于主上游是镜像站、新包还没同步过来的场景。404 是对象级答复：**不冷却源站**（否则一个未同步的包会把整个主上游踢出冷却窗口）；所有源站都 404 时仍回 404（客户端才能说「包不存在」），只要有一个源站回 5xx / 连不上就回 502（没问全不下结论）。定论 404 前还会补问正处于冷却窗口的源站（它可能只是刚抖了一下），补问仍失败则按 502 处理，绝不把「暂时问不到」误判成「不存在」。只作用于「base + rel」拼出来的请求（pip 索引页、apt 仓库元数据），已登记的文件仍按登记表里的绝对 URL 回源 |
| `quota_bytes` | int | 否 | 0 | 0 表示跟随全局上限（`PIPEVINE_CACHE_TOTAL_BYTES`，在挂载点间均分）；全局也不写表示不限制，此时该挂载点不做配额淘汰。只有显式写值才启用淘汰 |

### 4.3 upstreams[]

| 字段 | 类型 | 必填 | 默认 | 说明 |
|---|---|---|---|---|
| `name` | string | 是 | — | `[a-z0-9][a-z0-9-]{0,15}`，同一挂载点内唯一。用作缓存目录层与日志里的对端名，见 [cache.md](cache.md) |
| `url` | string | 是 | — | 必须 `http(s)`，缺末尾 `/` 时自动补。**pip 写到上游索引页根**（`https://pypi.org/simple/`、`https://download.pytorch.org/whl/`）而不是 host 根，剩下的路径段由客户端 URL 提供并成为缓存的 rel 层；apt 写仓库根（其下有 `dists/`） |

约定：

- **数组顺序即优先级**，不设 `weight` / `priority` 字段，避免"有序主备"和"权重"两套语义打架。
- **没有停用开关**：不需要的上游直接从数组里删掉，不配置即不使用；也不存 `note`。保留对象而不是裸字符串，只是为了后续能给源站加属性（鉴权、单独超时）。
- **`name` 必填且不推导**：不从 host 生成默认值（镜像域名一变就会漂移），缺失即启动失败；改名等于换缓存目录，旧目录成孤儿。
- **`url` 是索引页根而非 host 根**：`simple/`、`whl/` 被吃进 base，客户端 index-url 随之变短；channel（`cu130`、`cpu`）退化成 rel 的一段，一个 pytorch 挂载点就能同时服务多个 channel。
- 同一 URL 可出现在多个挂载点，不做全局源站表/引用（两级引用对表单不友好，重复写即可）。

## 5. 路径匹配

- **最长前缀优先**：`/pip/pypi-extra/` 不会被 `/pip/pypi/` 抢走；实现为按 `mount` 长度倒序，逐个 `strings.HasPrefix`。
- **允许互为前缀**，只禁止 `mount` 完全相同。
- 匹配用转义后的路径（`r.URL.EscapedPath()`），大小写敏感，不做归一。
- 请求路径缺尾斜杠时（`/pip/pypi`）返回 301 到带斜杠前缀；都不匹配则 404「未知挂载点」。
- 命中前缀后，剥离前缀得到挂载点内相对路径（转义形式原样交给协议处理器）。

## 6. 校验

**全部错误一次报完**，每条带 JSON Pointer 定位，WebUI 可直接映射到表单字段：

```
routes.json: mounts[0].upstreams[0].url: must be an http(s) URL, got "ftp://h/"
routes.json: mounts[1].mount: duplicate mount, already used by mounts[0].mount
routes.json: mounts[2].upstreams[1].name: duplicate name, already used by upstreams[0].name
routes.json: mounts[3].upstreams: at least one upstream is required
```

（报错文本按 AGENTS.md 走英文，原样进日志与响应体。）

- 未知键**忽略**，不做 `DisallowUnknownFields` 严格校验：WebUI 会夹带临时字段，缺字段由默认值兜底。
- `mounts` 为空、`mount` 重复、`upstreams` 为空、`upstreams[].name` 缺失或同挂载点内重复、URL 缺 host、`protocol` 不认识、`index_ttl` 无法解析，均为致命错误。
- 启动时任一错误 → 打印全部错误并退出非 0；**不做容错降级**，避免半套映射上线。

## 7. 热加载

`routes.json` 由进程自己按周期重读，日常改动不需要任何人再敲一次命令。

- **触发方式三种，汇进同一个入口**：内容轮询（默认）、`SIGHUP`、`POST /admin/routes/reload`。三者都走 `Server.reload()`，串在同一把锁上，替换动作只有末尾那一次原子 `Store`。人工触发用来「立刻生效」和「拿完整错误列表」——`reload(nil)` 直接读盘，不经过稳定判据。
- **为什么是轮询而不是文件监听**：`inotify` 的 watch 绑在 inode 上，目录被替换（`rm -rf` 重建、卷被换）就当场失效且不再报错；它在 NFS 上不投递事件，也跨不进单文件 bind mount（见 README 的 Docker 一节）。任何一种坏法都是**静默**的——进程健康、日志干净，热更新已经不工作了。按路径重读只依赖 `open`/`read`，换文件系统、换容器、换编辑器都是同一套行为。代价是生效延迟：最长两个周期（`RoutesPoll = 1s`，即最坏约 2s、平均约 1.5s）。
- **稳定判据**：每轮读一次内容算 `sha256`；与正在生效那份相同就收工（多数周期只有一次 read），是新内容则等下一轮再读一次，**连续两轮一致才采纳**。truncate→写入 的中间态每次采样都不同，永远凑不出两轮一致，残缺那份因此进不了校验、也不会被误判成「配置写错了」。内容一直变（被脚本持续改写）时就一直不生效，此时用 `POST` 或 `SIGHUP` 能看到真实错误。
- **不用 `size` / `mtime` 做门控**：只省两三次 syscall，却漏掉保留 mtime 的替换（`cp -p` / `rsync -t` / `tar -xp`，从备份拷回是运维常做的动作）——那时内容变了而 size 与 mtime 都没变，就永远读不到；NFS 的属性缓存还会反过来拖后检测。
- **流程**：读取 → 全量校验 → 构造新快照 → 原子替换内存中的路由表与各挂载点的上游池。在途请求继续用旧快照（原子指针，旧表引用归零后由 GC 回收），新请求走新快照。
- **内容没变不重建**：与最后一次生效的字节相同就直接返回，并清掉 `last_error`。重建是真打盘的（pip 注册表全量 `ReadDir`、每挂载点一份新 `Transport`），而轮询会一直读到同一份内容；清记录是因为「把文件改回 `routes.inuse.json`」正是最常见的修复动作，不清就永远挂着「仍在用旧表」的警示，而那份旧表恰恰就是磁盘上这一份。
- **代码入口**：`config.Poller`（`internal/config/poll.go`）、`Server.PollRoutes()` / `Server.reload()` / `Server.ReloadRoutes()`（`internal/server/routes.go`）；`POST` 只收 POST，校验失败回 400。
- **校验失败**：保留旧快照继续服务，日志打 warn，接口返回 400 并带上完整错误列表；同时把**最后一次成功生效那份文件的原始字节**吐进进程工作目录的 **`routes.inuse.json`**（固定名、覆盖写，只留最近一次证据），让操作者拿真实基线去对照自己改坏的那份。首次加载就失败时不存在「正在使用的配置」，不落文件。
- **不刷屏**：同一份坏内容只判一次、只落一份证据（按内容哈希去重）——轮询下这条是必需品，没有它每个周期都会重复拒绝一遍；文件消失之类的故障也只上报一次，重新读到完整内容后复位。
- 拒绝记录同时进监控：overview 的 `routes.last_error` / `last_dump` / `dumps`，页头那行变警示色并把原因全文放在悬停提示里（见 [monitoring.md](monitoring.md)）。

## 8. WebUI 与文件的契约

> **状态**：本节描述的是**写接口的设计稿，代码尚未实现**。当前代码只提供只读监控（`/admin/`、`/admin/api/overview`、`/admin/api/catalog`，见 [monitoring.md](monitoring.md)）与既有的 `POST /admin/routes/reload`；下面的 `GET/PUT /admin/routes` 与 `/admin/routes/validate` 未落地。

写操作一律**整份 PUT**，不做增量 patch：

| 接口 | 语义 |
|---|---|
| `GET /admin/routes` | 返回文件内容 + 校验结果 + 当前 `etag`（内容 sha256） |
| `PUT /admin/routes` | 请求头带 `If-Match: <etag>`；校验通过才落盘（写完由第 7 节的周期检查自动生效），返回新 `etag`；不匹配返回 412 |
| `POST /admin/routes/validate` | 只校验不落盘，供表单实时提示 |

落盘方式固定：

1. 写 `routes.json.tmp`（同目录，权限 0644）
2. `fsync` 文件 → `rename` 覆盖 `routes.json` → `fsync` 目录
3. 覆盖前把旧文件复制为 `routes.json.bak`（只留一版）

这样断电/崩溃时文件要么是旧的、要么是新的，不会出现半份 JSON。`etag` 用内容 sha256，能同时挡住"两个页面同时编辑"和"手工改了文件但界面还开着"两种覆盖。

## 9. 与缓存的关系

- 缓存库目录 = `<cache_dir>/<mount>/`（`mount` 去掉首斜杠直接当目录名），**`mount` 就是库名**；`protocol` 不在路径里额外占一层（它已在 `mount` 首段），只决定用哪套解析规则。
- pip 在该库内先按可选的 **rel 层**（pypi 无，pytorch 是 `cu130/`、`cpu/`）展开，再落「包名@版本 / 上游名」；版本目录里一份 `_meta.json`，只存 `created_at` / `upstream` / `index_url`，不存文件清单。详见 [index-url-simple.md](index-url-simple.md) 与 [cache.md](cache.md)。
- 改 `url` 不动缓存（只换回源地址）；改 `stale_on_error` 也不动缓存，它只决定回源失败时给不给旧数据，与目录布局、新鲜度窗口无关，可按挂载点随时开关；改 `mount` 或上游 `name` 等于换目录，旧目录成为孤儿。
- 孤儿目录**不自动删除**：启动时扫一遍缓存根，把不在当前映射里的库名打成 warn 列出，交给人决定；配额淘汰只作用于当前挂载点，不碰孤儿。
- `protocol` 不参与拼目录，改它不会换库；但换协议后路径解析规则不同，旧键通常解读不出新结构，表现为无法命中。

## 10. 迁移（人工动作）

代码不读任何配置文件，也不做自动转换、导出、回退或双读（见 AGENTS.md）：

- 原来写在 `config.yaml` 里的运行参数逐项改写成同名环境变量，然后**删掉那个文件**：`listen` → `PIPEVINE_LISTEN`、`cache_dir` → `PIPEVINE_CACHE_DIR`、`cache_total_bytes` → `PIPEVINE_CACHE_TOTAL_BYTES`、`metadata_ttl` → `PIPEVINE_METADATA_TTL`、`fallback_cooldown` → `PIPEVINE_FALLBACK_COOLDOWN`、`upstream_header_timeout` → `PIPEVINE_UPSTREAM_HEADER_TIMEOUT`、`upstream_idle_timeout` → `PIPEVINE_UPSTREAM_IDLE_TIMEOUT`（`bandwidth` 与回源代理本来就是环境变量，不变）。
- yaml 里还留着 `mounts` 段 → 直接删掉，内容按本文契约手抄进 `routes.json`；代码不认识那个文件，留着也不会被读到，缺 `routes.json` 就是启动失败。
- 旧缓存目录不迁移、不改名：`mount` 或上游 `name` 变了就是新目录，旧目录留给人处理。

## 11. 当前配置：六个挂载点

实际映射只写在仓库根的 [`routes.json`](../routes.json)，本文不再重复其内容，避免文档与配置两份漂移。

六个挂载点：pip 两个（`/pip/pypi/`、`/pip/pytorch/`），apt 四个（`/apt/ubuntu/`、`/apt/debian/`，以及 22.04 的 `/apt/nvidia-cuda-2204/` 与 24.04 的 `/apt/nvidia-cuda-2404/`，两套 CUDA 包不能混用）。pip 的 base 写到**索引页根**，客户端 URL 因此不含 `simple/`、`whl/`；apt 的 base 仍是仓库根（`deb` URI 就是它）。

## 12. 落地位置

| 文件 | 改动 |
|---|---|
| `internal/config/routes.go`（新增） | `routes.json` 结构体、解码与全量校验、JSON Pointer 报错、`DeriveID` |
| `internal/config/env.go`（新增） | 运行参数全部来自 `PIPEVINE_*`，flag 一次性覆盖（`Overrides`），错误按变量名一次报完 |
| `internal/config/config.go` | `Load(overrides)`：环境变量取运行参数，挂载点全部来自 routes.json；无配置文件 |
| `internal/config/poll.go`（新增） | `Poller`：每 `RoutesPoll` 重读路径，连续两轮内容一致才交付 |
| `internal/server/routes.go`（新增） | 唯一的 `reload` 路径、`markLoaded`、拒绝时把生效配置吐成固定名 `routes.inuse.json`、监控用的 `RoutesState` |
| `internal/server/server.go` | 路由表改为可原子替换的快照；`ReloadRoutes()` 与 `POST /admin/routes/reload` |
| `cmd/pipevine/main.go` | `-routes` 等覆盖 flag、`SIGHUP` 处理、`srv.PollRoutes()`、`-dump` 打印路由来源 |
| `config.yaml` | 已删除（运行参数全部改走 `PIPEVINE_*`，见第 10 节的人工动作） |

## 13. 本期不做

- 源站健康探测与自动降级（现有冷却窗口已够）
- 权重 / 随机 / 并发竞速（出口带宽稀缺，见 design.md 2.3）
- WebUI 的历史版本管理（只留 `.bak` 一版）
- 路由写接口（`GET/PUT /admin/routes`、`/admin/routes/validate`）与缓存清理操作
- 多实例共享同一 `routes.json` 的分布式一致性（单机单写者假设）
