package engine

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hoshinojian/ciorch/internal/budget"

	"github.com/hoshinojian/cirunner/pkg/cloudinit"

	"github.com/hoshinojian/ciorch/internal/config"
	"github.com/hoshinojian/ciorch/internal/decide"
	"github.com/hoshinojian/ciorch/internal/githubapp"
	"github.com/hoshinojian/ciorch/internal/machine"
	"github.com/hoshinojian/ciorch/internal/machine/machinetest"
	"github.com/hoshinojian/ciorch/internal/observe"
)

var tnow = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

// legacyNamer 复刻 vpsctl 池的命名格式（{prefix}-{account}-{region}-NN），
// 让本文件沿用的机器名字面量（ci-nms-team2-ci-sgp1-01 等）继续成立。
type legacyNamer struct{ account, region string }

func (n legacyNamer) Next(prefix string, existing []string) string {
	pre := fmt.Sprintf("%s-%s-%s-", prefix, n.account, n.region)
	max := 0
	for _, name := range existing {
		suffix, ok := strings.CutPrefix(name, pre)
		if !ok {
			continue
		}
		var num int
		if _, err := fmt.Sscanf(suffix, "%d", &num); err == nil && num > max {
			max = num
		}
	}
	return fmt.Sprintf("%s%02d", pre, max+1)
}

func (n legacyNamer) Pattern(prefix string) string {
	return fmt.Sprintf(`^%s-%s-%s-\d{2}$`, prefix, n.account, n.region)
}

// ---------- fakes ----------

type fakeObs struct{ obs observe.Obs }

func (f *fakeObs) Collect(ctx context.Context, r config.RepoEntry, p config.Profile) (observe.Obs, error) {
	return f.obs, nil
}

type fakeGH struct {
	token       string
	removeErr   map[int64]error
	removed     []int64
	listRunners []githubapp.Runner
	listErr     error
	reruns      []int64
}

func (f *fakeGH) MintToken(ctx context.Context, repo string) (string, error) {
	if f.token == "" {
		return "REGTOKEN1234567890", nil
	}
	return f.token, nil
}
func (f *fakeGH) RemoveRunner(ctx context.Context, repo string, id int64) error {
	if f.removeErr != nil {
		if err, ok := f.removeErr[id]; ok {
			return err
		}
	}
	f.removed = append(f.removed, id)
	return nil
}
func (f *fakeGH) ListRunners(ctx context.Context, repo string) ([]githubapp.Runner, error) {
	return f.listRunners, f.listErr
}
func (f *fakeGH) RerunFailedJobs(ctx context.Context, repo string, runID int64) error {
	f.reruns = append(f.reruns, runID)
	return nil
}

type fakeSSH struct{ acts []string }

func (f *fakeSSH) Act(ctx context.Context, ip, action string) ([]byte, error) {
	f.acts = append(f.acts, ip+":"+action)
	return []byte(`{"ok":true}`), nil
}

type fakeRenderer struct{}

func (fakeRenderer) Render(o RenderParams) ([]byte, error) {
	if !strings.Contains(o.RepoURL, "github.com") || o.Token == "" || o.RunnerName == "" {
		return nil, fmt.Errorf("渲染参数不全: %+v", o)
	}
	return []byte("#cloud-config\n"), nil
}

// ---------- fixtures ----------

func testCfg(t *testing.T) *config.Config {
	t.Helper()
	return &config.Config{
		StateDir:          t.TempDir(),
		Global:            config.GlobalCfg{MaxMachines: 2, DailyBudgetUSD: 5},
		SSHPublicKeyFiles: []string{},
		Profiles: map[string]config.Profile{
			"go-heavy": {Pools: []string{"go-heavy"}, Labels: []string{"ci"}, RunnersPerDroplet: 1},
		},
		Repos: []config.RepoEntry{{Repo: "hoshinojian/nms", Profile: "go-heavy", MaxRunners: 2}},
	}
}

// newFakePool 构造一个 vpsctl 命名格式的 fake 池（池名 = profile 名，同装配层过渡桥）。
func newFakePool() *machinetest.Fake {
	f := machinetest.NewFake("go-heavy")
	f.NamerImpl = legacyNamer{account: "team2-ci", region: "sgp1"}
	f.Now = func() time.Time { return tnow }
	return f
}

func newEngine(t *testing.T, gh *fakeGH, pool *machinetest.Fake, obsrv Observer) *Engine {
	t.Helper()
	providers := map[string]machine.Provider{"go-heavy": pool}
	poolOf := func(r config.RepoEntry, p config.Profile) observe.Pool {
		return observe.Pool{Name: "go-heavy", Provider: providers[r.Profile]}
	}
	e := New(testCfg(t), gh, providers, poolOf, &fakeSSH{}, fakeRenderer{}, log.New(io.Discard, "", 0))
	e.SetCollector(obsrv)
	return e
}

func nmsRepo() config.RepoEntry {
	return config.RepoEntry{Repo: "hoshinojian/nms", Profile: "go-heavy", MaxRunners: 2}
}

func mkMachine(id, name string, age time.Duration) machine.Machine {
	return machine.Machine{Pool: "go-heavy", ID: id, Name: name, CreatedAt: tnow.Add(-age),
		Addr: "10.0.0.1", HourlyCost: 141.0 / 672.0, Tags: []string{"ciorch"}}
}

// ---------- §8.1 engine 条目 ----------

// 执行顺序：删在建前（硬寿命 Drain + 扩容 Create 同轮）。
func TestExecuteOrderDeleteBeforeCreate(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	o := observe.Obs{Now: tnow, Complete: true}
	for i := 0; i < 5; i++ {
		o.Jobs = append(o.Jobs, observe.Job{ID: int64(i), RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)})
	}
	o.Machines = []machine.Machine{mkMachine("d1", name, 9*time.Hour)}
	o.Runners = []observe.Runner{{ID: 42, Name: name, Status: "online", Busy: false}}
	gh := &fakeGH{}
	pool := newFakePool()
	// 预置状态：机器早已 online 且空闲 30m（硬寿命 9h → Drain；Q=5 → Create）
	st := preloadState(gh, name)
	e := newEngine(t, gh, pool, &fakeObs{o})
	e.States[nmsRepo().Repo] = st
	if _, _, err := e.Reconcile(context.Background(), nmsRepo(), false); err != nil {
		t.Fatal(err)
	}
	if len(pool.Events) < 2 || !strings.HasPrefix(pool.Events[0], "delete:") || !strings.HasPrefix(pool.Events[1], "create:") {
		t.Fatalf("删应在建前：events=%v", pool.Events)
	}
}

