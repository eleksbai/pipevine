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
