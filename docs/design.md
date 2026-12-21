# Pipevine 设计文档

日期：2026-12-07 · 更新：2026-12-19 · 状态：M1（pip）/ M4（apt）/ M6 监控后台（含 `config.json` 在线编辑）已实现；M2 / M3 / M5 未开始

本文档是设计决策的唯一记录处，后续调整直接改这里。

## 1. 背景与目标

场景约束：

- 部署环境出口带宽小且不稳定（典型为内网，不限于内网）；并发量大但每条流速率低（k 级）
- 部署在低配置设备上；偏好零运维、单容器交付
- 无权限管理需求（能连到端口即视为可信；部署在什么网络由部署方决定，需要更强边界时在反向代理层加认证）

目标：

- 为 pip / npm / go / apt / docker 五类包获取提供中间缓存：首拉穿透回源并落盘，二次请求命中本地
- 弱网下不让客户端空等：边下载边发送（tee），请求到达即开始回源流转发
- 一个镜像、一个进程、一个二进制

非目标（明确不做）：

- 用户 / 权限 / 配额体系
- 通用 HTTP 正向代理；TLS MITM（不签发根证书）
- 多进程拆分（管理后台独立 Python 服务、单镜像双服务——均已评估后否决）
- 跨索引合并依赖解析结果（见 3.4）

## 2. 总体架构

客户端入口：

| 入口 | 监听 | 路径 | 上游 |
|---|---|---|---|
| pip / npm / go / apt | `:6181` | `/pip/*`、`/npm/*`、`/go/*`、`/apt/*` | pypi / pytorch / npmjs / goproxy / apt 源 |
| docker Hub | `:8083` | `/v2/*`（根挂载） | `registry-1.docker.io` |
| docker TCR | `:8084` | `/v2/*`（根挂载） | TCR registry |
| 监控后台 | `:6181` | `/`、`/admin/` | 进程内任务表 + 最近访问缓冲 + `du` 用量 |

- Go 单进程、静态编译、单容器镜像
- 数据面两类监听：
  - 多上游 HTTP 端口 :6181，URL 路径即上游：`/pip/...`、`/npm/...`、`/go/...`、`/apt/...`
  - docker 每上游一个端口、根路径挂载（Registry V2 的 API 根固定为 `/v2/`，客户端不支持路径前缀）
- 挂载点以 `mount` 标识（如 `/pip/pypi/`、`/apt/ubuntu/`），去掉首尾斜杠就是缓存库目录名与统计维度；对 docker 它不出现在 URL 里（端口 + 根挂载）；一个挂载点可配**有序多上游**（主 + 备），每个上游有自己的 `name`（缓存目录里的一层），存储与统计仍按挂载点收敛。早期配置里的 `id` 字段已去掉，`mount` 全局唯一，不再另设别名
- 对外只读：主路径只有 GET/HEAD 语义与缓存填充，无写操作（管理后台除外）
- 上游白名单：只回源已配置的索引与仓库；pip 的文件回源只允许出现在上游索引页里的文件名，不信任客户端拼接的 URL（防 SSRF，同 proxpi 做法）；已落盘的文件不在此列，命中直接发
- 监控后台只读，与数据面同端口、独立 handler：只观察缓存与在途任务，不参与缓存主路径，除既有 reload 外没有写操作

### 2.1 寻址方式与客户端约束

| 客户端 | 寻址配置 | 结论 |
|---|---|---|
| pip | `--index-url` 可带任意路径前缀 | 支持路径挂载 |
| npm / yarn / pnpm | `registry` 可带任意路径前缀 | 支持路径挂载 |
| go | `GOPROXY` 可带任意路径前缀 | 支持路径挂载 |
| apt | `deb` 的 URI 可带任意路径前缀 | 支持路径挂载 |
| docker（dockerd） | `registry-mirrors` 只接受 `scheme://host[:port]`，带 path 时 daemon 启动失败（`invalid mirror: path, query, or fragment at end of the URI`）；且只对 docker.io 生效 | 只能端口 + 根挂载 |
| docker（containerd） | `hosts.toml` 的 mirror 只到 authority，请求固定 `<mirror>/v2/<repo>`，附带 `?ns=<原仓库>` | 只能端口 + 根挂载，按 registry 指向不同端口即自然分流 |
| docker（podman） | `[[registry.mirror]] location` 可带路径 | 支持，但本期不依赖 |

否决项：

