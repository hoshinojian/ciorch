// Package daemon 是守护循环（§3.9）：每仓独立定时器，间隔按活跃/空闲动态
// 切换；每轮 observe → decide → budget → 执行 → 原子写状态；启动取 flock
// 防双开。webhook 触发（2s 防抖）在阶段 4 接入——Trigger 即为其入口。
package daemon

import (
	"context"
	"fmt"
	"log"
	"maps"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"time"

	"github.com/hoshinojian/ciorch/internal/githubapp"

	"github.com/hoshinojian/ciorch/internal/budget"
	"github.com/hoshinojian/ciorch/internal/config"
	"github.com/hoshinojian/ciorch/internal/decide"
	"github.com/hoshinojian/ciorch/internal/engine"
	"github.com/hoshinojian/ciorch/internal/incident"
	"github.com/hoshinojian/ciorch/internal/machine"
	"github.com/hoshinojian/ciorch/internal/state"
)

// 默认轮询间隔（§3.6.6；global.tuning 覆盖在 config 侧解析，此处接口注入）。
const (
	defaultPollActive = 15 * time.Second
	defaultPollIdle   = 60 * time.Second
)

// Clock 注入时间（测试）。
type Clock func() time.Time

// persisted 是 state.json 的落盘形态（决策记忆 + 当日预算累计 + 事故表 + LLM 日额）。
type persisted struct {
	Repos     map[string]decide.RepoState `json:"repos"`
	Budget    *budget.BudgetSnapshot      `json:"budget,omitempty"`
	Incidents []incident.Incident         `json:"incidents,omitempty"`
	LLMDay    *LLMDaySnapshot             `json:"llm_day,omitempty"`
}

// LLMDaySnapshot 是 LLM 每日调用计数的持久化形态。
type LLMDaySnapshot struct {
	DayUTC string `json:"day_utc"`
	Count  int    `json:"count"`
}

// Daemon 是守护进程。
type Daemon struct {
	Cfg                  *config.Config
	Engine               *engine.Engine
	Budget               *budget.Budget
	Log                  *log.Logger
	PollActive, PollIdle time.Duration
	Now                  Clock
	// DryRun = shadow 模式：只观察与决策，不执行任何动作（§3.8）。
	DryRun bool
	// Usage 返回并清零一小时用量统计（nil = 不打小时日志）。
	Usage    func() githubapp.UsageStats
	LowQuota func(string, time.Time) bool
	// Incidents 是事故模块（阶段 5；nil = 未接线，仅引擎日志）。
	// 每轮喂时间线与 Tick（诊断轮推进/安静恢复）。
	Incidents *incident.Manager

	saveMu    sync.Mutex // 串行取快照并落盘，防止较旧快照最后覆盖新状态
	mu        sync.Mutex
	triggers  map[string]chan struct{}
	lastStats map[string]engine.RoundStats // 仓 → 最近一轮 Q 等（active 判定与摘要）

	// 只由完整观察刷新各仓健康截止时间。
	healthyUntil map[string]time.Time
	budgetAsOf   time.Time
	globalSpent  float64
	// Handler 是 HTTP 面（webhook/healthz/status）；nil = 不起 HTTP。
	Handler http.Handler
	// ListenAddr 是 HTTP 监听地址（只监听 127.0.0.1，公网由 Caddy 反代）。
	ListenAddr string
}

// New 构造。global.tuning 的 poll_active/poll_idle 覆盖默认轮询间隔
// （§3.6.6；决策阈值键在 engine.Reconcile 经 decide.ApplyTuning 生效）。
func New(cfg *config.Config, e *engine.Engine, b *budget.Budget, lg *log.Logger) *Daemon {
	if lg == nil {
		lg = log.Default()
	}
	d := &Daemon{
		Cfg: cfg, Engine: e, Budget: b, Log: lg,
		PollActive: defaultPollActive, PollIdle: defaultPollIdle,
		Now:          time.Now,
		triggers:     map[string]chan struct{}{},
		lastStats:    map[string]engine.RoundStats{},
		healthyUntil: map[string]time.Time{},
	}
	for k, dst := range map[string]*time.Duration{"poll_active": &d.PollActive, "poll_idle": &d.PollIdle} {
		if v, ok := cfg.Global.Tuning[k]; ok {
			dur, err := time.ParseDuration(v)
			if err != nil || dur <= 0 {
				lg.Printf("global.tuning %s=%q 非法（须为正时长），用默认 %v", k, v, *dst)
				continue
			}
			*dst = dur
		}
	}
	return d
}

