package config

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 一份合法路由文件被解析成什么：派生分区名、补尾斜杠、继承与忽略未知键。
func TestParseRoutes(t *testing.T) {
	t.Run("valid mount", func(t *testing.T) {
		raw := []byte(`{"mounts":[{"protocol":"pip","mount":"/pip/pypi/",
			"upstreams":[{"name":"tuna","url":"https://a.example/simple"},{"name":"org","url":"https://b.example/simple/"}],
			"index_ttl":"90s","some_future_key":true}]}`)

		mounts, err := ParseRoutes("routes.json", raw)
		if err != nil {
			t.Fatalf("ParseRoutes: %v", err)
		}
		if len(mounts) != 1 {
			t.Fatalf("mounts = %d, want 1", len(mounts))
		}
		m := mounts[0]
		// ID 由 mount 去掉协议首段派生，routes.json 里没有这个字段。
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
}

// 校验必须一次报完全部错误并带定位；任一错误即整体失败，调用方不得启动。
func TestParseRoutesErrors(t *testing.T) {
	t.Run("locators for every problem", func(t *testing.T) {
		raw := []byte(`{"mounts":[
			{"protocol":"npm","mount":"/npm/","upstreams":[{"name":"a","url":"https://a.example/"}]},
			{"protocol":"pip","mount":"pip-bad","upstreams":[{"name":"a","url":"https://a.example/"}]},
			{"protocol":"pip","mount":"/pip/pypi/","upstreams":[{"name":"A BAD","url":"not-a-url"}]},
			{"protocol":"pip","mount":"/pip/pypi/","upstreams":[{"name":"ok","url":"https://b.example/"}]}
		]}`)

		_, err := ParseRoutes("routes.json", raw)
		if err == nil {
			t.Fatal("invalid routes accepted")
		}
		text := err.Error()
		for _, want := range []string{
			"mounts[0].protocol",
			"mounts[1].mount",
			"mounts[2].upstreams[0].name",
			"mounts[2].upstreams[0].url",
			"mounts[3].mount",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("report missing locator %s:\n%s", want, text)
			}
		}
		if n := strings.Count(text, "mounts["); n < 5 {
			t.Errorf("report lists %d located issues, want all at once:\n%s", n, text)
		}
	})

	t.Run("shapes that cannot serve", func(t *testing.T) {
		cases := map[string]string{
			"no mount at all":       `{"mounts":[]}`,
			"no upstream":           `{"mounts":[{"protocol":"apt","mount":"/apt/u/","upstreams":[]}]}`,
			"two mounts one bucket": `{"mounts":[{"protocol":"pip","mount":"/pip/a/","upstreams":[{"name":"x","url":"https://a.example/"}]},{"protocol":"pip","mount":"/pip/a/","upstreams":[{"name":"y","url":"https://b.example/"}]}]}`,
			"file scheme upstream":  `{"mounts":[{"protocol":"pip","mount":"/pip/a/","upstreams":[{"name":"x","url":"file:///tmp/mirror"}]}]}`,
			"zero index_ttl":        `{"mounts":[{"protocol":"pip","mount":"/pip/a/","upstreams":[{"name":"x","url":"https://a.example/"}],"index_ttl":"0s"}]}`,
			"negative quota":        `{"mounts":[{"protocol":"pip","mount":"/pip/a/","upstreams":[{"name":"x","url":"https://a.example/"}],"quota_bytes":-1}]}`,
		}
		for name, body := range cases {
			if _, err := ParseRoutes(filepath.Join("testdata", "routes.json"), []byte(body)); err == nil {
				t.Errorf("%s: accepted, want rejected", name)
			}
		}
	})
}
