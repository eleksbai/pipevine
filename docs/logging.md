# 访问日志设计

目标：一行日志能立刻回答三件事——谁在请求什么包、命中还是回源、慢在哪一段。

## 行格式

统一字段顺序，一行一个事件：

```
<来源> <对端> <事件> <包@版本> <路径> <状态词> <状态码> <字节数> <耗时>
```

| 字段 | 取值 | 说明 |
|---|---|---|
| 来源 | `client` / `browser` / `upstream` | 按路径首段判定：首段是协议名（`pip`、`apt`）记 `client`（包管理器）；其余记 `browser`；`upstream` 是本服务→源站 |
| 对端 | 客户端 IP / 源站域名 | client / browser 行是客户端地址，upstream 行是本次命中的上游 |
| 事件 | `REQ` / `END` | 失败也用 `END`，原因由后面字段表达；`browser` 行只有 `REQ` |
| 包@版本 | `numpy@2.3.1` / `numpy@*` / `-` | 索引页无版本写 `@*`；识别不出包名（未登记文件、apt 文件）写 `-`；同一次请求所有行相同，靠它配对 |
| 路径 | `/pip/pypi/six/` / `/pip/pytorch/packages/49/d3/b844......typing_extensions-4.16.0-py3-none-any.whl` | 客户端请求的完整 URI；超过 32 字节时压成「前 32 字节`......`最后一段」，见下文「长路径压缩」 |
| 状态词 | `REQ` 行写判定（`hit` / `miss`），`END` 行写终态（见下节） | 仅 `client` 行有；`-` 只出现在 `END` 行，表示没走到缓存判定（非法路径、未登记文件名） |
| 耗时 | `114ms` / `9.8s` / `337ms/114.6s` | `REQ` 行不打印；upstream 行写两段 |

源站只在 `upstream` 行的对端字段出现一次，`client` 行不再末尾括注——路径本身能看出是 pip 还是 apt，具体走了哪台上游看同一时刻的 `upstream` 行。

`browser` 是浏览器、探活这类不进缓存的访问（未知挂载点 404 等）：进来就打一行 `REQ`，到路径字段结束，不打 `END`，也不带状态词与耗时：

```shell
browser 127.0.0.1 REQ - /favicon.ico
```

监控首页 `/`、管理接口 `/admin/*` 与 `/llms.txt`、`/capabilities.txt` **不写访问日志**：页面每 1 秒轮询一次，照常记录会淹没包流量；后台自身的错误另有 WARN 日志。

判定只看路径首段，与 `routes.json` 当前内容无关：`/pip/pypi`（缺末尾斜杠）首段是 `pip`，也算 `client`，不因它最后走重定向而变成 `browser`。

### END 行的终态词

`REQ` 行在请求进入时就打，那时只确定「准备怎么给」，写的是**判定**（`hit` / `miss`）；`END` 行在收尾时打，写**终态**——最后真给成了什么。终态由「状态码 → 客户端是否断开 → 判定」三层推出，handler 的 21 个错误早退分支不逐个写词：

| 终态 | 含义 | 计入 |
|---|---|---|
| `hit` | 本地有效副本直接发送 | `hits` |
| `hit_revalidated` | 副本过期，带 ETag 问上游得 304，仍发本地副本 | `hits` |
| `miss_fetched` | 回源成功并落盘 | `misses` |
| `served_stale` | 回源失败，退回已过期的本地副本（当前总是这样，`stale_on_error` 尚未生效） | `misses` |
| `bypass` | HEAD / Range / 条件请求透传，不落盘 | 不计 |
| `upstream_error` | 回源连不上、上游 5xx、或 200 头部已发出而正文中断 | `fails` |
| `not_found` | 上游 404/410，或本地产物不存在（pip 未登记的文件名、apt 挂载点根） | `fails` |
| `local_error` | 自己的读盘失败（我们发出的 500，不含上游 500 原样透出） | `fails` |
| `client_abort` | 客户端中途断开 | `aborts` |
| `bad_request` | 方法或路径不合法（405 / 400） | 不计 |
| `-` | 没走到任何缓存判定（补斜杠 301 这类不登记任务的路径） | 不计 |

- 计数全部在 `END` 定格，进行中的大文件不会提前撑大 `hits`；页面瞬时值与日志 `END` 严格同源。
- `hits + misses + fails` 是命中率分母，`bypass` 与 `bad_request` 不在其中（前者没读缓存对象，后者是客户端用错，不算服务侧失败）。
- 响应头 `X-Pipevine-Cache` 仍是判定四值 `hit` / `miss` / `stale` / `bypass`，给 pip / apt 看，与这里的词表不同名不同集合；`stale` 对应终态 `served_stale`。
- 监控页进行中的行用的是另一套**过程态**词（`running` / `refetching` / `revalidating` / `waiting` / `bypassing` / `stale_serving`），见 [监控接口文档](monitoring.md)。

