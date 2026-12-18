package machine

import (
	"errors"
	"slices"
	"time"
)

// ErrCreateUnknown 表示请求可能已被受理。观察到目标或人工核对前不可重试。
var ErrCreateUnknown = errors.New("建机结果未知")

// PendingCreate 是尚未确认的单次提交，随仓状态持久化，跨日也不能遗忘。
type PendingCreate struct {
	Pool, Name, Key string // Key 同时是本次提交的云端标记和事故键
	Since           time.Time
	HourlyCost      float64
}

// Matches 避免把清单里残留的同名旧实例当成丢失回执的新机。
func (p PendingCreate) Matches(m Machine) bool {
	return m.ID != "" && m.Pool == p.Pool && m.Name == p.Name && slices.Contains(m.Tags, p.Key)
}
