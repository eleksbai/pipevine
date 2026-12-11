package httpx

import (
	"net/http"
	"sync/atomic"
)

// Recorder 包一层 ResponseWriter，记录状态码、已发送字节数与写失败，供访问日志与监控页使用。
// 它把 Header/WriteHeader/Write/Flush 透传给底层，并实现 Unwrap，
// 使 http.ResponseController（见 Flush）仍能拿到原始 writer。
//
// 状态码与字节数用原子变量：监控页会在另一个 goroutine 里读取正在传输的字节数，
// 不能和 Write 抢同一把锁。
type Recorder struct {
	http.ResponseWriter
	status atomic.Int32
	bytes  atomic.Int64
	broken atomic.Bool
}

// NewRecorder 包装 w；默认状态码 200（处理器可能不显式调用 WriteHeader）。
func NewRecorder(w http.ResponseWriter) *Recorder {
	r := &Recorder{ResponseWriter: w}
	r.status.Store(http.StatusOK)
	return r
}

func (r *Recorder) WriteHeader(code int) {
	r.status.Store(int32(code))
	r.ResponseWriter.WriteHeader(code)
}

func (r *Recorder) Write(p []byte) (int, error) {
	n, err := r.ResponseWriter.Write(p)
	r.bytes.Add(int64(n))
	if err != nil {
		r.broken.Store(true)
	}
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
func (r *Recorder) Status() int { return int(r.status.Load()) }

// Bytes 返回已写给客户端的正文字节数；可并发读取。
func (r *Recorder) Bytes() int64 { return r.bytes.Load() }

// Broken 返回是否出现过写失败：客户端断开时底层 Write 会报错，而请求 ctx 此刻
// 可能还没被取消（End 在 handler 的 defer 里跑，早于 net/http 取消 ctx）。
func (r *Recorder) Broken() bool { return r.broken.Load() }
