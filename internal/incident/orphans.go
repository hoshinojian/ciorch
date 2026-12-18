package incident

import (
	"context"
	"fmt"

	"github.com/hoshinojian/ciorch/internal/decide"
	"github.com/hoshinojian/ciorch/internal/machine"
)

// 独立于业务仓的事故键，不能被仓库 Tick 或人工关单复位误选。
const orphanScope = "@orphan"

// ReportOrphans 只记录与通知，没有回收动作。返回是否需要持久化。
// 关闭告警后以完整清单中的一次消失为界，避免每轮重新打开同一张单。
func (m *Manager) ReportOrphans(ctx context.Context, machines []machine.Machine, complete bool) bool {
	seen := make(map[string]bool, len(machines))
	changed := false
	for _, mc := range machines {
		if ctx.Err() != nil {
			return changed
		}
		subject := mc.Pool + "/" + mc.ID
		seen[subject] = true
		m.mu.Lock()
		prev := m.incidents[Key{orphanScope, "J", subject}]
		notified := prev != nil && prev.OrphanPresent && prev.State != StateDetected &&
			(prev.State == StateResolved || prev.IssueNumber != 0 || m.Opt.OrphanIssueRepo == "" || m.DryRun)
		m.mu.Unlock()
		if notified {
			continue
		}
		a := decide.Action{Kind: decide.ActIncident, IncidentType: "J", IncidentKey: subject,
			Reason: fmt.Sprintf("池 %s 的实例 %s 带有 ciorch 标签，未找到对应的仓库标签。", mc.Pool, mc.ID)}
		if err := m.Handle(ctx, orphanScope, a); err != nil {
			m.Log.Printf("[orphan] %s 告警失败: %v", subject, err)
		}
		changed = true
	}
	if !complete || ctx.Err() != nil {
		return changed
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, inc := range m.incidents {
		if inc.Type != "J" || !inc.OrphanPresent || seen[inc.Subject] {
			continue
		}
		inc.OrphanPresent = false
		// 真实 issue 一律等待人关闭。本地记录在完整扫描确认消失后收尾。
		if inc.IssueNumber == 0 || inc.State == StateDetected {
			inc.State = StateResolved
			inc.ResolvedAt = m.Now()
		}
		changed = true
	}
	return changed
}
