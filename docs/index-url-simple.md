# pip：从配置到缓存目录（简易版）

`config.json`、客户端 URL 与磁盘路径三者的关系速览。侧重配置、URL 与目录布局，设计来源见 [routing.md](routing.md) 与 [cache.md](cache.md)。

> 状态：本文描述的是**设计稿**。映射已经落在可整份读写的 `config.json`，但当前代码的磁盘仍是「挂载点内镜像上游路径」的旧布局，`包名@版本/上游` 目录未落地。apt 不参与新布局，继续镜像。

## 1. 四个决定路径的对象

- **客户端 index-url**：客户端命令行里填的地址，决定请求前缀，也决定要装的包名怎么进 URL。
- **mount**：配置里的挂载前缀。服务端用它从请求 URL 里切出相对路径 `rel`，它同时是缓存库的目录名。
- **上游 url**：`rel` 拼到哪个地址后面去回源，填的是上游的**索引页根**。
- **缓存路径**：对象最终落在磁盘的哪里。

四个对象串成三条式子：客户端 URL = `mount` + `rel`；上游 URL = 上游 base + `rel`；磁盘路径 = 库目录 + 缓存键。

其中库目录就是 `<cache_dir>/<mount>/`（`mount` 去掉首尾斜杠直接当目录名），由配置直接给出；缓存键的第一层是 **rel 层** = `rel` 去掉最后一段剩下的那些路径段，**可以为空**：`six/` 的 rel 层为空，`cu130/torch/` 是 `cu130/`。所以 pypi 的包目录直接挂在挂载点目录下，pytorch 的挂在 `cu130/` 下；再往下才是 `包名@版本/上游/文件`（规则见第 6 节）。所以要回答"某个包落在哪个目录"，看的是 URL 里的路径段和文件名，不是配置——**配置只决定往哪走，不决定放哪**。

PyPI 与 PyTorch 走同一套逻辑，差别只在配置写法与上游自身的路径形状：PyPI 的索引页根是 `simple/`，PyTorch 是 `whl/`，这一段写进 `upstreams[].url`，客户端 URL 和 `rel` 都不再重复它。

## 2. 配置文件

查找顺序，前者覆盖后者：命令行 `-config <path>` → 环境变量 `PIPEVINE_CONFIG` → 默认 `./config.json`。相对路径按进程工作目录解析；冻结的是**路径**，文件内容随热重载变化。

运行参数没有别的配置文件，全部来自 `PIPEVINE_*` 环境变量（`PIPEVINE_LISTEN`、`PIPEVINE_CACHE_DIR`、缓存上限、各超时、`PIPEVINE_LOG_LEVEL`、`PIPEVINE_BANDWIDTH`），启动即冻结。挂载点映射、索引页的更新策略、回源失败策略与**回源代理**全部写在 `config.json`——因为它要被程序整份读、整份写、整份轮询重载，还要被网页表单覆写，YAML 会丢注释和缩进。

```json
{
  "routes": {
    "mounts": [
      {
        "protocol": "pip",
        "mount": "/pip/pypi/",
        "upstreams": [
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
      }
    ]
  },
  "proxy": "http://10.0.0.9:7890"
}
```

`proxy` 是回源代理板块，可整个省略（= 直连，且不读 `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY`）；写错是「这份配置被拒绝」，不是静默回落成直连。字段与生效方式见 [routing.md](routing.md) 第 4 节。

字段要点（定位串也是这个形状，报错时写作 `config.json: routes.mounts[1].stale_on_error: …`）：

