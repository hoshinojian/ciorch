// Package budget 是全局配额与每日预算（§3.7）：钱有硬上限，由确定性代码执行。
// 成本口径（实施计划 §3.4）：Machine.HourlyCost 由提供商给出（vpsctl 按
// price_monthly/672 折算），本包不再出现月价与 672 的换算。
package budget

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/hoshinojian/ciorch/internal/machine"
)

// Request 是一个仓的建机请求（多仓争抢时按 QAge 从老到新发放）。
type Request struct {
	Repo string
	QAge time.Duration
	Want int
}

// Allocation 是分配结果：仓 → 本轮允许建机数。
type Allocation map[string]int

// Budget 维护全局配额与当日（UTC）花费。
type Budget struct {
	mu             sync.Mutex
	MaxMachines    int
	DailyBudgetUSD float64

	// spentToday 累计当日已删机器的花费（活机按 Machine.CreatedAt 现算，
	// 死机要靠删除时入账，否则删得越快越"省钱"）。
	spentToday float64
	dayUTC     string
	deleted    map[string]bool // 仅保留当日已结算的机器指纹
}

// Snapshot 导出当日累计（持久化用——此前只在内存，守护重启当日花费清零）。
type BudgetSnapshot struct {
	DayUTC     string          `json:"day_utc"`
	SpentToday float64         `json:"spent_today"`
	Deleted    map[string]bool `json:"deleted,omitempty"`
}

func (b *Budget) Snapshot(now time.Time) BudgetSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollover(now)
	return BudgetSnapshot{DayUTC: b.dayUTC, SpentToday: b.spentToday, Deleted: maps.Clone(b.deleted)}
}

// Restore 恢复当日累计（同日才恢复；跨日自然清零）。
func (b *Budget) Restore(now time.Time, snap BudgetSnapshot) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollover(now)
	if snap.DayUTC == b.dayUTC {
		b.spentToday = snap.SpentToday
		b.deleted = maps.Clone(snap.Deleted)
	}
}

// rollover 跨 UTC 自然日清零（§3.7）。
func (b *Budget) rollover(now time.Time) {
	day := now.UTC().Format("2006-01-02")
	if b.dayUTC != day {
		b.dayUTC = day
		b.spentToday = 0
		b.deleted = nil
	}
}

// 只持久化指纹，包含创建时间以区分复用的 ID。缺 ID 的旧调用不能安全去重。
func billingKey(m machine.Machine) string {
	if m.ID == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(m.PhysicalID()+"\x00"+m.CreatedAt.UTC().Format(time.RFC3339Nano))))
}

// SpentToday 当日花费：活机 Σ max(0, 当日存活小时) × HourlyCost + 已删机器入账。
func (b *Budget) SpentToday(now time.Time, live []machine.Machine) float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollover(now)
	dayStart := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	total := b.spentToday
	seen := make(map[string]bool, len(live))
	for _, m := range live {
		if key := billingKey(m); key != "" {
			if b.deleted[key] || seen[key] {
				continue
			}
			seen[key] = true
		}
		from := m.CreatedAt
		if dayStart.After(from) {
			from = dayStart
		}
		hours := now.Sub(from).Hours()
		if hours < 0 {
			continue
		}
		total += hours * m.HourlyCost
	}
	return total
}

// RecordDeletion 兼容不带机器身份的单笔费用；执行器经 Gate 传入完整机器。
func (b *Budget) RecordDeletion(now time.Time, hourly float64, created time.Time) {
	b.recordMachineDeletion(now, machine.Machine{HourlyCost: hourly, CreatedAt: created})
}

func (b *Budget) recordMachineDeletion(now time.Time, m machine.Machine) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rollover(now)
	if key := billingKey(m); key != "" {
		if b.deleted[key] {
			return
		}
		if b.deleted == nil {
			b.deleted = make(map[string]bool)
		}
		b.deleted[key] = true
	}
	created := m.CreatedAt
	dayStart := time.Date(now.UTC().Year(), now.UTC().Month(), now.UTC().Day(), 0, 0, 0, 0, time.UTC)
	if created.Before(dayStart) {
		created = dayStart
	}
	b.spentToday += max(0, now.Sub(created).Hours()) * m.HourlyCost
}

// CanCreate 判定再建一台（每小时成本 hourly）是否越线；返回 false 即场景 F。
// 预计口径："新机至少跑 1 小时"（满 24h 投影会让示例的 $5 日预算永远建不了
// c2 机型；真实花费由 SpentToday/RecordDeletion 入账兜底）。
func (b *Budget) CanCreate(now time.Time, globalCount int, live []machine.Machine, hourly float64) (bool, string) {
	if ok, reason := b.canAfford(now, live, hourly); !ok {
		return false, reason
	}
	if globalCount >= b.MaxMachines {
		return false, fmt.Sprintf("全局配额已满（%d/%d）", globalCount, b.MaxMachines)
	}
	return true, ""
}

