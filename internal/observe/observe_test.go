package observe

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/hoshinojian/ciorch/internal/config"
	"github.com/hoshinojian/ciorch/internal/githubapp"
	"github.com/hoshinojian/ciorch/internal/machine"
	"github.com/hoshinojian/ciorch/internal/machine/machinetest"
)

var now = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

type fakeGH struct {
	runs        []githubapp.Run
	jobs        map[int64][]githubapp.Job // runID → jobs
	runners     []githubapp.Runner
	failRuns    error
	failOneJobs error // 首个 run 的 jobs 调用失败
	failRunner  error
}

func (f *fakeGH) ListRuns(ctx context.Context, repo string, since time.Time) ([]githubapp.Run, error) {
	if f.failRuns != nil {
		return nil, f.failRuns
	}
	return f.runs, nil
}
func (f *fakeGH) ListJobs(ctx context.Context, repo string, runID int64) ([]githubapp.Job, error) {
	if f.failOneJobs != nil && runID == f.runs[0].ID {
		return nil, f.failOneJobs
	}
	return f.jobs[runID], nil
}
func (f *fakeGH) ListRunners(ctx context.Context, repo string) ([]githubapp.Runner, error) {
	if f.failRunner != nil {
		return nil, f.failRunner
	}
	return f.runners, nil
}

// fakePool 包装 machinetest.Fake，补持续失败开关（FailNextList 只失败一次）。
type fakePool struct {
	*machinetest.Fake
	failList error
}

func (f *fakePool) List(ctx context.Context, tag string) ([]machine.Machine, error) {
	if f.failList != nil {
		return nil, f.failList
	}
	return f.Fake.List(ctx, tag)
}

func newFakePool() *fakePool {
	p := &fakePool{Fake: machinetest.NewFake("go-heavy")}
	p.Now = func() time.Time { return now }
	return p
}

func repo1() config.RepoEntry { return config.RepoEntry{Repo: "hoshinojian/nms", Profile: "go-heavy"} }

func prof() config.Profile {
	return config.Profile{Pools: []string{"go-heavy"}, Labels: []string{"ci"}, RunnersPerDroplet: 1}
}

func collector(gh *fakeGH, pool *fakePool, cache *JobCache) *Collector {
	poolOf := func(r config.RepoEntry, p config.Profile) Pool { return Pool{Name: "go-heavy", Provider: pool} }
	return &Collector{GH: gh, PoolOf: poolOf, Cache: cache, Now: func() time.Time { return now }}
}

func j(id int64, status string, created time.Time, labels ...string) githubapp.Job {
	return githubapp.Job{ID: id, RunID: 100, Name: "test", Status: status, CreatedAt: created, Labels: labels}
}

// §8.1：label 匹配大小写、self-hosted 自动标签。
func TestMatchable(t *testing.T) {
	p := prof() // labels: ["ci"]
	cases := map[string][]string{
		"精确匹配":              {"self-hosted", "ci"},
		"大小写不敏感":            {"Self-Hosted", "CI"},
		"自动标签无需 profile 声明": {"self-hosted", "linux", "x64"},
	}
	for name, labels := range cases {
		if !Matchable(labels, p) {
			t.Errorf("%s：%v 应可匹配", name, labels)
		}
	}
	if Matchable([]string{"self-hosted", "ubuntu-latest"}, p) {
		t.Error("profile 外 label（ubuntu-latest）不应匹配")
	}
	if Matchable([]string{"self-hosted", "ci-sandbox"}, p) {
		t.Error("相近但不同的 label 不应匹配")
	}
}

// §8.1：P141 场景——run status=queued 但 jobs 全 completed → Q=0。
func TestP141AllJobsCompletedMeansNoDemand(t *testing.T) {
	gh := &fakeGH{
		runs: []githubapp.Run{{ID: 100, Status: "queued", CreatedAt: now.Add(-10 * time.Minute)}},
		jobs: map[int64][]githubapp.Job{
			100: {j(1, "completed", now.Add(-9*time.Minute), "self-hosted", "ci")},
		},
	}
	obs, err := collector(gh, newFakePool(), nil).Collect(context.Background(), repo1(), prof())
	if err != nil {
		t.Fatal(err)
	}
	if len(obs.Jobs) != 0 {
		t.Fatalf("jobs 全 completed 不算需求: %+v", obs.Jobs)
	}
	if !obs.Complete {
		t.Fatal("三路成功应 Complete=true")
	}
}

