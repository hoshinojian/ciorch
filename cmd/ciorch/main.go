// ciorch 是 CI 执行面编排器（设计见 docs/REDESIGN.md）。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hoshinojian/ciorch/internal/budget"
	"github.com/hoshinojian/ciorch/internal/config"
	"github.com/hoshinojian/ciorch/internal/daemon"
	"github.com/hoshinojian/ciorch/internal/decide"
	"github.com/hoshinojian/ciorch/internal/engine"
	"github.com/hoshinojian/ciorch/internal/githubapp"
	"github.com/hoshinojian/ciorch/internal/incident"
	"github.com/hoshinojian/ciorch/internal/llm"
	"github.com/hoshinojian/ciorch/internal/machine"
	// 装配层负责注册提供商实现（Registry 经 init 注册；不 import 则不注册）
	"github.com/hoshinojian/ciorch/internal/observe"
	_ "github.com/hoshinojian/ciorch/internal/provider/vpsctl"
	"github.com/hoshinojian/ciorch/internal/server"
	"github.com/hoshinojian/ciorch/internal/stats"
)

const defaultConfigPath = "/etc/ciorch/ciorch.json"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "ciorch:", err)
		os.Exit(1)
	}
}

// parsedArgs 是 parseArgs 的产物：全局 -config 已剥离，rest 首元素为子命令。
type parsedArgs struct {
	configPath string
	sub        string
	subArgs    []string
}

// parseArgs 解析全局 -config（允许出现在子命令前后，支持 -config=path 与
// -config path 两种形式）并定位子命令。无子命令（含只有全局 flag）返回错误，
// 不 panic——审查修正 3：`ciorch -config x` 曾 index out of range。
func parseArgs(args []string) (parsedArgs, error) {
	var configPath string
	rest := append([]string{}, args...)
	for i := 0; i < len(rest); i++ {
		a := rest[i]
		switch {
		case strings.HasPrefix(a, "-config="):
			configPath = strings.TrimPrefix(a, "-config=")
			rest = append(append([]string{}, rest[:i]...), rest[i+1:]...)
		case a == "-config" && i+1 < len(rest):
			configPath = rest[i+1]
			rest = append(append([]string{}, rest[:i]...), rest[i+2:]...)
		default:
			continue
		}
		break
	}
	if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
		return parsedArgs{}, fmt.Errorf("缺少子命令（可用：stats）")
	}
	return parsedArgs{configPath: configPath, sub: rest[0], subArgs: rest[1:]}, nil
}

func run(args []string) error {
	pa, err := parseArgs(args)
	if err != nil {
		usage()
		return err
	}

	fs := flag.NewFlagSet(pa.sub, flag.ContinueOnError)
	fs.StringVar(&pa.configPath, "config", pa.configPath, "配置文件路径（默认 "+defaultConfigPath+"）")
	var token, repoFilter, sinceStr string
	var dryRun bool
	fs.StringVar(&token, "token", "", "GitHub token（也可 CIORCH_TOKEN / token_file / gh auth token）")
	fs.StringVar(&repoFilter, "repo", "", "只统计该仓（owner/name，须在配置内）")
	fs.StringVar(&sinceStr, "since", "7d", "统计窗口（如 7d / 168h / 720h）")
	fs.BoolVar(&dryRun, "dry-run", false, "daemon：只观察与决策，不执行（shadow 模式）")
	if err := fs.Parse(pa.subArgs); err != nil {
		return err
	}
	if pa.configPath == "" {
		pa.configPath = defaultConfigPath
	}

	switch pa.sub {
	case "stats":
		return cmdStats(pa.configPath, token, repoFilter, sinceStr)
	case "plan":
		return cmdPlan(pa.configPath, token, repoFilter)
	case "status":
		return cmdStatus(pa.configPath, token, repoFilter)
	case "daemon":
		return cmdDaemon(pa.configPath, token, dryRun)
	default:
		usage()
		return fmt.Errorf("未知子命令 %q", pa.sub)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `ciorch — CI 执行面编排器

用法:
  ciorch [-config path] stats [-repo owner/name] [-since 7d] [-token <tok>]
  ciorch [-config path] plan   [-repo owner/name]          观察+决策，打印本轮动作（不执行）
  ciorch [-config path] status [-repo owner/name]          观察并打印各仓 Q/I/P/N 与机器
  ciorch [-config path] daemon [-dry-run]                  守护循环（-dry-run 只观察决策）
`)
}