func (b *Budget) canAfford(now time.Time, live []machine.Machine, hourly float64) (bool, string) {
	projected := b.SpentToday(now, live) + hourly
	if projected > b.DailyBudgetUSD {
		return false, fmt.Sprintf("预计 %.2f 超日预算 %.2f", projected, b.DailyBudgetUSD)
	}
	return true, ""
}

// Allocate 多仓争抢分配：按 QAge 从老到新发放配额（§3.7）。
func Allocate(globalCount, maxDroplets int, reqs []Request) Allocation {
	out := Allocation{}
	remaining := maxDroplets - globalCount
	sort.SliceStable(reqs, func(i, j int) bool { return reqs[i].QAge > reqs[j].QAge })
	for _, r := range reqs {
		n := r.Want
		if n > remaining {
			n = remaining
		}
		if n < 0 {
			n = 0
		}
		out[r.Repo] = n
		remaining -= n
	}
	return out
}

// Gate 是全局建机闸门（复审修正 8）：把"全局配额 + 每日预算判定 + 删机入账"
// 放进同一互斥区间——多仓并发时不会同时抢掉最后一个名额，也不会漏记账。
// 全局列机与孤儿扫描共享账号去重和池归属判定。
type Gate struct {
	mu sync.Mutex
	B  *Budget
	// Providers 是全部池（池名 → Provider）；公共标记列机按池聚合。
	Providers map[string]machine.Provider
	// PoolCaps 是各池容量上限（pools.<名>.max_machines）。
	PoolCaps map[string]int
	// Hints 是各池空池估价（USD/h；池里有机器时不用）。
	Hints map[string]float64
	// Now 可注入时钟（测试）；默认 time.Now。
	Now func() time.Time
	// pending 是在途占坑（Reserve 计入、Commit 后携带机器名保留到
	// 列表可见/TTL——提供商列表见到新机有秒级延迟，过早释放会让别的仓
	// 在窗口内多占一个名额）。占坑带池名：池容量同样防超发。
	pending []*slot
	// Unconfirmed 从已持久化的仓状态读取未确认的提交，不受普通在途 TTL 限制。
	Unconfirmed func() []machine.PendingCreate
}

// NewGate 构造。
func NewGate(b *Budget, providers map[string]machine.Provider, poolCaps map[string]int, hints map[string]float64) *Gate {
	return &Gate{B: b, Providers: providers, PoolCaps: poolCaps, Hints: hints, Now: time.Now}
}

// Reservation 是一次占坑句柄：建机成功后 Commit（携带机器名，占坑
// 保留到该机器出现在全局列表里或 TTL 到期）；失败 Abort。
type Reservation struct {
	*slot
	// ExistingNames 是预留时本池已知的机器名，包括尚未出现在清单的成功建机。
	ExistingNames []string
}

// 预留的身份独立于切片下标。Gate 只保留预留本身，不持有各次列机快照。
type slot struct {
	gate    *Gate
	hourly  float64
	aborted bool
	pool    string // 目标池（池容量同样计入在途）
	name    string // 建机成功后的机器名（空 = 未完成）
	at      time.Time
}

// HourlyCost 返回本次预留采用的估价。
func (r *Reservation) HourlyCost() float64 { return r.hourly }

// gateTTL 是未出现在列表里的占坑最长保留时间（保守兜底）。
const gateTTL = 2 * time.Minute

func (g *Gate) liveMachines(ctx context.Context) ([]machine.Machine, error) {
	return machine.ListInventory(ctx, g.Providers, "ciorch")
}

// ErrCapacity 只表示台数上限。预算不足、缺估价和查询失败不能触发先删后建。
var ErrCapacity = errors.New("机器配额已满")

// Reserve 互斥占坑（复审修正 8 的 TOCTOU 收口 + §3.4 按池）：一次判定三件事
// ——全局 max_machines、目标池 max_machines、每日预算——并计入在途；建机
// 调用方成功后 Commit、失败后 Abort。预算投影价取目标池最近一台机器的
// HourlyCost；空池用配置 hint；两者皆无则拒绝（不能当 0，防绕过预算）。
func (g *Gate) Reserve(ctx context.Context, pool string) (*Reservation, error) {
	return g.reserve(ctx, pool, nil)
}

// ReserveReplacement 同一次列机确认目标身份和剩余配额。旧快照不能用来回收同名的新机器。
func (g *Gate) ReserveReplacement(ctx context.Context, pool string, target machine.Machine) (*Reservation, error) {
	return g.reserve(ctx, pool, &target)
}

