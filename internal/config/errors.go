// 配置错误集合：两类配置（环境变量与 config.json）共用一套「一次报完全部错误」的机制。
package config

import (
	"errors"
	"fmt"
	"strings"
)

// Issue 是一条配置校验错误。
//
// Source 是配置来源（"env" 或配置文件名），Pointer 定位到具体项：
// 环境变量层是变量名（PIPEVINE_METADATA_TTL，被 flag 覆盖时写成 -listen / PIPEVINE_LISTEN），
// 配置文件是字段路径（routes.mounts[1].upstreams[0].url、proxy，Go 切片风格，非 RFC 6901）。
type Issue struct {
	Source  string
	Pointer string
	Msg     string
}

func (i Issue) Error() string { return i.Source + ": " + i.Pointer + ": " + i.Msg }

// Issues 累积校验错误，供一次报完。零值可用（Source 为空时按 "config" 输出）。
type Issues struct {
	Source string
	list   []Issue
}

// Add 记一条错误，pointer 为定位串，format 为英文消息模板。
func (is *Issues) Add(pointer, format string, args ...any) {
	src := is.Source
	if src == "" {
		src = "config"
	}
	is.list = append(is.list, Issue{Source: src, Pointer: pointer, Msg: fmt.Sprintf(format, args...)})
}

// AbsorbErr 并入另一个错误：*ConfigError 展开成逐条（保持定位信息），
// 其它 error 折成一条。两类配置的合并与「读取失败 vs 校验失败」都走这里。
func (is *Issues) AbsorbErr(pointer string, err error) {
	if err == nil {
		return
	}
	var ce *ConfigError
	if errors.As(err, &ce) {
		is.list = append(is.list, ce.List...)
		return
	}
	is.Add(pointer, "%s", err)
}

// Len 返回已累积条数。
func (is *Issues) Len() int { return len(is.list) }

// Err 无错误时返回 nil，否则返回可枚举的 *ConfigError。
func (is *Issues) Err() error {
	if len(is.list) == 0 {
		return nil
	}
	return &ConfigError{List: is.list}
}

// ConfigError 是一次配置加载失败的全部原因。
//
// 调用方可以枚举 List（监控接口按条渲染、测试断言定位），也可以直接用 Error()
// 拿到逐行文本（与既有的 CLI / HTTP 400 输出格式一致）。
type ConfigError struct {
	List []Issue
}

func (e *ConfigError) Error() string {
	msgs := make([]string, len(e.List))
	for i, is := range e.List {
		msgs[i] = is.Error()
	}
	return strings.Join(msgs, "\n")
}