// runtime 是 wiring 的产物（daemon/plan/status 共用）。
type runtime struct {
	gh        *githubapp.Client
	collector *observe.Collector
	engine    *engine.Engine
	providers map[string]machine.Provider
	poolCaps  map[string]int
	hints     map[string]float64
	poolOf    observe.PoolOf
	incidents *incident.Manager
}

// incidentEvidence 是 incident.EvidenceSource 的装配实现：观察快照/决策状态
// 取自 engine，机器诊断走 ssh，日志与重跑判定走 githubapp（全部确定性代码）。
type incidentEvidence struct {
	eng *engine.Engine
	ssh sshx
	gh  rerunFace
	cfg *config.Config
}

// rerunFace 是证据需要的 GitHub 能力（*githubapp.Client 实现）。
type rerunFace interface {
	GetJobLog(ctx context.Context, repo string, jobID int64) ([]byte, error)
	ListRuns(ctx context.Context, repo string, since time.Time) ([]githubapp.Run, error)
	ListJobs(ctx context.Context, repo string, runID int64) ([]githubapp.Job, error)
}

func (e incidentEvidence) Obs(repo string) (observe.Obs, bool) {
	obs := e.eng.LastObsOf(repo)
	return obs, !obs.Now.IsZero()
}

func (e incidentEvidence) RepoState(repo string) decide.RepoState {
	return e.eng.RepoSnapshot(repo)
}

func (e incidentEvidence) MachineDiag(ctx context.Context, repo, machineName string) json.RawMessage {
	obs := e.eng.LastObsOf(repo)
	addr := ""
	for _, m := range obs.Machines {
		if m.Name == machineName {
			addr = m.Addr
			break
		}
	}
	if addr == "" {
		return json.RawMessage(`{"error":"机器不在观察快照里"}`)
	}
	out, err := e.ssh.Diag(ctx, addr)
	if err != nil {
		return json.RawMessage(`{"error":` + strconv.Quote(err.Error()) + `}`)
	}
	return json.RawMessage(out)
}

func (e incidentEvidence) JobLogTail(ctx context.Context, repo string, jobID int64) string {
	raw, err := e.gh.GetJobLog(ctx, repo, jobID)
	if err != nil {
		return ""
	}
	const max = 32 << 10
	if len(raw) > max {
		raw = raw[len(raw)-max:]
	}
	return string(raw)
}

// rerunFeatures 是 rerun_failed_jobs 的日志特征（§3.10.5）。
var rerunFeatures = []string{"lost communication", "shutdown signal", "The operation was canceled"}

func (e incidentEvidence) RerunnableRuns(ctx context.Context, repo string) map[int64]bool {
	out := map[int64]bool{}
	runs, err := e.gh.ListRuns(ctx, repo, time.Now().Add(-24*time.Hour))
	if err != nil {
		return out
	}
	checked := 0
	for _, r := range runs {
		if ctx.Err() != nil || checked >= 5 { // 证据采集的确定性上限（日志拉取较贵）
			break
		}
		if r.Status != "completed" {
			continue // 只看已完结 run；是否失败由 job conclusion 判断
		}
		jobs, err := e.gh.ListJobs(ctx, repo, r.ID)
		if err != nil {
			continue
		}
		for _, j := range jobs {
			if j.Conclusion != "failure" {
				continue
			}
			checked++
			raw, err := e.gh.GetJobLog(ctx, repo, j.ID)
			if err != nil {
				break // 下载失败也算一次，不再尝试同一个 run 的其他 job
			}
			tail := string(raw)
			if len(tail) > 64<<10 {
				tail = tail[len(tail)-64<<10:]
			}
			for _, f := range rerunFeatures {
				if strings.Contains(tail, f) {
					out[r.ID] = true
					break
				}
			}
			break // 每 run 只查首个失败 job
		}
	}
	return out
}

