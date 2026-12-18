// Package engine 把 observe → decide → budget → 执行粘起来（§3.8/§3.9）。
// 动作互相隔离：一个失败只记日志并回填状态（退避/事故证据），不影响同轮
// 其他动作；执行顺序 RemoveReg/Drain/ForceDelete → Create → SSHAct → Incident
// （decide 已按此序输出，engine 按序执行）。
// 机器来源经 machine.Provider（实施计划 §3.5）：建机/删机/孤儿扫描按机器的
// Pool 路由到对应池；SSH 用 Machine.Addr；命名由池的 Namer 决定。
package engine

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/hoshinojian/ciorch/internal/budget"
	"github.com/hoshinojian/ciorch/internal/config"
	"github.com/hoshinojian/ciorch/internal/decide"
	"github.com/hoshinojian/ciorch/internal/githubapp"
	"github.com/hoshinojian/ciorch/internal/machine"
	"github.com/hoshinojian/ciorch/internal/observe"
)

// PublicTag 是编排器所辖机器的公共归属标记（§3.5）；编排器自身用
// ciorch-host（不匹配公共标记，不计入全局配额）。
const PublicTag = "ciorch"

// GHFace 是 engine 需要的 GitHub 侧写能力（*githubapp.Client 直接实现）。
type GHFace interface {
	MintToken(ctx context.Context, repo string) (string, error)
	RemoveRunner(ctx context.Context, repo string, runnerID int64) error
	ListRunners(ctx context.Context, repo string) ([]githubapp.Runner, error)
	RerunFailedJobs(ctx context.Context, repo string, runID int64) error
}

// PoolOf 返回某仓所用池的 Provider（cmd 装配；profile→池的解析属装配层）。
// 与 observe.PoolOf 同型（别名），装配层一份解析两处共用。
type PoolOf = observe.PoolOf

// SSHFace 经系统 ssh 子进程调机器上的 cirunner act（§3.8）。
type SSHFace interface {
	Act(ctx context.Context, ip, action string) ([]byte, error)
}

// CloudRenderer 渲染 cloud-init（真实现来自 cirunner 仓 pkg/cloudinit，阶段 3
// 机器侧重写后接入；此前 dry-run/测试用 fake）。
type CloudRenderer interface {
	Render(o RenderParams) ([]byte, error)
}

// RenderParams 是渲染入参的 engine 视图（Agent/实例字段来自 config 的
// machine_agent 与 profile，渲染器接入时补齐）。
type RenderParams struct {
	RepoURL, ServiceRepo, RunnerName string
	Labels                           []string
	Token                            string
	PublicKeys                       []string
	AgentVersion                     string
	AgentSHA256                      string
	RunnersPerDroplet                int
	ExtraPackages                    []string
}

// Engine 是执行面。
type Engine struct {
	Cfg      *config.Config
	GH       GHFace
	SSH      SSHFace
	Renderer CloudRenderer
	Log      *log.Logger

	// Providers 是全部池（池名 → Provider）：删机按机器 Pool 路由、
	// 孤儿扫描覆盖所有池、Gate 全局计数按池聚合。
	Providers map[string]machine.Provider
	// PoolOf 返回仓所用池（建机/命名/观察）。必须注入。
	PoolOf PoolOf

	// Collector 由 daemon 注入（plan/status 直接观察也走它）；接口化便于测试。
	Collector Observer

	// States 是各仓决策记忆（daemon 持有并持久化）。并发安全：每仓一个
	// goroutine 并发 Reconcile（复审修正 7），读写与快照全部在 mu 内。
	States map[string]decide.RepoState
	// OnIncident 是事故回调（阶段 5 接 incident 模块；nil = 仅记日志）。
	OnIncident func(ctx context.Context, repo string, a decide.Action)
	// OnRemedy 是"固定逻辑补救已执行"回调（A/B/C/D 的 SSHAct/强删动作；
	// incident 模块据此记 incidents.jsonl，§3.10.1）。
	OnRemedy func(ctx context.Context, repo, scenario, subject, detail string)
	// Gate 是全局建机闸门（配额+预算互斥判定，复审修正 8；nil = 不设限，
	// 仅测试用——daemon 必须注入）。
	Gate *budget.Gate
	// Now 可注入时钟（pause/池覆写判定用；默认 time.Now）。
	Now func() time.Time

	mu           sync.Mutex
	lastObs      map[string]observe.Obs       // 仓 → 最近一轮观察（事故动作/证据用）
	poolOverride map[string]poolOverrideEntry // switch_pool 动作（临时改池）
}

