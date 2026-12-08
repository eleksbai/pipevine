package pip

import (
	"net/url"
	"strings"
)

// Label 把挂载点内路径归约为日志用的 "包名@版本"。
//
// 索引页没有版本，统一写成 `<包名>@*`：`six/` → `six@*`，`cu130/torch/` → `torch@*`；
// 文件页带版本：`packages/.../six-1.5.0-py2.py3-none-any.whl` → `six@1.5.0`，
// sdist 同理（`requests-2.34.2.tar.gz`），PEP 658 的 `.metadata` 先剥掉后缀。
// 识别不出包名时返回空串，日志里写 `-` 占位。
func Label(rel string) string {
	if rel == "" {
		return ""
	}
	if strings.HasSuffix(rel, "/") {
		if name := projectName(rel); name != "" {
			return name + "@*"
		}
		return ""
	}
	base := rel[strings.LastIndex(rel, "/")+1:]
	base = strings.TrimSuffix(base, ".metadata")
	base = unescape(base)
	lower := strings.ToLower(base)

	if strings.HasSuffix(lower, ".whl") {
		// wheel 规范把发行名里的 - 换成 _，所以前两段就是 名 与 版本。
		parts := strings.Split(base[:len(base)-len(".whl")], "-")
		if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
			return parts[0] + "@" + parts[1]
		}
		return ""
	}
	for _, ext := range []string{".tar.gz", ".tar.bz2", ".tar.xz", ".tgz", ".zip"} {
		if strings.HasSuffix(lower, ext) {
			stem := base[:len(base)-len(ext)]
			if i := strings.LastIndex(stem, "-"); i > 0 && i < len(stem)-1 {
				return stem[:i] + "@" + stem[i+1:]
			}
			return ""
		}
	}
	return ""
}

// projectName 取索引路径的最后一段作为项目名。
func projectName(rel string) string {
	seg := strings.Trim(rel, "/")
	if seg == "" {
		return ""
	}
	if i := strings.LastIndex(seg, "/"); i >= 0 {
		seg = seg[i+1:]
	}
	return unescape(seg)
}

func unescape(s string) string {
	if u, err := url.PathUnescape(s); err == nil {
		return u
	}
	return s
}