// ghClient 按配置构造 GitHub 客户端：配了 App 走 App 认证（§3.4.2 生产路径：
// 私钥 PEM 加载，按仓铸 installation token），否则走 token 解析链（开发备选）。
// stats 也走这里——编排器机器上没有 gh，不能依赖 gh auth token 兜底。
func ghClient(cfg *config.Config, token string) (*githubapp.Client, error) {
	if cfg.GitHubApp.AppID != 0 && cfg.GitHubApp.PrivateKeyFile != "" {
		pem, err := os.ReadFile(cfg.GitHubApp.PrivateKeyFile)
		if err != nil {
			return nil, fmt.Errorf("读 App 私钥: %w", err)
		}
		key, err := githubapp.ParseRSAPrivateKeyFromPEM(pem)
		if err != nil {
			return nil, fmt.Errorf("解析 App 私钥（应为 PKCS#1/PKCS#8 PEM）: %w", err)
		}
		return githubapp.NewAppClient(githubapp.NewAppAuth(cfg.GitHubApp.AppID, key)), nil
	}
	tok, err := config.ResolveToken(cfg, token, func() (string, error) {
		return githubapp.GHToken(context.Background(), "gh", nil)
	})
	if err != nil {
		return nil, err
	}
	return githubapp.NewClient(tok), nil
}

// wiring 组装真实客户端与执行面：按配置的 pools 从 Registry 构造各池
// Provider（vpsctl 实现经 init 注册），profile→池解析 = profile.pools[0]
// （长度 1 由 config 校验强制）。readOnly（plan/status/daemon -dry-run）
// 时事故模块同为 DryRun：engine 的 dry-run 分支仍会 fireIncident，不置位
// 就会真开 issue、真调 LLM、真执行 LLM 动作。
func wiring(cfg *config.Config, token string, readOnly bool) (*runtime, error) {
	rt := &runtime{}
	gh, err := ghClient(cfg, token)
	if err != nil {
		return nil, err
	}
	rt.gh = gh
	rt.providers = map[string]machine.Provider{}
	rt.poolCaps = map[string]int{}
	rt.hints = map[string]float64{}
	for name, pc := range cfg.Pools {
		p, err := machine.New(pc.Provider, name, pc.Raw, machine.Env{StateDir: cfg.StateDir})
		if err != nil {
			return nil, err
		}
		rt.providers[name] = p
		rt.poolCaps[name] = pc.MaxMachines
		if ch, ok := p.(machine.CostHinter); ok {
			rt.hints[name] = ch.HourlyCostHint()
		}
	}
	rt.poolOf = func(r config.RepoEntry, p config.Profile) observe.Pool {
		pn := cfg.PoolNameOf(p)
		return observe.Pool{Name: pn, Provider: rt.providers[pn]}
	}
	rt.collector = &observe.Collector{GH: rt.gh, PoolOf: rt.poolOf, Cache: observe.NewJobCache()}
	rt.engine = engine.New(cfg, rt.gh, rt.providers, rt.poolOf, sshx{keyFile: cfg.SSHPrivateKeyFile}, engine.CloudInitRenderer{Agent: cfg.MachineAgent}, log.Default())
	rt.engine.SetCollector(rt.collector)
	incidentCfg := *cfg
	incidentCfg.StateDir = cfg.RuntimeDir(readOnly)
	rt.incidents = wireIncidents(&incidentCfg, rt)
	rt.incidents.DryRun = readOnly
	return rt, nil
}

// wireIncidents 构造事故模块（§3.10）：issue API + LLM（key 未配置则诊断禁用，
// 事故照常开 issue/安静恢复）+ 执行面 + 证据源；接 engine 的 OnIncident/OnRemedy。
func wireIncidents(cfg *config.Config, rt *runtime) *incident.Manager {
	mgr := incident.New(rt.gh, rt.engine, incident.Options{
		MaintainerLogin:   cfg.MaintainerLogin,
		OrphanIssueRepo:   cfg.OrphanIssueRepo,
		MaxLLMPerIncident: cfg.LLM.MaxCallsPerIncident,
		MaxLLMPerDay:      cfg.LLM.MaxCallsPerDay,
		IssueRepoOf: func(repo string) string {
			for _, r := range cfg.Repos {
				if r.Repo == repo {
					return r.IssueRepo
				}
			}
			return ""
		},
		PoolsOf: func(repo string) []string {
			for _, r := range cfg.Repos {
				if r.Repo == repo {
					return cfg.Profiles[r.Profile].Pools
				}
			}
			return nil
		},
	}, cfg.StateDir, log.Default())
	if cfg.LLM.APIKeyFile != "" {
		if raw, err := os.ReadFile(cfg.LLM.APIKeyFile); err == nil {
			key := string(bytes.TrimSpace(raw))
			if len(key) > 0 {
				base, model := cfg.LLM.BaseURL, cfg.LLM.Model
				if base == "" {
					base = "https://api.deepseek.com"
				}
				if model == "" {
					model = "deepseek-chat"
				}
				mgr.LLM = &llm.Client{BaseURL: base, Model: model, APIKey: key}
			}
		} else {
			log.Printf("[incident] llm.api_key_file 读取失败——诊断禁用（事故照常开 issue）: %v", err)
		}
	}
	mgr.Evidence = incidentEvidence{eng: rt.engine, ssh: sshx{keyFile: cfg.SSHPrivateKeyFile}, gh: rt.gh, cfg: cfg}
	rt.engine.OnIncident = func(ctx context.Context, repo string, a decide.Action) {
		if err := mgr.Handle(ctx, repo, a); err != nil {
			log.Printf("[incident][%s] 处理失败: %v", repo, err)
		}
	}
	rt.engine.OnRemedy = func(ctx context.Context, repo, scenario, subject, detail string) {
		mgr.NoteRemedy(repo, scenario, subject, detail)
	}
	return mgr
}

