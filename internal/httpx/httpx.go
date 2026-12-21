package httpx

import (
	"fmt"
	"net/http"
)

// Error 写一个纯文本错误响应。
func Error(w http.ResponseWriter, code int, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Pipevine-Error", "1")
	w.WriteHeader(code)
	fmt.Fprintln(w, msg)
}

// Flush 尽可能把缓冲推给客户端；不支持时静默忽略。
func Flush(w http.ResponseWriter) {
	_ = http.NewResponseController(w).Flush()
}

// Abort 掐断一个已经开了头的响应。
//
// 响应头已按 200 发出、正文却只有一半时，正常从 handler 返回会让 net/http 补上
// chunked 终止块，客户端就把截断当成完整对象收下（还可能写进它自己的 http 缓存）。
// panic(http.ErrAbortHandler) 是标准库为代理留的口子：server 直接关连接、不记 panic 日志，
// 客户端只能重试。已 defer 的访问日志收尾行照常执行。
func Abort() {
	panic(http.ErrAbortHandler)
}
