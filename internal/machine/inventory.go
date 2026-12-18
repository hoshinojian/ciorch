package machine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// PhysicalID 将共享账号内的机器合并；未提供账号标识的池仍独立计数。
func (m Machine) PhysicalID() string {
	if m.Scope != "" {
		return "scope:" + m.Scope + "\x00" + m.ID
	}
	return "pool:" + m.Pool + "\x00" + m.ID
}

// ListInventory 统一配额、计费与孤儿扫描的口径。部分失败时只返回可确认归属的机器，
// 调用方可报告已确认的孤儿，但不能将部分清单用于预算或判定机器消失。
func ListInventory(ctx context.Context, providers map[string]Provider, tag string) ([]Machine, error) {
	var failures []error
	groups := map[string][]Machine{}
	for _, pool := range slices.Sorted(maps.Keys(providers)) {
		ms, err := providers[pool].List(ctx, tag)
		if err != nil {
			failures = append(failures, fmt.Errorf("池 %s 列机: %w", pool, err))
			continue
		}
		for _, m := range ms {
			if !slices.Contains(m.Tags, tag) || slices.Contains(m.Tags, "ciorch-host") {
				continue
			}
			if m.Pool != pool || m.ID == "" {
				failures = append(failures, fmt.Errorf("池 %s 的机器身份缺失或不符", pool))
				continue
			}
			key := m.PhysicalID()
			groups[key] = append(groups[key], m)
		}
	}
	var live []Machine
	for _, key := range slices.Sorted(maps.Keys(groups)) {
		observations := groups[key]
		owner, ok := uniqueOwner(observations)
		if !ok {
			failures = append(failures, fmt.Errorf("机器 %s 归属不明或跨池清单不一致", observations[0].ID))
			continue
		}
		live = append(live, owner)
	}
	slices.SortFunc(live, func(a, b Machine) int { return cmp.Or(cmp.Compare(a.Pool, b.Pool), cmp.Compare(a.ID, b.ID)) })
	return live, errors.Join(failures...)
}

func uniqueOwner(observations []Machine) (Machine, bool) {
	first := observations[0]
	var owner Machine
	for _, m := range observations {
		if m.Name != first.Name || !m.CreatedAt.Equal(first.CreatedAt) || !sameTags(m.Tags, first.Tags) {
			return Machine{}, false
		}
		if m.OutsidePool {
			continue
		}
		if owner.Pool != "" && owner.Pool != m.Pool {
			return Machine{}, false
		}
		owner = m
	}
	return owner, owner.Pool != ""
}

// 标签是集合；不同请求的返回顺序不受保证。常见的相同顺序不分配额外切片。
func sameTags(a, b []string) bool {
	return slices.Equal(a, b) || (len(a) == len(b) && slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b))))
}