// New 构造。
func New(cfg *config.Config, gh GHFace, providers map[string]machine.Provider, poolOf PoolOf, ssh SSHFace, r CloudRenderer, lg *log.Logger) *Engine {
	if lg == nil {
		lg = log.New(io.Discard, "", 0)
	}
	return &Engine{
		Cfg: cfg, GH: gh, Providers: providers, PoolOf: poolOf, SSH: ssh, Renderer: r, Log: lg,
		States:       map[string]decide.RepoState{},
		lastObs:      map[string]observe.Obs{},
		poolOverride: map[string]poolOverrideEntry{},
	}
}

// Observer 是一轮观察能力（observe.Collector 实现，测试可 fake）。
type Observer interface {
	Collect(ctx context.Context, r config.RepoEntry, p config.Profile) (observe.Obs, error)
}

// SetGate 在启动前装配预算闸门。仓状态恢复后，未确认的请求自动计入全局预算。
func (e *Engine) SetGate(g *budget.Gate) {
	e.Gate = g
	g.Unconfirmed = func() []machine.PendingCreate {
		e.mu.Lock()
		defer e.mu.Unlock()
		var holds []machine.PendingCreate
		for _, st := range e.States {
			if h := st.PendingCreate; h.Name != "" {
				holds = append(holds, h)
			}
		}
		return holds
	}
}

// SetCollector 注入观察器。
func (e *Engine) SetCollector(c Observer) { e.Collector = c }

// RoundStats 是一轮的量化摘要（§3.9 摘要行与 daemon 轮询切换的数据源）。
type RoundStats = decide.RoundStats

// Reconcile 对一个仓走一轮：observe → decide → 执行。
// dryRun = 只观察决策写日志不执行。建机配额/预算经 Gate 互斥判定（复审修正 8）。
func (e *Engine) Reconcile(ctx context.Context, repo config.RepoEntry, dryRun bool) ([]decide.Action, RoundStats, error) {
	if e.Collector == nil {
		return nil, RoundStats{}, fmt.Errorf("collector 未注入")
	}
	p := e.Cfg.ProfileOf(repo)
	pool := e.poolFor(repo, p)
	if pool.Provider == nil {
		return nil, RoundStats{}, fmt.Errorf("仓 %s 的池未装配（PoolOf 未注入或池缺失）", repo.Repo)
	}
	obs, err := e.Collector.Collect(ctx, repo, p)
	if err != nil {
		e.Log.Printf("[%s] 观察不完整: %v", repo.Repo, err)
	}
	e.noteObs(repo.Repo, obs)
	params := decide.Params{
		MaxRunners:        repo.MaxRunners,
		RunnersPerDroplet: p.RunnersPerDroplet,
		// 命名空间由池的 Namer 给出（vpsctl：{prefix}-{account}-{region}-NN）
		OwnedRunnerRe: regexp.MustCompile(pool.Provider.Namer().Pattern(repo.NamePrefix())),
	}
	// global.tuning 覆盖决策阈值（§3.6.6）；非法配置启动首轮即报错
	if err := params.ApplyTuning(e.Cfg.Global.Tuning); err != nil {
		return nil, RoundStats{}, fmt.Errorf("仓 %s: %w", repo.Repo, err)
	}
	e.mu.Lock()
	acts, st, stats := decide.DecideWithStats(params, e.States[repo.Repo], obs)
	e.States[repo.Repo] = st
	e.mu.Unlock()

	if dryRun {
		for _, a := range acts {
			e.Log.Printf("[%s] dry-run %s: %s", repo.Repo, a.Kind, a.Reason)
			// shadow 也观察事故（incident.Manager.DryRun 只记日志/jsonl，无副作用）
			if a.Kind == decide.ActIncident {
				e.fireIncident(ctx, repo, a)
			}
		}
		return acts, stats, nil
	}
	e.execute(ctx, repo, obs, acts, params, stats.QAge)
	return acts, stats, nil
}

// RepoSnapshot 只复制所查仓的决策记忆，避免每仓每轮重复复制全局状态。
func (e *Engine) RepoSnapshot(repo string) decide.RepoState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.States[repo].Clone()
}

