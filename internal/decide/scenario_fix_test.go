package decide

import (
	"reflect"
	"testing"
	"time"

	"github.com/hoshinojian/ciorch/internal/machine"
	"github.com/hoshinojian/ciorch/internal/observe"
)

// 复审修正 3 / 复现 R3：机器连续接单（每轮观察都忙），当前 job 刚开始 →
// 不得判 D；只有当前 job 本身超龄才判。
func TestJobStuckByJobStartedAtNotMachineBusy(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	// 机器已"忙"了 7 小时（连续接单），但当前 job 0 秒前才开始
	o := obs()
	o.Machines = []machine.Machine{droplet(name, 7*time.Hour)}
	o.Runners = []observe.Runner{onlineRunner(name, true)}
	o.Jobs = []observe.Job{{
		ID: 9, RunID: 7, Status: "in_progress", RunnerName: name,
		CreatedAt: t0, StartedAt: t0,
	}}
	st := RepoState{Machines: map[string]MachineState{name: {FirstOnlineAt: t0.Add(-7 * time.Hour), BusySince: t0.Add(-7 * time.Hour)}}}
	acts, _ := Decide(params(), st, o)
	if hasIncident(acts, "D") || hasActionOn(acts, ActForceDelete, name) {
		t.Fatalf("当前 job 刚开始不判 D（连续接单是健康机器）：%v", acts)
	}
	// runner busy=true 但 jobs 里查不到对应 in_progress job → 不判 D（不退回机器级）
	o2 := obs()
	o2.Machines = o.Machines
	o2.Runners = o.Runners
	o2.Jobs = nil
	st2 := RepoState{Machines: map[string]MachineState{name: {FirstOnlineAt: t0.Add(-7 * time.Hour), BusySince: t0.Add(-7 * time.Hour)}}}
	acts2, _ := Decide(params(), st2, o2)
	if hasIncident(acts2, "D") {
		t.Fatalf("无 job 佐证不判 D：%v", acts2)
	}
}

// 复审修正 4 / 复现 R5：B 判死后 droplet 仍在（DO 删除延迟）——只重发删除，
// 不再建替换机、熔断不重复计数、事件不重复记。
func TestBadMachineIdempotent(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	o := obs()
	o.Machines = []machine.Machine{droplet(name, 9*time.Minute)}
	st := RepoState{Machines: map[string]MachineState{name: {
		Bad: true, Remedy: "replacing", RemedyAt: t0.Add(-time.Minute),
	}}}
	st.Breaker.Fails = 1
	st.OfflineEvents = []time.Time{t0.Add(-1 * time.Hour)}
	acts, st2 := Decide(params(), st, o)
	if countKind(acts, ActCreate) != 0 {
		t.Fatalf("Bad 机器不建替换机：%v", acts)
	}
	if !hasActionOn(acts, ActForceDelete, name) {
		t.Fatalf("应重发强删：%v", acts)
	}
	if st2.Breaker.Fails != 1 {
		t.Fatalf("熔断不重复计数，got %d", st2.Breaker.Fails)
	}
	if len(st2.OfflineEvents) != 1 {
		t.Fatalf("事件不重复记：%v", st2.OfflineEvents)
	}
	// C 路径同样幂等：Bad+draining 的机器只重发 Drain
	st3 := RepoState{Machines: map[string]MachineState{name: {
		Bad: true, Remedy: "draining", RemedyAt: t0.Add(-time.Minute), FirstOnlineAt: t0.Add(-time.Hour),
	}}}
	acts3, _ := Decide(params(), st3, o)
	if !hasActionOn(acts3, ActDrain, name) || countKind(acts3, ActCreate) != 0 {
		t.Fatalf("Bad+draining 应只重发 Drain：%v", acts3)
	}
}