- 统一 `/docker/<upstream>` 路径区分 docker 上游：dockerd 拒绝或剥离路径；`/v2/<upstream>/...` 会被解释为仓库命名空间（Harbor proxy cache 模式），须改写全部镜像引用，且与上游真实 namespace 冲突
- 单端口 + Host 头分流 docker：可行，但引入内网 DNS / 主机名维护，收益不足以抵消复杂度
- pip / apt 按协议分端口：无必要，路径前缀已足够隔离

### 2.2 上游挂载清单（初始）

| 挂载点 | 上游 base（有序主备） | 客户端配置 |
|---|---|---|
| `/pip/pypi/` | `https://pypi.org/simple/` | `--index-url http://127.0.0.1:6181/pip/pypi/` |
| `/pip/pytorch/` | `https://download.pytorch.org/whl/` | `--index-url http://127.0.0.1:6181/pip/pytorch/cu130/`（channel 由客户端 URL 给出） |
| `/npm/npmjs/` | `https://registry.npmjs.org/` 主；`https://registry.npmmirror.com/` 备 | `npm config set registry http://127.0.0.1:6181/npm/npmjs/` |
| `/go/goproxy/` | `https://proxy.golang.org/` 主；`https://goproxy.cn/` 备 | `GOPROXY=http://127.0.0.1:6181/go/goproxy` |
| `/apt/ubuntu/` | `http://archive.ubuntu.com/ubuntu/` | `deb http://127.0.0.1:6181/apt/ubuntu/ noble main` |
| `/apt/debian/` | `http://deb.debian.org/debian/` | `deb http://127.0.0.1:6181/apt/debian/ trixie main` |
| `/apt/nvidia-cuda-2204/` | `https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2204/x86_64/` | `deb http://127.0.0.1:6181/apt/nvidia-cuda-2204/ /` |
| `/apt/nvidia-cuda-2404/` | `https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2404/x86_64/` | `deb http://127.0.0.1:6181/apt/nvidia-cuda-2404/ /` |
| docker `hub` `:8083` | `registry-1.docker.io` | `registry-mirrors: ["http://127.0.0.1:8083"]` |
| docker `tcr` `:8084` | `<id>.tencentcloudcr.com` | `docker pull 127.0.0.1:8084/<ns>/<repo>` 或 containerd `hosts.toml` |

挂载点与上游 base 的映射全部由配置声明，代码不内置任何上游。映射与回源代理写在同一份 `config.json`（`routes` 与 `proxy` 两个板块，便于 WebUI 整份读写），字段与校验规则见 [routing.md](routing.md)；上游 base 填的是**索引页根**，客户端 URL、`rel` 与缓存目录的对应关系见 [index-url-simple.md](index-url-simple.md)。

### 2.3 多上游回退

- 每个挂载点配置一个**有序上游列表**（主 + 备），同一挂载点共用一个缓存库，存储按挂载点隔离
- 只在选择阶段回退：连接失败、TLS 失败、超时、`5xx`、`429` 时切下一个上游；一旦开始向客户端写字节就不再切换
- `404/410` 默认不切换（对象不存在，换上游只是多耗一次带宽）；go 挂载点按 GOPROXY 的逗号语义继续尝试下一个上游，pip 的镜像站挂载点同样打开（镜像站尚未同步到新包，见 `fallback_on_not_found`）
- 失败上游进入冷却窗口（默认 30s），窗口内直接跳过，避免每个请求都吃一次超时——弱网下超时成本很高
- 不做并发竞速（hedged request）：出口带宽稀缺，双倍回源不可接受
- 一致性以先命中者为准：对象元数据记录实际来源上游，不跨上游比对版本；镜像滞后由索引页的新鲜度窗口兜底
- 映射型协议（pip 索引页、npm 元数据）在拉元数据时就确定文件所在上游，文件请求按映射直连该上游、不重新选择；映射的上游失败时返回 5xx，不跨上游猜文件位置
- docker 不适用：端口与上游 1:1，多镜像源由客户端侧负责（dockerd `registry-mirrors` 列表 / containerd 多个 `[host]`）

配置示意（`config.json` 的 `routes.mounts[]` 片段；上游为带 `name` 的对象数组，无 `id`）：

```json
{
  "protocol": "go",
  "mount": "/go/goproxy/",
  "upstreams": [
    { "name": "google", "url": "https://proxy.golang.org/" },
    { "name": "cn", "url": "https://goproxy.cn/" }
  ],
  "fallback_on_not_found": true
}
```

