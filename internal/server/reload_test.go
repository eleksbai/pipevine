package server

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/eleksbai/pipevine/internal/config"
)

const oneMount = `{"mounts":[{"protocol":"pip","mount":"/pip/good/","upstreams":[{"name":"a","url":"https://a.example/"}]}]}`

const twoMounts = `{"mounts":[
	{"protocol":"pip","mount":"/pip/good/","upstreams":[{"name":"a","url":"https://a.example/"}]},
	{"protocol":"apt","mount":"/apt/good/","upstreams":[{"name":"b","url":"http://b.example/"}]}
]}`

const badRoutes = `{"mounts":[{"protocol":"npm","mount":"/npm/","upstreams":[{"name":"a","url":"https://a.example/"}]}]}`

func newTestServer(t *testing.T, raw string) *Server {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "routes.json")
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.CacheDir = filepath.Join(dir, "cache")
	cfg.RoutesPath = path
	cfg.RoutesRaw = []byte(raw)

	mounts, err := config.ParseRoutes(path, []byte(raw))
	if err != nil {
		t.Fatalf("fixture routes rejected: %v", err)
	}
	cfg.FillMountDefaults(mounts)

	s, err := New(&cfg, mounts, slog.New(slog.NewTextHandler(io.Discard, nil)))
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

	if err := s.reload([]byte(badRoutes)); err == nil {
		t.Fatal("invalid routes accepted")
	}
	if got := len(s.Mounts()); got != 1 {
		t.Errorf("mounts = %d after rejection, want the old table still serving", got)
	}

	st := s.RoutesState()
	if st.LastError == "" {
		t.Error("rejection not recorded in status")
	}
	if st.Dumps != 1 {
		t.Errorf("dumps = %d, want 1", st.Dumps)
	}

	dumped, err := os.ReadFile("routes.inuse.json")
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
	st = s.RoutesState()
	if st.LastError != "" {
		t.Errorf("last_error = %q after the file reverted to the in-use config, want cleared", st.LastError)
	}
	if got := st.Dumps; got != 1 {
		t.Errorf("dumps = %d after a no-op reload, want still 1", got)
	}
}

func TestReloadAppliesNewRoutes(t *testing.T) {
	s := newTestServer(t, oneMount)
	t.Chdir(t.TempDir())

	if err := s.reload([]byte(badRoutes)); err == nil {
		t.Fatal("invalid routes accepted")
	}
	if err := s.reload([]byte(twoMounts)); err != nil {
		t.Fatalf("valid routes rejected: %v", err)
	}

	if got := len(s.Mounts()); got != 2 {
		t.Errorf("mounts = %d, want 2", got)
	}
	st := s.RoutesState()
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

// 内容没变不能重建路由表：重建的代价是真打盘的（pip 注册表全量 ReadDir + 新 Transport）。
func TestReloadSkipsUnchangedContent(t *testing.T) {
	s := newTestServer(t, oneMount)
	t.Chdir(t.TempDir())

	before := s.Mounts()[0].Alias
	if err := s.reload([]byte(oneMount)); err != nil {
		t.Fatal(err)
	}
	if after := s.Mounts()[0].Alias; after != before {
		t.Error("unchanged routes rebuilt the alias, i.e. the route table")
	}
}