// 复审修正 5 / 复现 R4：half-open、Q=5、max=3，多轮只建 1 台试探机。
func TestHalfOpenSingleProbeAcrossRounds(t *testing.T) {
	probe := "ci-nms-team2-ci-sgp1-05"
	// 第 1 轮：half-open 无在途 → 建 1 台
	o1 := obs()
	for i := 0; i < 5; i++ {
		o1.Jobs = append(o1.Jobs, queuedJob(int64(i), time.Minute))
	}
	st := RepoState{Breaker: Breaker{State: "open", OpenedAt: t0.Add(-31 * time.Minute), Cooldown: 30 * time.Minute}}
	acts1, st1 := Decide(params(), st, o1)
	if countKind(acts1, ActCreate) != 1 {
		t.Fatalf("第 1 轮应建 1 台试探：%v", acts1)
	}
	// 第 2 轮：试探机 droplet 已出现（冷启在途）→ 不再建
	o2 := obs()
	for i := 0; i < 5; i++ {
		o2.Jobs = append(o2.Jobs, queuedJob(int64(i), 2*time.Minute))
	}
	o2.Machines = []machine.Machine{droplet(probe, time.Minute)}
	acts2, st2 := Decide(params(), st1, o2)
	if countKind(acts2, ActCreate) != 0 {
		t.Fatalf("半开已有试探在途不应再建（复现 R4）：%v", acts2)
	}
	if st2.Breaker.State != "half-open" {
		t.Fatalf("应保持 half-open：%+v", st2.Breaker)
	}
	// 第 3 轮同第 2 轮
	o3 := o2
	o3.Jobs = append(o3.Jobs, queuedJob(9, 3*time.Minute))
	acts3, _ := Decide(params(), st2, o3)
	if countKind(acts3, ActCreate) != 0 {
		t.Fatalf("第 3 轮仍不应再建：%v", acts3)
	}
}

// 复审修正 6 / 复现 R6：Drain 失败后机器还在且未 Bad → 清 Remedy 正常重判，
// 空闲超时应再次回收（不卡死到 8h 硬寿命）。
func TestDrainRetryAfterFailure(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	o := obs()
	o.Machines = []machine.Machine{droplet(name, time.Hour)}
	o.Runners = []observe.Runner{onlineRunner(name, false)}
	st := RepoState{Machines: map[string]MachineState{name: {
		FirstOnlineAt: t0.Add(-time.Hour), IdleSince: t0.Add(-70 * time.Minute),
		Remedy: "draining", RemedyAt: t0.Add(-50 * time.Minute), // 上次 Drain 失败遗留
	}}}
	acts, st2 := Decide(params(), st, o)
	if !hasActionOn(acts, ActDrain, name) {
		t.Fatalf("清 Remedy 后空闲超时应再次回收：%v", acts)
	}
	if st2.Machines[name].Remedy != "draining" {
		t.Fatalf("新一轮 Drain 应重新记录：%+v", st2.Machines[name])
	}
}

// 复审修正 10：Q=0 时 B/C 判死不建替换机（建了也会被空闲回收，白花钱）。
func TestNoReplacementWhenNoDemand(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	// B 超龄、Q=0
	o := obs()
	o.Machines = []machine.Machine{droplet(name, 9*time.Minute)}
	acts, _ := Decide(params(), RepoState{}, o)
	if countKind(acts, ActCreate) != 0 || !hasActionOn(acts, ActForceDelete, name) {
		t.Fatalf("Q=0 的 B 应只删不建：%v", acts)
	}
	// C 掉线、Q=0
	o2 := obs()
	o2.Machines = o.Machines
	o2.Runners = []observe.Runner{{ID: 1, Name: name, Status: "offline"}}
	st := RepoState{Machines: map[string]MachineState{name: {FirstOnlineAt: t0.Add(-time.Hour), OfflineSamples: 1}}}
	acts2, _ := Decide(params(), st, o2)
	if countKind(acts2, ActCreate) != 0 {
		t.Fatalf("Q=0 的 C 应只删不建：%v", acts2)
	}
}

