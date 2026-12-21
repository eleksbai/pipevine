# 路径与源站映射设计

本文定义「客户端路径前缀 ↔ 上游源站」的配置。它是数据面唯一的可写映射来源，也是 WebUI「设置」面板编辑的对象：一个文件 `config.json`，`routes` 板块放映射，`proxy` 板块放回源代理。

## 1. 目标与边界

- **声明式**：源站地址与回源代理只出现在 `config.json`，代码不内置任何上游（沿用 design.md 2.2）。
- **单写者友好**：文件是标准 JSON，能被程序整份读、整份写、整份校验，写回不会丢格式。
- **可人工维护**：人能直接改、能 `git diff`、能 grep；说明性文字写进文档而不是配置（不设 `note` 字段）。
- 不做：源站健康探测、权重/随机分流、多源合并、per-mount 鉴权（留待后续）。

## 2. 为什么只有一份可热更新的文件

| | 运行参数（环境变量 `PIPEVINE_*`） | `config.json` |
|---|---|---|
| 内容 | `PIPEVINE_LISTEN`、`PIPEVINE_CACHE_DIR`、`PIPEVINE_CACHE_TOTAL_BYTES`、各类超时、`PIPEVINE_BANDWIDTH`、`PIPEVINE_LOG_LEVEL`、配置文件路径 `PIPEVINE_CONFIG` | `routes` 板块：`mounts`（路径、协议、源站列表、索引页 TTL、配额覆盖、回源失败策略）；`proxy` 板块：回源代理 |
| 谁改 | 运维改环境时，改了要重启 | WebUI / 管理员改业务映射与代理，改完自动生效 |
| 写回 | 进程只读，启动即冻结 | 程序也要写，必须可整份重写 |

映射与代理放同一个 JSON 而不是塞进 YAML：YAML 不适合机器写回（注释、缩进、块标量会丢）。除这一份文件之外**没有别的配置载体**——运行参数全部来自环境变量。回源代理过去是 `PIPEVINE_PROXY`，现在降级为配置项：`http://[user:pass@]host:port`，只接受 http / https，省略 `proxy` 键即直连，不读 `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY`；写错则是「这份配置被拒绝」（启动时启动失败，运行中保存/热重载失败），不是悄悄回落成直连。

## 3. 文件位置

查找顺序（前者覆盖后者）：

1. 命令行 `-config <path>`
2. 环境变量 `PIPEVINE_CONFIG`
3. 默认 `./config.json`

相对路径按进程工作目录解析。**冻结的是路径，不是内容**：换文件要重启，改文件内容走第 7 节的热加载。

镜像里带两份同名不同目录的 `config.json`（见 Dockerfile）：`/app/config.json` 是出厂件，进程从不写它，`GET /admin/config/default` 读的就是这个默认路径（忽略 flag 与环境变量，永远指回出厂那份）；`/data/conf/config.json` 是运行件，`PIPEVINE_CONFIG` 指向它，网页保存写它。运维把运行件挂到别处时，出厂那份仍然找得回来。

## 4. 文件结构

映射的具体取值只维护在仓库根的 [`config.json`](../config.json)；本文只解释字段契约，下文片段仅示意字段组合，一切以该文件为准。

```json
{
  "routes": {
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
  },
  "proxy": "http://192.168.1.47:7897"
}
```

顶层只有 `routes` 与 `proxy`，没有 `version`、没有 `id`；`upstreams[]` 只有 `name` + `url`，没有 `enabled`、没有 `note`。URL 三段关系与目录布局定稿的理由见 [index-url-simple.md](index-url-simple.md)，本节只给契约。

### 4.1 顶层

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `routes.mounts` | array | 是 | 至少一项；`routes` 板块无其他字段 |
| `proxy` | string \| null | 否 | 回源代理，作用于**全部**挂载点；省略或 `null` = 直连，写成 `""` 是错误（要么别写，要么给能用的地址） |

### 4.2 routes.mounts[]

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

**全部错误一次报完**，每条带板块前缀的 JSON Pointer 定位（`routes.` 或裸 `proxy`），WebUI 可直接映射到表单字段：

```
config.json: routes.mounts[0].upstreams[0].url: must be an http(s) URL, got "ftp://h/"
config.json: routes.mounts[1].mount: duplicate mount, already used by routes.mounts[0].mount
config.json: routes.mounts[2].upstreams[1].name: duplicate name, already used by upstreams[0].name
config.json: routes.mounts[3].upstreams: at least one upstream is required
config.json: proxy: unsupported proxy scheme "socks5"
```

