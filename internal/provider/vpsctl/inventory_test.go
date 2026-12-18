package vpsctl

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/hoshinojian/ciorch/internal/budget"
	"github.com/hoshinojian/ciorch/internal/config"
	"github.com/hoshinojian/ciorch/internal/engine"
	"github.com/hoshinojian/ciorch/internal/machine"
)

func inventoryProvider(pool, account, size, alias string, droplets ...Droplet) *Provider {
	p := NewProvider(pool, Options{Account: account, Region: "sgp1", Size: size}, "")
	p.client.Run = func(context.Context, string, ...string) ([]byte, error) {
		nodes := append([]Droplet(nil), droplets...)
		for i := range nodes {
			nodes[i].Account = account
			nodes[i].AccountAliasOf = alias
		}
		return json.Marshal(map[string]any{"droplets": nodes})
	}
	return p
}

func TestCrossPoolInventory(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	small := Droplet{Region: "sgp1", ID: "42", Size: "s", Name: "host-a", Tags: []string{"ciorch"}, PriceMonthly: 12, CreatedAt: now.Add(-time.Hour)}
	large := Droplet{Region: "sgp1", ID: "43", Size: "l", Name: "host-b", Tags: []string{"ciorch"}, PriceMonthly: 94, CreatedAt: now.Add(-time.Hour)}
	for _, account := range []string{"ci", "alias"} {
		t.Run(account, func(t *testing.T) {
			alias := ""
			if account != "ci" {
				alias = "ci"
			}
			ps := map[string]machine.Provider{
				"small": inventoryProvider("small", "ci", "s", "", small, large),
				"large": inventoryProvider("large", account, "l", alias, small, large),
			}
			b := &budget.Budget{MaxMachines: 3, DailyBudgetUSD: 8}
			g := budget.NewGate(b, ps, map[string]int{"small": 1, "large": 2}, nil)
			g.Now = func() time.Time { return now }
			e := engine.New(&config.Config{}, nil, ps, nil, nil, nil, nil)
			inv, err := e.ScanInventory(t.Context())
			if err != nil || len(inv.Live) != 2 || len(inv.Orphans) != 2 || inv.Live[0].Pool != "large" || inv.Live[0].ID != "43" || inv.Live[1].Pool != "small" || inv.Live[1].ID != "42" || math.Abs(b.SpentToday(now, inv.Live)-106.0/672) > 1e-9 {
				t.Errorf("每台只归入对应规格的池并计费一次: %+v, err=%v", inv, err)
			}
			if _, err := g.Reserve(t.Context(), "small"); !errors.Is(err, budget.ErrCapacity) {
				t.Errorf("小池应满: %v", err)
			}
			r, err := g.Reserve(t.Context(), "large")
			if err != nil || len(r.ExistingNames) != 1 || r.ExistingNames[0] != "host-b" {
				t.Fatalf("大池应有一个空位: %+v, err=%v", r, err)
			}
		})
	}
}

func TestAmbiguousLegacyInventory(t *testing.T) {
	d := Droplet{ID: "1", Name: "legacy", Size: "s", Region: "sgp1", CreatedAt: time.Now(), Tags: []string{"ciorch"}}
	for _, account := range []string{"ci", "independent"} {
		ps := map[string]machine.Provider{
			"a": inventoryProvider("a", "ci", "s", "", d),
			"b": inventoryProvider("b", account, "s", "", d),
		}
		e := engine.New(&config.Config{}, nil, ps, nil, nil, nil, nil)
		inv, err := e.ScanInventory(t.Context())
		if account != "ci" {
			if err != nil || len(inv.Live) != 2 {
				t.Errorf("不同账号同 ID 仍是两台: %+v %v", inv, err)
			}
			continue
		}
		if err == nil || len(inv.Orphans) != 0 {
			t.Errorf("归属不明不能选定回收池: %+v %v", inv, err)
		}
		g := budget.NewGate(&budget.Budget{MaxMachines: 1, DailyBudgetUSD: 1}, ps, map[string]int{"a": 1}, nil)
		if _, err := g.Reserve(t.Context(), "a"); err == nil || errors.Is(err, budget.ErrCapacity) {
			t.Errorf("歧义不能触发先删后建: %v", err)
		}
	}
}

