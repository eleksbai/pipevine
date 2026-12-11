// 运行参数层：全部来自环境变量，启动即冻结，进程生命周期内不可变。
//
// 优先级 flag > 环境变量 > Default()。默认值只在 Default() 写一次，这里不重复字面量；
// 显式给了值但非法一律记错误，不静默回落到默认（AGENTS.md「二、不做兜底」）——
// 用 LookupEnv 区分「没设（用默认）」与「设成空值（是错误）」。
package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// 环境变量名一表两用：读哪个变量、报错时指哪个定位名。
const (
	EnvListen                = "PIPEVINE_LISTEN"
	EnvCacheDir              = "PIPEVINE_CACHE_DIR"
	EnvCacheTotalBytes       = "PIPEVINE_CACHE_TOTAL_BYTES"
	EnvMetadataTTL           = "PIPEVINE_METADATA_TTL"
	EnvFallbackCooldown      = "PIPEVINE_FALLBACK_COOLDOWN"
	EnvUpstreamHeaderTimeout = "PIPEVINE_UPSTREAM_HEADER_TIMEOUT"
	EnvUpstreamIdleTimeout   = "PIPEVINE_UPSTREAM_IDLE_TIMEOUT"
	EnvLogLevel              = "PIPEVINE_LOG_LEVEL"
	EnvRoutes                = "PIPEVINE_ROUTES"
	EnvBandwidth             = "PIPEVINE_BANDWIDTH"
	EnvProxy                 = "PIPEVINE_PROXY"
)

// Overrides 是命令行 flag 提供的一次性覆盖，空串表示没给。
type Overrides struct {
	Listen   string
	CacheDir string
	Routes   string
	LogLevel string
}

// setting 是一个配置项的生效值、是否被显式提供，以及报错定位名。
type setting struct {
	value   string
	ptr     string // 报错定位：flag 覆盖时同时写出两个名字，便于看出是谁生效的
	present bool
}

// lookup 按 flag > 环境变量取值。present 为 false 表示两者都没给，调用方保留 Default()。
func lookup(envName, flagName, override string) setting {
	if v := strings.TrimSpace(override); v != "" {
		return setting{value: v, ptr: "-" + flagName + " / " + envName, present: true}
	}
	raw, ok := os.LookupEnv(envName)
	return setting{value: strings.TrimSpace(raw), ptr: envName, present: ok}
}

// loadRuntime 把环境变量与 flag 覆盖读进 cfg，错误全部累积进 errs（一次报完）。
func loadRuntime(ov Overrides, cfg *Config, errs *Issues) {
	if s := lookup(EnvListen, "listen", ov.Listen); s.value != "" {
		cfg.Listen = s.value
	} else if s.present {
		errs.Add(s.ptr, "must not be empty")
	}
	if s := lookup(EnvCacheDir, "cache-dir", ov.CacheDir); s.value != "" {
		cfg.CacheDir = s.value
	} else if s.present {
		errs.Add(s.ptr, "must not be empty")
	}

	for _, d := range []struct {
		s    setting
		dest *Duration
	}{
		{lookup(EnvMetadataTTL, "", ""), &cfg.MetadataTTL},
		{lookup(EnvFallbackCooldown, "", ""), &cfg.FallbackCooldown},
		{lookup(EnvUpstreamHeaderTimeout, "", ""), &cfg.UpstreamHeaderTimeout},
		{lookup(EnvUpstreamIdleTimeout, "", ""), &cfg.UpstreamIdleTimeout},
	} {
		if !d.s.present {
			continue
		}
		v, err := parseDurationValue(d.s.value)
		switch {
		case err != nil:
			errs.Add(d.s.ptr, "%s", err)
		case v <= 0:
			errs.Add(d.s.ptr, "must be greater than 0, got %q", d.s.value)
		default:
			*d.dest = v
		}
	}

	if s := lookup(EnvCacheTotalBytes, "", ""); s.present {
		n, err := parseSize(s.value, false)
		switch {
		case err != nil:
			errs.Add(s.ptr, "%s", err)
		case n < 0:
			errs.Add(s.ptr, "must not be negative (omit it or write 0 for unlimited)")
		default:
			cfg.CacheTotalBytes = n
		}
	}

	// 带宽与代理只有环境变量入口，报错定位即变量名。
	if s := lookup(EnvBandwidth, "", ""); s.present {
		n, err := parseSize(s.value, true)
		switch {
		case err != nil:
			errs.Add(s.ptr, "%s", err)
		default:
			cfg.Bandwidth = n
		}
	}
	if s := lookup(EnvProxy, "", ""); s.present {
		u, err := parseProxy(s.value)
		switch {
		case err != nil:
			errs.Add(s.ptr, "%s", err)
		default:
			cfg.UpstreamProxy = u
		}
	}

	if s := lookup(EnvLogLevel, "log-level", ov.LogLevel); s.present {
		level, err := parseLogLevel(s)
		if err != nil {
			errs.Add(s.ptr, "%s", err)
		} else {
			cfg.LogLevel = level
		}
	}
}

