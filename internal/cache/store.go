// Package cache 实现按挂载点（别名）分库的磁盘缓存。
//
// 目录布局：
//
//	<cache-root>/<协议>/<别名>/<缓存键>              缓存对象
//	<cache-root>/<协议>/<别名>/<缓存键>.pvmeta      对象元数据（JSON）
//	<cache-root>/<协议>/<别名>/_tmp/                下载中的临时文件
//
// 下载先写 _tmp，确认拿到完整对象后才 rename 到目标位置（原子可见）；
// 算不出完整性的响应不 rename，删掉临时文件并按失败处理。
// 崩溃留下的 _tmp 与 .pvmeta.tmp 残留由启动清理与周期回收兜底。
package cache

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MetaSuffix 是元数据旁文件的固定后缀。
const MetaSuffix = ".pvmeta"

// tempDirName 是每个别名缓存区里放下载中临时文件的目录名。
const tempDirName = "_tmp"

// mapDirName 是 pip 「文件名 → 上游 URL」登记表所在的子目录，不是可下载对象。
const mapDirName = "_maps"

// tempStaleAfter 是临时文件允许静止多久后被回收。活着的下载每写 32KiB 就推进一次
// mtime，静止超过这个时长只能是从前那次没跑完留下的（进程被 kill、掉电）。
// 它必须远大于回源空闲超时（默认 60s），否则慢速大对象会被自己删掉。
const tempStaleAfter = time.Hour

// Meta 描述一个缓存对象。
type Meta struct {
	Size         int64     `json:"size"`
	Upstream     string    `json:"upstream"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"last_modified,omitempty"`
	ContentType  string    `json:"content_type,omitempty"`
	FetchedAt    time.Time `json:"fetched_at"`
	// Mutable 为 true 表示可变对象（索引页 / Release 等），需要 TTL 复核。
	Mutable bool `json:"mutable"`
}

// Fresh 判断对象是否在 TTL 内可直接命中。
func (m *Meta) Fresh(ttl time.Duration) bool {
	if m == nil {
		return false
	}
	if !m.Mutable {
		return true
	}
	return time.Since(m.FetchedAt) < ttl
}

// Store 是缓存根目录。
type Store struct {
	root  string
	log   *slog.Logger
	mu    sync.Mutex
	alias map[string]*Alias
}

// Root 返回缓存根绝对路径。
func (s *Store) Root() string { return s.root }

// Open 打开（并初始化）缓存根目录，清理上次残留的临时文件。
func Open(root string, log *slog.Logger) (*Store, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("create cache dir %s: %w", abs, err)
	}
	s := &Store{root: abs, log: log, alias: map[string]*Alias{}}
	s.purgeTemp(abs)
	return s, nil
}

// purgeTemp 清理上次没跑完的下载残留：`_tmp/` 下的临时文件，以及对象目录里
// 半写的 `.pvmeta.tmp`（SaveMeta 也是「写临时 + rename」，被 kill 就会落下）。
func (s *Store) purgeTemp(root string) {
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if d.Name() != tempDirName {
				return nil
			}
			entries, rerr := os.ReadDir(path)
			if rerr != nil {
				return nil
			}
			for _, e := range entries {
				s.drop(filepath.Join(path, e.Name()))
			}
			return filepath.SkipDir
		}
		if strings.HasSuffix(d.Name(), MetaSuffix+".tmp") {
			s.drop(path)
		}
		return nil
	})
	if err != nil && s.log != nil {
		s.log.Warn("clean temp dir failed", "err", err)
	}
}

func (s *Store) drop(path string) {
	if rmErr := os.RemoveAll(path); rmErr == nil && s.log != nil {
		s.log.Info(fmt.Sprintf("removed leftover temp file %s", path))
	}
}

