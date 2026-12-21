# 缓存目录布局设计（pip）

pip 缓存按四层组织：**挂载点 / rel 层 / 包名@版本 / 上游**，元数据随版本目录存放。不再镜像上游路径，本节所有取舍只看一个指标：性能与可管理性。

> **状态**：设计稿，代码未落地。当前实现是 `<协议>/<别名>/<上游相对路径>` 的镜像布局。URL 三段关系、配置字段与命中流程的定稿见 [index-url-simple.md](index-url-simple.md)，本文补充目录布局的细节、性能账与落地位置。apt 不受本文影响，继续保持镜像布局（`InRelease`、`by-hash` 没有「包名 + 版本」可归约）。

## 1. 结构

```
<cache_dir>/pip/pypi/                base https://pypi.org/simple/（rel 层为空）
├── _tmp/                            下载中的临时文件
├── _root/official/index.html        挂载点根索引（= 全站项目列表，pip 不请求）
├── six@index/                       包 six 的索引页（伪版本）
│   ├── _meta.json
│   └── official/
│       ├── index.html               ← https://pypi.org/simple/six/ 的上游原文
│       └── index.html.pvmeta
├── six@1.5.0/
│   ├── _meta.json                   ★ 创建时间 + 上游指向
│   ├── official/
│   │   ├── six-1.5.0-py2.py3-none-any.whl
│   │   └── six-1.5.0-py2.py3-none-any.whl.pvmeta
│   └── tuna/six-1.5.0-py2.py3-none-any.whl
└── _misc/3f9a1c02-weird-name.asc    解析不出包名@版本的兜底

<cache_dir>/pip/pytorch/             base https://download.pytorch.org/whl/
├── _tmp/
├── _root/official/index.html        …/whl/（rel 为空的挂载点根）
├── cu130@index/official/index.html  …/whl/cu130/（channel 列表页）
├── cu130/                           ← rel 层（= channel）
│   ├── torch@index/
│   │   ├── _meta.json
│   │   └── official/index.html      ← …/whl/cu130/torch/
│   ├── torch@2.9.0+cu130/
│   │   ├── _meta.json
│   │   └── official/torch-2.9.0+cu130-cp312-cp312-linux_x86_64.whl
│   └── torchvision@0.24.0+cu130/official/torchvision-0.24.0+cu130-…whl
└── cpu/                             ← rel 层
    ├── torch@index/official/index.html      ← …/whl/cpu/torch/
    └── torch@2.9.0+cpu/official/torch-2.9.0+cpu-cp312-…whl
```

| 层 | 取值 | 职责 |
|---|---|---|
| `<cache_dir>/<mount>/` | `mount` 字面值（`/pip/pypi/` → `pip/pypi/`） | 缓存库、配额、统计、孤儿判定的单位；`protocol` 不再占一层（已在 `mount` 首段） |
| rel 层（可选、可多段） | 索引页 `rel` 去掉最后一段 | channel / 命名空间隔离；pypi 无，pytorch 是 `cu130/`、`cpu/` |
| `<包名>@<版本>` | PEP 503 包名 + 原样版本 | 管理单元：一个版本一个目录，淘汰即整体 `RemoveAll` |
| `_meta.json` | 固定名 | 创建时间与上游指向，见第 4 节 |
| `<上游名>` | `upstreams[].name` | 同一版本按来源分开，互不覆盖 |
| `<文件名>` | 上游原始文件名（`%2B` 已解码） | 不改名，便于与索引页 `#sha256=` 对照 |

## 2. 索引页为什么是 `@index`

索引页没有版本，用伪版本 `index` 放进同一层：

- `six@index` 与 `six@1.5.0` 在 `ls` 里相邻；字母排在数字之后，索引页固定显示在该包版本列表的末尾。
- 不含通配字符，shell 里直接 `ls six@index`，不需要引号。
- `index` 不是合法的 PEP 440 版本串，私有源即使出现异常版本名也不会与它撞目录。