// Drain：注销失败 → 本轮不删机。
func TestDrainRegistrationFailureKeepsMachine(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	o := observe.Obs{Now: tnow, Complete: true}
	o.Machines = []machine.Machine{mkMachine("d1", name, 9*time.Hour)}
	o.Runners = []observe.Runner{{ID: 42, Name: name, Status: "online", Busy: false}}
	gh := &fakeGH{removeErr: map[int64]error{42: fmt.Errorf("422 Cannot delete a runner that is busy")}}
	pool := newFakePool()
	e := newEngine(t, gh, pool, &fakeObs{o})
	e.States[nmsRepo().Repo] = preloadState(gh, name)
	if _, _, err := e.Reconcile(context.Background(), nmsRepo(), false); err != nil {
		t.Fatal(err)
	}
	if len(pool.Deleted) != 0 {
		t.Fatalf("注销失败不应删机：deleted=%v", pool.Deleted)
	}
}

// 动作隔离：Drain 注销失败，同轮 Create 照做。
func TestActionIsolation(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	o := observe.Obs{Now: tnow, Complete: true}
	for i := 0; i < 5; i++ {
		o.Jobs = append(o.Jobs, observe.Job{ID: int64(i), RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)})
	}
	o.Machines = []machine.Machine{mkMachine("d1", name, 9*time.Hour)}
	o.Runners = []observe.Runner{{ID: 42, Name: name, Status: "online", Busy: false}}
	gh := &fakeGH{removeErr: map[int64]error{42: fmt.Errorf("boom")}}
	pool := newFakePool()
	e := newEngine(t, gh, pool, &fakeObs{o})
	e.States[nmsRepo().Repo] = preloadState(gh, name)
	if _, _, err := e.Reconcile(context.Background(), nmsRepo(), false); err != nil {
		t.Fatal(err)
	}
	if len(pool.Created) != 1 {
		t.Fatalf("一个动作失败不应拖垮同轮其他动作：created=%v", pool.Created)
	}
}

// 建机请求经 Provider：名字由池 Namer 取、cloud-init 原样传入、tags 含公共与仓标记；
// 建机失败回填退避（场景 I）。user-data 落盘/清理是 Provider 职责
// （见 internal/provider/vpsctl 的 TestUserDataLifecycle）。
func TestCreateRequestAndFailureBackoff(t *testing.T) {
	o := observe.Obs{Now: tnow, Complete: true}
	o.Jobs = []observe.Job{{ID: 1, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)}}

	// 失败：回填 CreateFailStreak
	pool := newFakePool()
	pool.CreateErr = fmt.Errorf("DO 503")
	e := newEngine(t, &fakeGH{}, pool, &fakeObs{o})
	if _, _, err := e.Reconcile(context.Background(), nmsRepo(), false); err != nil {
		t.Fatal(err)
	}
	if e.States[nmsRepo().Repo].CreateFailStreak != 1 {
		t.Fatalf("失败应回填 CreateFailStreak=1，got %+v", e.States[nmsRepo().Repo])
	}

	// 成功：请求内容完整、名字跳号正确
	pool2 := newFakePool()
	pool2.Seed(mkMachine("d1", "ci-nms-team2-ci-sgp1-01", time.Hour))
	e2 := newEngine(t, &fakeGH{}, pool2, &fakeObs{o})
	o2 := o
	o2.Machines = []machine.Machine{mkMachine("d1", "ci-nms-team2-ci-sgp1-01", time.Hour)}
	e2.SetCollector(&fakeObs{o2})
	if _, _, err := e2.Reconcile(context.Background(), nmsRepo(), false); err != nil {
		t.Fatal(err)
	}
	if len(pool2.Created) != 1 {
		t.Fatalf("应建 1 台：%v", pool2.Created)
	}
	req := pool2.Created[0]
	if req.Name != "ci-nms-team2-ci-sgp1-02" {
		t.Fatalf("名字应跳号取 02：%q", req.Name)
	}
	if string(req.UserData) != "#cloud-config\n" || len(req.UserData) == 0 {
		t.Fatalf("cloud-init 应原样传入：%q", req.UserData)
	}
	if got := strings.Join(req.Tags, ","); !strings.Contains(got, "ciorch") || !strings.Contains(got, nmsRepo().Tag()) || !strings.Contains(got, "ciorch-req-") {
		t.Fatalf("建机 tags 应含公共与仓 tag：%v", req.Tags)
	}
}

// dry-run：只决策不执行。
func TestDryRunExecutesNothing(t *testing.T) {
	o := observe.Obs{Now: tnow, Complete: true}
	o.Jobs = []observe.Job{{ID: 1, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)}}
	gh := &fakeGH{}
	pool := newFakePool()
	e := newEngine(t, gh, pool, &fakeObs{o})
	acts, _, err := e.Reconcile(context.Background(), nmsRepo(), true)
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) == 0 || len(pool.Created) != 0 || len(gh.removed) != 0 {
		t.Fatalf("dry-run 不执行：acts=%v created=%v", acts, pool.Created)
	}
}

// 场景 J：孤儿机器（公共标记、无仓标记）只报告，绝不删。
func TestOrphansReportedNeverDeleted(t *testing.T) {
	repoTag := nmsRepo().Tag()
	pool := newFakePool()
	pool.Seed(machine.Machine{Pool: "go-heavy", ID: "1", Name: "mystery-01", Tags: []string{"ciorch"}})                       // 孤儿
	pool.Seed(machine.Machine{Pool: "go-heavy", ID: "2", Name: "ci-nms-team2-ci-sgp1-01", Tags: []string{"ciorch", repoTag}}) // 正常
	pool.Seed(machine.Machine{Pool: "go-heavy", ID: "3", Name: "ciorch-host-1", Tags: []string{"ciorch-host"}})               // 编排器自身（公共标记列表不出）
	e := New(testCfg(t), &fakeGH{}, map[string]machine.Provider{"go-heavy": pool}, nil, &fakeSSH{}, fakeRenderer{}, log.New(io.Discard, "", 0))
	pool.Seed(machine.Machine{Pool: "go-heavy", ID: "4", Name: "host", Tags: []string{"ciorch", "ciorch-host"}})
	inventory, err := e.ScanInventory(context.Background())
	orphans := inventory.Orphans
	if err != nil {
		t.Fatal(err)
	}
	if len(orphans) != 1 || orphans[0].ID != "1" {
		t.Fatalf("应只识别 1 台孤儿：%+v", orphans)
	}
	if len(pool.Deleted) != 0 {
		t.Fatal("孤儿绝不删除")
	}
}