func (g *Gate) reserve(ctx context.Context, pool string, target *machine.Machine) (*Reservation, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.Providers[pool]; !ok {
		return nil, fmt.Errorf("未知池 %q", pool)
	}
	cap, hasCap := g.PoolCaps[pool]
	if !hasCap {
		return nil, fmt.Errorf("池 %s 未配置容量（max_machines）", pool)
	}
	var holds []machine.PendingCreate
	if g.Unconfirmed != nil {
		holds = g.Unconfirmed()
	}
	liveList, err := g.liveMachines(ctx)
	if err != nil {
		return nil, err
	}
	type identity struct{ pool, name string }
	liveByName := map[identity]bool{}
	targetSeen := false
	var names []string
	liveInPool := 0
	newest := machine.Machine{}
	for _, m := range liveList {
		liveByName[identity{m.Pool, m.Name}] = true
		if target != nil && m.Pool == target.Pool && m.Name == target.Name {
			// 旧提供商可能不返回创建时间。有可靠时间时，复用的 ID 也不能回收。
			reused := !m.CreatedAt.IsZero() && !target.CreatedAt.IsZero() && !m.CreatedAt.Equal(target.CreatedAt)
			if m.PhysicalID() != target.PhysicalID() || reused {
				return nil, fmt.Errorf("替换目标 %s 有同名的不同实例", target.Name)
			}
			targetSeen = true
		}
		if m.Pool == pool {
			names = append(names, m.Name)
			liveInPool++
			if liveInPool == 1 || m.CreatedAt.After(newest.CreatedAt) {
				newest = m
			}
		}
	}
	if target != nil && !targetSeen {
		return nil, fmt.Errorf("替换目标 %s/%s 不在最新清单中", target.Pool, target.ID)
	}
	// 清扫：TTL 过期的占坑释放；已命名且出现在列表里的释放（名额由 list 计）
	now := g.Now()
	pendingPool := 0
	pendingCost := 0.0
	unresolved := 0
	for _, h := range holds {
		if slices.ContainsFunc(liveList, h.Matches) {
			continue
		}
		if h.HourlyCost <= 0 {
			return nil, fmt.Errorf("未确认的建机 %s 缺少估价", h.Name)
		}
		// 未确认的请求按可能已受理估算，跨日只算当日，至少预留一小时。
		from := h.Since
		if day := now.UTC().Truncate(24 * time.Hour); from.Before(day) {
			from = day
		}
		pendingCost += max(1, now.Sub(from).Hours()) * h.HourlyCost
		unresolved++
		if h.Pool == pool {
			pendingPool++
			names = append(names, h.Name)
		}
	}
	kept := g.pending[:0]
	for _, r := range g.pending {
		if r.aborted || now.Sub(r.at) >= gateTTL || (r.name != "" && liveByName[identity{r.pool, r.name}]) {
			continue
		}
		kept = append(kept, r)
		pendingCost += r.hourly
		if r.pool == pool {
			if r.name != "" {
				names = append(names, r.name)
			}
			pendingPool++
		}
	}
	clear(g.pending[len(kept):])
	g.pending = kept
	hourly := 0.0
	switch {
	case liveInPool > 0:
		hourly = newest.HourlyCost // 该池最近一台机器的时价（§3.4）
	default:
		hint, ok := g.Hints[pool]
		if !ok || hint <= 0 {
			return nil, fmt.Errorf("池 %s 空池且无估价依据（hourly_cost_hint 缺失），拒绝建机（不能当 0）", pool)
		}
		hourly = hint
	}
	if ok, reason := g.B.canAfford(now, liveList, pendingCost+hourly); !ok {
		return nil, errors.New(reason)
	}
	if global := len(liveList) + len(kept) + unresolved; global >= g.B.MaxMachines {
		return nil, fmt.Errorf("%w：全局 %d/%d", ErrCapacity, global, g.B.MaxMachines)
	}
	if n := liveInPool + pendingPool; n >= cap {
		return nil, fmt.Errorf("%w：池 %s %d/%d", ErrCapacity, pool, n, cap)
	}
	r := &slot{gate: g, pool: pool, at: now, hourly: hourly}
	g.pending = append(g.pending, r)
	return &Reservation{slot: r, ExistingNames: names}, nil
}

// Commit 建机成功后保留预留至列表可见或 TTL 到期。重复结算无效。
func (g *Gate) Commit(r *Reservation, machineName string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r != nil && r.slot != nil && r.gate == g && !r.aborted && r.name == "" {
		r.name = machineName
	}
}

// Abort 建机失败，下一次 Reserve 即可复用名额。
func (g *Gate) Abort(r *Reservation) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r != nil && r.slot != nil && r.gate == g && r.name == "" {
		r.aborted = true
	}
}

// RecordDeletion 删机成功后按机器身份幂等入账。
func (g *Gate) RecordDeletion(now time.Time, m machine.Machine) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.B.recordMachineDeletion(now, m)
}