- `routes.mounts[].protocol` 取 `pip` 或 `apt`，决定用哪套路径解析与落盘规则，不参与拼目录。
- `routes.mounts[].mount` 必须以 `/` 开头和结尾、只允许一个结尾斜杠、全局唯一；路由按**最长前缀**匹配，所以 `/pip/pypi-extra/` 不会被 `/pip/pypi/` 抢走。它同时是缓存库目录名（`/pip/pypi/` → `<cache_dir>/pip/pypi/`），改 `mount` 等于换一个缓存库，旧目录成孤儿（不自动删，启动时 warn 列出）。
- `routes.mounts[].upstreams` 至少一项，**数组顺序即优先级**，不设权重字段，也没有 `enabled` 开关：不需要的上游直接从数组里删掉，不配置即不使用。同理不留 `note`，给人看的说明放文档。
- `upstreams[].name` 必填且不从 host 推导，取值形如 `official`；它是缓存目录层与日志里的对端名，改名等于换目录。
- `upstreams[].url` 缺末尾 `/` 会自动补，填的是上游**索引页根**——`https://pypi.org/simple/`、`https://download.pytorch.org/whl/`，而不是 host 根。base 只到索引页根为止，剩下的路径段成为缓存目录的 rel 层（见第 5 节）；写深一层（如 `…/whl/cu130/`）客户端 URL 更短，但 rel 层就没了，一个挂载点只能服务一个 channel。文件回源用登记表里的绝对 URL，不受 base 影响。
- `index_ttl` 可选，是索引页的重新验证窗口。不写就**照 HTTP 的做法跟随上游响应里的 `Cache-Control`**——实测 pypi 发 `max-age=600, public`，download.pytorch.org 发 `max-age=600, public, must-revalidate`，上游没发任何新鲜度头时兜底 `5m`。显式写 `"index_ttl": "60s"` 是覆盖它，代价见第 8 节：窗口比源站自声明的小，多出来的部分基本是 304 空转。它只管索引页，wheel 落盘后不再复检。
- `stale_on_error` 可选，是**挂载点级**的回源失败策略（当前代码尚未按它分支，见第 8 节）。不写（默认 `false`）= 上游超时 / 连不上 / 回 5xx 时如实返回 502 告知客户端异常；写 `true` 才退化为本地过期副本并回 `X-Pipevine-Cache: stale`（第 8 节）。同一份文件里各挂载点取值互不影响：pytorch 这种大轮子、弱网下容易超时的挂载点可以开，pypi 保持默认。
- `fallback_on_not_found` 默认 false（404 不切源站）；主上游是镜像站时打开它（`/pip/pypi/` 就开着）：镜像站回 404 不算源站故障，继续问下一个上游，所有上游都 404 才回 404。语义与 404 不冷却的细节见 [routing.md](routing.md) 4.2。`quota_bytes` 为 0 表示跟随全局上限在挂载点间均分；全局 `PIPEVINE_CACHE_TOTAL_BYTES` 不写即不限制，不做任何淘汰。

校验是"全部错误一次报完"，带字段路径定位（Go 切片风格，如 `routes.mounts[1].upstreams[0].url`、`proxy`，不是 RFC 6901 的 JSON Pointer）；**未知键忽略**（WebUI 会夹带临时字段），把 `upstreams` 写成单数不会因"未知字段"报错，但缺失的 `upstreams` 本身就是一条 `routes.mounts[i].upstreams` 错误。改完保存即生效（手改文件最长两个周期，网页保存当场生效）：进程每 1 秒按路径重读一次，**连续两轮读到同一份内容**才认为写完并校验，所以没写完的中间态进不了校验；不做文件监听（watch 会随目录替换静默失效），也不用 `size`/`mtime` 门控（保留 mtime 的替换会永久漏检）。`SIGHUP` 与 `POST /admin/config/reload` 保留为人工立即触发，监控页设置面板的保存走 `PUT /admin/config`（先校验、后原子写盘、再立即应用）。校验不过保留旧表，并把当前生效那份吐成固定名 `config.inuse.json`，详见 [routing.md](routing.md) 第 7、8 节。

## 3. 客户端 index-url

base 就是上游的索引页根，`simple/`、`whl/` 不再出现在客户端 URL 里：