// preloadState 构造"机器已 online 且空闲超 30m"的状态（硬寿命/空闲判定用）。
func preloadState(gh *fakeGH, name string) decide.RepoState {
	return decide.RepoState{
		Machines: map[string]decide.MachineState{
			name: {FirstOnlineAt: tnow.Add(-9 * time.Hour), IdleSince: tnow.Add(-30 * time.Minute)},
		},
	}
}

// 复审修正 7：多仓并发 Reconcile 不炸 map（-race 下跑）。
func TestConcurrentReposNoRace(t *testing.T) {
	cfg := testCfg(t)
	cfg.Repos = []config.RepoEntry{
		{Repo: "hoshinojian/nms", Profile: "go-heavy", MaxRunners: 2},
		{Repo: "hoshinojian/web", Profile: "go-heavy", MaxRunners: 2},
	}
	// 复审复现条件：观察里有机器（Machines map 会被写），两仓并发 200 轮
	mname := "ci-nms-team2-ci-sgp1-01"
	obsrv := &fakeObs{observe.Obs{Now: tnow, Complete: true, JobsOK: true, RunnersOK: true, MachinesOK: true,
		Machines: []machine.Machine{mkMachine("d1", mname, 30*time.Minute)},
		Runners:  []observe.Runner{{ID: 42, Name: mname, Status: "online", Busy: false}},
		Jobs:     []observe.Job{{ID: 1, RunID: 1, Status: "in_progress", CreatedAt: tnow.Add(-20 * time.Minute), StartedAt: tnow.Add(-20 * time.Minute), RunnerName: mname}},
	}}
	pool := newFakePool()
	poolOf := func(r config.RepoEntry, p config.Profile) observe.Pool {
		return observe.Pool{Name: "go-heavy", Provider: pool}
	}
	e := New(cfg, &fakeGH{}, map[string]machine.Provider{"go-heavy": pool}, poolOf, &fakeSSH{}, fakeRenderer{}, log.New(io.Discard, "", 0))
	e.SetCollector(obsrv)
	var wg sync.WaitGroup
	for _, r := range cfg.Repos {
		wg.Add(1)
		go func(repo config.RepoEntry) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if _, _, err := e.Reconcile(context.Background(), repo, true); err != nil {
					t.Errorf("reconcile: %v", err)
					return
				}
				_ = e.StatesSnapshot() // 模拟 daemon 持久化读
			}
		}(r)
	}
	wg.Wait()
}

// 复审修正 8：两仓同时要机、只剩 1 个名额 → 只建 1 台（Gate 互斥）。
func TestGateSingleSlotTwoRepos(t *testing.T) {
	cfg := testCfg(t)
	cfg.Repos = []config.RepoEntry{
		{Repo: "hoshinojian/nms", Profile: "go-heavy", MaxRunners: 2},
		{Repo: "hoshinojian/web", Profile: "go-heavy", MaxRunners: 2},
	}
	// 全局已有 1 台（max=2，剩 1 名额）；list 反映 create/delete
	cl := &cluster{}
	cl.seed(machine.Machine{Pool: "go-heavy", ID: "9", Name: "ci-x-team2-ci-sgp1-01", HourlyCost: 141.0 / 672.0, Tags: []string{"ciorch"}})
	b := &budget.Budget{MaxMachines: 2, DailyBudgetUSD: 100}
	gate := budget.NewGate(b, map[string]machine.Provider{"go-heavy": cl},
		map[string]int{"go-heavy": 2}, map[string]float64{"go-heavy": 141.0 / 672.0})
	gate.Now = func() time.Time { return tnow }

	providers := map[string]machine.Provider{"go-heavy": cl}
	poolOf := func(r config.RepoEntry, p config.Profile) observe.Pool {
		return observe.Pool{Name: "go-heavy", Provider: providers[r.Profile]}
	}
	e := New(cfg, &fakeGH{}, providers, poolOf, &fakeSSH{}, fakeRenderer{}, log.New(io.Discard, "", 0))
	e.Gate = gate
	// 两仓并发各跑一轮（每仓 Q=3 会想建 2 台；全局只剩 1 名额）
	o := observe.Obs{Now: tnow, Complete: true, JobsOK: true, RunnersOK: true, MachinesOK: true}
	o.Jobs = []observe.Job{{ID: 1, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)}, {ID: 2, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)}, {ID: 3, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)}}
	e.SetCollector(&fakeObs{o})
	var wg sync.WaitGroup
	for _, r := range cfg.Repos {
		wg.Add(1)
		go func(repo config.RepoEntry) {
			defer wg.Done()
			if _, _, err := e.Reconcile(context.Background(), repo, false); err != nil {
				t.Errorf("reconcile: %v", err)
			}
		}(r)
	}
	wg.Wait()
	if cl.created > 1 {
		t.Fatalf("只剩 1 名额，两仓并发只允许建 1 台，got %d", cl.created)
	}
}

// 复审修正 8：预算不足 → 不建并产生场景 F 事故（QAge≥15m）。
func TestGateBudgetDenialIncidentF(t *testing.T) {
	cfg := testCfg(t)
	// 已有机器花掉了预算：1 台 141/672×2h≈0.42，日预算 0.5 → 新机 1 小时 0.21 会超
	cl := &cluster{}
	cl.seed(machine.Machine{Pool: "go-heavy", ID: "9", Name: "ci-x-team2-ci-sgp1-01", HourlyCost: 141.0 / 672.0, CreatedAt: tnow.Add(-2 * time.Hour), Tags: []string{"ciorch"}})
	b := &budget.Budget{MaxMachines: 2, DailyBudgetUSD: 0.5}
	gate := budget.NewGate(b, map[string]machine.Provider{"go-heavy": cl},
		map[string]int{"go-heavy": 2}, map[string]float64{"go-heavy": 141.0 / 672.0})
	gate.Now = func() time.Time { return tnow }

	incidents := []decide.Action{}
	providers := map[string]machine.Provider{"go-heavy": cl}
	poolOf := func(r config.RepoEntry, p config.Profile) observe.Pool {
		return observe.Pool{Name: "go-heavy", Provider: providers[r.Profile]}
	}
	e := New(cfg, &fakeGH{}, providers, poolOf, &fakeSSH{}, fakeRenderer{}, log.New(io.Discard, "", 0))
	e.Gate = gate
	e.OnIncident = func(ctx context.Context, repo string, a decide.Action) { incidents = append(incidents, a) }
	o := observe.Obs{Now: tnow, Complete: true, JobsOK: true, RunnersOK: true, MachinesOK: true}
	o.Jobs = []observe.Job{{ID: 1, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-16 * time.Minute)}}
	e.SetCollector(&fakeObs{o})
	if _, _, err := e.Reconcile(context.Background(), nmsRepo(), false); err != nil {
		t.Fatal(err)
	}
	if len(incidents) == 0 || incidents[0].IncidentType != "F" {
		t.Fatalf("预算不足 + QAge≥15m 应开 F 事故：%v", incidents)
	}
}