### 级别颜色

终端里 `WARN` 标黄、`ERROR` 标红，`INFO` / `DEBUG` 保持本色：

- 只给级别标签上色，行内容（时间、消息、`k=v` 字段）全是纯文本，`grep` / `awk` 按列切不受影响。
- 是否上色看 stdout 是不是字符设备：直连终端才开，重定向到文件、管道给 `tee` / `journald` 时自动关，日志文件里不会出现 ANSI 转义。

### 长路径压缩

上游把文件按哈希打散到深层目录（`packages/<2hex>/<2hex>/<64hex>/`），原样打印一行能到几百字节，把真正有用的包名挤到屏幕外。规则是：

- 路径长度 ≤ `32 + 6 + len(最后一段)` 时原样打印，索引页、短文件路径都不受影响。
- 超过时压成 `前 32 字节` + `......`（六个点）+ `最后一段`（文件名）；最后一段超过 32 字节时整行还会更长，仍按此规则不截断文件名。
- 末尾是 `/` 的路径取上一段当最后一段（如 `/pip/pypi/charset-normalizer/`），不会出现省略号后面空着。
- 压缩在请求进入时做一次，同一次请求的 `client` / `browser` / `upstream` 各行用同一个压缩结果，仍可按路径配对。

```shell
# 原文 133 字节，压完 32 + 6 + 41 = 79 字节
client 127.0.0.1 REQ typing_extensions@4.16.0 /pip/pytorch/packages/49/d3/b844......typing_extensions-4.16.0-py3-none-any.whl miss
```

## 客户端 → 缓存

```shell
# 没有缓存（miss）：进来就打 REQ，结束补 END（终态 miss_fetched）
client 127.0.0.1 REQ charset-normalizer@* /pip/pypi/charset-normalizer/ miss
client 127.0.0.1 END charset-normalizer@* /pip/pypi/charset-normalizer/ miss_fetched 200 1.6MB 114.4s

# 有缓存且未超阈值（hit，≤400KB）：一行
client 127.0.0.1 END idna@3.10 /pip/pypi/idna/idna-3.10-py3-none-any.whl hit 200 61.2KB 3ms

# 有缓存但超阈值（hit，>400KB）：两行，REQ 带已知体积
client 127.0.0.1 REQ torch@2.5.1 /pip/pypi/torch/torch-2.5.1-cp312-cp312-manylinux1_x86_64.whl hit 180MB
client 127.0.0.1 END torch@2.5.1 /pip/pypi/torch/torch-2.5.1-cp312-cp312-manylinux1_x86_64.whl hit 200 180MB 1.8s

# 失败也有 END，且不再是「和成功同词的 miss」：状态码直接定格成 upstream_error
client 127.0.0.1 END certifi@2024.8.30 /pip/pypi/certifi/certifi-2024.8.30-py3-none-any.whl upstream_error 502 0B 10.0s
```

`REQ` 行只在体积已知时带长度（hit 带 `meta.Size`，miss 进来时还不知道，留空），长度一律以 `END` 行为准。

## 缓存 → 上游

```shell
# 每次回源成对出现；END 把「拿到响应头」和「正文收完」拆开写
upstream pypi.org REQ charset-normalizer@* /pip/pypi/charset-normalizer/
upstream pypi.org END charset-normalizer@* /pip/pypi/charset-normalizer/ 200 1.6MB 337ms/114.6s

# 连接失败 / 超时 / 5xx 尝试下一个源站
upstream pypi.org END certifi@2024.8.30 /pip/pypi/certifi/certifi-2024.8.30-py3-none-any.whl failed dial-timeout 10.0s
```

- upstream 行的耗时写两段 `头/尾`：前一个是从发出请求到收到响应头，后一个到正文读入完毕。
- 两者差值就是正文传输本身的开销（上例 114.6s − 0.337s ≈ 114.3s 全花在搬 1.6MB 上）。
- 回源失败写成 `failed <原因> <耗时>`，原因取 `dns` / `timeout` / `refused` / `reset` / `eof` / `canceled` / `error` 之一；状态码已知（如 5xx）时不写 `failed`，直接记状态码。

### 选择阶段的 WARN（切上游）

切上游是诊断日志，不走上面那套字段，顺序固定为「挂载点 包 当前上游 结论」，全英文，字段之间只用空格分开、不写 `mount=` / `pkg=` 这类前缀——这行是给人读的，不是给解析器读的：

```shell
WARN /pip/pypi/ knishio-kcore@* https://pypi.tuna.tsinghua.edu.cn/simple/ no data (404), trying next https://pypi.org/simple/
WARN /pip/pypi/ not-a-real-pkg-zzz@* https://pypi.org/simple/ no data (404), no more upstream
```

