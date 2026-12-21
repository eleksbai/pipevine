# pip：从 index-url 到缓存路径（当前实现）

只描述**代码此刻的行为**（磁盘布局、`rel` 推导、缓存键），不涉及任何待落地的设计。目标态见 [index-url-simple.md](index-url-simple.md)（配置字段、URL 与目录布局的定稿）、[cache.md](cache.md)（**挂载点 / rel 层 / 包名@版本 / 上游** 四层布局）与 [routing.md](routing.md)（`config.json`、上游 `name`），本文是它们的对照基线。

> 配置的载体已经换掉：运行参数全部来自 `PIPEVINE_*` 环境变量（`PIPEVINE_CONFIG` 只冻结配置文件的路径），挂载点映射写在 `config.json` 的 `routes` 板块、可由监控页设置面板整份改写（见 [routing.md](routing.md) 第 2 节）。下文凡出现 `config.yaml` 的片段，都是拆分之前的形态，保留只为说明 `mount` / `base` 与磁盘路径的对应关系。

涉及的四个对象：

| 对象 | 在哪 | 决定什么 |
|---|---|---|
| 客户端 `index-url` | 客户端命令行 | 客户端发出的 URL 前缀 + 项目名 |
| `mount` | `config.json` 的 `routes.mounts[].mount` | 服务端如何从 URL 切出相对路径 `rel`，以及缓存库目录名 |
| 上游 `url` | `routes.mounts[].upstreams[]` | `rel` 拼到哪个地址后面回源 |
| 缓存路径 | `<cache_dir>/<协议>/<id>/` 之下 | 对象落在磁盘的哪个位置；**现状不含包与版本目录** |

## 1. 链路

```
客户端 index-url  →  URL = mount + rel  →  上游 URL = base + rel  →  缓存键  →  磁盘路径 = 别名目录 + 缓存键
                                    （纯字符串 TrimPrefix）        （纯字符串拼接）
```

pypi、pytorch 走的是同一套代码，区别只在配置与上游自身的路径形状。

## 2. 客户端 index-url

拆分之前 `config.yaml` 里两个 pip 挂载点的上游 base 都写到了 host 根，因此**客户端 URL = 官方 URL 换域名**。现行 `config.json` 把 base 写到了**索引页根**（`https://pypi.org/simple/`、`https://download.pytorch.org/whl/`），客户端 URL 因此少掉 `simple/`、`whl/` 那一段（见第 3 节末尾与 [index-url-simple.md](index-url-simple.md) 第 3 节）；下文按 host 根那组取值举例，讲的是 `rel` 的推导规则，规则本身不变。

| 场景 | 客户端 | 说明 |
|---|---|---|
| PyPI | `pip install --index-url http://127.0.0.1:6181/pip/pypi/simple/ --trusted-host 127.0.0.1 requests` | 官方是 `https://pypi.org/simple/` |
| PyTorch cu130 | `pip install --index-url http://127.0.0.1:6181/pip/pytorch/whl/cu130/ --trusted-host 127.0.0.1 torch torchvision` | 官方是 `https://download.pytorch.org/whl/cu130/` |

pip 实际发出的两类请求：

| 类型 | PyPI | PyTorch |
|---|---|---|
| 索引页 | `/pip/pypi/simple/six/` | `/pip/pytorch/whl/cu130/torch/` |
| 文件 | `/pip/pypi/packages/0e/f9/<64hex>/six-0.9.0.tar.gz` | `/pip/pytorch/whl/cu130/torch-2.10.0%2Bcu130-cp310-cp310-manylinux_2_28_x86_64.whl` |

