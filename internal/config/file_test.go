package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 一份合法配置被解析成什么：派生分区名、补尾斜杠、继承与忽略未知键，外加 proxy 板块。
func TestParseFile(t *testing.T) {
	t.Run("valid routes and proxy", func(t *testing.T) {
		raw := []byte(`{"routes":{"mounts":[{"protocol":"pip","mount":"/pip/pypi/",
			"upstreams":[{"name":"tuna","url":"https://a.example/simple"},{"name":"org","url":"https://b.example/simple/"}],
			"index_ttl":"90s","some_future_key":true}]},"proxy":"http://user:pass@127.0.0.1:7897"}`)

		f, err := ParseFile("config.json", raw)
		if err != nil {
			t.Fatalf("ParseFile: %v", err)
		}
		if len(f.Mounts) != 1 {
			t.Fatalf("mounts = %d, want 1", len(f.Mounts))
		}
		m := f.Mounts[0]
		// ID 由 mount 去掉协议首段派生，config.json 里没有这个字段。
		if m.ID != "pypi" {
			t.Errorf("derived ID = %q, want pypi", m.ID)
		}
		if len(m.Bases) != 2 || m.Bases[0].Path != "/simple/" {
			t.Errorf("bases = %v, want 2 entries with a trailing slash added", m.Bases)
		}
		if m.MetadataTTL.Duration() != 90*time.Second {
			t.Errorf("index_ttl = %s, want 90s", m.MetadataTTL.Duration())
		}
		if m.StaleOnError || m.FallbackOnNotFound {
			t.Errorf("omitted booleans must stay false, got stale=%t fallback=%t", m.StaleOnError, m.FallbackOnNotFound)
		}
		if f.Proxy == nil || f.Proxy.Host != "127.0.0.1:7897" {
			t.Errorf("proxy = %v, want the parsed http proxy", f.Proxy)
		}
		// 密码不能原样进日志与接口。
		if want := "http://user:******@127.0.0.1:7897"; ProxyDisplay(f.Proxy) != want {
			t.Errorf("ProxyDisplay = %q, want %q", ProxyDisplay(f.Proxy), want)
		}
		// 省略 proxy 即直连：nil 而不是错误。
		direct, err := ParseFile("config.json", []byte(`{"routes":{"mounts":[{"protocol":"pip","mount":"/pip/a/","upstreams":[{"name":"x","url":"https://a.example/"}]}]}}`))
		if err != nil || direct.Proxy != nil {
			t.Errorf("omitted proxy = %v, %v; want direct (nil, nil)", direct, err)
		}
		// 忽略未知键是写进 docs/routing.md 的契约：上面带 some_future_key 却没报错即是断言。
	})

	t.Run("derived partition", func(t *testing.T) {
		if got := DeriveID("pip", "/pip/mirror/pypi/"); got != "mirror/pypi" {
			t.Errorf("DeriveID = %q, want mirror/pypi", got)
		}
		// 首段不是协议名时保留整串，避免撞进协议分区。
		if got := DeriveID("pip", "/mirror/pypi/"); got != "mirror/pypi" {
			t.Errorf("DeriveID without protocol prefix = %q, want mirror/pypi", got)
		}
	})

	// 跨板块的错误必须一起报完：不因 routes 先错就跳过 proxy，也不反过来。
	t.Run("both sections wrong at once", func(t *testing.T) {
		_, err := ParseFile("config.json", []byte(`{"routes":{"mounts":[]},"proxy":"socks5://127.0.0.1:7897"}`))
		if err == nil {
			t.Fatal("invalid config accepted")
		}
		text := err.Error()
		if !strings.Contains(text, "routes.mounts") || !strings.Contains(text, ": proxy:") {
			t.Errorf("want one issue per section in one report:\n%s", text)
		}
	})
}

// 校验必须一次报完全部错误并带定位；任一错误即整体失败，调用方不得启动。
func TestParseFileErrors(t *testing.T) {
	t.Run("locators for every problem", func(t *testing.T) {
		raw := []byte(`{"routes":{"mounts":[
			{"protocol":"npm","mount":"/npm/","upstreams":[{"name":"a","url":"https://a.example/"}]},
			{"protocol":"pip","mount":"pip-bad","upstreams":[{"name":"a","url":"https://a.example/"}]},
			{"protocol":"pip","mount":"/pip/pypi/","upstreams":[{"name":"A BAD","url":"not-a-url"}]},
			{"protocol":"pip","mount":"/pip/pypi/","upstreams":[{"name":"ok","url":"https://b.example/"}]}
		]}}`)

		_, err := ParseFile("config.json", raw)
		if err == nil {
			t.Fatal("invalid config accepted")
		}
		text := err.Error()
		for _, want := range []string{
			"routes.mounts[0].protocol",
			"routes.mounts[1].mount",
			"routes.mounts[2].upstreams[0].name",
			"routes.mounts[2].upstreams[0].url",
			"routes.mounts[3].mount",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("report missing locator %s:\n%s", want, text)
			}
		}
		if n := strings.Count(text, "routes.mounts["); n < 5 {
			t.Errorf("report lists %d located issues, want all at once:\n%s", n, text)
		}
	})

	t.Run("shapes that cannot serve", func(t *testing.T) {
		cases := map[string]string{
			"no mount at all":       `{"routes":{"mounts":[]}}`,
			"no routes section":     `{}`,
			"no upstream":           `{"routes":{"mounts":[{"protocol":"apt","mount":"/apt/u/","upstreams":[]}]}}`,
			"two mounts one bucket": `{"routes":{"mounts":[{"protocol":"pip","mount":"/pip/a/","upstreams":[{"name":"x","url":"https://a.example/"}]},{"protocol":"pip","mount":"/pip/a/","upstreams":[{"name":"y","url":"https://b.example/"}]}]}}`,
			"file scheme upstream":  `{"routes":{"mounts":[{"protocol":"pip","mount":"/pip/a/","upstreams":[{"name":"x","url":"file:///tmp/mirror"}]}]}}`,
			"zero index_ttl":        `{"routes":{"mounts":[{"protocol":"pip","mount":"/pip/a/","upstreams":[{"name":"x","url":"https://a.example/"}],"index_ttl":"0s"}]}}`,
			"negative quota":        `{"routes":{"mounts":[{"protocol":"pip","mount":"/pip/a/","upstreams":[{"name":"x","url":"https://a.example/"}],"quota_bytes":-1}]}}`,
			// 写了空值不是「省略」：省略用不到 proxy 键，写了就得是个能用的地址。
			"empty proxy": `{"routes":{"mounts":[{"protocol":"pip","mount":"/pip/a/","upstreams":[{"name":"x","url":"https://a.example/"}]}]},"proxy":""}`,
		}
		for name, body := range cases {
			if _, err := ParseFile(filepath.Join("testdata", "config.json"), []byte(body)); err == nil {
				t.Errorf("%s: accepted, want rejected", name)
			}
		}
	})
}
