// routes.json 的生效、热重载与失败落盘。
//
// 三个触发点——内容轮询、SIGHUP、POST /admin/routes/reload——共用 reload 这一条路径：
// 全部串在 reloadMu 上，替换动作只有 applyMounts 末尾那一次原子 Store。
// 校验或构建失败时旧表继续服务，同时把「当前正在使用的配置」原样落到运行目录，
// 让操作者（或 Agent）拿得到真实基线去对照自己改坏的那份文件。
package server

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/eleksbai/pipevine/internal/admin"
	"github.com/eleksbai/pipevine/internal/config"
)

// loadedRoutes 是一次成功生效的路由配置。
//
// raw 是那份文件的原始字节，也就是「当前正在使用的配置」的定义本身；失败落盘写的就是它。
// 不重建为结构化文本：index_ttl 的「没写」与「继承全局」无法还原，ID 是派生的，
// base 补过尾斜杠——重建出来那份会假装自己是权威配置，实际不是。
type loadedRoutes struct {
	raw []byte
	at  time.Time
}

// routesStatus 是监控要读的 reload 侧状态。整体替换（而非逐字段改），
// 这样 admin 轮询时无需拿 reloadMu。
type routesStatus struct {
	path     string
	loadedAt time.Time
	sum      string
	lastErr  string
	lastDump string
	dumps    int
}

// reload 校验并应用 raw。raw 为 nil 表示先自己读文件（SIGHUP / POST 走这条）。
//
// 失败一律保留旧路由表：错误由本函数记录并原样返回给调用方。
func (s *Server) reload(raw []byte) error {
	s.reloadMu.Lock()
	defer s.reloadMu.Unlock()

	if raw == nil {
		b, err := os.ReadFile(s.routesPath)
		if err != nil {
			err = fmt.Errorf("read routes file %s: %w", s.routesPath, err)
			s.logReloadFailure(err, "")
			return err
		}
		raw = b
	}

	// 内容没变就直接返回：一次保存会触发多个文件事件，兜底轮询也会反复读到同一份内容，
	// 而重建的代价是真打盘的（pip 注册表全量 ReadDir、每挂载点一份新 Transport）。
	if l := s.loaded.Load(); l != nil && bytes.Equal(l.raw, raw) {
		s.clearRejection()
		return nil
	}

	mounts, err := config.ParseRoutes(s.routesPath, raw)
	if err == nil {
		s.cfg.FillMountDefaults(mounts)
		err = s.applyMounts(mounts)
	}
	if err != nil {
		dump := s.dumpInUse()
		st := s.statusSnapshot()
		st.lastErr, st.lastDump, st.dumps = err.Error(), dump, st.dumps+1
		s.status.Store(st)
		s.logReloadFailure(err, dump)
		return err
	}

	s.markLoaded(raw, time.Now())
	s.log.Info(fmt.Sprintf("routes applied: %s (%d mount)", s.routesPath, len(mounts)))
	return nil
}

// sumOf 是生效内容的指纹，监控页据此判断「跑的是哪一份」。
func sumOf(raw []byte) string { return fmt.Sprintf("%x", sha256.Sum256(raw)) }

// markLoaded 记下这份已生效内容的原始字节与生效时间，并清掉此前的拒绝记录。
// 启动路径也调用它，否则监控页在第一次热重载之前会显示空指纹与纪元时间。
func (s *Server) markLoaded(raw []byte, at time.Time) {
	s.loaded.Store(&loadedRoutes{raw: raw, at: at})
	st := s.statusSnapshot()
	st.loadedAt, st.sum, st.lastErr = at, sumOf(raw), ""
	s.status.Store(st)
}

// clearRejection 清掉「最近一次拒绝」的展示。
// 改回生效那份是最常见的修复动作，此时内容相同、不会走 markLoaded，不清就会一直挂着 ⚠ 说「仍在用旧表」——
// 而旧表恰恰就是磁盘上这份。只清展示，dumps 作为历史计数保留。
func (s *Server) clearRejection() {
	st := s.statusSnapshot()
	if st.lastErr == "" {
		return
	}
	st.lastErr = ""
	s.status.Store(st)
}

// ReloadRoutes 重新读取并应用 routes.json，实现 admin.Source。
// 轮询已接管日常改动，这条留给「想立刻确认」与「改完想看错误列表」——它不做稳定判据，直接读盘。
func (s *Server) ReloadRoutes() error { return s.reload(nil) }

// PollRoutes 启动 routes.json 的内容轮询，随进程 ctx 结束。
func (s *Server) PollRoutes() {
	go (&config.Poller{
		Path: s.routesPath,
		// 配置被拒绝时 reload 自己已经记录并落盘，这里只上报轮询自身的故障。
		OnContent: func(raw []byte) { _ = s.reload(raw) },
		OnProblem: func(err error) { s.log.Warn("routes poller problem", "err", err) },
	}).Run(s.ctx)
}

// logReloadFailure 记录一次拒绝。dump 为空表示没有落盘（从没成功过，或读不到文件）。
func (s *Server) logReloadFailure(err error, dump string) {
	if dump == "" {
		s.log.Warn("routes rejected, keeping current table", "err", err)
		return
	}
	s.log.Warn("routes rejected, keeping current table", "err", err, "in_use_config_dumped", dump)
}

// inUseDumpName 是拒绝新配置时吐在运行目录的那份基线，固定名、覆盖写。
const inUseDumpName = "routes.inuse.json"

// dumpInUse 把最后一次生效的配置原样写进当前目录，返回落盘路径（失败返回空）。
//
// 用固定名而不是带时间戳：这份文件的用途是「拿当前基线对照你改坏的那份」，
// 历史没有价值，而一个写死的路径能被文档引用、能直接 cat，也不会攒成一堆垃圾。
// 它不会与 routes.json 同名，因此不可能自触发。
func (s *Server) dumpInUse() string {
	l := s.loaded.Load()
	if l == nil {
		return ""
	}
	dir, err := os.Getwd()
	if err != nil {
		s.log.Error("resolve working directory for routes dump failed", "err", err)
		return ""
	}

	name := filepath.Join(dir, inUseDumpName)
	if err := os.WriteFile(name, l.raw, 0o644); err != nil {
		s.log.Error("dump in-use routes failed", "path", name, "err", err)
		return ""
	}
	return name
}

// statusSnapshot 复制当前状态供修改后整体替换。
func (s *Server) statusSnapshot() *routesStatus {
	if st := s.status.Load(); st != nil {
		c := *st
		return &c
	}
	return &routesStatus{path: s.routesPath}
}

// RoutesState 实现 admin.Source：给出路由文件的生效状态与最近一次拒绝的原因。
func (s *Server) RoutesState() admin.RoutesState {
	st := s.statusSnapshot()
	return admin.RoutesState{
		Path:         st.path,
		PollInterval: time.Duration(config.RoutesPoll).String(),
		LoadedAt:     st.loadedAt,
		SHA256:       st.sum,
		LastError:    st.lastErr,
		LastDump:     st.lastDump,
		Dumps:        st.dumps,
		MountCount:   len(*s.routes.Load()),
	}
}
