// 本文件实现 config.json 的解析与校验。
//
// config.json 是本项目唯一可修改的持久配置，含两个板块：routes（「客户端路径前缀 ↔
// 上游源站」映射）与 proxy（回源代理）。运行参数一律来自环境变量（见 env.go），
// 代码不内置任何上游地址（见 docs/routing.md 第 10 节）。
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

// DefaultConfigPath 是未显式指定配置文件时的默认路径，相对进程工作目录。
// 镜像内 WORKDIR=/app，因此出厂那一份就在 /app/config.json（见 FactoryConfigPath）。
const DefaultConfigPath = "config.json"

var (
	mountChars   = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
	upstreamName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,15}$`)
)

// configFile 是 config.json 的磁盘形态。Proxy 用指针区分「没写」与「写了空值」，与 index_ttl 同一手法。
type configFile struct {
	Routes routeSection `json:"routes"`
	Proxy  *string      `json:"proxy"`
}

// routeSection 是 routes 板块。
type routeSection struct {
	Mounts []routeMount `json:"mounts"`
}

// routeMount 对应 routes.mounts[] 的一项。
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

// File 是 config.json 解析并校验后的结果。
type File struct {
	// Path 是来源文件路径，报错定位与监控展示都用它。
	Path string
	// Mounts 是 routes 板块的挂载点（未过 FillMountDefaults）。
	Mounts []Mount
	// Proxy 是回源代理，nil 表示直连。
	Proxy *url.URL
}

// ConfigPath 解析配置文件的查找顺序：显式参数 > PIPEVINE_CONFIG > ./config.json。
func ConfigPath(explicit string) string {
	if p := strings.TrimSpace(explicit); p != "" {
		return p
	}
	if p := strings.TrimSpace(os.Getenv(EnvConfig)); p != "" {
		return p
	}
	return DefaultConfigPath
}

// FactoryConfigPath 是出厂配置的路径：忽略 flag 与环境变量，只取默认值。
// 监控页的「加载默认配置」读它，因此运维把运行文件挂到别处时，出厂那份仍然找得回来。
func FactoryConfigPath() string { return DefaultConfigPath }

// ParseFile 解析并校验 config.json 的全部板块。
//
// 语义错误一次全部报出，每条带板块前缀定位（routes.mounts[1].upstreams[0].url、proxy），
// 便于直接映射到表单字段；未知键忽略，不做严格字段校验。
// 返回的错误是 *ConfigError，调用方可以逐条枚举。
func ParseFile(path string, raw []byte) (*File, error) {
	var c configFile
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("%s: invalid JSON: %w", filepath.Base(path), err)
	}

	errs := &Issues{Source: filepath.Base(path)}
	mounts := parseMounts(errs, c.Routes.Mounts)

	var proxy *url.URL
	if c.Proxy != nil {
		if *c.Proxy == "" {
			errs.Add("proxy", "must not be empty (omit the key or write null to go direct)")
		} else if u, err := parseProxy(*c.Proxy); err != nil {
			errs.Add("proxy", "%s", err)
		} else {
			proxy = u
		}
	}

	if err := errs.Err(); err != nil {
		return nil, err
	}
	return &File{Path: path, Mounts: mounts, Proxy: proxy}, nil
}

// parseMounts 校验 routes 板块，错误并进调用方的 errs——与 proxy 板块共用一份错误列表，
// 任何一条成立就整体拒绝这份文件。
func parseMounts(errs *Issues, in []routeMount) []Mount {
	if len(in) == 0 {
		errs.Add("routes.mounts", "at least one mount is required")
	}

	seenMount := make(map[string]int, len(in))
	seenPartition := make(map[string]int, len(in))
	mounts := make([]Mount, 0, len(in))

	for i, rm := range in {
		ptr := fmt.Sprintf("routes.mounts[%d]", i)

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
			errs.Add(ptr+".mount", "duplicate mount, already used by routes.mounts[%d].mount", j)
			continue
		}
		seenMount[mpath] = i

		// config.json 没有 id：缓存分区名由 mount 派生，同一协议下必须唯一。
		id := DeriveID(proto, mpath)
		if j, ok := seenPartition[proto+"/"+id]; ok {
			errs.Add(ptr+".mount", "derives the same cache partition %q as routes.mounts[%d]", proto+"/"+id, j)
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

	return mounts
}

// parseProxy 解析 config.json 的 proxy 板块，空值表示直连（返回 nil）。
// 只接受 http / https：socks5 需要额外拨号器，未接入。
//
// 空值仍然表示直连，但 ParseFile 已把「写了空值」判成错误，正常路径到不了这一行。
func parseProxy(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	if !strings.Contains(raw, "://") {
		return nil, fmt.Errorf("invalid proxy %q: missing scheme (write http://127.0.0.1:7897)", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy %q: %w", raw, err)
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q in %q (only http / https; socks5 is not wired up)", u.Scheme, raw)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("invalid proxy %q: missing host (write http://127.0.0.1:7897)", raw)
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("invalid proxy %q: want scheme://[user:pass@]host:port, no path, query or fragment", raw)
	}
	return u, nil
}

// ProxyDisplay 返回脱敏后的回源代理描述，供启动日志、-dump 与监控使用。
// 代理 URL 里的密码以 ****** 代替，避免写进日志与接口。
func ProxyDisplay(u *url.URL) string {
	if u == nil {
		return "direct (HTTP_PROXY / HTTPS_PROXY are not read)"
	}
	if u.User != nil {
		return u.Scheme + "://" + u.User.Username() + ":******@" + u.Host
	}
	return u.Scheme + "://" + u.Host
}

// DeriveID 从挂载路径派生缓存分区名（config.json 没有 id 字段）。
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