// StatesSnapshot 返回决策记忆的深拷贝（持久化/查询用，锁内拷贝——复审修正 7）。
func (e *Engine) StatesSnapshot() map[string]decide.RepoState {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]decide.RepoState, len(e.States))
	for k, v := range e.States {
		out[k] = v.Clone()
	}
	return out
}

// execute 按序执行动作；动作隔离（§3.8）：失败记日志/回填，不中断。
// createdInRound 累积本轮已建机名：取名基于本轮观察快照，同轮后续 create
// 必须看到先前 create 的名字，否则同名（GitHub 拒绝重名注册 → 僵尸机）。
func (e *Engine) execute(ctx context.Context, repo config.RepoEntry, obs observe.Obs, acts []decide.Action, params decide.Params, queueAge time.Duration) {
	createBlocked := false
	var createdInRound []string
	for _, a := range acts {
		switch a.Kind {
		case decide.ActCreate:
			if createBlocked || e.paused(repo.Repo) {
				continue
			}
			pool := e.poolFor(repo, e.Cfg.ProfileOf(repo))
			var res *budget.Reservation
			if e.Gate != nil {
				var err error
				res, err = e.Gate.Reserve(ctx, pool.Name)
				if err != nil {
					createBlocked = true
					e.Log.Printf("[%s] 跳过建机（场景 F）：%v", repo.Repo, err)
					if queueAge >= 15*time.Minute {
						e.fireIncident(ctx, repo, decide.Action{Kind: decide.ActIncident, IncidentType: "F", Reason: "配额/预算不足且排队超 15 分钟：" + err.Error()})
					}
					continue
				}
			}
			created, err := e.createReserved(ctx, repo, obs, createdInRound, pool, res)
			if errors.Is(err, machine.ErrCreateUnknown) {
				createBlocked = true
				continue
			}
			e.mu.Lock()
			st := e.States[repo.Repo]
			inc, fire := decide.RecordCreateResult(params, &st, e.now(), err)
			e.States[repo.Repo] = st
			e.mu.Unlock()
			if err != nil {
				createBlocked = true // 本轮后续建机也遵守退避，不影响其他类型动作。
				e.Log.Printf("[%s] 建机失败: %v", repo.Repo, err)
				if fire {
					e.fireIncident(ctx, repo, inc)
				}
				continue
			}
			createdInRound = append(createdInRound, created)
		case decide.ActDrain:
			_, target := findMachineByID(obs, a.DropletID)
			if err := e.verifyDeleteTarget(ctx, repo, target); err != nil {
				e.Log.Printf("[%s] 取消回收: %v", repo.Repo, err)
				continue
			}
			if err := e.unregister(ctx, repo.Repo, obs, a.DropletName, a.RunnerID); err != nil {
				e.Log.Printf("[%s] Drain 注销失败，保留机器下轮重判: %v", repo.Repo, err)
				continue
			}
			if err := e.deleteMachine(ctx, obs, a.DropletID); err != nil {
				e.Log.Printf("[%s] Drain 删机失败: %v", repo.Repo, err)
				e.noteProviderError(repo.Repo, "delete", err)
				continue
			}
			e.recordDeletion(obs, a.DropletID)
			e.noteRemedy(ctx, repo, a)
			e.Log.Printf("[%s] 已回收 %s（%s）", repo.Repo, a.DropletName, a.Reason)
		case decide.ActForceDelete:
			pool, target := findMachineByID(obs, a.DropletID)
			if err := e.verifyDeleteTarget(ctx, repo, target); err != nil {
				e.Log.Printf("[%s] 取消强删: %v", repo.Repo, err)
				continue
			}
			// 强删跳过注销的忙碌检查，执行前重新观察，防止计划后已恢复或接单。
			fresh, err := e.Collector.Collect(ctx, repo, e.Cfg.ProfileOf(repo))
			_, current := findMachineByID(fresh, a.DropletID)
			if err != nil || !sameMachine(target, current) || !decide.ConfirmForceDelete(params, a, pool, fresh) {
				e.Log.Printf("[%s] 强删复核未通过，保留机器 %s，等待下轮重判", repo.Repo, a.DropletName)
				continue
			}
			if err := e.deleteMachine(ctx, obs, a.DropletID); err != nil {
				e.Log.Printf("[%s] 强删失败: %v", repo.Repo, err)
				e.noteProviderError(repo.Repo, "delete", err)
				continue
			}
			e.recordDeletion(obs, a.DropletID)
			if a.RunnerID != 0 {
				_ = e.GH.RemoveRunner(ctx, repo.Repo, a.RunnerID)
			} else if a.RunnerName != "" {
				if err := e.unregister(ctx, repo.Repo, observe.Obs{}, a.RunnerName, 0); err != nil {
					e.Log.Printf("[%s] 强删后清理注册失败: %v", repo.Repo, err)
				}
			}
			e.noteRemedy(ctx, repo, a)
			e.Log.Printf("[%s] 已强删 %s（%s）", repo.Repo, a.DropletName, a.Reason)
		case decide.ActRemoveReg:
			if err := e.GH.RemoveRunner(ctx, repo.Repo, a.RunnerID); err != nil {
				e.Log.Printf("[%s] 清注册失败: %v", repo.Repo, err)
			}
		case decide.ActSSHAct:
			addr := machineAddr(obs, a.DropletName)
			if addr == "" {
				e.Log.Printf("[%s] SSHAct 跳过：%s 无地址（观察里查不到）", repo.Repo, a.DropletName)
				continue
			}
			if err := e.sshAct(ctx, addr, a.SSHAct); err != nil {
				e.Log.Printf("[%s] SSHAct %s 失败: %v", repo.Repo, a.SSHAct, err)
			} else {
				e.noteRemedy(ctx, repo, a)
			}
		case decide.ActIncident:
			e.fireIncident(ctx, repo, a)
		}
	}
}

