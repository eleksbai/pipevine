package config

import (
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"
)

// allEnvs 是本包会读到的全部变量名。清场用：开发机 shell 里恰好导出过 PIPEVINE_* 时，
// 不清就会串味。
var allEnvs = []string{
	EnvListen, EnvCacheDir, EnvCacheTotalBytes, EnvMetadataTTL, EnvFallbackCooldown,
	EnvUpstreamHeaderTimeout, EnvUpstreamIdleTimeout, EnvLogLevel, EnvRoutes, EnvBandwidth, EnvProxy,
}

// clearEnv 让测试从「一个变量都没设」开始，结束后恢复原值。
func clearEnv(t *testing.T) {
	t.Helper()
	for _, name := range allEnvs {
		t.Setenv(name, os.Getenv(name))
		os.Unsetenv(name)
	}
}

func load(t *testing.T, ov Overrides) (*Config, *Issues) {
	t.Helper()
	cfg := Default()
	errs := &Issues{Source: "env"}
	loadRuntime(ov, &cfg, errs)
	return &cfg, errs
}

// 运行参数层的三条契约：默认值出处唯一、flag > env > 默认、非法值一次报完。
func TestRuntime(t *testing.T) {
	t.Run("flag beats env beats default", func(t *testing.T) {
		clearEnv(t)
		t.Setenv(EnvListen, ":7000")
		t.Setenv(EnvMetadataTTL, "90s")
		t.Setenv(EnvLogLevel, "warn")

		cfg, errs := load(t, Overrides{Listen: ":8000"})
		if errs.Len() != 0 {
			t.Fatalf("unexpected issues: %v", errs.Err())
		}
		if cfg.Listen != ":8000" {
			t.Errorf("listen = %s, want the flag value :8000", cfg.Listen)
		}
		if cfg.MetadataTTL.Duration() != 90*time.Second {
			t.Errorf("metadata_ttl = %s, want 90s from env", cfg.MetadataTTL.Duration())
		}
		if cfg.LogLevel != slog.LevelWarn {
			t.Errorf("log level = %v, want warn from env", cfg.LogLevel)
		}
		if cfg.FallbackCooldown.Duration() != 30*time.Second {
			t.Errorf("fallback_cooldown = %s, want the untouched default 30s", cfg.FallbackCooldown.Duration())
		}
		if cfg.UpstreamProxy != nil {
			t.Errorf("upstream proxy = %v, want nil (direct) when PIPEVINE_PROXY is unset", cfg.UpstreamProxy)
		}
	})

	// 显式给了非法值不能静默回落成默认（AGENTS.md「二、不做兜底」）。
	t.Run("every bad value reported at once", func(t *testing.T) {
		clearEnv(t)
		t.Setenv(EnvMetadataTTL, "soon")
		t.Setenv(EnvLogLevel, "verbose")
		t.Setenv(EnvProxy, "socks5://127.0.0.1:7897")
		t.Setenv(EnvListen, "   ")

		cfg, errs := load(t, Overrides{})
		if errs.Len() != 4 {
			t.Fatalf("issues = %d, want 4 together:\n%v", errs.Len(), errs.Err())
		}
		if cfg.Listen != ":6181" {
			t.Errorf("listen = %s, want the default left intact on error", cfg.Listen)
		}
		text := errs.Err().Error()
		for _, want := range []string{EnvMetadataTTL, EnvLogLevel, EnvProxy, EnvListen} {
			if !strings.Contains(text, want) {
				t.Errorf("report missing the locator %s:\n%s", want, text)
			}
		}
	})
}

// 时长 / 体积 / 代理 / 配额各自的判定分支。
func TestParsers(t *testing.T) {
	t.Run("duration grammar", func(t *testing.T) {
		if d, err := parseDurationValue("300"); err != nil || d.Duration() != 5*time.Minute {
			t.Errorf(`parseDurationValue("300") = %v, %v; want 5m0s, nil`, d.Duration(), err)
		}
		if _, err := parseDurationValue(""); err == nil {
			t.Error("empty duration accepted")
		}
	})

	t.Run("size unit contract", func(t *testing.T) {
		if n, err := parseSize("2MB", false); err != nil || n != 2<<20 {
			t.Errorf(`parseSize("2MB") = %d, %v; want %d, nil`, n, err, 2<<20)
		}
		// 带宽保留「必须带单位」：200 说不清是字节还是 KB，直接决定访问日志行数。
		if _, err := parseSize("200", true); err == nil {
			t.Error("bare number accepted for bandwidth, want the unit required")
		}
	})

	t.Run("proxy grammar", func(t *testing.T) {
		if u, err := parseProxy(""); err != nil || u != nil {
			t.Errorf(`parseProxy("") = %v, %v; want direct (nil, nil)`, u, err)
		}
		if _, err := parseProxy("127.0.0.1:7897"); err == nil {
			t.Error("proxy without scheme accepted, want rejected")
		}
	})

	t.Run("quota precedence", func(t *testing.T) {
		cfg := Default()
		cfg.CacheTotalBytes = 900 << 20
		if got := cfg.Quota(&Mount{QuotaBytes: 5 << 20}, 3); got != 5<<20 {
			t.Errorf("explicit quota = %d, want 5 MiB (per-mount wins over the split)", got>>20)
		}
		if got := cfg.Quota(&Mount{}, 3); got != 300<<20 {
			t.Errorf("split quota = %d MiB, want 300", got>>20)
		}
		unlimited := Default()
		if got := unlimited.Quota(&Mount{}, 3); got != 0 {
			t.Errorf("quota with no cache total = %d, want 0 (no eviction)", got)
		}
	})
}
