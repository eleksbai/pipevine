package config

import (
	"os"
	"path/filepath"
	"testing"
)

// 轮询器的全部判据：只交付「完整且新」的内容，故障不刷屏。
// 数据面必须不受轮询状态影响，这三条就是它的定义。
// 一律直接调 check()，不用真实时钟：两个周期才交付是逻辑，等多久是 RoutesPoll 的事。
func TestPoller(t *testing.T) {
	t.Run("delivers stable content once", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "routes.json")
		if err := os.WriteFile(path, []byte("v1"), 0o644); err != nil {
			t.Fatal(err)
		}

		var seen []string
		p := &Poller{Path: path, OnContent: func(raw []byte) { seen = append(seen, string(raw)) }}

		p.check()
		p.check()
		p.check() // 之后每个周期都会读到同一份内容，不该再交付
		if len(seen) != 1 || seen[0] != "v1" {
			t.Fatalf("delivered %q, want exactly one delivery of v1", seen)
		}

		if err := os.WriteFile(path, []byte("v2"), 0o644); err != nil {
			t.Fatal(err)
		}
		p.check()
		p.check()
		if len(seen) != 2 || seen[1] != "v2" {
			t.Errorf("after rewrite delivered %q, want a second delivery of v2", seen)
		}
	})

	// 半写入保护：第一轮看到残缺，第二轮看到完整——两次不一致就不交付，直到内容稳定。
	t.Run("never delivers a partial write", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "routes.json")
		partial, final := `{"mounts":`, `{"mounts":[{"protocol":"pip"}]}`
		if err := os.WriteFile(path, []byte(partial), 0o644); err != nil {
			t.Fatal(err)
		}

		var seen []string
		p := &Poller{Path: path, OnContent: func(raw []byte) { seen = append(seen, string(raw)) }}
		p.check() // 看到残缺
		if err := os.WriteFile(path, []byte(final), 0o644); err != nil {
			t.Fatal(err)
		}
		p.check() // 看到完整，但与上一轮不同：仍未写完，不交付
		for _, s := range seen {
			if s == partial {
				t.Fatalf("delivered a truncated read: %q", s)
			}
		}
		if len(seen) != 0 {
			t.Fatalf("delivered %q before the content settled", seen)
		}

		p.check() // 连续两轮一致：这一份才算完整
		if len(seen) != 1 || seen[0] != final {
			t.Errorf("delivered %q, want exactly one delivery of the complete file", seen)
		}
	})

	// 文件被删只是「没有新配置可加载」：不交付、故障只报一次，不每轮刷屏。
	t.Run("missing file reports once", func(t *testing.T) {
		p := &Poller{Path: filepath.Join(t.TempDir(), "gone.json")}
		problems, delivered := 0, 0
		p.OnProblem = func(error) { problems++ }
		p.OnContent = func([]byte) { delivered++ }

		p.check()
		p.check()

		if delivered != 0 {
			t.Errorf("delivered %d times, want 0 for a missing file", delivered)
		}
		if problems != 1 {
			t.Errorf("reported %d problems, want 1 (not one per poll)", problems)
		}
	})
}
