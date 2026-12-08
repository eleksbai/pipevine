# AGENTS.md

面向在本仓库工作的 AI agent 与维护者。以下约束优先级高于「跑起来就行」的省事做法。

## 硬性约束

### 一、不考虑迁移

代码只服务**当前**版本的配置与磁盘格式，不为旧版本留任何路径。

- 不写旧配置格式的读取、解析、自动转换，例如「`config.yaml` 里还有 `mounts` 就导出成 `routes.json`」。旧位置直接删掉，缺文件就报错。
- 不保留废弃字段的别名、重命名兼容、`deprecated` 分支、双读（新文件没有就回落到旧文件）。
- 不为旧缓存目录做改名、搬迁、识别旧布局。改了目录规则就是新目录，旧目录留给人处理，代码不认。
- 不写「兼容新旧两套」的抽象层、版本号字段、feature flag、`if legacy { ... }`。
- 文档里的「迁移」章节只描述**人**要做的动作，不描述代码里的兼容逻辑。

判断标准：删掉旧文件后程序能否直接按新格式跑起来？能，就不要写迁移。

### 二、不做兜底

错误一律显式失败，不用默认值、空实现、静默忽略把问题盖住。

- 配置校验：**一次报完全部错误**（JSON Pointer 定位），任一错误即退出非 0。校验失败不启动、不降级、不带病服务。
- 缺字段不猜：`upstreams[].name` 不从 host 推导，`mount` 不从 `id` 反推；缺失就是错误。
- 失败不伪装成功：不返回 200 假装完成，不用空 handler / 空响应替代真实错误，不 `catch` 后只打一行 debug 日志继续跑。
- 热重载失败保留旧表可以，但必须返回错误并打 warn（这是「拒绝新配置」，不是「新配置坏了凑合用旧值」）。
- 不为了「更稳」加多级回退：源站失败切下一个源站是**设计特性**（有序主备 + 冷却窗口），不是可以随处复制的容错模板。
- 「给旧数据」只能由显式配置开启（`routes.json` 的 `stale_on_error: true`），默认必须如实报错（502）。

### 三、临时文件只写仓库内 tmp/

排查、实跑、抓包产生的临时文件一律落在仓库根的 `tmp/`（已在 `.gitignore` 里），不要用 `/tmp`，也不要散落在仓库根。

- 临时端口实跑的缓存目录、日志、抓包与 dump 输出都放 `tmp/<用途>/`，例如 `tmp/smoke/cache`、`tmp/smoke/pipevine.log`。
- 一次自查结束后清掉本次产生的 `tmp/<用途>/`，不要把缓存、日志、二进制留在里面等人收拾。
- 要长期保留的样例、配置、文档不走 `tmp/`，该进仓库的就进仓库。

### 已有的显式例外（不要再扩大）

这些是契约内的设计选择，不是兜底，也不要「顺手加严」或「顺手放宽」：

- 运行参数默认值集中写在 `config.Default()`（超时、带宽、缓存上限），配置项留空才用默认值。
- `routes.json` 未知键**忽略**，不加 `DisallowUnknownFields`——WebUI 会夹带临时字段，这是定稿。
- `stale_on_error`、`fallback_on_not_found` 是挂载点级开关，默认关闭。

发现现存代码与本文件冲突，直接删掉并改到目标态，不要保留双轨、不要加开关让人选。

## 当前架构事实

- `routes.json`（仓库根）是「客户端路径前缀 ↔ 上游源站」的**唯一**来源；`config.yaml` 只放运行参数。
- 路由查找顺序：`-routes` > `PIPEVINE_ROUTES` > `./routes.json`。
- 上游 `url` 是 baseUrl：pip 写到上游索引根（`https://pypi.org/simple/`），apt 写仓库根。
- 缓存布局 `<cache_dir>/<协议>/<mount 去协议首段>/`，改 `mount` 或上游 `name` 等于换目录。
- 热重载入口是 `Server.ReloadRoutes()`，触发点 `SIGHUP` 与 `POST /admin/routes/reload`；不做文件系统监听。
- 契约细节见 `docs/routing.md`，pip 语义见 `docs/index-url-simple.md`，缓存布局见 `docs/cache.md`。

## 构建与自查

```bash
export PATH="$HOME/.local/go/bin:/usr/local/go/bin:$PATH"
gofmt -l . && go vet ./... && go build -o pipevine ./cmd/pipevine
./pipevine -dump          # 干跑：只解析并打印，不监听、不落盘
```

- 没有测试目录，不要新建 `tests/`、不要引入测试框架；改动的自查就是上面四条加一次 `-dump` 或临时端口实跑。
- 临时端口实跑时缓存目录与日志写 `tmp/`（见「临时文件只写仓库内 tmp/」），跑完清理。
- 代码注释、错误信息、日志、回复统一用中文。
- 改配置字段或行为时，同步更新 `docs/routing.md` 与 `README.md`，不要留「文档说 A、代码做 B」。

## 提交前

- 不把临时文件、日志、缓存、二进制带进提交。
- 不做未经要求的 `git commit` / `git push`。