// 未完成 job 状态过滤：queued/in_progress 是需求；waiting/requested 仅计数。
func TestStatusFilterCountsPending(t *testing.T) {
	gh := &fakeGH{
		runs: []githubapp.Run{{ID: 100, Status: "in_progress", CreatedAt: now.Add(-30 * time.Minute)}},
		jobs: map[int64][]githubapp.Job{
			100: {
				j(1, "queued", now.Add(-5*time.Minute), "self-hosted", "ci"),
				j(2, "in_progress", now.Add(-20*time.Minute), "self-hosted", "ci"),
				j(3, "waiting", now.Add(-40*time.Minute), "self-hosted", "ci"),
				j(4, "requested", now.Add(-40*time.Minute), "self-hosted", "ci"),
			},
		},
	}
	obs, err := collector(gh, newFakePool(), nil).Collect(context.Background(), repo1(), prof())
	if err != nil {
		t.Fatal(err)
	}
	if len(obs.Jobs) != 2 {
		t.Fatalf("queued+in_progress 应 2 个: %+v", obs.Jobs)
	}
	if obs.PendingJobs != 2 {
		t.Fatalf("waiting/requested 应计数 2，got %d", obs.PendingJobs)
	}
}

// label 不满足的 queued job → UnmatchedQueued（场景 E 信号），不计需求。
func TestUnmatchedQueuedSeparated(t *testing.T) {
	gh := &fakeGH{
		runs: []githubapp.Run{{ID: 100, Status: "queued", CreatedAt: now.Add(-6 * time.Minute)}},
		jobs: map[int64][]githubapp.Job{
			100: {
				j(1, "queued", now.Add(-6*time.Minute), "self-hosted", "nonexistent"),
				j(2, "queued", now.Add(-2*time.Minute), "self-hosted", "ci"),
			},
		},
	}
	obs, _ := collector(gh, newFakePool(), nil).Collect(context.Background(), repo1(), prof())
	if len(obs.UnmatchedQueued) != 1 || obs.UnmatchedQueued[0].ID != 1 {
		t.Fatalf("不可满足的 queued job 应入 UnmatchedQueued: %+v", obs.UnmatchedQueued)
	}
	if len(obs.Jobs) != 1 || obs.Jobs[0].ID != 2 {
		t.Fatalf("可满足的才计需求: %+v", obs.Jobs)
	}
}

// completed run 跳过（不拉 jobs）。
func TestCompletedRunsSkipped(t *testing.T) {
	gh := &fakeGH{
		runs: []githubapp.Run{{ID: 100, Status: "completed", CreatedAt: now.Add(-1 * time.Hour)}},
		jobs: map[int64][]githubapp.Job{},
	}
	obs, err := collector(gh, newFakePool(), nil).Collect(context.Background(), repo1(), prof())
	if err != nil {
		t.Fatal(err)
	}
	if len(obs.Jobs) != 0 {
		t.Fatalf("completed run 不贡献 job: %+v", obs.Jobs)
	}
}

