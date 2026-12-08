// Package config 负责加载与校验 Pipevine 的配置。
//
// 配置分两份：config.yaml 只放运行参数，routes.json 只放「挂载点 → 上游」映射；
// 代码不内置任何上游地址（见设计文档 2.2）。
package config

import (
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// 协议名，同时是缓存目录的第一层分区名。
const (
	ProtocolPip = "pip"
	ProtocolApt = "apt"
)

// DefaultBandwidth 是下行带宽的默认估算值（200KB/s），只影响访问日志的慢阈值。
const DefaultBandwidth int64 = 200 << 10

// Duration 支持 YAML 中的 "300s" / "5m" 写法，也接受纯数字（按秒解释）。
type Duration time.Duration

// UnmarshalYAML 实现 yaml.Unmarshaler。
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	var s string
	if err := value.Decode(&s); err == nil {
		v, err := time.ParseDuration(strings.TrimSpace(s))
		if err != nil {
			return fmt.Errorf("无效时长 %q: %w", s, err)
		}
		*d = Duration(v)
		return nil
	}

	var secs float64
	if err := value.Decode(&secs); err != nil {
		return fmt.Errorf("时长需为字符串（如 30s）或秒数")
	}
	*d = Duration(time.Duration(secs * float64(time.Second)))
	return nil
}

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

// Config 是全局配置。
type Config struct {
	Listen string `yaml:"listen"`
	// CacheDir 是缓存根目录，内部按 <协议>/<别名>/ 分区。
	CacheDir string `yaml:"cache_dir"`
	// CacheTotalBytes 是所有别名共享的缓存上限，未单独配置配额的别名均分。
	// 0 表示不限制：不填就是 0，此时任何挂载点都不做配额淘汰。
	CacheTotalBytes int64 `yaml:"cache_total_bytes"`
	// MetadataTTL 是可变对象（pip 索引页、apt Release/Packages）的缓存有效期。
	MetadataTTL Duration `yaml:"metadata_ttl"`
	// FallbackCooldown 是上游失败后的冷却窗口。
	FallbackCooldown Duration `yaml:"fallback_cooldown"`
	// UpstreamHeaderTimeout 是等待上游响应头的超时。
	UpstreamHeaderTimeout Duration `yaml:"upstream_header_timeout"`
	// UpstreamIdleTimeout 是上游传输中断（长时间无字节）的判定阈值。
	UpstreamIdleTimeout Duration `yaml:"upstream_idle_timeout"`
	// Bandwidth 是下行带宽估算（字节/秒），只用于访问日志的快慢判定，
	// 来自环境变量 PIPEVINE_BANDWIDTH，默认 200KB/s。
	Bandwidth int64 `yaml:"-"`
	// UpstreamProxy 是回源使用的 HTTP 代理，来自环境变量 PIPEVINE_PROXY。
	// nil 表示直连：不读 HTTP_PROXY / HTTPS_PROXY / NO_PROXY，
	// 避免环境里遗留的代理设置让回源悄悄绕路。
	UpstreamProxy *url.URL `yaml:"-"`
	// Mounts 是挂载点清单，只来自 routes.json（yaml 不提供该段）。
	Mounts []Mount `yaml:"-"`

	// RoutesPath 是实际加载的路由文件路径，热重载与 -dump 使用（不参与 yaml 输入）。
	RoutesPath string `yaml:"-"`
}

// Default 返回默认配置，用于填充缺省项。
func Default() Config {
	return Config{
		Listen:                ":6181",
		CacheDir:              "./cache",
		CacheTotalBytes:       0, // 默认不限制，配了 cache_total_bytes 才淘汰
		MetadataTTL:           Duration(5 * time.Minute),
		FallbackCooldown:      Duration(30 * time.Second),
		UpstreamHeaderTimeout: Duration(30 * time.Second),
		UpstreamIdleTimeout:   Duration(60 * time.Second),
		Bandwidth:             DefaultBandwidth,
	}
}

// Load 读取运行参数（config.yaml）与路由映射（routes.json）。
//
// 两者职责固定：yaml 只放运行参数，路由文件是映射的唯一来源（查找顺序见 RoutesPath）。
// 任一文件缺失或校验失败即返回错误，不做回退。
func Load(configPath, routesPath string) (*Config, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		return nil, fmt.Errorf("读取配置 %s: %w", configPath, err)
	}

	cfg := Default()
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("解析配置 %s: %w", configPath, err)
	}
	if err := cfg.normalizeRuntime(); err != nil {
		return nil, err
	}

	path := RoutesPath(routesPath)
	cfg.RoutesPath = path
	mounts, err := LoadRoutes(path)
	if err != nil {
		return nil, err
	}
	cfg.FillMountDefaults(mounts)
	cfg.Mounts = mounts
	return &cfg, nil
}

// FillMountDefaults 把挂载点未显式配置的索引页 TTL 回落到全局值。
// 热重载路径也会调用它，避免两处各写一份默认值。
func (c *Config) FillMountDefaults(mounts []Mount) {
	for i := range mounts {
		if mounts[i].MetadataTTL <= 0 {
			mounts[i].MetadataTTL = c.MetadataTTL
		}
	}
}

