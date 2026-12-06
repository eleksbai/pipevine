# Pipevine 设计文档

日期：2026-12-07 · 状态：设计阶段（未开始编码）

本文档是设计决策的唯一记录处，后续调整直接改这里。

## 1. 背景与目标

场景约束：

- 内网环境，出口带宽小且不稳定；并发量大但每条流速率低（k 级）
- 部署在低配置设备上；偏好零运维、单容器交付
- 无权限管理需求（能进入内网即视为可信）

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
| pip / npm / go / apt | `:8081` | `/pip/*`、`/npm/*`、`/go/*`、`/apt/*` | pypi / pytorch / npmjs / goproxy / apt 源 |
| docker Hub | `:8083` | `/v2/*`（根挂载） | `registry-1.docker.io` |
| docker TCR | `:8084` | `/v2/*`（根挂载） | TCR registry |
| 管理后台 | 待定 | — | 本地统计快照 |

- Go 单进程、静态编译、单容器镜像
- 数据面两类监听：
  - 多上游 HTTP 端口 :8081，URL 路径即上游：`/pip/...`、`/npm/...`、`/go/...`、`/apt/...`
  - docker 每上游一个端口、根路径挂载（Registry V2 的 API 根固定为 `/v2/`，客户端不支持路径前缀）
- 上游以「别名」标识（如 `pypi`、`pytorch`、`npmjs`、`goproxy`、`ubuntu`、`hub`、`tcr`）：别名是缓存目录名与统计维度；对 pip / npm / go / apt 别名即 URL 前缀，对 docker 不出现在 URL 中；一个别名可配**有序多上游**（主 + 备），存储与统计仍按别名收敛
- 对外只读：主路径只有 GET/HEAD 语义与缓存填充，无写操作（管理后台除外）
- 上游白名单：只回源已配置的索引与仓库；pip 文件路由只走「文件名→上游 URL 映射表」，不信任客户端拼接的 URL（防 SSRF，同 proxpi 做法）
- 管理后台与缓存主路径解耦：后台挂掉不影响缓存服务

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
| `/pip/pypi/` | `https://pypi.org/simple/` | `--index-url http://<host>:8081/pip/pypi/` |
| `/pip/pytorch/` | `https://download.pytorch.org/whl/` | `--index-url http://<host>:8081/pip/pytorch/cu130/` |
| `/npm/npmjs/` | `https://registry.npmjs.org/` 主；`https://registry.npmmirror.com/` 备 | `npm config set registry http://<host>:8081/npm/npmjs/` |
| `/go/goproxy/` | `https://proxy.golang.org/` 主；`https://goproxy.cn/` 备 | `GOPROXY=http://<host>:8081/go/goproxy` |
| `/apt/ubuntu/` | `http://archive.ubuntu.com/ubuntu/` | `deb http://<host>:8081/apt/ubuntu/ noble main` |
| `/apt/nvidia-cuda/` | `https://developer.download.nvidia.com/compute/cuda/repos/ubuntu2204/x86_64/` | `deb http://<host>:8081/apt/nvidia-cuda/ /` |
| docker `hub` `:8083` | `registry-1.docker.io` | `registry-mirrors: ["http://<host>:8083"]` |
| docker `tcr` `:8084` | `<id>.tencentcloudcr.com` | `docker pull <host>:8084/<ns>/<repo>` 或 containerd `hosts.toml` |

挂载点与上游 base 的映射全部由配置声明，代码不内置任何上游。

### 2.3 多上游回退

