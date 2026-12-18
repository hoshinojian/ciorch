// Package incident 是事故管线（REDESIGN §3.10）：状态机、去重、issue 读写、
// incidents.jsonl、人工介入入口。诊断（LLM）与白名单动作在 verdict.go/actions
// 相关文件扩展（阶段 5 后续 PR）；本文件先落状态机骨架与 issue 规范。
//
// 固定逻辑（场景矩阵）先于本模块执行；本模块是"固定逻辑修不好"或"需要
// 告知"时的第二层。A/B/C 单次发生且被固定逻辑修好的：不开 issue、只写
// incidents.jsonl 并计数（NoteRemedy 入口）。
package incident

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hoshinojian/ciorch/internal/decide"
	"github.com/hoshinojian/ciorch/internal/githubapp"
	"github.com/hoshinojian/ciorch/internal/state"
)

// 状态机（§3.10.1）。diagnosing 之后的 acting/verifying 由诊断 PR 接上。
const (
	StateDetected     = "detected"
	StateDiagnosing   = "diagnosing"
	StateActing       = "acting"
	StateVerifying    = "verifying"
	StateWaitingHuman = "waiting-human"
	StateResolved     = "resolved"
)

// reuseWindow 是同键事故复用 issue 的时间窗（§3.10.1：24h）。
const reuseWindow = 24 * time.Hour

// quietRoundsToResolve 是"判据不再成立且稳定"的轮数（§3.10.1：稳定 2 轮）。
const quietRoundsToResolve = 2

// maxCommentChars 是单条 issue 评论上限（§3.10.2：60000，超长截断保留末尾）。
const maxCommentChars = 60000

// timelineKeep 是时间线保留条数（§3.10.2 正文：最近 20 条）。
const timelineKeep = 20

// scenarioNames 场景代码 → 中文名（issue 标题）。
var scenarioNames = map[string]string{
	"A": "runner 假活", "B": "冷启失败", "C": "掉线", "D": "job 卡死",
	"E": "label 不匹配", "F": "配额不足", "G": "外部 runner 假活",
	"H": "观察失败", "I": "建机报错", "J": "孤儿机器",
}

// ScenarioName 返回场景中文名（未知代码原样返回）。
func ScenarioName(code string) string {
	if n, ok := scenarioNames[code]; ok {
		return n
	}
	return code
}

// Key 是事故键：(仓, 场景类型, 主体)。
type Key struct {
	Repo    string
	Type    string
	Subject string
}

// Incident 是一条事故的跨轮记录（持久化形态同结构）。
type Incident struct {
	Repo, Type, Subject string
	State               string // 上述状态常量
	IssueNumber         int64  // 复用的 issue（0=未开）
	OrphanPresent       bool   `json:"orphan_present,omitempty"`
	IssueRepo           string // issue 所在仓（issue_repo 改投）
	FirstSeen           time.Time
	LastSeen            time.Time
	ResolvedAt          time.Time
	QuietRounds         int             // Tick 累计的连续未复发轮数
	LLMRounds           int             // 已用诊断轮次
	PreviousRounds      []previousRound // 历轮结论与动作结果（下一轮证据的一部分）

	// 仅本进程使用。报告轮不算恢复轮，重启后须重新观察。
	reported    bool
	opening     bool
	closing     bool
	interrupted bool
}

// Entry 是时间线一条（observe | action | result）。
type Entry struct {
	T      time.Time
	Event  string
	Detail string
}

// IssuesAPI 是事故模块需要的 GitHub issue 能力（*githubapp.Client 实现）。
type IssuesAPI interface {
	EnsureLabels(ctx context.Context, repo string, labels []string) error
	CreateIssue(ctx context.Context, repo, title, body string, labels []string) (githubapp.Issue, error)
	AddIssueComment(ctx context.Context, repo string, number int64, body string) error
	AddIssueLabels(ctx context.Context, repo string, number int64, labels []string) error
	CloseIssue(ctx context.Context, repo string, number int64) error
	ReopenIssue(ctx context.Context, repo string, number int64) error
}