`fallback_on_not_found` 默认 false，按挂载点打开：go（未实现）按逗号语义，pip 的 `/pip/pypi/` 因为主上游是镜像站也开着（镜像站回 404 不算源站故障，不冷却源站；所有上游都 404 才回 404，见 [routing.md](routing.md) 第 4.2 节）。

## 3. pip

### 3.1 传输层

- 传输走明文 HTTP，客户端以 `--index-url http://127.0.0.1:6181<prefix>` + `--trusted-host 127.0.0.1` 接入
  - PyPI：`--index-url http://127.0.0.1:6181/pip/pypi/`
  - PyTorch cu130：`--index-url http://127.0.0.1:6181/pip/pytorch/cu130/`
- 上游 base 写到上游自己的**索引页根**（`https://pypi.org/simple/`、`https://download.pytorch.org/whl/`），客户端 URL 不再重复这一段；base 以下多出来的路径段（如 `cu130`）成为缓存目录的 rel 层，见 [index-url-simple.md](index-url-simple.md)
- 风险如实说明：索引页失去传输层加密，防篡改依赖部署方的网络边界；包文件仍带索引页附带的 `#sha256=` 片段，文件级完整性可校验，页面级不可
- 支持 PEP 503 简单索引；PEP 691 JSON 格式可选

### 3.2 索引页重写

- 代理生成/改写索引页，将所有项目链接、文件链接统一改写为绝对地址，指回本服务同一 host:port 的**同一挂载前缀**
- 文件链接保留原始哈希片段（`#sha256=...`）

### 3.3 文件路由与安全

- 改写索引页时把「文件名 → 上游完整 URL」记进内存登记表；登记表按挂载点隔离，同一文件在不同 rel 层 / 不同上游互不干扰。落盘的只有上游索引页原文与版本目录级的 `_meta.json`，**不存文件清单**
- 边界只卡**回源**、不卡命中：磁盘上已有的文件直接发；要回源才要求文件名出现在上游索引页原文里（登记表查不到就按 `index_url` 重解析一次补登记），仍没有才 404 且不回源；回源按登记的上游 URL 直连，不重新参与上游选择（见 2.3）

### 3.4 多索引

- 每个索引一个挂载点，挂载点下是一个有序上游列表（见 2.2、2.3）：`/pip/pypi/`、`/pip/pytorch/`
- 挂载点与上游 base 均可配置，不假设上游存在 `/simple/` 后缀：PyPI 的索引页根是 `/simple/`，PyTorch 是 `/whl/`；`<channel>` 不写进 base，由客户端 URL 带进来
- 服务端**不合并**项目列表与文件列表（与 proxpi 的合并行为相反）
- 原因：`download.pytorch.org/whl/cu130` 的 `+cu130` 本地版本与 PyPI 同名包合并会造成版本解析歧义
- 客户端提醒：pip 会合并 `--index-url` 与 `--extra-index-url` 的候选且无优先级，路径分离只解决服务端歧义；要彻底避开混淆，同一场景只配一个索引

### 3.5 弱网下载策略（与 proxpi 的关键差异）

- proxpi：后台线程下载，0.9s 未完成即 302 让客户端回源——大文件首拉时客户端实际绕过了代理
- Pipevine：不设「超时回源」。请求到来即建立上游流，边下载边向客户端发送，同时落盘
- 同一文件的并发请求 single-flight 合并，共享同一条上游下载

## 4. npm

- registry 元数据是 CouchDB 风格 JSON：`GET <挂载>/<pkg>`；scoped 包路径为 `@scope%2Fname`（客户端也可能发 `@scope/name`），路由按原始 URL 透传，不自作解码或归一
- 客户端按 `Accept` 协商两种元数据：精简版 `application/vnd.npm.install-v1+json` 与完整版；两者**分别缓存**（缓存键含 Accept 变体，避免精简版污染完整版）
- 元数据中的 `dist.tarball` 必须改写回本挂载前缀；`dist.integrity`（sha512）原样保留，客户端仍可校验
- 缓存策略：元数据短 TTL + `ETag` 条件请求；tarball 按版本不可变，长期缓存
- tarball 只允许命中元数据登记过的 URL（同 pip 的登记表思路），未登记路径直接 404，不回源
- 客户端：`npm config set registry http://127.0.0.1:6181/npm/npmjs/`；yarn / pnpm 读同一配置项
- 上游：`registry.npmjs.org` 主、`registry.npmmirror.com` 备（有序列表，见 2.3）；两者 tarball 内容一致，`integrity` 校验可发现差异

## 5. go

