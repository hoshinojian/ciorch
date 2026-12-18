// Package decide 是 ciorch 的纯决策核心（§3.6）：输入一轮观察（observe.Obs）
// 与上轮 RepoState，输出动作与新 RepoState。相同输入恒定输出；不读时钟、
// 不做 IO、不打日志——理由写进 Action.Reason。
//
// 场景矩阵（§3.6.5）：A 假活 / B 冷启失败 / C 掉线 / D job 卡死 / E label
// 无人能满足 / F 配额（budget 层）/ G 外部 runner 假活 / H 观察失败 /
// I 建机报错（执行结果回填，见 RecordCreateResult）/ J 孤儿机器。
// F 在 internal/budget；J 在 internal/engine——孤儿带公共 tag 但无仓 tag，
// 不出现在任何仓的 Obs 里，需全局扫描才能看见。
package decide

import (
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/hoshinojian/ciorch/internal/machine"
	"github.com/hoshinojian/ciorch/internal/observe"
)

// ActionKind 是动作类型（§3.8）。
type ActionKind string

const (
	ActCreate      ActionKind = "create"              // 建机（异步，不等 IP）
	ActDrain       ActionKind = "drain"               // 先注销注册，成功后删 droplet
	ActForceDelete ActionKind = "force-delete"        // 先删 droplet 再删注册
	ActRemoveReg   ActionKind = "remove-registration" // 清 offline 残留注册
	ActSSHAct      ActionKind = "ssh-act"             // 经 ssh 调机器 cirunner act
	ActIncident    ActionKind = "incident"            // 交给 incident 模块
)

// Action 是一轮决策产生的单个动作。
type Action struct {
	Kind         ActionKind
	DropletID    string
	DropletName  string
	RunnerID     int64
	RunnerName   string
	SSHAct       string // restart-runner / stop-runner / clean-work
	IncidentType string // 场景代码 A~J
	// Scenario 标注补救/回收动作的来源场景（A/B/C/D——incident 模块据此
	// 记"固定逻辑补救"jsonl；ActIncident 动作用 IncidentType，此字段为空）。
	Scenario    string `json:"scenario,omitempty"`
	IncidentKey string // 事故键主体（机器名/label 组合/空）
	Reason      string
}

// MachineState 是单台机器的跨轮记忆（§3.6.1，key = 机器名）。
type MachineState struct {
	FirstSeen      time.Time // 编排器首次看到该 droplet
	FirstOnlineAt  time.Time // runner 首次 online
	IdleSince      time.Time // 连续 busy=false 的起点；忙即清零
	StallSamples   int       // 场景 A 连续命中次数
	OfflineSamples int       // 场景 C 连续 offline 次数
	BusySince      time.Time // 当前这次 busy 的起点（场景 D）
	Remedy         string    // "" | restarting | replacing | draining
	RemedyAt       time.Time
	Bad            bool // 已判死，等待回收
}

// Breaker 是建机熔断器（§3.6.5）。
type Breaker struct {
	State    string        // closed | open | half-open
	Fails    int           // 连续冷启失败
	OpenedAt time.Time     // 本次 open 的起点
	Cooldown time.Duration // 当前冷却；回 open 时翻倍，封顶 4h（0=默认）
}

// RepoState 是一个仓的跨轮记忆（§3.6.1；事件史字段为 §3.6.5"何时升级为
// 事故"判据所需：A/C 的"24h 内第 2 次"与 H 的连续失败轮数无法从单轮观察推出）。
type RepoState struct {
	PendingCreate        machine.PendingCreate `json:",omitzero"`
	PausedUntil          time.Time             `json:",omitzero"` // 绝对截止时间，重启不重新计时
	Machines             map[string]MachineState
	Breaker              Breaker
	CreateBackoffUntil   time.Time
	CreateFailStreak     int
	LastActivity         []time.Time         // 近 2h job 开跑时间点（自适应空闲），≤20 个
	RecordedRuns         map[int64]time.Time // LastActivity 已记过的 RunID → 该 run 首个开跑点（跨轮去重，随 2h 窗口淘汰）
	RecentProviderErrors []ProviderError     // 最近建机/删机失败原文（诊断材料 recent_vpsctl_errors，≤10 条）
	StallEvents          []time.Time         // 场景 A 触发补救的时刻
	OfflineEvents        []time.Time         // 场景 C 触发处置的时刻
	ObserveFailStreak    int                 // 场景 H 连续 Complete=false 轮数
}

