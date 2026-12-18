package engine

import (
	"testing"
	"time"

	"github.com/hoshinojian/ciorch/internal/decide"
	"github.com/hoshinojian/ciorch/internal/githubapp"
	"github.com/hoshinojian/ciorch/internal/machine"
	"github.com/hoshinojian/ciorch/internal/machine/machinetest"
	"github.com/hoshinojian/ciorch/internal/observe"
)

func TestForceDeleteRequiresUniquePoolOwnership(t *testing.T) {
	for _, mode := range []string{
		"unique", "independent", "legacy-ambiguous", "other-owner", "partial", "missing",
		"recreated", "changed-scope", "changed-repo", "conflicting-repo", "duplicate-name", "fresh-recreated", "fresh-scope",
	} {
		t.Run(mode, func(t *testing.T) {
			m := mkMachine("d1", "ci-nms-team2-ci-sgp1-01", time.Hour)
			m.Scope = "shared"
			m.Tags = []string{PublicTag, nmsRepo().Tag()}
			old := observe.Obs{Now: tnow, Complete: true, Machines: []machine.Machine{m}}
			fresh := old
			fresh.Machines = []machine.Machine{m}
			pool, other := newFakePool(), machinetest.NewFake("other")
			owner, second := m, m
			second.Pool, second.OutsidePool = other.Pool, true
			switch mode {
			case "independent":
				second.Scope, second.OutsidePool, second.Name = "independent", false, "unrelated"
			case "legacy-ambiguous":
				second.OutsidePool = false
			case "other-owner":
				owner.OutsidePool, second.OutsidePool = true, false
			case "partial":
				other.FailNextList()
			case "recreated":
				owner.CreatedAt, second.CreatedAt = tnow, tnow
			case "changed-scope":
				owner.Scope, second.Scope = "new", "new"
			case "changed-repo":
				owner.Tags = []string{PublicTag, "ciorch-r-other"}
				second.Tags = owner.Tags
			case "conflicting-repo":
				owner.Tags = []string{PublicTag, nmsRepo().Tag(), "ciorch-r-other"}
				second.Tags = owner.Tags
			case "duplicate-name":
				second.Scope, second.OutsidePool = "independent", false
			case "fresh-recreated":
				fresh.Machines[0].CreatedAt = tnow
			case "fresh-scope":
				fresh.Machines[0].Scope = "new"
			}
			if mode != "missing" {
				pool.Seed(owner)
				other.Seed(second)
			}
			gh := &fakeGH{}
			e := newEngine(t, gh, pool, &fakeObs{fresh})
			e.Providers[other.Pool] = other
			a := decide.Action{Kind: decide.ActForceDelete, Scenario: "C", DropletName: m.Name, DropletID: m.ID, RunnerID: 7}
			e.execute(t.Context(), nmsRepo(), old, []decide.Action{a}, decide.Params{}, 0)
			want := mode == "unique" || mode == "independent"
			if (len(pool.Deleted) != 0) != want || (len(gh.removed) != 0) != want || len(other.Deleted) != 0 {
				t.Fatalf("允许强删=%v，实际删机=%v 其他池=%v 注销=%v", want, pool.Deleted, other.Deleted, gh.removed)
			}
		})
	}
}

func TestDrainRequiresUniquePoolOwnership(t *testing.T) {
	for _, path := range []string{"decision", "incident"} {
		for _, mode := range []string{"owner", "ambiguous"} {
			t.Run(path+"/"+mode, func(t *testing.T) {
				pool, other := newFakePool(), machinetest.NewFake("other")
				m := mkMachine("d1", "ci-nms-team2-ci-sgp1-01", time.Hour)
				m.Scope, m.Tags = "shared", []string{PublicTag, nmsRepo().Tag()}
				pool.Seed(m)
				second := m
				second.Pool, second.OutsidePool = other.Pool, mode == "owner"
				other.Seed(second)
				obs := observe.Obs{Now: tnow, Complete: true, Machines: []machine.Machine{m}}
				gh := &fakeGH{listRunners: []githubapp.Runner{{ID: 7, Name: m.Name}}}
				e := newEngine(t, gh, pool, &fakeObs{obs})
				e.Providers[other.Pool] = other
				want := mode == "owner"
				if path == "decision" {
					a := decide.Action{Kind: decide.ActDrain, DropletName: m.Name, DropletID: m.ID, RunnerID: 7}
					e.execute(t.Context(), nmsRepo(), obs, []decide.Action{a}, decide.Params{}, 0)
				} else {
					e.noteObs(nmsRepo().Repo, obs)
					if err := e.DrainMachine(t.Context(), nmsRepo().Repo, m.Name); (err == nil) != want {
						t.Errorf("允许回收=%v，实际错误=%v", want, err)
					}
				}
				if (len(pool.Deleted) != 0) != want || (len(gh.removed) != 0) != want || len(other.Deleted) != 0 {
					t.Fatalf("允许回收=%v，实际删机=%v 其他池=%v 注销=%v", want, pool.Deleted, other.Deleted, gh.removed)
				}
			})
		}
	}
}