// parseLogLevel 解析日志级别。非法值必须报错，不能像原先那样静默当成 info。
func parseLogLevel(s setting) (slog.Level, error) {
	switch strings.ToLower(s.value) {
	case "":
		return slog.LevelInfo, nil
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("unknown log level %q (want debug / info / warn / error)", s.value)
}

// parseDurationValue 解析时长，接受 "30s" / "5m" 与裸秒数（"300"）。
// 环境变量与 routes.json 的 index_ttl 共用这一份语法。
func parseDurationValue(raw string) (Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("duration must not be empty")
	}
	if v, err := time.ParseDuration(s); err == nil {
		return Duration(v), nil
	}
	if secs, err := strconv.ParseFloat(s, 64); err == nil {
		return Duration(time.Duration(secs * float64(time.Second))), nil
	}
	return 0, fmt.Errorf("invalid duration %q (want a string like \"30s\" or a number of seconds)", raw)
}

// parseSize 解析带单位的字节数：200KB / 2MB / 1GB / 512B，KB/MB/GB 按 1024 进制；
// 允许前置负号，由调用方判定负值是否合法。
// requireUnit 为 true 时拒绝裸数字——PIPEVINE_BANDWIDTH 保留这个既有契约，
// 因为 200 到底是 200 字节还是 200KB 直接决定访问日志的行数。
func parseSize(raw string, requireUnit bool) (int64, error) {
	v := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(raw), " ", ""))
	if v == "" {
		return 0, fmt.Errorf("value must not be empty")
	}

	neg := strings.HasPrefix(v, "-")
	v = strings.TrimPrefix(v, "-")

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
	case !requireUnit:
	default:
		return 0, fmt.Errorf("invalid size %q: missing unit (write 200KB / 512KB / 2MB)", raw)
	}

	n, err := strconv.ParseFloat(v, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid size %q (want a number with an optional KB/MB/GB suffix)", raw)
	}
	if neg {
		return -int64(n * float64(mult)), nil
	}
	return int64(n * float64(mult)), nil
}

// parseProxy 解析 PIPEVINE_PROXY，空值表示直连（返回 nil）。
// 只接受 http / https：socks5 需要额外拨号器，未接入。
func parseProxy(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	if !strings.Contains(raw, "://") {
		return nil, fmt.Errorf("invalid proxy %q: missing scheme (write http://127.0.0.1:7897)", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy %q: %w", raw, err)
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q in %q (only http / https; socks5 is not wired up)", u.Scheme, raw)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("invalid proxy %q: missing host (write http://127.0.0.1:7897)", raw)
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("invalid proxy %q: want scheme://[user:pass@]host:port, no path, query or fragment", raw)
	}
	return u, nil
}