func TestPoolTagAuthority(t *testing.T) {
	d := Droplet{ID: "1", Name: "runner-a", Size: "s", Region: "sgp1", CreatedAt: time.Now(), Tags: []string{"ciorch", "repo", poolTag("a")}}
	a := inventoryProvider("a", "ci", "s", "", d)
	b := inventoryProvider("b", "ci", "s", "", d)
	ps := map[string]machine.Provider{"b": b, "a": a}
	live, err := machine.ListInventory(t.Context(), ps, "ciorch")
	if err != nil || len(live) != 1 || live[0].Pool != "a" {
		t.Fatalf("同账号同规格由标签定池: %+v %v", live, err)
	}
	if _, err := b.List(t.Context(), "repo"); err == nil {
		t.Error("仓级误选池应冻结，不能认领或判定消失")
	}
	if _, err := a.List(t.Context(), "repo"); err != nil {
		t.Errorf("正确池不可冻结: %v", err)
	}
	for _, failure := range []string{"wrong-region", "missing-pool", "conflicting-tags", "conflicting-views"} {
		t.Run(failure, func(t *testing.T) {
			bad := d
			switch failure {
			case "wrong-region":
				bad.Region = "nyc1"
			case "missing-pool":
				bad.Tags = []string{"ciorch", poolTag("removed")}
			case "conflicting-tags":
				bad.Tags = []string{"ciorch", poolTag("a"), poolTag("b")}
			case "conflicting-views":
				bad.CreatedAt = d.CreatedAt.Add(time.Minute)
			}
			broken := map[string]machine.Provider{
				"a": inventoryProvider("a", "ci", "s", "", bad),
				"b": inventoryProvider("b", "ci", "s", "", bad),
			}
			if failure == "conflicting-views" {
				broken["a"] = a
			}
			live, err := machine.ListInventory(t.Context(), broken, "ciorch")
			if err == nil || len(live) != 0 {
				t.Errorf("归属错误不得暴露回收目标: %+v %v", live, err)
			}
		})
	}
}

func TestAccountNamespace(t *testing.T) {
	d := Droplet{Provider: "digitalocean", ID: "1", Name: "one", CreatedAt: time.Now(), Tags: []string{"ciorch"}}
	a := inventoryProvider("a", "ci", "s", "", d)
	for _, field := range []string{"provider", "accounts_file"} {
		t.Run(field, func(t *testing.T) {
			other := d
			if field == "provider" {
				other.Provider = "other"
			}
			b := inventoryProvider("b", "ci", "s", "", other)
			if field == "accounts_file" {
				b.opt.AccountsFile = "/other/config.json"
			}
			live, err := machine.ListInventory(t.Context(), map[string]machine.Provider{"a": a, "b": b}, "ciorch")
			if err != nil || len(live) != 2 {
				t.Fatalf("不同提供商/配置同名账号必须独立: %+v %v", live, err)
			}
		})
	}
}

func TestSharedInventoryUnorderedTags(t *testing.T) {
	d := Droplet{ID: "1", Name: "one", Size: "s", CreatedAt: time.Now(), Tags: []string{"ciorch", "repo"}}
	other := d
	other.Tags = []string{"repo", "ciorch"}
	ps := map[string]machine.Provider{"a": inventoryProvider("a", "ci", "s", "", d), "b": inventoryProvider("b", "ci", "l", "", other)}
	live, err := machine.ListInventory(t.Context(), ps, "ciorch")
	if err != nil || len(live) != 1 {
		t.Errorf("标签顺序不影响归属: %+v %v", live, err)
	}
}