```bash
# PyPI：官方是 https://pypi.org/simple/，客户端只换掉前缀
pip install --index-url http://127.0.0.1:6181/pip/pypi/ --trusted-host 127.0.0.1 six

# PyTorch cu130：官方是 https://download.pytorch.org/whl/cu130/
pip install --index-url http://127.0.0.1:6181/pip/pytorch/cu130/ --trusted-host 127.0.0.1 torch torchvision
```

pip 只发两类请求。一类是索引页，以 `/` 结尾，列出某个包有哪些可用文件；一类是文件页，真正下载的产物。文件 URL 不是客户端拼的，而是服务端取到上游索引页后改写链接得到的：新链接 = `mount` + **该索引页的 rel 层** + 文件名，所以文件与它的索引页永远落在同一个前缀下。因此任何文件下载之前，必然先有一次索引页缓存。

两个判断规则：

1. **channel 不是配置项**。`cu130`、`cpu`、未来的 `cu131`、`rocm7` 只是路径里多一段，零配置隔离。
2. **判断"是不是文件"不看主机名**，只看路径是否以 `/` 结尾。PyPI 的文件在 `files.pythonhosted.org`、PyTorch 的在 `download-r2`，链接漂移到 CDN 域不影响识别。

## 4. 请求到回源

- pypi 索引页：`/pip/pypi/six/` → `rel` = `six/` → rel 层为空 → 回源 `https://pypi.org/simple/six/`
- pypi 文件页：客户端拿到的是 `files.pythonhosted.org` 的链接，服务端改写成 `/pip/pypi/six-1.5.0-py2.py3-none-any.whl`（rel 层为空，不带上游的 `packages/ca/…`）；回源目标记在元数据里，不经过 base 拼接
- pytorch 索引页：`/pip/pytorch/cu130/torch/` → `rel` = `cu130/torch/` → rel 层 `cu130/` → 回源 `https://download.pytorch.org/whl/cu130/torch/`
- pytorch 文件页：`/pip/pytorch/cu130/torch-2.9.0+cu130-cp312-….whl` → rel 层同样是 `cu130/` → 实际 host 可能是 `download-r2.pytorch.org`

索引页回源是 base 加 `rel` 的直接拼接，不补斜杠、不做路径清理；因为 base 已经到索引页根，`rel` 直接从包名（或 channel）开始。文件页回源查登记表，而不是拼 base。这也是为什么改 base 只影响索引页，不影响已下载的 wheel。

## 5. 缓存目录布局

顶层固定为 `<cache_dir>/<mount>/`。其下第一层是**可选的 rel 层**（pypi 没有，pytorch 是 `cu130/`、`cpu/`），再往下才是包目录。`_tmp/`、`_root/`、`_misc/` 只在挂载点顶层出现；下划线前缀、以及包目录必含 `@`，保证 rel 目录和包目录不会混。

### 5.1 PyPI：`six@1.5.0`

```
<cache_dir>/pip/pypi/                             ← rel 层为空，包目录直接在挂载点下
├── _tmp/
├── _root/official/index.html                     ← 挂载点根索引（pip 不请求）
├── six@index/
│   ├── _meta.json
│   └── official/
│       ├── index.html                            ← https://pypi.org/simple/six/
│       └── index.html.pvmeta
├── six@1.5.0/
│   ├── _meta.json                                ← 创建时间 + 上游指向
│   └── official/
│       ├── six-1.5.0-py2.py3-none-any.whl
│       └── six-1.5.0-py2.py3-none-any.whl.pvmeta
└── _misc/3f9a1c02-weird-name.asc                 ← 解析不出包名版本的兜底
```

### 5.2 PyTorch cu130

