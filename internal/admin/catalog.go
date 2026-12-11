package admin

import (
	"path"
	"sort"
	"strings"
	"sync"

	"github.com/eleksbai/pipevine/internal/cache"
	"github.com/eleksbai/pipevine/internal/config"
	"github.com/eleksbai/pipevine/internal/pip"
)

// catalogLimit 是 /admin/api/catalog 一次返回的对象条数上限。
// 清单在内存里不限量，object_count / package_count / total_bytes 始终取全量。
const catalogLimit = 1000

// mountCounts 是一个挂载点缓存清单的全量计数。
type mountCounts struct {
	rev      int64
	objects  int64
	packages int64
	bytes    int64
}

// countsCache 按清单的结构版本号缓存派生计数。
// 概览每 1 秒轮询一次，但命中数与最近访问的变化不影响这些数字，
// 只有对象增删（StructRev 变化）才需要重新遍历清单。
type countsCache struct {
	mu      sync.Mutex
	entries map[string]mountCounts
}

func newCountsCache() *countsCache {
	return &countsCache{entries: map[string]mountCounts{}}
}

func (c *countsCache) get(m Mount) mountCounts {
	if m.Alias == nil {
		return mountCounts{}
	}
	rev := m.Alias.StructRev()

	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[m.Path]; ok && e.rev == rev {
		return e
	}
	_, counts := mountCatalog(m)
	counts.rev = rev
	c.entries[m.Path] = counts
	return counts
}

// mountCatalog 把内存清单翻译成展示条目，按最近访问降序返回全量。
// 调用方决定展示多少条；counts 是不受截断影响的全量口径。
func mountCatalog(m Mount) ([]CatalogObject, mountCounts) {
	if m.Alias == nil {
		return nil, mountCounts{}
	}
	idx := m.Alias.Index()
	objects := make([]CatalogObject, 0, len(idx))
	counts := mountCounts{objects: int64(len(idx))}
	packages := map[string]struct{}{}
	for _, o := range idx {
		v := describe(m, o)
		counts.bytes += v.Size
		if v.Package != "" && listedPackage(m.Protocol, v.Kind) {
			packages[v.Package] = struct{}{}
		}
		objects = append(objects, v)
	}
	counts.packages = int64(len(packages))
	sort.Slice(objects, func(i, j int) bool {
		if !objects[i].LastAccess.Equal(objects[j].LastAccess) {
			return objects[i].LastAccess.After(objects[j].LastAccess)
		}
		return objects[i].Key < objects[j].Key
	})
	return objects, counts
}

// listedPackage 判断某个对象是否计入「包数」，口径与页面包列表要展示的对象一致：
// pip 取下载文件，apt 取 .deb。索引页、仓库元数据与登记表都不算包。
func listedPackage(protocol, kind string) bool {
	switch protocol {
	case config.ProtocolPip:
		return kind == "file"
	case config.ProtocolApt:
		return kind == "package"
	}
	return false
}

// describe 把清单条目翻译成监控页需要的包名、版本与类型。
func describe(m Mount, o cache.IndexObject) CatalogObject {
	v := CatalogObject{
		Key:        o.Key,
		Size:       o.Size,
		Hits:       o.Hits,
		LastAccess: o.LastAccess,
		Upstream:   o.Upstream,
		Mutable:    o.Mutable,
	}
	if !o.FetchedAt.IsZero() {
		t := o.FetchedAt
		v.FetchedAt = &t
	}
	v.Kind, v.Label, v.Package, v.Version = describeKey(m.Protocol, o.Key)
	return v
}

// describeKey 把缓存键按协议翻译为类型、展示标签、包名与版本。
// 缓存清单与「最近访问」共用同一套口径。
func describeKey(protocol, key string) (kind, label, pkg, ver string) {
	switch protocol {
	case config.ProtocolPip:
		kind, label = describePipKey(key)
	case config.ProtocolApt:
		kind, label = describeAptKey(key)
	default:
		kind, label = "file", key
	}
	if p, v, ok := strings.Cut(label, "@"); ok {
		pkg, ver = p, v
	} else if protocol == config.ProtocolApt {
		if name, version := debName(key); name != "" {
			pkg, ver = name, version
		}
	}
	return
}

func describePipKey(key string) (kind, label string) {
	switch {
	case strings.HasPrefix(key, "_index/"):
		rel := strings.TrimPrefix(key, "_index/")
		rel = strings.TrimSuffix(rel, "index.html")
		label = pip.Label(rel)
		if label == "" {
			label = "_root@*"
		}
		return "index", label
	case strings.HasPrefix(key, "_maps/"):
		// pip 的「文件名 → 上游 URL」登记表，属于内部元数据，不是可下载对象。
		return "internal", key
	default:
		label = pip.Label(key)
		if label == "" {
			label = path.Base(key)
		}
		return "file", label
	}
}

func describeAptKey(key string) (kind, label string) {
	base := path.Base(key)
	switch {
	case base == "InRelease", base == "Release",
		strings.HasPrefix(base, "Packages"), strings.HasPrefix(base, "Sources"),
		strings.HasSuffix(base, ".gpg"), strings.HasSuffix(base, ".asc"):
		kind = "metadata"
	case strings.HasSuffix(base, ".deb"), strings.HasSuffix(base, ".udeb"):
		kind = "package"
	default:
		kind = "file"
	}
	return kind, key
}

// debName 从 Debian 包文件名取 <包名>_<版本>_<架构>.deb。
func debName(key string) (name, version string) {
	base := path.Base(key)
	for _, suffix := range []string{".deb", ".udeb"} {
		if !strings.HasSuffix(base, suffix) {
			continue
		}
		parts := strings.SplitN(strings.TrimSuffix(base, suffix), "_", 3)
		if len(parts) >= 2 {
			return parts[0], parts[1]
		}
		return parts[0], ""
	}
	return "", ""
}
