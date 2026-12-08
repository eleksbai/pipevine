// Package upstream 实现「有序主备上游 + 选择阶段回退 + 冷却窗口」。
//
// 回退只发生在选择阶段：连接失败、TLS 失败、超时、5xx、429 时切下一个上游；
// 404/410 默认不切换（对象不存在，换上游只是多耗一次带宽），除非挂载点显式开启。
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
	// FallbackOnNotFound 打开后 404/410 也尝试下一个上游（go 语义）。
	FallbackOnNotFound bool
	// Proxy 是回源代理（来自 PIPEVINE_PROXY）；nil 表示直连，
	// 不读 HTTP_PROXY / HTTPS_PROXY / NO_PROXY。
	Proxy *url.URL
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
// 返回的 *http.Response 的 Body 由调用方关闭。
func (p *Pool) Do(ctx context.Context, method string, header http.Header, build func(base *url.URL) (string, error)) (*FetchResult, error) {
	if len(p.targets) == 0 {
		return nil, errors.New("未配置上游")
	}

	now := time.Now()
	var lastErr error
	tried := 0

	tryTarget := func(t *target) (*FetchResult, bool) {
		raw, err := build(t.base)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", t.base, err)
			return nil, false
		}
		req, err := http.NewRequestWithContext(ctx, method, raw, nil)
		if err != nil {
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
			t.fail(now, p.opts.Cooldown, err)
			lastErr = fmt.Errorf("%s: %w", t.base.Host, err)
			p.warnf("源站 %s 失败（%v），尝试下一个", t.base, err)
			return nil, false
		}

		if p.opts.FallbackOnNotFound && notFound(resp.StatusCode) {
			// 必须把失败响应读完并关闭，否则连接无法复用。
			io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			t.fail(now, p.opts.Cooldown, fmt.Errorf("上游返回 %d", resp.StatusCode))
			lastErr = fmt.Errorf("%s: 返回 %d", t.base.Host, resp.StatusCode)
			p.warnf("源站 %s 返回 %d，尝试下一个", t.base, resp.StatusCode)
			return nil, false
		}

		if retriable(resp.StatusCode) {
			// 必须把失败响应读完并关闭，否则连接无法复用。
			io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			t.fail(now, p.opts.Cooldown, fmt.Errorf("上游返回 %d", resp.StatusCode))
			lastErr = fmt.Errorf("%s: 返回 %d", t.base.Host, resp.StatusCode)
			p.warnf("源站 %s 返回 %d，尝试下一个", t.base, resp.StatusCode)
			return nil, false
		}

		// 4xx（含 404/410）是上游的确定性答复，原样交给上层，不切换、不冷却。
		t.ok()
		return &FetchResult{Resp: resp, Upstream: t.base.String()}, true
	}

	// 第一轮跳过冷却中的上游。
	for _, t := range p.targets {
		if t.cooling(now) {
			continue
		}
		tried++
		if res, ok := tryTarget(t); ok {
			return res, nil
		}
	}

	// 全部在冷却中：仍然试一遍，避免整段时间内彻底不可用。
	if tried == 0 {
		for _, t := range p.targets {
			if res, ok := tryTarget(t); ok {
				return res, nil
			}
		}
	}

	if lastErr == nil {
		lastErr = errors.New("所有上游均不可用")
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

func (p *Pool) warnf(format string, args ...any) {
	if p.log != nil {
		p.log.Warn(fmt.Sprintf(format, args...))
	}
}

func notFound(code int) bool {
	return code == http.StatusNotFound || code == http.StatusGone
}

const userAgent = "pipevine/0.1 (+cache; pip/apt)"
