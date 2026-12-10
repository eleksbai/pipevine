package httpx

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/eleksbai/pipevine/internal/stats"
)

// Access 记录一次访问，按 docs/logging.md 的字段化格式输出。
//
// 行格式：<来源> <对端> <事件> <包@版本> <路径> [<缓存状态>] [<状态码> <字节数> <耗时>]
//
//	client 127.0.0.1 REQ six@1.16.0 /pip/pypi/six/six-1.16.0-py2.py3-none-any.whl miss
//	client 127.0.0.1 END six@1.16.0 /pip/pypi/six/six-1.16.0-py2.py3-none-any.whl miss 200 11.0KB 88ms
//	browser 127.0.0.1 REQ - /pip/pypi
//	upstream pypi.org REQ six@1.16.0 /pip/pypi/six/six-1.16.0-py2.py3-none-any.whl
//	upstream pypi.org END six@1.16.0 /pip/pypi/six/six-1.16.0-py2.py3-none-any.whl 200 11.0KB 21ms/24ms
//
// 来源按请求路径首段判定：pip、apt 等协议前缀记 client（包管理器），
// 其余（补斜杠重定向、未知挂载点 404）记 browser；监控页与管理接口不记日志。
// browser 没有缓存判定与回源，进来打一行就够了，End 不再补 END。
//
// 行数由场景决定（见 logging.md）：miss / stale 一律两行（REQ 立即打），
// hit 只有超过慢阈值才多一行 REQ，HEAD 透传只有一行 END；
// 回源才会有 upstream 行，天然成对。
//
// 路径超过 32 字节时压成「前 32 字节......文件名」，同一请求所有行用同一个压缩结果，
// 便于按路径配对，也避免哈希分片目录把一行日志撑到几百字节。
//
// 调用方在入口 Begin 并 defer End；命中本地调 Hit，准备回源调 Upstream，
// 拿到上游响应头后调 SetSource + UpstreamResponse，回源失败调 Fail。
type Access struct {
	log *slog.Logger
	rec *Recorder

	ip    string
	uri   string
	start time.Time
	slow  int64 // 慢阈值（字节）：超过才为 hit 多打一行 REQ

	// 监控页使用的字段：tracker 为 nil（浏览器请求）时不登记任务。
	tracker *stats.Tracker
	mount   string
	key     string
	task    int64
	agent   string
	reqURI  string

	src   string // 来源：client（协议前缀）或 browser（其余）
	label string // 对象标识，如 six@1.16.0 / six@*
	state string // hit / miss / stale / bypass
	head  bool   // HEAD 无正文，命中一律不打 REQ
	size  int64  // 对象字节数（命中取元数据，回源取实际下载量）

	reqSent bool // 已打过 client REQ
	upSent  bool // 已打过 upstream REQ
	upStart time.Time
	upHdrAt time.Time
	upCode  int
	upBytes int64
	upFail  string

	hint   string // 预计的源站（域名）
	source string // 实际命中的源站（域名）

	ended bool
}

// 访问日志的来源取值：路径首段是协议（pip / apt）的请求记 client，其余记 browser。
const (
	SourceClient  = "client"
	SourceBrowser = "browser"
)

// Begin 为一个请求创建访问记录；w 由返回值的 Writer 替换使用。
// src 是日志来源（SourceClient / SourceBrowser），由调用方按路径首段判定；
// browser 进来就打一行，End 不再补 END。
// slowBytes 是慢阈值，0 表示不区分快慢（命中一律单行）。
// tracker 与 mount 只在协议处理器（pip / apt）里传入；浏览器请求传 nil 与空串。
func Begin(log *slog.Logger, w http.ResponseWriter, r *http.Request, slowBytes int64, src string, tracker *stats.Tracker, mount string) *Access {
	a := &Access{
		log:     log,
		rec:     NewRecorder(w),
		ip:      clientIP(r.RemoteAddr),
		uri:     shortURI(r.URL.RequestURI()),
		reqURI:  r.URL.RequestURI(),
		start:   time.Now(),
		slow:    slowBytes,
		head:    r.Method == http.MethodHead,
		src:     src,
		tracker: tracker,
		mount:   mount,
		agent:   r.UserAgent(),
	}
	if src == SourceClient && tracker != nil {
		a.task = tracker.BeginClient(mount, a.ip, a.agent, a.reqURI, a.rec)
	}
	if src == SourceBrowser {
		a.log.Info(fmt.Sprintf("%s %s REQ - %s", a.src, a.ip, a.uri))
	}
	return a
}

// Writer 返回统计用 writer。
func (a *Access) Writer() http.ResponseWriter { return a.rec }

// Label 设置对象标识（如 six@1.16.0、six@*），随后所有行都会带上。
func (a *Access) Label(s string) {
	if s != "" {
		a.label = s
		if a.task != 0 {
			a.tracker.SetLabel(a.task, a.label, a.key)
		}
	}
}

