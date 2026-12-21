// Package fetch 实现「边下载边发送」的落盘通道：
//
//   - 同一缓存键的并发请求单飞合并，共享同一条上游下载
//   - 下载先写临时文件，同时通过 ReadAt 扇出给所有读者：慢读者自己按偏移读，
//     不复制数据、不阻塞快读者
//   - 响应头一到就通知调用方，客户端不必等整个对象落盘
//   - 只有能自证完整的响应才 rename 进缓存（见 bodyComplete）：缓存键按「写完即不可变」
//     命中，一条半截字节一旦落盘就再也没有回源机会
package fetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/eleksbai/pipevine/internal/cache"
	"github.com/eleksbai/pipevine/internal/stats"
)

// Source 建立一条上游响应。返回的 *http.Response 由下载通道负责关闭。
// 第二个返回值是实际命中的上游标识，写入缓存元数据。
type Source func(ctx context.Context) (*http.Response, string, error)

// StatusError 表示上游返回了非 200 的确定性状态（如 404），调用方应原样透传。
type StatusError struct {
	Code int
}

func (e *StatusError) Error() string { return fmt.Sprintf("upstream returned %d", e.Code) }

// Request 描述一次取数请求。
type Request struct {
	Key string
	// Mutable 为 true 时对象按 TTL 复核（索引页、Release 等）。
	Mutable bool
	// Mount / Client / Agent / URI / Label 只用于监控页展示，不参与缓存键。
	Mount  string
	Client string
	Agent  string
	URI    string
	Label  string
	Source Source
	// OnJoin 在本次请求复用他人进行中的下载时回调（发起者不回调）。
	// 必须在这里回调而不是等 Fetch 返回：大对象要传几分钟，返回时早已看不到「等待」这件事。
	OnJoin func()
}

// Downloader 维护「缓存键 → 进行中的下载」映射。
type Downloader struct {
	idleTimeout time.Duration
	baseCtx     context.Context
	tracker     *stats.Tracker

	mu sync.Mutex
	m  map[string]*Download
}

// New 创建下载通道。baseCtx 用于让进行中的下载在进程退出时被取消。
// tracker 可以为 nil（不接监控页）。
func New(baseCtx context.Context, idleTimeout time.Duration, tracker *stats.Tracker) *Downloader {
	if idleTimeout <= 0 {
		idleTimeout = time.Minute
	}
	return &Downloader{idleTimeout: idleTimeout, baseCtx: baseCtx, tracker: tracker, m: map[string]*Download{}}
}

// Download 是一条进行中的下载（也可能已经完成并落盘）。
type Download struct {
	key   string
	alias *cache.Alias
	owner *Downloader
	meta  *cache.Meta

	// taskID 是监控页里的任务 id；未接统计时为 0。
	taskID int64

	tmpPath string
	file    *os.File

	mu   sync.Mutex
	cond *sync.Cond
	size int64 // 已写入磁盘的字节数
	done bool
	err  error
	refs int

	length    int64 // 上游声明的长度，未知为 -1
	ready     chan struct{}
	readyOnce sync.Once
}

// Fetch 返回该缓存键对应的下载通道（新建或复用进行中的下载）。
// 调用方必须在使用完后调用 Release。
func (d *Downloader) Fetch(ctx context.Context, a *cache.Alias, req Request) (*Download, error) {
	mapKey := a.Dir() + "|" + req.Key

	d.mu.Lock()
	if dl, ok := d.m[mapKey]; ok {
		dl.mu.Lock()
		dl.refs++
		dl.mu.Unlock()
		d.mu.Unlock()
		if req.OnJoin != nil {
			req.OnJoin()
		}
		if err := dl.waitReady(ctx); err != nil {
			dl.Release()
			return nil, err
		}
		return dl, nil
	}

	f, tmpPath, err := a.TempFile(req.Key)
	if err != nil {
		d.mu.Unlock()
		return nil, err
	}
	dl := &Download{
		key:     req.Key,
		alias:   a,
		owner:   d,
		tmpPath: tmpPath,
		file:    f,
		refs:    1,
		length:  -1,
		ready:   make(chan struct{}),
		meta:    &cache.Meta{Mutable: req.Mutable},
	}
	dl.cond = sync.NewCond(&dl.mu)
	if d.tracker != nil {
		dl.taskID = d.tracker.BeginDownload(req.Mount, req.Client, req.Agent, req.URI, req.Label, req.Key, dl)
	}
	d.m[mapKey] = dl
	d.mu.Unlock()

	go dl.run(mapKey, req.Source)

	if err := dl.waitReady(ctx); err != nil {
		dl.Release()
		return nil, err
	}
	return dl, nil
}