// ProviderError 是一次建机/删机路径失败的原文（含渲染失败等建机前置错误；
// 诊断材料 recent_vpsctl_errors 的来源，§3.10.3）。
type ProviderError struct {
	At  time.Time
	Op  string // create | delete
	Err string
}

// providerErrorKeep 是 RecentProviderErrors 的保留条数。
const providerErrorKeep = 10

// RecordProviderError 追加一条 provider 错误并截到最近 providerErrorKeep 条。
func RecordProviderError(st *RepoState, at time.Time, op string, err error) {
	if err == nil || st == nil {
		return
	}
	st.RecentProviderErrors = append(st.RecentProviderErrors, ProviderError{At: at, Op: op, Err: err.Error()})
	if len(st.RecentProviderErrors) > providerErrorKeep {
		st.RecentProviderErrors = st.RecentProviderErrors[len(st.RecentProviderErrors)-providerErrorKeep:]
	}
}

// Params 是决策参数（§3.6.6，零值字段取默认）。
type Params struct {
	MaxRunners        int
	RunnersPerDroplet int
	// OwnedRunnerRe 匹配本仓命名空间的 runner 名（ci-<name>-<account>-<region>-NN，
	// rpd=2 时带 -a/-b 后缀）。nil = 全部视为外部（只观察不动手）。
	OwnedRunnerRe *regexp.Regexp

	StallQueueAge     time.Duration // A：最老匹配排队 job 年龄阈值，默认 2m
	StallMinOnline    time.Duration // A：runner 上线不足此时长不判，默认 60s
	StallSamples      int           // A：连续命中轮数，默认 3
	StallRestartGrace time.Duration // A：重启后观察窗口，默认 2m
	ColdStartTimeout  time.Duration // B：默认 8m
	OfflineSamples    int           // C：默认 2
	JobStuckAlert     time.Duration // D：默认 60m
	JobStuckKill      time.Duration // D：默认 90m
	IdleTimeout       time.Duration // 缩容：默认 20m
	IdleTimeoutBusy   time.Duration // 缩容（近 2h 活跃≥2 次）：默认 45m
	MaxLifetime       time.Duration // 硬寿命：默认 8h
	BreakerMaxFails   int           // 默认 3
	BreakerCooldown   time.Duration // 默认 30m
	CreateBackoffMax  time.Duration // I：退避封顶，默认 15m
	ObserveFailAlert  int           // H：默认 10 轮
}

const (
	defaultStallQueueAge    = 2 * time.Minute
	defaultStallMinOnline   = 60 * time.Second
	defaultStallSamples     = 3
	defaultStallGrace       = 2 * time.Minute
	defaultColdStartTimeout = 8 * time.Minute
	defaultOfflineSamples   = 2
	defaultJobStuckAlert    = 60 * time.Minute
	defaultJobStuckKill     = 90 * time.Minute
	defaultIdleTimeout      = 20 * time.Minute
	defaultIdleTimeoutBusy  = 45 * time.Minute
	defaultMaxLifetime      = 8 * time.Hour
	defaultBreakerMaxFails  = 3
	defaultBreakerCooldown  = 30 * time.Minute
	defaultCreateBackoffMax = 15 * time.Minute
	defaultObserveFailAlert = 10
	maxBreakerCooldown      = 4 * time.Hour
	lastActivityWindow      = 2 * time.Hour
	lastActivityKeep        = 20
	incidentDedupWindow     = 24 * time.Hour
	incidentEGrace          = 5 * time.Minute // E：最老不可满足 job ≥5m 才开事故
	lifetimeOverrunAlert    = 2 * time.Hour   // 硬寿命超限告警（场景 D 变体）
	stallHistoryWindow      = 24 * time.Hour
)

