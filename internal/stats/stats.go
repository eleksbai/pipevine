// Package stats 维护进程内的实时任务与命中计数，供只读监控后台读取。
//
// 这里只保存「当前正在发生」的事情：客户端请求、上游下载；任务结束即从表里删除。
// 每个对象的累计命中次数在缓存清单里（见 internal/cache 的 Alias.Index），
// 这里的 hits / misses / fails / aborts 是本次运行的请求数计数。
// 速率由监控页轮询时顺带计算：两次采样之间的字节增量 / 时间差，因此没人看页面时
// 不产生任何后台开销。
package stats

import (
	"sort"
	"sync"
	"time"
)

// Progress 是能报告「已处理字节数」的任务（客户端响应或上游下载）。
// 两个实现都要求 Bytes 可以被其它 goroutine 并发调用。
type Progress interface {
	Bytes() int64
}

// TaskView 是任务的一次快照。
type TaskView struct {
	ID             int64      `json:"id"`
	Kind           string     `json:"kind"` // client / download
	Mount          string     `json:"mount"`
	Client         string     `json:"client"`
	Agent          string     `json:"agent"`
	URI            string     `json:"uri"`
	Label          string     `json:"label"`
	Key            string     `json:"key"`
	Upstream       string     `json:"upstream"`
	State          string     `json:"state"` // 进行中是过程态，已完成是终态；见 internal/httpx/access.go
	StartedAt      time.Time  `json:"started_at"`
	FinishedAt     *time.Time `json:"finished_at,omitempty"`
	ElapsedSeconds float64    `json:"elapsed_seconds"`
	Bytes          int64      `json:"bytes"`
	Total          int64      `json:"total"`
	Rate           int64      `json:"rate"`        // 字节/秒；已完成任务是全程平均速率
	ETASeconds     float64    `json:"eta_seconds"` // 负数表示总长度未知或速率为 0
}

// MountView 是一个挂载点的进程内累计值。
type MountView struct {
	Hits          int64 `json:"hits"`
	Misses        int64 `json:"misses"`
	Fails         int64 `json:"fails"`  // 回源失败 / 上游不存在 / 本地读盘失败
	Aborts        int64 `json:"aborts"` // 客户端中途断开
	BytesServed   int64 `json:"bytes_served"`
	UpstreamBytes int64 `json:"upstream_bytes"`
	ClientTasks   int   `json:"client_tasks"`
	DownloadTasks int   `json:"download_tasks"`
	ClientRate    int64 `json:"client_rate"`
	DownloadRate  int64 `json:"download_rate"`
}

// Snapshot 是一次完整采样。
type Snapshot struct {
	StartedAt time.Time            `json:"started_at"`
	Now       time.Time            `json:"now"`
	Clients   []TaskView           `json:"clients"`
	Downloads []TaskView           `json:"downloads"`
	Finished  []TaskView           `json:"finished"`
	Mounts    map[string]MountView `json:"mounts"`
}

// AccessRecord 是一次缓存对象访问（命中、回源，或回源失败），由 httpx.Access 在请求结束时登记。
// 它是监控首页「最近访问」的唯一数据来源：只在进程内保留，重启清空。
type AccessRecord struct {
	Time     time.Time `json:"time"`
	Mount    string    `json:"mount"`
	Key      string    `json:"key"`
	Label    string    `json:"label"`
	State    string    `json:"state"` // 终态词
	Client   string    `json:"client"`
	Upstream string    `json:"upstream"`
	Size     int64     `json:"size"`
}

// maxAccessRecords 是最近访问的环形缓冲上限。
const maxAccessRecords = 1000

type task struct {
	id       int64
	kind     string
	mount    string
	client   string
	agent    string
	uri      string
	label    string
	key      string
	upstream string
	state    string
	start    time.Time
	total    int64
	progress Progress

	lastAt    time.Time
	lastBytes int64
	rate      int64
}

type mountCounters struct {
	hits          int64
	misses        int64
	fails         int64
	aborts        int64
	bytesServed   int64
	upstreamBytes int64
}

// Tracker 汇集所有活跃任务与挂载点累计值。
type Tracker struct {
	mu        sync.Mutex
	started   time.Time
	seq       int64
	clients   map[int64]*task
	downloads map[int64]*task
	mounts    map[string]*mountCounters
	// finished 保留最近完成的任务（最多 maxFinished 条），按完成时间倒序。
	finished []TaskView

	// access 是最近访问的环形缓冲：写满后从最旧的位置覆盖。
	accessMu   sync.Mutex
	access     []AccessRecord
	accessNext int
}

// maxFinished 是监控页保留的已完成任务数量。
const maxFinished = 100

// New 创建空的统计表；服务启动时调用一次。
func New() *Tracker {
	return &Tracker{
		started:   time.Now(),
		clients:   map[int64]*task{},
		downloads: map[int64]*task{},
		mounts:    map[string]*mountCounters{},
	}
}

