// 本文件实现 routes.json 的解析与校验。
//
// routes.json 是「客户端路径前缀 ↔ 上游源站」映射的唯一来源，也是本项目唯一可修改的
// 持久配置：运行参数一律来自环境变量（见 env.go），不读也不转换任何配置文件里的 mounts
// （见 docs/routing.md 第 10 节）。
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// DefaultRoutesPath 是未显式指定路由文件时的默认路径。
const DefaultRoutesPath = "routes.json"

var (
	mountChars   = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	upstreamName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,15}$`)
)

// routesFile 是 routes.json 的磁盘形态：顶层只有 mounts。
type routesFile struct {
	Mounts []routeMount `json:"mounts"`
}

// routeMount 对应 mounts[] 的一项。
type routeMount struct {
	Protocol           string          `json:"protocol"`
	Mount              string          `json:"mount"`
	Upstreams          []routeUpstream `json:"upstreams"`
	IndexTTL           *Duration       `json:"index_ttl"`
	StaleOnError       bool            `json:"stale_on_error"`
	FallbackOnNotFound bool            `json:"fallback_on_not_found"`
	QuotaBytes         int64           `json:"quota_bytes"`
}

// routeUpstream 对应 upstreams[] 的一项：只有对端名与 base URL。
type routeUpstream struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// RoutesPath 解析路由文件的查找顺序：显式参数 > PIPEVINE_ROUTES > ./routes.json。
func RoutesPath(explicit string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		return p
	}
	if p := strings.TrimSpace(os.Getenv(EnvRoutes)); p != "" {
		return p
	}
	return DefaultRoutesPath
}

// ParseRoutes 解析并校验路由文件内容。
//
// 语义错误一次全部报出，每条带定位（mounts[1].upstreams[0].url），便于直接映射到
// 表单字段或编辑器行号；未知键忽略，不做严格字段校验。
// 返回的错误是 *ConfigError，调用方可以逐条枚举。
func ParseRoutes(path string, raw []byte) ([]Mount, error) {
	var f routesFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("%s: invalid JSON: %w", filepath.Base(path), err)
	}

	errs := &Issues{Source: filepath.Base(path)}
	if len(f.Mounts) == 0 {
		errs.Add("mounts", "at least one mount is required")
	}

	seenMount := make(map[string]int, len(f.Mounts))
	seenPartition := make(map[string]int, len(f.Mounts))
	mounts := make([]Mount, 0, len(f.Mounts))

	for i, rm := range f.Mounts {
		ptr := fmt.Sprintf("mounts[%d]", i)

		proto := strings.TrimSpace(rm.Protocol)
		if proto != ProtocolPip && proto != ProtocolApt {
			errs.Add(ptr+".protocol", "must be pip or apt, got %q", rm.Protocol)
			continue
		}

		mpath := strings.TrimSpace(rm.Mount)
		if !validMountPath(mpath) {
			errs.Add(ptr+".mount", "must start and end with /, no empty segment, charset [A-Za-z0-9._/-], got %q", rm.Mount)
			continue
		}
		if j, ok := seenMount[mpath]; ok {
			errs.Add(ptr+".mount", "duplicate mount, already used by mounts[%d].mount", j)
			continue
		}
		seenMount[mpath] = i

		// routes.json 没有 id：缓存分区名由 mount 派生，同一协议下必须唯一。
		id := DeriveID(proto, mpath)
		if j, ok := seenPartition[proto+"/"+id]; ok {
			errs.Add(ptr+".mount", "derives the same cache partition %q as mounts[%d]", proto+"/"+id, j)
			continue
		}
		seenPartition[proto+"/"+id] = i

		if len(rm.Upstreams) == 0 {
			errs.Add(ptr+".upstreams", "at least one upstream is required")
		}

		var (
			bases = make([]*url.URL, 0, len(rm.Upstreams))
			names = make(map[string]int, len(rm.Upstreams))
		)
		for k, ru := range rm.Upstreams {
			uptr := fmt.Sprintf("%s.upstreams[%d]", ptr, k)

			name := strings.TrimSpace(ru.Name)
			switch {
			case name == "":
				errs.Add(uptr+".name", "must not be empty")
			case !upstreamName.MatchString(name):
				errs.Add(uptr+".name", "must match [a-z0-9][a-z0-9-]{0,15}, got %q", name)
			default:
				if j, ok := names[name]; ok {
					errs.Add(uptr+".name", "duplicate name, already used by upstreams[%d].name", j)
				} else {
					names[name] = k
				}
			}

			base, uerr := parseBaseURL(ru.URL)
			if uerr != nil {
				errs.Add(uptr+".url", "%s", uerr)
				continue
			}
			bases = append(bases, base)
		}

		m := Mount{
			ID:                 id,
			Protocol:           proto,
			Path:               mpath,
			Bases:              bases,
			StaleOnError:       rm.StaleOnError,
			FallbackOnNotFound: rm.FallbackOnNotFound,
			QuotaBytes:         rm.QuotaBytes,
		}
		if rm.IndexTTL != nil {
			if rm.IndexTTL.Duration() <= 0 {
				errs.Add(ptr+".index_ttl", "must be greater than 0, got %q", rm.IndexTTL.Duration())
			} else {
				m.MetadataTTL = *rm.IndexTTL
			}
		}
		if rm.QuotaBytes < 0 {
			errs.Add(ptr+".quota_bytes", "must not be negative (omit it or write 0 to follow the global quota)")
		}
		mounts = append(mounts, m)
	}

	if err := errs.Err(); err != nil {
		return nil, err
	}
	return mounts, nil
}

// DeriveID 从挂载路径派生缓存分区名（routes.json 没有 id 字段）。
//
// 取 mount 去掉首段协议后的余下部分：/pip/pypi/ → pypi，/pip/mirror/pypi/ → mirror/pypi；
// 首段不是协议名时保留整串。它与 <cache_dir>/<协议>/<分区名>/ 拼出缓存库目录。
func DeriveID(protocol, mount string) string {
	p := strings.Trim(mount, "/")
	if rest, ok := strings.CutPrefix(p, protocol+"/"); ok && rest != "" {
		return rest
	}
	return p
}

// validMountPath 校验挂载前缀：以 / 开头和结尾、无空段、无 . / .. 段。
func validMountPath(p string) bool {
	if len(p) < 2 || !strings.HasPrefix(p, "/") || !strings.HasSuffix(p, "/") {
		return false
	}
	if !mountChars.MatchString(p) {
		return false
	}
	if strings.Contains(p, "//") || strings.Contains(p, "/./") || strings.Contains(p, "/../") {
		return false
	}
	return true
}

// parseBaseURL 校验上游 base：必须是 http(s) 绝对地址，缺末尾斜杠时补上。
func parseBaseURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("must not be empty")
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("unparsable URL: %v", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("must be an http(s) URL, got %q", raw)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%q is missing a host", raw)
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	return u, nil
}

// UnmarshalJSON 让 Duration 同时接受 "5m" 写法与秒数，语法与 PIPEVINE_* 时长一致。
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		v, err := parseDurationValue(s)
		if err != nil {
			return err
		}
		*d = v
		return nil
	}

	var secs float64
	if err := json.Unmarshal(b, &secs); err != nil {
		return errors.New("duration must be a string like \"5m\" or a number of seconds")
	}
	*d = Duration(time.Duration(secs * float64(time.Second)))
	return nil
}