// 复审修正 9：命名空间内 offline 注册、无对应 droplet → ActRemoveReg；
// 有对应 droplet（场景 C 领地）与外部 runner 不清。
func TestRemoveStaleRegistration(t *testing.T) {
	o := obs()
	o.Runners = []observe.Runner{
		{ID: 11, Name: "ci-nms-team2-ci-sgp1-07", Status: "offline"},   // 残留：无 droplet
		{ID: 12, Name: "ci-nms-team2-ci-sgp1-01", Status: "offline"},   // 机器在：归 C
		{ID: 13, Name: "gitrunner-sgp2", Status: "offline"},            // 外部：不碰
		{ID: 14, Name: "ci-nms-team2-ci-sgp1-08-a", Status: "offline"}, // rpd=2 残留
	}
	o.Machines = []machine.Machine{droplet("ci-nms-team2-ci-sgp1-01", time.Hour)}
	acts, _ := Decide(params(), RepoState{}, o)
	if !hasRemoveReg(acts, "ci-nms-team2-ci-sgp1-07") || !hasRemoveReg(acts, "ci-nms-team2-ci-sgp1-08-a") {
		t.Fatalf("应清无 droplet 的残留注册：%v", acts)
	}
	if hasRemoveReg(acts, "ci-nms-team2-ci-sgp1-01") {
		t.Fatal("机器还在的 offline 注册归 C 管，不在此清")
	}
	if hasRemoveReg(acts, "gitrunner-sgp2") {
		t.Fatal("外部 runner 不碰")
	}
}

func hasRemoveReg(acts []Action, name string) bool {
	for _, a := range acts {
		if a.Kind == ActRemoveReg && a.RunnerName == name {
			return true
		}
	}
	return false
}

// 顺手修：LastActivity 按不同 RunID 记——同一 run 的多个 job 只算一次活动。
// 跨轮形态（2026-11-21 冒烟实测的真实场景）：job 错峰开跑，每轮快照里该
// run"最新开跑时刻"都不同——轮内 byRun 去重挡不住，同一 run 会每轮追加
// 新点，单 run 就把自适应空闲顶到 45m 档（该函数复审修正要防的失效模式）。
func TestLastActivityByRunIDAcrossRounds(t *testing.T) {
	mk := func(o observe.Obs, jobs ...observe.Job) observe.Obs {
		o.Jobs = jobs
		return o
	}
	// 第 1 轮：run 100 只有 job A 在跑（started 10m 前）
	st := RepoState{}
	_, st1 := Decide(params(), st, mk(obs(), observe.Job{
		ID: 1, RunID: 100, Status: "in_progress",
		CreatedAt: t0.Add(-10 * time.Minute), StartedAt: t0.Add(-10 * time.Minute),
	}))
	if len(st1.LastActivity) != 1 {
		t.Fatalf("第 1 轮应 1 个活动点，got %d：%v", len(st1.LastActivity), st1.LastActivity)
	}
	// 第 2 轮：同 run 100，job A 仍在跑 + job B 错峰开跑（started 5m 前）
	_, st2 := Decide(params(), st1.Clone(), mk(obs(),
		observe.Job{ID: 1, RunID: 100, Status: "in_progress",
			CreatedAt: t0.Add(-10 * time.Minute), StartedAt: t0.Add(-10 * time.Minute)},
		observe.Job{ID: 2, RunID: 100, Status: "in_progress",
			CreatedAt: t0.Add(-5 * time.Minute), StartedAt: t0.Add(-5 * time.Minute)},
	))
	if len(st2.LastActivity) != 1 {
		t.Fatalf("同 run 跨轮错峰开跑只记一次，got %d：%v", len(st2.LastActivity), st2.LastActivity)
	}
	// 第 3 轮：不同 run 200 → 累计 2 个点
	_, st3 := Decide(params(), st2.Clone(), mk(obs(),
		observe.Job{ID: 1, RunID: 100, Status: "in_progress",
			CreatedAt: t0.Add(-10 * time.Minute), StartedAt: t0.Add(-10 * time.Minute)},
		observe.Job{ID: 3, RunID: 200, Status: "in_progress",
			CreatedAt: t0.Add(-5 * time.Minute), StartedAt: t0.Add(-5 * time.Minute)},
	))
	if len(st3.LastActivity) != 2 {
		t.Fatalf("两个 run 应两个活动点，got %d：%v", len(st3.LastActivity), st3.LastActivity)
	}
	// RecordedRuns 随 2h 窗口淘汰（防 map 无界增长）：时间推到 3h 后再跑一轮
	o := obs()
	o.Now = t0.Add(3 * time.Hour)
	o.Jobs = []observe.Job{{ID: 4, RunID: 300, Status: "in_progress",
		CreatedAt: t0.Add(3 * time.Hour), StartedAt: t0.Add(3 * time.Hour)}}
	_, st4 := Decide(params(), st3.Clone(), o)
	if len(st4.RecordedRuns) != 1 {
		t.Fatalf("出窗 RunID 应淘汰，RecordedRuns=%v", st4.RecordedRuns)
	}
}