func sameMachine(target, current machine.Machine) bool {
	return current.Pool == target.Pool && current.PhysicalID() == target.PhysicalID() &&
		current.Name == target.Name && current.CreatedAt.Equal(target.CreatedAt) && !current.OutsidePool
}

// verifyDeleteTarget 在注销或强删前排除跨池冲突。同账号同规格的旧机可能被多个池
// 同时认领，单仓观察无法发现。独立池和单池无需额外列机。
func (e *Engine) verifyDeleteTarget(ctx context.Context, repo config.RepoEntry, target machine.Machine) error {
	if target.ID == "" || target.Name == "" || target.OutsidePool || e.Providers[target.Pool] == nil {
		return fmt.Errorf("无法确认机器 %s 的所属池", target.Name)
	}
	if len(e.Providers) == 1 || target.Scope == "" {
		return nil
	}
	live, err := machine.ListInventory(ctx, e.Providers, PublicTag)
	if err != nil {
		return fmt.Errorf("复核机器 %s 的全局清单: %w", target.Name, err)
	}
	owner, err := observedTarget(observe.Obs{Complete: true, Machines: live}, target.Name)
	if err != nil {
		return err
	}
	if !sameMachine(target, owner) {
		return fmt.Errorf("机器 %s 与全局清单中的实例不符", target.Name)
	}
	tag := repo.Tag()
	found := false
	for _, t := range owner.Tags {
		if strings.HasPrefix(t, "ciorch-r-") {
			if t != tag {
				return fmt.Errorf("机器 %s 带有其他仓标记", target.Name)
			}
			found = true
		}
	}
	if !found {
		return fmt.Errorf("机器 %s 缺少本仓标记", target.Name)
	}
	return nil
}

// deleteMachine 按机器的 Pool 路由到对应池删机。
func (e *Engine) deleteMachine(ctx context.Context, obs observe.Obs, id string) error {
	pool, m := findMachineByID(obs, id)
	if pool == "" || e.Providers[pool] == nil {
		return fmt.Errorf("机器 %s 不在本轮观察里，无法路由到池", id)
	}
	return e.Providers[pool].Delete(ctx, m.ID)
}

// noteProviderError 把建机/删机失败原文记入该仓状态（RecentProviderErrors，
// 诊断材料 recent_vpsctl_errors 的来源；≤10 条，§3.10.3）。
func (e *Engine) noteProviderError(repo, op string, err error) {
	e.mu.Lock()
	st := e.States[repo]
	decide.RecordProviderError(&st, e.now(), op, err)
	e.States[repo] = st
	e.mu.Unlock()
}

// noteRemedy 固定逻辑补救已执行（A/B/C/D 场景动作）→ OnRemedy 回调
// （incident 模块记 incidents.jsonl；§3.10.1）。
func (e *Engine) noteRemedy(ctx context.Context, repo config.RepoEntry, a decide.Action) {
	if e.OnRemedy == nil || a.Scenario == "" {
		return
	}
	subject := a.DropletName
	if subject == "" {
		subject = a.RunnerName
	}
	e.OnRemedy(ctx, repo.Repo, a.Scenario, subject, a.Reason)
}