// Key 记录缓存键：监控页据此显示对象路径，并让上游下载任务与客户端任务使用同一个键。
func (a *Access) Key(s string) {
	if s == "" {
		return
	}
	a.key = s
	if a.task != 0 {
		a.tracker.SetLabel(a.task, a.label, a.key)
	}
}

// Client 返回对端 IP，用于把上游下载与客户端任务关联起来。
func (a *Access) Client() string { return a.ip }

// Agent 返回客户端 User-Agent。
func (a *Access) Agent() string { return a.agent }

// RequestURI 返回完整请求路径（监控页展示用，日志仍用压缩后的短路径）。
func (a *Access) RequestURI() string { return a.reqURI }

// Total 记录对象总长度，供监控页计算剩余时间；n < 0 表示未知。
func (a *Access) Total(n int64) {
	if n < 0 {
		return
	}
	if a.size == 0 {
		a.size = n
	}
	if a.task != 0 {
		a.tracker.SetTotal(a.task, n)
	}
}

// Hit 命中本地缓存，不访问源站。size 是已知对象体积，超过慢阈值才多打一行 REQ。
func (a *Access) Hit(source string, size int64) {
	a.SetSource(source)
	a.state = "hit"
	if size > 0 {
		a.size = size
	}
	if a.task != 0 {
		a.tracker.SetState(a.task, "hit")
		a.tracker.Hit(a.mount)
		if size > 0 {
			a.tracker.SetTotal(a.task, size)
		}
	}
	if a.reqSent || a.head || size <= 0 || size <= a.slow {
		return
	}
	a.reqSent = true
	a.log.Info(fmt.Sprintf("%s %s REQ %s %s hit %s",
		a.src, a.ip, a.labelOrDash(), a.uri, fmtSize(size)))
}

// Bypass 标记本次透传（HEAD / 条件请求），只有一行 END，不打断点判定。
func (a *Access) Bypass() {
	if a.state == "" {
		a.state = "bypass"
		if a.task != 0 {
			a.tracker.SetState(a.task, "bypass")
		}
	}
}

// Upstream 标记本次将访问源站：miss 先打 client REQ，再打 upstream REQ。
// hint 是预计的源站地址，可传挂载点的主上游。
func (a *Access) Upstream(hint string) {
	if a.upSent {
		return
	}
	a.upSent = true
	a.upStart = time.Now()
	if a.hint == "" {
		a.hint = hostOf(hint)
	}
	if a.state == "" {
		a.state = "miss"
		if a.task != 0 {
			a.tracker.SetState(a.task, "miss")
		}
	}
	if !a.reqSent && a.state == "miss" {
		a.reqSent = true
		a.log.Info(fmt.Sprintf("%s %s REQ %s %s miss", a.src, a.ip, a.labelOrDash(), a.uri))
	}
	a.log.Info(fmt.Sprintf("upstream %s REQ %s %s", a.peer(), a.labelOrDash(), a.uri))
}

// UpstreamResponse 记录上游响应头到达；行在 End 时连同正文耗时一起打。
func (a *Access) UpstreamResponse(code int) {
	if !a.upSent || !a.upHdrAt.IsZero() {
		return
	}
	a.upHdrAt = time.Now()
	a.upCode = code
}

// UpstreamBytes 记录从上游读入的正文字节数；不设置时按 0 计。
func (a *Access) UpstreamBytes(n int64) {
	if n > 0 {
		a.upBytes = n
		a.size = n
		if a.task != 0 {
			a.tracker.UpstreamBytes(a.mount, n)
		}
	}
}

// Fail 记录回源失败的原因，写进 upstream END 行的 failed 之后。
func (a *Access) Fail(err error) {
	if err == nil || a.upFail != "" {
		return
	}
	a.upFail = failReason(err)
}

// SetSource 记录实际源站；raw 可以是完整 URL 或上游 base。
func (a *Access) SetSource(raw string) {
	if h := hostOf(raw); h != "" {
		a.source = h
	}
}

// End 收尾：先补 upstream END（若已回源），再打 client END。
func (a *Access) End() {
	if a.ended {
		return
	}
	a.ended = true
	// browser 只有进来那一行，没有 REQ/END 配对，收尾时不再打 END。
	if a.src == SourceBrowser {
		return
	}
	now := time.Now()

	if a.upSent {
		a.log.Info(a.upstreamEndLine(now))
	}

	state := a.rec.Header().Get("X-Pipevine-Cache")
	if state == "" {
		state = a.state
	}
	if state == "" {
		state = "-"
	}

	a.log.Info(fmt.Sprintf("%s %s END %s %s %s %d %s %s",
		a.src, a.ip, a.labelOrDash(), a.uri, state,
		a.rec.Status(), fmtSize(a.rec.Bytes()), fmtDur(now.Sub(a.start))))

	a.recordAccess(now, state)
	a.finishStats(state)
}