```
<cache_dir>/pip/pytorch/
├── _tmp/
├── _root/official/index.html                       ← …/whl/（rel 为空的挂载点根）
├── cu130@index/official/index.html                 ← …/whl/cu130/（channel 列表页）
├── cu130/                                          ← rel 层
│   ├── torch@index/
│   │   ├── _meta.json
│   │   └── official/index.html                     ← …/whl/cu130/torch/
│   ├── torch@2.9.0+cu130/
│   │   ├── _meta.json
│   │   └── official/torch-2.9.0+cu130-cp312-cp312-linux_x86_64.whl
│   └── torchvision@0.24.0+cu130/
│       └── official/torchvision-0.24.0+cu130-cp312-cp312-linux_x86_64.whl
└── cpu/                                            ← rel 层
    ├── torch@index/
    │   └── official/index.html                     ← …/whl/cpu/torch/
    └── torch@2.9.0+cpu/
        └── official/torch-2.9.0+cpu-cp312-cp312-linux_x86_64.whl
```

几个容易误会的点：

- **索引页没有版本**，用伪版本 `index` 占同一层，所以 `ls` 里 `six@index` 排在 `six@1.5.0` 之后，看着像一个包的"版本 + 索引"清单。同一个包在不同 rel 层各有一份索引目录（`cu130/torch@index` 与 `cpu/torch@index`），不会互相覆盖。
- **channel 现在就是一个目录**。`cu130/`、`cpu/` 各自成一层，`du -sh cu130/`、整层删掉一个 channel 都直接可用；channel 同时也在版本号里（`torch-2.9.0+cu130-…whl` → `cu130/torch@2.9.0+cu130`），两处冗余但同源。
- **跨 rel 重复落盘是必然的，按代价接受**：同一个文件被两个前缀下的索引页列出时，各存一份。实测 `download.pytorch.org/whl/cu130/torch/` 的 291 个 wheel **全部**也出现在 `whl/torch/` 里，所以客户端在同一个挂载点上先后用过 `…/pip/pytorch/` 与 `…/pip/pytorch/cu130/`，同一批 GB 级轮子就会落两份，配额占用翻倍（下载本身不会翻倍，单飞按缓存键合并，两个键就是两次回源）。接受它的理由：去重要么跨 rel 建二级索引、要么硬链接，都比省下的磁盘贵；想回避就只能一个挂载点只服务一个 channel 视图。
- **磁盘深度比旧布局浅**。旧的是 `packages/aa/bb/<64hex>/文件`，新的是 `rel/包@版本/上游/文件`：rel 为空时三层，一段前缀时四层。
- **文件名不改**，保留上游原名，方便和索引页里的 `#sha256=` 对照；URL 里的 `%2B` 先解码、落地就是 `+`（归一规则见第 6 节）。

## 6. 缓存键怎么算

**文件页**：包与版本拿文件名反推。wheel 先剥 `.whl`、按 `-` 切分，**取第 1 段作发行名、第 2 段作版本**（规范要求发行名里的 `-` 写成 `_`，所以第 1 段不会断裂）；第 3 段若是 build tag（纯数字）必须丢掉——`/whl/torch/` 里就有 28 个六段名如 `torch-2.10.0-1-cp312-none-macosx_11_0_arm64.whl`，版本是 `2.10.0` 而不是 `2.10.0-1-cp312-…`，否则同一个版本会按平台裂成多个目录，"整体 `RemoveAll` 不会半套"当场失效。sdist 取**最后**一个 `-` 分割，兼容历史上带连字符的包名；`.whl.metadata` 先剥后缀再按所属 wheel 解析。解析失败（`.asc`、旧式 `.egg`、私有源乱命名）落 `_misc/<sha8>-<basename>`，仍可命中。rel 层直接取 URL 里文件名之前的那段——链接是服务端按索引页改写的，所以它必然等于登记它的索引页的 rel 层。

**索引页**：规则只有一条——`rel` 的**最后一段是包名**，前面所有段拼成 **rel 层**。`six/` 的 rel 层为空 → `six@index/official/index.html`；`cu130/torch/` 的 rel 层是 `cu130` → `cu130/torch@index/official/index.html`。列表页（`rel` = `cu130/`）只有一段，按同一规则把 `cu130` 当包名、rel 层为空，落成顶层伪包 `cu130@index`；`rel` 为空的挂载点根落 `_root/`。