func reposOf(cfg *config.Config, repoFilter string) []config.RepoEntry {
	var out []config.RepoEntry
	for _, r := range cfg.Repos {
		if repoFilter == "" || r.Repo == repoFilter {
			out = append(out, r)
		}
	}
	return out
}

func cmdPlan(configPath, token, repoFilter string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	rt, err := wiring(cfg, token, true)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for _, r := range reposOf(cfg, repoFilter) {
		acts, stats, err := rt.engine.Reconcile(ctx, r, true) // dry-run：只决策打印
		if err != nil {
			return err
		}
		fmt.Printf("== %s Q=%d QAge=%v I=%d P=%d N=%d complete=%v，本轮动作 ==\n",
			r.Repo, stats.Q, stats.QAge, stats.I, stats.P, stats.N, stats.Complete)
		if len(acts) == 0 {
			fmt.Println("  （无）")
		}
		for _, a := range acts {
			fmt.Printf("  %-20s %s %s\n", a.Kind, a.DropletName, a.Reason)
		}
	}
	return nil
}

func cmdStatus(configPath, token, repoFilter string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	rt, err := wiring(cfg, token, true)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	for _, r := range reposOf(cfg, repoFilter) {
		obs, err := rt.collector.Collect(ctx, r, cfg.ProfileOf(r))
		if err != nil {
			fmt.Printf("== %s 观察不完整: %v ==\n", r.Repo, err)
		}
		Q, QAge := 0, time.Duration(0)
		for _, j := range obs.Jobs {
			if j.Status == "queued" {
				Q++
				if a := obs.Now.Sub(j.CreatedAt); a > QAge {
					QAge = a
				}
			}
		}
		busy, idle, pending := 0, 0, 0
		for _, r2 := range obs.Runners {
			if r2.Status == "online" {
				if r2.Busy {
					busy++
				} else {
					idle++
				}
			}
		}
		for range obs.Machines {
			pending++
		}
		fmt.Printf("== %s ==\n  Q=%d QAge=%v 空闲runner=%d 忙runner=%d droplet=%d 未匹配排队=%d pending=%d complete=%v\n",
			r.Repo, Q, QAge, idle, busy, pending, len(obs.UnmatchedQueued), obs.PendingJobs, obs.Complete)
		pool := rt.poolOf(r, cfg.ProfileOf(r))
		fmt.Printf("  pool=%s provider=%s\n", pool.Name, pool.Provider.Kind())
		for _, d := range obs.Machines {
			fmt.Printf("  droplet %-32s 创建于 %s\n", d.Name, d.CreatedAt.Format(time.RFC3339))
		}
	}
	return nil
}

