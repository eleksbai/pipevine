package pip

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/eleksbai/pipevine/internal/cache"
)

// mapDir 是映射表在别名缓存库中的子目录。
const mapDir = "_maps"

// Registry 记录「文件名 → 上游完整 URL」的映射表。
//
// 这是 pip 文件路由的安全边界（设计文档 3.3）：只有出现在某个索引页里的文件名
// 才能被下载，客户端拼接的路径一律 404，不回源。
type Registry struct {
	dir   string
	alias *cache.Alias
	log   *slog.Logger

	mu sync.RWMutex
	// files: 缓存键（挂载点内相对路径）→ 上游绝对 URL（不含 #fragment）
	files map[string]string
}

type mapFile struct {
	Index string            `json:"index"`
	Files map[string]string `json:"files"`
}

// NewRegistry 创建映射表，并从磁盘恢复历史索引登记过的文件。
func NewRegistry(alias *cache.Alias, log *slog.Logger) *Registry {
	r := &Registry{dir: filepath.Join(alias.Dir(), mapDir), alias: alias, log: log, files: map[string]string{}}
	if err := r.load(); err != nil && log != nil {
		log.Warn("restore pip filename map failed", "dir", r.dir, "err", err)
	}
	return r
}

func (r *Registry) load() error {
	entries, err := os.ReadDir(r.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(r.dir, e.Name()))
		if err != nil {
			continue
		}
		var mf mapFile
		if err := json.Unmarshal(raw, &mf); err != nil {
			continue
		}
		r.mu.Lock()
		for k, v := range mf.Files {
			r.files[k] = v
		}
		r.mu.Unlock()
	}
	return nil
}

// Set 登记一个文件映射。
func (r *Registry) Set(key, upstreamURL string) {
	r.mu.Lock()
	r.files[key] = upstreamURL
	r.mu.Unlock()
}

// Lookup 查询文件对应的上游 URL。
func (r *Registry) Lookup(key string) (string, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	u, ok := r.files[key]
	return u, ok
}

// Save 把某个索引页登记的文件落盘，重启后无需重新拉取索引也能命中。
//
// entries 是该索引页本次解析到的映射；与历史记录合并后写入，避免旧条目被覆盖丢失。
func (r *Registry) Save(indexKey string, entries map[string]string) error {
	if len(entries) == 0 {
		return nil
	}
	if err := os.MkdirAll(r.dir, 0o755); err != nil {
		return err
	}

	sum := sha256.Sum256([]byte(indexKey))
	name := hex.EncodeToString(sum[:8]) + ".json"
	dst := filepath.Join(r.dir, name)

	// 与该索引页历史登记的文件合并，避免旧条目被覆盖丢失。
	full := make(map[string]string, len(entries))
	if raw, rerr := os.ReadFile(dst); rerr == nil {
		var old mapFile
		if json.Unmarshal(raw, &old) == nil {
			for k, v := range old.Files {
				full[k] = v
			}
		}
	}
	for k, v := range entries {
		full[k] = v
	}

	raw, err := json.Marshal(mapFile{Index: indexKey, Files: full})
	if err != nil {
		return err
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	var oldSize int64
	if info, statErr := os.Stat(dst); statErr == nil {
		oldSize = info.Size()
	}
	if err := os.Rename(tmp, dst); err != nil {
		return err
	}
	// _maps 不经过 cache.Commit，单独把体积记进挂载点用量，否则监控页的占用会漏算。
	if r.alias != nil {
		r.alias.AddUsed(int64(len(raw)) - oldSize)
	}
	return nil
}