- GOPROXY 是纯 GET 的固定路径集合，路径前缀完全可控：`GOPROXY=http://127.0.0.1:6181/go/goproxy`
  - `/<module>/@v/list`、`/<module>/@v/<version>.info|.mod|.zip`、`/<module>/@latest`
- 模块路径大小写转义由客户端完成（大写字母写作 `!小写`），代理按原始路径透传，不自行拼装或改写
- 校验和数据库：GOSUMDB 开启时客户端会向 proxy 请求 `/sumdb/sum.golang.org/...`（先探测 `/supported`），需透传到 `https://sum.golang.org/...`；不透传则客户端直连 sum.golang.org，内网不通会导致 `go get` 失败
- 缓存策略：`.info` / `.mod` / `.zip` 按版本不可变 → 长期缓存；`@v/list`、`@latest` 可变 → 短 TTL + 条件请求
- 404 语义要透传：模块或版本不存在时上游返回 404/410，客户端据此回退下一个 proxy 或 `direct`；不能改写成 5xx
- 上游：`proxy.golang.org` 主、`goproxy.cn` 备；go 是唯一允许在 404/410 时继续尝试下一个上游的协议（对齐 GOPROXY 逗号语义）
- 客户端：`GOPRIVATE` / `GONOPROXY` 由使用者按需配置；代理侧不改写这些语义

## 6. apt

- 一个上游仓库一个挂载点；sources.list 的 URI 即挂载前缀（末尾带 `/`）：
  `deb [signed-by=...] http://127.0.0.1:6181/apt/ubuntu/ noble main universe`
- 默认 apt 源即 http，完整性由 GPG 签名保证（InRelease/Release → Packages 哈希链），中间缓存不破坏安全模型
- 支持 If-Modified-Since 协商与 304；by-hash 目录为不可变 URL，可长期缓存
- 缓存对象：InRelease / Release / Packages / Sources / *.deb
- 上游限定为配置中列出的仓库；第三方仓库（NVIDIA CUDA 等）同样按挂载点接入，见 2.2；同一仓库可配主备镜像（见 2.3）

## 7. docker（Registry V2）

- 客户端约束决定形态（见 2.1）：dockerd 的 `registry-mirrors` 拒绝带路径的 URL 且只对 docker.io 生效；containerd 的 `hosts.toml` 亦只到 authority；Registry V2 的 API 根固定为 `/v2/`
- 因此 docker **不使用路径前缀**：每个上游 registry 独占一个端口、根路径挂载
  - `:8083` → docker.io（Hub mirror；`registry-mirrors` 接入，客户端零改动）
  - `:8084` → TCR 等非 Hub 仓库（显式 registry 地址接入：`docker pull 127.0.0.1:8084/<ns>/<repo>`，镜像引用需改写；K8s 侧 containerd 可用 `hosts.toml` 把该 registry 的 mirror 指向 8084，对 Pod 透明）
  - 新增上游按序追加端口，端口号在配置中显式声明（见 11）
- 端口与上游 registry 1:1，不适用 2.3 的多上游回退；多镜像源由客户端侧配置（dockerd 的 `registry-mirrors` 列表 / containerd 的多个 `[host]`）
- 协议要点：token 认证握手透传；manifest 的 Accept 协商透传；blob 常以 307 重定向到 CDN，需跟随回源
- digest 内容寻址 → 天然不可变的缓存键，命中率高，无需过期逻辑
- HTTP 接入：dockerd 侧 mirror 主机必须同时写入 `insecure-registries`；containerd 侧使用 `[host."http://127.0.0.1:8084"]`
- GB 级 blob 必须流式；支持 Range 请求（客户端续传）
- 认证：客户端凭据透传，代理不持久化、不注入；上游固定凭据（若有）按上游 `name` 配置
- 备注：podman 的 `[[registry.mirror]] location` 支持路径前缀，若未来客户端以 podman 为主可再评估合并端口；本期不依赖

## 8. 缓存引擎（各协议共用）

