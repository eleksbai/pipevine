# Pipevine

从水管里长出的藤蔓——包获取的快速通道。

面向内网、低带宽环境的 **pip / npm / go / apt / docker 合一包缓存服务**：首次请求穿透回源并落盘，后续请求直接命中本地。

## 状态

已实现并端到端验证：**pip（M1）**、**apt（M4）**。npm / go / docker / 管理后台未开始。设计文档见 [docs/design.md](docs/design.md)。

本文描述的是**当前代码**的行为。路由映射已拆到仓库根的 [`routes.json`](routes.json)（字段契约见 [docs/routing.md](docs/routing.md)）；pip 仍有一部分目标态未落地（四层缓存布局、索引页新鲜度跟随上游、`stale_on_error` 实际生效），见 [docs/index-url-simple.md](docs/index-url-simple.md)。

## 快速开始

需要 Go 1.25+。

```bash
go build -o pipevine ./cmd/pipevine
./pipevine -config config.yaml
```

启动后访问 `http://127.0.0.1:6181/` 可看到当前挂载点与对应的客户端配置。

干跑校验配置（不监听、不落盘）：

```bash
./pipevine -config config.yaml -dump
```

命令行参数：`-config`（默认 `config.yaml`）、`-routes`（默认空，依次取 `PIPEVINE_ROUTES` 与 `./routes.json`）、`-listen`、`-cache-dir`、`-log-level`（debug/info/warn/error）、`-dump`。

## 启动脚本

`./pipevine.sh` 编译并前台启动，参数写死在脚本顶部：

```bash
./pipevine.sh        # 默认：先编译，再前台启动（最新代码）
./pipevine.sh build  # 只编译
./pipevine.sh run    # 只启动，不编译
```

启动前会打印一行完整命令，照着这行就能手工复现：

```text
+ ./pipevine -config ./config.yaml -listen :6181 -cache-dir ./cache -log-level info
```

前台运行，Ctrl-C 退出（服务端会做优雅关闭）；脚本会先切到仓库根，所以 `./cache` 等相对路径总落在仓库内。

## 客户端接入

```bash
# pip —— PyPI（上游 base 写 host 根，客户端 URL 即官方 URL 换域名）
pip install --index-url http://127.0.0.1:6181/pip/pypi/simple/ --trusted-host 127.0.0.1 requests

# pip —— PyTorch（channel 就是路径里的 /whl/cu130/）
uv pip install --trusted-host 127.0.0.1  --index-url http://127.0.0.1:6181/pip/pytorch/cu130 torch torchvision requests
# apt —— Ubuntu
deb http://127.0.0.1:6181/apt/ubuntu/ noble main universe

# apt —— NVIDIA CUDA（仓库根有平铺的 Packages，无 dists/）
deb http://127.0.0.1:6181/apt/nvidia-cuda/ /
```

示例统一写 `127.0.0.1`（本机访问）；其它机器接入时换成本机在局域网里的地址，如 `192.168.1.10:6181`。

挂载点与上游的对应关系全部写在仓库根的 [`routes.json`](routes.json)，代码不内置任何上游地址；`config.yaml` 只留运行参数，代码不读 yaml 里的 `mounts`（旧段直接删，见 AGENTS.md）。每个挂载点可配有序多上游（主 + 备），连接失败 / 超时 / 5xx / 429 自动切下一个并进入冷却窗口。字段契约见 [docs/routing.md](docs/routing.md)。

改完 `routes.json` 不必重启：`kill -HUP <pid>` 或 `curl -X POST http://127.0.0.1:6181/admin/routes/reload` 会重读并原子替换路由表；校验失败保留旧表并返回错误列表。

## 形态与行为

- 单二进制、单进程；Go 标准库 + `yaml.v3`，无其他依赖
- 缓存按 `<cache-root>/<协议>/<别名>/` 分库，别名独立配额，超限按最近访问时间淘汰（目标态：库目录改为 `<cache_dir>/<mount>/`，其下 rel 层 / `包名@版本` / 上游名，淘汰以版本目录为单位）
- 弱网友好：请求到达即开始回源，边下载边发送，同时写临时文件，完成后原子 rename 入缓存
- 同一对象并发请求单飞合并，共享同一条上游下载；慢读者各自按偏移读，不拖慢快读者
- 客户端中途断开后，后台仍把对象下载完并入缓存（下次直接命中）
- pip 文件路径只允许命中索引页登记过的映射表，未登记一律 404，不信任客户端拼接的 URL（目标态：边界只卡回源不卡命中，文件清单不再落盘，见 [docs/cache.md](docs/cache.md)）
- apt 的可变对象（InRelease / Release / Packages…）走 TTL + 条件请求（304 只刷新 TTL），`by-hash` 与 `.deb` 视为不可变长期缓存
- 只读数据面，无鉴权（按设计仅限内网）
- 访问日志（字段化，格式见 [docs/logging.md](docs/logging.md)）：`<来源> <对端> <事件> <包@版本> <路径> [<缓存状态>] [<状态码> <字节数> <耗时>]`。miss 记两行（`REQ` 进来就打、`END` 收尾），命中超过慢阈值（默认 400KB，由 `PIPEVINE_BANDWIDTH` 推导）也记两行，否则一行 `END`；HEAD 只有一行。索引页写 `six@*`，文件页写 `six@1.5.0`；有回源才有成对的 `upstream` 行（耗时拆 `头/尾` 两段，失败写 `failed <原因>`）。终端下级别标签带颜色（`WARN` 黄、`ERROR` 红），输出重定向到文件或管道时自动关色；超长路径压成「前 32 字节`......`文件名」。

## 目录

```
cmd/pipevine/        进程入口（参数解析、优雅退出、-dump）
internal/config/     配置加载与校验（config.yaml 运行参数 + routes.json 路由）
internal/cache/      磁盘缓存：原子写入、元数据、配额淘汰
internal/upstream/   有序主备上游、选择阶段回退、冷却窗口
internal/fetch/      单飞下载 + 边下边发 + 磁盘扇出
internal/pip/        PEP 503 索引重写、文件名映射表、文件缓存
internal/apt/        仓库文件缓存、条件请求与 Range
internal/logging/    紧凑单行日志格式
internal/server/     挂载点路由与落地页
```

实现细节与取舍见 [docs/design.md](docs/design.md) 的「实现说明（M1 / M4）」。

## 名字

马里奥的 Warp Pipe 里长出的藤蔓，爬上去就是捷径。pipe 双关「水管 / 数据管道」，vine 暗示缓存像藤蔓一样逐步生长。
