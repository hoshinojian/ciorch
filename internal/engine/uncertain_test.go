package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/hoshinojian/ciorch/internal/budget"
	"github.com/hoshinojian/ciorch/internal/decide"
	"github.com/hoshinojian/ciorch/internal/machine"
	"github.com/hoshinojian/ciorch/internal/observe"
)

func TestUnknownCreateSurvivesRestart(t *testing.T) {
	repo := nmsRepo()
	pool := newFakePool()
	pool.CreateErr = fmt.Errorf("provider: %w", machine.ErrCreateUnknown)
	obs := &fakeObs{observe.Obs{Now: tnow, Complete: true, Jobs: []observe.Job{{ID: 1, Status: "queued", CreatedAt: tnow.Add(-time.Minute)}}}}
	var alert decide.Action
	start := func() *Engine {
		e := newEngine(t, &fakeGH{}, pool, obs)
		e.Now = func() time.Time { return obs.obs.Now }
		e.SetGate(budget.NewGate(&budget.Budget{MaxMachines: 1, DailyBudgetUSD: 20}, e.Providers, map[string]int{"go-heavy": 1}, map[string]float64{"go-heavy": 0.1}))
		e.Gate.Now = e.Now
		e.OnIncident = func(_ context.Context, _ string, a decide.Action) {
			if a.IncidentType == "I" {
				alert = a
			}
		}
		return e
	}
	e := start()
	run := func() {
		t.Helper()
		if _, _, err := e.Reconcile(t.Context(), repo, false); err != nil {
			t.Fatal(err)
		}
	}
	run()
	if alert.IncidentKey == "" {
		t.Fatal("未知结果须立即按请求开事故")
	}
	raw, err := json.Marshal(e.StatesSnapshot())
	if err != nil {
		t.Fatal(err)
	}
	e = start()
	if err := json.Unmarshal(raw, &e.States); err != nil {
		t.Fatal(err)
	}
	pool.CreateErr = nil
	obs.obs.Now = tnow.Add(time.Hour)
	run()
	if len(pool.Created) > 0 {
		t.Fatal("重启后重复提交")
	}
	if _, err := e.Gate.Reserve(t.Context(), "go-heavy"); !errors.Is(err, budget.ErrCapacity) {
		t.Fatalf("其他仓漏算在途: %v", err)
	}
	e.Gate.B.MaxMachines = 3
	e.Gate.PoolCaps["go-heavy"] = 3
	e.Gate.B.DailyBudgetUSD = 0.25
	obs.obs.Now = tnow.Add(4 * time.Hour)
	if _, err := e.Gate.Reserve(t.Context(), "go-heavy"); err == nil {
		t.Fatal("未确认期间的预算漏算")
	}
	name := "ci-nms-team2-ci-sgp1-01"
	m := mkMachine("new", name, 0)
	m.Tags = append(m.Tags, alert.IncidentKey)
	obs.obs.Machines = []machine.Machine{m}
	obs.obs.Complete = false
	run()
	obs.obs.Complete = true
	obs.obs.Machines[0].Pool = "other"
	run()
	if e.RepoSnapshot(repo.Repo).PendingCreate.Name != name {
		t.Fatal("不完整观察或跨池同名不能解除")
	}
	obs.obs.Machines[0].Pool = "go-heavy"
	obs.obs.Jobs = nil
	obs.obs.Machines[0].Tags = []string{"ciorch", "ciorch-req-previous"}
	run()
	if e.RepoSnapshot(repo.Repo).PendingCreate.Name != name {
		t.Fatal("同池同名的旧实例不能确认本次请求")
	}
	obs.obs.Machines[0].Tags = m.Tags
	run()
	if e.RepoSnapshot(repo.Repo).PendingCreate.Name != "" {
		t.Fatal("完整清单应确认受理")
	}
}

func TestUnknownReplacementHoldsOldMachine(t *testing.T) {
	repo := nmsRepo()
	pool := newFakePool()
	m := mkMachine("old", "ci-nms-team2-ci-sgp1-01", time.Minute)
	pool.Seed(m)
	pool.CreateErr = machine.ErrCreateUnknown
	e := newEngine(t, &fakeGH{}, pool, nil)
	e.noteObs(repo.Repo, observe.Obs{Now: tnow, Complete: true, Machines: []machine.Machine{m}})
	var alert decide.Action
	e.OnIncident = func(_ context.Context, _ string, a decide.Action) { alert = a }
	if err := e.ReplaceMachine(t.Context(), repo.Repo, m.Name); !errors.Is(err, machine.ErrCreateUnknown) {
		t.Fatalf("err=%v", err)
	}
	pool.CreateErr = nil
	e.HumanCleared(repo.Repo, "H", alert.IncidentKey)
	e.HumanCleared(repo.Repo, "I", "another-attempt")
	if err := e.ReplaceMachine(t.Context(), repo.Repo, m.Name); err == nil || len(pool.Deleted) != 0 || len(pool.Created) != 0 {
		t.Fatal("误关其他事故不应触发替换")
	}
	e.HumanCleared(repo.Repo, "I", alert.IncidentKey)
	if err := e.ReplaceMachine(t.Context(), repo.Repo, m.Name); err != nil || len(pool.Created) != 1 {
		t.Fatalf("人工核对后应解除: %v", err)
	}
}