// 顺手修：LastActivity 按不同 RunID 记——同一 run 的多个 job 只算一次活动。
func TestLastActivityByRunID(t *testing.T) {
	o := obs()
	// 一个 run 的 7 个 job 都在跑（同 RunID=100）
	for i := 0; i < 7; i++ {
		o.Jobs = append(o.Jobs, observe.Job{
			ID: int64(i), RunID: 100, Status: "in_progress",
			CreatedAt: t0.Add(-10 * time.Minute), StartedAt: t0.Add(-10 * time.Minute),
		})
	}
	st := RepoState{}
	_, st2 := Decide(params(), st, o)
	if len(st2.LastActivity) != 1 {
		t.Fatalf("同 run 多 job 只记一次活动点，got %d 个：%v", len(st2.LastActivity), st2.LastActivity)
	}
	// 两个不同 run → 两个活动点
	o.Jobs = append(o.Jobs, observe.Job{ID: 99, RunID: 200, Status: "in_progress", CreatedAt: t0.Add(-5 * time.Minute), StartedAt: t0.Add(-5 * time.Minute)})
	_, st3 := Decide(params(), st, o)
	if len(st3.LastActivity) != 2 {
		t.Fatalf("两个 run 应两个活动点，got %d", len(st3.LastActivity))
	}
}

// 复审修正 7 补漏：Decide 是纯函数，不得修改入参（深拷贝 Machines 与事件
// 切片——浅拷贝共享底层，锁外写入会与并发快照遍历竞态）。
func TestDecideDoesNotMutateInput(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	o := obs()
	o.Jobs = []observe.Job{queuedJob(1, 3*time.Minute)}
	o.Machines = []machine.Machine{droplet(name, time.Hour)}
	o.Runners = []observe.Runner{onlineRunner(name, false)}
	st := RepoState{
		Machines: map[string]MachineState{name: {
			FirstOnlineAt: t0.Add(-time.Hour), IdleSince: t0.Add(-30 * time.Minute),
		}},
		LastActivity:      []time.Time{t0.Add(-40 * time.Minute)},
		StallEvents:       []time.Time{t0.Add(-2 * time.Hour)},
		OfflineEvents:     []time.Time{t0.Add(-3 * time.Hour)},
		ObserveFailStreak: 3,
	}
	before := RepoState{
		Machines: map[string]MachineState{name: {
			FirstOnlineAt: t0.Add(-time.Hour), IdleSince: t0.Add(-30 * time.Minute),
		}},
		LastActivity:      []time.Time{t0.Add(-40 * time.Minute)},
		StallEvents:       []time.Time{t0.Add(-2 * time.Hour)},
		OfflineEvents:     []time.Time{t0.Add(-3 * time.Hour)},
		ObserveFailStreak: 3,
	}
	_, _ = Decide(params(), st, o)
	if !reflect.DeepEqual(st, before) {
		t.Fatalf("Decide 修改了入参：\n got %+v\nwant %+v", st, before)
	}
}

