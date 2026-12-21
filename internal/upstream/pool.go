// Package upstream 实现「有序主备上游 + 选择阶段回退 + 冷却窗口」。
//
// 回退只发生在选择阶段：连接失败、TLS 失败、超时、5xx、429 时切下一个上游；
// 404/410 默认不切换（对象不存在，换上游只是多耗一次带宽），除非挂载点显式开启。
// 开启后 404/410 也继续问下一个上游，并把「所有上游都说不存在」原样交还给上层：
// 它意味着镜像站还没同步到新包，而不是源站故障，因此不冷却、也不折成 502。
// 一旦开始向客户端写字节就绝不切换（见设计文档 2.3）。
package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Options 是连接池参数。
type Options struct {
	HeaderTimeout time.Duration
	Cooldown      time.Duration
	// FallbackOnNotFound 打开后 404/410 也尝试下一个上游（go 语义），
	// 用于主上游是镜像站、尚未同步到新包的场景。
	FallbackOnNotFound bool
	// Proxy 是回源代理（来自 config.json 的 proxy 板块）；nil 表示直连，
	// 不读 HTTP_PROXY / HTTPS_PROXY / NO_PROXY。
	Proxy *url.URL
	// Mount 是挂载点前缀，只进日志，不参与回源。
	Mount string
	// Logger 可选：记录上游失败与切换，便于定位弱网问题。
	Logger *slog.Logger
}

// target 是一个上游及其实时状态。
type target struct {
	base *url.URL

	mu       sync.Mutex
	coolTill time.Time
	lastErr  string
}

func (t *target) cooling(now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return now.Before(t.coolTill)
}

func (t *target) fail(now time.Time, cooldown time.Duration, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.coolTill = now.Add(cooldown)
	if err != nil {
		t.lastErr = err.Error()
	}
}

func (t *target) ok() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.coolTill = time.Time{}
	t.lastErr = ""
}

// Pool 是一组有序上游。
type Pool struct {
	targets []*target
	opts    Options
	client  *http.Client
	log     *slog.Logger
}

// New 构建连接池。
func New(bases []*url.URL, opts Options) *Pool {
	if opts.HeaderTimeout <= 0 {
		opts.HeaderTimeout = 30 * time.Second
	}
	if opts.Cooldown <= 0 {
		opts.Cooldown = 30 * time.Second
	}
	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   10 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: opts.HeaderTimeout,
		ExpectContinueTimeout: 2 * time.Second,
		MaxIdleConns:          128,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
		// 缓存的是上游原始字节：禁止透明解压，Content-Length 才可信。
		DisableCompression: true,
	}
	// 代理只认显式配置：Transport.Proxy 为 nil 即直连，不读环境变量里的
	// HTTP_PROXY / HTTPS_PROXY / NO_PROXY。
	if opts.Proxy != nil {
		transport.Proxy = http.ProxyURL(opts.Proxy)
	}
	p := &Pool{opts: opts, client: &http.Client{Transport: transport}, log: opts.Logger}
	for _, b := range bases {
		p.targets = append(p.targets, &target{base: b})
	}
	return p
}

// Client 返回底层 HTTP 客户端（已设置连接与响应头超时，不设整体超时以支持大文件流式传输）。
func (p *Pool) Client() *http.Client { return p.client }

// FetchResult 是回源结果。
type FetchResult struct {
	Resp     *http.Response
	Upstream string
}