// HealthDeadline 返回各仓健康截止时间的最小值。任一仓尚未成功则返回零值。
func (d *Daemon) HealthDeadline() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	var oldest time.Time
	for _, repo := range d.Cfg.Repos {
		when := d.healthyUntil[repo.Repo]
		if when.IsZero() {
			return time.Time{}
		}
		if oldest.IsZero() || when.Before(oldest) {
			oldest = when
		}
	}
	return oldest
}

// StatusSnapshot 只读最近的内存快照。保留旧字段，不暴露诊断原文、IP 或日志。
func (d *Daemon) StatusSnapshot() any {
	d.mu.Lock()
	stats := maps.Clone(d.lastStats)
	asOf, spent := d.budgetAsOf, d.globalSpent
	d.mu.Unlock()
	now := d.Now().UTC()
	states := d.Engine.StatesSnapshot()
	type issue struct {
		Type, State, IssueRepo string
		IssueNumber            int64
	}
	type repoView struct {
		Q, I, P, N          int
		QAge                time.Duration
		Complete            bool
		Breaker             string
		Machines            int
		MachineStates       map[string]decide.MachineState
		OpenIncidents       []issue
		PendingCreate       machine.PendingCreate `json:",omitzero"`
		PausedUntil         time.Time             `json:",omitzero"`
		GlobalSpentTodayUSD *float64
		BudgetAsOf          time.Time `json:",omitzero"`
	}
	out := make(map[string]*repoView, len(d.Cfg.Repos))
	for _, r := range d.Cfg.Repos {
		repo := r.Repo
		st, rs := stats[repo], states[repo]
		rv := &repoView{Q: st.Q, I: st.I, P: st.P, N: st.N, QAge: st.QAge, Complete: st.Complete, Breaker: rs.Breaker.State,
			PendingCreate: rs.PendingCreate, Machines: len(rs.Machines), MachineStates: rs.Machines, OpenIncidents: []issue{}}
		if now.Before(rs.PausedUntil) {
			rv.PausedUntil = rs.PausedUntil
		}
		if !asOf.IsZero() && asOf.Truncate(24*time.Hour).Equal(now.Truncate(24*time.Hour)) {
			rv.GlobalSpentTodayUSD = &spent
			rv.BudgetAsOf = asOf
		}
		out[repo] = rv
	}
	if d.Incidents != nil {
		for _, inc := range d.Incidents.Snapshot() {
			if rv := out[inc.Repo]; rv != nil && inc.State != incident.StateResolved {
				rv.OpenIncidents = append(rv.OpenIncidents, issue{inc.Type, inc.State, inc.IssueRepo, inc.IssueNumber})
			}
		}
	}
	return out
}

// Trigger 请求某仓立即 reconcile（webhook 入口，阶段 4 接入；重复触发合并）。
func (d *Daemon) Trigger(repo string) {
	d.mu.Lock()
	ch := d.triggers[repo]
	d.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default: // 已有待处理的触发，合并
		}
	}
}