- 每个挂载点配置一个**有序上游列表**（主 + 备），同一别名共用一个缓存库，存储仍按别名隔离
- 只在选择阶段回退：连接失败、TLS 失败、超时、`5xx`、`429` 时切下一个上游；一旦开始向客户端写字节就不再切换
- `404/410` 默认不切换（对象不存在，换上游只是多耗一次带宽）；go 挂载点例外，按 GOPROXY 的逗号语义继续尝试下一个上游
- 失败上游进入冷却窗口（默认 30s），窗口内直接跳过，避免每个请求都吃一次超时——弱网下超时成本很高
- 不做并发竞速（hedged request）：出口带宽稀缺，双倍回源不可接受
- 一致性以先命中者为准：对象元数据记录实际来源上游，不跨上游比对版本；镜像滞后由短 TTL 兜底
- 映射型协议（pip 索引页、npm 元数据）在拉元数据时就确定文件所在上游，文件请求按映射直连该上游、不重新选择；映射的上游失败时返回 5xx，不跨上游猜文件位置
- docker 不适用：端口与上游 1:1，多镜像源由客户端侧负责（dockerd `registry-mirrors` 列表 / containerd 多个 `[host]`）

配置示意：

```yaml
- id: goproxy
  mount: /go/goproxy/
  upstreams: [https://proxy.golang.org/, https://goproxy.cn/]
  fallback_on_not_found: true      # go 默认 true，其余协议默认 false
```

## 3. pip

### 3.1 传输层

- 内网走 HTTP，客户端以 `--index-url http://<host>:8081/pip/<别名>/` + `--trusted-host <host>` 接入
  - PyPI：`--index-url http://<host>:8081/pip/pypi/`
  - PyTorch：`--index-url http://<host>:8081/pip/pytorch/cu130/`
- 风险如实说明：索引页失去传输层加密，防篡改依赖内网边界；包文件仍带索引页附带的 `#sha256=` 片段，文件级完整性可校验，页面级不可
- 支持 PEP 503 简单索引；PEP 691 JSON 格式可选

### 3.2 索引页重写

- 代理生成/改写索引页，将所有项目链接、文件链接统一改写为绝对地址，指回本服务同一 host:port 的**同一挂载前缀**
- 文件链接保留原始哈希片段（`#sha256=...`）

### 3.3 文件路由与安全

- 拉取索引页时记录「文件名 → 上游完整 URL 映射表」，映射表按挂载别名隔离，同名文件在不同上游互不干扰
- 文件请求只允许命中映射表中的文件名；未登记的文件名直接 404，不回源；命中后按映射记录的上游 URL 直连，不重新参与上游选择（见 2.3）

### 3.4 多索引

- 每个索引一个挂载点，挂载点下是一个有序上游列表（见 2.2、2.3）：`/pip/pypi/`、`/pip/pytorch/`
- 挂载点与上游 base 均可配置，不假设上游存在 `/simple/` 后缀（PyTorch 的索引根是 `/whl/<channel>/`）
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
- tarball 只允许命中元数据登记过的 URL（同 pip 的映射表思路），未登记路径直接 404，不回源
- 客户端：`npm config set registry http://<host>:8081/npm/npmjs/`；yarn / pnpm 读同一配置项
- 上游：`registry.npmjs.org` 主、`registry.npmmirror.com` 备（有序列表，见 2.3）；两者 tarball 内容一致，`integrity` 校验可发现差异

## 5. go

- GOPROXY 是纯 GET 的固定路径集合，路径前缀完全可控：`GOPROXY=http://<host>:8081/go/goproxy`
  - `/<module>/@v/list`、`/<module>/@v/<version>.info|.mod|.zip`、`/<module>/@latest`
- 模块路径大小写转义由客户端完成（大写字母写作 `!小写`），代理按原始路径透传，不自行拼装或改写
- 校验和数据库：GOSUMDB 开启时客户端会向 proxy 请求 `/sumdb/sum.golang.org/...`（先探测 `/supported`），需透传到 `https://sum.golang.org/...`；不透传则客户端直连 sum.golang.org，内网不通会导致 `go get` 失败
- 缓存策略：`.info` / `.mod` / `.zip` 按版本不可变 → 长期缓存；`@v/list`、`@latest` 可变 → 短 TTL + 条件请求
- 404 语义要透传：模块或版本不存在时上游返回 404/410，客户端据此回退下一个 proxy 或 `direct`；不能改写成 5xx
- 上游：`proxy.golang.org` 主、`goproxy.cn` 备；go 是唯一允许在 404/410 时继续尝试下一个上游的协议（对齐 GOPROXY 逗号语义）
- 客户端：`GOPRIVATE` / `GONOPROXY` 由使用者按需配置；代理侧不改写这些语义

