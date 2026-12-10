// Package cache 实现按挂载点（别名）分库的磁盘缓存。
//
// 目录布局：
//
//	<cache-root>/<协议>/<别名>/<缓存键>              缓存对象
//	<cache-root>/<协议>/<别名>/<缓存键>.pvmeta      对象元数据（JSON）
//	<cache-root>/<协议>/<别名>/_tmp/                下载中的临时文件
//
// 下载先写 _tmp，完成后 rename 到目标位置（原子可见），启动时清理残留。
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

// Meta 描述一个缓存对象。
type Meta struct {
	Size         int64     `json:"size"`
	Upstream     string    `json:"upstream"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"last_modified,omitempty"`
	ContentType  string    `json:"content_type,omitempty"`
	FetchedAt    time.Time `json:"fetched_at"`
	// Mutable 为 true 表示可变对象（索引页 / Release 等），需要 TTL 复核。
	Mutable bool  `json:"mutable"`
	Hits    int64 `json:"hits,omitempty"`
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

// FlushHits 把各挂载点尚未落盘的命中计数写进各自的 .pvmeta。
// 进程退出时调用，避免最后几十秒的命中丢失。
func (s *Store) FlushHits() {
	s.mu.Lock()
	aliases := make([]*Alias, 0, len(s.alias))
	for _, a := range s.alias {
		aliases = append(aliases, a)
	}
	s.mu.Unlock()
	for _, a := range aliases {
		a.FlushHits()
	}
}

// Open 打开（并初始化）缓存根目录，清理上次残留的临时文件。
func Open(root string, log *slog.Logger) (*Store, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, fmt.Errorf("创建缓存目录 %s: %w", abs, err)
	}
	s := &Store{root: abs, log: log, alias: map[string]*Alias{}}
	s.purgeTemp(abs)
	return s, nil
}

// purgeTemp 清理启动前未完成的下载残留。
func (s *Store) purgeTemp(root string) {
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		if d.Name() != "_tmp" {
			return nil
		}
		entries, rerr := os.ReadDir(path)
		if rerr != nil {
			return nil
		}
		for _, e := range entries {
			p := filepath.Join(path, e.Name())
			if rmErr := os.RemoveAll(p); rmErr == nil && s.log != nil {
				s.log.Info(fmt.Sprintf("removed leftover temp file %s", p))
			}
		}
		return filepath.SkipDir
	})
	if err != nil && s.log != nil {
		s.log.Warn("clean temp dir failed", "err", err)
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
	for _, sub := range []string{"", "_tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("创建缓存目录 %s: %w", dir, err)
		}
	}
	a := &Alias{
		id: id, proto: proto, dir: dir, quota: quota, log: s.log,
		pending: map[string]int64{},
	}
	a.used = a.measure()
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

	// metaMu 串行化 .pvmeta 的「读旧值 + 写新值」，避免命中计数回写覆盖
	// 同时发生的 Commit 元数据（ETag / Size 等）。
	metaMu sync.Mutex

	// pending 是尚未落盘的命中次数（键 → 次数），由后台定时合并进 .pvmeta。
	pending   map[string]int64
	pendingMu sync.Mutex

	trimMu   sync.Mutex
	lastTrim time.Time
	trimOnce sync.Once
	hitOnce  sync.Once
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