**channel 就是 rel 层的一个目录。** base 写到索引页根（`https://download.pytorch.org/whl/`）后，`cu130`、`cpu` 不再属于 base，而是客户端 URL 带进来的 `rel` 的第一段；索引页 `rel` 去掉最后的包名，剩下的就是 rel 层：

```
cu130/torch@index/official/index.html    ← pytorch cu130
cpu/torch@index/official/index.html      ← pytorch cpu
six@index/official/index.html            ← pypi（rel 层为空）
_root/official/index.html                ← 挂载点根索引
```

同一个包在不同 rel 层各有一份索引目录（`cu130/torch@index` 与 `cpu/torch@index`），互不覆盖；`du -sh cu130/` 与整层删除都直接可用。

## 3. 键的生成（定位是 O(1)）

### 3.1 文件页

请求 `/pip/pytorch/cu130/torch-2.9.0+cu130-cp312-cp312-linux_x86_64.whl`：

```
URL 拆两段：rel 层 cu130/  +  文件名 torch-2.9.0+cu130-…whl
文件名 → 发行名 torch，版本 2.9.0+cu130
磁盘键 → cu130/torch@2.9.0+cu130/official/torch-2.9.0+cu130-cp312-cp312-linux_x86_64.whl
```

- wheel：剥 `.whl` 后按 `-` 切分，**第 1 段是发行名、第 2 段是版本**（规范要求发行名里的 `-` 写成 `_`，第 1 段不会断裂）；第 3 段若是 build tag（纯数字）必须丢掉——`/whl/torch/` 里就有 28 个六段名如 `torch-2.10.0-1-cp312-none-macosx_11_0_arm64.whl`，否则同一版本会按平台裂成多个目录，整体 `RemoveAll` 的"不会半套"当场失效。`+cu130` 这类 local version 原样保留。
- sdist：取最后一个 `-` 之前为名、之后为版本（兼容历史上带 `-` 的包名），再按 PEP 440 形态校验。
- PEP 658 的 `.whl.metadata` 先剥后缀再解析，与所属 wheel 落同一目录。
- 文件名先 percent-decode 再入键：同一张 PyTorch 索引页里 `%2B` 与 `+` 并存（实测 `torch-2.14.0%2Brocm7.14-1-…whl` 与 `torch-2.14.0+rocm7.14-1-…whl` 是同一个文件），不归一就会落两份、回源两次。
- **rel 层来自 URL，不来自文件名**：链接是服务端按所属索引页改写的，所以文件 URL 里文件名之前那段必然等于登记它的索引页的 rel 层。channel 因此天然分开（`cu130/` 与 `cpu/` 是两个前缀），不需要"同名文件降级到 `<channel>/` 子目录"那套补丁。
- 主机名不参与键：PyTorch 的链接可能在 `download.pytorch.org` 与 `download-r2.pytorch.org` 之间漂移。文件的绝对回源 URL **不落盘存**，需要回源时从该 rel 层的索引页原文现解析（`_meta.json` 的 `index_url` 只用来指明解析哪一页）。

**关键点：磁盘定位不查任何表**。键由「rel 层 + 文件名解析结果」直接算出；只有需要回源时才要 URL（内存登记表 → 索引页原文），命中已有文件连表都不查（第 7 节）。

### 3.2 索引页

规则只有一条：**`rel` 的最后一段是包名，前面所有段拼成 rel 层**。不需要 channel 配置或白名单，目录层直接按路径段展开。base 写到索引页根，客户端 URL 里已经没有 `simple/`、`whl/`：

| 挂载点 | 客户端请求 | `rel` | rel 层 | 回源 URL | 磁盘键 |
|---|---|---|---|---|---|
| pypi | `/pip/pypi/six/` | `six/` | 空 | `https://pypi.org/simple/six/` | `six@index/official/index.html` |
| pytorch | `/pip/pytorch/cu130/torch/` | `cu130/torch/` | `cu130` | `…/whl/cu130/torch/` | `cu130/torch@index/official/index.html` |
| pytorch | `/pip/pytorch/cu130/`（列表页） | `cu130/` | 空 | `…/whl/cu130/` | `cu130@index/official/index.html` |
| 任意 | `/pip/pypi/` | 空 | — | base 本身 | `_root/official/index.html` |