（报错文本按 AGENTS.md 走英文，原样进日志与响应体。前缀是**文件名**而非路径，两个板块共用同一份文件、同一份错误列表——跨板块同时写错会一次报完两条，不会因 `routes` 先错就跳过 `proxy`。）

- 未知键**忽略**，不做 `DisallowUnknownFields` 严格校验：代价是网页保存会整份重写这个文件、抹掉手写的未识别键（面板上写明了这条）。
- `routes.mounts` 为空、`mount` 重复、`upstreams` 为空、`upstreams[].name` 缺失或同挂载点内重复、URL 缺 host、`protocol` 不认识、`index_ttl` 无法解析、`proxy` scheme 不是 http/https 或写成了空串，均为致命错误。
- 启动时任一错误 → 打印全部错误并退出非 0；**不做容错降级**，避免半套映射上线。运行中（热重载 / 网页保存）任一错误 → 整份拒绝，旧表继续服务。

## 7. 热加载

`config.json` 由进程自己按周期重读，日常改动（含网页保存）不需要任何人再敲一次命令。

- **触发方式汇进同一个入口**：内容轮询（默认）、`SIGHUP`、`POST /admin/config/reload`、网页保存。前三种都走 `Server.reload()`，保存走 `Server.SaveConfig()`，最终都收在 `reloadLocked()` 上，串在同一把锁（`reloadMu`）里，替换动作只有末尾那一次原子 `Store`。人工触发用来「立刻生效」和「拿完整错误列表」——它直接读盘，不经过稳定判据。
- **保存 = 写盘 + 应用一起做**：`SaveConfig` 握着同一把锁完成「校验 → 落盘 → 应用」，因此轮询与 `SIGHUP` 不会插进写盘与应用之间；写完之后轮询再读到同一份字节，按「内容没变」直接返回（所以这里绝不能碰 `Poller` 的上一轮哈希，否则会把刚生效那份误报成新配置）。
- **为什么是轮询而不是文件监听**：`inotify` 的 watch 绑在 inode 上，目录被替换（`rm -rf` 重建、卷被换）就当场失效且不再报错；它在 NFS 上不投递事件，也跨不进单文件 bind mount（见 README 的 Docker 一节）。任何一种坏法都是**静默**的——进程健康、日志干净，热更新已经不工作了。按路径重读只依赖 `open`/`read`，换文件系统、换容器、换编辑器都是同一套行为。代价是生效延迟：最长两个周期（`ConfigPoll = 1s`，即最坏约 2s、平均约 1.5s）。
- **稳定判据**：每轮读一次内容算 `sha256`；与正在生效那份相同就收工（多数周期只有一次 read），是新内容则等下一轮再读一次，**连续两轮一致才采纳**。truncate→写入 的中间态每次采样都不同，永远凑不出两轮一致，残缺那份因此进不了校验、也不会被误判成「配置写错了」。内容一直变（被脚本持续改写）时就一直不生效，此时用 `POST` 或 `SIGHUP` 能看到真实错误。
- **不用 `size` / `mtime` 做门控**：只省两三次 syscall，却漏掉保留 mtime 的替换（`cp -p` / `rsync -t` / `tar -xp`，从备份拷回是运维常做的动作）——那时内容变了而 size 与 mtime 都没变，就永远读不到；NFS 的属性缓存还会反过来拖后检测。
- **流程**：读取 → 全量校验 → 构造新快照 → 原子替换内存中的路由表与各挂载点的上游池（含新的回源代理）。在途请求继续用旧快照（原子指针，旧表引用归零后由 GC 回收），新请求走新快照。
- **只改代理也会重建全部挂载点**：`proxy` 是全局字段，重建会清空各池的上游冷却窗口与 `lastErr`，并重跑 pip 注册表的全量 `ReadDir`。这是「应用即重建」的既有语义，不为「只改了代理」开跳过分支——两条代码路径换一点磁盘 IO，不值。旧 `Transport` 的空闲连接最长再活 90s（`IdleConnTimeout`）。
- **内容没变不重建**：与最后一次生效的字节相同就直接返回，并清掉 `last_error`。重建是真打盘的（pip 注册表全量 `ReadDir`、每挂载点一份新 `Transport`），而轮询会一直读到同一份内容；清记录是因为「把文件改回 `config.inuse.json`」正是最常见的修复动作，不清就永远挂着「仍在用旧表」的警示，而那份旧表恰恰就是磁盘上这一份。
- **代码入口**：`config.Poller`（`internal/config/poll.go`）、`Server.PollConfig()` / `Server.reload()` / `Server.ReloadConfig()` / `Server.SaveConfig()`（`internal/server/reload.go`、`save.go`）；`POST /admin/config/reload` 只收 POST，校验失败回 400。
- **校验失败**：保留旧快照继续服务，日志打 warn，接口返回 400 并带上完整错误列表；同时把**最后一次成功生效那份文件的原始字节**吐进进程工作目录的 **`config.inuse.json`**（固定名、覆盖写，只留最近一次证据），让操作者拿真实基线去对照自己改坏的那份。首次加载就失败时不存在「正在使用的配置」，不落文件。生效状态里的 `proxy` 只在成功时更新——被拒绝的新配置不改变「正在用什么」。
- **不刷屏**：同一份坏内容只判一次、只落一份证据（按内容哈希去重）——轮询下这条是必需品，没有它每个周期都会重复拒绝一遍；文件消失之类的故障也只上报一次，重新读到完整内容后复位。
- 拒绝记录同时进监控：overview 的 `config.last_error` / `last_dump` / `dumps`，页头那行变警示色并把原因全文放在悬停提示里，设置面板顶部也逐条列出（见 [monitoring.md](monitoring.md)）。

