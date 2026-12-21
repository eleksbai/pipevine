# Pipevine

从水管里长出的藤蔓——包获取的快速通道。

**pip / npm / go / apt / docker 合一包缓存服务**：首次请求穿透回源并落盘，后续请求直接命中本地。部署在什么网络（内网/公网）由部署方决定，进程自身不做接入限制。

仓库：[github.com/eleksbai/pipevine](https://github.com/eleksbai/pipevine)。

## 状态

已实现并端到端验证：**pip（M1）**、**apt（M4）**、**监控后台含配置在线编辑（M6 部分）**。npm / go / docker 未开始。架构原则（文件系统持久化、统计内存态、不设安全边界、不兼容旧版本）见 [docs/architecture.md](docs/architecture.md)，设计文档见 [docs/design.md](docs/design.md)。

本文描述的是**当前代码**的行为。配置是仓库根的 [`config.json`](config.json)：`routes` 板块放挂载点映射，`proxy` 板块放回源代理，两者都可热更新、可在页面「设置」里编辑（字段契约见 [docs/routing.md](docs/routing.md)）；pip 仍有一部分目标态未落地（四层缓存布局、索引页新鲜度跟随上游、`stale_on_error` 实际生效），见 [docs/index-url-simple.md](docs/index-url-simple.md)。

## 快速开始

需要 Go 1.25+。

```bash
go build -o pipevine ./cmd/pipevine
./pipevine          # 运行参数取 PIPEVINE_* 环境变量；路由与回源代理取 ./config.json
```

启动后访问 `http://127.0.0.1:6181/` 即监控首页（与 `/admin/` 同页，不跳转）；根路径还提供 `/llms.txt` 与 `/capabilities.txt`，可把根路径直接复制给 Agent。

干跑校验配置（不监听、不落盘）：

```bash
./pipevine -dump
```

命令行参数：`-listen`、`-cache-dir`、`-config`、`-log-level`（debug/info/warn/error）都是对**同名环境变量的一次性覆盖**，优先级 flag > 环境变量 > 默认值；另有 `-dump`。`-config` 只改**读哪个文件**，文件内容仍可热更新。

环境变量是运行参数的唯一来源，启动即冻结，改了要重启：`PIPEVINE_LISTEN`（默认 `:6181`）、`PIPEVINE_CACHE_DIR`（默认 `./cache`）、`PIPEVINE_CACHE_TOTAL_BYTES`（默认 0 = 不限制、不做配额淘汰，`512MB` / `2GB` 这类带单位的写法）、`PIPEVINE_METADATA_TTL`（`5m`）、`PIPEVINE_FALLBACK_COOLDOWN`（`30s`）、`PIPEVINE_UPSTREAM_HEADER_TIMEOUT`（`30s`）、`PIPEVINE_UPSTREAM_IDLE_TIMEOUT`（`60s`）、`PIPEVINE_LOG_LEVEL`（`info`）、`PIPEVINE_CONFIG`（配置文件路径，依次被 `-config` 覆盖，默认 `./config.json`）、`PIPEVINE_BANDWIDTH`（下行带宽，默认 `200KB`，**必须带单位**）。显式给了非法值一律启动失败并一次列完全部错误（按变量名定位），不会静默回落成默认值。**回源代理不是环境变量**：它是 `config.json` 的 `proxy` 板块（`http://127.0.0.1:7897`，支持 `http://user:pass@host:port`，只接受 http / https），省略即直连，改了保存即生效；**不读 `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY`**，环境里裸着的代理设置不会让回源悄悄绕路。

## 启动脚本

`./run.sh` 编译并前台启动，运行参数写死在脚本顶部（`PIPEVINE_LISTEN` / `PIPEVINE_CACHE_DIR` / `PIPEVINE_CONFIG` / `PIPEVINE_LOG_LEVEL`）：

```bash
./run.sh        # 默认：先编译，再前台启动（最新代码）
./run.sh build  # 只编译
./run.sh run    # 只启动，不编译
```

路由与回源代理都不在脚本里，它们是 `./config.json` 的两个板块，改完保存即生效。启动前会打印生效的那组环境变量，照着它们导出同样的 `PIPEVINE_*` 就能手工复现：

```text
+ ./pipevine  (listen :6181, cache ./cache, config ./config.json, log info)
```

前台运行，Ctrl-C 退出（服务端会做优雅关闭）；脚本会先切到仓库根，所以 `./cache` 等相对路径总落在仓库内。

## Docker 部署

镜像只做打包：本机编译出静态二进制，再复制进 alpine，不在容器里跑 go 编译。

```bash
./build.sh                      # 编译 + 打 pipevine:当天日期 与 pipevine:latest
docker run -d --name pipevine -p 6181:6181 \
  -v pipevine-data:/data \
  --restart unless-stopped \
  --log-opt max-size=20m --log-opt max-file=3 \
  pipevine:latest
```

只有一个数据卷，装在 `/data`，卷内两个目录：`cache/` 是缓存，`conf/config.json` 是运行件。命名卷首次挂载会从镜像里那份种子初始化，所以什么都不用预先准备。

不挂卷也能跑：镜像里打了**两份** `config.json`——出厂件 `/app/config.json`（进程从不写它，页面「加载默认配置」的来源）与运行件 `/data/conf/config.json`（`PIPEVINE_CONFIG` 指向它，网页保存写这里），没卷时运行件就落在容器可写层，`docker rm` 容器即丢。挂 `pipevine-data:/data` 是为了让缓存和在线改动跨容器重建留住；想直接看宿主上的文件就 bind mount 一个目录（`-v "$PWD/data:/data"`），但**要自己备好 `$PWD/data/conf/config.json` 并 chown -R 1000:1000**——bind mount 不拿镜像种子，缺文件进程直接退出。

仓库根的 [docker-compose.yaml](docker-compose.yaml) 是同一套东西的 compose 写法（一个命名卷 `pipevine-data:/data`）。用 compose 部署就 `docker compose up -d`；换端口、加 `PIPEVINE_*` 都只改那个文件。想让配置回到出厂值：`docker compose down -v` 再 `up -d`，或在页面里点「加载默认配置」后保存。

不用脚本时的等价两步：

```bash
./run.sh build               # 产物 ./pipevine，已带 CGO_ENABLED=0
docker build -t pipevine:latest .
```

- `./build.sh` 默认打两个 tag：`pipevine:当天日期`（如 `pipevine:2026.12.08`）与 `pipevine:latest`；传参 `./build.sh <tag>` 就打指定 tag + `pipevine:latest`。它先调 `./run.sh build` 再 `docker build`。
- 推远端用开关，可叠加：`--push-acr` 推 `crpi-xv8589d4arr9fcmd.cn-guangzhou.personal.cr.aliyuncs.com/eb_public/pipevine`，`--push-dockerhub` 推 `docker.io/eleksbai/pipevine`。上的是本地这批 tag（日期 + latest，逐个 `docker tag` 再 `docker push`）；脚本不预先检查登录，没登录时由 `docker push` 报错退出。

- 先有 `./pipevine`：`docker build` 只是把它和 `config.json` 打进 alpine，忘了编译会 COPY 失败。
- 必须静态链接：`./run.sh build` 已带 `CGO_ENABLED=0`；手工 `go build` 时别漏，否则编出动态链接 glibc 的版本，进 alpine 会报 `no such file or directory`。
- 给 arm64 机器打包就 `GOARCH=arm64` 编译，不需要 buildx。
- 镜像里带**两份** `config.json`：`/app/config.json` 是出厂件（只读参考，`GET /admin/config/default` 与页面「加载默认配置」的来源），`/data/conf/config.json` 是运行件（`PIPEVINE_CONFIG` 指向它，网页保存写这里）。运行参数写死在镜像的 `ENV`（`PIPEVINE_LISTEN` / `PIPEVINE_CACHE_DIR` / `PIPEVINE_CONFIG` / `PIPEVINE_LOG_LEVEL`），不挂载也能直接用。想让配置固定在镜像里就只改仓库根那份再重新 build；要在线改就挂目录——**挂目录（`-v pipevine-data:/data` 或宿主目录），不要把 `config.json` 单独 bind 成文件**：bind mount 钉的是挂载那一刻的 inode，而编辑器、`sed -i`、`git checkout`、ansible 都是写临时文件再 `rename` 覆盖，之后容器里那个路径仍然是旧 inode 的旧内容，`stat` 正常、读得出数据、mtime 停住，看不出任何异常；网页保存本身也靠同目录 rename。这时 `docker kill -s HUP` 与 `POST /admin/config/reload` 也救不了——它们只是把那份旧内容重读一遍。挂目录时 rename 落在被钉住的目录 inode 里，容器立刻可见。
- 缓存目录由镜像内 `PIPEVINE_CACHE_DIR=/data/cache` 给出（绝对路径），正好是数据卷 `/data` 里的 `cache/`；换目录用 `-e PIPEVINE_CACHE_DIR=...`，卷要挂到能盖住那个路径的目录（默认挂 `/data`，`cache/` 与 `conf/` 一起盖住）。
- 容器内以 `pipevine` 用户运行，id 固定 `1000:1000`（`USER pipevine:pipevine` 写死在 Dockerfile，不给 `--build-arg`，要换只能改文件重新 build）。`/app`、`/data` 连同 `/data/cache`、`/data/conf` 已 chown 给它——前者要能写 `config.inuse.json`（热重载拒绝坏配置时留证据），`/data/cache` 是缓存目录，`/data/conf` 是网页保存配置的目标（写盘 = 同目录写临时文件再 rename，所以**目录**必须可写，只给文件写权限不够）。命名卷与匿名卷继承镜像里这份属主，bind mount 则只看宿主目录本身：目录不是 1000:1000 可写时，进程在创建缓存分区那一步就退出（`create cache dir /data/cache/pip/pypi: permission denied`），不会带着写不了的目录对外服务。
- 换运行参数一律 `-e PIPEVINE_*`（改这些值要重启容器）；换配置文件位置用 `-e PIPEVINE_CONFIG=/data/other/config.json`（路径留在 `/data` 下就已被数据卷盖住，不用再补 `-v`；改了同样要重启，热重载重读的是这个路径的内容）；同名 flag 仍可作为一次性覆盖追加在镜像名之后（`ENTRYPOINT` 无 `CMD`，如 `pipevine:latest -listen :6181`）。回源要走宿主机代理时改 `config.json` 的 `proxy` 为 `http://host.docker.internal:7897`（Linux 下把 `host.docker.internal` 换成宿主机网桥地址，或加 `--network host`）——在页面「设置」里改完保存即可，不用重启容器。
- 日志走 stdout（json-file 限 20MB × 3），`docker logs -f pipevine` 查看；管道/文件输出不带颜色，只有 `docker run -it` 直连终端时 WARN 黄 / ERROR 红。
- 镜像内定义 HEALTHCHECK（wget 打 `127.0.0.1:6181/` 监控页，30s 一次），`docker ps` 能看到 healthy；改了 `PIPEVINE_LISTEN` 端口要同步改它。
- 镜像只装 `ca-certificates`，没有 tzdata：容器内日志时间戳是 UTC，要北京时间就自己加 `TZ` 并装 `tzdata`。
- 构建期代理写死在 Dockerfile 的 `ARG PROXY`（当前 `http://192.168.1.47:7897`），只给 `apk add` 拉 `ca-certificates` 用：不写进 `ENV`，容器运行时不继承，回源是否走代理只看 `config.json` 的 `proxy` 板块。换地址 `docker build --build-arg PROXY=http://...`，不需要代理就删掉那两行。
- 基础镜像写死在 Dockerfile 里（单阶段 `alpine:3.24`，容器里不含 go 工具链），不提供 `--build-arg`；拉不到 docker.io 时先从 mirror 拉再 `docker tag <mirror>/library/alpine:3.24 alpine:3.24`，或直接改那行 `FROM` 的前缀。

## 监控后台

监控后台与数据面同端口，根路径 `/` 与 `/admin/` 是同页，无鉴权（能连到端口即可用，需要更强边界时在反向代理层加认证）；不新增端口映射，也不影响缓存主路径。数据面只读，后台另有**配置读写**接口——这意味着任何能连到端口的人都能改路由与回源代理，暴露范围自己把关。

- `GET /`、`GET /admin/`：首页概览（缓存占用卡附带缓存盘已用率与剩余空间，剩余 <10 GiB 红色、已用 ≥95% 且剩余 <20 GiB 黄色警示）、接入 Agent 的说明与一键复制接入地址、最近任务（客户端请求与回源下载，进行中的钉在表头下方不随列表滚动，保留左侧色条并只强调速率数字，与已完成的之间有分割线；「状态」列钉在右边缘，横向滚动时不会被推走；行按任务 id 复用，每秒只刷进度/速率/状态，正在看的行与文字选中都不丢；进行中显示过程态、完成定格成终态（配色区分），保留最近 100 条；包列只显示包名版本或子资源名，长字段点击展开可复制浮层）、挂载点表格（协议、挂载点、占用/配额、包数、命中/未命中（悬停看失败与断开）、下发/回源、TTL、404 策略、旧副本回退、上游列表，源站直连 / 使用缓存复制按钮与使用说明悬浮层）、按最近访问排序并可筛选的包列表；概览与任务每 1 秒轮询，包列表每 15 秒刷新。
- 顶栏唯一的齿轮「设置」按钮打开悬浮设置面板：表单编辑 `config.json` 的 `routes`（挂载点、有序上游、TTL、配额、两个回退开关）与 `proxy` 板块，「保存并生效」整份覆写文件并立刻应用，成功/失败都明确告知（校验失败按 `routes.mounts[i].字段` 标红到对应控件），另有「加载默认配置」填回镜像里那份出厂件（不自动保存）。
- `GET /admin/api/overview`：实时任务、挂载点汇总、配置生效状态（`config`：路径、生效时间、sha256、轮询间隔、当前回源代理、最近一次被拒绝的原因）与缓存盘容量 JSON。
- `GET /admin/api/access?limit=100&mount=/pip/pypi/`：最近访问 JSON；内存保留最近 1000 条，默认 100，最大 1000。
- `GET /admin/api/catalog?mount=/pip/pypi/`：指定挂载点的缓存对象清单 JSON；对象按最近访问降序，单挂载点最多 1000 条，`object_count` / `package_count` / `total_bytes` 为全量计数。
- `GET /admin/config`：当前**生效**那份配置文件的原始内容（不是磁盘上可能写坏的那份）；`PUT /admin/config` 提交 `{"content":"…"}` → 先校验再原子写盘再应用，失败时磁盘一字节不动。
- `GET /admin/config/default`：镜像/工作目录里那份出厂配置，供「加载默认配置」。
- `POST /admin/config/reload`：人工立即重读并应用（与 `kill -HUP` 同一入口）。
- `GET /llms.txt` / `GET /capabilities.txt`：面向 AI 的项目说明与机器可读能力清单，按当前生效配置动态生成。

口径要点：速率是页面轮询间隔内的瞬时值（首次为平均速率）；计数全部在请求结束时按终态定格（`hits` / `misses` / `fails` / `aborts`，命中率分母含失败），进行中的大文件不会提前撑高命中率；最近任务由进程内的活跃与已完成任务合并而成，只存在内存，重启清空；包列表从 catalog 的已缓存对象聚合，按对象最近访问时间排序；缓存清单与命中次数都只在内存——启动时扫描目录建立清单，之后由请求路径增量维护，命中不写磁盘、重启归零，监控请求不再触发扫盘；挂载点占用由 `du -sk` 统计（10 秒缓存），是磁盘块占用而非表观大小，不是增量账。URI、缓存键、上游、目录等长字段在表格内单行省略，点击单元格就地展开浮层显示完整值并逐行可复制（点浮层外或按 Esc 关闭，鼠标移开不关），不再用悬停 `title` 提示。详见 [docs/monitoring.md](docs/monitoring.md)。

## 客户端接入

```bash
# pip —— PyPI（上游 base 写 host 根，客户端 URL 即官方 URL 换域名）
pip install --index-url http://127.0.0.1:6181/pip/pypi/simple/ --trusted-host 127.0.0.1 requests

# pip —— PyTorch（channel 就是路径里的 /whl/cu130/）
uv pip install --trusted-host 127.0.0.1  --index-url http://127.0.0.1:6181/pip/pytorch/cu130 torch torchvision requests
# apt —— Ubuntu
deb http://127.0.0.1:6181/apt/ubuntu/ noble main universe

# apt —— Debian（官方源不在按版本分仓，发行代号写在客户端 URL 的 dists 段）
deb http://127.0.0.1:6181/apt/debian/ bookworm main
deb http://127.0.0.1:6181/apt/debian/ trixie main contrib non-free

# apt —— NVIDIA CUDA（仓库根有平铺的 Packages，无 dists/；22.04 与 24.04 分两个挂载点，不能混用）
deb http://127.0.0.1:6181/apt/nvidia-cuda-2204/ /
deb http://127.0.0.1:6181/apt/nvidia-cuda-2404/ /
```

示例统一写 `127.0.0.1`（本机访问）；其它机器接入时换成本机在局域网里的地址，如 `192.168.1.10:6181`。`--index-url` 必须带端口，`--trusted-host` 只写主机名（`127.0.0.1`）：pip 对不带端口的条目匹配该主机的任意端口，改 `listen` 端口后客户端命令不用跟着改。

故障口径（与 `/llms.txt`、`/capabilities.txt` 的 `service_error_policy` 一致）：本代理报错（如上游镜像/代理挂了导致 502 / `upstream_error`）时，客户端的正确动作是**改为不用本代理**（直连官方源或换镜像），而不是修复本项目——不重启进程、不改 `config.json`、不调环境变量去救活它，除非用户明确要求处理故障。

挂载点与上游的对应关系全部写在仓库根的 [`config.json`](config.json) 的 `routes` 板块，代码不内置任何上游地址；运行参数只有 `PIPEVINE_*` 环境变量这一个来源（见「快速开始」）。每个挂载点可配有序多上游（主 + 备），连接失败 / 超时 / 5xx / 429 自动切下一个并进入冷却窗口；`/pip/pypi/` 额外开了 `fallback_on_not_found`：清华镜像还没同步到新包时回 404，服务端继续问官方源，不会当成「包不存在」，且 404 不冷却镜像站；所有上游都 404 才回 404。字段契约见 [docs/routing.md](docs/routing.md)。回源要穿墙时写 `proxy` 板块（`"proxy": "http://127.0.0.1:7897"`），所有挂载点共用同一个代理，省略即直连。

改完 `config.json` 不必重启：进程每 1 秒重读一次该路径，**连续两次读到同一份内容**才认为写完，然后校验并原子替换路由表与回源代理——所以没写完的中间态既进不了校验、也不会被误判成配置错误，代价是生效延迟最长两个周期。不做文件监听：watch 描述符会随目录被替换而失效、在 NFS 与单文件 bind mount 上收不到事件，坏了还是静默的，而按路径重读到哪都是同一套行为。`kill -HUP <pid>` 与 `curl -X POST http://127.0.0.1:6181/admin/config/reload` 是人工立即触发，页面「设置」里点保存则是写盘 + 应用一起做，几条路径走同一个 reload 入口。校验失败保留旧表继续服务，返回并记录错误列表，同时把**当前生效那份**的原始字节吐成进程工作目录下的 `config.inuse.json`（固定名、覆盖写），供你对照自己改坏的文件；网页保存成功前会先把上一版留成 `config.json.bak`（只留一版）。

### Dockerfile 接入示例

同一个 `ARG PIPEVINE_BASE` 当开关：不传（或传空）就整段跳过、直连官方源，传了才走缓存，代理地址只存在于构建期，不进最终镜像。挂载地址统一是 `$PIPEVINE_BASE/<挂载点>`。

```dockerfile
FROM python:3.12-slim
ARG PIPEVINE_BASE=""
# 走缓存：docker build --build-arg PIPEVINE_BASE=http://127.0.0.1:6181 .

# apt：改的是源文件里的地址字符串，不是另写一份源——deb822 的 URIs: 与单行 deb http://
# 都会命中，发行版代号与组件保留镜像原样，sources.list.d 下的第三方源也一并扫到
RUN set -eux; \
    cp -a /etc/apt/sources.list.d /tmp/apt-sources.d; \
    if [ -f /etc/apt/sources.list ]; then cp -a /etc/apt/sources.list /tmp/apt-sources.list; fi; \
    if [ -n "$PIPEVINE_BASE" ]; then \
        for F in /etc/apt/sources.list /etc/apt/sources.list.d/*; do \
            if [ -f "$F" ]; then sed -i \
                -e "s|http://deb\.debian\.org/debian/*|${PIPEVINE_BASE}/apt/debian/|g" \
                -e "s|http://archive\.ubuntu\.com/ubuntu/*|${PIPEVINE_BASE}/apt/ubuntu/|g" \
                -e "s|http://mirrors\.aliyun\.com/ubuntu/*|${PIPEVINE_BASE}/apt/ubuntu/|g" \
                -e "s|https://developer\.download\.nvidia\.com/compute/cuda/repos/ubuntu2404/x86_64/*|${PIPEVINE_BASE}/apt/nvidia-cuda-2404/|g" \
                "$F"; fi; \
        done; \
    fi; \
    apt-get update; \
    apt-get install -y --no-install-recommends <deb包>; \
    rm -rf /var/lib/apt/lists/*; \
    rm -rf /etc/apt/sources.list.d; mv /tmp/apt-sources.d /etc/apt/sources.list.d; \
    if [ -f /tmp/apt-sources.list ]; then mv /tmp/apt-sources.list /etc/apt/sources.list; fi

# pip：安装时现给参数，不写 /etc/pip.conf；--trusted-host 只要主机名，去掉协议与端口
RUN if [ -n "$PIPEVINE_BASE" ]; then \
      PVH="${PIPEVINE_BASE#*://}" && PVH="${PVH%%/*}" && PVH="${PVH%%:*}" && pip install --index-url "$PIPEVINE_BASE/pip/pypi/" --trusted-host "$PVH" <pip包>; \
    else \
      pip install <pip包>; \
    fi
```

- `sed` 行按上面挂载点表的「上游 → 挂载点」增删即可；**表里没有的地址原样直连**（如 `security.debian.org`、`security.ubuntu.com` 没进 `config.json`，就不会经本代理）。想覆盖它们，先给对应挂载点补一条上游。
- 地址末尾的 `/*` 是故意的：源里写 `.../debian` 还是 `.../debian/` 都能匹配，替换结果统一带一个斜杠，不会拼出 `//`。
- 基础镜像不是 Debian/Ubuntu 系（alpine、distroless 等）时 apt 段整段无用，只留 pip 段。
- 这段与 `GET /llms.txt` 动态生成给 Agent 的那份同源，但 llms.txt 只列**第一个 apt 挂载点**的上游地址，且按当前生效配置实时生成；改路由后以 llms.txt 为准，本文这份只作离线参考。

## 形态与行为

- 单二进制、单进程；**只用 Go 标准库，零第三方依赖**
- 缓存按 `<cache-root>/<协议>/<别名>/` 分库，别名独立配额，超限按写入时间（mtime）淘汰；`PIPEVINE_CACHE_TOTAL_BYTES` 不写（或 0）= 不限、不做淘汰，显式配了上限才启用（目标态：库目录改为 `<cache_dir>/<mount>/`，其下 rel 层 / `包名@版本` / 上游名，淘汰以版本目录为单位）
- 弱网友好：请求到达即开始回源，边下载边发送，同时写临时文件，完成后原子 rename 入缓存
- 同一对象并发请求单飞合并，共享同一条上游下载；慢读者各自按偏移读，不拖慢快读者
- 客户端中途断开后，后台仍把对象下载完并入缓存（下次直接命中）
- pip 文件路径只允许命中索引页登记过的映射表，未登记一律 404，不信任客户端拼接的 URL（目标态：边界只卡回源不卡命中，文件清单不再落盘，见 [docs/cache.md](docs/cache.md)）
- apt 的可变对象（InRelease / Release / Packages…）走 TTL + 条件请求（304 只刷新 TTL），`by-hash` 与 `.deb` 视为不可变长期缓存
- 数据面只读，无鉴权（不按地址或身份限制接入；网络暴露范围由部署决定）；监控首页 `/` 与 `/admin/` 同页，除既有的 `POST /admin/config/reload` 外，配置读写接口（`GET/PUT /admin/config`、`GET /admin/config/default`）是后台唯一的写操作，同样无鉴权
- 访问日志（字段化，格式见 [docs/logging.md](docs/logging.md)）：`<来源> <对端> <事件> <包@版本> <路径> [<状态词>] [<状态码> <字节数> <耗时>]`。`REQ` 写判定（`hit` / `miss`），`END` 写终态（`miss_fetched` / `hit` / `hit_revalidated` / `served_stale` / `bypass` / `upstream_error` / `not_found` / `local_error` / `client_abort` / `bad_request`）。miss 记两行（`REQ` 进来就打、`END` 收尾），命中超过慢阈值（默认 400KB，由 `PIPEVINE_BANDWIDTH` 推导）也记两行，否则一行 `END`；HEAD 只有一行。索引页写 `six@*`，文件页写 `six@1.5.0`；来源按路径首段判定：`pip` / `apt` 协议前缀记 `client`，其余（补斜杠重定向、未知挂载点 404）记 `browser`，`browser` 只在进入时打一行 `REQ`、没有 `END`；根路径监控页、`/admin/*` 与 `/llms.txt` / `/capabilities.txt` 不写访问日志。有回源才有成对的 `upstream` 行（耗时拆 `头/尾` 两段，失败写 `failed <原因>`）。终端下级别标签带颜色（`WARN` 黄、`ERROR` 红），输出重定向到文件或管道时自动关色；超长路径压成「前 32 字节`......`文件名」。

## 目录

```
cmd/pipevine/        进程入口（参数解析、优雅退出、-dump）
internal/config/     运行参数（PIPEVINE_*）与 config.json（routes + proxy 板块）的加载、校验、内容轮询
internal/cache/      磁盘缓存：原子写入、元数据、配额淘汰、内存清单
internal/stats/      进程内活跃任务、最近访问环形缓冲与命中计数（监控页数据源）
internal/admin/      监控页（含设置面板）、overview/access/catalog API、配置读写 API、llms.txt / capabilities.txt
internal/upstream/   有序主备上游、选择阶段回退、冷却窗口
internal/fetch/      单飞下载 + 边下边发 + 磁盘扇出
internal/pip/        PEP 503 索引重写、文件名映射表、文件缓存
internal/apt/        仓库文件缓存、条件请求与 Range
internal/logging/    紧凑单行日志格式
internal/server/     挂载点路由与监控页分发
```

实现细节与取舍见 [docs/design.md](docs/design.md) 的「实现说明（M1 / M4）」。

## 名字

马里奥的 Warp Pipe 里长出的藤蔓，爬上去就是捷径。pipe 双关「水管 / 数据管道」，vine 暗示缓存像藤蔓一样逐步生长。