- 按挂载点分库存储，库目录就是 `<cache_dir>/<mount>/`（`/pip/pypi/` → `cache/pip/pypi/`）；`protocol` 不再单独占一层，它已在 `mount` 的首段
- 文件缓存键：pip 用「rel 层 + 包名@版本 + 上游名 + 文件名」；apt / npm / go 仍用规范化路径镜像（同 proxpi），docker 另以 digest 校验
- 多上游共用一库：缓存键不含具体上游 URL，对象元数据记录实际来源上游，同一对象不会因切上游而重复缓存
- 可变入口（pip 索引页、npm 元数据、go `@v/list` 与 `@latest`、apt Release）走新鲜度窗口 + 条件请求；不可变对象（wheel、tarball、模块 `.zip`、`.deb`、blob）长期缓存
- 上游异常（超时、连不上、5xx）时的行为由 `config.json` 里**挂载点级**的 `routes.mounts[i].stale_on_error` 决定：默认 `false` = 如实返回错误告知客户端；`true` = 退回本地过期副本（`X-Pipevine-Cache: stale`）。策略随挂载点走，不设全局开关。**当前代码尚未按它分支**：只要本地有旧副本就返回旧副本，见 15.2
- 容量：按对象写入时间淘汰（先进先出，不用 LFU；命中不再刷 mtime，热对象不因被反复命中而躲过淘汰），每个挂载点独立配额，超限只淘汰自身、互不影响；pip 的淘汰单位是版本目录，整体 `RemoveAll`；总容量上限可配置，**默认不限（不设 `PIPEVINE_CACHE_TOTAL_BYTES` 就不做任何淘汰）**，配了才在未单独配置的挂载点间按数量均分
- 不跨上游去重：同一文件 / blob 出现在两个上游时各存一份，换取隔离与独立淘汰（明确接受的代价）
- 单飞合并 + tee 流式落盘，GB 级文件不进进程堆
- 磁盘扇出：多个慢速读者共享同一文件句柄，各自按偏移 ReadAt，不为慢读者复制数据、不阻塞快读者
- 原子性：下载中的临时文件放库目录自己的 `_tmp/`（如 `cache/pip/pypi/_tmp/`），完成后 rename 到目标键；启动时清理残留部分文件（同 proxpi 的 .partial 处理）
- 元数据：大小、上游、`fetched_at`、可变标记，随各自命名空间存放，供条件请求与管理后台使用；命中次数不落盘，只在内存清单里累计；pip 另有版本目录级的 `_meta.json`（`created_at` / `upstream` / `index_url`）

> **pip 布局已重新设计**：改为「挂载点 / rel 层 / 包名@版本 / 上游名」四层，版本目录内放 `_meta.json` 与对象文件，不再镜像上游路径；包数据**懒更新**（用到才落盘）。apt 保持本文的镜像布局。字段与命中流程的定稿见 [index-url-simple.md](index-url-simple.md)，布局细节与性能账见 [cache.md](cache.md)。本章其余描述对 apt 仍然有效。

## 9. 监控后台（同端口）

- 与缓存服务同一个 Go 二进制、同一个监听端口，根路径 `/` 与 `/admin/` 是同一个监控页；不新增管理端口，Docker 不需要额外端口映射
- 数据面只读：概览与挂载点用量、按渠道筛选的最近访问、缓存对象清单、对象命中次数、正在进行的客户端请求与上游下载、速率与预计剩余时间，以及最近完成 100 条任务（含开始/完成时间）
- 唯一的写入口是配置：顶栏齿轮打开设置面板，`PUT /admin/config` 整份覆写 `config.json` 并立即生效（先校验后写盘，无 etag / 乐观锁，见 [routing.md](routing.md) 第 8 节）；不清缓存、不删对象
- 数据来源：进程内任务表与最近访问环形缓冲（`internal/stats`）+ 内存缓存清单（`internal/cache` 的 `Index()`：启动时扫描目录建基线，之后由写入 / 命中 / 删除 / 淘汰增量维护）+ `du -sk` 用量（`DirUsage()`，10 秒缓存）；监控请求不触发扫盘，清单的派生计数按结构版本号（`StructRev()`）缓存
- 页面默认展示最近 100 条访问，可加载到 1000 条；概览与最近访问每 1 秒轮询
- `/llms.txt` 与 `/capabilities.txt` 由当前 `config.json` 与运行参数动态生成，供 AI 理解如何接入与读取监控数据
- 无鉴权（不按地址或身份限制接入，网络暴露范围由部署决定）；后台请求不写访问日志，避免 1 秒一次轮询淹没包流量日志
- 不做：独立端口/进程、历史曲线、告警、缓存清理、配置的增量 patch 与单挂载点增删接口、validate-only 端点
- 契约、JSON 字段与指标口径见 [monitoring.md](monitoring.md)

## 10. 语言与资源估算

- 选型 Go：单二进制静态部署、goroutine M:N 调度、GOMAXPROCS 利用多核（Go 1.25+ 已感知 cgroup）、AI 辅助开发生态成熟
- 内存估算（区间为估算值，实现后实测校准）：
  - 常驻基线 25–40MB
  - 每活跃连接 40–70KB（32KB 流缓冲，无 TLS）
  - 1000 并发合计约 70–110MB
  - 文件大小不影响堆占用（流式 + 磁盘扇出）