func cmdDaemon(configPath, token string, dryRun bool) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	rt, err := wiring(cfg, token, dryRun)
	if err != nil {
		return err
	}
	b := &budget.Budget{MaxMachines: cfg.Global.MaxMachines, DailyBudgetUSD: cfg.Global.DailyBudgetUSD}
	rt.engine.SetGate(budget.NewGate(b, rt.providers, rt.poolCaps, rt.hints)) // 全局+池容量+预算互斥闸门
	d := daemon.New(cfg, rt.engine, b, log.Default())
	d.LowQuota = rt.gh.LowQuota
	d.Usage = rt.gh.SwapUsage  // 每小时用量日志：requests/304/Remaining 首尾（V3 推法）
	d.Incidents = rt.incidents // 每轮喂时间线 + Tick（诊断轮/安静恢复）
	// HTTP 面（§3.11）：webhook secret 文件配置了才起；dry-run 下同样
	// 只入缓存+触发 reconcile，零写入。
	if cfg.GitHubApp.WebhookSecretFile != "" {
		secret, err := readWebhookSecret(cfg.GitHubApp.WebhookSecretFile)
		if err != nil {
			return err
		}
		whitelist := map[string]bool{}
		issueWatch := map[string]bool{}
		if cfg.OrphanIssueRepo != "" {
			issueWatch[cfg.OrphanIssueRepo] = true
		}
		for _, r := range cfg.Repos {
			whitelist[r.Repo] = true
			issueWatch[r.Repo] = true
			// 事故 issue 可改投 issue_repo：issues 事件白名单要包含它
			// （workflow_job 仍只看 whitelist——issue_repo 仓的 job 不进观察缓存）
			if r.IssueRepo != "" {
				issueWatch[r.IssueRepo] = true
			}
		}
		appBot := ""
		if cfg.GitHubApp.AppSlug != "" {
			appBot = cfg.GitHubApp.AppSlug + "[bot]"
		}
		statusToken := ""
		if cfg.StatusTokenFile != "" {
			raw, err := os.ReadFile(cfg.StatusTokenFile)
			if err != nil {
				return fmt.Errorf("读 status token: %w", err)
			}
			statusToken = strings.TrimSpace(string(raw))
		}
		d.Handler = server.New(server.Deps{
			WebhookSecret: secret,
			Repos:         whitelist,
			IssueWatch:    issueWatch,
			AppBotLogin:   appBot,
			Cache:         rt.collector.Cache,
			Trigger:       d.Trigger,
			// 人工关闭 issue → 事故模块（§3.10.6）：resolved + 清熔断/退避/pause
			OnIssueClosed: func(repo string, number int) {
				rt.incidents.HumanResolved(repo, int64(number))
			},
			HealthDeadline: d.HealthDeadline,
			StatusToken:    statusToken,
			StatusBody:     d.StatusSnapshot,
			Log:            log.Default(),
		})
		d.ListenAddr = cfg.Listen
	}
	if dryRun {
		fmt.Println("daemon -dry-run（shadow 模式）：只观察与决策，不执行任何动作")
		d.DryRun = true // 透传到每轮 Reconcile——此前只打印提示仍是真执行（审查修正 1）
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return d.Run(ctx)
}

// readWebhookSecret 读 webhook secret 文件：去掉首尾空白（shell 重定向生成的
// 文件普遍带末尾换行，GitHub App 设置页里填的 secret 不带——两边对不上会让
// 所有 webhook 401）并拒绝过短 secret（去空白后 <16 字节 = 任何人可伪造）。
func readWebhookSecret(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读 webhook secret: %w", err)
	}
	secret := bytes.TrimSpace(raw)
	if len(secret) < 16 {
		return nil, fmt.Errorf("webhook secret %s 去空白后长度 %d <16（拒绝启动：空/过短 secret 等于任何人可伪造签名）", path, len(secret))
	}
	return secret, nil
}

// sshx 经系统 ssh 子进程调机器上 cirunner act（§3.8：不维护 known_hosts、
// 机器一次性；私网优先，缺失用公网——IP 由 engine 侧选好传入）。
type sshx struct{ keyFile string }

// Diag 经 ssh 调机器上 cirunner diag --json（事故证据采集，§3.10.3）。
func (s sshx) Diag(ctx context.Context, ip string) ([]byte, error) {
	out, err := s.output(ctx, ip, "/usr/local/bin/cirunner", "diag", "--json")
	return diagOutput(out, err)
}

// diagOutput：diag 在机器不健康时 exit 1，但 stdout 仍是完整 JSON——这正是
// 事故最需要的证据，保留；ssh 自身失败（255）或输出非 JSON 才算采集失败。
func diagOutput(out []byte, err error) ([]byte, error) {
	var ee *exec.ExitError
	if err != nil && errors.As(err, &ee) && ee.ExitCode() == 1 && json.Valid(out) {
		return out, nil
	}
	return out, err
}

func (s sshx) Act(ctx context.Context, ip, action string) ([]byte, error) {
	return s.run(ctx, ip, "/usr/local/bin/cirunner", "act", action, "--json")
}