// webhook 缓存合并：缓存更新者胜过 REST 快照；过期条目丢弃。
func TestWebhookCacheMerge(t *testing.T) {
	restTime := now.Add(-3 * time.Minute)
	gh := &fakeGH{
		runs: []githubapp.Run{{ID: 100, Status: "queued", CreatedAt: restTime}},
		jobs: map[int64][]githubapp.Job{
			100: {j(1, "queued", restTime, "self-hosted", "ci")},
		},
	}
	cache := NewJobCache()
	r := repo1().Repo
	// job 1：webhook 比REST 新（30s 前收到 queued）——不改变结果但走合并路径
	cache.Put(JobCacheEntry{Repo: r, Job: Job{ID: 1, RunID: 100, Status: "queued", Labels: []string{"self-hosted", "ci"}, CreatedAt: restTime}, UpdatedAt: now.Add(-30 * time.Second)})
	// job 2：只在 webhook 里出现（run 列表尚未反映的刚出现 job）
	cache.Put(JobCacheEntry{Repo: r, Job: Job{ID: 2, RunID: 101, Status: "queued", Labels: []string{"self-hosted", "ci"}, CreatedAt: now.Add(-1 * time.Minute)}, UpdatedAt: now.Add(-1 * time.Minute)})
	// job 3：过期（3 小时前）
	cache.Put(JobCacheEntry{Repo: r, Job: Job{ID: 3, RunID: 102, Status: "queued", Labels: []string{"self-hosted", "ci"}, CreatedAt: now.Add(-3 * time.Hour)}, UpdatedAt: now.Add(-3 * time.Hour)})

	obs, err := collector(gh, newFakePool(), cache).Collect(context.Background(), repo1(), prof())
	if err != nil {
		t.Fatal(err)
	}
	ids := map[int64]bool{}
	for _, jb := range obs.Jobs {
		ids[jb.ID] = true
	}
	if !ids[1] || !ids[2] {
		t.Fatalf("REST 与 webhook 的 job 都应在：got %v", ids)
	}
	if ids[3] {
		t.Fatal("过期缓存条目应丢弃")
	}
}

// webhook 缓存按仓隔离：别仓的 job 既不算本仓需求，也不进本仓场景 E。
// 回归：nms 接管后 nms 的 [self-hosted,ci] 排队 job 混进 sandbox 观察，
// sandbox profile 满足不了 → sandbox 误开"label 不匹配"事故（sandbox#8）。
func TestWebhookCacheScopedToRepo(t *testing.T) {
	cache := NewJobCache()
	cache.Put(JobCacheEntry{Repo: "hoshinojian/ciorch-sandbox",
		Job:       Job{ID: 7, RunID: 200, Status: "queued", Labels: []string{"self-hosted", "ci-sandbox"}, CreatedAt: now.Add(-10 * time.Minute)},
		UpdatedAt: now.Add(-10 * time.Minute)})
	cache.Put(JobCacheEntry{Repo: "hoshinojian/ciorch-sandbox",
		Job:       Job{ID: 8, RunID: 200, Status: "queued", Labels: []string{"self-hosted", "ci"}, CreatedAt: now.Add(-10 * time.Minute)},
		UpdatedAt: now.Add(-10 * time.Minute)})

	obs, err := collector(&fakeGH{}, newFakePool(), cache).Collect(context.Background(), repo1(), prof())
	if err != nil {
		t.Fatal(err)
	}
	if len(obs.Jobs) != 0 {
		t.Fatalf("别仓 job（即使 label 可满足）不得算本仓需求: %+v", obs.Jobs)
	}
	if len(obs.UnmatchedQueued) != 0 {
		t.Fatalf("别仓 job 不得进本仓场景 E: %+v", obs.UnmatchedQueued)
	}
}

// 缓存由 webhook handler（每请求一个 goroutine）写、daemon 轮询读：
// 必须并发安全（裸 map 并发写会 fatal error 直接崩进程；-race 下必报）。
func TestJobCacheConcurrentAccess(t *testing.T) {
	cache := NewJobCache()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(2)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				cache.Put(JobCacheEntry{Repo: "hoshinojian/nms", Job: Job{ID: int64(g*1000 + i), Status: "queued"}, UpdatedAt: now})
			}
		}(g)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				_ = cache.Snapshot(now, "hoshinojian/nms")
			}
		}()
	}
	wg.Wait()
	if got := len(cache.Snapshot(now, "hoshinojian/nms")); got != 8*200 {
		t.Fatalf("并发写入后应有 %d 条，got %d", 8*200, got)
	}
}