// BeginClient 登记一个客户端请求，返回任务 id。
func (t *Tracker) BeginClient(mount, client, agent, uri string, p Progress) int64 {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seq++
	id := t.seq
	t.clients[id] = &task{
		id:       id,
		kind:     "client",
		mount:    mount,
		client:   client,
		agent:    agent,
		uri:      uri,
		state:    "running",
		start:    time.Now(),
		total:    -1,
		progress: p,
	}
	return id
}

// BeginDownload 登记一条上游下载，返回任务 id。
func (t *Tracker) BeginDownload(mount, client, agent, uri, label, key string, p Progress) int64 {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seq++
	id := t.seq
	t.downloads[id] = &task{
		id:       id,
		kind:     "download",
		mount:    mount,
		client:   client,
		agent:    agent,
		uri:      uri,
		label:    label,
		key:      key,
		state:    "running",
		start:    time.Now(),
		total:    -1,
		progress: p,
	}
	return id
}

// SetLabel 补充任务的对象标识；请求刚进来时还不知道包名。
func (t *Tracker) SetLabel(id int64, label, key string) {
	if t == nil || id == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if tk := t.findLocked(id); tk != nil {
		if label != "" {
			tk.label = label
		}
		if key != "" {
			tk.key = key
		}
	}
}

// SetTotal 记录对象总长度；total < 0 表示未知，忽略。
func (t *Tracker) SetTotal(id int64, total int64) {
	if t == nil || id == 0 || total < 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if tk := t.findLocked(id); tk != nil {
		tk.total = total
	}
}

// SetUpstream 记录实际回源地址（拿到响应头之后才确定）。
func (t *Tracker) SetUpstream(id int64, upstream string) {
	if t == nil || id == 0 || upstream == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if tk := t.findLocked(id); tk != nil {
		tk.upstream = upstream
	}
}

// SetState 更新进行中任务的过程态：running / refetching / revalidating / waiting /
// bypassing / stale_serving。终态由 EndWithState 在请求结束时定格。
func (t *Tracker) SetState(id int64, state string) {
	if t == nil || id == 0 || state == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if tk := t.findLocked(id); tk != nil {
		tk.state = state
	}
}

// EndWithState 结束任务并定格终态（客户端请求是终态词，上游下载是 done / failed）。
func (t *Tracker) EndWithState(id int64, state string) { t.finish(id, state) }

func (t *Tracker) finish(id int64, state string) {
	if t == nil || id == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	tk := t.findLocked(id)
	if tk == nil {
		return
	}
	delete(t.clients, id)
	delete(t.downloads, id)

	if state != "" {
		tk.state = state
	}

	now := time.Now()
	v := t.viewLocked(tk, now)
	v.ElapsedSeconds = now.Sub(tk.start).Seconds()
	if v.ElapsedSeconds > 0 {
		v.Rate = int64(float64(v.Bytes) / v.ElapsedSeconds)
	}
	finishedAt := now
	v.FinishedAt = &finishedAt

	t.finished = append([]TaskView{v}, t.finished...)
	if len(t.finished) > maxFinished {
		t.finished = t.finished[:maxFinished]
	}
}

// Hit 记一次本地命中（终态 hit / hit_revalidated）。
func (t *Tracker) Hit(mount string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.countersLocked(mount).hits++
}

// Miss 记一次问过上游才把内容给出去（终态 miss_fetched / served_stale）。
func (t *Tracker) Miss(mount string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.countersLocked(mount).misses++
}

// Fails 记一次服务侧失败（终态 upstream_error / not_found / local_error）。
func (t *Tracker) Fails(mount string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.countersLocked(mount).fails++
}

// Aborts 记一次客户端中途断开。
func (t *Tracker) Aborts(mount string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.countersLocked(mount).aborts++
}

// BytesServed 累加写给客户端的正文字节数。
func (t *Tracker) BytesServed(mount string, n int64) {
	if t == nil || n <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.countersLocked(mount).bytesServed += n
}

// UpstreamBytes 累加从上游读入的正文字节数。
func (t *Tracker) UpstreamBytes(mount string, n int64) {
	if t == nil || n <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.countersLocked(mount).upstreamBytes += n
}

func (t *Tracker) countersLocked(mount string) *mountCounters {
	c, ok := t.mounts[mount]
	if !ok {
		c = &mountCounters{}
		t.mounts[mount] = c
	}
	return c
}

func (t *Tracker) findLocked(id int64) *task {
	if tk, ok := t.clients[id]; ok {
		return tk
	}
	return t.downloads[id]
}