- `no data (<code>)`：上游明确答复没有这个对象（404/410）；只有开了 `fallback_on_not_found` 的挂载点会因此切上游，未开启时直接回 404，不打这行。
- `failed (<code>)`：5xx / 429；`failed (<err>)`：连不上、超时。两者都会进冷却窗口。
- 最后一个上游写 `no more upstream`，不假装还有下一个。

## 分场景设计：客户端 → 缓存

判定都在请求进入的那一刻完成：miss 看是否命中，hit 看已知 `Size`；结果好不好要到 `END` 才定格。所以 `REQ` 只可能是 `hit` / `miss`，终态词只在 `END` 出现，而 `REQ` 的时间戳仍然是请求开始时刻。

| 场景 | 进来时已知 | REQ 判定 | 行数 | END 终态 |
|---|---|---|---|---|
| 1 没有缓存 | 未命中 | `miss` | 2：`REQ` 立即打，结束补 `END` | `miss_fetched`；失败 `upstream_error` / `not_found` |
| 2 有缓存（未过期） | `meta.Size` | `hit`，`Size > 带宽×2s`（默认 400KB）才补 `REQ` | 未超 1 行 `END`；超过 2 行 | `hit`；读盘失败 `local_error` |
| 3 副本过期复验 | 已过期，带 ETag | `miss`（问过上游） | 2 | 304 → `hit_revalidated`，200 → `miss_fetched`，上游失败发旧副本 → `served_stale` |
| 4 HEAD 透传（bypass）或 HEAD 命中 | 无正文 | 不判（HEAD 一律不打 `REQ`） | 1 行 `END`；回源时另有 2 行 upstream | `bypass`；失败 `upstream_error` |

### 场景 1：没有缓存 —— 一律两行

回源要等上游，长度也要等响应头才知道，进来时无从判断快慢（TTFB 之外还有传输，无法预估），所以不设阈值，进来就打：

```shell
client 127.0.0.1 REQ six@1.16.0 /pip/pypi/six/six-1.16.0-py2.py3-none-any.whl miss
client 127.0.0.1 END six@1.16.0 /pip/pypi/six/six-1.16.0-py2.py3-none-any.whl miss_fetched 200 11.0KB 88ms
```

代价是冷装多几行：`pip install requests` 冷装约 15 行（5 个轮子 + 10 个索引页），热装只剩 5 行左右。

### 场景 2：有缓存 —— 按体积判断

命中时 `Open` 已经拿到 `Size`，直接按体积定。阈值不是写死的，而是由带宽推出来：**阈值 = 带宽 × 2s**，默认 200KB/s 时为 **400KB**。

- 未超 400KB：一行 `END`（six、idna、requests、certifi、urllib3 283KB、pydantic 400KB 边界、fastapi 全家桶）
- 超过 400KB：两行，`REQ` 带已知体积（pillow 4.5MB、numpy 18MB、scipy 40MB、opencv 60MB、torch 180MB；1–3MB 的常见索引页也在这档）

为什么按 200KB/s 而不是本地磁盘速度：本服务是对外提供网络服务，命中后还要把数据推给客户端，瓶颈在链路不在磁盘。10MB 按 200KB/s 要 50s，早就该看到进度；400KB 只需 2s，人还不觉得卡。回源链路快慢不影响日志行数（miss 一律两行），所以不需要为它再配一个参数。

### 体积分档（换算参考）

| 档 | 体积 | 传输耗时 @200KB/s（仅参考） | 命中行数 | 典型包 |
|---|---|---|---|---|
| T0 | ≤64KB | ≤0.3s | 单行 | typing-extensions 46KB、charset-normalizer 48KB、idna 61KB、requests 63KB、six 11KB、sniffio 10KB、annotated-types 13KB |
| T1 | 64–256KB | 0.3–1.3s | 单行 | starlette 70KB、anyio 95KB、click 97KB、fastapi 100KB、certifi 160KB |
| T2 | 256KB–1MB | 1.3–5s | ≤400KB 单行，超过则两行 | urllib3 283KB、protobuf 300KB、pydantic 400KB |
| T3 | 1–3MB | 5–15s | 两行 | pydantic-core 1.9MB、setuptools 1.2MB、pip 2.1MB |
| T4 | 3–10MB | 15–50s | 两行 | pillow 4.5MB、tokenizers 3.2MB、grpcio 6MB、matplotlib 8MB |
| T5 | 10–20MB | 50–100s | 两行 | transformers 10MB、pandas 12MB、numpy 18MB |
| T6 | ≥40MB | ≥3min | 两行 | scipy 40MB、opencv-python 60MB、torch 180MB |