// Options 是 Manager 的配置。
type Options struct {
	MaintainerLogin   string
	OrphanIssueRepo   string
	IssueRepoOf       func(repo string) string // 空 = 在本仓开（§3.3 issue_repo）
	MaxLLMPerIncident int                      // 默认 3（§3.10.4）
	MaxLLMPerDay      int                      // 默认 20
	// PoolsOf 返回该仓 profile.pools（switch_pool 白名单校验；装配层注入）。
	PoolsOf func(repo string) []string
}

// Manager 是事故模块入口（engine.OnIncident 接 Handle；daemon 每轮接 Tick）。
type Manager struct {
	Issues IssuesAPI
	Exec   Executor
	Opt    Options
	Now    func() time.Time
	Log    *log.Logger
	// LLM 是诊断客户端（nil = 不诊断：diagnosing 停留至安静恢复）。
	LLM LLMClient
	// Evidence 是诊断材料采集面（nil = 无证据，诊断不可用）。
	Evidence EvidenceSource
	// DryRun（shadow）：只记日志与 jsonl，不开 issue、不调 LLM、不执行动作。
	DryRun bool

	mu        sync.Mutex
	incidents map[Key]*Incident
	timeline  map[string][]Entry  // repo → 最近 timelineKeep 条
	remedies  map[Key][]time.Time // 近 24h 固定逻辑补救时刻（独立于事故记录——补救不开 issue，不能污染 24h issue 复用判定）
	jsonlPath string

	llmDayUTC   string // 每日 LLM 调用计数（§3.10.4 限额；持久化）
	llmDayCount int
}

// New 构造。stateDir 为空则不落 jsonl（测试用）。
func New(issues IssuesAPI, exec Executor, opt Options, stateDir string, lg *log.Logger) *Manager {
	if lg == nil {
		lg = log.New(os.Stderr, "", log.LstdFlags)
	}
	if opt.MaxLLMPerIncident == 0 {
		opt.MaxLLMPerIncident = 3
	}
	if opt.MaxLLMPerDay == 0 {
		opt.MaxLLMPerDay = 20
	}
	m := &Manager{
		Issues: issues, Exec: exec, Opt: opt, Log: lg,
		Now:       time.Now,
		incidents: map[Key]*Incident{},
		timeline:  map[string][]Entry{},
		remedies:  map[Key][]time.Time{},
	}
	if stateDir != "" {
		m.jsonlPath = filepath.Join(stateDir, "incidents.jsonl")
	}
	return m
}