- 列表页只有一段，按同一规则把 `cu130` 当包名、rel 层为空，落成顶层伪包 `cu130@index`；pip 不请求这类页面，只有人工访问才产生。
- 把 base 写深一层（`…/whl/cu130/`）客户端 URL 更短，但 rel 层就没了，一个挂载点只能服务一个 channel。
- 只有索引页受 base 影响；文件键由 URL 与文件名解析，**换 base 不会让已缓存的 wheel 失效**，只会失效 `*@index`（以及 rel 层变化后新键对不上旧目录，旧目录成孤儿）。

### 3.3 兜底

解析失败（`.asc`、旧式 `.egg`、私有源不合规命名）→ `_misc/<sha8(相对路径)>-<basename>`，仍可命中、仍走归属校验，只是不参与版本目录管理。

### 3.4 安全

所有目录名都由解析结果重建（包名过 PEP 503 规范化、版本仅保留白名单字符、上游名由配置校验），不使用客户端原始路径拼盘。rel 层虽然是 URL 带过来的，也逐段过同样的白名单（字母、数字、`-`、`_`、`.`，**首字符不能是 `_` 或 `.`**）并拒绝 `.`/`..` 与超长段——否则客户端可以用 `/pip/pytorch/_misc/…` 这类路径碰到保留区，路径穿越也就有了入口。

安全边界只卡**回源**，不卡命中：要回源的文件必须能在上游索引页原文里找到（或已在内存登记表里）；磁盘上已有的文件直接发。

### 3.5 多 channel 上游示例（PyTorch）

客户端：

```bash
pip install --index-url http://127.0.0.1:6181/pip/pytorch/cu130/ --trusted-host 127.0.0.1 torch torchvision
```

配置（base 写到索引页根，channel 由客户端 URL 提供）：

```json
{
  "protocol": "pip",
  "mount": "/pip/pytorch/",
  "upstreams": [{ "name": "official", "url": "https://download.pytorch.org/whl/" }],
  "quota_bytes": 2147483648
}
```

请求到落盘的完整链路：

| 客户端请求 | `rel` | 回源 URL | 磁盘键 |
|---|---|---|---|
| `/pip/pytorch/cu130/` | `cu130/` | `…/whl/cu130/` | `cu130@index/official/index.html` |
| `/pip/pytorch/cu130/torch/` | `cu130/torch/` | `…/whl/cu130/torch/` | `cu130/torch@index/official/index.html` |
| `/pip/pytorch/cu130/torch-2.9.0+cu130-cp312-…whl` | `cu130/torch-2.9.0+cu130-…whl` | `…/whl/cu130/torch-2.9.0+cu130-…whl` | `cu130/torch@2.9.0+cu130/official/torch-2.9.0+cu130-cp312-…whl` |
| `/pip/pytorch/cpu/torch/` | `cpu/torch/` | `…/whl/cpu/torch/` | `cpu/torch@index/official/index.html` |
| `/pip/pytorch/cpu/torch-2.9.0+cpu-cp312-…whl` | `cpu/torch-2.9.0+cpu-…whl` | `…/whl/cpu/torch-2.9.0+cpu-…whl` | `cpu/torch@2.9.0+cpu/official/torch-2.9.0+cpu-cp312-…whl` |

- `+cu130` 与 `+cpu` 既分在 rel 层，也分在版本号里，两处冗余但同源；可以只删一个 channel。
- 新 channel（`cu131`、`rocm7`）出现时零配置：它就是路径里多出来的一段。
- 跨 rel 重复落盘是已接受的代价：实测 `…/whl/cu130/torch/` 的 291 个 wheel **全部**也出现在 `…/whl/torch/` 里，所以同一个挂载点上先后用过 `…/pip/pytorch/` 与 `…/pip/pytorch/cu130/` 时，同一批轮子会落两份（详见 index-url-simple.md 第 5 节）。

## 4. 元数据 `_meta.json`

### 4.1 内容（每份只三个字段）