// measure 统计当前占用（启动时一次）。
func (a *Alias) measure() int64 {
	var total int64
	_ = filepath.WalkDir(a.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(path, MetaSuffix) || strings.HasSuffix(path, MetaSuffix+".tmp") ||
			strings.Contains(path, string(os.PathSeparator)+"_tmp"+string(os.PathSeparator)) {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

// ValidKey 校验缓存键：必须是挂载点内的相对路径。
func ValidKey(key string) error {
	if key == "" {
		return errors.New("空缓存键")
	}
	if strings.HasPrefix(key, "/") {
		return fmt.Errorf("缓存键 %q 不能以 / 开头", key)
	}
	if strings.Contains(key, `\`) {
		return fmt.Errorf("缓存键 %q 含非法字符", key)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("缓存键 %q 含非法路径段", key)
		}
	}
	if strings.HasPrefix(key, "_tmp/") || strings.HasPrefix(key, "_tmp") {
		return fmt.Errorf("缓存键 %q 使用了保留前缀", key)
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

// Object 是缓存目录里一个已落盘对象（不含 .pvmeta 与 _tmp 中间文件）。
type Object struct {
	Key     string
	Size    int64
	ModTime time.Time
	// Meta 为 nil 表示旁文件不存在（例如历史对象或手工投放的文件）。
	Meta *Meta
	// MetaErr 记录旁文件损坏的原因；此时 Meta 为 nil，但对象本身仍然可命中。
	MetaErr string
}

// Objects 扫描该挂载点的缓存对象，供只读监控后台展示。
// 返回的 Key 与命中时使用的缓存键一致；顺序由调用方决定。
func (a *Alias) Objects() ([]Object, error) {
	var objects []Object
	err := filepath.WalkDir(a.dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != a.dir && d.Name() == "_tmp" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(p, MetaSuffix) || strings.HasSuffix(p, MetaSuffix+".tmp") {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		key, rerr := filepath.Rel(a.dir, p)
		if rerr != nil {
			return rerr
		}
		key = filepath.ToSlash(key)
		obj := Object{Key: key, Size: info.Size(), ModTime: info.ModTime()}
		m, merr := a.LoadMeta(key)
		if merr != nil {
			obj.MetaErr = merr.Error()
		} else {
			obj.Meta = m
		}
		objects = append(objects, obj)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return objects, nil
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
	if err != nil {
		// 元数据损坏时以文件本身为准。
		info, statErr := f.Stat()
		if statErr != nil {
			f.Close()
			return nil, nil, statErr
		}
		m = &Meta{Size: info.Size(), FetchedAt: info.ModTime(), Mutable: true}
	}
	return f, m, nil
}

// Touch 记录一次命中：内存里累加计数，磁盘命中数由 FlushHits 周期性合并。
// 每次都写 .pvmeta 会把命中热路径变成磁盘写，代价远高于收益。
func (a *Alias) Touch(key string, m *Meta) {
	if m != nil {
		m.Hits++
	}
	a.pendingMu.Lock()
	if a.pending == nil {
		a.pending = map[string]int64{}
	}
	a.pending[key]++
	a.pendingMu.Unlock()

	// 用 mtime 作为最近访问时间的低成本标记，供淘汰排序使用。
	if p, err := a.Path(key); err == nil {
		now := time.Now()
		_ = os.Chtimes(p, now, now)
	}
}

// FlushHits 把内存里的命中增量合并进各对象的 .pvmeta。
// 写失败时放回 pending，下一轮重试；对象已被淘汰则直接丢弃。
func (a *Alias) FlushHits() {
	a.pendingMu.Lock()
	pending := a.pending
	a.pending = map[string]int64{}
	a.pendingMu.Unlock()
	if len(pending) == 0 {
		return
	}

	for key, n := range pending {
		a.metaMu.Lock()
		m, err := a.LoadMeta(key)
		if err != nil {
			a.metaMu.Unlock()
			a.pendingMu.Lock()
			a.pending[key] += n
			a.pendingMu.Unlock()
			if a.log != nil {
				a.log.Warn("读取命中计数失败", "key", key, "err", err)
			}
			continue
		}
		if m == nil {
			// 对象已不存在（被淘汰或手工删除），命中数随对象一起消失。
			a.metaMu.Unlock()
			continue
		}
		m.Hits += n
		if err := a.SaveMeta(key, m); err != nil {
			a.metaMu.Unlock()
			a.pendingMu.Lock()
			a.pending[key] += n
			a.pendingMu.Unlock()
			if a.log != nil {
				a.log.Warn("写回命中计数失败", "key", key, "err", err)
			}
			continue
		}
		a.metaMu.Unlock()
	}
}

// StartHitFlusher 周期性地把命中计数写进 .pvmeta。
// 幂等：热重载会反复调用，只有第一次真正启动协程。
func (a *Alias) StartHitFlusher(every time.Duration, stop <-chan struct{}) {
	a.hitOnce.Do(func() {
		go func() {
			t := time.NewTicker(every)
			defer t.Stop()
			for {
				select {
				case <-stop:
					a.FlushHits()
					return
				case <-t.C:
					a.FlushHits()
				}
			}
		}()
	})
}

// Delete 删除缓存对象及其元数据。
func (a *Alias) Delete(key string) {
	p, err := a.Path(key)
	if err != nil {
		return
	}
	a.metaMu.Lock()
	defer a.metaMu.Unlock()

	a.pendingMu.Lock()
	delete(a.pending, key)
	a.pendingMu.Unlock()

	info, _ := os.Stat(p)
	if err := os.Remove(p); err == nil {
		os.Remove(p + MetaSuffix)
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
	if err := os.MkdirAll(filepath.Join(a.dir, "_tmp"), 0o755); err != nil {
		return nil, "", err
	}
	f, err := os.CreateTemp(filepath.Join(a.dir, "_tmp"), "dl-*")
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

	// 保留已有命中数：可变对象刷新（200 覆盖）不应把历史命中清零。
	a.metaMu.Lock()
	if oldMeta, merr := a.LoadMeta(key); merr == nil && oldMeta != nil {
		m.Hits += oldMeta.Hits
	}
	err = a.SaveMeta(key, m)
	a.metaMu.Unlock()
	if err != nil {
		return err
	}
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

// trimLocked 按最近访问时间（mtime）淘汰，直到回落到配额的 90%。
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
		if strings.Contains(path, string(os.PathSeparator)+"_tmp"+string(os.PathSeparator)) {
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

// StartTrimmer 周期性地检查配额（长时间只有命中的场景也需收口）。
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