// Handle 处理一条事故动作（engine.OnIncident 入口）。
// 去重（shadow 教训：场景 H 每轮重发）：同键活跃事故只更新 LastSeen/时间线，
// 不重复开 issue、不重复推进状态机。
func (m *Manager) Handle(ctx context.Context, repo string, a decide.Action) error {
	if a.IncidentType == "" {
		return fmt.Errorf("事故动作缺场景类型：%+v", a)
	}
	orphan := a.IncidentType == "J"
	if orphan {
		repo = orphanScope
	}
	key := Key{Repo: repo, Type: a.IncidentType, Subject: a.IncidentKey}
	now := m.Now()
	issueRepo := repo
	if orphan {
		issueRepo = m.Opt.OrphanIssueRepo
	} else if m.Opt.IssueRepoOf != nil {
		if r := m.Opt.IssueRepoOf(repo); r != "" {
			issueRepo = r
		}
	}
	m.mu.Lock()
	m.note(repo, "observe", fmt.Sprintf("事故 %s/%s：%s", a.IncidentType, a.IncidentKey, a.Reason))
	inc := m.incidents[key]
	if orphan && inc != nil && inc.State == StateResolved && inc.OrphanPresent {
		m.mu.Unlock()
		return nil // 同一台机器被人确认后，必须先确认消失才能再次告警
	}
	localOnly := orphan && inc != nil && inc.State == StateWaitingHuman && inc.IssueNumber == 0 && issueRepo != "" && !m.DryRun
	if inc != nil && !localOnly && inc.State != StateResolved && (inc.State != StateDetected || inc.opening) {
		if orphan {
			inc.OrphanPresent = true
		}
		inc.reported = true
		inc.LastSeen = now
		inc.QuietRounds = 0
		m.mu.Unlock()
		return nil // 活跃事故去重：连续每轮重发只算一次
	}
	// 每次新事故使用独立记录。旧诊断结果不能改写复发后的状态。
	previous := inc
	reuse := previous != nil && previous.IssueNumber != 0 && previous.IssueRepo == issueRepo && (previous.State == StateDetected || now.Sub(previous.ResolvedAt) <= reuseWindow)
	inc = &Incident{Repo: repo, Type: a.IncidentType, Subject: a.IncidentKey, FirstSeen: now, LastSeen: now, State: StateDetected, reported: true, opening: true, IssueRepo: issueRepo, OrphanPresent: orphan}
	if reuse {
		inc.IssueNumber = previous.IssueNumber
	}
	m.incidents[key] = inc
	m.mu.Unlock()
	// 同键并发调用只允许一次在途开单。失败后保留 detected，下一次报告可重试。
	defer func() {
		m.mu.Lock()
		inc.opening = false
		m.mu.Unlock()
	}()

	if m.DryRun || (orphan && issueRepo == "") {
		m.Log.Printf("[incident][%s] 本地记录 %s/%s（不开 issue）：%s", repo, a.IncidentType, a.IncidentKey, a.Reason)
		m.appendJSONL(now, repo, a.IncidentType, a.IncidentKey, "detected", a.Reason)
		m.mu.Lock()
		if orphan {
			inc.State = StateWaitingHuman
		} else {
			inc.State = StateDiagnosing
		}
		m.mu.Unlock()
		return nil
	}

	title := fmt.Sprintf("[ciorch] %s：%s（%s）", ScenarioName(a.IncidentType), a.IncidentKey, repo)
	labels := []string{"ciorch", "ciorch:" + strings.ToLower(a.IncidentType)}

	if reuse {
		// 同键 24h 内再次出现：复用 issue（reopen + 追加评论），不开新的
		if err := m.Issues.ReopenIssue(ctx, issueRepo, inc.IssueNumber); err != nil {
			return fmt.Errorf("重开 issue #%d: %w", inc.IssueNumber, err)
		}
		m.comment(ctx, inc, "同键事故在 24 小时内再次出现，复用本 issue。\n\n"+a.Reason)
	} else {
		if err := m.Issues.EnsureLabels(ctx, issueRepo, labels); err != nil {
			m.Log.Printf("[incident][%s] 补建标签失败: %v", repo, err)
		}
		is, err := m.Issues.CreateIssue(ctx, issueRepo, title, m.issueBody(inc, a.Reason), labels)
		if err != nil {
			return fmt.Errorf("开 issue: %w", err)
		}
		m.mu.Lock()
		inc.IssueNumber = is.Number
		m.mu.Unlock()
	}
	m.appendJSONL(now, repo, a.IncidentType, a.IncidentKey, "opened", a.Reason)
	m.mu.Lock()
	notifyHuman := orphan && inc.State == StateDetected
	if notifyHuman {
		inc.State = StateWaitingHuman
	} else if inc.State == StateDetected {
		inc.State = StateDiagnosing
	}
	m.mu.Unlock()
	if notifyHuman {
		m.enterWaitingHuman(ctx, inc, "这台机器没有已配置仓库的归属标签。", "请核对所属仓库和计费状态。编排器不会自动回收这台机器。")
	}
	m.Log.Printf("[incident][%s] %s 已开 issue #%d（%s）", repo, title, inc.IssueNumber, issueRepo)
	return nil
}

// HasActive 判断仓库是否仍有未结事故，供守护进程选择轮询间隔。
func (m *Manager) HasActive(repo string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, inc := range m.incidents {
		if inc.Repo == repo && inc.State != StateResolved {
			return true
		}
	}
	return false
}

