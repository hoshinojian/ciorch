// Package observe 把 GitHub + 机器提供商的原始数据拼成 decide.Obs（§3.5）。
// 判据口径：job 粒度而非 run 粒度（P141——run 级 status 滞后，不可靠）；
// label 匹配决定"哪些排队 job 算本执行面的需求"；机器侧信息不参与（§2.2 原则 1）。
// 机器一路按池列机（machine.Provider.List），业务包不感知具体提供商。
package observe

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hoshinojian/ciorch/internal/config"
	"github.com/hoshinojian/ciorch/internal/githubapp"
	"github.com/hoshinojian/ciorch/internal/machine"
)

// Job 是一个未完成 job 的观察快照（decide 的需求信号）。
type Job struct {
	ID         int64
	RunID      int64
	Status     string // queued | in_progress
	Labels     []string
	CreatedAt  time.Time // 本 attempt 的创建时间，作排队起点
	StartedAt  time.Time
	RunnerName string
}

// Runner 是 GitHub 侧 runner 注册（本仓全部，含外部——decide 判归属）。
type Runner struct {
	ID     int64
	Name   string
	Status string // online | offline
	Busy   bool
	Labels []string
}

// Obs 是一轮观察（§3.5 结构）。机器一路是提供商无关的 machine.Machine
// （本仓 tag 下的机器，Pool/Addr/HourlyCost 由提供商给出）。
type Obs struct {
	Now      time.Time
	Complete bool // 三路观察（runs+jobs / runners / machines）全部成功
	// 分路成败（观察冻结判据：哪一路失败冻结哪一路的行为，REDESIGN §2.2.7）
	JobsOK          bool
	RunnersOK       bool
	MachinesOK      bool
	Jobs            []Job
	UnmatchedQueued []Job // labels 无法被 profile 满足的 queued job（场景 E）
	Runners         []Runner
	Machines        []machine.Machine
	// PendingJobs 是 status ∉ {queued, in_progress} 的未完 job 计数
	// （waiting/requested/pending——不算需求，仅状态展示，§3.5 步骤 3）。
	PendingJobs int
}

// GHSource 是 observe 需要的 GitHub 侧能力（githubapp.Client 实现，测试可 fake）。
type GHSource interface {
	ListRuns(ctx context.Context, repo string, since time.Time) ([]githubapp.Run, error)
	ListJobs(ctx context.Context, repo string, runID int64) ([]githubapp.Job, error)
	ListRunners(ctx context.Context, repo string) ([]githubapp.Runner, error)
}

// Pool 是一个仓所用的池：名字 + Provider（预算按池计数/容量/估价都要名字）。
type Pool struct {
	Name     string
	Provider machine.Provider
}

// PoolOf 返回某仓所用池（cmd 装配；测试注入 fake）。profile→池的解析属装配层
// （池化配置后 = profile.pools[0]，长度 1 由 config 校验强制）。
type PoolOf func(r config.RepoEntry, p config.Profile) Pool

// JobCacheEntry 是 webhook 送来的 job 快照（§3.4.5：只用于补齐 run 列表
// 尚未反映的刚出现 job；条目 2 小时过期，同 job id 以 updated 更新者为准）。
// Repo 是来源仓：缓存全局一份、各仓轮询共用，取用时必须按仓过滤。
type JobCacheEntry struct {
	RunAttempt int // webhook 可能早于下一次 REST 观察。0 表示未带尝试号。
	Repo       string
	Job        Job
	UpdatedAt  time.Time
}

// Collector 采集一个仓的一轮观察。
type Collector struct {
	GH     GHSource
	PoolOf PoolOf    // 仓 → 池 Provider（机器一路）
	Cache  *JobCache // webhook job 缓存（可为 nil）
	Now    func() time.Time
}

// JobCache 是按 job id 的 webhook 快照缓存。webhook handler（每请求一个
// goroutine）写、daemon 轮询读，由 mu 保护。
type JobCache struct {
	mu      sync.Mutex
	entries map[jobKey]JobCacheEntry
}