func (s sshx) run(ctx context.Context, ip string, cmd ...string) ([]byte, error) {
	out, err := s.output(ctx, ip, cmd...)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// output 执行远端命令，返回 stdout 与（包装后仍可 errors.As 出 ExitError 的）错误。
func (s sshx) output(ctx context.Context, ip string, cmd ...string) ([]byte, error) {
	args := []string{
		"-o", "BatchMode=yes", "-o", "ConnectTimeout=10",
		"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null",
	}
	if s.keyFile != "" {
		args = append(args, "-i", s.keyFile)
	}
	args = append(args, "root@"+ip)
	args = append(args, cmd...)
	c := exec.CommandContext(ctx, "ssh", args...)
	out, err := c.Output()
	if err != nil {
		return out, fmt.Errorf("ssh %s %s: %w", ip, cmd, err)
	}
	return out, nil
}

func cmdStats(configPath, token, repoFilter, sinceStr string) error {
	cfg, err := config.Load(configPath)
	if err != nil {
		return err
	}
	since, err := parseWindow(sinceStr)
	if err != nil {
		return err
	}
	client, err := ghClient(cfg, token)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	now := time.Now()
	for _, re := range cfg.Repos {
		if repoFilter != "" && re.Repo != repoFilter {
			continue
		}
		runs, err := client.ListRuns(ctx, re.Repo, now.Add(-since))
		if err != nil {
			return fmt.Errorf("%s 列 runs: %w", re.Repo, err)
		}
		var sr []stats.Run
		for _, r := range runs {
			jobs, err := client.ListJobs(ctx, re.Repo, r.ID)
			if err != nil {
				return fmt.Errorf("%s run %d 列 jobs: %w", re.Repo, r.ID, err)
			}
			sr = append(sr, stats.Run{
				ID: r.ID, RunAttempt: r.RunAttempt,
				CreatedAt: r.CreatedAt, RunStartedAt: r.RunStartedAt,
				Jobs: convertJobs(jobs),
			})
		}
		printReport(stats.Compute(re.Repo, sr), len(runs), since)
	}
	return nil
}

func convertJobs(jobs []githubapp.Job) []stats.Job {
	out := make([]stats.Job, 0, len(jobs))
	for _, j := range jobs {
		out = append(out, stats.Job{
			ID: j.ID, Name: j.Name, CreatedAt: j.CreatedAt,
			Status: j.Status, Conclusion: j.Conclusion,
			StartedAt: j.StartedAt, CompletedAt: j.CompletedAt,
			RunnerID: j.RunnerID, RunnerName: j.RunnerName,
		})
	}
	return out
}

func printReport(rep stats.Report, runsFetched int, since time.Duration) {
	fmt.Printf("== %s（近 %s，%d 个 run）==\n", rep.Repo, since, runsFetched)
	fmt.Printf("有效开跑 job 数 %d\n", rep.JobsStarted)
	fmt.Printf("排队等待   p50=%-8v p95=%-8v max=%v\n", rep.QueueWaitP50, rep.QueueWaitP95, rep.QueueWaitMax)
	fmt.Printf("run 总时长 p50=%-8v p95=%-8v max=%v\n", rep.RunTotalP50, rep.RunTotalP95, rep.RunTotalMax)
	fmt.Printf("冷启代理（窗口内各 runner 首次有效开跑的等待） n=%d avg=%v max=%v\n",
		rep.ColdStart.Samples, rep.ColdStart.Avg, rep.ColdStart.Max)
	if rep.RerunRuns > 0 || rep.RerunExcludedJobs > 0 {
		fmt.Printf("重跑 run %d（总时长按最新 attempt 起点），因重跑排除 job %d 个（时间失真或无法确认属于最新 attempt）\n",
			rep.RerunRuns, rep.RerunExcludedJobs)
	}
	names := make([]string, 0, len(rep.ByJob))
	for n := range rep.ByJob {
		names = append(names, n)
	}
	sort.Strings(names)
	fmt.Println("按 job 名：")
	for _, n := range names {
		s := rep.ByJob[n]
		fmt.Printf("  %-14s n=%-3d p50=%-8v p95=%-8v max=%v\n", n, s.N, s.P50, s.P95, s.Max)
	}
}

func parseWindow(s string) (time.Duration, error) {
	if strings.HasSuffix(s, "d") {
		var days int
		if _, err := fmt.Sscanf(s, "%dd", &days); err == nil && days > 0 && days <= 90 {
			return time.Duration(days) * 24 * time.Hour, nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("解析 -since %q: 支持 Nd 或 Go duration", s)
	}
	if d <= 0 {
		return 0, fmt.Errorf("解析 -since %q: 窗口必须为正", s)
	}
	return d, nil
}