// Tick 由每仓的轮询协程在观察结束后调用。先判定是否仍有故障，再推进至多一轮诊断。
// 模型调用、issue 操作与执行面均在锁外进行。
func (m *Manager) Tick(ctx context.Context, repo string) {
	if ctx.Err() != nil || !m.HasActive(repo) {
		return
	}
	now := m.Now()
	var st decide.RepoState
	incomplete := false
	if m.Evidence != nil {
		obs, ok := m.Evidence.Obs(repo)
		incomplete = !ok || !obs.Complete
		st = m.Evidence.RepoState(repo)
	}
	var toResolve, toDiagnose, interrupted, external, retryOpen []*Incident
	m.mu.Lock()
	for _, inc := range m.incidents {
		if inc.Repo != repo || inc.State == StateResolved || inc.State == StateWaitingHuman || inc.opening || inc.closing {
			continue
		}
		if inc.interrupted {
			inc.interrupted = false
			inc.State = StateWaitingHuman
			interrupted = append(interrupted, inc)
			continue
		}
		if inc.State == StateActing {
			continue
		}
		reported := inc.reported
		inc.reported = false
		// H 的判据正是观察失败。其余场景不能仅凭一次缺失的采样重试或关单。
		if incomplete && inc.Type != "H" {
			inc.QuietRounds = 0
			continue
		}
		persistent := inc.Type == "B" && (st.Breaker.State == "open" || st.Breaker.State == "half-open") ||
			inc.Type == "I" && ((inc.Subject == "" && st.CreateFailStreak >= 3) || (inc.Subject != "" && st.PendingCreate.Key == inc.Subject)) || inc.Type == "H" && incomplete
		if reported || persistent {
			inc.QuietRounds = 0
			if inc.State == StateDetected {
				if !reported {
					retryOpen = append(retryOpen, inc)
				}
				continue
			}
			if m.DryRun {
				continue
			}
			if inc.Type == "G" {
				inc.State = StateWaitingHuman
				external = append(external, inc)
				continue
			}
			if m.LLM != nil {
				inc.State = StateDiagnosing
				toDiagnose = append(toDiagnose, inc)
			}
			continue
		}
		inc.QuietRounds++
		if inc.QuietRounds >= quietRoundsToResolve {
			inc.closing = true
			toResolve = append(toResolve, inc)
		}
	}
	m.mu.Unlock()
	for _, inc := range retryOpen {
		if err := m.Handle(ctx, repo, decide.Action{IncidentType: inc.Type, IncidentKey: inc.Subject, Reason: "故障仍在，重试开单"}); err != nil {
			m.Log.Printf("[incident][%s] 重试开单失败: %v", repo, err)
		}
	}
	for _, inc := range interrupted {
		m.enterWaitingHuman(ctx, inc, "守护进程重启时动作尚未确认，请核对执行结果。", "")
	}
	for _, inc := range external {
		m.enterWaitingHuman(ctx, inc, "外部 runner 不归本编排器管理，请人工确认。", "")
	}
	for _, inc := range toDiagnose {
		if ctx.Err() != nil {
			break
		}
		m.diagnoseRound(ctx, inc, now)
	}
	for _, inc := range toResolve {
		basis := fmt.Sprintf("判据连续 %d 轮未再出现（场景 %s/%s）", quietRoundsToResolve, inc.Type, inc.Subject)
		// 关单期间快照仍为活动状态。失败时保留安静轮数，下轮重新判断后再试。
		var closeErr error
		if !m.DryRun && inc.IssueNumber != 0 {
			closeErr = m.Issues.CloseIssue(ctx, inc.IssueRepo, inc.IssueNumber)
		}
		m.mu.Lock()
		inc.closing = false
		if closeErr != nil && inc.State != StateResolved {
			m.mu.Unlock()
			m.Log.Printf("[incident][%s] 关 issue #%d 失败: %v", repo, inc.IssueNumber, closeErr)
			continue
		}
		inc.State = StateResolved
		inc.ResolvedAt = now
		m.mu.Unlock()
		if m.DryRun {
			m.Log.Printf("[incident][%s] dry-run 已恢复：%s", repo, basis)
		} else if inc.IssueNumber != 0 {
			m.comment(ctx, inc, "已恢复："+basis)
			m.Log.Printf("[incident][%s] 事故 %s/%s 已恢复并关闭 issue #%d", repo, inc.Type, inc.Subject, inc.IssueNumber)
		}
		m.appendJSONL(now, repo, inc.Type, inc.Subject, "resolved", basis)
	}
}