- 文件 URL 不是客户端拼的，而是服务端改写索引页里的 `href` 得到的：`newHref = mount + key`（`handler.go` 的 `mapHref`）。
- PyPI 的文件链接指向 `files.pythonhosted.org`，与索引主机不同，`key` 取该 URL 的路径并去掉开头的 `/` → `packages/...`。
- PyTorch 的文件链接指向 `download-r2.pytorch.org`（与 `download.pytorch.org` 不是同一个 host），`key` 取路径 → `whl/cu130/...`。**不按主机名判断**，只看路径是否落在 base 路径下。
- 文件名里的 `+` 在 URL 里是 `%2B`，`rel` 原样保留百分号编码（磁盘名就是 `torch-2.10.0%2Bcu130-…whl`），只有在生成日志 label 时才反转义。
- pip 不会请求挂载点根 `/pip/pypi/`、`/pip/pytorch/`；只有人工 curl 才会产生根索引缓存。

## 3. 配置里的 mount 与 upstream（拆分前的 `config.yaml` 形态）

```yaml
mounts:
  - id: pypi
    protocol: pip
    mount: /pip/pypi/
    upstreams:
      - https://pypi.org/

  - id: pytorch
    protocol: pip
    mount: /pip/pytorch/
    upstreams:
      - https://download.pytorch.org/
```

| 字段 | 现状行为 |
|---|---|
| `id` | 只用于缓存目录名 `<协议>/<id>/`、日志与统计；改 id = 换一个缓存库 |
| `protocol` | `pip` / `apt`，缓存目录第一层 |
| `mount` | 客户端可见前缀；启动时自动补前导与末尾的 `/`；同一份配置内不允许重复；路由按前缀匹配（最长优先） |
| `upstreams` | **字符串数组**，第一个为主、其余为备；启动时给每个 URL 末尾补 `/`；必须是 `http`/`https` 且有主机 |
| `quota_bytes` / `metadata_ttl` / `fallback_on_not_found` | 配额覆盖、TTL 覆盖、404 是否切换下一个上游 |

**上游没有 `name` 字段。** 当前实现里上游的身份就是它的完整 URL：`_maps` 里存完整 URL、`.pvmeta.upstream` 存 `res.Upstream`（`t.base.String()`）、访问日志的 `(源站)` 是 host。`routing.md` 设计的 `upstreams[].name` 尚未落地。

`mount` 与 `base` 的关系只有一条：**base 的路径是"前缀"，`rel` 直接接在它后面**，所以 base 必须以 `/` 结尾（配置加载时自动补），且客户端若要访问上游的某个子路径，必须把它写进客户端 URL，而不是期望 base 去补。

| base 写法 | 客户端要写 | 结果 |
|---|---|---|
| `https://pypi.org/` | `/pip/pypi/simple/` | `https://pypi.org/simple/` ✓ |
| `https://pypi.org/simple/` | `/pip/pypi/` | `https://pypi.org/simple/` ✓ |
| `https://download.pytorch.org/whl/` | `/pip/pytorch/cu130/` | `https://download.pytorch.org/whl/cu130/` ✓ |
| `https://download.pytorch.org/whl/` | `/pip/pytorch/whl/cu130/` | `…/whl/whl/cu130/` ✗ 404 |

## 4. rel 与上游 URL

- `rel = EscapedPath 去掉 mount 前缀`（`strings.TrimPrefix`，纯字符串操作）。`rel == ""` 或以 `/` 结尾 → 索引页；否则 → 文件页。
- 上游 URL = `upstream.Join(base, rel)` = `scheme://host + base.EscapedPath() + rel`，**不补斜杠、不做路径清理、不解析 `..`**；非法键由 `cache.ValidKey` 兜底拒绝（空段、`.`、`..`、`\`、`_tmp` 前缀）。

| 请求 | rel | 回源 URL |
|---|---|---|
| `/pip/pypi/simple/six/` | `simple/six/` | `https://pypi.org/simple/six/` |
| `/pip/pypi/packages/0e/f9/<64hex>/six-0.9.0.tar.gz` | 同上（文件） | `https://files.pythonhosted.org/packages/0e/f9/<64hex>/six-0.9.0.tar.gz`（来自映射表，不是 base 拼接） |
| `/pip/pytorch/whl/cu130/torch/` | `whl/cu130/torch/` | `https://download.pytorch.org/whl/cu130/torch/` |
| `/pip/pytorch/whl/cu130/torch-2.10.0%2Bcu130-…whl` | `whl/cu130/torch-2.10.0%2Bcu130-…whl` | `https://download-r2.pytorch.org/whl/cu130/torch-2.10.0%2Bcu130-…whl`（映射表） |