键全部由解析结果重建（包名过 PEP 503 规范化、版本只留白名单字符、上游名由配置校验），客户端原始路径不直接拼盘；rel 层虽然是 URL 带过来的，也逐段过同样的白名单（字母、数字、`-`、`_`、`.`，**首字符不能是 `_` 或 `.`**，否则客户端能靠 `/pip/pytorch/_misc/…` 这类路径碰到保留区）并拒绝 `.`/`..` 与超长段，路径穿越构造不出来。

文件名先 percent-decode 再入键：同一张 PyTorch 索引页里 `torch-2.14.0%2Brocm7.14-1-cp312-….whl` 和 `torch-2.14.0+rocm7.14-1-cp312-….whl` 是同一个文件，不归一就会落两份、回源两次。解码后 `+` 就按 `+` 入键也按 `+` 落盘。

## 7. 元数据两个文件

`_meta.json` 只存两件事——创建时间与上游指向：

```json
{
  "created_at": "2026-12-08T20:11:04+08:00",
  "upstream": "official",
  "index_url": "https://pypi.org/simple/six/"
}
```

- `created_at`：目录第一次落文件的时间。淘汰看的是目录 mtime，这个字段只用于展示与排障。
- `upstream`：归属的上游名，也就是目录里那一层 `official/`，重启后不必再猜来源。
- `index_url`：这个版本是从哪张索引页来的，重解析时直接用它，不用靠 rel 层 + 包名反推。

**不存文件清单**。每个文件的 size / ETag / Content-Type 在它自己的 `.pvmeta` 里，sha256 在索引页的 `#sha256=` 上，都能现取；少存一份就少一处会与索引页不一致的副本。索引页目录里那份 `_meta.json` 形状相同，`index_url` 就是该页自己的上游地址。

**只有上游索引页里出现过的文件名才能下载**，客户端拼出来的一律 404 且不回源。整条链是**懒**的：

- 索引页缓存的是**上游原始 HTML**（外加 `.pvmeta`），URL 改写只在响应客户端时流式进行，**改写结果不落盘**。
- 改写时顺手把 `文件名 → 上游 URL` 记进内存登记表；**版本目录和它里的 `_meta.json` 只在真正有文件落盘时才创建**。索引页刷新不会预先给页面上列出的几百个版本建目录（`/whl/torch/` 一张页就列 360 个），否则只会造出一堆只有元数据、没有数据的空壳：`du` 看不见但配额算得见，淘汰时 `RemoveAll` 回收不了几个字节却被当成"刚访问过"。
- 一个版本目录只对应一张索引页，`index_url` 在第一个文件落盘时一并写入，重启后不必再推该重解析哪一页。不存在按页聚合的 `indexes` 映射——每张索引页自己的目录已经记着它自己的来源。

边界只卡**回源**，不卡命中：磁盘上已有的文件就是"曾经按索引页落下来"的自证，算得出键、文件存在就直接发，不必再查登记（否则索引页原文一丢或文件已被上游下架，已缓存的 GB 级轮子会集体 404）。需要回源时才要求来路：内存登记表查不到就读磁盘上那张索引页原文、重新解析一次补登记；已有版本目录用 `_meta.json` 里的 `index_url`，目录还不存在时按 rel 层 + 由文件名反推的发行名定位索引页键（`cu130` + `torch` → `cu130/torch@index/official/index.html`，pypi 则是空的 rel 层 + `six` → `six@index/…`）。解析完仍然没有这个文件名才 404。真正的边界始终是"这个文件名出现在上游索引页里"或"它已经在盘上"，`_meta.json` 只是派生物，不是客户端拼接路径能绕过的入参。