## 6. apt

- 一个上游仓库一个挂载点；sources.list 的 URI 即挂载前缀（末尾带 `/`）：
  `deb [signed-by=...] http://<host>:8081/apt/ubuntu/ noble main universe`
- 默认 apt 源即 http，完整性由 GPG 签名保证（InRelease/Release → Packages 哈希链），中间缓存不破坏安全模型
- 支持 If-Modified-Since 协商与 304；by-hash 目录为不可变 URL，可长期缓存
- 缓存对象：InRelease / Release / Packages / Sources / *.deb
- 上游限定为配置中列出的仓库；第三方仓库（NVIDIA CUDA 等）同样按挂载点接入，见 2.2；同一仓库可配主备镜像（见 2.3）

## 7. docker（Registry V2）

- 客户端约束决定形态（见 2.1）：dockerd 的 `registry-mirrors` 拒绝带路径的 URL 且只对 docker.io 生效；containerd 的 `hosts.toml` 亦只到 authority；Registry V2 的 API 根固定为 `/v2/`
- 因此 docker **不使用路径前缀**：每个上游 registry 独占一个端口、根路径挂载
  - `:8083` → docker.io（Hub mirror；`registry-mirrors` 接入，客户端零改动）
  - `:8084` → TCR 等非 Hub 仓库（显式 registry 地址接入：`docker pull <host>:8084/<ns>/<repo>`，镜像引用需改写；K8s 侧 containerd 可用 `hosts.toml` 把该 registry 的 mirror 指向 8084，对 Pod 透明）
  - 新增上游按序追加端口，端口号在配置中显式声明（见 11）
- 端口与上游 registry 1:1，不适用 2.3 的多上游回退；多镜像源由客户端侧配置（dockerd 的 `registry-mirrors` 列表 / containerd 的多个 `[host]`）
- 协议要点：token 认证握手透传；manifest 的 Accept 协商透传；blob 常以 307 重定向到 CDN，需跟随回源
- digest 内容寻址 → 天然不可变的缓存键，命中率高，无需过期逻辑
- HTTP 接入：dockerd 侧 mirror 主机必须同时写入 `insecure-registries`；containerd 侧使用 `[host."http://<host>:8084"]`
- GB 级 blob 必须流式；支持 Range 请求（客户端续传）
- 认证：客户端凭据透传，代理不持久化、不注入；上游固定凭据（若有）按上游别名配置
- 备注：podman 的 `[[registry.mirror]] location` 支持路径前缀，若未来客户端以 podman 为主可再评估合并端口；本期不依赖

## 8. 缓存引擎（各协议共用）

- 按挂载点（别名）分库存储：`<cache-root>/<协议>/<别名>/...`（如 `pip/pypi/`、`pip/pytorch/`、`npm/npmjs/`、`go/goproxy/`、`apt/ubuntu/`、`docker/hub/`、`docker/tcr/`）
- 文件缓存键：挂载别名 + 规范化路径（同 proxpi）；docker 另以 digest 校验
- 多上游共用一库：缓存键不含具体上游 URL，对象元数据记录实际来源上游，同一对象不会因切上游而重复缓存
- 可变入口（pip 索引页、npm 元数据、go `@v/list` 与 `@latest`、apt Release）走短 TTL + 条件请求；不可变对象（wheel、tarball、模块 `.zip`、`.deb`、blob）长期缓存
- 容量：LFU 淘汰，每个别名独立配额，超限只淘汰自身、互不影响；总容量上限可配置（初始建议对齐 proxpi 默认 5GB），未单独配置的别名按挂载点数量均分
- 不跨上游去重：同一文件 / blob 出现在两个上游时各存一份，换取隔离与独立淘汰（明确接受的代价）
- 单飞合并 + tee 流式落盘，GB 级文件不进进程堆
- 磁盘扇出：多个慢速读者共享同一文件句柄，各自按偏移 ReadAt，不为慢读者复制数据、不阻塞快读者
- 原子性：下载中的临时文件放 `<cache-root>/_tmp/<别名>/`，完成后 rename 到目标库；启动时清理残留部分文件（同 proxpi 的 .partial 处理）
- 元数据：大小、命中次数、上游、最近访问时间，随各自命名空间存放，供 LFU 与管理后台使用