```json
{
  "created_at": "2026-12-08T20:11:04+08:00",
  "upstream": "official",
  "index_url": "https://download.pytorch.org/whl/cu130/torch/"
}
```

- `created_at`：目录第一次落文件的时间。淘汰看的是目录 mtime，这个字段只用于展示与排障。
- `upstream`：归属的上游名，即目录里那一层 `official/`，重启后不必再猜来源。
- `index_url`：这个版本是从哪张索引页来的，需要回源时直接拿它定位重解析哪一页。

**不存文件清单、不存 `version`**。每个文件的 size / ETag / Content-Type 在它自己的 `.pvmeta` 里，sha256 在索引页的 `#sha256=` 上，都能现取；少存一份就少一处会与索引页不一致的副本（实测一张 `/whl/torch/` 列 360 个版本、291–3588 个 wheel，逐文件落库就是一份注定会与索引页打架的冗余副本）。索引页目录（`<rel 层>/包名@index/_meta.json`）形状相同，`index_url` 就是该页自己的上游地址。

### 4.2 与 `.pvmeta` 的分工

| 文件 | 粒度 | 内容 | 谁用 |
|---|---|---|---|
| `_meta.json` | 目录（版本或索引页） | `created_at`、`upstream`、`index_url` | 排障、重启后定位归属索引页 |
| `<对象>.pvmeta` | 对象 | ETag、Last-Modified、Content-Type、Size、`fetched_at` | 条件请求、`ServeContent`、文件级 size 与校验 |

两层分开是有意的：`_meta.json` 写入频率极低（只在目录创建时写一次），`.pvmeta` 每次落盘写一次、304 只刷 `fetched_at`。如果把 pvmeta 合并进 `_meta.json`，热路径能省一次 `open`+`read`（实测约 15–30µs），但会让 `Commit` 逻辑分叉，相对 200KB/s 的传输是噪声，本期不做。

命中次数不落 `.pvmeta`：监控后台的 `hits` 只存在内存清单里（`Alias.Touch` 累加 `IndexObject.Hits`），重启归零。这样命中路径完全不写磁盘，也不会因为刷 mtime 影响淘汰判据。

### 4.3 写入时机（懒）

- **版本目录与它的 `_meta.json` 只在真正有文件落盘时才创建**。索引页刷新不预给页面上列出的几百个版本建目录（`/whl/torch/` 一张页就列 360 个），否则只会造出一堆空壳：`du` 看不见但配额算得见，淘汰时 `RemoveAll` 回收不了几个字节却被当成"刚访问过"。
- 因此**索引页刷新完全不碰版本目录**，目录 mtime 天然只反映真实读写，不需要"重写元数据后 `chtimes` 复原 mtime"这类修补。
- 内存登记表（`文件名 → 上游 URL`）在改写索引页时顺手建立，立即生效；落盘只写目录级的三个字段。
- 写盘顺序：`_tmp` → 确认对象完整（`Content-Length` 对得上，或 chunked 自带终止块）→ `rename`（沿用 `store.Commit`）。算不出完整性的响应不 `rename`：删临时文件、记录失败，并把已按 200 开头的响应掐断，让客户端重试而不是收下半截——版本目录只在文件真正落盘时才创建，因此失败不留任何痕迹。
- 锁的粒度是**版本目录**，不是包：并发安装同一包的多个版本不会互相阻塞。

### 4.4 启动与恢复

- **不需要启动时全量重建**：命中只靠「rel 层 + 文件名」算键查盘，磁盘上文件存在就是"曾经按索引页落下来"的自证，所以重启后已缓存的 wheel 仍然可发。
- 只有需要回源时才要求来路：先查内存登记表，查不到就读 `index_url`（或目录不存在时用 rel 层 + 发行名推定）那张索引页原文重解析一次补登记；解析完仍没有这个文件名才 404。
- `_meta.json` 缺失但目录里已有文件时不影响命中，只影响排障展示与回源定位（退化到按 rel 层 + 发行名推定）。
- 不做单文件快照索引：当前规模下按需重解析是百毫秒级，加快照要多维护一份一致性问题。

## 5. 性能账

