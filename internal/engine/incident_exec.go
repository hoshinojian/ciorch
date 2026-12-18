// incident.Executor 的 engine 实现（REDESIGN §3.10.5 白名单动作）。
// 动作仍受 §3.7 配额/预算约束：ReplaceMachine 无配额时降级为 drain 后再建。
// 另有 pause/pool 覆写两个状态开关（execute 建机前检查），供 pause_repo /
// switch_pool 动作与人工清理（HumanCleared）使用。
package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hoshinojian/ciorch/internal/budget"
	"github.com/hoshinojian/ciorch/internal/config"
	"github.com/hoshinojian/ciorch/internal/decide"
	"github.com/hoshinojian/ciorch/internal/machine"
	"github.com/hoshinojian/ciorch/internal/observe"
)

// GHFace 在此扩展：rerun_failed_jobs 动作需要（*githubapp.Client 已实现）。
// 见 engine.go 的接口定义（本注释仅说明依赖来源）。

// HumanCleared 人工关闭 issue 后：清熔断、解除 pause/池覆写、CreateFailStreak=0。
func (e *Engine) HumanCleared(repo, kind, subject string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.States[repo]
	if kind == "I" && subject != "" && subject == st.PendingCreate.Key {
		st.PendingCreate = machine.PendingCreate{}
	}
	decide.BreakerReset(&st)
	st.CreateFailStreak = 0
	st.CreateBackoffUntil = time.Time{}
	st.PausedUntil = time.Time{}
	e.States[repo] = st
	delete(e.poolOverride, repo)
}

// RestartRunner 经 ssh 重启机器上的 runner 服务（restart-runner）。
func (e *Engine) RestartRunner(ctx context.Context, repo, machineName string) error {
	addr := machineAddr(e.lastObsOf(repo), machineName)
	if addr == "" {
		return fmt.Errorf("机器 %s 无地址（无观察快照或 IP 未分配）", machineName)
	}
	return e.sshAct(ctx, addr, "restart-runner")
}

// DrainMachine 注销该机器的全部注册并删机（按机器 Pool 路由）。
func (e *Engine) DrainMachine(ctx context.Context, repo, machineName string) error {
	obs := e.lastObsOf(repo)
	target, err := observedTarget(obs, machineName)
	if err != nil {
		return err
	}
	return e.drainTarget(ctx, repo, obs, target)
}

func observedTarget(obs observe.Obs, name string) (machine.Machine, error) {
	if !obs.Complete {
		return machine.Machine{}, fmt.Errorf("观察不完整，保留机器 %s", name)
	}
	var target machine.Machine
	for _, m := range obs.Machines {
		if m.Name != name {
			continue
		}
		if target.ID != "" || m.ID == "" {
			return machine.Machine{}, fmt.Errorf("机器 %s 身份不明确", name)
		}
		target = m
	}
	if target.ID == "" {
		return machine.Machine{}, fmt.Errorf("机器 %s 不在观察快照里", name)
	}
	return target, nil
}

func (e *Engine) drainTarget(ctx context.Context, repo string, obs observe.Obs, target machine.Machine) error {
	machineName := target.Name
	pool := e.Providers[target.Pool]
	if pool == nil {
		return fmt.Errorf("机器 %s 的池 %s 未装配", machineName, target.Pool)
	}
	if err := e.verifyDeleteTarget(ctx, e.repoEntry(repo), target); err != nil {
		return err
	}
	if err := e.unregister(ctx, repo, obs, machineName, 0); err != nil {
		return err
	}
	if err := pool.Delete(ctx, target.ID); err != nil {
		e.noteProviderError(repo, "delete", err)
		return err
	}
	if e.Gate != nil {
		e.Gate.RecordDeletion(obs.Now, target)
	}
	return nil
}