// 任一路失败：Complete=false、部分数据照常返回、其余腿照采。
func TestPartialFailureKeepsOtherLegs(t *testing.T) {
	gh := &fakeGH{
		runs:     []githubapp.Run{{ID: 100, Status: "queued", CreatedAt: now.Add(-5 * time.Minute)}},
		jobs:     map[int64][]githubapp.Job{100: {j(1, "queued", now.Add(-5*time.Minute), "self-hosted", "ci")}},
		runners:  []githubapp.Runner{{ID: 9, Name: "ci-nms-team2-ci-sgp1-01", Status: "online", Busy: false, Labels: []githubapp.RunnerLabel{{ID: 1, Name: "self-hosted"}, {ID: 2, Name: "ci"}}}},
		failRuns: errors.New("TLS handshake timeout"),
	}
	vps := newFakePool()
	vps.Seed(machine.Machine{Pool: "go-heavy", ID: "7", Name: "ci-nms-01", CreatedAt: now.Add(-10 * time.Minute), Tags: []string{repo1().Tag()}})
	obs, err := collector(gh, vps, nil).Collect(context.Background(), repo1(), prof())
	if err == nil {
		t.Fatal("失败腿应带回首错")
	}
	if obs.Complete {
		t.Fatal("runs 腿失败应 Complete=false")
	}
	// runners/droplets 腿照采（decide 只建不删仍可用）
	if len(obs.Runners) != 1 || len(obs.Machines) != 1 {
		t.Fatalf("其余腿应照采: runners=%v machines=%v", obs.Runners, obs.Machines)
	}
	if len(obs.Jobs) != 0 {
		t.Fatalf("jobs 腿失败不应有需求信号: %+v", obs.Jobs)
	}
}

// 机器查询按仓 tag 列机（profile→池解析在装配层；账号钉扎是 provider
// 内部行为，见 internal/provider/vpsctl 的 argv 测试）。
func TestMachineQueryUsesRepoTag(t *testing.T) {
	pool := newFakePool()
	if _, err := collector(&fakeGH{}, pool, nil).Collect(context.Background(), repo1(), prof()); err != nil {
		t.Fatal(err)
	}
	if len(pool.ListedTags) == 0 || pool.ListedTags[0] != repo1().Tag() {
		t.Fatalf("应按仓 tag 列机：%v", pool.ListedTags)
	}
}

func TestWebhookCannotReviveCompletedWork(t *testing.T) {
	cache := NewJobCache()
	repo := repo1().Repo
	gh := &fakeGH{runs: []githubapp.Run{{ID: 100, Status: "completed"}, {ID: 101, Status: "in_progress"}}, jobs: map[int64][]githubapp.Job{101: {j(2, "completed", now.Add(-time.Hour), "ci"), j(3, "in_progress", now.Add(-time.Hour), "ci")}}}
	for id, run := range map[int64]int64{1: 100, 2: 101, 3: 101} {
		cache.Put(JobCacheEntry{Repo: repo, UpdatedAt: now, Job: Job{ID: id, RunID: run, Status: "queued", Labels: []string{"ci"}}})
	}
	o, err := collector(gh, newFakePool(), cache).Collect(t.Context(), repo1(), prof())
	if err != nil || len(o.Jobs) != 1 || o.Jobs[0].ID != 3 || o.Jobs[0].Status != "in_progress" || o.PendingJobs != 0 {
		t.Fatalf("过期 webhook 覆盖轮询: %+v %v", o, err)
	}
}

func TestCacheOrderScopeAndExpiry(t *testing.T) {
	c := NewJobCache()
	put := func(repo, status string, at time.Time) {
		c.Put(JobCacheEntry{Repo: repo, UpdatedAt: at, Job: Job{ID: 1, Status: status}})
	}
	put("a", "completed", now)
	put("a", "queued", now.Add(time.Second))
	put("b", "queued", now)
	for repo, want := range map[string]string{"a": "completed", "b": "queued"} {
		if got := c.Snapshot(now, repo); len(got) != 1 || got[0].Job.Status != want {
			t.Errorf("%s: %v", repo, got)
		}
	}
	c.Snapshot(now.Add(3*time.Hour), "a")
	if len(c.entries) != 0 {
		t.Error("过期条目应释放")
	}
}

func TestDuplicateMachineNamesFreezeObservation(t *testing.T) {
	pool := newFakePool()
	for _, id := range []string{"old", "new"} {
		pool.Seed(machine.Machine{ID: id, Name: "ci-nms-01", Tags: []string{repo1().Tag()}})
	}
	got, err := collector(&fakeGH{}, pool, nil).Collect(t.Context(), repo1(), prof())
	if err == nil || got.Complete || got.MachinesOK || len(got.Machines) != 0 {
		t.Fatalf("同名不同 ID 不能当作完整清单: err=%v obs=%+v", err, got)
	}
}