| 操作 | 镜像布局（现状） | 本设计 | 说明 |
|---|---|---|---|
| 命中定位 | 路径直接可用 | 路径直接可用 | 都不查目录 |
| 路径深度 | 6–7 层（`packages/aa/bb/<64hex>/file`） | 4–5 层（`cu130/torch@2.9.0+cu130/official/file`，rel 为空时 4 层） | dentry 查找少 2–3 次 |
| 同目录条目数 | 每目录 1–2 项（哈希打散） | 每版本目录 1–30 项 | 单目录 readdir 都很小 |
| 淘汰扫描 | O(文件数)：walk 全部文件 | O(版本数)：stat 版本目录 | torch cu130 一个版本 5 个文件，numpy 更多 |
| 删除一个版本 | 逐文件删除，遗留空目录 | 一次 `RemoveAll` 整个目录 | 顺带解决空目录不回收 |
| 元数据写放大 | 每包一份 `_maps/<sha>.json`，整份重写 | 索引页刷新零写入；每版本一份 ~200B，只在文件落盘时写 | `numpy` 级包从 700KB/次降到 0 |
| 并发写冲突 | 包级一把锁 | 版本目录级锁 | 多版本并发安装不排队 |
| inode / 目录数 | 每文件 3 层哈希目录 | 每版本 1 目录 + 每上游 1 目录 | inode 与目录数都显著减少 |
| 启动成本 | 只 stat 库目录 | 同样不读任何元数据 | 命中不依赖登记表（4.4），启动仍是 O(挂载点数) |

两个补充判断：

- **不分片**。挂载点根下直接放 rel 层与 `包名@版本` 目录，按需缓存通常几千到几万条，ext4 有 `dir_index`，点查是 O(log n)。若实测单目录超过约 5 万条导致 `ls`/全量 walk 变慢，再插入首字母分片层（`s/six@1.5.0/`），改动只有键构造函数一行，文档无需重写。
- **不合并 pvmeta**（4.3 已说明）。

## 6. 淘汰

- **默认关闭**：全局环境变量 `PIPEVINE_CACHE_TOTAL_BYTES` 不设（=0）时每个挂载点的 quota 都是 0，`maybeTrim` 与周期 trimmer 都直接跳过，磁盘只增不减；显式配了上限（或挂载点 `quota_bytes`）才进入下面的流程。
- 单位是 **rel 层下的版本目录**：整体 `RemoveAll(cu130/torch@2.9.0+cu130)`，不会出现「同版本 linux 轮子还在、aarch64 被删」的半套状态；要清掉整个 channel 直接删 rel 目录。
- **元数据与数据同生共死**：`_meta.json` 就在被删目录里。但它**不能单独作为淘汰候选**：现有 `trimLocked` 只跳过 `.pvmeta` 与 `_tmp/`，`_meta.json` 会被当普通文件计入配额并参与 LRU，目录级淘汰必须把它排除在外——否则就是旧设计里「`_maps` 被淘汰、文件还在却 404」同一个病。
- 最近访问时间用**版本目录的 mtime**：命中时 `chtimes` 目录（一次系统调用，不写盘）。因为版本目录只在文件落盘时创建、索引页刷新不碰它（4.3），mtime 天然只反映真实读写。
- **不计入淘汰**：`_tmp/`（临时文件）、`*@index/`（索引页与其元数据）、`_meta.json`；rel 层目录本身不是淘汰单位，只汇总大小。
- `_misc/` 下的文件按单文件参与淘汰。
- 配额仍是挂载点级（`quota_bytes`），不按包、rel 层或上游再切。

## 7. 请求流程

**索引页** `/pip/pytorch/cu130/torch/`：