// Run 主循环；ctx 取消即退出。
func (d *Daemon) Run(ctx context.Context) error {
	lockPath := filepath.Join(d.Cfg.StateDir, "ciorch.lock")
	unlock, err := state.Lock(lockPath)
	if err != nil {
		return err
	}
	defer unlock()

	// 恢复决策记忆与当日预算累计
	var p persisted
	statePath := filepath.Join(d.Cfg.RuntimeDir(d.DryRun), "state.json")
	if d.Incidents != nil && d.DryRun {
		d.Incidents.DryRun = true
	}
	if _, err := state.Load(statePath, &p); err != nil {
		d.Log.Printf("恢复状态失败（按全新启动）: %v", err)
	}
	if p.Repos != nil {
		d.Engine.States = p.Repos
	}
	// 预算当日累计恢复（守护重启不清零——复审修正：此前只在内存）
	if p.Budget != nil {
		d.Budget.Restore(d.Now(), *p.Budget)
		d.Log.Printf("恢复当日预算累计：%s 已花 %.2f USD", p.Budget.DayUTC, p.Budget.SpentToday)
	}
	// 事故表与 LLM 日额恢复
	if d.Incidents != nil {
		if len(p.Incidents) > 0 {
			d.Incidents.Restore(p.Incidents)
		}
		if p.LLMDay != nil {
			d.Incidents.RestoreLLM(p.LLMDay.DayUTC, p.LLMDay.Count)
		}
	}
	// 取锁并恢复完状态后才接收 webhook 和状态查询。
	// HTTP 面（§3.11）：webhook 触发 reconcile（防抖由 Trigger 合并）、
	// healthz/status 只读——dry-run 下同样零写入（webhook 只入缓存+触发）。
	if d.Handler != nil && d.ListenAddr != "" {
		srv := &http.Server{Addr: d.ListenAddr, Handler: d.Handler}
		ln, err := net.Listen("tcp", d.ListenAddr)
		if err != nil {
			return fmt.Errorf("HTTP 监听 %s: %w", d.ListenAddr, err)
		}
		go func() {
			<-ctx.Done()
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
		}()
		go func() {
			if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
				d.Log.Printf("HTTP 服务退出: %v", err)
			}
		}()
		d.Log.Printf("HTTP 监听 %s（/webhook /healthz /status）", d.ListenAddr)
	}

	// 每小时打印限流余量（shadow 观察项：24h API 健壮性）
	go func() {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if d.Usage != nil {
					u := d.Usage()
					d.Log.Printf("api-usage 1h: requests=%d 304=%d remaining %d→%d",
						u.Requests, u.NotModified, u.RemainingStart, u.RemainingEnd)
				}
			}
		}
	}()

	var wg sync.WaitGroup
	if d.Incidents != nil && len(d.Engine.Providers) > 0 {
		wg.Go(func() { d.loopOrphans(ctx, statePath) })
	}
	for _, r := range d.Cfg.Repos {
		ch := make(chan struct{}, 1)
		d.mu.Lock()
		d.triggers[r.Repo] = ch
		d.mu.Unlock()
		wg.Add(1)
		go func(repo config.RepoEntry, trigger chan struct{}) {
			defer wg.Done()
			d.loopRepo(ctx, repo, trigger, statePath)
		}(r, ch)
	}
	wg.Wait()
	return nil
}

// loopOrphans 每个守护进程只启动一个扫描循环。独立于各仓触发和忙闲轮询，
// 单个池查询失败仍报告其他池的孤儿，不将缺失的条目视为恢复。
func (d *Daemon) loopOrphans(ctx context.Context, statePath string) {
	for ctx.Err() == nil {
		inventory, err := d.Engine.ScanInventory(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			d.Log.Printf("[orphan] 扫描不完整: %v", err)
		} else {
			now := d.Now().UTC()
			spent := d.Budget.SpentToday(now, inventory.Live)
			d.mu.Lock()
			d.globalSpent, d.budgetAsOf = spent, now
			d.mu.Unlock()
		}
		if d.Incidents.ReportOrphans(ctx, inventory.Orphans, err == nil) {
			d.persist(statePath, "orphan")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(d.PollIdle):
		}
	}
}

func (d *Daemon) loopRepo(ctx context.Context, repo config.RepoEntry, trigger chan struct{}, statePath string) {
	// 启动即立即 reconcile 一次（§3.9）
	next := d.round(ctx, repo, statePath)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(next):
		case <-trigger:
		}
		next = d.round(ctx, repo, statePath)
	}
}

