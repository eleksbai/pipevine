// routes.json 的内容轮询：定期按路径重读，稳定且与上次不同才交给调用方应用。
//
// 不用文件监听：watch 描述符会随目录被替换而失效、inotify 在 NFS 上根本不投递、
// 单文件 bind mount 跨不进容器的事件——任何一种都让「自动重载」静默失灵，而进程看起来完全健康。
// 轮询只依赖 open/read，走到哪都是同一套行为；代价是生效延迟最长两个周期，换来的是没有需要维护的监听状态。
//
// 半写入由「连续两个周期读到同一份内容」挡住：truncate→写入 的中间态每次采样都不同，
// 永远凑不出两次一致，残缺那份因此进不了校验，也就不会被误判成「配置写错了」。
package config

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"time"
)

// RoutesPoll 是内容检查周期。读的是几 KB 的小文件（常驻页缓存），1 秒一次的成本可忽略；
// 它同时是稳定判据的采样间隔——一次保存与下一次检查之间只要隔得开，就读不到中间态。
const RoutesPoll = time.Second

// Poller 按 Path 定期检查内容，稳定且与上次已交付的不同才调 OnContent。
//
// OnContent 不回传错误：配置被拒绝是调用方自己的事（它才知道怎么保留旧配置、落证据），
// Poller 只负责「这份内容是完整的、且是新的」。OnProblem 只上报 Poller 自身的故障。
type Poller struct {
	Path      string
	OnContent func(raw []byte)
	OnProblem func(err error)

	decided     string // 已交付过的内容哈希（成功或被拒绝都算）：不记录就会每个周期重复拒绝、重复落证据
	pending     string // 上一轮读到的内容哈希，等下一轮确认它是完整的
	lastProblem string // 同类故障只上报一次（文件消失不该每秒刷一条）
}

// Run 阻塞运行直到 ctx 结束。任何故障都不让它退出：某一轮读不到只是「这一轮没有新配置」，
// 转发面必须照常工作——这也是保留 SIGHUP 与 POST /admin/routes/reload 的理由。
func (p *Poller) Run(ctx context.Context) {
	tick := time.NewTicker(RoutesPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			p.check()
		}
	}
}

// check 读一次内容。与正在生效那份相同就收工（多数周期只有一次 read）；
// 是新内容则先记下，等下一轮读到同一份才认为写完并交付。
func (p *Poller) check() {
	raw, sum, err := p.read()
	if err != nil {
		p.problem(err)
		return
	}
	p.lastProblem = "" // 读到完整内容，此前的故障状态作废

	if sum == p.decided {
		p.pending = ""
		return
	}
	if sum != p.pending {
		p.pending = sum
		return
	}
	p.decided, p.pending = sum, ""
	p.OnContent(raw)
}

func (p *Poller) read() ([]byte, string, error) {
	raw, err := os.ReadFile(p.Path)
	if err != nil {
		return nil, "", fmt.Errorf("read routes file %s: %w", p.Path, err)
	}
	return raw, fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

// problem 上报故障，同类只报一次。
func (p *Poller) problem(err error) {
	if err == nil {
		return
	}
	if msg := err.Error(); msg != p.lastProblem && p.OnProblem != nil {
		p.lastProblem = msg
		p.OnProblem(err)
	}
}