- GOMEMLIMIT 与 GOGC 可作低配设备上的保险丝
- 带宽与并发的关系：带宽限制每流速率与生命周期，不限制连接数；N×r≈B，并发高时成本转移到每连接内存与文件描述符，fd 上限是第一道硬墙

## 11. 部署形态

- 单容器，暴露 6181（pip / npm / go / apt，监控后台也在 `/` 与 `/admin/`）+ docker 上游端口（8083、8084…，随配置增长，容器侧需同步暴露）
- 数据卷：一个卷挂在 `/data`，卷内 `cache/`（缓存）与 `conf/`（运行件 `config.json`）；缓存目录内部按挂载点分目录（`pip/pypi/`、`apt/ubuntu/`），可整盘挂载也可按挂载点分别挂载
- 无特权要求（docker 以客户端 mirror 或显式 registry 地址接入，不做 NAT 拦截）

## 12. 命名

- Pipevine：马里奥 Warp Pipe 长出的藤蔓即捷径之意；pipe 双关「水管 / 数据管道」，vine 暗示缓存逐步生长
- Docker Hub 占用实测：`beanstalk` 1180 条（大量同名仓库与 AWS/beanstalkd 噪声），`pipevine` 0 条，`tendril` 7 条
- 正式注册前仍需检查 GitHub org / npm / PyPI

## 13. 里程碑（粗粒度）

- M0 设计评审（完成）
- M1 pip 通路：路径挂载 + 索引重写 + 文件缓存 + 单飞（完成）
- M2 npm 通路：元数据重写 + 按 Accept 分缓存 + tarball 缓存
- M3 go 通路：GOPROXY 透传（含 sumdb）
- M4 apt（完成）
- M5 docker：Hub mirror 端口 + 非 Hub registry 端口（见 7）
- M6 监控后台与统计（完成：同端口 `/`、`/admin/`、overview / access / catalog、llms.txt / capabilities.txt、`config.json` 的设置面板在线编辑与保存生效；历史曲线、鉴权、缓存清理写操作未做）

每个阶段先跑通端到端，再补边界。

## 14. 待定参数（需你定）

| 参数 | 说明 | 初始建议 |
|---|---|---|
| 缓存容量上限 | 淘汰总容量，各挂载点配额独立计算 | 默认不限（不淘汰）；配了 `PIPEVINE_CACHE_TOTAL_BYTES` 才按挂载点均分 |
| 单挂载点配额覆盖 | 个别挂载点的独立配额 | — |
| npm 上游 | npmjs / npmmirror | registry.npmjs.org 主 / registry.npmmirror.com 备 |
| go 上游 | proxy.golang.org / goproxy.cn | proxy.golang.org 主 / goproxy.cn 备 |
| go 校验和 | sumdb 透传 / 客户端关闭校验 | 透传 |
| 多上游回退 | 触发条件与冷却窗口 | 连接/超时/5xx/429 切换；go 与 pip 镜像站挂载点额外对 404/410 继续尝试（404 不冷却）；冷却 30s |
| docker 上游端口 | Hub / TCR 监听端口 | 8083 / 8084 |
| docker 接入方式 | dockerd insecure mirror / containerd http host / 后续自签证书 | 本期 HTTP + insecure |
| 缓存目录 | 低配设备上的数据盘摆放 | — |
| 管理端口号 | 与数据面同端口 `/`、`/admin/` | 已定：不新增端口 |
| 统计持久化 | 命中数只在内存，重启归零；缓存清单启动时扫描重建；实时任务不持久化 | 已定 |
| 名称注册检查 | GitHub org / npm / PyPI | — |

## 15. 实现说明（M1 / M4 / M6 只读）

### 15.1 代码结构