// RecordAccess 登记一次缓存对象访问；key 为空（非协议请求）时忽略。
func (t *Tracker) RecordAccess(rec AccessRecord) {
	if t == nil || rec.Key == "" {
		return
	}
	if rec.Time.IsZero() {
		rec.Time = time.Now()
	}
	t.accessMu.Lock()
	defer t.accessMu.Unlock()
	if len(t.access) < maxAccessRecords {
		t.access = append(t.access, rec)
		return
	}
	t.access[t.accessNext] = rec
	t.accessNext = (t.accessNext + 1) % maxAccessRecords
}

// RecentAccess 返回最近访问，按时间从新到旧排列；只保留最近 maxAccessRecords 条。
func (t *Tracker) RecentAccess() []AccessRecord {
	if t == nil {
		return nil
	}
	t.accessMu.Lock()
	defer t.accessMu.Unlock()

	n := len(t.access)
	if n == 0 {
		return nil
	}
	out := make([]AccessRecord, 0, n)
	if n < maxAccessRecords {
		for i := n - 1; i >= 0; i-- {
			out = append(out, t.access[i])
		}
		return out
	}
	for i := 0; i < maxAccessRecords; i++ {
		idx := (t.accessNext - 1 - i + maxAccessRecords) % maxAccessRecords
		out = append(out, t.access[idx])
	}
	return out
}

// Snapshot 采样一次：顺带按距上次采样的字节增量算出瞬时速率与剩余时间。
// 第一次采样没有历史增量，用「开始至今的平均速率」兜底，避免刚打开页面全是 0。
func (t *Tracker) Snapshot() Snapshot {
	now := time.Now()
	if t == nil {
		return Snapshot{Now: now}
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	snap := Snapshot{
		StartedAt: t.started,
		Now:       now,
		Clients:   make([]TaskView, 0, len(t.clients)),
		Downloads: make([]TaskView, 0, len(t.downloads)),
		Finished:  append([]TaskView(nil), t.finished...),
		Mounts:    make(map[string]MountView, len(t.mounts)),
	}
	for mount, c := range t.mounts {
		snap.Mounts[mount] = MountView{
			Hits:          c.hits,
			Misses:        c.misses,
			Fails:         c.fails,
			Aborts:        c.aborts,
			BytesServed:   c.bytesServed,
			UpstreamBytes: c.upstreamBytes,
		}
	}

	for _, tk := range t.clients {
		snap.Clients = append(snap.Clients, t.viewLocked(tk, now))
	}
	for _, tk := range t.downloads {
		snap.Downloads = append(snap.Downloads, t.viewLocked(tk, now))
	}
	sort.Slice(snap.Clients, func(i, j int) bool { return snap.Clients[i].StartedAt.Before(snap.Clients[j].StartedAt) })
	sort.Slice(snap.Downloads, func(i, j int) bool { return snap.Downloads[i].StartedAt.Before(snap.Downloads[j].StartedAt) })

	for _, v := range snap.Clients {
		m := snap.Mounts[v.Mount]
		m.ClientTasks++
		m.ClientRate += v.Rate
		snap.Mounts[v.Mount] = m
	}
	for _, v := range snap.Downloads {
		m := snap.Mounts[v.Mount]
		m.DownloadTasks++
		m.DownloadRate += v.Rate
		snap.Mounts[v.Mount] = m
	}
	return snap
}

func (t *Tracker) viewLocked(tk *task, now time.Time) TaskView {
	var bytes int64
	if tk.progress != nil {
		bytes = tk.progress.Bytes()
	}

	tk.rate = sampleRate(tk, now, bytes)

	eta := -1.0
	if tk.total > 0 && tk.rate > 0 {
		remain := tk.total - bytes
		if remain < 0 {
			remain = 0
		}
		eta = float64(remain) / float64(tk.rate)
	}
	return TaskView{
		ID:             tk.id,
		Kind:           tk.kind,
		Mount:          tk.mount,
		Client:         tk.client,
		Agent:          tk.agent,
		URI:            tk.uri,
		Label:          tk.label,
		Key:            tk.key,
		Upstream:       tk.upstream,
		State:          tk.state,
		StartedAt:      tk.start,
		ElapsedSeconds: now.Sub(tk.start).Seconds(),
		Bytes:          bytes,
		Total:          tk.total,
		Rate:           tk.rate,
		ETASeconds:     eta,
	}
}

// sampleRate 用两次采样之间的增量算瞬时速率，并把本次采样记为下一次的基准。
func sampleRate(tk *task, now time.Time, bytes int64) int64 {
	var rate int64
	if tk.lastAt.IsZero() {
		if elapsed := now.Sub(tk.start).Seconds(); elapsed > 0 {
			rate = int64(float64(bytes) / elapsed)
		}
	} else if dt := now.Sub(tk.lastAt).Seconds(); dt > 0 {
		delta := bytes - tk.lastBytes
		if delta > 0 {
			rate = int64(float64(delta) / dt)
		}
	}
	tk.lastAt = now
	tk.lastBytes = bytes
	return rate
}