## 8. WebUI 与文件的契约

> **状态**：已实现。面板在监控页顶栏唯一的齿轮按钮里（结构化表单，不是 JSON 文本编辑器），下面是它背后的接口。

写操作一律**整份 PUT**，不做增量 patch，也**不做乐观锁**：

| 接口 | 语义 |
|---|---|
| `GET /admin/config` | 返回**当前生效**那份文件的原始内容（`{path, content}`）+ `Allow: GET, HEAD, PUT`。刻意不是「磁盘那份」：磁盘上可能正躺着一份被拒绝的新内容，表单要从能服务的基线出发 |
| `PUT /admin/config` | 请求体 `{"content": "<整份 JSON 文本>"}`，上限 1 MiB。校验通过 → 备份 → 原子落盘 → 立即应用，返回 `{path, mounts, proxy}`；校验不过返回 400 并列出**全部**定位错误（磁盘一字节不动）；落盘或应用失败返回 500（含服务端原文，例如只读挂载的 `read-only file system`） |
| `GET /admin/config/default` | 出厂那份（`{path, content}`），供面板「加载默认配置」填表，**不自动保存** |
| `POST /admin/config/reload` | 人工立即重读并应用，返回纯文本生效挂载点数 |

没有 `etag` / `If-Match`：两个页面同时编辑就是后保存的赢，退路是同目录那份 `config.json.bak`（只留一版）。这是有意的取舍——乐观锁要引入「磁盘比界面新」这一类需要向用户解释的状态，而这份配置的写者本来就是一两个人。

落盘方式固定（`Server.writeConfig`）：

1. 覆盖前把**旧文件**复制为 `config.json.bak`（只留一版；旧文件本就不存在时跳过——首次创建失败不该留下一个自锁的 `.bak`）
2. 写 `config.json.tmp`（同目录，权限 0644）
3. `fsync` 文件 → `rename` 覆盖 `config.json` → `fsync` 目录；任一步失败清掉 `.tmp` 并报错

这样断电/崩溃时文件要么是旧的、要么是新的，不会出现半份 JSON。目录必须可写：`rename` 是目录操作，只给文件写权限不够（容器里 `/data/conf` 已 chown 给运行用户）。

错误口径与其余接口一致：`text/plain` 英文原文，不用 200 假装成功，不把 500 伪装成 400。

## 9. 与缓存的关系

- 缓存库目录 = `<cache_dir>/<mount>/`（`mount` 去掉首斜杠直接当目录名），**`mount` 就是库名**；`protocol` 不在路径里额外占一层（它已在 `mount` 首段），只决定用哪套解析规则。
- pip 在该库内先按可选的 **rel 层**（pypi 无，pytorch 是 `cu130/`、`cpu/`）展开，再落「包名@版本 / 上游名」；版本目录里一份 `_meta.json`，只存 `created_at` / `upstream` / `index_url`，不存文件清单。详见 [index-url-simple.md](index-url-simple.md) 与 [cache.md](cache.md)。
- 改 `url` 不动缓存（只换回源地址）；改 `stale_on_error` 也不动缓存，它只决定回源失败时给不给旧数据，与目录布局、新鲜度窗口无关，可按挂载点随时开关；改 `mount` 或上游 `name` 等于换目录，旧目录成为孤儿。
- 孤儿目录**不自动删除**：启动时扫一遍缓存根，把不在当前映射里的库名打成 warn 列出，交给人决定；配额淘汰只作用于当前挂载点，不碰孤儿。
- `protocol` 不参与拼目录，改它不会换库；但换协议后路径解析规则不同，旧键通常解读不出新结构，表现为无法命中。

## 10. 迁移（人工动作）