旁边的 `.pvmeta` 管对象自己那一层：ETag、Last-Modified、Content-Type、Size、`fetched_at`、命中数，供条件请求与 `ServeContent` 用——文件级的 size 与校验就在这里，不在 `_meta.json` 里。未变化时零额外写入：到了 `index_ttl` 走条件请求，304 只刷新 `fetched_at`，一个版本目录都不碰。

懒更新顺带保住了淘汰判据：版本目录的 mtime 只由"文件落盘"和"命中时 `chtimes`"两种事件推进，不会出现索引页刷新给名下所有已缓存版本集体续命、把"按版本淘汰"退化成"按包淘汰"。

## 8. 命中与回源

一句话概括时机：**索引页只缓存上游原文、按 `index_ttl` 复验、响应时才改写；包数据懒更新，用到才落盘。**

索引页完全照 HTTP 的 freshness + revalidation 模型走（RFC 9111），算键 `cu130/torch@index/official/index.html`（pypi 则是 `six@index/official/index.html`，rel 层为空）：

- `now - fetched_at ≤` 新鲜窗口（来自 `index_ttl`，未配置则用上游 `max-age` 或兜底 `5m`）：把磁盘上的原始 HTML 流式改写后直接返回，一次回源都不发。
- 超过窗口：拿存下来的 `ETag` / `Last-Modified` 发条件请求（`If-None-Match` / `If-Modified-Since`）。304 只刷 `fetched_at`，内容不动；200 则边写 `_tmp` 边替换原文，同样边落盘边改写。实测 pypi 与 download.pytorch.org 都对 `If-None-Match` 回 304，代价是一次 RTT 加几百字节。
- 复验失败（上游超时、5xx）：**默认如实告知客户端上游异常**（502），不提供过期副本；只有该挂载点在 `config.json` 里写了 `stale_on_error: true` 时才退化为本地陈旧副本，响应头 `X-Pipevine-Cache: stale`，日志的终态词记 `served_stale`。**当前代码总是这样做**（字段已解析但未分支），见 [design.md](design.md) 15.2。策略按挂载点取值，同一份文件里 pypi 可以不给旧数据、pytorch 给。两种策略分别对应「宁可失败也不给旧数据」和「弱网下宁可给旧数据」。`download.pytorch.org` 发的是 `max-age=600, public, must-revalidate`，严格讲 `must-revalidate` 不允许验证失败时供陈旧内容，所以保留陈旧副本等于显式放弃这层语义，必须由配置开启。

改写结果不落盘，一致性优先于省一次解析。

窗口一旦比源站自声明的小，把复验放在请求路径上就会让每个过期请求多等一次 RTT，而且多出的那部分基本空转（内容在 CDN 边缘本来就缓存 600s）。所以按主流 CDN 的做法把复验挡在响应之外：**serve-stale-while-revalidate** —— 窗口一过照常返回本地原文，同时后台发一次条件请求，谁都不等（nginx `proxy_cache_use_stale updating`、`proxy_cache_background_update`，CDN 侧的 `stale-while-revalidate` 就是同一个模型）；同一张页的后台复验要单飞合并，避免 20 个客户端各触发一次。

对客户端的响应头由本服务给出，与本地新鲜窗口对齐：索引页发 `Cache-Control: public, max-age=<窗口>`，另给一个按改写结果算的弱 `ETag`（页面内容随 mount 变，不能沿用上游 ETag）；wheel 是内容不可变对象、名字里就带着版本，直接发 `Cache-Control: public, max-age=31536000, immutable`，等同于 CDN 对带指纹静态资源的处理。对外的 `max-age` 不能长于本地窗口：发得比本地久，pip/uv 自己的 http cache 会在这段时间里根本不回本服务，服务端把窗口调多小都无效。