func (p *Params) fillDefaults() {
	if p.MaxRunners == 0 {
		p.MaxRunners = 1
	}
	if p.RunnersPerDroplet == 0 {
		p.RunnersPerDroplet = 1
	}
	if p.StallQueueAge == 0 {
		p.StallQueueAge = defaultStallQueueAge
	}
	if p.StallMinOnline == 0 {
		p.StallMinOnline = defaultStallMinOnline
	}
	if p.StallSamples == 0 {
		p.StallSamples = defaultStallSamples
	}
	if p.StallRestartGrace == 0 {
		p.StallRestartGrace = defaultStallGrace
	}
	if p.ColdStartTimeout == 0 {
		p.ColdStartTimeout = defaultColdStartTimeout
	}
	if p.OfflineSamples == 0 {
		p.OfflineSamples = defaultOfflineSamples
	}
	if p.JobStuckAlert == 0 {
		p.JobStuckAlert = defaultJobStuckAlert
	}
	if p.JobStuckKill == 0 {
		p.JobStuckKill = defaultJobStuckKill
	}
	if p.IdleTimeout == 0 {
		p.IdleTimeout = defaultIdleTimeout
	}
	if p.IdleTimeoutBusy == 0 {
		p.IdleTimeoutBusy = defaultIdleTimeoutBusy
	}
	if p.MaxLifetime == 0 {
		p.MaxLifetime = defaultMaxLifetime
	}
	if p.BreakerMaxFails == 0 {
		p.BreakerMaxFails = defaultBreakerMaxFails
	}
	if p.BreakerCooldown == 0 {
		p.BreakerCooldown = defaultBreakerCooldown
	}
	if p.CreateBackoffMax == 0 {
		p.CreateBackoffMax = defaultCreateBackoffMax
	}
	if p.ObserveFailAlert == 0 {
		p.ObserveFailAlert = defaultObserveFailAlert
	}
}

// machineView 是 Decide 内部的机器视图。
type machineView struct {
	mach          *machine.Machine
	registered    int
	firstID       int64
	firstOnline   *observe.Runner
	idle          int  // online 且未忙、没有 in_progress 任务
	working       bool // 任一实例已接活，即使 busy 或注册列表滞后
	runningJobs   int
	busyRunners   int
	stuckJobs     int
	oldestBusyJob time.Time // D 只认 online、busy 且有任务开始时间的实例
}

// 整机强删要求全部在跑任务和忙碌实例都能对应到已超龄的 job。
func (m *machineView) allWorkStuck() bool {
	return m.stuckJobs > 0 && m.stuckJobs == m.runningJobs && m.stuckJobs == m.busyRunners
}

func (m *machineView) allIdleOnline() bool {
	return !m.working && m.registered > 0 && m.idle == m.registered
}

// RoundStats 直接返回决策使用的需求与供给（§3.9），供守护日志和状态页使用。
type RoundStats struct {
	Q, N     int
	QAge     time.Duration
	I, P     int
	Complete bool
}

// Decide 执行一轮决策。相同 (p, st, obs) 恒定输出 (actions, newState)。
// 纯函数不修改入参：入口深拷贝 RepoState（Machines map 与三个事件切片——
// 浅拷贝共享底层数据，锁外写入会与并发快照遍历竞态，复审修正 7 补漏）。
func Decide(p Params, st RepoState, obs observe.Obs) ([]Action, RepoState) {
	actions, next, _ := DecideWithStats(p, st, obs)
	return actions, next
}