// 复审修正 8：Drain 删机成功 → Gate 入账（SpentToday 反映）。
func TestDrainRecordsDeletionToBudget(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	cl := &cluster{}
	b := &budget.Budget{MaxMachines: 2, DailyBudgetUSD: 100}
	gate := budget.NewGate(b, map[string]machine.Provider{"go-heavy": cl},
		map[string]int{"go-heavy": 2}, map[string]float64{"go-heavy": 141.0 / 672.0})
	gate.Now = func() time.Time { return tnow }

	o := observe.Obs{Now: tnow, Complete: true, JobsOK: true, RunnersOK: true, MachinesOK: true}
	o.Machines = []machine.Machine{mkMachine("d1", name, 9*time.Hour)}
	o.Runners = []observe.Runner{{ID: 42, Name: name, Status: "online", Busy: false}}
	providers := map[string]machine.Provider{"go-heavy": cl}
	poolOf := func(r config.RepoEntry, p config.Profile) observe.Pool {
		return observe.Pool{Name: "go-heavy", Provider: providers[r.Profile]}
	}
	e := New(testCfg(t), &fakeGH{}, providers, poolOf, &fakeSSH{}, fakeRenderer{}, log.New(io.Discard, "", 0))
	e.Gate = gate
	e.SetCollector(&fakeObs{o})
	e.States[nmsRepo().Repo] = preloadState(nil, name)
	if _, _, err := e.Reconcile(context.Background(), nmsRepo(), false); err != nil {
		t.Fatal(err)
	}
	if len(cl.deleted) != 1 {
		t.Fatalf("硬寿命应删机（同轮去重后恰好一次）：%v", cl.deleted)
	}
	if b.SpentToday(tnow, nil) <= 0 {
		t.Fatal("删机应入账当日花费（budget.RecordDeletion 此前无人调用）")
	}
}

// cluster 模拟一个池的全局状态：list 反映 create/delete（并发安全）——
// 现实中 provider 列表会立刻见到新机器，闸门才数得准。
type cluster struct {
	mu       sync.Mutex
	machines []machine.Machine
	created  int
	deleted  []string
}

func (c *cluster) seed(m machine.Machine) { c.machines = append(c.machines, m) }

func (c *cluster) Kind() string { return "cluster" }
func (c *cluster) Namer() machine.Namer {
	return legacyNamer{account: "team2-ci", region: "sgp1"}
}

func (c *cluster) List(ctx context.Context, tag string) ([]machine.Machine, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []machine.Machine
	for _, m := range c.machines {
		for _, tg := range m.Tags {
			if tg == tag {
				out = append(out, m)
				break
			}
		}
	}
	return out, nil
}

func (c *cluster) Create(ctx context.Context, req machine.CreateRequest) (machine.Machine, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.created++
	m := machine.Machine{Pool: "go-heavy", ID: fmt.Sprintf("new-%d", c.created), Name: "ci-nms-team2-ci-sgp1-09",
		CreatedAt: tnow, HourlyCost: 141.0 / 672.0, Tags: req.Tags}
	c.machines = append(c.machines, m)
	return m, nil
}

func (c *cluster) Delete(ctx context.Context, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleted = append(c.deleted, id)
	var out []machine.Machine
	for _, m := range c.machines {
		if m.ID != id {
			out = append(out, m)
		}
	}
	c.machines = out
	return nil
}

// 顺手修：Drain 遇 RunnerID==0（注册已不在）→ 跳过注销直接删机（否则永远
// 注销失败，机器删不掉）。
func TestDrainWithoutRegistrationDeletesDirectly(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	o := observe.Obs{Now: tnow, Complete: true, JobsOK: true, RunnersOK: true, MachinesOK: true}
	o.Machines = []machine.Machine{mkMachine("d1", name, 9*time.Hour)}
	// 无任何注册（Runners 空 → decide 的 Drain 带 RunnerID=0）
	cl := &cluster{}
	providers := map[string]machine.Provider{"go-heavy": cl}
	poolOf := func(r config.RepoEntry, p config.Profile) observe.Pool {
		return observe.Pool{Name: "go-heavy", Provider: providers[r.Profile]}
	}
	e := New(testCfg(t), &fakeGH{}, providers, poolOf, &fakeSSH{}, fakeRenderer{}, log.New(io.Discard, "", 0))
	e.SetCollector(&fakeObs{o})
	e.States[nmsRepo().Repo] = preloadState(nil, name)
	if _, _, err := e.Reconcile(context.Background(), nmsRepo(), false); err != nil {
		t.Fatal(err)
	}
	if len(cl.deleted) != 1 {
		t.Fatalf("无注册时应直接删机：%v", cl.deleted)
	}
}

// 顺手修：Reconcile 带回 Q/QAge/I/P/N（§3.9 摘要行数据源）。
func TestReconcileReturnsStats(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	o := observe.Obs{Now: tnow, Complete: true, JobsOK: true, RunnersOK: true, MachinesOK: true}
	o.Jobs = []observe.Job{
		{ID: 1, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-3 * time.Minute)},
		{ID: 2, RunID: 1, Status: "in_progress", CreatedAt: tnow.Add(-2 * time.Minute), StartedAt: tnow.Add(-2 * time.Minute)},
	}
	o.Machines = []machine.Machine{mkMachine("d1", name, 10*time.Minute)}
	o.Runners = []observe.Runner{{ID: 42, Name: name, Status: "online", Busy: false}}
	e := newEngine(t, &fakeGH{}, newFakePool(), &fakeObs{o})
	e.States[nmsRepo().Repo] = preloadState(nil, name)
	_, stats, err := e.Reconcile(context.Background(), nmsRepo(), true)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Q != 1 || stats.QAge != 3*time.Minute || stats.I != 1 || stats.N != 1 {
		t.Fatalf("stats 不对: %+v", stats)
	}
}