// R7：Drain 已注销（注册消失）、droplet 还在 → 按 Bad 只重发删除，不记 C 事件。
func TestDrainDeregisteredNotCountedAsOffline(t *testing.T) {
	name := "ci-nms-team2-ci-sgp1-01"
	o := obs()
	o.Machines = []machine.Machine{droplet(name, 2*time.Hour)}
	// 无 Runners（上一轮 Drain 注销成功，删机延迟）
	st := RepoState{Machines: map[string]MachineState{name: {
		FirstOnlineAt: t0.Add(-2 * time.Hour), Remedy: "draining", RemedyAt: t0.Add(-2 * time.Minute),
	}}}
	acts, st2 := Decide(params(), st, o)
	if !hasActionOn(acts, ActDrain, name) {
		t.Fatalf("应重发删除：%v", acts)
	}
	if !st2.Machines[name].Bad {
		t.Fatal("注销后删机未完应标 Bad（幂等重删）")
	}
	if len(st2.OfflineEvents) != 0 {
		t.Fatalf("不得记 C 事件（假事件会让下次真掉线提前升级）：%v", st2.OfflineEvents)
	}
	if hasIncident(acts, "C") {
		t.Fatal("不得开 C 事故")
	}
}

// 离线与任务证据冲突时，冷启、掉线和前一轮失败重试都必须保留机器。
func TestOfflineWorkProtectsMachine(t *testing.T) {
	const name = "ci-nms-team2-ci-sgp1-01"
	for _, phase := range []string{"cold", "offline", "retry"} {
		for _, signal := range []string{"job", "busy"} {
			t.Run(phase+"-"+signal, func(t *testing.T) {
				o := obs()
				o.Machines = []machine.Machine{droplet(name, 10*time.Minute)}
				o.Runners = []observe.Runner{{ID: 1, Name: name, Status: "offline", Busy: signal == "busy"}}
				if signal == "job" {
					o.Jobs = []observe.Job{{ID: 1, Status: "in_progress", RunnerName: name, StartedAt: t0.Add(-time.Minute)}}
				}
				ms := MachineState{FirstOnlineAt: t0.Add(-9 * time.Minute), OfflineSamples: 1}
				if phase == "cold" {
					ms = MachineState{}
				}
				if phase == "retry" {
					ms.Bad = true
					ms.Remedy = "replacing"
				}
				a, st := Decide(params(), RepoState{Machines: map[string]MachineState{name: ms}}, o)
				if len(a) != 0 || st.Machines[name].Bad || st.Breaker.Fails > 0 || st.Machines[name].OfflineSamples != 0 {
					t.Fatalf("任务未结束，不得判死、重试删除或累计离线轮数: %+v %+v", a, st.Machines[name])
				}
			})
		}
	}
}

func TestStuckJobRequiresEveryBusySlotToBeStuck(t *testing.T) {
	const name = "ci-nms-team2-ci-sgp1-01"
	p := params()
	p.RunnersPerDroplet = 2
	for _, mode := range []string{"fresh", "missing-job", "missing-runner", "duplicate-runner", "unknown-time", "stuck"} {
		t.Run(mode, func(t *testing.T) {
			o := obs()
			o.Machines = []machine.Machine{droplet(name, 2*time.Hour)}
			o.Runners = []observe.Runner{onlineRunner(name+"-a", true), onlineRunner(name+"-b", true)}
			o.Runners[1].ID++
			o.Jobs = []observe.Job{{ID: 1, Status: "in_progress", RunnerName: name + "-a", StartedAt: t0.Add(-91 * time.Minute)}, {ID: 2, Status: "in_progress", RunnerName: name + "-b", StartedAt: t0.Add(-time.Minute)}}
			switch mode {
			case "missing-job":
				o.Jobs = o.Jobs[:1]
			case "missing-runner":
				o.Runners = o.Runners[:1]
			case "duplicate-runner":
				o.Runners[1].Name = o.Runners[0].Name
			case "unknown-time":
				o.Jobs[1].StartedAt = time.Time{}
			case "stuck":
				o.Jobs[1].StartedAt = t0.Add(-95 * time.Minute)
			}
			acts, st := Decide(p, stateWithOnline(name), o)
			kill := mode == "stuck"
			if !hasIncident(acts, "D") || hasActionOn(acts, ActForceDelete, name) != kill || st.Machines[name].Bad != kill {
				t.Fatalf("卡死仍须告警，所有在跑任务均确认超时才可强删: %+v", acts)
			}
		})
	}
}