type jobKey struct {
	repo string
	id   int64
}

// webhook 的 UpdatedAt 是送达时间，迟到的 queued 不能覆盖已开跑或完成的同一 job。
func advances(old, next Job) bool {
	if old.Status == "completed" {
		return false
	}
	if next.Status == "completed" {
		return true
	}
	return old.Status != "in_progress" || next.Status == "in_progress"
}

// NewJobCache 构造空缓存。
func NewJobCache() *JobCache { return &JobCache{entries: map[jobKey]JobCacheEntry{}} }

// Put 写入/更新一条快照。
func (c *JobCache) Put(e JobCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := jobKey{e.Repo, e.Job.ID}
	if old, ok := c.entries[key]; ok && (!advances(old.Job, e.Job) || old.UpdatedAt.After(e.UpdatedAt) && old.Job.Status == e.Job.Status) {
		return
	}
	c.entries[key] = e
}

// Snapshot 返回 repo 的未过期条目（2 小时，§3.4.5）。
func (c *JobCache) Snapshot(now time.Time, repo string) []JobCacheEntry {
	return c.snapshot(now, repo, nil)
}

// 在同一把锁下淘汰已结束或已被重跑取代的尝试，避免误删同时到达的新 webhook。
func (c *JobCache) snapshot(now time.Time, repo string, runs map[int64]githubapp.Run) []JobCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []JobCacheEntry
	for k, e := range c.entries {
		if now.Sub(e.UpdatedAt) > 2*time.Hour {
			delete(c.entries, k)
			continue
		}
		if e.Repo != repo {
			continue
		}
		run := runs[e.Job.RunID]
		// 重跑时缺少尝试号的 queued 只信最新 jobs，迟到的旧 webhook 不再参与扩容。
		unknownQueue := run.RunAttempt > 1 && e.RunAttempt == 0 && e.Job.Status == "queued"
		older := e.RunAttempt > 0 && e.RunAttempt < run.RunAttempt
		completed := run.Status == "completed" && (run.RunAttempt == 0 || e.RunAttempt <= run.RunAttempt)
		if older || completed || unknownQueue {
			delete(c.entries, k)
			continue
		}
		out = append(out, e)
	}
	return out
}

// autoLabels 是 runner 注册自动携带的标签，profile 无需声明（§3.3）。
var autoLabels = map[string]bool{"self-hosted": true, "linux": true, "x64": true}

// Matchable 判定 job 的 labels 是否能被 profile 满足（§3.5 步骤 4）：
// job labels（小写化）⊆ {self-hosted, linux, x64} ∪ profile.labels（小写化）。
func Matchable(jobLabels []string, p config.Profile) bool {
	allowed := map[string]bool{}
	for l := range autoLabels {
		allowed[l] = true
	}
	for _, l := range p.Labels {
		allowed[strings.ToLower(l)] = true
	}
	for _, l := range jobLabels {
		if !allowed[strings.ToLower(l)] {
			return false
		}
	}
	return true
}