// NoteRemedy 记录固定逻辑的自动补救（A/B/C 单次发生且修好：不开 issue、
// 只写 incidents.jsonl 并计数；§3.10.1）。计数独立于事故记录——补救不建
// Incident（否则会误触发"24h 内复用 issue"，而它从没开过 issue）。
func (m *Manager) NoteRemedy(repo, scenario, subject, detail string) {
	now := m.Now()
	key := Key{Repo: repo, Type: scenario, Subject: subject}
	m.mu.Lock()
	m.remedies[key] = pruneTimes(append(m.remedies[key], now), now)
	m.note(repo, "result", "固定逻辑补救 "+scenario+"/"+subject+"："+detail)
	m.mu.Unlock()
	m.appendJSONL(now, repo, scenario, subject, "remedy", detail)
}

// remedyCount 返回该键近 24h 的补救次数（issue 正文用）。
func (m *Manager) remedyCount(key Key) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(pruneTimes(m.remedies[key], m.Now()))
}

func pruneTimes(ts []time.Time, now time.Time) []time.Time {
	out := ts[:0]
	for _, t := range ts {
		if now.Sub(t) <= reuseWindow {
			out = append(out, t)
		}
	}
	return out
}

// HumanResolved 人工关闭 issue 后的入口（webhook issues.closed → server 调用；
// §3.10.6）：事故 resolved + 清熔断/解除 pause/CreateFailStreak=0。
// repo 参数是 issue 所在仓（配置了 issue_repo 时是改投仓，不是托管仓）；
// 只处理仍活跃的事故——编排器自己关闭（自动恢复）触发的同名 webhook 会
// 看到事故已是 resolved，此处直接忽略，不会误清熔断。
func (m *Manager) HumanResolved(repo string, issueNumber int64) {
	now := m.Now()
	m.mu.Lock()
	var hit *Incident
	for _, inc := range m.incidents {
		// 事故 issue 开在 IssueRepo（为空 = 托管仓本身）
		at := inc.IssueRepo
		if at == "" {
			at = inc.Repo
		}
		if at == repo && inc.IssueNumber == issueNumber {
			hit = inc
			break
		}
	}
	if hit == nil {
		m.mu.Unlock()
		m.Log.Printf("[incident][%s] issue #%d 无对应事故（已清理或他因关闭）", repo, issueNumber)
		return
	}
	if hit.closing {
		// 关闭请求还在途时，webhook 可能先于 HTTP 响应返回。
		hit.State = StateResolved
		hit.ResolvedAt = now
		m.mu.Unlock()
		return
	}
	if hit.State == StateResolved {
		m.mu.Unlock()
		// 自动恢复（或此前的人工关闭）已处理过；编排器自己关 issue 引发的
		// webhook 走到这里——不算人工介入，不动熔断/退避/pause
		m.Log.Printf("[incident][%s] issue #%d 对应事故已是 resolved，忽略（自动关闭回声）", repo, issueNumber)
		return
	}
	hit.State = StateResolved
	hit.ResolvedAt = now
	m.mu.Unlock()
	if hit.Type != "J" && m.Exec != nil {
		m.Exec.HumanCleared(hit.Repo, hit.Type, hit.Subject) // 清托管仓（issue 可能开在改投仓）
	}
	m.appendJSONL(now, hit.Repo, hit.Type, hit.Subject, "human", fmt.Sprintf("人工关闭 issue #%d（issue 仓 %s）", issueNumber, repo))
	m.Log.Printf("[incident][%s] 人工关闭 issue #%d（%s）→ 事故 %s/%s resolved", hit.Repo, issueNumber, repo, hit.Type, hit.Subject)
}

// Note 向时间线追加一条（daemon 每轮摘要、engine 动作结果由装配层喂入）。
func (m *Manager) Note(repo, event, detail string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.note(repo, event, detail)
}

func (m *Manager) note(repo, event, detail string) {
	m.timeline[repo] = append(m.timeline[repo], Entry{T: m.Now(), Event: event, Detail: detail})
	if len(m.timeline[repo]) > timelineKeep {
		m.timeline[repo] = m.timeline[repo][len(m.timeline[repo])-timelineKeep:]
	}
}