// DecideWithStats 在同一次决策中生成摘要，避免再次遍历 runner 和任务列表。
func DecideWithStats(p Params, st RepoState, obs observe.Obs) ([]Action, RepoState, RoundStats) {
	p.fillDefaults()
	st = st.Clone()
	if st.Breaker.State == "" {
		st.Breaker.State = "closed"
	}

	Q, QAge := demand(obs)
	stats := RoundStats{Q: Q, QAge: QAge, Complete: obs.Complete}
	machines, assigned := buildViews(p, obs)
	var acts []Action
	emit := func(a Action) { acts = append(acts, a) }
	// 场景只提出替换需求。等整轮熔断状态确定后，和普通扩容一起核定数量。
	var replacements []Action
	scenario := func(a Action) {
		if a.Kind == ActCreate {
			replacements = append(replacements, a)
			return
		}
		emit(a)
	}

	// 只有完整观察中的唯一同池同名、请求标记相符的机器才能确认回执丢失的提交。
	if h := st.PendingCreate; h.Name != "" {
		count, match := 0, false
		for _, m := range obs.Machines {
			if m.Name == h.Name {
				count++
				match = h.Matches(m)
			}
		}
		if obs.Complete && count == 1 && match {
			st.PendingCreate = machine.PendingCreate{}
			st.CreateFailStreak = 0
			st.CreateBackoffUntil = time.Time{}
		} else {
			emit(PendingCreateIncident(h))
		}
	}

	// 观察不完整：整轮冻结（REDESIGN §2.2.7 修订版——原"只建不删"在 droplets
	// 一路缺失时会超建，冻结更安全）。只累计场景 H；droplets 一路成功时仍执行
	// 硬寿命回收（防成本泄漏）；不建、不删（硬寿命除外）、不 ssh、不推进任何
	// 采样计数。只有机器清单可信时才同步 Machines。
	if !obs.Complete {
		scenarioH(p, &st, obs, emit)
		if obs.MachinesOK {
			syncMachines(&st, machines, obs.Now)
			hardLifetime(p, &st, obs, machines, emit)
			stats.I, stats.P, stats.N = supply(p, st, machines, obs.Now)
		}
		sort.SliceStable(acts, func(i, j int) bool { return actRank(acts[i]) < actRank(acts[j]) })
		return acts, st, stats
	}

	recordActivity(&st, obs)
	syncMachines(&st, machines, obs.Now)
	updateMachines(&st, machines, obs.Now)

	// 场景判定（先判定后汇总；同机一轮一个补救，优先级 C>B>A>D，§3.6.5）。
	// 先处理已判死机器（幂等重删）与 Drain 残留（复审修正 4/6）。
	remedied := map[string]bool{}
	handleBadMachines(&st, obs, machines, emit, remedied)
	scenarioC(p, &st, obs, machines, Q, scenario, remedied)
	scenarioB(p, &st, obs, machines, Q, scenario, remedied)
	scenarioA(p, &st, obs, machines, Q, QAge, scenario, remedied)
	scenarioD(p, &st, obs, machines, emit, remedied)
	scenarioG(p, obs, assigned, Q, QAge, emit)
	scenarioE(p, obs, emit)
	scenarioH(p, &st, obs, emit)
	scenarioRemoveReg(p, obs, machines, emit)

	stats.I, stats.P, stats.N = supply(p, st, machines, obs.Now)
	scaling(p, &st, obs, machines, stats, replacements, emit)

	sort.SliceStable(acts, func(i, j int) bool { return actRank(acts[i]) < actRank(acts[j]) })
	return acts, st, stats
}

func actRank(a Action) int {
	switch a.Kind {
	case ActRemoveReg, ActDrain, ActForceDelete:
		return 0
	case ActCreate:
		return 1
	case ActSSHAct:
		return 2
	default:
		return 3
	}
}

// Clone 深拷贝（map 与切片都不共享底层）。
func (st RepoState) Clone() RepoState {
	out := st
	out.Machines = make(map[string]MachineState, len(st.Machines))
	for k, v := range st.Machines {
		out.Machines[k] = v
	}
	out.LastActivity = append([]time.Time(nil), st.LastActivity...)
	out.RecordedRuns = make(map[int64]time.Time, len(st.RecordedRuns))
	for k, v := range st.RecordedRuns {
		out.RecordedRuns[k] = v
	}
	out.RecentProviderErrors = append([]ProviderError(nil), st.RecentProviderErrors...)
	out.StallEvents = append([]time.Time(nil), st.StallEvents...)
	out.OfflineEvents = append([]time.Time(nil), st.OfflineEvents...)
	return out
}

// machineViews 用连续切片保留观察顺序。按 map 遍历会使同轮多个故障的处置
// 顺序、第二次掉线告警的主体和同时间空闲的回收目标随回放改变。
type machineViews struct {
	ordered []machineView
	byName  map[string]*machineView
}