// Do 依次尝试上游，用 build 生成该上游下的绝对请求 URL。
//
// build 返回 error 时视为该上游不可用（例如上游 base 与目标 URL 不匹配），继续下一个。
// label 是日志里的对象标识（pip 的包@版本，其它协议传相对路径），不参与回源。
// 返回的 *http.Response 的 Body 由调用方关闭。
func (p *Pool) Do(ctx context.Context, method string, header http.Header, label string, build func(base *url.URL) (string, error)) (*FetchResult, error) {
	if len(p.targets) == 0 {
		return nil, errors.New("no upstream configured")
	}

	now := time.Now()
	var lastErr error

	// lastMiss 是最后一个「确定不存在」的答复：全部上游都回 404/410 时原样交出，
	// 让上层继续回 404（pip 才能说「包不存在」）；否则只是白占一个连接。
	var lastMiss *FetchResult
	// hard 记录是否出现过非 404 的失败（连不上、5xx/429、base 不匹配）。
	// 只要出现过，就不能把剩下的 404 当成结论——还有上游没被问到。
	hard := false

	dropMiss := func() {
		if lastMiss == nil {
			return
		}
		// 必须把失败响应读完并关闭，否则连接无法复用。
		io.Copy(io.Discard, io.LimitReader(lastMiss.Resp.Body, 64<<10))
		lastMiss.Resp.Body.Close()
		lastMiss = nil
	}
	defer dropMiss()

	tryTarget := func(t *target, next string) (*FetchResult, bool) {
		raw, err := build(t.base)
		if err != nil {
			hard = true
			lastErr = fmt.Errorf("%s: %w", t.base, err)
			p.warnFallback(label, t.base, fmt.Sprintf("failed (%v)", err), next)
			return nil, false
		}
		req, err := http.NewRequestWithContext(ctx, method, raw, nil)
		if err != nil {
			hard = true
			lastErr = err
			return nil, false
		}
		for k, vs := range header {
			if http.CanonicalHeaderKey(k) == "Accept-Encoding" {
				continue
			}
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		req.Header.Set("User-Agent", userAgent)

		resp, err := p.client.Do(req)
		if err != nil {
			hard = true
			t.fail(now, p.opts.Cooldown, err)
			lastErr = fmt.Errorf("%s: %w", t.base.Host, err)
			p.warnFallback(label, t.base, fmt.Sprintf("failed (%v)", err), next)
			return nil, false
		}

		if p.opts.FallbackOnNotFound && notFound(resp.StatusCode) {
			// 404/410 是「这个对象在这个上游没有」的对象级答复，不是源站故障：
			// 不冷却（否则一个还没同步的新包会把整个主上游踢出窗口），继续问下一个，
			// 并把这份答复留到最后——全都不存在时交给上层回 404 而不是 502。
			dropMiss()
			lastMiss = &FetchResult{Resp: resp, Upstream: t.base.String()}
			lastErr = fmt.Errorf("%s: returned %d", t.base.Host, resp.StatusCode)
			p.warnFallback(label, t.base, fmt.Sprintf("no data (%d)", resp.StatusCode), next)
			return nil, false
		}

		if retriable(resp.StatusCode) {
			hard = true
			// 必须把失败响应读完并关闭，否则连接无法复用。
			io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			t.fail(now, p.opts.Cooldown, fmt.Errorf("upstream returned %d", resp.StatusCode))
			lastErr = fmt.Errorf("%s: returned %d", t.base.Host, resp.StatusCode)
			p.warnFallback(label, t.base, fmt.Sprintf("failed (%d)", resp.StatusCode), next)
			return nil, false
		}

		// 4xx（含 404/410）是上游的确定性答复，原样交给上层，不切换、不冷却。
		t.ok()
		return &FetchResult{Resp: resp, Upstream: t.base.String()}, true
	}

	// 先按尝试顺序排好：第一轮跳过冷却中的上游并记下来（后面可能要补问），
	// 日志也靠这个顺序给出「下一个上游」是谁。
	skipped := make([]*target, 0, len(p.targets))
	order := make([]*target, 0, len(p.targets))
	for _, t := range p.targets {
		if t.cooling(now) {
			skipped = append(skipped, t)
			continue
		}
		order = append(order, t)
	}

	// 全部在冷却中：仍然试一遍，避免整段时间内彻底不可用。
	if len(order) == 0 {
		order, skipped = skipped, nil
	}

	// nextOf 返回本次之后还会被问到的上游；空串表示没有下一个。
	nextOf := func(list []*target, i int) string {
		if i+1 < len(list) {
			return list[i+1].base.String()
		}
		if len(skipped) > 0 {
			return skipped[0].base.String()
		}
		return ""
	}

	for i, t := range order {
		if res, ok := tryTarget(t, nextOf(order, i)); ok {
			return res, nil
		}
	}

	// 404 回退下，若还有冷却中的上游没被问到，就不能下「所有上游都不存在」的结论：
	// 补问这些上游再定论。只在即将返回 404 时发生，不给正常路径加成本；
	// 若冷却上游仍不可用会置 hard，最终如实回错误而不是假装 404。
	if lastMiss != nil && !hard && len(skipped) > 0 {
		for i, t := range skipped {
			next := ""
			if i+1 < len(skipped) {
				next = skipped[i+1].base.String()
			}
			if res, ok := tryTarget(t, next); ok {
				return res, nil
			}
		}
	}

	// 所有被问到的上游都说「不存在」：把最后一份答复交还给上层（回 404，不折成 502）。
	if lastMiss != nil && !hard {
		res := lastMiss
		lastMiss = nil
		return res, nil
	}

	if lastErr == nil {
		lastErr = errors.New("all upstreams unavailable")
	}
	return nil, lastErr
}

// Join 把挂载点内的相对路径（已转义）拼到上游 base 后面。
func Join(base *url.URL, rel string) string {
	var b strings.Builder
	b.WriteString(base.Scheme)
	b.WriteString("://")
	b.WriteString(base.Host)
	b.WriteString(base.EscapedPath())
	b.WriteString(rel)
	return b.String()
}

// GetURL 直连一个绝对 URL（用于映射表登记过的文件请求，不再参与上游选择）。
func (p *Pool) GetURL(ctx context.Context, method, raw string, header http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, raw, nil)
	if err != nil {
		return nil, err
	}
	for k, vs := range header {
		if http.CanonicalHeaderKey(k) == "Accept-Encoding" {
			continue
		}
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	req.Header.Set("User-Agent", userAgent)
	return p.client.Do(req)
}

func retriable(code int) bool {
	return code >= 500 || code == http.StatusTooManyRequests
}

// warnFallback 记录一次选择阶段的失败或落空，供定位「为什么切了下游」。
//
// 全英文、无 k=v 前缀，人一眼能读：挂载点 → 对象 → 当前上游 → 结论：
//
//	/pip/pypi/ six@* https://mirror/simple/ no data (404), trying next https://up/simple/
func (p *Pool) warnFallback(label string, from *url.URL, what, next string) {
	if p.log == nil {
		return
	}
	if label == "" {
		label = "-"
	}
	tail := "no more upstream"
	if next != "" {
		tail = "trying next " + next
	}
	head := label + " " + from.String()
	if p.opts.Mount != "" {
		head = p.opts.Mount + " " + head
	}
	p.log.Warn(head + " " + what + ", " + tail)
}

func notFound(code int) bool {
	return code == http.StatusNotFound || code == http.StatusGone
}

const userAgent = "pipevine/0.1 (+cache; pip/apt)"