// unregister 先核对所有实例再逐个注销。任一查询或注销失败，Drain 必须保留机器。
// 观察中有在跑的 job 时，即使 GitHub 的 busy 尚未更新，也不动注册。
func (e *Engine) unregister(ctx context.Context, repo string, obs observe.Obs, name string, knownID int64) error {
	if name == "" {
		return fmt.Errorf("缺机器名")
	}
	matches := func(n string) bool { return n == name || n == name+"-a" || n == name+"-b" }
	for _, j := range obs.Jobs {
		if j.Status == "in_progress" && matches(j.RunnerName) {
			return fmt.Errorf("%s 正在运行 job %d", j.RunnerName, j.ID)
		}
	}
	for _, r := range obs.Runners {
		if matches(r.Name) && r.Busy {
			return fmt.Errorf("%s 忙碌", r.Name)
		}
	}
	runners, err := e.GH.ListRunners(ctx, repo)
	if err != nil {
		return fmt.Errorf("列 runner: %w", err)
	}
	var ids []int64
	if knownID != 0 {
		ids = append(ids, knownID)
	}
	for _, r := range runners {
		if !matches(r.Name) {
			continue
		}
		if r.Busy {
			return fmt.Errorf("%s 忙碌", r.Name)
		}
		if r.ID != knownID {
			ids = append(ids, r.ID)
		}
	}
	for _, id := range ids {
		if err := e.GH.RemoveRunner(ctx, repo, id); err != nil {
			return fmt.Errorf("注销 runner %d: %w", id, err)
		}
	}
	return nil
}

func (e *Engine) sshAct(ctx context.Context, addr, action string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_, err := e.SSH.Act(ctx, addr, action)
	return err
}

// createReserved 保证普通扩容与事故替换在建机完成后都结算本次预留。
func (e *Engine) createReserved(ctx context.Context, repo config.RepoEntry, obs observe.Obs, extra []string, pool observe.Pool, res *budget.Reservation) (string, error) {
	if res != nil {
		extra = append(extra, res.ExistingNames...)
	}
	attempt := "ciorch-req-" + strings.ToLower(rand.Text())
	since := e.now()
	name, err := e.create(ctx, repo, obs, extra, pool.Provider, attempt)
	if errors.Is(err, machine.ErrCreateUnknown) {
		h := machine.PendingCreate{Pool: pool.Name, Name: name, Key: attempt, Since: since}
		if res != nil {
			h.HourlyCost = res.HourlyCost()
		}
		// 先把短期预留转入仓状态，再释放原预留，避免另一仓在空窗内抢到名额。
		e.mu.Lock()
		st := e.States[repo.Repo]
		st.PendingCreate = h
		e.States[repo.Repo] = st
		e.mu.Unlock()
		if res != nil {
			e.Gate.Abort(res)
		}
		e.fireIncident(ctx, repo, decide.PendingCreateIncident(h))
		return name, err
	}
	if res != nil {
		if err != nil {
			e.Gate.Abort(res)
		} else {
			e.Gate.Commit(res, name)
		}
	}
	return name, err
}

func (e *Engine) fireIncident(ctx context.Context, repo config.RepoEntry, a decide.Action) {
	e.Log.Printf("[%s] 事故 %s/%s: %s", repo.Repo, a.IncidentType, a.IncidentKey, a.Reason)
	if e.OnIncident != nil {
		e.OnIncident(ctx, repo.Repo, a)
	}
}