// Collect 采集一个仓：近 24h 未完成 run → 逐 run jobs（filter=latest）→
// 合并 webhook 缓存 → 状态过滤 → label 匹配 → runners → 按仓 tag 列机器。
// 任一路失败：该路之后的相关字段留空、Complete=false，其余路照采（§3.5
// 步骤 7——decide 对不完整观察整轮冻结，§2.2 原则 7）；首错随 Obs 返回供日志。
func (c *Collector) Collect(ctx context.Context, r config.RepoEntry, p config.Profile) (Obs, error) {
	repo := r.Repo
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	obs := Obs{Now: now, Complete: true, JobsOK: true, RunnersOK: true, MachinesOK: true}
	var firstErr error
	fail := func(err error, leg *bool) {
		obs.Complete = false
		*leg = false
		if firstErr == nil {
			firstErr = err
		}
	}

	byID := map[int64]Job{}
	runs, err := c.GH.ListRuns(ctx, repo, now.Add(-24*time.Hour))
	if err != nil {
		fail(err, &obs.JobsOK)
	} else {
		byRun := map[int64]githubapp.Run{}
		for _, run := range runs {
			if c.Cache != nil && (run.Status == "completed" || run.RunAttempt > 1) {
				byRun[run.ID] = run
			}
			if run.Status == "completed" {
				continue
			}
			jobs, err := c.GH.ListJobs(ctx, repo, run.ID)
			if err != nil {
				fail(err, &obs.JobsOK)
				break
			}
			for _, j := range jobs {
				byID[j.ID] = Job{
					ID: j.ID, RunID: j.RunID, Status: j.Status, Labels: j.Labels,
					CreatedAt: j.CreatedAt, StartedAt: j.StartedAt, RunnerName: j.RunnerName,
				}
			}
		}
		// webhook 缓存合并：同 job id 以 updated 更新者为准（§3.5 步骤 2）。
		if c.Cache != nil {
			for _, e := range c.Cache.snapshot(now, repo, byRun) {
				if old, ok := byID[e.Job.ID]; !ok || (advances(old, e.Job) && (e.Job.Status == "completed" || e.UpdatedAt.After(jobUpdated(old)))) {
					byID[e.Job.ID] = e.Job
				}
			}
		}
		for _, j := range byID {
			switch j.Status {
			case "completed":
				continue
			case "queued", "in_progress":
				if j.Status == "queued" && !Matchable(j.Labels, p) {
					obs.UnmatchedQueued = append(obs.UnmatchedQueued, j)
					continue
				}
				obs.Jobs = append(obs.Jobs, j)
			default:
				// waiting（环境审批）/requested/pending：不算需求（action_required
				// 的 fork PR 也在此，§7），仅计数。
				obs.PendingJobs++
			}
		}
	}

	ghRunners, err := c.GH.ListRunners(ctx, repo)
	if err != nil {
		fail(err, &obs.RunnersOK)
	} else {
		for _, gr := range ghRunners {
			obs.Runners = append(obs.Runners, Runner{
				ID: gr.ID, Name: gr.Name, Status: gr.Status, Busy: gr.Busy, Labels: gr.LabelNames(),
			})
		}
	}

	pool := c.PoolOf(r, p)
	tag := r.Tag()
	machines, err := pool.Provider.List(ctx, tag)
	if err != nil {
		fail(err, &obs.MachinesOK)
	} else {
		// 决策记忆和 runner 注册均按机器名关联。同名会把一台机器的状态套到另一台。
		owned, err := regexp.Compile(pool.Provider.Namer().Pattern(r.NamePrefix()))
		if err != nil {
			fail(err, &obs.MachinesOK)
			return obs, firstErr
		}
		names := make(map[string]bool, len(machines))
		for _, m := range machines {
			if m.Pool != pool.Name || m.ID == "" || !owned.MatchString(m.Name) || !slices.Contains(m.Tags, tag) ||
				slices.ContainsFunc(m.Tags, func(t string) bool { return t == "ciorch-host" || strings.HasPrefix(t, "ciorch-r-") && t != tag }) {
				fail(fmt.Errorf("仓 %s 的机器 %q 池、名称或归属标签不符", repo, m.Name), &obs.MachinesOK)
				return obs, firstErr
			}
			if m.Name == "" || names[m.Name] {
				fail(fmt.Errorf("仓 %s 的机器名为空或重复: %q", repo, m.Name), &obs.MachinesOK)
				return obs, firstErr
			}
			names[m.Name] = true
		}
		obs.Machines = machines
	}
	return obs, firstErr
}

// jobUpdated 近似取 job 的最后信号时间（started_at 或 created_at）。
func jobUpdated(j Job) time.Time {
	if j.StartedAt.After(j.CreatedAt) {
		return j.StartedAt
	}
	return j.CreatedAt
}