func (v machineViews) entries(yield func(string, *machineView) bool) {
	for i := range v.ordered {
		m := &v.ordered[i]
		if !yield(m.mach.Name, m) {
			return
		}
	}
}

// buildViews 对每台机器、每个任务和注册各扫描一次。冻结轮也应使用
// 其余观察分支仍然提供的工作证据，但不推进任何判定计数。
func buildViews(p Params, obs observe.Obs) (machineViews, map[string]time.Time) {
	views := machineViews{
		ordered: make([]machineView, len(obs.Machines)),
		byName:  make(map[string]*machineView, len(obs.Machines)),
	}
	for i := range obs.Machines {
		d := &obs.Machines[i]
		views.ordered[i].mach = d
		views.byName[d.Name] = &views.ordered[i]
	}
	assigned := make(map[string]time.Time, len(obs.Runners))
	for _, j := range obs.Jobs {
		if j.Status != "in_progress" || j.RunnerName == "" {
			continue
		}
		old := assigned[j.RunnerName]
		if old.IsZero() || (!j.StartedAt.IsZero() && j.StartedAt.Before(old)) {
			assigned[j.RunnerName] = j.StartedAt
		}
		if m := views.byName[p.machineName(j.RunnerName)]; m != nil {
			m.working = true
			m.runningJobs++
		}
	}
	for i := range obs.Runners {
		r := &obs.Runners[i]
		name := p.machineName(r.Name)
		m := views.byName[name]
		if m == nil || (p.OwnedRunnerRe != nil && !p.OwnedRunnerRe.MatchString(name)) {
			continue
		}
		if m.registered == 0 {
			m.firstID = r.ID
		}
		m.registered++
		if r.Busy {
			m.working = true
			m.busyRunners++
		}
		if r.Status != "online" {
			continue
		}
		if m.firstOnline == nil {
			m.firstOnline = r
		}
		start, hasJob := assigned[r.Name]
		if !r.Busy && !hasJob {
			m.idle++
			continue
		}
		if r.Busy && !start.IsZero() {
			if obs.Now.Sub(start) >= p.JobStuckKill {
				m.stuckJobs++
				// 同名重复注册不能重复确认同一个任务，保留键供场景 G 判断归属。
				assigned[r.Name] = time.Time{}
			}
			if m.oldestBusyJob.IsZero() || start.Before(m.oldestBusyJob) {
				m.oldestBusyJob = start
			}
		}
	}
	return views, assigned
}

// updateMachines 只在观察完整时维护机器状态与首次上线信号。
func updateMachines(st *RepoState, views machineViews, now time.Time) {
	for name, m := range views.entries {
		ms := st.Machines[name]
		if m.firstOnline != nil && ms.FirstOnlineAt.IsZero() {
			ms.FirstOnlineAt = now
			st.Breaker.Fails = 0
			if st.Breaker.State == "half-open" {
				st.Breaker.State = "closed"
			}
		}
		switch {
		case m.firstOnline == nil && !m.working:
			ms.OfflineSamples++
			ms.IdleSince, ms.BusySince = time.Time{}, time.Time{}
		case !m.working:
			if ms.IdleSince.IsZero() {
				ms.IdleSince = now
			}
			ms.BusySince = time.Time{}
			ms.OfflineSamples = 0
		default:
			if ms.BusySince.IsZero() {
				ms.BusySince = now
			}
			ms.IdleSince = time.Time{}
			ms.OfflineSamples = 0
		}
		st.Machines[name] = ms
	}
}

// demand 返回 Q（Matchable queued job 数）与 QAge（最老者年龄）。
func demand(obs observe.Obs) (int, time.Duration) {
	q, age := 0, time.Duration(0)
	for _, j := range obs.Jobs {
		if j.Status != "queued" {
			continue
		}
		q++
		if a := obs.Now.Sub(j.CreatedAt); a > age {
			age = a
		}
	}
	return q, age
}

