// Package logging 提供紧凑的单行日志格式，便于人读而不是像配置。
//
// 输出形如：
//
//	2026-12-07 18:20:05.123 INFO  127.0.0.1 GET /pip/pypi/six/ 200 11.1KB 1ms hit (pypi.org)
//	2026-12-07 18:20:05.123 WARN  index fetch failed, serving stale copy mount=pypi path=six/ err=timeout
package logging

import (
	"context"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
)

const timeLayout = "2006-01-02 15:04:05.000"

// New 返回写入 w 的日志器；level 以下不输出。
func New(w io.Writer, level slog.Level) *slog.Logger {
	return slog.New(&Handler{mu: &sync.Mutex{}, w: w, level: level})
}

// Handler 是 slog.Handler 的紧凑实现。
type Handler struct {
	mu    *sync.Mutex
	w     io.Writer
	level slog.Level

	attrs []slog.Attr
	group string
}

// Enabled 实现 slog.Handler。
func (h *Handler) Enabled(_ context.Context, level slog.Level) bool { return level >= h.level }

// WithAttrs 实现 slog.Handler。
func (h *Handler) WithAttrs(as []slog.Attr) slog.Handler {
	n := *h
	n.attrs = append(append([]slog.Attr(nil), h.attrs...), as...)
	return &n
}

// WithGroup 实现 slog.Handler；组名作为字段前缀。
func (h *Handler) WithGroup(name string) slog.Handler {
	n := *h
	if name != "" {
		n.group = h.group + name + "."
	}
	return &n
}

// Handle 实现 slog.Handler。
func (h *Handler) Handle(_ context.Context, r slog.Record) error {
	var b strings.Builder
	b.WriteString(r.Time.Format(timeLayout))
	b.WriteByte(' ')
	b.WriteString(levelTag(r.Level))
	b.WriteByte(' ')
	b.WriteString(r.Message)

	for _, a := range h.attrs {
		writeAttr(&b, h.group, a)
	}
	r.Attrs(func(a slog.Attr) bool {
		writeAttr(&b, h.group, a)
		return true
	})
	b.WriteByte('\n')

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, b.String())
	return err
}

func levelTag(l slog.Level) string {
	switch {
	case l < slog.LevelInfo:
		return "DEBUG"
	case l < slog.LevelWarn:
		return "INFO "
	case l < slog.LevelError:
		return "WARN "
	default:
		return "ERROR"
	}
}

// writeAttr 把字段追加为 " k=v"；空值跳过，含空白或引号时加引号。
func writeAttr(b *strings.Builder, group string, a slog.Attr) {
	a.Value = a.Value.Resolve()
	if a.Key == "" || a.Value.Kind() == slog.KindGroup || a.Value.String() == "" {
		return
	}
	b.WriteByte(' ')
	b.WriteString(group)
	b.WriteString(a.Key)
	b.WriteByte('=')
	if v := a.Value.String(); strings.ContainsAny(v, " \t\r\n\"") {
		b.WriteString(strconv.Quote(v))
	} else {
		b.WriteString(v)
	}
}