// Snapshot/Restore：事故表持久化（daemon state.json；§3.12）。
func (m *Manager) Snapshot() []Incident {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Incident, 0, len(m.incidents))
	for _, inc := range m.incidents {
		out = append(out, *inc)
	}
	return out
}

func (m *Manager) Restore(incs []Incident) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range incs {
		inc := incs[i]
		inc.reported, inc.opening, inc.closing = false, false, false
		inc.interrupted = inc.State == StateActing
		m.incidents[Key{inc.Repo, inc.Type, inc.Subject}] = &inc
	}
}

// comment 追加评论（60K 截断保留末尾，§3.10.2）。
func (m *Manager) comment(ctx context.Context, inc *Incident, body string) {
	if inc.IssueNumber == 0 {
		return
	}
	if n := len([]rune(body)); n > maxCommentChars {
		r := []rune(body)
		cut := fmt.Sprintf("\n\n…（前 %d 字符已截断，保留末尾）\n", n-maxCommentChars)
		body = cut + string(r[n-maxCommentChars:])
	}
	if err := m.Issues.AddIssueComment(ctx, inc.IssueRepo, inc.IssueNumber, body); err != nil {
		m.Log.Printf("[incident][%s] 评论 issue #%d 失败: %v", inc.Repo, inc.IssueNumber, err)
	}
}

// issueBody 正文模板（§3.10.2 四段：发生了什么+影响 / 时间线 / 固定逻辑处置 / 下一步）。
func (m *Manager) issueBody(inc *Incident, reason string) string {
	m.mu.Lock()
	tl := append([]Entry(nil), m.timeline[inc.Repo]...)
	m.mu.Unlock()
	var b strings.Builder
	fmt.Fprintf(&b, "## 发生了什么\n\n%s：%s（%s）\n\n%s\n\n", ScenarioName(inc.Type), inc.Subject, inc.Repo, reason)
	b.WriteString("## 时间线（最近 20 条相关观察与动作）\n\n| 时间 | 事件 | 详情 |\n|---|---|---|\n")
	for i := len(tl) - 1; i >= 0 && i >= len(tl)-timelineKeep; i-- {
		e := tl[i]
		fmt.Fprintf(&b, "| %s | %s | %s |\n", e.T.Format("01-02 15:04:05"), e.Event, strings.ReplaceAll(e.Detail, "|", "\\|"))
	}
	b.WriteString("\n## 固定逻辑已做的处置\n\n（见时间线 action/result 条目；补救计数：" +
		fmt.Sprintf("场景 %s 近 24h 固定逻辑补救 %d 次）\n", inc.Type, m.remedyCount(Key{inc.Repo, inc.Type, inc.Subject})))
	b.WriteString("\n## 下一步\n\n")
	switch {
	case inc.Type == "G" || inc.Type == "J":
		b.WriteString("等待维护者人工确认。\n")
	case m.LLM == nil:
		b.WriteString("未配置模型诊断，将继续观察故障是否恢复。\n")
	default:
		b.WriteString("正在调用大模型诊断（结论将追加为评论）。\n")
	}
	return b.String()
}

// appendJSONL 追加事故日志（state_dir/incidents.jsonl，§3.12；失败只记日志）。
func (m *Manager) appendJSONL(t time.Time, repo, typ, subject, event, detail string) {
	if m.jsonlPath == "" {
		return
	}
	rec := struct {
		T       time.Time `json:"t"`
		Repo    string    `json:"repo"`
		Type    string    `json:"type"`
		Subject string    `json:"subject"`
		Event   string    `json:"event"`
		Detail  string    `json:"detail"`
	}{t, repo, typ, subject, event, detail}
	line, err := json.Marshal(rec)
	if err != nil {
		m.Log.Printf("[incident] 编码 jsonl 失败: %v", err)
		return
	}
	if err := state.AppendLine(m.jsonlPath, string(line)); err != nil {
		m.Log.Printf("[incident] 写 jsonl 失败: %v", err)
	}
}