1. 键 = `cu130/torch@index/official/index.html`，`.pvmeta.fetched_at` 在新鲜窗口内 → 读磁盘上的**上游原文**流式改写返回，不碰任何版本目录；
2. 窗口已过 → 发条件请求（`If-None-Match` / `If-Modified-Since`）；304 只刷 `fetched_at`，200 则边写 `_tmp` 边替换原文；按主流 CDN 的做法，这一步放后台做（serve-stale-while-revalidate），同页单飞合并，客户端不等；
3. 回源失败 → 看该挂载点在 `config.json` 里的 `routes.mounts[i].stale_on_error`：默认 `false` 直接回 502 告知上游异常；置 `true` 才返回本地陈旧副本（`X-Pipevine-Cache: stale`，日志终态记 `served_stale`）。**当前代码尚未按此字段分支**：有陈旧副本就返回；真实失败（本地无副本）终态记 `upstream_error`；
4. 对客户端的 `Cache-Control` 由本服务给出且不长于本地窗口。

窗口来自 `config.json` 的 `routes.mounts[i].index_ttl`，不写则跟随上游 `Cache-Control`（实测两家都是 `max-age=600`），上游没发头时兜底 `5m`。详见 [index-url-simple.md](index-url-simple.md) 第 8 节。

**文件页** `/pip/pytorch/cu130/torch-2.9.0+cu130-cp312-…whl`：

1. 拆 rel 层 + 解析文件名 → `cu130/torch@2.9.0+cu130/official/…`；
2. 本地已有 → 直接 `ServeContent`（sendfile），**不查登记表、不碰索引页**；
3. 本地没有 → 要回源地址：查内存登记表；查不到就按 `_meta.json` 的 `index_url`（或 rel 层 + 发行名）重解析索引页原文补登记；**仍然拿不到 URL 才 404**；
4. 回源成功 → 到这一步才创建目录、写 `_meta.json` 与对象文件。

**多上游顺序**：当前首个上游 → 其余上游（只看已缓存，不回源其他上游）→ 都未命中才回源首个上游。主备切换不会重复下载。

## 8. 不再镜像布局的代价

| 失去 | 说明 |
|---|---|
| 与上游目录对齐 | 不能 `rsync` 缓存去对上游，也不能把缓存目录直接当静态镜像发布 |
| 按上游 URL 反推路径 | 文件 URL 里的路径段（`packages/ca/15/<64hex>/`）与磁盘位置无关，只能由「rel 层 + 文件名」算键 |
| 回源地址靠现算 | 文件的绝对 URL 不落盘，需要回源时重解析索引页原文（实测一张页 16KB–1.3MB，百毫秒级） |

换来的是第 5 节的性能账和「按版本管理」的直观性。客户端不受影响——pip 只看到服务端 URL。

## 9. 迁移

- 旧键（`packages/…`、`_index/…`、`_maps/…`）与新布局无交集，旧缓存不可复用，建议清空 pip 缓存目录让其重新生长。
- apt 挂载点原样保留。
- 迁移脚本本期不做：旧文件缺少上游名与版本归属。

## 10. 落地位置

| 文件 | 改动 |
|---|---|
| `internal/pip/keys.go`（新增） | 「rel 层 + 文件名」→ `rel/包名@版本/上游名/文件`、索引 rel → `rel/包名@index`、rel 层逐段白名单、兜底键 |
| `internal/pip/catalog.go`（新增） | 内存登记表（文件名 → 上游 URL）+ `_meta.json` 三字段落盘（只写一次）+ 需要回源时按 `index_url` 重解析补登记，取代 `registry.go` |
| `internal/pip/registry.go` | 由 catalog 取代后删除 |
| `internal/pip/handler.go` | 索引页/文件页的键生成改新布局；链接改写逻辑不变 |
| `internal/cache/store.go` | 淘汰以版本目录为单位、按目录 mtime 排序、排除 `_tmp/` 与 `*@index/`；`Commit` 已能 `MkdirAll` 深层键，缓存层无需改动 |
| `internal/httpx/access.go` | `upstream` 行对端改用上游 `name` |
| `docs/routing.md` | `upstreams[].name` 必填（已完成） |

## 11. 本期不做

- 改写后的索引页按上游 ETag 落一份副本（当前是每次响应时现改写）。
- 首字母分片（实测超阈值再加）
- 包级单文件快照索引（加快启动）
- 跨上游去重（同版本多份是有意为之）
- 按保留策略回收（只留最近 N 个版本）
- WebUI 的缓存写操作（清空版本、按上游清理）
