# AGENTS.md

Pipevine 是单进程包缓存代理：Go 单二进制，数据面与监控（含配置在线编辑）同端口 `:6181`。部署网络（内网/公网）由部署方决定，进程不做接入限制。已实现 pip、apt、监控与配置热更新；npm / go / docker 未实现。

本文件只写**硬约束与可执行命令**，优先级高于「跑起来就行」。细节一律外链，不在这里展开。

## 命令

```bash
export PATH="$HOME/.local/go/bin:/usr/local/go/bin:$PATH"

gofmt -l . && go vet ./... && go build -o pipevine ./cmd/pipevine   # 改完必跑
./pipevine -dump                                                    # 干跑：只解析并打印，不监听、不落盘
go test ./...                                                       # 提交前必跑
go test -race ./internal/fetch ./internal/upstream                  # 动了这两块才跑
```

- 配置只有两类：运行参数 = 环境变量 `PIPEVINE_*`（同名 flag 逐值覆盖，优先级 flag > env > 默认，启动即冻结；`PIPEVINE_CONFIG` 冻结的是配置文件**路径**）；可修改的持久配置 = `config.json`（唯一可热更新的文件，`routes` 与 `proxy` 两个板块，页面「设置」可在线编辑）。别再加第三个配置文件、yaml 或 `-config` 之外的配置入口。
- 用例失败即中止提交，由用户判断如何处理，不自行改用例。
- 改运行参数时同步更新 `internal/config/env.go` 的变量表、`README.md` 与 `docs/routing.md`；改配置语义（板块、字段、生效方式）时改 `docs/routing.md`。不留「文档说 A、代码做 B」。

### 验证

验证一律用自己的实例，**端口固定 `:46181`**，缓存目录固定 `./tmp/cache-46181`，配置用副本 `./tmp/config-46181.json`（否则在线保存会改写仓库根那份 `config.json`）：

```bash
cp config.json tmp/config-46181.json
PIPEVINE_LISTEN=:46181 PIPEVINE_CACHE_DIR=./tmp/cache-46181 PIPEVINE_CONFIG=./tmp/config-46181.json \
  PIPEVINE_LOG_LEVEL=info ./pipevine
```

- `:6181` 是**生产部署**：不重启、不 kill、不往它上面发任何请求， 除非用户明确要求。
- 验监控页必须先 `go build`，再从 `:46181` 取页面（`curl http://127.0.0.1:46181/`）；不要直接拿磁盘上的 `internal/admin/page.html` 测——那是 `//go:embed` 的源文件，与二进制里那份可能不是同一版。
- 需要特定形状的数据（进行中任务、够撑出滚动条的已完成列表、混 hit/miss/failed）时，用假 `/admin/api/overview` 喂页面，但页面的 HTML 仍从 `:46181` 取，保证测的是二进制里内嵌的那一份。

## 行为

以下情况必须英文，其余不限：

- 日志：访问日志、告警、启动信息。
- 对外 API 的数据：JSON 字段名、状态词、错误描述。
- `error` 文本：它会原样进日志与 API 响应体。

## 一、不考虑迁移

代码只服务**当前**版本的配置与磁盘格式：删掉旧文件后能直接按新格式跑起来，就不要写迁移。

- 不读旧格式（运行参数已从 `config.yaml` 改成 `PIPEVINE_*` 环境变量，路由文件已从 `routes.json` 改名 `config.json` 并把回源代理从 `PIPEVINE_PROXY` 挪进 `proxy` 板块：代码不再读任何 yaml、不认任何 `routes.json`，旧文件由人删）、不保留废弃字段的别名与双读、不识别或搬迁旧缓存目录（改了目录规则就是新目录，旧目录由人处理）；旧位置直接删掉，缺文件就报错。
- 不写「兼容新旧两套」的抽象层、版本号字段、feature flag、`if legacy { ... }`。
- 文档里的「迁移」章节只描述**人**要做的动作，不描述代码里的兼容逻辑。

## 二、不做兜底

错误一律显式失败，不用默认值、空实现、静默忽略把问题盖住。