// round 一轮：reconcile（带全局建机配额）→ 摘要日志 → 持久化 → 返回下轮间隔。
func (d *Daemon) round(ctx context.Context, repo config.RepoEntry, statePath string) time.Duration {
	now := d.Now()

	acts, stats, err := d.Engine.Reconcile(ctx, repo, d.DryRun)
	if err != nil {
		d.Log.Printf("[%s] reconcile 失败: %v", repo.Repo, err)
	}
	d.mu.Lock()
	d.lastStats[repo.Repo] = stats
	if stats.Complete {
		// 先标记观察已完成，避免后续诊断或持久化延迟造成误报。
		d.healthyUntil[repo.Repo] = now.Add(3 * d.PollIdle)
	}
	d.mu.Unlock()

	// 摘要一行（§3.9：repo=… Q=… QAge=… I=… P=… N=… actions=[…] complete=…）
	summary := fmt.Sprintf("Q=%d QAge=%v I=%d P=%d N=%d actions=[%s] complete=%v",
		stats.Q, stats.QAge, stats.I, stats.P, stats.N, kindsOf(acts), stats.Complete)
	d.Log.Printf("[%s] %s", repo.Repo, summary)

	// 事故模块：喂时间线 + 推进诊断轮/安静恢复（§3.10.1）
	if d.Incidents != nil {
		d.Incidents.Note(repo.Repo, "observe", summary)
		if err == nil {
			d.Incidents.Tick(ctx, repo.Repo)
		}
	}

	d.persist(statePath, repo.Repo)
	next := d.nextInterval(repo, now)
	if stats.Complete && next > d.PollIdle {
		d.mu.Lock()
		d.healthyUntil[repo.Repo] = now.Add(3 * next)
		d.mu.Unlock()
	}
	return next
}

func (d *Daemon) persist(statePath, repo string) {
	d.saveMu.Lock()
	defer d.saveMu.Unlock()
	// 原子写状态（锁内深拷贝快照 + 当日预算累计 + 事故表 + LLM 日额）
	snap := d.Budget.Snapshot(d.Now())
	p := persisted{Repos: d.Engine.StatesSnapshot(), Budget: &snap}
	if d.Incidents != nil {
		p.Incidents = d.Incidents.Snapshot()
		if day, n := d.Incidents.LLMUsage(); day != "" {
			p.LLMDay = &LLMDaySnapshot{DayUTC: day, Count: n}
		}
	}
	if err := state.Save(statePath, p); err != nil {
		d.Log.Printf("[%s] 状态持久化失败: %v", repo, err)
	}
}

// active 判定（§3.6.6 poll_active 的条件）：Q>0、冷启在途、有 busy runner
// 或有未结事故、正在补救的机器。
func (d *Daemon) active(repo config.RepoEntry) bool {
	d.mu.Lock()
	stats := d.lastStats[repo.Repo]
	d.mu.Unlock()
	if stats.Q > 0 || (d.Incidents != nil && d.Incidents.HasActive(repo.Repo)) {
		return true
	}
	st := d.Engine.RepoSnapshot(repo.Repo)
	for _, m := range st.Machines {
		if m.Remedy != "" {
			return true
		}
		if !m.BusySince.IsZero() {
			return true
		}
		if m.FirstOnlineAt.IsZero() {
			return true // 冷启在途
		}
	}
	return false
}

func (d *Daemon) nextInterval(repo config.RepoEntry, now time.Time) time.Duration {
	dur := d.PollIdle
	if d.active(repo) {
		dur = d.PollActive
	}
	if d.LowQuota != nil && d.LowQuota(repo.Repo, now) {
		dur *= 4
		d.Log.Printf("[WARN][%s] GitHub API 余量低于 10%%，本轮轮询间隔延至 %v", repo.Repo, dur)
	}
	return dur
}

// kindsOf 动作名列表（摘要行用）。
func kindsOf(acts []decide.Action) string {
	kinds := ""
	for _, a := range acts {
		if kinds != "" {
			kinds += ","
		}
		kinds += string(a.Kind)
	}
	if kinds == "" {
		kinds = "无"
	}
	return kinds
}
