package server

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/eleksbai/pipevine/internal/config"
)

const oneMount = `{"routes":{"mounts":[{"protocol":"pip","mount":"/pip/good/","upstreams":[{"name":"a","url":"https://a.example/"}]}]}}`

const oneMountProxy = `{"routes":{"mounts":[{"protocol":"pip","mount":"/pip/good/","upstreams":[{"name":"a","url":"https://a.example/"}]}]},"proxy":"http://127.0.0.1:7897"}`

const twoMounts = `{"routes":{"mounts":[
	{"protocol":"pip","mount":"/pip/good/","upstreams":[{"name":"a","url":"https://a.example/"}]},
	{"protocol":"apt","mount":"/apt/good/","upstreams":[{"name":"b","url":"http://b.example/"}]}
]}}`

const badConfig = `{"routes":{"mounts":[{"protocol":"npm","mount":"/npm/","upstreams":[{"name":"a","url":"https://a.example/"}]}]}}`

func newTestServer(t *testing.T, raw string) *Server {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.CacheDir = filepath.Join(dir, "cache")
	cfg.ConfigPath = path
	cfg.ConfigRaw = []byte(raw)

	f, err := config.ParseFile(path, []byte(raw))
	if err != nil {
		t.Fatalf("fixture config rejected: %v", err)
	}
	cfg.FillMountDefaults(f.Mounts)

	s, err := New(&cfg, f, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

// 校验失败必须「保留旧表 + 留下可直接对照的当前生效配置」，两件事一起成立才有意义。
func TestReloadRejectsAndDumpsInUse(t *testing.T) {
	s := newTestServer(t, oneMount)
	// dumpInUse 落在进程当前目录，测试里换到临时目录，别把证据写进仓库。
	t.Chdir(t.TempDir())

	if err := s.reload([]byte(badConfig)); err == nil {
		t.Fatal("invalid config accepted")
	}
	if got := len(s.Mounts()); got != 1 {
		t.Errorf("mounts = %d after rejection, want the old table still serving", got)
	}

	st := s.ConfigState()
	if st.LastError == "" {
		t.Error("rejection not recorded in status")
	}
	if st.Dumps != 1 {
		t.Errorf("dumps = %d, want 1", st.Dumps)
	}
	// 被拒绝那份的代理不进状态：展示的必须是正在生效的那份。
	if st.Proxy != "direct (HTTP_PROXY / HTTPS_PROXY are not read)" {
		t.Errorf("proxy = %q after rejection, want the in-use value", st.Proxy)
	}

	dumped, err := os.ReadFile("config.inuse.json")
	if err != nil {
		t.Fatalf("in-use dump: %v", err)
	}
	if string(dumped) != oneMount {
		t.Errorf("dumped bytes are not the config in use:\n%s", dumped)
	}

	// 磁盘内容退回生效那份：没有新东西要应用，也就不该再吐第二份证据。
	if err := s.reload([]byte(oneMount)); err != nil {
		t.Errorf("reload of the in-use content: %v", err)
	}
	st = s.ConfigState()
	if st.LastError != "" {
		t.Errorf("last_error = %q after the file reverted to the in-use config, want cleared", st.LastError)
	}
	if got := st.Dumps; got != 1 {
		t.Errorf("dumps = %d after a no-op reload, want still 1", got)
	}
}

func TestReloadAppliesNewConfig(t *testing.T) {
	s := newTestServer(t, oneMount)
	t.Chdir(t.TempDir())

	if err := s.reload([]byte(badConfig)); err == nil {
		t.Fatal("invalid config accepted")
	}
	if err := s.reload([]byte(twoMounts)); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	if got := len(s.Mounts()); got != 2 {
		t.Errorf("mounts = %d, want 2", got)
	}
	st := s.ConfigState()
	if st.LastError != "" {
		t.Errorf("last_error = %q after a successful apply, want cleared", st.LastError)
	}
	if len(st.SHA256) != 64 {
		t.Errorf("sha256 = %q, want the digest of the applied file", st.SHA256)
	}
	if st.LoadedAt.IsZero() {
		t.Error("loaded_at not set")
	}
	// 成功那份就是监控页上「当前生效配置」的来源，失败证据仍留在状态里。
	if st.Dumps != 1 {
		t.Errorf("dumps = %d, want the earlier failure still counted", st.Dumps)
	}
}

// 只动 proxy 也必须生效：它是配置项而不是运行参数，保存即换回源路径。
// 不断言 Transport 真用了新代理——那要给 Pool 加只读取口，属于为可测性重构。
func TestReloadAppliesProxyOnlyChange(t *testing.T) {
	s := newTestServer(t, oneMount)
	t.Chdir(t.TempDir())

	before := s.Mounts()[0].Alias
	if err := s.reload([]byte(oneMountProxy)); err != nil {
		t.Fatalf("proxy-only change rejected: %v", err)
	}

	if got := s.ConfigState().Proxy; got != "http://127.0.0.1:7897" {
		t.Errorf("proxy = %q, want the newly applied one", got)
	}
	// 路由表重建了，缓存区仍是同一个（内存清单与命中统计不因此清零）。
	if after := s.Mounts()[0].Alias; after != before {
		t.Error("alias replaced, i.e. the in-memory manifest was lost")
	}
}

// 内容没变不能重建路由表：重建的代价是真打盘的（pip 注册表全量 ReadDir + 新 Transport）。
func TestReloadSkipsUnchangedContent(t *testing.T) {
	s := newTestServer(t, oneMount)
	t.Chdir(t.TempDir())

	before := s.Mounts()[0].Alias
	if err := s.reload([]byte(oneMount)); err != nil {
		t.Fatal(err)
	}
	if after := s.Mounts()[0].Alias; after != before {
		t.Error("unchanged config rebuilt the alias, i.e. the route table")
	}
}