// §6（实施计划）：两个池时建机/删机路由到正确的 provider、孤儿扫描覆盖所有池。
func TestTwoPoolsRouteToProviders(t *testing.T) {
	cfg := testCfg(t)
	cfg.Profiles["go-light"] = config.Profile{Pools: []string{"go-light"}, Labels: []string{"ci"}, RunnersPerDroplet: 1}
	cfg.Repos = []config.RepoEntry{
		{Repo: "hoshinojian/nms", Profile: "go-heavy", MaxRunners: 2},
		{Repo: "hoshinojian/web", Profile: "go-light", MaxRunners: 2},
	}
	poolHeavy, poolLight := newFakePool(), newFakePool()
	poolLight.Pool = "go-light"
	providers := map[string]machine.Provider{"go-heavy": poolHeavy, "go-light": poolLight}
	poolOf := func(r config.RepoEntry, p config.Profile) observe.Pool {
		return observe.Pool{Name: r.Profile, Provider: providers[r.Profile]}
	}

	// nms 建机 → go-heavy；web 建机 → go-light
	oNms := observe.Obs{Now: tnow, Complete: true, JobsOK: true, RunnersOK: true, MachinesOK: true}
	oNms.Jobs = []observe.Job{{ID: 1, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)}}
	oWeb := oNms
	oWeb.Jobs = []observe.Job{{ID: 9, RunID: 2, Status: "queued", CreatedAt: tnow.Add(-time.Minute)}}
	e := New(cfg, &fakeGH{}, providers, poolOf, &fakeSSH{}, fakeRenderer{}, log.New(io.Discard, "", 0))
	e.SetCollector(&routeObs{byRepo: map[string]observe.Obs{"hoshinojian/nms": oNms, "hoshinojian/web": oWeb}})
	for _, r := range cfg.Repos {
		if _, _, err := e.Reconcile(context.Background(), r, false); err != nil {
			t.Fatal(err)
		}
	}
	if len(poolHeavy.Created) != 1 || len(poolLight.Created) != 1 {
		t.Fatalf("各池应各建 1 台：heavy=%v light=%v", poolHeavy.Created, poolLight.Created)
	}

	// 删机按机器 Pool 路由：nms 的硬寿命机在 go-heavy 池
	name := "ci-nms-team2-ci-sgp1-01"
	oDrain := observe.Obs{Now: tnow, Complete: true, JobsOK: true, RunnersOK: true, MachinesOK: true}
	oDrain.Machines = []machine.Machine{mkMachine("d1", name, 9*time.Hour)}
	oDrain.Runners = []observe.Runner{{ID: 42, Name: name, Status: "online", Busy: false}}
	e.SetCollector(&fakeObs{oDrain})
	e.States["hoshinojian/nms"] = preloadState(nil, name)
	if _, _, err := e.Reconcile(context.Background(), cfg.Repos[0], false); err != nil {
		t.Fatal(err)
	}
	if len(poolHeavy.Deleted) != 1 || len(poolLight.Deleted) != 0 {
		t.Fatalf("删机应路由到所属池：heavy=%v light=%v", poolHeavy.Deleted, poolLight.Deleted)
	}

	// 孤儿扫描覆盖所有池
	poolLight.Seed(machine.Machine{Pool: "go-light", ID: "orphan-1", Name: "mystery-02", Tags: []string{"ciorch"}})
	inventory, err := e.ScanInventory(context.Background())
	orphans := inventory.Orphans
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range orphans {
		if m.ID == "orphan-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("孤儿扫描应覆盖全部池：%+v", orphans)
	}
}

// routeObs 按仓返回不同观察（两池路由测试用）。
type routeObs struct{ byRepo map[string]observe.Obs }

func (r *routeObs) Collect(ctx context.Context, re config.RepoEntry, p config.Profile) (observe.Obs, error) {
	return r.byRepo[re.Repo], nil
}

