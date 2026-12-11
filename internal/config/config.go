// Package config 负责加载与校验 Pipevine 的配置。
//
// 只有两类配置，不多不少：
//
//  1. 运行参数——全部来自环境变量（PIPEVINE_*，可被同名 flag 一次性覆盖），启动即冻结。
//     没有配置文件：改运行参数要重启进程。见 env.go。
//  2. 路由映射——routes.json 是「挂载点 → 上游」的唯一来源，可修改、可热更新，
//     由内容轮询自动重载（见 routes.go 与 poll.go）。代码不内置任何上游地址（见设计文档 2.2）。
package config

import (
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// 协议名，同时是缓存目录的第一层分区名。
const (
	ProtocolPip = "pip"
	ProtocolApt = "apt"
)

// DefaultBandwidth 是下行带宽的默认估算值（200KB/s），只影响访问日志的慢阈值。
const DefaultBandwidth int64 = 200 << 10

// Duration 支持 "300s" / "5m" 写法，也接受纯数字（按秒解释）。
type Duration time.Duration

// Duration 返回标准库时长。
func (d Duration) Duration() time.Duration { return time.Duration(d) }

// Mount 是一个挂载点：客户端 URL 前缀 ↔ 一组有序上游（由 routes.json 解析填充）。
type Mount struct {
	// ID 是缓存分区名，由 mount 派生：<cache_dir>/<协议>/<ID>/。
	ID string
	// Protocol 只能是 pip 或 apt。
	Protocol string
	// Path 是客户端可见的前缀，如 /pip/pypi/（必须以 / 开头和结尾）。
	Path string
	// FallbackOnNotFound 为 true 时上游 404/410 也切下一个（go 语义）。
	FallbackOnNotFound bool
	// StaleOnError 为 true 时上游超时 / 连不上 / 5xx 退回本地过期副本。
	StaleOnError bool
	// MetadataTTL 覆盖全局的可变对象 TTL（0 表示用全局值）。
	MetadataTTL Duration
	// QuotaBytes 是该分区的独立缓存配额；0 表示跟随全局上限
	//（全局也不写则为 0 = 不限制，不做淘汰）。
	QuotaBytes int64
	// Bases 是解析后的上游 base，第一个为主，其余为备（有序回退）。
	Bases []*url.URL
}

// Config 是运行参数，全部在启动时确定，之后不再变化。
type Config struct {
	Listen string
	// CacheDir 是缓存根目录，内部按 <协议>/<别名>/ 分区。
	CacheDir string
	// CacheTotalBytes 是所有别名共享的缓存上限，未单独配置配额的别名均分。
	// 0 表示不限制：不填就是 0，此时任何挂载点都不做配额淘汰。
	CacheTotalBytes int64
	// MetadataTTL 是可变对象（pip 索引页、apt Release/Packages）的缓存有效期。
	MetadataTTL Duration
	// FallbackCooldown 是上游失败后的冷却窗口。
	FallbackCooldown Duration
	// UpstreamHeaderTimeout 是等待上游响应头的超时。
	UpstreamHeaderTimeout Duration
	// UpstreamIdleTimeout 是上游传输中断（长时间无字节）的判定阈值。
	UpstreamIdleTimeout Duration
	// LogLevel 是日志级别，来自 PIPEVINE_LOG_LEVEL / -log-level。
	LogLevel slog.Level
	// Bandwidth 是下行带宽估算（字节/秒），只用于访问日志的快慢判定，
	// 来自环境变量 PIPEVINE_BANDWIDTH，默认 200KB/s。
	Bandwidth int64
	// UpstreamProxy 是回源使用的 HTTP 代理，来自环境变量 PIPEVINE_PROXY。
	// nil 表示直连：不读 HTTP_PROXY / HTTPS_PROXY / NO_PROXY，
	// 避免环境里遗留的代理设置让回源悄悄绕路。
	UpstreamProxy *url.URL

	// RoutesPath 是实际加载的路由文件路径，热重载、内容轮询与 -dump 使用。
	RoutesPath string
	// RoutesRaw 是启动时那份路由文件的原始字节，用于给「当前生效配置」建立初值：
	// 首次热重载失败时也要有东西可落盘。加载成功后不被热重载更新。
	RoutesRaw []byte
}

// Default 是运行参数默认值的唯一出处：环境变量与 flag 只覆盖被显式提供的那几项。
func Default() Config {
	return Config{
		Listen:                ":6181",
		CacheDir:              "./cache",
		CacheTotalBytes:       0, // 默认不限制，配了才淘汰
		MetadataTTL:           Duration(5 * time.Minute),
		FallbackCooldown:      Duration(30 * time.Second),
		UpstreamHeaderTimeout: Duration(30 * time.Second),
		UpstreamIdleTimeout:   Duration(60 * time.Second),
		LogLevel:              slog.LevelInfo,
		Bandwidth:             DefaultBandwidth,
	}
}

// Load 读取运行参数（环境变量 + flag 覆盖）与 routes.json，返回配置与挂载点。
//
// env 与路由文件的两类错误合并成一份列表一次报完（AGENTS.md「二」）。
// 任一定位失败即返回错误，调用方必须退出，不做回退；首次加载失败时
// 不存在「正在使用的配置」，因此不会吐出任何文件。
func Load(ov Overrides) (*Config, []Mount, error) {
	cfg := Default()
	errs := &Issues{Source: "env"}
	loadRuntime(ov, &cfg, errs)

	path := RoutesPath(ov.Routes)
	cfg.RoutesPath = path

	raw, err := os.ReadFile(path)
	if err != nil {
		errs.Add(EnvRoutes, "read routes file %s: %v", path, err)
		return nil, nil, errs.Err()
	}
	mounts, perr := ParseRoutes(path, raw)
	if perr != nil {
		errs.AbsorbErr(filepath.Base(path), perr)
		return nil, nil, errs.Err()
	}
	if errs.Len() > 0 {
		// env 有错但路由没错时也走到这里：一次把两边都报完，不先服务带病的配置。
		return nil, nil, errs.Err()
	}

	cfg.FillMountDefaults(mounts)
	cfg.RoutesRaw = raw
	return &cfg, mounts, nil
}

// FillMountDefaults 把挂载点未显式配置的索引页 TTL 回落到全局值。
// 热重载路径也会调用它，避免两处各写一份默认值。
//
// 全局值来自 PIPEVINE_METADATA_TTL，进程生命周期内不变，所以热重载后
// 省略 index_ttl 的挂载点始终继承启动时那个值——要改 TTL 就重启，或在挂载点上写 index_ttl。
func (c *Config) FillMountDefaults(mounts []Mount) {
	for i := range mounts {
		if mounts[i].MetadataTTL <= 0 {
			mounts[i].MetadataTTL = c.MetadataTTL
		}
	}
}

// ProxyDisplay 返回脱敏后的回源代理描述，供日志与 -dump 使用。
// 代理 URL 里的密码以 ****** 代替，避免写进日志。
func (c *Config) ProxyDisplay() string {
	if c.UpstreamProxy == nil {
		return "direct (HTTP_PROXY / HTTPS_PROXY are not read)"
	}
	u := c.UpstreamProxy
	if u.User != nil {
		return u.Scheme + "://" + u.User.Username() + ":******@" + u.Host
	}
	return u.Scheme + "://" + u.Host
}

// Quota 计算该挂载点的缓存配额：显式配置优先；全局上限为 0 表示不限制
// （返回 0，不做任何淘汰），否则按总容量在 n 个挂载点间均分。
//
// n 由调用方给出——挂载点数量属于路由层，不在 Config 里留副本，
// 否则热重载后这里的数字会与真实表脱节。
func (c *Config) Quota(m *Mount, n int) int64 {
	if m.QuotaBytes > 0 {
		return m.QuotaBytes
	}
	if c.CacheTotalBytes <= 0 {
		return 0
	}
	if n <= 0 {
		return c.CacheTotalBytes
	}
	return c.CacheTotalBytes / int64(n)
}

// SlowBytes 是访问日志的慢阈值：带宽 × 2s（默认 400KB）。
// 命中对象超过它才多打一行 REQ，否则一行写完。
func (c *Config) SlowBytes() int64 { return 2 * c.Bandwidth }