// waitReady 等待上游响应头到达；ctx 取消则放弃等待（下载本身继续在后台完成）。
func (d *Download) waitReady(ctx context.Context) error {
	select {
	case <-d.ready:
		d.mu.Lock()
		defer d.mu.Unlock()
		return d.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// run 执行真正的下载：写临时文件 + 广播进度。
func (d *Download) run(mapKey string, src Source) {
	ctx, cancel := context.WithCancel(d.owner.baseCtx)
	defer cancel()

	resp, upstreamURL, err := src(ctx)
	if err != nil {
		d.finishEarly(mapKey, err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		d.finishEarly(mapKey, &StatusError{Code: resp.StatusCode})
		return
	}

	d.mu.Lock()
	d.length = resp.ContentLength
	d.meta.Upstream = upstreamURL
	d.meta.ContentType = resp.Header.Get("Content-Type")
	d.meta.ETag = resp.Header.Get("ETag")
	d.meta.LastModified = resp.Header.Get("Last-Modified")
	d.readyOnce.Do(func() { close(d.ready) })
	d.mu.Unlock()

	if d.owner.tracker != nil {
		d.owner.tracker.SetUpstream(d.taskID, upstreamURL)
		d.owner.tracker.SetTotal(d.taskID, resp.ContentLength)
	}

	timer := time.AfterFunc(d.owner.idleTimeout, cancel)
	defer timer.Stop()

	buf := make([]byte, 32<<10)
	var written int64
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := d.file.Write(buf[:n]); werr != nil {
				err = werr
				break
			}
			written += int64(n)
			d.mu.Lock()
			d.size = written
			d.meta.Size = written
			d.cond.Broadcast()
			d.mu.Unlock()
			timer.Reset(d.owner.idleTimeout)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			err = rerr
			break
		}
	}

	if err == nil {
		if verr := bodyComplete(resp, written); verr != nil {
			err = verr
		}
	}
	if err == nil {
		if cerr := d.alias.Commit(d.key, d.tmpPath, d.meta); cerr != nil {
			err = fmt.Errorf("local write failed: %w", cerr)
		}
	} else {
		os.Remove(d.tmpPath)
	}

	d.owner.mu.Lock()
	delete(d.owner.m, mapKey)
	d.owner.mu.Unlock()

	d.mu.Lock()
	d.done = true
	d.err = err
	d.cond.Broadcast()
	refs := d.refs
	d.mu.Unlock()

	if d.owner.tracker != nil {
		state := "done"
		if err != nil {
			state = "failed"
		}
		d.owner.tracker.EndWithState(d.taskID, state)
	}
	if refs == 0 {
		d.file.Close()
	}
}

// chunkedFramed 报告上游是否用 chunked 编码发送正文（Go 把它记在 TransferEncoding 里，
// 同时把 ContentLength 置为 -1）。
func chunkedFramed(resp *http.Response) bool {
	for _, te := range resp.TransferEncoding {
		if strings.EqualFold(te, "chunked") {
			return true
		}
	}
	return false
}

// bodyComplete 判断「读到 EOF」是否等价于「拿到了完整对象」。只有两种定界方式做得到这个
// 承诺：声明了 Content-Length 且字节数对得上，或 chunked 编码自带终止块。
//
// 两者都没有时（HTTP/1.0 靠关连接定界、HTTP/2 上无 content-length 的流，以及中间代理
// 把异常重新包装成「正常结束」），EOF 之外没有任何证据能区分完整与截断。传输层会在
// 长度对不上时报 unexpected EOF，但那条保护不覆盖无长度响应，所以必须在这里补上：
// 宁可如实失败让客户端重试，也不能把半截对象当成完整缓存 —— 缓存键是不可变的，
// 命中后永不再回源，脏一份就一直发给所有人。
func bodyComplete(resp *http.Response, written int64) error {
	switch {
	case resp.ContentLength >= 0 && written != resp.ContentLength:
		return fmt.Errorf("upstream body truncated: got %d of %d bytes", written, resp.ContentLength)
	case resp.ContentLength < 0 && !chunkedFramed(resp):
		return fmt.Errorf("upstream body has no end marker: %d bytes with neither Content-Length nor chunked framing", written)
	}
	return nil
}

// finishEarly 在拿到可用响应前就失败：唤醒等待者。
func (d *Download) finishEarly(mapKey string, err error) {
	os.Remove(d.tmpPath)

	d.owner.mu.Lock()
	delete(d.owner.m, mapKey)
	d.owner.mu.Unlock()

	d.mu.Lock()
	d.done = true
	d.err = err
	d.readyOnce.Do(func() { close(d.ready) })
	d.cond.Broadcast()
	refs := d.refs
	d.mu.Unlock()

	if d.owner.tracker != nil {
		d.owner.tracker.EndWithState(d.taskID, "failed")
	}
	if refs == 0 {
		d.file.Close()
	}
}

// Key 返回缓存键。
func (d *Download) Key() string { return d.key }

// Bytes 返回已写入磁盘（即已从上游读到）的字节数，实现 stats.Progress。
// 监控页会在另一个 goroutine 里读它。
func (d *Download) Bytes() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.size
}