// recordAccess 把成功命中或回源的对象访问登记进进程内最近访问表。
// 只记协议请求（mount 非空）、带缓存键、状态为 hit / miss / stale 且响应成功的请求；
// HEAD / Range 透传（bypass）与上游 4xx/5xx 不视为缓存对象访问。
func (a *Access) recordAccess(now time.Time, state string) {
	if a.tracker == nil || a.mount == "" || a.key == "" {
		return
	}
	switch state {
	case "hit", "miss", "stale":
	default:
		return
	}
	if a.rec.Status() >= http.StatusBadRequest {
		return
	}
	upstream := a.source
	if upstream == "" {
		upstream = a.hint
	}
	size := a.size
	if size <= 0 {
		size = a.rec.Bytes()
	}
	a.tracker.RecordAccess(stats.AccessRecord{
		Time:     now,
		Mount:    a.mount,
		Key:      a.key,
		Label:    a.label,
		State:    state,
		Client:   a.ip,
		Upstream: upstream,
		Size:     size,
	})
}

// finishStats 把本次请求的最终状态写进进程内统计，并移除活跃任务。
func (a *Access) finishStats(state string) {
	if a.task == 0 {
		return
	}
	a.tracker.SetState(a.task, state)
	a.tracker.BytesServed(a.mount, a.rec.Bytes())
	if state == "miss" || state == "stale" {
		// stale 也尝试过回源，归到未命中，避免「命中和未命中加起来对不上请求数」。
		a.tracker.Miss(a.mount)
	}
	a.tracker.EndWithState(a.task, state)
	a.task = 0
}

// upstreamEndLine 拼源站收尾行：状态码 字节数 头耗时/总耗时，或 failed 原因 总耗时。
func (a *Access) upstreamEndLine(now time.Time) string {
	head := fmt.Sprintf("upstream %s END %s %s", a.peer(), a.labelOrDash(), a.uri)
	if a.upFail != "" {
		return fmt.Sprintf("%s failed %s %s", head, a.upFail, fmtDur(now.Sub(a.upStart)))
	}
	hdrAt := a.upHdrAt
	if hdrAt.IsZero() {
		hdrAt = now
	}
	return fmt.Sprintf("%s %d %s %s/%s", head, a.upCode, fmtSize(a.upBytes),
		fmtDur(hdrAt.Sub(a.upStart)), fmtDur(now.Sub(a.upStart)))
}

// labelOrDash 保证字段位置固定：没有对象标识时写 -。
func (a *Access) labelOrDash() string {
	if a.label == "" {
		return "-"
	}
	return a.label
}

// peer 返回 upstream 行的对端：优先实际源站，其次预计源站。
func (a *Access) peer() string {
	if a.source != "" {
		return a.source
	}
	if a.hint != "" {
		return a.hint
	}
	return "-"
}

// failReason 把回源错误归成一个短词，便于 grep 与统计。
func failReason(err error) string {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return "canceled"
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "connection refused"):
		return "refused"
	case strings.Contains(msg, "no such host"):
		return "dns"
	case strings.Contains(msg, "i/o timeout"):
		return "timeout"
	case strings.Contains(msg, "connection reset"):
		return "reset"
	case strings.Contains(msg, "EOF"):
		return "eof"
	}
	return "error"
}

// clientIP 去掉 RemoteAddr 里的端口。
func clientIP(remoteAddr string) string {
	if host, _, err := net.SplitHostPort(remoteAddr); err == nil {
		return host
	}
	return remoteAddr
}

// hostOf 把上游 URL 归约为站点名（去掉 scheme 与路径）。
func hostOf(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	return u.Host
}

const (
	uriHead = 32       // 压缩时保留的路径前缀字节数
	uriGap  = "......" // 前缀与文件名之间的省略号
)

// shortURI 把超长路径压成「前 32 字节......文件名」。
// 压完不比原文短就原样返回，短路径（含索引页）不受影响；
// 末尾是 / 时取上一段当文件名，保证省略号后面仍有可读的对象名。
func shortURI(uri string) string {
	p := strings.TrimSuffix(uri, "/")
	tail := p
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		tail = p[i+1:]
	}
	if len(uri) <= uriHead+len(uriGap)+len(tail) {
		return uri
	}
	return uri[:uriHead] + uriGap + tail
}

// fmtSize 把字节数写成 823B / 11.0KB / 1.6MB / 2.1GB。
func fmtSize(n int64) string {
	switch {
	case n < 1<<10:
		return strconv.FormatInt(n, 10) + "B"
	case n < 1<<20:
		return fmt.Sprintf("%.1fKB", float64(n)/(1<<10))
	case n < 1<<30:
		return fmt.Sprintf("%.1fMB", float64(n)/(1<<20))
	default:
		return fmt.Sprintf("%.1fGB", float64(n)/(1<<30))
	}
}

// fmtDur 把耗时写成 0ms / 581ms / 1.3s。
func fmtDur(d time.Duration) string {
	if d < time.Second {
		return strconv.FormatInt(d.Milliseconds(), 10) + "ms"
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}