// Alias 返回（或创建）某个挂载点的存储区。
func (s *Store) Alias(proto, id string, quota int64) (*Alias, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := proto + "/" + id
	if a, ok := s.alias[key]; ok {
		return a, nil
	}

	dir := filepath.Join(s.root, proto, id)
	for _, sub := range []string{"", tempDirName} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("create cache dir %s: %w", dir, err)
		}
	}
	a := &Alias{
		id: id, proto: proto, dir: dir, quota: quota, log: s.log,
		index: map[string]*IndexObject{},
	}
	used, err := a.buildIndex()
	if err != nil {
		return nil, fmt.Errorf("cache dir scan failed %s: %w", dir, err)
	}
	a.used = used
	s.alias[key] = a
	return a, nil
}

// Alias 是一个挂载点的缓存区。
type Alias struct {
	id, proto string
	dir       string
	quota     int64
	log       *slog.Logger

	mu   sync.Mutex
	used int64

	// index 是缓存清单：启动时扫描建立基线，之后由写入、删除、淘汰与命中增量维护。
	// 监控后台读它而不是扫盘。indexMu 与 mu 从不嵌套，避免命中热路径和配额账争锁。
	indexMu   sync.Mutex
	index     map[string]*IndexObject
	structRev int64

	// metaMu 串行化 .pvmeta 的「读旧值 + 写新值」，避免元数据回写覆盖
	// 同时发生的 Commit 元数据（ETag / Size 等）。
	metaMu sync.Mutex

	trimMu   sync.Mutex
	lastTrim time.Time
	trimOnce sync.Once
}

// Dir 返回该别名的缓存目录。
func (a *Alias) Dir() string { return a.dir }

// Used 返回该别名已占用的字节数。
// 这是淘汰与配额使用的增量账，不用于监控展示；监控页请用 DirUsage。
func (a *Alias) Used() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.used
}

// DirUsage 调用 du 统计整个挂载点目录的占用，返回字节数。
// 刻意用系统的 du 而不是自己 walk：监控页要的口径与 `du -sk <dir>` 一致，
// 包含缓存对象、.pvmeta、_maps、_tmp/ 与目录项。-k 在 GNU 与 BusyBox 上都可用，
// 结果按 1024 字节换算成字节。调用方需自行控制频率。
func (a *Alias) DirUsage() (int64, error) {
	out, err := exec.Command("du", "-sk", a.dir).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return 0, fmt.Errorf("du %s: %w: %s", a.dir, err, strings.TrimSpace(string(ee.Stderr)))
		}
		return 0, fmt.Errorf("du %s: %w", a.dir, err)
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return 0, fmt.Errorf("du %s: no output", a.dir)
	}
	kb, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("du %s: parse %q: %w", a.dir, fields[0], err)
	}
	return kb * 1024, nil
}

// Quota 返回该别名的配额。
func (a *Alias) Quota() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.quota
}

// SetQuota 在热重载后更新配额；已启动的淘汰协程下一轮即按新值判断。
func (a *Alias) SetQuota(q int64) {
	a.mu.Lock()
	a.quota = q
	a.mu.Unlock()
}

// AddUsed 调整已用字节数。
// 给绕过 Commit 直接写文件的内部元数据（如 pip 的 _maps 登记表）补账。
func (a *Alias) AddUsed(delta int64) {
	if delta == 0 {
		return
	}
	a.mu.Lock()
	a.used += delta
	a.mu.Unlock()
}

// buildIndex 在创建挂载点存储区时扫描一遍目录，同时得出占用基线与缓存清单。
// 返回的 size 是对象自身字节数（不含 .pvmeta），与淘汰用的增量账同口径。
//
// _maps 是 pip 的「文件名 → 上游 URL」登记表，不是可下载对象，不进清单
// （它的字节仍计入淘汰账，见 trimLocked）。
func (a *Alias) buildIndex() (int64, error) {
	var total int64
	err := filepath.WalkDir(a.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != a.dir && (d.Name() == tempDirName || d.Name() == mapDirName) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, MetaSuffix) || strings.HasSuffix(path, MetaSuffix+".tmp") {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		key, rerr := filepath.Rel(a.dir, path)
		if rerr != nil {
			return rerr
		}
		key = filepath.ToSlash(key)
		// 重启后没有访问记录，先用 mtime 垫最近访问时间，让清单一开始就有顺序。
		e := &IndexObject{Key: key, Size: info.Size(), LastAccess: info.ModTime()}
		// 单个 .pvmeta 读不出来不影响对象本身：物理信息留空，清单仍展示该对象。
		if m, merr := a.LoadMeta(key); merr == nil && m != nil {
			e.Upstream = m.Upstream
			e.FetchedAt = m.FetchedAt
			e.Mutable = m.Mutable
		} else if merr != nil && a.log != nil {
			a.log.Warn("read object metadata failed", "key", key, "err", merr)
		}
		a.index[key] = e
		total += info.Size()
		return nil
	})
	if err != nil {
		return 0, err
	}
	a.structRev = int64(len(a.index))
	return total, nil
}