轮子体积取 cp312 manylinux / py3-none-any 的量级参考，同包不同版本相差 10–20%；要精确值对 PyPI 发 HEAD 读 `Content-Length` 即可，不必下载。索引页跟 release 数量成正比，热门包（pillow、numpy、torch）常在 1–3MB，冷装时两行日志的大头往往是索引页而不是轮子。

### 带宽假设与环境变量

这个值只描述「本服务 → 客户端」这一段下行链路。回源（本服务 → PyPI）不参与日志判定——miss 一律两行，不按体积分流，也不需要为它配带宽。

| 名字 | 来源 | 默认 | 说明 |
|---|---|---|---|
| `PIPEVINE_BANDWIDTH` | 环境变量 | `200KB` | 下行带宽，接受 `200KB` / `512KB` / `2MB`，KB、MB 按 1024 进制，与日志里的 KB 一致 |

唯一派生量：命中阈值 = `带宽 × 2s`（默认 400KB）。分档表里的 `@200KB/s` 只是按同一数字做的量级换算，不参与判定。启动时把生效值打进日志（如 `bandwidth 200KB/s, slow threshold 400KB`），免得有人对着日志问"为什么这条只有一行"。调带宽只设环境变量 `PIPEVINE_BANDWIDTH`：运行参数没有配置文件，命令行也没有对应 flag，改完重启即生效。

有回源才会有 upstream 行，所以 upstream 天然成对出现，不需要参与阈值判定。

## 规则

1. 没有缓存（含副本过期）的请求必定两行；有缓存按 `Size > 带宽×2s`（默认 400KB）决定，两行时先进 `REQ`；无论单行双行、成功失败都有 `END`。
2. 单行请求只打 `END`，字段与双行版本完全一致，便于同一套 awk 处理。
3. 时间语义固定：client 的耗时从收到请求算到最后一个字节发出；upstream 的 `a/b` 分别到响应头、到正文收完并落盘。
4. 字节数 = 实际收发的正文字节，client 行是发给客户端的，upstream 行是从上游读入的。
5. 源站只出现在 `upstream` 行的对端字段，`client` 行不重复括注。
6. `browser` 只有进入时一行 `REQ`，没有 `END`、没有状态词与耗时；哪些请求算 `browser` 只看路径首段是否是协议名（`pip`、`apt`）。
7. `REQ` 打判定词、`END` 打终态词，两套不混用；终态由状态码、客户端断开与判定依次推出，handler 的错误分支不各自选词。

## 实现位置

| 文件 | 改动 |
|---|---|
| `internal/logging/logging.go` | 紧凑单行格式；终端下 WARN 黄 / ERROR 红（`isTerminal` 判定后自动关色）|
| `internal/httpx/access.go` | 字段拼装、场景判定、`REQ`/`END` 事件、终态词（`terminalState`）、耗时两段、长路径压缩（`shortURI`） |
| `internal/pip/handler.go` | 四个调用点：`serveIndex` / `serveFile` / `proxyHead` / `proxyHeadURL` |
| `internal/pip/label.go` | 索引页产出补 `@*`（文件页已是 `name@version`） |
| `internal/apt/handler.go` | 对齐同一套行格式 |
| `internal/server/server.go` | `sourceOf`：按路径首段判定来源（`pip` / `apt` → `client`，其余 → `browser`），未见挂载点的响应走 `serveLocal`；`/admin/*` 与两份 AI 文档直接交给 admin handler，不走访问日志 |
| `internal/config/config.go` | 解析 `PIPEVINE_BANDWIDTH`（默认 `200KB`），算出慢阈值 |

以上已落地：格式与场景判定在 `internal/httpx/access.go`，带宽在 `internal/config/config.go` 解析（写错单位启动即报错），启动时打印生效值（`下行带宽 200KB/s 慢阈值 400KB`）；apt 已换到同一套行格式。

## 相对现状的改动

- 事件从散文式的 `fetching upstream` / `took 337ms` 改为固定字段，便于 grep、awk 和看板。
- `END` 行的状态词从「判定」换成「终态」：失败不再和成功回源同写 `miss`，非法请求与 4xx 也不再有 `done` 兜底。
- `REQ` 行改为按场景打出：miss 必打、hit 仅超阈值（默认 400KB）时打，判定都在请求进入时完成，时间戳就是真实起点。
- upstream 从「只报响应头耗时」改成 `337ms/114.6s` 两段，避免把 337ms 误读成整条请求的耗时。
- `client` 行不再在末尾括注源站。
- 包@版本沿用现有 `Label` 的产出（`six@1.5.0`），索引页补成 `six@*`；多客户端并发装同一版本时这组字段会重名，需要严格区分再另加序号。