| 包 | 职责 |
|---|---|
| `cmd/pipevine` | 进程入口：参数、优雅退出、`-dump` 配置干跑 |
| `internal/config` | 运行参数（`PIPEVINE_*`）与 `config.json` 的解析校验；挂载点、有序上游与回源代理；内容轮询 |
| `internal/cache` | 按挂载点分库、临时文件 + 原子 rename、元数据旁文件、配额淘汰 |
| `internal/upstream` | 主备选择（连接/超时/5xx/429 回退）、冷却窗口、回退日志 |
| `internal/fetch` | 单飞下载 + 边下边发 + 磁盘扇出（ReadAt 多读者） |
| `internal/stats` | 活跃客户端请求、上游下载、挂载点计数与速率采样 |
| `internal/admin` | 监控页、overview / catalog API、配置读写接口（`GET / PUT /admin/config`、`GET /admin/config/default`）、llms.txt / capabilities.txt |
| `internal/pip` | PEP 503 索引流式重写、文件名映射表、文件缓存 |
| `internal/apt` | 仓库文件缓存、可变/不可变判定、条件请求与 Range |
| `internal/httpx` | 错误响应、流式 Flush、响应统计与访问日志 |
| `internal/logging` | 紧凑单行日志格式（`时间 级别 消息`，字段按需追加） |
| `internal/server` | 挂载路由（长前缀优先）、监控页分发、本地响应日志 |

### 15.2 实现期补充的决策

- **pip 索引强制 `Accept: text/html`**：本期不做 PEP 691 JSON 的改写，回源时丢掉客户端的 JSON 偏好。代价是客户端拿不到 JSON 索引，换来只需维护一套改写与缓存逻辑。
- **索引页逐行流式改写，不整页缓冲**：PyPI 根索引达数十 MB，低配设备上不应整页进内存。要求链接自成一行——PyPI / PyTorch / devpi 生成的索引页均满足，但 PEP 503 未强制；换行内的多链接仍能处理，跨行属性不行。
- **索引页缓存存上游原始字节**：改写按当次请求的 Host 现算，因此换 host:port 不必失效缓存；代价是每次命中都要重扫链接。
- **映射表按索引页分文件落盘**（M1 现状）：`<cache>/pip/<别名>/_maps/<sha(索引路径)>.json`，重启后无需重拉索引也能下载登记过的文件；运行期合并为一张内存表。根索引（整站项目）会让该表达到数十万条，属已接受的内存开销。新设计不再落文件清单，改为只存三个字段，见 [cache.md](cache.md) 第 4 节。
- **PEP 658**：`<wheel>.metadata` 不出现在索引页，按所属 wheel 的映射推导（映射 URL + `.metadata`）后再回源。
- **映射型文件不参与多上游选择**（沿用 2.3）：登记的是首次解析到的上游 URL，文件回源失败直接 5xx，不猜其他上游。
- **apt 未命中时的 HEAD / Range / 条件请求直接透传**，不落盘：保证续传与 304 语义；命中缓存后 Range、If-Modified-Since、304 由 `http.ServeContent` 按缓存文件提供。
- **apt 回源失败时返回过期副本**（`X-Pipevine-Cache: stale`）：弱网下比让客户端空等更有用；pip 索引页同理。目标态改为可配置——`config.json` 里每个挂载点各自的 `routes.mounts[i].stale_on_error`，默认 `false`（如实告知客户端上游异常），要保留过期副本需显式置 `true`；当前代码仍是「总是返回过期副本」。
- **淘汰按对象写入时间（mtime）先进先出**：命中不再 `chtimes` 打点，也不维护计数落盘。代价是热对象不会因为常被命中而躲过淘汰，换来的是命中路径零磁盘写。目标态见 `cache.md`：按版本目录 mtime 淘汰，命中时只 `chtimes` 目录一次。
- **一份 `config.json` 装下路由与回源代理，并提供网页编辑**：原 `routes.json` 改名 `config.json`，`mounts` 整段包进 `routes` 板块，回源代理从 `PIPEVINE_PROXY` 环境变量降级成 `proxy` 配置项。理由是同一件事——两者都是「运维随时想改、改完就该生效」的持久配置，分成一个文件加一个环境变量只会让「当前跑的是什么」要跨两处去拼，而保存动作要能整份读、整份写，JSON 比 YAML 稳（注释与缩进不会丢）。代价：代理不再是启动即冻结的运行参数，改错的后果从「启动失败」变成「这份配置被拒绝、旧配置继续服务」，由 `overview.config.last_error` 与设置面板如实暴露；`PIPEVINE_PROXY` 直接删除，不留双读。写接口不做 etag / 乐观锁（后保存的赢，退路 `config.json.bak`），面板入口只有顶栏一个齿轮。详见 [routing.md](routing.md) 第 2、8 节。

### 15.3 响应头与访问日志

