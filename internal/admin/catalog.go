package admin

import (
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/eleksbai/pipevine/internal/cache"
	"github.com/eleksbai/pipevine/internal/config"
	"github.com/eleksbai/pipevine/internal/pip"
)

// catalogTTL 是目录扫描结果的缓存时间。
// 监控页每 15 秒刷新一次清单，避免每次轮询都完整 walk 一遍缓存盘。
const catalogTTL = 15 * time.Second

type catalogEntry struct {
	at      time.Time
	objects []CatalogObject
	total   int64
}

type catalogCache struct {
	mu      sync.Mutex
	entries map[string]catalogEntry
}

func newCatalogCache() *catalogCache {
	return &catalogCache{entries: map[string]catalogEntry{}}
}

func (c *catalogCache) get(mount string) (catalogEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[mount]
	if !ok || time.Since(e.at) > catalogTTL {
		return catalogEntry{}, false
	}
	return e, true
}

func (c *catalogCache) put(mount string, e catalogEntry) {
	c.mu.Lock()
	c.entries[mount] = e
	c.mu.Unlock()
}

// count 返回上一次扫描结果的对象数与时间；过期也返回，用于概览页展示「上次扫描」。
func (c *catalogCache) count(mount string) (int, time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[mount]
	if !ok {
		return 0, time.Time{}, false
	}
	return len(e.objects), e.at, true
}

// scanMount 读取挂载点下的全部对象，并按对象大小降序排列。
func scanMount(m Mount) ([]CatalogObject, error) {
	raw, err := m.Alias.Objects()
	if err != nil {
		return nil, err
	}
	objects := make([]CatalogObject, 0, len(raw))
	for _, o := range raw {
		objects = append(objects, describe(m, o))
	}
	sort.Slice(objects, func(i, j int) bool {
		if objects[i].Size != objects[j].Size {
			return objects[i].Size > objects[j].Size
		}
		return objects[i].Key < objects[j].Key
	})
	return objects, nil
}

// describe 把缓存对象翻译成监控页需要的包名、版本、类型与命中数。
func describe(m Mount, o cache.Object) CatalogObject {
	v := CatalogObject{
		Key:        o.Key,
		Size:       o.Size,
		LastAccess: o.ModTime,
	}
	if o.Meta != nil {
		v.Hits = o.Meta.Hits
		v.Upstream = o.Meta.Upstream
		v.Mutable = o.Meta.Mutable
		if !o.Meta.FetchedAt.IsZero() {
			t := o.Meta.FetchedAt
			v.FetchedAt = &t
		}
	}
	v.MetaError = o.MetaErr

	switch m.Protocol {
	case config.ProtocolPip:
		describePip(o.Key, &v)
	case config.ProtocolApt:
		describeApt(o.Key, &v)
	default:
		v.Kind = "file"
		v.Label = o.Key
	}

	if pkg, ver, ok := strings.Cut(v.Label, "@"); ok {
		v.Package, v.Version = pkg, ver
	} else if m.Protocol == config.ProtocolApt {
		if name, ver := debName(o.Key); name != "" {
			v.Package, v.Version = name, ver
		}
	}
	return v
}

func describePip(key string, v *CatalogObject) {
	switch {
	case strings.HasPrefix(key, "_index/"):
		v.Kind = "index"
		rel := strings.TrimPrefix(key, "_index/")
		rel = strings.TrimSuffix(rel, "index.html")
		v.Label = pip.Label(rel)
		if v.Label == "" {
			v.Label = "_root@*"
		}
	case strings.HasPrefix(key, "_maps/"):
		// pip 的「文件名 → 上游 URL」登记表，属于内部元数据，不是可下载对象。
		v.Kind = "internal"
		v.Label = key
	default:
		v.Kind = "file"
		v.Label = pip.Label(key)
		if v.Label == "" {
			v.Label = path.Base(key)
		}
	}
}

func describeApt(key string, v *CatalogObject) {
	base := path.Base(key)
	switch {
	case base == "InRelease", base == "Release",
		strings.HasPrefix(base, "Packages"), strings.HasPrefix(base, "Sources"),
		strings.HasSuffix(base, ".gpg"), strings.HasSuffix(base, ".asc"):
		v.Kind = "metadata"
	case strings.HasSuffix(base, ".deb"), strings.HasSuffix(base, ".udeb"):
		v.Kind = "package"
	default:
		v.Kind = "file"
	}
	v.Label = key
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

// summarizePackages 按包名汇总对象：版本数、对象数、大小、命中次数。
// 空包名（apt 仓库元数据、pip 的 _maps 等）归到「(未归类)」。
func summarizePackages(objects []CatalogObject) []CatalogPackage {
	byName := map[string]*CatalogPackage{}
	versions := map[string]map[string]struct{}{}
	for _, o := range objects {
		name := o.Package
		if name == "" {
			name = "(未归类)"
		}
		p, ok := byName[name]
		if !ok {
			p = &CatalogPackage{Name: name}
			byName[name] = p
			versions[name] = map[string]struct{}{}
		}
		p.Objects++
		p.Size += o.Size
		p.Hits += o.Hits
		if o.LastAccess.After(p.LastAccess) {
			p.LastAccess = o.LastAccess
		}
		if o.Version != "" && o.Version != "*" {
			versions[name][o.Version] = struct{}{}
		}
	}

	out := make([]CatalogPackage, 0, len(byName))
	for name, p := range byName {
		p.Versions = len(versions[name])
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Size != out[j].Size {
			return out[i].Size > out[j].Size
		}
		return out[i].Name < out[j].Name
	})
	return out
}