// ValidKey 校验缓存键：必须是挂载点内的相对路径。
func ValidKey(key string) error {
	if key == "" {
		return errors.New("empty cache key")
	}
	if strings.HasPrefix(key, "/") {
		return fmt.Errorf("cache key %q must not start with /", key)
	}
	if strings.Contains(key, `\`) {
		return fmt.Errorf("cache key %q contains an illegal character", key)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("cache key %q contains an illegal path segment", key)
		}
	}
	if strings.HasPrefix(key, "_tmp/") || strings.HasPrefix(key, "_tmp") {
		return fmt.Errorf("cache key %q uses a reserved prefix", key)
	}
	return nil
}

// Path 返回缓存键对应的磁盘路径。
func (a *Alias) Path(key string) (string, error) {
	if err := ValidKey(key); err != nil {
		return "", err
	}
	return filepath.Join(a.dir, filepath.FromSlash(key)), nil
}

func (a *Alias) metaPath(key string) (string, error) {
	p, err := a.Path(key)
	if err != nil {
		return "", err
	}
	return p + MetaSuffix, nil
}

// LoadMeta 读取元数据；不存在时返回 (nil, nil)。
func (a *Alias) LoadMeta(key string) (*Meta, error) {
	mp, err := a.metaPath(key)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(mp)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var m Meta
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// SaveMeta 写入元数据。
func (a *Alias) SaveMeta(key string, m *Meta) error {
	mp, err := a.metaPath(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(mp), 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := mp + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, mp)
}

// IndexObject 是缓存清单里的一项。物理信息随写入更新，
// 命中数与最近访问时间只在内存累计，重启归零。
type IndexObject struct {
	Key        string
	Size       int64
	Upstream   string
	FetchedAt  time.Time
	Mutable    bool
	Hits       int64
	LastAccess time.Time
}

// Index 返回缓存清单的副本，顺序不保证；包名与类型等展示口径由调用方翻译。
func (a *Alias) Index() []IndexObject {
	a.indexMu.Lock()
	defer a.indexMu.Unlock()
	out := make([]IndexObject, 0, len(a.index))
	for _, e := range a.index {
		out = append(out, *e)
	}
	return out
}

// StructRev 在清单增删条目时变化，供监控后台判断派生计数是否需要重算；
// 只动命中数与最近访问时间不会改变它。
func (a *Alias) StructRev() int64 {
	a.indexMu.Lock()
	defer a.indexMu.Unlock()
	return a.structRev
}

// indexPut 登记（或覆盖）一个对象的物理信息。已有条目的命中数与最近访问时间保留：
// 可变对象被 200 刷新覆盖时不应把累计命中清零。
func (a *Alias) indexPut(key string, m *Meta) {
	a.indexMu.Lock()
	defer a.indexMu.Unlock()
	e, ok := a.index[key]
	if !ok {
		e = &IndexObject{Key: key}
		a.index[key] = e
		a.structRev++
	}
	e.Size = m.Size
	e.Upstream = m.Upstream
	e.FetchedAt = m.FetchedAt
	e.Mutable = m.Mutable
}

// indexDel 移除条目：显式删除与配额淘汰都走这里。
func (a *Alias) indexDel(key string) {
	a.indexMu.Lock()
	defer a.indexMu.Unlock()
	if _, ok := a.index[key]; !ok {
		return
	}
	delete(a.index, key)
	a.structRev++
}

// Open 打开缓存对象；不存在时返回 (nil, nil, nil)。
func (a *Alias) Open(key string) (*os.File, *Meta, error) {
	p, err := a.Path(key)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.Open(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	m, err := a.LoadMeta(key)
	if err != nil || m == nil {
		// 元数据读不出来（损坏）或根没有（旁文件丢失、手工投放）：以文件本身的
		// 物理事实为准，不返回 nil——调用方要拿它读 Upstream / Size。
		// 来源与 ETag 无从推定，就空着：宁可日志里少一个源站，不要报错误的一个。
		info, statErr := f.Stat()
		if statErr != nil {
			f.Close()
			return nil, nil, statErr
		}
		m = &Meta{Size: info.Size(), FetchedAt: info.ModTime(), Mutable: true}
	}
	return f, m, nil
}

// Touch 记一次命中：只更新内存清单的命中数与最近访问时间，不碰磁盘。
// 清单里没有该键时（对象是启动后手工放进目录的）按 m 补建一条，避免清单漏项。
func (a *Alias) Touch(key string, m *Meta) {
	now := time.Now()
	a.indexMu.Lock()
	defer a.indexMu.Unlock()
	e, ok := a.index[key]
	if !ok {
		e = &IndexObject{Key: key}
		a.index[key] = e
		a.structRev++
		if m != nil {
			e.Size = m.Size
			e.Upstream = m.Upstream
			e.FetchedAt = m.FetchedAt
			e.Mutable = m.Mutable
		}
	}
	e.Hits++
	e.LastAccess = now
}

// Delete 删除缓存对象及其元数据。
func (a *Alias) Delete(key string) {
	p, err := a.Path(key)
	if err != nil {
		return
	}
	a.metaMu.Lock()
	defer a.metaMu.Unlock()

	info, _ := os.Stat(p)
	if err := os.Remove(p); err == nil {
		os.Remove(p + MetaSuffix)
		a.indexDel(key)
		if info != nil {
			a.mu.Lock()
			a.used -= info.Size()
			a.mu.Unlock()
		}
	}
}

// TempFile 在 _tmp 下创建一个下载中的临时文件。调用方负责关闭并 rename。
func (a *Alias) TempFile(key string) (*os.File, string, error) {
	if err := ValidKey(key); err != nil {
		return nil, "", err
	}
	tmp := filepath.Join(a.dir, tempDirName)
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return nil, "", err
	}
	f, err := os.CreateTemp(tmp, "dl-*")
	if err != nil {
		return nil, "", err
	}
	return f, f.Name(), nil
}

// Commit 把临时文件原子地放入缓存，并写入元数据。
func (a *Alias) Commit(key, tmpPath string, m *Meta) error {
	dst, err := a.Path(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		os.Remove(tmpPath)
		return err
	}
	if m.LastModified == "" {
		m.LastModified = time.Now().UTC().Format(http.TimeFormat)
	}
	if m.FetchedAt.IsZero() {
		m.FetchedAt = time.Now()
	}

	a.mu.Lock()
	old, _ := os.Stat(dst)
	if err := os.Rename(tmpPath, dst); err != nil {
		a.mu.Unlock()
		os.Remove(tmpPath)
		return err
	}
	if old != nil {
		a.used -= old.Size()
	}
	a.used += m.Size
	a.mu.Unlock()

	// indexPut 保留清单里已有的命中数与最近访问时间：可变对象刷新不应把累计命中清零。
	a.metaMu.Lock()
	err = a.SaveMeta(key, m)
	a.metaMu.Unlock()
	if err != nil {
		return err
	}
	a.indexPut(key, m)
	a.maybeTrim()
	return nil
}

// maybeTrim 在超出配额时触发淘汰（限频，避免每次写盘都扫描目录）。
func (a *Alias) maybeTrim() {
	a.trimMu.Lock()
	defer a.trimMu.Unlock()
	if a.Quota() <= 0 {
		return
	}
	if a.Used() <= a.Quota() {
		return
	}
	if time.Since(a.lastTrim) < 10*time.Second {
		return
	}
	a.lastTrim = time.Now()
	a.trimLocked()
}

type victim struct {
	path string
	size int64
	mod  time.Time
}

// trimLocked 按 mtime 淘汰（命中不再刷 mtime，所以这实际是按写入时间的先进先出），
// 直到回落到配额的 90%。
func (a *Alias) trimLocked() {
	var (
		total   int64
		victims []victim
	)
	_ = filepath.WalkDir(a.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, MetaSuffix) || strings.HasSuffix(path, MetaSuffix+".tmp") {
			return nil
		}
		if strings.Contains(path, string(os.PathSeparator)+tempDirName+string(os.PathSeparator)) {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		total += info.Size()
		victims = append(victims, victim{path: path, size: info.Size(), mod: info.ModTime()})
		return nil
	})

	a.mu.Lock()
	a.used = total
	a.mu.Unlock()

	target := a.Quota()
	target -= target / 10
	if total <= target {
		return
	}
	sort.Slice(victims, func(i, j int) bool { return victims[i].mod.Before(victims[j].mod) })

	now := time.Now()
	for _, v := range victims {
		if total <= target {
			break
		}
		// 刚刚写入的对象可能仍被打开读取，跳过留给下一轮。
		if now.Sub(v.mod) < time.Minute {
			continue
		}
		if err := os.Remove(v.path); err != nil {
			continue
		}
		os.Remove(v.path + MetaSuffix)
		// 淘汰直接删文件，不经过 Delete：这里补上清单，否则缓存清单会留下幽灵对象。
		if key, kerr := filepath.Rel(a.dir, v.path); kerr == nil {
			a.indexDel(filepath.ToSlash(key))
		}
		total -= v.size
		a.mu.Lock()
		a.used -= v.size
		a.mu.Unlock()
	}
	if a.log != nil {
		a.log.Info(fmt.Sprintf("evicted %d MiB of %s/%s (quota %d MiB)",
			(total-a.Quota())>>20, a.proto, a.id, a.Quota()>>20))
	}
}

// sweepTemp 回收崩溃残留的临时文件：只扫 `_tmp/` 一层（对象目录里的 `.pvmeta.tmp`
// 要靠启动那次 purgeTemp，它们只几百字节，不值得为它每几分钟 walk 全库）。
// 判据是 mtime 静止超过 tempStaleAfter：还在写的文件 mtime 一直在动，不会误删。
func (a *Alias) sweepTemp() {
	entries, err := os.ReadDir(filepath.Join(a.dir, tempDirName))
	if os.IsNotExist(err) {
		return
	}
	if err != nil && a.log != nil {
		a.log.Warn("read temp dir failed", "dir", filepath.Join(a.dir, tempDirName), "err", err)
		return
	}
	now := time.Now()
	for _, e := range entries {
		info, ierr := e.Info()
		if ierr != nil || now.Sub(info.ModTime()) < tempStaleAfter {
			continue
		}
		p := filepath.Join(a.dir, tempDirName, e.Name())
		if rmErr := os.RemoveAll(p); rmErr == nil && a.log != nil {
			a.log.Info(fmt.Sprintf("reclaimed stale temp file %s (%s untouched)", p, now.Sub(info.ModTime()).Round(time.Minute)))
		}
	}
}

// StartTrimmer 周期性收口缓存区：回收残留临时文件，并在超出配额时淘汰
// （长时间只有命中的场景也需收口）。临时文件与配额无关，没配配额时照样要回收。
// 幂等：热重载会反复调用它，只有第一次真正启动协程。
func (a *Alias) StartTrimmer(every time.Duration, stop <-chan struct{}) {
	a.trimOnce.Do(func() {
		go func() {
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-stop:
					return
				case <-t.C:
					a.sweepTemp()
					if q := a.Quota(); q > 0 && a.Used() > q {
						a.trimMu.Lock()
						a.lastTrim = time.Now()
						a.trimLocked()
						a.trimMu.Unlock()
					}
				}
			}
		}()
	})
}
