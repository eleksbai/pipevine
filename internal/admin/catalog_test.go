package admin

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/eleksbai/pipevine/internal/cache"
	"github.com/eleksbai/pipevine/internal/config"
	"github.com/eleksbai/pipevine/internal/stats"
)

type fakeSource struct {
	mounts  []Mount
	dir     string
	doc     ConfigDoc  // ReadConfig 的答案：当前生效那份
	factory ConfigDoc  // ReadFactoryConfig 的答案：出厂那份
	save    ConfigSave // SaveConfig 的成功结果
	saveErr error      // SaveConfig 的失败结果
}

func (f fakeSource) Info() Info {
	return Info{Listen: ":0", CacheDir: f.dir, StartedAt: time.Now()}
}

func (f fakeSource) Mounts() []Mount                       { return f.mounts }
func (f fakeSource) Tracker() *stats.Tracker               { return nil }
func (f fakeSource) ReloadConfig() error                   { return nil }
func (f fakeSource) Log() *slog.Logger                     { return slog.New(slog.DiscardHandler) }
func (f fakeSource) ReadConfig() (ConfigDoc, error)        { return f.doc, nil }
func (f fakeSource) ReadFactoryConfig() (ConfigDoc, error) { return f.factory, nil }
func (f fakeSource) SaveConfig(raw []byte) (ConfigSave, error) {
	return f.save, f.saveErr
}

// TestCatalogTruncatesNewest 校验 catalog 的两条口径：列表按最近访问降序截断到
// catalogLimit，而计数始终是全量——否则页面上的「包总数」会随截断一起变小。
func TestCatalogTruncatesNewest(t *testing.T) {
	root := t.TempDir()
	store, err := cache.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	alias, err := store.Alias(config.ProtocolPip, "pypi", 0)
	if err != nil {
		t.Fatal(err)
	}

	// 同一包名的 catalogLimit+200 个版本：mtime 依次变新，最新的是最后一个。
	total := catalogLimit + 200
	base := time.Now().Add(-time.Duration(total) * time.Minute).Truncate(time.Second)
	for i := 0; i < total; i++ {
		key := "six-1." + strconv.Itoa(i) + "-py3-none-any.whl"
		p := filepath.Join(alias.Dir(), key)
		if err := os.WriteFile(p, []byte(key), 0o644); err != nil {
			t.Fatal(err)
		}
		mod := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}

	// 重新打开才会走启动扫描：同一个 Store 里的别名是缓存的。
	again, err := cache.Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	scanned, err := again.Alias(config.ProtocolPip, "pypi", 0)
	if err != nil {
		t.Fatal(err)
	}

	h := New(fakeSource{
		dir:    root,
		mounts: []Mount{{Path: "/pip/pypi/", Protocol: config.ProtocolPip, Alias: scanned}},
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/api/catalog?mount=/pip/pypi/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，body = %s", rec.Code, rec.Body.String())
	}

	var resp CatalogResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Mounts) != 1 {
		t.Fatalf("挂载点数 = %d，期望 1", len(resp.Mounts))
	}
	m := resp.Mounts[0]
	if len(m.Objects) != catalogLimit {
		t.Errorf("objects = %d 条，期望截断到 %d", len(m.Objects), catalogLimit)
	}
	if m.ObjectCount != int64(total) {
		t.Errorf("object_count = %d，期望全量 %d", m.ObjectCount, total)
	}
	if m.PackageCount != 1 {
		t.Errorf("package_count = %d，期望按包名去重后为 1", m.PackageCount)
	}
	var wantBytes int64
	for i := 0; i < total; i++ {
		wantBytes += int64(len("six-1." + strconv.Itoa(i) + "-py3-none-any.whl"))
	}
	if m.TotalBytes != wantBytes {
		t.Errorf("total_bytes = %d，期望全量 %d", m.TotalBytes, wantBytes)
	}
	if first := m.Objects[0]; first.Version != "1."+strconv.Itoa(total-1) {
		t.Errorf("首条版本 = %s，期望最近访问的 1.%s", first.Version, strconv.Itoa(total-1))
	}
	for i := 1; i < len(m.Objects); i++ {
		if m.Objects[i-1].LastAccess.Before(m.Objects[i].LastAccess) {
			t.Fatalf("第 %d 条比上一条更早，排序不是 last_access 降序", i)
		}
	}
}
