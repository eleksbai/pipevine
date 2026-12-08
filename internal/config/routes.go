// 本文件实现 routes.json 的解析与校验。
//
// routes.json 是「客户端路径前缀 ↔ 上游源站」映射的唯一来源：config.yaml 只留运行参数，
// 不读也不转换 yaml 里的 mounts（见 docs/routing.md 第 10 节）。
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
	if p := strings.TrimSpace(os.Getenv("PIPEVINE_ROUTES")); p != "" {
		return p
	}
	return DefaultRoutesPath
}

// LoadRoutes 读取并校验 routes.json，返回挂载点（顺序与文件一致）。
func LoadRoutes(path string) ([]Mount, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取路由 %s: %w", path, err)
	}
	return ParseRoutes(path, raw)
}

// ParseRoutes 解析并校验路由文件内容。
//
// 语义错误一次全部报出，每条带 JSON Pointer（mounts[1].upstreams[0].url），
// 便于直接映射到 WebUI 表单字段；未知键忽略，不做严格字段校验。
func ParseRoutes(path string, raw []byte) ([]Mount, error) {
	var f routesFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("%s: 解析失败: %w", filepath.Base(path), err)
	}

	errs := &routeErrors{file: filepath.Base(path)}
	if len(f.Mounts) == 0 {
		errs.add("mounts", "至少需要一个挂载点")
	}

	seenMount := make(map[string]int, len(f.Mounts))
	seenPartition := make(map[string]int, len(f.Mounts))
	mounts := make([]Mount, 0, len(f.Mounts))

	for i, rm := range f.Mounts {
		ptr := fmt.Sprintf("mounts[%d]", i)

		proto := strings.TrimSpace(rm.Protocol)
		if proto != ProtocolPip && proto != ProtocolApt {
			errs.add(ptr+".protocol", "只能是 pip 或 apt，收到 %q", rm.Protocol)
			continue
		}

		mpath := strings.TrimSpace(rm.Mount)
		if !validMountPath(mpath) {
			errs.add(ptr+".mount", "需以 / 开头和结尾、无空段、字符集 [A-Za-z0-9._/-]，收到 %q", rm.Mount)
			continue
		}
		if j, ok := seenMount[mpath]; ok {
			errs.add(ptr+".mount", "与 mounts[%d].mount 重复", j)
			continue
		}
		seenMount[mpath] = i

		// routes.json 没有 id：缓存分区名由 mount 派生，同一协议下必须唯一。
		id := DeriveID(proto, mpath)
		if j, ok := seenPartition[proto+"/"+id]; ok {
			errs.add(ptr+".mount", "与 mounts[%d] 派生出相同的缓存分区 %q", j, proto+"/"+id)
			continue
		}
		seenPartition[proto+"/"+id] = i

		if len(rm.Upstreams) == 0 {
			errs.add(ptr+".upstreams", "至少需要一个上游")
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
				errs.add(uptr+".name", "不能为空")
			case !upstreamName.MatchString(name):
				errs.add(uptr+".name", "需匹配 [a-z0-9][a-z0-9-]{0,15}，收到 %q", name)
			default:
				if j, ok := names[name]; ok {
					errs.add(uptr+".name", "与 upstreams[%d].name 重复", j)
				} else {
					names[name] = k
				}
			}

			base, uerr := parseBaseURL(ru.URL)
			if uerr != nil {
				errs.add(uptr+".url", "%s", uerr)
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
				errs.add(ptr+".index_ttl", "必须大于 0，收到 %q", rm.IndexTTL.Duration())
			} else {
				m.MetadataTTL = *rm.IndexTTL
			}
		}
		if rm.QuotaBytes < 0 {
			errs.add(ptr+".quota_bytes", "不能为负数")
		}
		mounts = append(mounts, m)
	}

	if err := errs.err(); err != nil {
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
		return nil, errors.New("不能为空")
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("无法解析: %v", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("必须是 http(s) 地址，收到 %q", raw)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("%q 缺少主机", raw)
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	return u, nil
}

// UnmarshalJSON 让 Duration 同时接受 "5m" 写法与秒数。
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		v, err := time.ParseDuration(strings.TrimSpace(s))
		if err != nil {
			return fmt.Errorf("无效时长 %q: %w", s, err)
		}
		*d = Duration(v)
		return nil
	}

	var secs float64
	if err := json.Unmarshal(b, &secs); err != nil {
		return errors.New("时长需为字符串（如 5m）或秒数")
	}
	*d = Duration(time.Duration(secs * float64(time.Second)))
	return nil
}

// routeErrors 收集全部校验错误，一次报完。
type routeErrors struct {
	file string
	msgs []string
}

func (e *routeErrors) add(pointer, format string, args ...any) {
	e.msgs = append(e.msgs, fmt.Sprintf("%s: %s: %s", e.file, pointer, fmt.Sprintf(format, args...)))
}

func (e *routeErrors) err() error {
	if len(e.msgs) == 0 {
		return nil
	}
	return errors.New(strings.Join(e.msgs, "\n"))
}