- 配置校验：**一次报完全部错误**（env 用变量名、config.json 用 `routes.mounts[i].字段` / `proxy` 定位），任一错误即退出非 0。校验失败不启动、不降级、不带病服务。
- 缺字段不猜：`upstreams[].name` 不从 host 推导，`mount` 不从 `id` 反推；缺失就是错误。
- 失败不伪装成功：不返回 200 假装完成，不用空 handler / 空响应替代真实错误，不 `catch` 后只打一行 debug 日志继续跑。
- 热重载失败保留旧表可以，但必须返回错误、打 warn，并把**当前生效那份**的原始字节吐成 `config.inuse.json` 落进进程工作目录（固定名、覆盖写，只留最近一次证据；这是「拒绝新配置」，不是「新配置坏了凑合用旧值」）。同一份坏内容只判一次、只落一次。
- 配置的生效机制是**按周期重读路径 + 连续两次内容一致才采纳**，不是文件监听：watch 描述符会随目录替换而失效、不在 NFS 与跨 bind mount 投递事件，坏了还是静默的。不要用 `size`/`mtime` 做门控——保留 mtime 的替换（`cp -p` / `rsync -t` / `tar -xp`）会永久漏检。
- 不为了「更稳」加多级回退：源站失败切下一个源站是**设计特性**（有序主备 + 冷却窗口），不是可以随处复制的容错模板。
- 「给旧数据」只能由显式配置开启（`config.json` 的 `routes.mounts[i].stale_on_error: true`），默认必须如实报错（502）。
- 网页保存配置：先校验、后写盘（`config.json.tmp` → fsync → rename → 目录 fsync），写盘前把上一版留成 `config.json.bak`（只留一版）。校验不过则磁盘一个字节都不动；不做 etag / 乐观锁，整份覆写，后保存的赢。

## 三、测试只做必要的

测试不是交付物，只覆盖「线上跑得到、错了又不会自己暴露」的地方。

- 只写会走到的路径：正常请求、配置写错、上游故障时的回退分支。后者平时不走（主站正常就永远停在第一条），但真走到时决定切不切、回 404 还是 502。
- 数量按**分支**算，不按**输入组合**算：一个 if 最多一条用例；单个函数不超过 5 条、单个包两三个测试函数封顶，测试代码量与改动同量级。
- 不写边界、极限与压力测试：`INT64_MAX`、超大文件、超长路径、磁盘写满、时钟回跳、几千并发压吞吐；也不写基准测试（`testing.B`）、模糊测试与覆盖率门禁。
- 不引测试框架与 mock 库（testify / gomock / mockery 等）：标准库 `testing` + `net/http/httptest` + `t.TempDir()` 够用。
- 不为可测性重构生产代码：最多在构造函数上多一个函数字段或可空依赖，不为了好 mock 把 handler 拆成多层。

判断标准：这条用例挂掉，说明线上真会出错吗？会，就写；只说明某个不太可能发生的输入没被覆盖，或者只是同一分支的又一个输入，就不写。

## 四、架构约束

以下六条决定「能不能这么做」，不是现状描述；越界先改文档再改代码。

- **持久化只走文件系统**：缓存对象、元数据、映射表都是普通文件；不引入数据库、KV 存储或外部服务。
- **统计只在内存**：进程内计数器与任务表，重启即丢；不做历史曲线、跨重启聚合、指标导出。
- **不设安全边界**：无认证、无授权、无加密、不做 TLS，假设能连到端口即可信（部署在内网还是公网由部署方决定）。缓存键合法性与 pip 回源白名单要保留——它们防的是把错文件发出去，不是鉴权。
- **Go 单进程单二进制**：**只用 Go 标准库，零第三方依赖**（`go.mod` 里没有 `require`，别加回来）；数据面、监控后台、热重载同进程同端口，不拆服务。
- **Docker 单容器交付**：`CGO_ENABLED=0` 静态产物进 alpine，镜像内不放 go 工具链；运行时只有一个数据卷 `/data`，卷内 `cache/` 装缓存、`conf/` 装配置（出厂件烧进镜像，运行件在卷里，网页保存写它）。
- **不兼容旧版本**：配置与磁盘格式不为旧格式留路径，见「一、不考虑迁移」。

## 代码地图

| 改什么 | 去哪 |
|---|---|
| 运行参数（`PIPEVINE_*`）、config.json 解析与校验、内容轮询 | `internal/config` |
| 路由匹配、监控页分发、热重载、保存写盘 | `internal/server` |
| 缓存落盘、元数据、内存清单、配额淘汰 | `internal/cache` |
| 主备选择、冷却窗口、单飞下载 | `internal/upstream`、`internal/fetch` |
| pip / apt 协议语义 | `internal/pip`、`internal/apt` |
| 日志、统计、监控页 | `internal/httpx`、`internal/logging`、`internal/stats`、`internal/admin` |

契约与细节：[routing](docs/routing.md) · [pip 语义](docs/index-url-simple.md) · [缓存布局](docs/cache.md) · [架构与取舍](docs/architecture.md) · [设计决策](docs/design.md) · [日志](docs/logging.md) · [监控](docs/monitoring.md)

## 边界

- 未经要求的 `git commit` / `git push`。
- 顺手重构、顺手加功能：只改被要求的地方。
- 把长文写进本文件：一条规则一行说完，说不完就写进 `docs/`。
- 看起来是故意写的代码（校验、分支、注释），删之前先问：看着多余不等于没用。

## User Override

用户指令与本文件冲突时，先说清冲突点并取得明确确认再执行，不静默破例。