func TestOwnershipRequiresMatchingNameAndTags(t *testing.T) {
	for _, tc := range []struct {
		name  string
		extra []string
		valid bool
	}{
		{"ci-nms-01", nil, true},
		{"ci-other-01", nil, false},
		{"ci-nms-01", []string{"ciorch-host"}, false},
		{"ci-nms-01", []string{"ciorch-r-another-repo"}, false},
	} {
		pool := newFakePool()
		pool.Seed(machine.Machine{ID: "1", Name: tc.name, Tags: append([]string{"ciorch", repo1().Tag()}, tc.extra...)})
		got, err := collector(&fakeGH{}, pool, nil).Collect(t.Context(), repo1(), prof())
		if got.Complete != tc.valid || got.MachinesOK != tc.valid || (err == nil) != tc.valid || (len(got.Machines) != 0) != tc.valid {
			t.Errorf("name=%s tags=%v complete=%v machines=%d err=%v", tc.name, tc.extra, got.Complete, len(got.Machines), err)
		}
	}
}

func TestCompletedRunCannotRestoreOldQueueAfterRerun(t *testing.T) {
	cache := NewJobCache()
	gh := &fakeGH{runs: []githubapp.Run{{ID: 100, RunAttempt: 1, Status: "completed"}}}
	c := collector(gh, newFakePool(), cache)
	old := now.Add(-30 * time.Minute)
	cache.Put(JobCacheEntry{Repo: repo1().Repo, UpdatedAt: old, Job: Job{ID: 1, RunID: 100, Status: "queued", CreatedAt: old, Labels: []string{"ci"}}})
	if o, err := c.Collect(t.Context(), repo1(), prof()); err != nil || len(o.Jobs) > 0 {
		t.Fatalf("已结束 run 不应有任务: %+v %v", o.Jobs, err)
	}
	gh.runs[0] = githubapp.Run{ID: 100, RunAttempt: 2, Status: "queued"}
	gh.jobs = map[int64][]githubapp.Job{100: {j(2, "queued", now, "ci")}}
	if o, err := c.Collect(t.Context(), repo1(), prof()); err != nil || len(o.Jobs) != 1 || o.Jobs[0].ID != 2 {
		t.Fatalf("重跑重复计入旧尝试: %+v %v", o.Jobs, err)
	}
}

func TestRerunWebhookAttemptIsolation(t *testing.T) {
	cache := NewJobCache()
	put := func(id int64, attempt int) {
		cache.Put(JobCacheEntry{Repo: repo1().Repo, RunAttempt: attempt, UpdatedAt: now, Job: Job{ID: id, RunID: 100, Status: "queued", CreatedAt: now, Labels: []string{"ci"}}})
	}
	put(2, 2) // 新尝试先于 REST 到达
	gh := &fakeGH{runs: []githubapp.Run{{ID: 100, RunAttempt: 1, Status: "completed"}}}
	c := collector(gh, newFakePool(), cache)
	if o, err := c.Collect(t.Context(), repo1(), prof()); err != nil || len(o.Jobs) != 1 || o.Jobs[0].ID != 2 {
		t.Errorf("不得误清已到达的新尝试: %+v %v", o.Jobs, err)
	}
	gh.runs[0] = githubapp.Run{ID: 100, RunAttempt: 2, Status: "in_progress"}
	put(1, 1) // 旧尝试重复投递
	put(3, 0) // 缺少尝试号，且 REST 最新尝试没有此 job
	if o, err := c.Collect(t.Context(), repo1(), prof()); err != nil || len(o.Jobs) != 1 || o.Jobs[0].ID != 2 {
		t.Errorf("旧 webhook 或无法确认的 job 不得参与重跑扩容: %+v %v", o.Jobs, err)
	}
	gh.runs = nil // run 离开查询窗口后，旧缓存也不能再次出现
	if o, err := c.Collect(t.Context(), repo1(), prof()); err != nil || len(o.Jobs) != 1 || o.Jobs[0].ID != 2 {
		t.Errorf("已淘汰的旧排队不能因 run 离开窗口而恢复: %+v %v", o.Jobs, err)
	}
}