// normalizeRuntime 归一化运行参数（不含挂载点）。
func (c *Config) normalizeRuntime() error {
	if c.Listen == "" {
		c.Listen = ":6181"
	}
	if c.CacheDir == "" {
		return fmt.Errorf("cache_dir 不能为空")
	}
	if c.CacheTotalBytes < 0 {
		return fmt.Errorf("cache_total_bytes 不能为负（不写或写 0 表示不限制）")
	}
	if c.MetadataTTL <= 0 {
		c.MetadataTTL = Duration(5 * time.Minute)
	}
	if c.FallbackCooldown <= 0 {
		c.FallbackCooldown = Duration(30 * time.Second)
	}
	if c.UpstreamHeaderTimeout <= 0 {
		c.UpstreamHeaderTimeout = Duration(30 * time.Second)
	}
	if c.UpstreamIdleTimeout <= 0 {
		c.UpstreamIdleTimeout = Duration(60 * time.Second)
	}
	bw, err := parseBandwidth(os.Getenv("PIPEVINE_BANDWIDTH"))
	if err != nil {
		return err
	}
	if bw > 0 {
		c.Bandwidth = bw
	}
	proxy, err := parseProxy(os.Getenv("PIPEVINE_PROXY"))
	if err != nil {
		return err
	}
	c.UpstreamProxy = proxy
	return nil
}

// ProxyDisplay 返回脱敏后的回源代理描述，供日志与 -dump 使用。
// 代理 URL 里的密码以 ****** 代替，避免写进日志。
func (c *Config) ProxyDisplay() string {
	if c.UpstreamProxy == nil {
		return "直连（不读 HTTP_PROXY / HTTPS_PROXY）"
	}
	u := c.UpstreamProxy
	if u.User != nil {
		return u.Scheme + "://" + u.User.Username() + ":******@" + u.Host
	}
	return u.Scheme + "://" + u.Host
}

// Quota 计算该挂载点的缓存配额：显式配置优先；全局上限为 0 表示不限制
// （返回 0，不做任何淘汰），否则按总容量在挂载点间均分。
func (c *Config) Quota(m *Mount) int64 {
	if m.QuotaBytes > 0 {
		return m.QuotaBytes
	}
	if c.CacheTotalBytes <= 0 {
		return 0
	}
	n := int64(len(c.Mounts))
	if n == 0 {
		return c.CacheTotalBytes
	}
	return c.CacheTotalBytes / n
}

// SlowBytes 是访问日志的慢阈值：带宽 × 2s（默认 400KB）。
// 命中对象超过它才多打一行 REQ，否则一行写完。
func (c *Config) SlowBytes() int64 { return 2 * c.Bandwidth }

// parseProxy 解析 PIPEVINE_PROXY，空值表示直连（返回 nil）。
// 只接受 http / https：socks5 需要额外拨号器，未接入。
func parseProxy(s string) (*url.URL, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return nil, nil
	}
	if !strings.Contains(raw, "://") {
		return nil, fmt.Errorf("PIPEVINE_PROXY %q 缺少 scheme（写 http://127.0.0.1:7897）", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("PIPEVINE_PROXY %q 无法解析: %w", raw, err)
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return nil, fmt.Errorf("PIPEVINE_PROXY %q 只支持 http / https 代理（socks5 未接入）", raw)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("PIPEVINE_PROXY %q 缺少主机（写 http://127.0.0.1:7897）", raw)
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("PIPEVINE_PROXY %q 只能是 scheme://[user:pass@]host:port，不能带路径、查询串或片段", raw)
	}
	return u, nil
}

// parseBandwidth 解析 PIPEVINE_BANDWIDTH，接受 200KB / 512KB / 2MB，KB/MB 按 1024 进制。
// 空值返回 0（表示不覆盖默认值）。
func parseBandwidth(s string) (int64, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return 0, nil
	}

	v := strings.ToUpper(strings.ReplaceAll(raw, " ", ""))
	mult := int64(1)
	switch {
	case strings.HasSuffix(v, "KB"):
		mult, v = 1<<10, strings.TrimSuffix(v, "KB")
	case strings.HasSuffix(v, "MB"):
		mult, v = 1<<20, strings.TrimSuffix(v, "MB")
	case strings.HasSuffix(v, "GB"):
		mult, v = 1<<30, strings.TrimSuffix(v, "GB")
	case strings.HasSuffix(v, "B"):
		v = strings.TrimSuffix(v, "B")
	default:
		return 0, fmt.Errorf("PIPEVINE_BANDWIDTH %q 缺少单位（写 200KB / 512KB / 2MB）", raw)
	}

	n, err := strconv.ParseFloat(v, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("PIPEVINE_BANDWIDTH %q 无法解析（写 200KB / 512KB / 2MB）", raw)
	}
	return int64(n * float64(mult)), nil
}