`X-Pipevine-Cache` 用于区分命中层级：`hit`（本地有效）、`miss`（首次回源）、`stale`（回源失败用过期副本）、`bypass`（透传未缓存）。排障时看这个头即可判断是否走了缓存。四值是**判定**（这次准备怎么给），只写响应头；访问日志 `END` 行与监控接口用的是另一套**终态**词（最后真给成了什么，见 [logging.md](logging.md)「END 行的终态词」）。头里的 `stale` 对应终态 `served_stale`，当前是无条件行为——`stale_on_error` 尚未生效（见 15.2）。

> **格式已重新设计并已落地**：字段化行格式、按场景决定单行/两行、耗时拆成「到响应头/到正文收完」两段，详见 [logging.md](logging.md)。下表描述的是旧格式，仅作历史对照。

每个请求由 `httpx.Access` 记日志（英文、单行、无键值堆砌），`level=INFO` 下；监控后台 `/admin/*` 与 `/llms.txt`、`/capabilities.txt` 不走这条日志（详见 [logging.md](logging.md)）：

- 客户端到本项目：`client <ip> [包名@版本] <uri> <cache> <状态码> <大小> took <耗时> (<源站>)`
  - 命中缓存：一行，例 `client 127.0.0.1 six /pip/pypi/six/ hit 200 15.0KB took 0ms (pypi.org)`
  - 需要回源：先记一行 `client 127.0.0.1 six@1.5.0 /pip/pypi/…/six-1.5.0-py2.py3-none-any.whl fetching upstream`，响应发完再记最终行（`cache` 为 `miss` / `stale` / `bypass`）
  - 本地响应（补斜杠重定向、4xx）：一行，无 `cache` / `源站` 字段
- 本项目到源站：以 `upstream` 开头，成对出现
  - `upstream pypi.org /pip/pypi/six/ request`
  - `upstream pypi.org /pip/pypi/six/ 200 took 636ms`（拿不到响应时记 `failed took …`）

行内不写 HTTP 方法（本项目只看对象与是否命中），耗时统一写作 `took 581ms` / `took 1.3s`，大小写作 `B` / `KB` / `MB`，源站只留域名。`包名@版本` 由 `pip.Label` 从路径推断：索引页只能拿到包名（`six`、`cu130/torch/` → `torch`），文件页从 wheel / sdist 文件名拿到版本（`six@1.5.0`、`torch@2.9.0+cu130`），非 pip 协议不显示这一段。源站开始行用挂载点主上游作提示，结束行用实际选中的上游（`FetchResult.Upstream` 或文件映射 URL），两者不同即说明发生了主备切换。两行的 `took` 不能相加：源站行是拿到响应头的时间，客户端行是发给客户端的时间。数值由包装的 `httpx.Recorder` 统计，它实现 `Unwrap` 保证流式 Flush 仍能穿透。

日志格式由 `internal/logging` 的紧凑 `slog.Handler` 输出：`2026-12-07 18:20:05.123 INFO  <消息>`，字段仅在携带时追加为 `k=v`（告警类日志会带 `mount` / `path` / `err`）。

### 15.4 验证记录（真实上游）

- pip：`pip download --no-cache-dir --index-url http://127.0.0.1:6181/pip/pypi/ six` 成功，文件 sha256 与索引页 `#sha256=` 一致；二次请求走本地；PyTorch `/pip/pytorch/cu130/torch/` 291 条链接全部改写且无残留绝对地址。
- apt：`apt-get update`（noble main，4.1 MB）与 `apt-get download hello` 通过本服务完成；二次 update 全部命中。
- 弱网：7.1 MB wheel 在 296 s 内边下边送达客户端且 sha256 一致，同时落盘；客户端 3 s 后中断的请求在后台继续下载（临时文件持续增长）。
- 回退：把不可达上游放在首位时自动切到备用上游并打印 `/pip/pypi/ <包@版本> <源站> failed (<原因>), trying next <下一个源站>`，冷却窗口内不再重试。

### 15.5 已知限制

- 监控后台对数据只读：无历史曲线、无告警、无鉴权、无缓存清理写操作；唯一的写是整份覆写 `config.json`（无增量 patch、无 etag）
- 监控页的速率是轮询间隔内的瞬时值，不是长期平均；对象命中次数只在内存，重启归零
- 无 TLS，上行 HTTP
- npm / go / docker 未实现
- 大文件首拉时客户端断开仍会在后台下完（设计取舍）；带宽极稀缺时可能不划算，后续可加“无人等待即中止”策略
- 并发下载数受文件描述符限制，未做全局并发阀门

## 参考资料

- proxpi: https://github.com/EpicWink/proxpi
- PEP 503 / PEP 691 / PEP 658
- apt-cacher-ng
- distribution/distribution（Registry V2 协议参考实现）