// ReplaceMachine 替换机器：先试建新机（配额/预算闸门）；无配额则先回收旧机
// 再建（§3.10.5 降级路径）。
func (e *Engine) ReplaceMachine(ctx context.Context, repo, machineName string) error {
	obs := e.lastObsOf(repo)
	target, err := observedTarget(obs, machineName)
	if err != nil {
		return err
	}
	e.mu.Lock()
	st := e.States[repo]
	e.mu.Unlock()
	if e.paused(repo) || st.Breaker.State == "open" || st.Breaker.State == "half-open" || e.now().Before(st.CreateBackoffUntil) {
		return fmt.Errorf("仓 %s 已暂停、熔断或正在退避", repo)
	}
	entry := e.repoEntry(repo)
	drained := false
	var res *budget.Reservation
	pool := e.poolFor(entry, e.Cfg.ProfileOf(entry))
	if e.Gate != nil {
		res, err = e.Gate.ReserveReplacement(ctx, pool.Name, target)
		// 只有明确的台数上限才可先回收。列表失败、预算不足或建机失败时保留旧机。
		if errors.Is(err, budget.ErrCapacity) && target.Pool == pool.Name {
			if err := e.drainTarget(ctx, repo, obs, target); err != nil {
				return fmt.Errorf("降级回收旧机失败: %w", err)
			}
			drained = true
			res, err = e.Gate.Reserve(ctx, pool.Name)
		}
		if err != nil {
			return err
		}
	}
	created, err := e.createReserved(ctx, entry, obs, nil, pool, res)
	if err != nil || drained {
		return err
	}
	if err := e.drainTarget(ctx, repo, obs, target); err != nil {
		return fmt.Errorf("已建 %s，旧机 %s 未回收: %w", created, target.Name, err)
	}
	return nil
}

// PauseRepo 该仓停止建机 d 分钟（已有机器照常跑完与回收；只拦 ActCreate）。
func (e *Engine) PauseRepo(repo string, d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.States[repo]
	st.PausedUntil = e.now().Add(d)
	e.States[repo] = st
}

// ClearBreaker 清该仓建机熔断（CLI reset / 事故动作共用）。
func (e *Engine) ClearBreaker(repo string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.States[repo]
	decide.BreakerReset(&st)
	e.States[repo] = st
}

// SwitchPool 临时改用指定池建机（switch_pool；单池配置下校验层已挡，
// 多池调度落地后此处生效）。
func (e *Engine) SwitchPool(repo, pool string, d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.poolOverride[repo] = poolOverrideEntry{Pool: pool, Until: e.now().Add(d)}
}

// RerunFailedJobs 重跑 run 的失败 job（githubapp.Client 实现 GHFace 的该方法）。
func (e *Engine) RerunFailedJobs(ctx context.Context, repo string, runID int64) error {
	return e.GH.RerunFailedJobs(ctx, repo, runID)
}

// ---------- 状态开关与观察快照（engine 主体使用） ----------

type poolOverrideEntry struct {
	Pool  string
	Until time.Time
}

// poolFor 解析仓当前生效的池：switch_pool 覆写优先（未过期且池存在），
// 否则装配层 PoolOf。
func (e *Engine) poolFor(r config.RepoEntry, p config.Profile) observe.Pool {
	e.mu.Lock()
	ov, ok := e.poolOverride[r.Repo]
	e.mu.Unlock()
	if ok && e.now().Before(ov.Until) {
		if prov, exists := e.Providers[ov.Pool]; exists {
			return observe.Pool{Name: ov.Pool, Provider: prov}
		}
	}
	return e.PoolOf(r, p)
}

// paused 判断仓是否处于建机暂停。
func (e *Engine) paused(repo string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.States[repo].PendingCreate.Name != "" || e.now().Before(e.States[repo].PausedUntil)
}

// LastObsOf 返回该仓最近一轮观察快照（事故动作/证据用；无则零值）。
func (e *Engine) LastObsOf(repo string) observe.Obs {
	return e.lastObsOf(repo)
}

// lastObsOf 返回该仓最近一轮观察快照（内部）。
func (e *Engine) lastObsOf(repo string) observe.Obs {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.lastObs[repo]
}

// noteObs 记录最近观察（Reconcile 每轮调用）。
func (e *Engine) noteObs(repo string, obs observe.Obs) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lastObs[repo] = obs
}

// repoEntry 按仓名查配置条目（事故动作只有 repo 字符串）。
func (e *Engine) repoEntry(repo string) config.RepoEntry {
	for _, r := range e.Cfg.Repos {
		if r.Repo == repo {
			return r
		}
	}
	return config.RepoEntry{Repo: repo}
}

// now 可注入时钟（测试；默认 time.Now）。
func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}