## 9. 管理后台（旁路）

- 与缓存服务同一 Go 二进制，独立端口；启停不影响主路径
- 口令 → HMAC 签名 HttpOnly Cookie；口令比较使用常量时间
- 只读：按挂载点（别名）分组的缓存清单、命中率、容量占用与配额、上游统计（缓存清理等写操作未纳入本期）
- 绑定内网地址；更稳妥的访问方式为 localhost 绑定 + SSH 隧道
- 统计快照周期持久化（JSON / SQLite 待定），重启不归零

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

- 单容器，暴露 8081（pip / npm / go / apt）+ docker 上游端口（8083、8084…，随配置增长，容器侧需同步暴露）+ 管理端口
- 数据卷：缓存目录、快照目录；缓存目录内部按 `协议/别名` 分区，可整盘挂载也可按别名分别挂载
- 无特权要求（docker 以客户端 mirror 或显式 registry 地址接入，不做 NAT 拦截）

## 12. 命名

- Pipevine：马里奥 Warp Pipe 长出的藤蔓即捷径之意；pipe 双关「水管 / 数据管道」，vine 暗示缓存逐步生长
- Docker Hub 占用实测：`beanstalk` 1180 条（大量同名仓库与 AWS/beanstalkd 噪声），`pipevine` 0 条，`tendril` 7 条
- 正式注册前仍需检查 GitHub org / npm / PyPI

## 13. 里程碑（粗粒度）

- M0 设计评审（当前）
- M1 pip 通路：路径挂载 + 索引重写 + 文件缓存 + 单飞
- M2 npm 通路：元数据重写 + 按 Accept 分缓存 + tarball 缓存
- M3 go 通路：GOPROXY 透传（含 sumdb）
- M4 apt
- M5 docker：Hub mirror 端口 + 非 Hub registry 端口（见 7）
- M6 管理后台与统计

每个阶段先跑通端到端，再补边界。

## 14. 待定参数（需你定）

| 参数 | 说明 | 初始建议 |
|---|---|---|
| 缓存容量上限 | LFU 总容量，各别名配额独立计算 | 5GB（对齐 proxpi 默认），未单独配置的别名均分 |
| 单别名配额覆盖 | 个别别名的独立配额 | — |
| npm 上游 | npmjs / npmmirror | registry.npmjs.org 主 / registry.npmmirror.com 备 |
| go 上游 | proxy.golang.org / goproxy.cn | proxy.golang.org 主 / goproxy.cn 备 |
| go 校验和 | sumdb 透传 / 客户端关闭校验 | 透传 |
| 多上游回退 | 触发条件与冷却窗口 | 连接/超时/5xx/429 切换，go 额外 404/410；冷却 30s |
| docker 上游端口 | Hub / TCR 监听端口 | 8083 / 8084 |
| docker 接入方式 | dockerd insecure mirror / containerd http host / 后续自签证书 | 本期 HTTP + insecure |
| 缓存目录 | 低配设备上的数据盘摆放 | — |
| 管理端口号 | 独立监听端口 | — |
| 快照持久化格式 | JSON / SQLite | — |
| 名称注册检查 | GitHub org / npm / PyPI | — |

## 参考资料

- proxpi: https://github.com/EpicWink/proxpi
- PEP 503 / PEP 691 / PEP 658
- apt-cacher-ng
- distribution/distribution（Registry V2 协议参考实现）
