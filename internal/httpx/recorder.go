package httpx

import "net/http"

// Recorder 包一层 ResponseWriter，记录状态码与已发送字节数，供访问日志使用。
// 它把 Header/WriteHeader/Write/Flush 透传给底层，并实现 Unwrap，
// 使 http.ResponseController（见 Flush）仍能拿到原始 writer。
type Recorder struct {
	http.ResponseWriter
	status int
	bytes  int64
}

// NewRecorder 包装 w；默认状态码 200（处理器可能不显式调用 WriteHeader）。
func NewRecorder(w http.ResponseWriter) *Recorder {
	return &Recorder{ResponseWriter: w, status: http.StatusOK}
}

func (r *Recorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *Recorder) Write(p []byte) (int, error) {
	n, err := r.ResponseWriter.Write(p)
	r.bytes += int64(n)
	return n, err
}

// Flush 让边下边发的响应不必等缓冲写满。
func (r *Recorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap 供 http.ResponseController 查找底层 writer 的能力。
func (r *Recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// Status 返回已发送的状态码。
func (r *Recorder) Status() int { return r.status }

// Bytes 返回已写给客户端的正文字节数。
func (r *Recorder) Bytes() int64 { return r.bytes }