代码不读旧格式，也不做自动转换、导出、回退或双读（见 AGENTS.md）：

- 原来写在 `config.yaml` 里的运行参数逐项改写成同名环境变量，然后**删掉那个文件**：`listen` → `PIPEVINE_LISTEN`、`cache_dir` → `PIPEVINE_CACHE_DIR`、`cache_total_bytes` → `PIPEVINE_CACHE_TOTAL_BYTES`、`metadata_ttl` → `PIPEVINE_METADATA_TTL`、`fallback_cooldown` → `PIPEVINE_FALLBACK_COOLDOWN`、`upstream_header_timeout` → `PIPEVINE_UPSTREAM_HEADER_TIMEOUT`、`upstream_idle_timeout` → `PIPEVINE_UPSTREAM_IDLE_TIMEOUT`（`bandwidth` 本来就是环境变量）。
- 原来的 `routes.json` → 重命名成 `config.json`，把原本的顶层 `mounts` 整段包进 `routes` 板块，原来 `PIPEVINE_PROXY` 的值写进 `proxy` 板块；然后**删掉旧的 `routes.json`**、从环境里去掉 `PIPEVINE_PROXY`（改用 `PIPEVINE_CONFIG` 指新文件）。代码不认 `routes.json`，也不读 `PIPEVINE_PROXY`，留着不会被读到，缺 `config.json` 就是启动失败。
- yaml 里还留着 `mounts` 段 → 直接删掉，内容按本文契约手抄进 `config.json`。
- 旧缓存目录不迁移、不改名：`mount` 或上游 `name` 变了就是新目录，旧目录留给人处理。

## 11. 当前配置：六个挂载点

实际映射只写在仓库根的 [`config.json`](../config.json)，本文不再重复其内容，避免文档与配置两份漂移。

六个挂载点：pip 两个（`/pip/pypi/`、`/pip/pytorch/`），apt 四个（`/apt/ubuntu/`、`/apt/debian/`，以及 22.04 的 `/apt/nvidia-cuda-2204/` 与 24.04 的 `/apt/nvidia-cuda-2404/`，两套 CUDA 包不能混用）。pip 的 base 写到**索引页根**，客户端 URL 因此不含 `simple/`、`whl/`；apt 的 base 仍是仓库根（`deb` URI 就是它）。

## 12. 落地位置

| 文件 | 改动 |
|---|---|
| `internal/config/file.go` | `config.json` 两个板块的结构体、解码与全量校验（`ParseFile`）、板块前缀报错、`DeriveID`、`ProxyDisplay`、出厂路径 `FactoryConfigPath` |
| `internal/config/env.go` | 运行参数全部来自 `PIPEVINE_*`，flag 一次性覆盖（`Overrides`），错误按变量名一次报完 |
| `internal/config/config.go` | `Load(overrides)` 返回 `(Config, *File, error)`：环境变量取运行参数，挂载点与代理全部来自 config.json |
| `internal/config/poll.go` | `Poller`：每 `ConfigPoll` 重读路径，连续两轮内容一致才交付 |
| `internal/server/reload.go` | 唯一的 `reload` 路径、`markLoaded`、拒绝时把生效配置吐成固定名 `config.inuse.json`、监控用的 `ConfigState()` |
| `internal/server/save.go` | `ReadConfig` / `ReadFactoryConfig` / `SaveConfig`（校验 → 备份 → 原子写 → 应用，全程握 `reloadMu`） |
| `internal/server/server.go` | 路由表与代理改为可原子替换的快照（`applyMounts(mounts, proxy)`） |
| `internal/admin/config.go` | `GET/PUT /admin/config`、`GET /admin/config/default` 的 HTTP 层与状态码分类 |
| `internal/admin/page.html` | 顶栏齿轮入口 + 设置面板（结构化表单、定位标红、保存结果） |
| `cmd/pipevine/main.go` | `-config` 等覆盖 flag、`SIGHUP` 处理、`srv.PollConfig()`、`-dump` 打印配置来源与生效代理 |
| `config.yaml` | 已删除（运行参数全部改走 `PIPEVINE_*`，见第 10 节的人工动作） |

## 13. 本期不做

- 源站健康探测与自动降级（现有冷却窗口已够）
- 权重 / 随机 / 并发竞速（出口带宽稀缺，见 design.md 2.3）
- WebUI 的历史版本管理（只留 `.bak` 一版）
- 缓存清理操作（面板只改配置）
- JSON 文本编辑器形态（面板是结构化表单；要文本编辑就直接改文件，热加载同样吃进）
- 多实例共享同一 `config.json` 的分布式一致性（单机单写者假设，不做 etag / 乐观锁）
