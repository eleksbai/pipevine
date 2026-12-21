package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func write(t *testing.T, dir, rel, content string, mod time.Time) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mod, mod); err != nil {
		t.Fatal(err)
	}
	return p
}

func indexKeys(t *testing.T, alias *Alias) map[string]IndexObject {
	t.Helper()
	out := map[string]IndexObject{}
	for _, o := range alias.Index() {
		out[o.Key] = o
	}
	return out
}

// TestBuildIndex 覆盖启动扫描的口径：只收缓存对象，排除元数据旁文件与内部目录，
// 并用 mtime 垫最近访问时间，让重启后的清单仍有顺序。
func TestBuildIndex(t *testing.T) {
	root := t.TempDir()
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	store, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	alias, err := store.Alias("pip", "pypi", 0)
	if err != nil {
		t.Fatal(err)
	}
	write(t, alias.Dir(), "six-1.5.0-py3-none-any.whl", "wheel", base)
	write(t, alias.Dir(), "six-1.5.0-py3-none-any.whl"+MetaSuffix, "{}", base)
	write(t, alias.Dir(), "_maps/six.json", "map", base)
	write(t, alias.Dir(), "numpy-1.0-py3-none-any.whl", "numpy", base.Add(time.Minute))

	// 重新打开才会走扫描：同一个 Store 里的别名是缓存的。
	again, err := Open(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	rescan, err := again.Alias("pip", "pypi", 0)
	if err != nil {
		t.Fatal(err)
	}

	got := indexKeys(t, rescan)
	if len(got) != 2 {
		t.Fatalf("清单 = %d 项，期望 2 个缓存对象：%v", len(got), got)
	}
	if _, ok := got["_maps/six.json"]; ok {
		t.Error("_maps 登记表不应进清单")
	}
	o := got["six-1.5.0-py3-none-any.whl"]
	if o.Size != int64(len("wheel")) {
		t.Errorf("size = %d，期望 %d", o.Size, len("wheel"))
	}
	if !o.LastAccess.Equal(base) {
		t.Errorf("last_access = %v，期望取自 mtime %v", o.LastAccess, base)
	}
	if rescan.StructRev() != 2 {
		t.Errorf("structRev = %d，期望 2", rescan.StructRev())
	}
	if used := rescan.Used(); used != int64(len("wheel")+len("numpy")) {
		t.Errorf("used = %d，期望只算对象自身字节 %d", used, len("wheel")+len("numpy"))
	}
}

// TestIndexTracksCommitTouchDelete 覆盖清单的增量维护：落盘加项、命中只在内存累加、
// 删除减项，且结构版本号随增删变化（监控后台据此决定是否重算计数）。
func TestIndexTracksCommitTouchDelete(t *testing.T) {
	store, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	alias, err := store.Alias("pip", "pypi", 0)
	if err != nil {
		t.Fatal(err)
	}
	startRev := alias.StructRev()

	tmp := write(t, alias.Dir(), "_tmp/dl-1", "wheel", time.Now())
	if err := alias.Commit("six-1.5.0-py3-none-any.whl", tmp, &Meta{Size: int64(len("wheel"))}); err != nil {
		t.Fatal(err)
	}
	if got := indexKeys(t, alias); len(got) != 1 {
		t.Fatalf("Commit 后清单 = %v，期望 1 项", got)
	}
	if alias.StructRev() == startRev {
		t.Error("Commit 新增条目后结构版本号未变化")
	}

	// 清单外的对象被命中时补建条目，命中数与最近访问只进内存。
	write(t, alias.Dir(), "manual-1.0-py3-none-any.whl", "manual", time.Now())
	alias.Touch("manual-1.0-py3-none-any.whl", &Meta{Size: int64(len("manual"))})
	alias.Touch("manual-1.0-py3-none-any.whl", nil)
	afterTouch := indexKeys(t, alias)
	o, ok := afterTouch["manual-1.0-py3-none-any.whl"]
	if !ok {
		t.Fatalf("Touch 未补建清单条目：%v", afterTouch)
	}
	if o.Hits != 2 {
		t.Errorf("hits = %d，期望 2", o.Hits)
	}
	if o.LastAccess.IsZero() {
		t.Error("touch 后 last_access 仍为空")
	}
	revAfterTouch := alias.StructRev()
	alias.Touch("manual-1.0-py3-none-any.whl", nil)
	if alias.StructRev() != revAfterTouch {
		t.Error("只增加命中数不应改变结构版本号")
	}
	if _, err := os.Stat(alias.Dir() + "/manual-1.0-py3-none-any.whl" + MetaSuffix); !os.IsNotExist(err) {
		t.Errorf("命中不应写 .pvmeta，却发现该文件（err = %v）", err)
	}

	alias.Delete("six-1.5.0-py3-none-any.whl")
	if got := indexKeys(t, alias); len(got) != 1 {
		t.Fatalf("Delete 后清单 = %v，期望只剩手工对象 1 项", got)
	}
	if alias.StructRev() == revAfterTouch {
		t.Error("Delete 移除条目后结构版本号未变化")
	}
}

// TestOpenWithoutMeta 覆盖旁文件缺失：磁盘上有对象却没有 `.pvmeta`（写元数据时
// 失败、掉电、手工投放）时，Open 必须给出一份按文件本身填的元数据而不是 nil，
// 否则调用方读 Upstream / Size 直接 panic，这个键的每次命中都会炸。
func TestOpenWithoutMeta(t *testing.T) {
	store, err := Open(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	alias, err := store.Alias("apt", "fake", 0)
	if err != nil {
		t.Fatal(err)
	}
	write(t, alias.Dir(), "pool/pkg_1.0_amd64.deb", "deb-bytes", time.Now())

	f, meta, err := alias.Open("pool/pkg_1.0_amd64.deb")
	if err != nil {
		t.Fatal(err)
	}
	if f == nil || meta == nil {
		t.Fatalf("f = %v, meta = %v，期望两者都非空", f, meta)
	}
	defer f.Close()
	if meta.Size != int64(len("deb-bytes")) {
		t.Errorf("size = %d，期望按文件真实长度 %d", meta.Size, len("deb-bytes"))
	}
	if meta.Upstream != "" {
		t.Errorf("来源无从推定时不应编造 upstream，得到 %q", meta.Upstream)
	}
	if !meta.Mutable {
		t.Error("缺元数据时应当成可变对象，让新鲜度复核有机会补上真实来源")
	}
}