// Meta 返回元数据快照。
func (d *Download) Meta() cache.Meta {
	d.mu.Lock()
	defer d.mu.Unlock()
	return *d.meta
}

// ContentType 返回上游声明的内容类型。
func (d *Download) ContentType() string { return d.Meta().ContentType }

// ContentLength 返回上游声明的对象长度，未知时为 -1。
func (d *Download) ContentLength() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.length
}

// ReadAt 实现 io.ReaderAt：数据未到达时阻塞等待，下载完成且读尽时返回 io.EOF。
func (d *Download) ReadAt(p []byte, off int64) (int, error) {
	d.mu.Lock()
	for {
		if off < d.size {
			break
		}
		if d.done {
			err := d.err
			d.mu.Unlock()
			if err != nil {
				return 0, err
			}
			return 0, io.EOF
		}
		d.cond.Wait()
	}
	avail := d.size - off
	d.mu.Unlock()

	if int64(len(p)) > avail {
		p = p[:avail]
	}
	n, err := d.file.ReadAt(p, off)
	if errors.Is(err, io.EOF) && n > 0 {
		err = nil
	}
	return n, err
}

// Reader 返回一个从 0 开始顺读的 io.Reader（独立游标，可多路复用）。
func (d *Download) Reader() io.Reader { return &reader{d: d} }

type reader struct {
	d   *Download
	off int64
}

func (r *reader) Read(p []byte) (int, error) {
	n, err := r.d.ReadAt(p, r.off)
	r.off += int64(n)
	return n, err
}

// CopyTo 把数据边到达边写到 w；每个块写完后调用 flush 推送给客户端。
// flush 可为 nil。下载中途出错时返回该错误（此时客户端会收到截断的响应）。
func (d *Download) CopyTo(w io.Writer, flush func()) error {
	buf := make([]byte, 32<<10)
	var off int64
	for {
		n, err := d.ReadAt(buf, off)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
			off += int64(n)
			if flush != nil {
				flush()
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// Release 归还引用；最后一个引用且下载结束后关闭文件句柄。
func (d *Download) Release() {
	d.mu.Lock()
	d.refs--
	refs := d.refs
	done := d.done
	d.mu.Unlock()

	if refs == 0 && done {
		d.file.Close()
	}
}