文件页：由文件名算出 `six@1.5.0`、由 URL 算出 rel 层 → **本地有就 `ServeContent`（sendfile），不查登记、不碰索引页** → 没有才要回源地址：查内存登记表拿 `upstream` 与 `url` → 查不到就按 `index_url` 重解析已缓存的索引页原文补登记（目录不存在时用 rel 层 + 发行名定索引页键）→ **仍然拿不到 URL 才 404** → 回源成功后到这一步才创建 `rel/包@版本/上游/` 并写 `_meta.json`。文件内容不做时效判断，落了就一直在，直到被淘汰。

多上游时：当前首个上游 → 其余上游（只查本地已缓存，不回源它们）→ 都不命中才回源首个上游，所以主备切换不会重复下载。

两个要认的代价：原文落盘就把索引页体积计入配额（`/whl/torch/` 1.3 MB，根索引更大）；命中时也要重扫整页改写，热包索引页是主要的 CPU 开销。改成按上游 ETag 缓存一份改写副本可以省掉重扫，但多一份盘与多一份不一致。

## 9. 淘汰与改配置

- 淘汰单位是 rel 层下的 `包名@版本` 目录，整体 `RemoveAll`，不会出现"linux 轮子还在、aarch64 被删"的半套状态；要清掉整个 channel 就直接删 rel 目录。
- **元数据与数据同生共死**：`_meta.json` 就在被删目录里，随 `RemoveAll` 一起消失。但它**不能单独作为淘汰候选**：现有实现只跳过 `.pvmeta` 与 `_tmp/`，`_meta.json` 会被当普通文件计入配额并参与 LRU，而目录级淘汰必须把它排除在外，否则就是旧设计里"`_maps` 被淘汰导致文件还在却 404"同一个病。
- 最近访问时间用版本目录 mtime，命中时 `chtimes` 一下目录。因为版本目录只在文件落盘时创建、索引页刷新不碰它（第 7 节），mtime 天然只反映真实读写，不需要额外的 `chtimes` 复原。`_tmp/` 与 `*@index/` 不计入淘汰；rel 层目录本身不是淘汰单位，只汇总大小；配额仍是挂载点级。
- 改 `upstreams[].url`：缓存不受影响，只是回源换了地址；已落盘的 `_meta.json` 里的 `index_url` 仍是旧地址，靠它复验会失败，下一次索引页刷新写入新值即可。
- 改 `index_ttl`：只影响索引页的复验频率，不动任何已缓存的 wheel。不写 = 跟随上游 `Cache-Control`；写 `0` = 每个索引页请求都做一次条件请求；调小要同时压低对外的 `max-age`（第 8 节）。
- 改 `stale_on_error`：只改回源失败时的行为，不动缓存、不动复验窗口，可随时按挂载点单独开关。
- 改 `mount` 或 `upstreams[].name`：等于换目录，旧目录成孤儿，不自动删。
- 改 base（如 `…/whl/` → `…/whl/cu130/`）：只让 `*@index` 失效，wheel 继续有效；代价是客户端 URL 少一段，而少掉的正是 rel 层的来源，所有 channel 会挤进同一层。
- 上游换索引页根导致 rel 层变化（如 `…/whl/` → `…/stable/`）：旧 rel 目录成孤儿，不自动删。

## 10. 与现状的差异

现在的实现里映射已经在 `config.json` 的 `routes` 板块（可整份读写、网页保存或改完自动重载，见 routing.md），磁盘却还没跟上：缓存键仍是上游相对路径的镜像（`_index/<rel>index.html`、`packages/aa/bb/<hex>/…`、`_maps/<sha8>.json`），因此路径里没有包与版本维度，只能按文件名清理。新布局要补的三件事里，「上游在配置里有稳定 `name`」与「映射搬进可整份读写的 JSON」已经落地（`name` 目前只是配置里的身份，尚未成为目录层），剩下的就是磁盘以 rel 层 + 版本目录为管理单位。客户端填的 index-url 只少了 `simple/`、`whl/` 那一段（第 3 节）。