索引页走 `base + rel` 拼接，文件页走**映射表里登记的上游 URL**（`_maps`，见下）——文件可能在另一个 host（`files.pythonhosted.org`、`download-r2.pytorch.org`），不参与上游选择。

## 5. 缓存键与磁盘路径

别名目录固定为 `<cache_dir>/<协议>/<id>/`，其余全部由缓存键决定（`store.go`：`Path(key) = 别名目录 + key`）。

| 对象 | 缓存键 | 磁盘路径 |
|---|---|---|
| 索引页 | `_index/` + rel + `index.html` | `<cache_dir>/pip/pypi/_index/simple/six/index.html` |
| 文件 | `rel` 本身（镜像，不哈希，保留百分号编码） | `<cache_dir>/pip/pypi/packages/0e/f9/<64hex>/six-0.9.0.tar.gz` |
| 文件名映射表 | `_maps/` + `sha256(索引页缓存键)[:8]` 的 hex + `.json` | `<cache_dir>/pip/pypi/_maps/430d97c948c8bd6e.json` |
| 对象元数据 | 缓存键 + `.pvmeta` | 与对象同目录 |
| 下载中的临时文件 | `_tmp/dl-*` | `<cache_dir>/pip/pypi/_tmp/` |

实测（本地起服务请求上面两个索引页后的真实目录，`pypi` 索引 15329 B、`pytorch` 索引 112261 B）：

```
<cache_dir>/pip/pypi/_index/simple/six/index.html
<cache_dir>/pip/pypi/_index/simple/six/index.html.pvmeta
<cache_dir>/pip/pypi/_maps/430d97c948c8bd6e.json
<cache_dir>/pip/pytorch/_index/whl/cu130/torch/index.html
<cache_dir>/pip/pytorch/_index/whl/cu130/torch/index.html.pvmeta
<cache_dir>/pip/pytorch/_maps/935dcbd7a577385f.json
```

映射表内容（`_maps/*.json`）：

```json
{
  "index": "_index/whl/cu130/torch/index.html",
  "files": {
    "whl/cu130/torch-2.10.0%2Bcu130-cp310-cp310-manylinux_2_28_x86_64.whl":
      "https://download-r2.pytorch.org/whl/cu130/torch-2.10.0%2Bcu130-cp310-cp310-manylinux_2_28_x86_64.whl"
  }
}
```

- `files` 是文件路由的**安全边界**：只有登记过的键能下载，未登记一律 404，不回源（`.whl.metadata` 例外，按所属 wheel 推导 URL）。
- 落盘时与历史内容合并，只增不删：索引页里下架的文件仍保留映射。
- `.pvmeta` 记录 `size / upstream / etag / last_modified / content_type / fetched_at / mutable / hits`；可变对象（索引页）用 `metadata_ttl`（默认 5m）+ 条件请求，304 只刷新 `fetched_at` 并继续用本地副本。

## 6. 包与版本在缓存路径里的位置：没有

现状的键里只有 `_index`、`_maps`、`_tmp` 三个保留目录 + 镜像出来的 `rel`，**没有包目录，也没有版本目录**。包和版本只出现在两个不参与路径的地方：

| 位置 | 形态 | 来源 |
|---|---|---|
| 访问日志 label | `six`（索引）、`six@0.9.0`、`torch@2.10.0+cu130`（文件） | `label.go`：索引取 rel 最后一段；wheel 按第一个 `-` 切成名与版本；sdist 取最后一个 `-`；`.metadata` 先剥后缀；先做百分号反转义（`%2B` → `+`） |
| `_maps` 条目 | 文件名 → 上游 URL，版本只隐含在文件名里 | 索引页解析 |

两个场景的差异：