// supply 计算 I（所辖 online 空闲 runner 数）、P（冷启在途机器数×rpd）、N。
// 冷启在途 = 机器存在、runner 从未 online、未超时、未判死。
// 机器年龄以 Machine.CreatedAt 为准（守护重启不丢，§3.6.1）。
func supply(p Params, st RepoState, views machineViews, now time.Time) (I, P, N int) {
	for name, m := range views.entries {
		N++
		ms := st.Machines[name]
		if ms.Bad {
			continue
		}
		I += m.idle
		if m.firstOnline == nil && ms.FirstOnlineAt.IsZero() && now.Sub(m.mach.CreatedAt) <= p.ColdStartTimeout {
			P += p.RunnersPerDroplet
		}
	}
	return I, P, N
}

func recordActivity(st *RepoState, obs observe.Obs) {
	// 按不同 RunID 各记一个时间点（复审修正：按 job 记会让一个 run 的 7 个
	// job 跑一次就满足"近 2h 活跃≥2 次"，空闲阈值几乎永远 45 分钟档）。
	// 跨轮去重必须落在状态里（RecordedRuns，首见即定）：轮内 byRun 不够——
	// job 错峰开跑时每轮快照里该 run 的"最新开跑时刻"都不同，会为同一 run
	// 反复追加新点（2026-11-21 冒烟实测：单 run 8 job 记了 8 个点）。取该
	// run 首次可见轮里最早的 job 开跑时刻，之后不再改、不再补。
	if st.RecordedRuns == nil {
		st.RecordedRuns = map[int64]time.Time{}
	}
	newRuns := map[int64]time.Time{}
	for _, j := range obs.Jobs {
		if j.Status != "in_progress" || j.StartedAt.IsZero() {
			continue
		}
		if _, done := st.RecordedRuns[j.RunID]; done {
			continue
		}
		if t, ok := newRuns[j.RunID]; !ok || j.StartedAt.Before(t) {
			newRuns[j.RunID] = j.StartedAt
		}
	}
	for id, t := range newRuns {
		st.RecordedRuns[id] = t
		st.LastActivity = append(st.LastActivity, t)
	}
	// 出窗的 RunID 淘汰（防 map 无界增长；与 LastActivity 同窗同寿）
	for id, t := range st.RecordedRuns {
		if obs.Now.Sub(t) > lastActivityWindow {
			delete(st.RecordedRuns, id)
		}
	}
	sort.Slice(st.LastActivity, func(i, j int) bool { return st.LastActivity[i].Before(st.LastActivity[j]) })
	out := st.LastActivity[:0]
	var last time.Time
	for _, t := range st.LastActivity {
		if t.Equal(last) {
			continue
		}
		last = t
		if obs.Now.Sub(t) <= lastActivityWindow {
			out = append(out, t)
		}
	}
	if len(out) > lastActivityKeep {
		out = out[len(out)-lastActivityKeep:]
	}
	st.LastActivity = out
}

func syncMachines(st *RepoState, views machineViews, now time.Time) {
	for name := range views.entries {
		if _, ok := st.Machines[name]; !ok {
			st.Machines[name] = MachineState{FirstSeen: now}
		}
	}
	for name := range st.Machines {
		if views.byName[name] == nil {
			delete(st.Machines, name)
		}
	}
}

// machineName 双实例注册附加 -a/-b，其余注册使用完整名称。
func (p Params) machineName(name string) string {
	if p.RunnersPerDroplet != 2 {
		return name
	}
	if base, ok := strings.CutSuffix(name, "-a"); ok {
		return base
	}
	return strings.TrimSuffix(name, "-b")
}

// pruneEvents 只留窗口内的事件时刻。
func pruneEvents(events []time.Time, now time.Time, window time.Duration) []time.Time {
	out := events[:0]
	for _, t := range events {
		if now.Sub(t) <= window {
			out = append(out, t)
		}
	}
	return out
}

// PendingCreateIncident 以请求为键，防止旧事故的关闭回执解锁下一次同名请求。
func PendingCreateIncident(h machine.PendingCreate) Action {
	return Action{Kind: ActIncident, IncidentType: "I", IncidentKey: h.Key,
		Reason: "建机回执不确定，已暂停本仓建机。请核对池 " + h.Pool + " 的机器 " + h.Name + "，确认没有待处理请求后再关闭本事故。"}
}