// create：铸 token → 渲染 cloud-init → 池 Provider 建机（名字由池的 Namer
// 取、cloud-init 落盘/清理由 Provider 负责）。extra 是本轮已建的机名——
// 取名基于本轮观察快照，不并入会与同轮先建的机同名（GitHub 拒绝重名注册）。
// 返回机器名（Gate 占坑沉淀用）。任何失败（含渲染等建机前置错误）原文进
// RecentProviderErrors（诊断材料 recent_vpsctl_errors，§3.10.3）。
func (e *Engine) create(ctx context.Context, repo config.RepoEntry, obs observe.Obs, extra []string, prov machine.Provider, attempt string) (name string, err error) {
	defer func() {
		if err != nil {
			e.noteProviderError(repo.Repo, "create", err)
		}
	}()
	p := e.Cfg.ProfileOf(repo)

	names := machineNames(obs.Machines)
	names = append(names, extra...)
	name = prov.Namer().Next(repo.NamePrefix(), names)
	ctxTO, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	token, err := e.GH.MintToken(ctxTO, repo.Repo)
	if err != nil {
		return "", fmt.Errorf("铸 registration token: %w", err)
	}
	ci, err := e.Renderer.Render(RenderParams{
		RepoURL:           "https://github.com/" + repo.Repo,
		ServiceRepo:       serviceRepo(repo.Repo),
		RunnerName:        name,
		Labels:            p.Labels,
		Token:             token,
		PublicKeys:        e.publicKeys(),
		AgentVersion:      e.Cfg.MachineAgent.Version,
		AgentSHA256:       e.Cfg.MachineAgent.SHA256,
		RunnersPerDroplet: p.RunnersPerDroplet,
		ExtraPackages:     p.ExtraPackages,
	})
	if err != nil {
		return "", fmt.Errorf("渲染 cloud-init: %w", err)
	}
	m, err := prov.Create(ctxTO, machine.CreateRequest{
		Name:     name,
		Tags:     []string{PublicTag, repo.Tag(), attempt},
		UserData: ci,
	})
	if err != nil {
		return name, err // user-data 留存由 Provider 负责（失败保留供诊断）
	}
	e.Log.Printf("[%s] 已建机 %s (id=%s, addr=%q)", repo.Repo, m.Name, m.ID, m.Addr)
	return m.Name, nil
}

// publicKeys 逐文件按行读入公钥并 trim：真实 .pub 文件带尾换行，cirunner
// Render 拒绝含换行的键（2026-11-21 S1 冒烟建机全败于此）；多行
// authorized_keys 风格逐行成键，空行跳过。
func (e *Engine) publicKeys() []string {
	var keys []string
	for _, f := range e.Cfg.SSHPublicKeyFiles {
		raw, err := os.ReadFile(f)
		if err != nil {
			e.Log.Printf("读公钥 %s 失败: %v", f, err)
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			if k := strings.TrimSpace(line); k != "" {
				keys = append(keys, k)
			}
		}
	}
	return keys
}

// Inventory 是一次跨池查询的结果。Live 含孤儿，供估算所有在用机器的花费。
type Inventory struct {
	Live, Orphans []machine.Machine
}

// ScanInventory 按公共标签盘点。部分失败仍可报告确认的孤儿，但不能据此结算或判定消失。
func (e *Engine) ScanInventory(ctx context.Context) (Inventory, error) {
	repoTags := map[string]bool{}
	for _, r := range e.Cfg.Repos {
		repoTags[r.Tag()] = true
	}
	live, err := machine.ListInventory(ctx, e.Providers, PublicTag)
	inventory := Inventory{Live: live}
	for _, m := range live {
		if !hasAnyTag(m.Tags, repoTags) {
			inventory.Orphans = append(inventory.Orphans, m)
		}
	}
	return inventory, err
}

func hasAnyTag(tags []string, want map[string]bool) bool {
	for _, t := range tags {
		if want[t] {
			return true
		}
	}
	return false
}

// recordDeletion 删机成功后入账当日花费（复审修正 8：budget.RecordDeletion
// 此前无人调用，每日预算完全不生效）。
func (e *Engine) recordDeletion(obs observe.Obs, machineID string) {
	if e.Gate == nil {
		return
	}
	for _, m := range obs.Machines {
		if m.ID == machineID {
			e.Gate.RecordDeletion(obs.Now, m)
			return
		}
	}
}

func machineAddr(obs observe.Obs, name string) string {
	for _, m := range obs.Machines {
		if m.Name == name {
			return m.Addr
		}
	}
	return ""
}

func machineNames(ms []machine.Machine) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.Name)
	}
	return out
}

// findMachineByID 在观察里找机器，返回其所属池名（路由删机用）。
func findMachineByID(obs observe.Obs, id string) (string, machine.Machine) {
	for _, m := range obs.Machines {
		if m.ID == id {
			return m.Pool, m
		}
	}
	return "", machine.Machine{}
}

// serviceRepo 把 owner/name 转成 systemd unit 用的连字符形式（坑 4：点号会
// Unit not found）。
func serviceRepo(repo string) string {
	out := make([]byte, 0, len(repo))
	for i := 0; i < len(repo); i++ {
		c := repo[i]
		if c == '/' || c == '.' {
			c = '-'
		}
		out = append(out, c)
	}
	return string(out)
}