| | PyPI | PyTorch |
|---|---|---|
| 包名在 URL 路径里？ | 索引页有（`/simple/six/`），文件页没有（`/packages/0e/f9/<64hex>/six-…tar.gz`） | 索引页有（`/whl/cu130/torch/`），文件页没有（`/whl/cu130/torch-…whl`） |
| 版本在 URL 路径里？ | 没有 | 没有（在文件名 `torch-2.9.0+cu130-…whl` 里） |
| 缓存里"包"的可见性 | 仅 `_index/simple/six/` 一处，文件散在 `packages/aa/bb/<hex>/` | `_index/whl/cu130/torch/` 与文件在 `whl/cu130/` 同级目录，`ls` 可见 |
| channel（cu130/cpu） | 无 | 就是 `whl/cu130`、`whl/cpu` 这层目录，天然隔离 |

直接后果（仅陈述，不做建议）：

- 按版本清理做不到：路径里没有版本维度，只能按文件名删对象，或按 `_maps` 条目删。
- 索引页与文件分居两处（`_index/...` 与镜像 `rel`），删掉索引页不会影响已缓存文件，反之亦然。
- `_maps` 目录本身参与配额淘汰（`trimLocked` 只跳过 `.pvmeta` 与 `_tmp/`），被淘汰后文件还在但请求变 404。

## 7. 与目标设计的差异

目标态的完整描述见 [index-url-simple.md](index-url-simple.md)，本表只列错位的地方。

| 项 | 现状（本文） | 目标（未落地） |
|---|---|---|
| 上游 `url` 写法 | host 根（`https://pypi.org/`） | 上游**索引页根**（`https://pypi.org/simple/`、`…/whl/`） |
| 客户端 index-url | `/pip/pypi/simple/`、`/pip/pytorch/whl/cu130/` | `/pip/pypi/`、`/pip/pytorch/cu130/`——少了 `simple/`、`whl/` 一段，**不是目标等价**，已下发的接入命令要跟着改 |
| 上游标识 | 完整 URL / host | `upstreams[].name`（必填、不从 host 推导），作为缓存目录层与日志字段；数组顺序即优先级，没有 `enabled` / `note` |
| 配置载体 | `config.yaml` 的 `mounts`（上游为字符串数组，含 `id`） | 已落地：`config.json` 的 `routes` 板块（WebUI 设置面板可整份读写，保存即生效，另有周期检查自动热重载，见 routing.md 第 7、8 节），无 `id`，新增可选 `index_ttl`；运行参数不在任何文件里，走 `PIPEVINE_*` |
| 磁盘布局 | `<协议>/<id>/` + `_index/<rel>index.html` + 镜像 `rel` + `_maps/<sha8>.json` | `<cache_dir>/<mount>/[rel 层/]<包名>@<版本>/<上游名>/<文件>`，rel 层 = 索引页 `rel` 去掉最后一段（pypi 为空，pytorch 是 `cu130/`） |
| 元数据 | 映射表落 `_maps/*.json`（文件名 → URL） | 版本目录内 `_meta.json` 只存 `created_at` / `upstream` / `index_url`，**不存文件清单**；文件 → URL 只存内存，需要回源时重解析索引页原文 |
| 包/版本维度 | 无 | 版本目录为淘汰与管理单位，整体 `RemoveAll`；索引页刷新不建目录（懒更新） |
| 未登记文件的处置 | 查 `_maps`，未登记一律 404 | 边界只卡**回源**不卡命中：在盘上就直接 `ServeContent`；要回源才要求它出现在上游索引页原文里 |
| 索引页新鲜度 | 全局 `metadata_ttl`（默认 5m），复验在请求路径上 | `index_ttl` 可选，缺省跟随上游 `Cache-Control`（实测两家都是 `max-age=600`）；超窗后 serve-stale-while-revalidate，复验放后台 |
| 索引页落盘内容 | 上游原文（已落盘） | 仍是上游原文；改写只在响应时流式进行，**改写结果不落盘** |
