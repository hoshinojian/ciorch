// Package stats 是 ciorch stats 的纯计算核心：输入 GitHub 侧 runs/jobs 事实，
// 输出排队等待、冷启代理、run 总时长的统计报告。无 IO、不读时钟。
//
// 口径（docs/REDESIGN.md §9 阶段 1）：
//   - 排队等待 = job started_at - created_at（仅计入已开跑且非重跑失真的 job）
//   - 冷启代理 = 窗口内每个 runner 注册 id 最早有效开跑的 job 的排队等待（含建机时间上界）
//   - run 总时长 = max(job completed_at) - run_started_at（最新 attempt 起点；
//     仅首次运行缺 run_started_at 时退回 created_at）
//   - filter=latest 可能返回上次尝试的 job。重跑缺少尝试起点、开跑早于本次尝试
//     或早于 job 创建的任务计入 RerunExcludedJobs，不进样本
//   - 分位数 = nearest-rank（ceil(p/100·N)，确定性、无插值歧义）
package stats

import (
	"math"
	"sort"
	"time"
)

// Run 是一个 workflow run 及其全部 job（GitHub 侧事实，filter=latest 口径）。
type Run struct {
	ID           int64
	RunAttempt   int // 1 = 原始；>1 = 重跑（rerun-failed-jobs 后的最新 attempt）
	CreatedAt    time.Time
	RunStartedAt time.Time // 最新 attempt 的开始时间，零值表示未知
	Jobs         []Job
}

// Job 是 jobs 接口的一个 job 快照。
type Job struct {
	ID          int64
	Name        string
	Status      string
	Conclusion  string
	CreatedAt   time.Time
	StartedAt   time.Time // queued 也可能带占位时间，需核对状态和 runner
	CompletedAt time.Time
	RunnerID    int64 // GitHub 注册 id：删机重建后名字可能复用（-01 反复从 01 起），id 必新
	RunnerName  string
}

// JobStat 是按 job 名分组的统计。
type JobStat struct {
	N   int
	P50 time.Duration
	P95 time.Duration
	Max time.Duration
}

// ColdStart 是冷启代理指标（新机器首 job 等待）。
type ColdStart struct {
	Samples int
	Avg     time.Duration
	Max     time.Duration
}

// Report 是一个仓一个窗口的统计报告。
type Report struct {
	Repo        string
	Runs        int
	RerunRuns   int // run_attempt > 1 的 run 数
	JobsStarted int // 有效排队样本数（不含重跑排除）
	// RerunExcludedJobs 统计时间失真或无法确认为最新尝试的重跑样本。
	RerunExcludedJobs int
	QueueWaitP50      time.Duration
	QueueWaitP95      time.Duration
	QueueWaitMax      time.Duration
	RunTotalP50       time.Duration
	RunTotalP95       time.Duration
	RunTotalMax       time.Duration
	ColdStart         ColdStart
	ByJob             map[string]JobStat
}

// started 要求状态、时间和 runner 归属共同佐证，排除 queued 占位和跳过的任务。
func (j Job) started() bool {
	return (j.Status == "in_progress" || j.Status == "completed") && j.Conclusion != "skipped" &&
		(j.RunnerID != 0 || j.RunnerName != "") && !j.CreatedAt.IsZero() && !j.StartedAt.IsZero()
}

// Compute 计算统计报告。runs 和 jobs 顺序均不影响冷启首见判定。
func Compute(repo string, runs []Run) Report {
	rep := Report{Repo: repo, ByJob: map[string]JobStat{}}

	var queueWaits, runTotals []time.Duration
	type runnerKey struct {
		id   int64
		name string
	}
	first := map[runnerKey]Job{}
	perJob := map[string][]time.Duration{}

	for _, r := range runs {
		if len(r.Jobs) == 0 {
			continue
		}
		rep.Runs++
		start := r.RunStartedAt
		if r.RunAttempt > 1 {
			rep.RerunRuns++
		} else if start.IsZero() {
			start = r.CreatedAt
		}
		var lastDone time.Time
		for _, j := range r.Jobs {
			// 取消等未开跑的 job 仍可能决定 run 的结束时间。
			if j.CompletedAt.After(lastDone) {
				lastDone = j.CompletedAt
			}
			if !j.started() {
				continue
			}
			if j.StartedAt.Before(j.CreatedAt) || (r.RunAttempt > 1 && (start.IsZero() || j.StartedAt.Before(start))) {
				if r.RunAttempt > 1 {
					rep.RerunExcludedJobs++
				}
				continue
			}
			w := j.StartedAt.Sub(j.CreatedAt)
			queueWaits = append(queueWaits, w)
			perJob[j.Name] = append(perJob[j.Name], w)
			rep.JobsStarted++

			// 删机重建可复用名字，优先按注册 id。重跑和并行 run 会打乱开跑顺序。
			key := runnerKey{id: j.RunnerID}
			if j.RunnerID == 0 {
				key.name = j.RunnerName
			}
			prev, ok := first[key]
			if !ok || j.StartedAt.Before(prev.StartedAt) || (j.StartedAt.Equal(prev.StartedAt) && j.CreatedAt.Before(prev.CreatedAt)) {
				first[key] = j
			}
		}
		if !start.IsZero() && lastDone.After(start) {
			runTotals = append(runTotals, lastDone.Sub(start))
		}
	}

	coldWaits := make([]time.Duration, 0, len(first))
	for _, j := range first {
		coldWaits = append(coldWaits, j.StartedAt.Sub(j.CreatedAt))
	}
	rep.QueueWaitP50, rep.QueueWaitP95, rep.QueueWaitMax = distill(queueWaits)
	rep.RunTotalP50, rep.RunTotalP95, rep.RunTotalMax = distill(runTotals)
	rep.ColdStart.Samples = len(coldWaits)
	rep.ColdStart.Avg, rep.ColdStart.Max = avgMax(coldWaits)
	for name, ws := range perJob {
		p50, p95, mx := distill(ws)
		rep.ByJob[name] = JobStat{N: len(ws), P50: p50, P95: p95, Max: mx}
	}
	return rep
}

// distill 返回 nearest-rank 分位数与最大值。
func distill(ws []time.Duration) (p50, p95, max time.Duration) {
	if len(ws) == 0 {
		return 0, 0, 0
	}
	sorted := append([]time.Duration(nil), ws...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	rank := func(p float64) time.Duration { return sorted[rankIdx(len(sorted), p)] }
	return rank(50), rank(95), sorted[len(sorted)-1]
}

func rankIdx(n int, p float64) int {
	i := int(math.Ceil(float64(n) * p / 100.0))
	if i < 1 {
		i = 1
	}
	return i - 1
}

func avgMax(ws []time.Duration) (avg, max time.Duration) {
	if len(ws) == 0 {
		return 0, 0
	}
	var sum time.Duration
	for _, w := range ws {
		sum += w
		if w > max {
			max = w
		}
	}
	return sum / time.Duration(len(ws)), max
}