// 渲染器接入（阶段 3 收口）：建机请求的 UserData 必须是 pkg/cloudinit.Render
// 的产物（Agent 钉扎、rpd、extra_packages 全链路从 config 传入）。
func TestCreateUserDataIsCloudinitRenderOutput(t *testing.T) {
	cfg := testCfg(t)
	cfg.MachineAgent = config.MachineAgentCfg{Version: "v0.1.3", SHA256: strings.Repeat("a", 64)}
	prof := cfg.Profiles["go-heavy"]
	prof.ExtraPackages = []string{"htop"}
	cfg.Profiles["go-heavy"] = prof
	// 真实 .pub 文件带尾换行（S1 冒烟 2026-11-21：未 trim 时 Render 拒绝含
	// 换行的公钥，建机全败）。
	keyFile := filepath.Join(t.TempDir(), "key.pub")
	if err := os.WriteFile(keyFile, []byte("ssh-ed25519 AAAAtest key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.SSHPublicKeyFiles = []string{keyFile}

	o := observe.Obs{Now: tnow, Complete: true, JobsOK: true, RunnersOK: true, MachinesOK: true}
	o.Jobs = []observe.Job{{ID: 1, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)}}
	pool := newFakePool()
	providers := map[string]machine.Provider{"go-heavy": pool}
	poolOf := func(r config.RepoEntry, p config.Profile) observe.Pool {
		return observe.Pool{Name: "go-heavy", Provider: providers[r.Profile]}
	}
	e := New(cfg, &fakeGH{}, providers, poolOf, &fakeSSH{}, CloudInitRenderer{Agent: cfg.MachineAgent}, log.New(io.Discard, "", 0))
	e.SetCollector(&fakeObs{o})

	if _, _, err := e.Reconcile(context.Background(), cfg.Repos[0], false); err != nil {
		t.Fatal(err)
	}
	if len(pool.Created) != 1 {
		t.Fatalf("应建 1 台：%v", pool.Created)
	}
	got := pool.Created[0].UserData

	name := pool.Created[0].Name
	want, err := cloudinit.Render(cloudinit.Params{
		RepoURL:           "https://github.com/hoshinojian/nms",
		ServiceRepo:       "hoshinojian-nms",
		RunnerName:        name,
		Labels:            []string{"ci"},
		Token:             "REGTOKEN1234567890", // fakeGH.MintToken 的固定返回
		PublicKeys:        []string{"ssh-ed25519 AAAAtest key"},
		AgentVersion:      "v0.1.3",
		AgentSHA256:       strings.Repeat("a", 64),
		ExtraPackages:     []string{"htop"},
		RunnersPerDroplet: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Fatalf("UserData 不是 Render 产物（got %d 字节 want %d 字节）", len(got), len(want))
	}
	if !strings.Contains(string(got), "releases/download/v0.1.3/cirunner-linux-amd64") ||
		!strings.Contains(string(got), strings.Repeat("a", 64)) || !strings.Contains(string(got), "- htop") {
		t.Fatal("UserData 缺 Agent 钉扎或 extra_packages")
	}
}

// global.tuning 非法（未知键/坏值）在 Reconcile 即报错，不带病运行
// （2026-11-21 冒烟发现 tuning 此前无任何消费方）。
func TestReconcileRejectsInvalidTuning(t *testing.T) {
	e := newEngine(t, &fakeGH{}, newFakePool(), &fakeObs{observe.Obs{Now: tnow, Complete: true}})
	e.Cfg.Global.Tuning = map[string]string{"job_stuck_alert": "not-a-duration"}
	if _, _, err := e.Reconcile(context.Background(), e.Cfg.Repos[0], false); err == nil {
		t.Fatal("非法 tuning 应报错")
	}
}

// 建机路径任何失败（含渲染这类建机前置错误）原文进 RecentProviderErrors
// （诊断材料 recent_vpsctl_errors；冒烟 issue #1 盲诊根源，2026-11-21）。
func TestCreateFailureRecordedAsProviderError(t *testing.T) {
	cfg := testCfg(t)
	cfg.MachineAgent = config.MachineAgentCfg{Version: "v0.1.3", SHA256: strings.Repeat("a", 64)}
	// 公钥含引号 → Render 校验拒绝（真实失败形态）
	keyFile := filepath.Join(t.TempDir(), "key.pub")
	if err := os.WriteFile(keyFile, []byte("ssh-ed25519 AAAAtest 'key'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.SSHPublicKeyFiles = []string{keyFile}

	o := observe.Obs{Now: tnow, Complete: true, JobsOK: true, RunnersOK: true, MachinesOK: true}
	o.Jobs = []observe.Job{{ID: 1, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)}}
	e := newEngine(t, &fakeGH{}, newFakePool(), &fakeObs{o})
	e.Renderer = CloudInitRenderer{Agent: cfg.MachineAgent}

	if _, _, err := e.Reconcile(context.Background(), cfg.Repos[0], false); err != nil {
		t.Fatal(err)
	}
	pes := e.StatesSnapshot()[cfg.Repos[0].Repo].RecentProviderErrors
	if len(pes) != 1 || pes[0].Op != "create" || !strings.Contains(pes[0].Err, "渲染 cloud-init") {
		t.Fatalf("渲染失败应记为 create 错误原文：%+v", pes)
	}
}

// 同一轮的多个 create 必须取名互异：取名基于本轮观察快照，第二个 create
// 看不到第一个（2026-11-21 S1 冒烟：两台同名，GitHub 拒绝重名注册 →
// 第二台 cloud-init 失败成僵尸，且状态按名合并使场景 B 看不见它）。
func TestSameRoundCreatesGetDistinctNames(t *testing.T) {
	cfg := testCfg(t)
	cfg.MachineAgent = config.MachineAgentCfg{Version: "v0.1.3", SHA256: strings.Repeat("a", 64)}
	keyFile := filepath.Join(t.TempDir(), "key.pub")
	if err := os.WriteFile(keyFile, []byte("ssh-ed25519 AAAAtest key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.SSHPublicKeyFiles = []string{keyFile}

	o := observe.Obs{Now: tnow, Complete: true, JobsOK: true, RunnersOK: true, MachinesOK: true}
	o.Jobs = []observe.Job{
		{ID: 1, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)},
		{ID: 2, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)},
		{ID: 3, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)},
	}
	pool := newFakePool()
	providers := map[string]machine.Provider{"go-heavy": pool}
	poolOf := func(r config.RepoEntry, p config.Profile) observe.Pool {
		return observe.Pool{Name: "go-heavy", Provider: providers[r.Profile]}
	}
	e := New(cfg, &fakeGH{}, providers, poolOf, &fakeSSH{}, CloudInitRenderer{Agent: cfg.MachineAgent}, log.New(io.Discard, "", 0))
	e.SetCollector(&fakeObs{o})

	if _, _, err := e.Reconcile(context.Background(), cfg.Repos[0], false); err != nil {
		t.Fatal(err)
	}
	if len(pool.Created) != 2 {
		t.Fatalf("应建 2 台：%v", pool.Created)
	}
	if pool.Created[0].Name == pool.Created[1].Name {
		t.Fatalf("同轮两台取名相同：%q", pool.Created[0].Name)
	}
}

// 公钥文件按行读入并 trim：真实 .pub 文件带尾换行，cirunner Render 拒绝
// 含换行的键；多行 authorized_keys 风格逐行成键，空行跳过。
func TestPublicKeysFileLinesTrimmed(t *testing.T) {
	dir := t.TempDir()
	one := filepath.Join(dir, "one.pub")
	if err := os.WriteFile(one, []byte("ssh-ed25519 AAAAone one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	multi := filepath.Join(dir, "multi.pub")
	if err := os.WriteFile(multi, []byte("ssh-ed25519 AAAAtwo two\n\nssh-ed25519 AAAAthree three\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	e := &Engine{Cfg: &config.Config{SSHPublicKeyFiles: []string{one, multi, filepath.Join(dir, "missing.pub")}},
		Log: log.New(io.Discard, "", 0)}
	got := e.publicKeys()
	want := []string{"ssh-ed25519 AAAAone one", "ssh-ed25519 AAAAtwo two", "ssh-ed25519 AAAAthree three"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("publicKeys() = %q, want %q", got, want)
	}
}

// dry-run 零写保证在真渲染器下继续成立。
func TestDryRunZeroWritesWithRealRenderer(t *testing.T) {
	cfg := testCfg(t)
	cfg.MachineAgent = config.MachineAgentCfg{Version: "v0.1.3", SHA256: strings.Repeat("a", 64)}
	// 真实 .pub 文件带尾换行（S1 冒烟 2026-11-21：未 trim 时 Render 拒绝含
	// 换行的公钥，建机全败）。
	keyFile := filepath.Join(t.TempDir(), "key.pub")
	if err := os.WriteFile(keyFile, []byte("ssh-ed25519 AAAAtest key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.SSHPublicKeyFiles = []string{keyFile}

	o := observe.Obs{Now: tnow, Complete: true, JobsOK: true, RunnersOK: true, MachinesOK: true}
	o.Jobs = []observe.Job{{ID: 1, RunID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)}}
	pool := newFakePool()
	providers := map[string]machine.Provider{"go-heavy": pool}
	poolOf := func(r config.RepoEntry, p config.Profile) observe.Pool {
		return observe.Pool{Name: "go-heavy", Provider: providers[r.Profile]}
	}
	e := New(cfg, &fakeGH{}, providers, poolOf, &fakeSSH{}, CloudInitRenderer{Agent: cfg.MachineAgent}, log.New(io.Discard, "", 0))
	e.SetCollector(&fakeObs{o})
	if _, _, err := e.Reconcile(context.Background(), cfg.Repos[0], true); err != nil {
		t.Fatal(err)
	}
	if len(pool.Created) != 0 {
		t.Fatalf("dry-run 必须零建机：%v", pool.Created)
	}
}

func TestDrainRequiresAllRegistrations(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	for _, mode := range []string{"busy", "remove", "list", "job"} {
		for _, incident := range []bool{true, false} {
			o := observe.Obs{Now: tnow, Complete: true, Machines: []machine.Machine{mkMachine("x", name, 9*time.Hour)}}
			o.Runners = []observe.Runner{{ID: 3, Name: name, Status: "online"}}
			gh := &fakeGH{listRunners: []githubapp.Runner{{ID: 1, Name: name + "-a"}, {ID: 2, Name: name + "-b", Busy: mode == "busy"}}}
			switch mode {
			case "remove":
				gh.removeErr = map[int64]error{2: fmt.Errorf("422")}
			case "list":
				gh.listErr = fmt.Errorf("503")
			case "job":
				o.Jobs = []observe.Job{{Status: "in_progress", RunnerName: name + "-b"}}
			}
			pool := newFakePool()
			e := newEngine(t, gh, pool, &fakeObs{o})
			if incident {
				e.noteObs(nmsRepo().Repo, o)
				if err := e.DrainMachine(t.Context(), nmsRepo().Repo, name); err == nil {
					t.Errorf("%s: 应拒绝回收", mode)
				}
			} else {
				if _, _, err := e.Reconcile(t.Context(), nmsRepo(), false); err != nil {
					t.Fatal(err)
				}
			}
			if len(pool.Deleted) > 0 || mode != "remove" && len(gh.removed) > 0 {
				t.Errorf("%s incident=%v: deleted=%v removed=%v", mode, incident, pool.Deleted, gh.removed)
			}
		}
	}
}

func TestReplaceMachineFailureKeepsOld(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	for _, mode := range []string{"list", "create", "budget", "paused", "missing", "stale", "incomplete", "ambiguous"} {
		pool := newFakePool()
		m := mkMachine("x", name, time.Hour)
		pool.Seed(m)
		e := newEngine(t, &fakeGH{}, pool, nil)
		e.Gate = budget.NewGate(&budget.Budget{MaxMachines: 2, DailyBudgetUSD: 5}, e.Providers, map[string]int{m.Pool: 2}, nil)
		e.Gate.Now = func() time.Time { return tnow }
		e.noteObs(nmsRepo().Repo, observe.Obs{Now: tnow, Complete: true, Machines: []machine.Machine{m}})
		target := name
		switch mode {
		case "list":
			pool.FailNextList()
		case "create":
			pool.CreateErr = fmt.Errorf("503")
		case "budget":
			e.Gate.B.DailyBudgetUSD = 0.1
		case "paused":
			e.PauseRepo(nmsRepo().Repo, time.Hour)
		case "missing":
			target = "missing"
		case "incomplete":
			e.noteObs(nmsRepo().Repo, observe.Obs{Now: tnow, Machines: []machine.Machine{m}})
		case "ambiguous":
			pool.Seed(mkMachine("duplicate", name, time.Hour))
		case "stale":
			e.Gate.PoolCaps[m.Pool] = 1
			m.ID = "gone"
			e.noteObs(nmsRepo().Repo, observe.Obs{Now: tnow, Complete: true, Machines: []machine.Machine{m}})
		}
		if err := e.ReplaceMachine(t.Context(), nmsRepo().Repo, target); err == nil || len(pool.Deleted) > 0 || len(pool.Created) > 0 {
			t.Errorf("%s: err=%v events=%v", mode, err, pool.Events)
		}
	}
}

func TestCreateTuningAndSuccessReset(t *testing.T) {
	for _, gated := range []bool{false, true} {
		o := observe.Obs{Now: tnow, Complete: true, Jobs: []observe.Job{{Status: "queued", CreatedAt: tnow}}}
		pool := newFakePool()
		pool.CreateErr = fmt.Errorf("503")
		e := newEngine(t, &fakeGH{}, pool, &fakeObs{o})
		e.Cfg.Global.Tuning = map[string]string{"create_backoff_max": "20s"}
		e.Now = func() time.Time { return o.Now }
		if gated {
			e.Gate = budget.NewGate(&budget.Budget{MaxMachines: 2, DailyBudgetUSD: 5}, e.Providers, map[string]int{"go-heavy": 2}, map[string]float64{"go-heavy": 0.1})
		}
		repo := nmsRepo()
		if _, _, err := e.Reconcile(t.Context(), repo, false); err != nil {
			t.Fatal(err)
		}
		if st := e.States[repo.Repo]; st.CreateFailStreak != 1 || !st.CreateBackoffUntil.Equal(tnow.Add(20*time.Second)) {
			t.Errorf("gated=%v backoff=%v", gated, st.CreateBackoffUntil)
		}
		o.Now = tnow.Add(time.Minute * 2)
		e.SetCollector(&fakeObs{o})
		pool.CreateErr = nil
		if _, _, err := e.Reconcile(t.Context(), repo, false); err != nil {
			t.Fatal(err)
		}
		if st := e.States[repo.Repo]; len(pool.Created) != 1 || st.CreateFailStreak != 0 || !st.CreateBackoffUntil.IsZero() {
			t.Errorf("gated=%v 成功后应清零: %+v", gated, st)
		}
	}
}

func TestRunnerSupplyWithRealPoolPattern(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	o := observe.Obs{Now: tnow, Complete: true, Machines: []machine.Machine{mkMachine("1", name, time.Minute)}}
	pool := newFakePool()
	e := newEngine(t, &fakeGH{}, pool, &fakeObs{o})
	profile := e.Cfg.Profiles["go-heavy"]
	profile.RunnersPerDroplet = 2
	e.Cfg.Profiles["go-heavy"] = profile
	if _, stats, err := e.Reconcile(t.Context(), nmsRepo(), true); err != nil || stats.P != 2 {
		t.Fatalf("默认冷启期双实例应计两份在途: %+v %v", stats, err)
	}
	o.Runners = []observe.Runner{{Name: name + "-a", Status: "online"}, {Name: name + "-b", Status: "online"}}
	o.Machines[0].CreatedAt = tnow.Add(-10 * time.Minute)
	e.SetCollector(&fakeObs{o})
	if acts, stats, err := e.Reconcile(t.Context(), nmsRepo(), true); err != nil || len(acts) != 0 || stats.P != 0 || stats.I != 2 {
		t.Fatalf("双实例注册不应判冷启失败: %+v %+v %v", acts, stats, err)
	}
	o.Jobs = []observe.Job{{ID: 1, Status: "in_progress", RunnerName: name + "-a"}, {ID: 2, Status: "queued", CreatedAt: tnow}}
	e.SetCollector(&fakeObs{o})
	if acts, stats, err := e.Reconcile(t.Context(), nmsRepo(), true); err != nil || stats.I != 1 || len(acts) != 0 {
		t.Fatalf("双实例只有未接单的 -b 空闲: %+v %+v %v", acts, stats, err)
	}

}

func TestSnapshotIsolatesNestedState(t *testing.T) {
	e := newEngine(t, &fakeGH{}, newFakePool(), nil)
	st := decide.RepoState{RecordedRuns: map[int64]time.Time{1: tnow}, RecentProviderErrors: []decide.ProviderError{{Err: "original"}}}
	e.States["repo"] = st
	copy := e.StatesSnapshot()["repo"]
	delete(copy.RecordedRuns, 1)
	copy.RecentProviderErrors[0].Err = "changed"
	if len(st.RecordedRuns) != 1 || st.RecentProviderErrors[0].Err != "original" {
		t.Fatal("读取快照污染了决策状态")
	}
}

type deadlineSSH struct{ timeout time.Duration }

func (s *deadlineSSH) Act(ctx context.Context, ip, action string) ([]byte, error) {
	if deadline, ok := ctx.Deadline(); ok {
		s.timeout = time.Until(deadline)
	}
	return nil, nil
}

func TestSSHActionHasDeadline(t *testing.T) {
	e := newEngine(t, &fakeGH{}, newFakePool(), nil)
	ssh := &deadlineSSH{}
	e.SSH = ssh
	e.noteObs("repo", observe.Obs{Machines: []machine.Machine{mkMachine("1", "name", time.Minute)}})
	if err := e.RestartRunner(t.Context(), "repo", "name"); err != nil || ssh.timeout <= 0 || ssh.timeout > time.Minute {
		t.Fatalf("SSH 操作超时 %v: %v", ssh.timeout, err)
	}
}

func TestReplaceMachineWithCapacity(t *testing.T) {
	for _, mode := range []string{"success", "busy", "inflight"} {
		t.Run(mode, func(t *testing.T) {
			name := "ci-nms-team2-ci-sgp1-01"
			m := mkMachine("old", name, time.Hour)
			pool := newFakePool()
			pool.Seed(m)
			gh := &fakeGH{listRunners: []githubapp.Runner{{ID: 7, Name: name, Busy: mode == "busy"}}}
			e := newEngine(t, gh, pool, nil)
			e.Gate = budget.NewGate(&budget.Budget{MaxMachines: 4, DailyBudgetUSD: 5}, e.Providers, map[string]int{m.Pool: 4}, nil)
			e.Gate.Now = func() time.Time { return tnow }
			e.noteObs(nmsRepo().Repo, observe.Obs{Now: tnow, Complete: true, Machines: []machine.Machine{m}})
			next := "ci-nms-team2-ci-sgp1-02"
			if mode == "inflight" {
				// 观察之后，同仓已有一台对云端可见，另一台尚在途。
				pool.Seed(mkMachine("live", next, time.Minute))
				r, err := e.Gate.Reserve(t.Context(), m.Pool)
				if err != nil {
					t.Fatal(err)
				}
				e.Gate.Commit(r, "ci-nms-team2-ci-sgp1-03")
				next = "ci-nms-team2-ci-sgp1-04"
			}
			err := e.ReplaceMachine(t.Context(), nmsRepo().Repo, name)
			if mode == "busy" {
				if err == nil || len(pool.Deleted) != 0 || len(gh.removed) != 0 {
					t.Fatalf("忙碌旧机应保留并报告未完成: %v %v", err, pool.Events)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(pool.Events, []string{"create:" + next, "delete:old"}) || !reflect.DeepEqual(gh.removed, []int64{7}) {
				t.Fatalf("应先建再注销回收旧机: err=%v events=%v removed=%v", err, pool.Events, gh.removed)
			}
		})
	}
}

func TestOrphanScanPreservesSuccessfulPools(t *testing.T) {
	p := newFakePool()
	p.Seed(machine.Machine{ID: "x", Name: "unknown", Tags: []string{"ciorch"}})
	fail := machinetest.NewFake("a-failed")
	fail.FailNextList()
	e := newEngine(t, &fakeGH{}, p, nil)
	e.Providers["a-failed"] = fail
	inventory, err := e.ScanInventory(t.Context())
	got := inventory.Orphans
	if err == nil || len(got) != 1 || got[0].ID != "x" {
		t.Errorf("部分失败须同时返回错误与可确认的孤儿: %+v %v", got, err)
	}
}

// 模拟计划到执行之间的任务派发和机器变化。
func TestForceDeleteRefreshesEvidence(t *testing.T) {
	const name = "ci-nms-team2-ci-sgp1-01"
	for _, mode := range []string{"offline", "in-progress", "recovered", "incomplete", "changed-id", "changed-pool", "stuck", "new-job"} {
		t.Run(mode, func(t *testing.T) {
			old := observe.Obs{Now: tnow, Complete: true, Machines: []machine.Machine{mkMachine("d1", name, 2*time.Hour)}}
			a := decide.Action{Kind: decide.ActForceDelete, Scenario: "C", DropletID: "d1", DropletName: name, RunnerID: 1}
			fresh := old
			fresh.Machines = append([]machine.Machine(nil), old.Machines...)
			switch mode {
			case "in-progress":
				fresh.Jobs = []observe.Job{{ID: 1, Status: "in_progress", RunnerName: name, StartedAt: tnow}}
			case "recovered":
				fresh.Runners = []observe.Runner{{ID: 1, Name: name, Status: "online"}}
			case "incomplete":
				fresh.Complete = false
			case "changed-id":
				fresh.Machines[0].ID = "d2"
			case "changed-pool":
				fresh.Machines[0].Pool = "other"
			case "stuck", "new-job":
				a.Scenario = "D"
				fresh.Runners = []observe.Runner{{ID: 1, Name: name, Status: "online", Busy: true}}
				fresh.Jobs = []observe.Job{{ID: 1, RunnerName: name, Status: "in_progress", StartedAt: tnow.Add(-91 * time.Minute)}}
				if mode == "new-job" {
					fresh.Jobs[0].StartedAt = tnow
				}
			}
			gh, pool := &fakeGH{}, newFakePool()
			e := newEngine(t, gh, pool, &fakeObs{fresh})
			e.execute(t.Context(), nmsRepo(), old, []decide.Action{a}, decide.Params{}, 0)
			want := mode == "offline" || mode == "stuck"
			if (len(pool.Deleted) > 0) != want || (len(gh.removed) > 0) != want {
				t.Fatalf("应删机=%v，实际删除 %v，注销 %v", want, pool.Deleted, gh.removed)
			}
		})
	}
}
