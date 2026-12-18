package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/hoshinojian/ciorch/internal/config"
	"github.com/hoshinojian/ciorch/internal/decide"
	"github.com/hoshinojian/ciorch/internal/engine"
	"github.com/hoshinojian/ciorch/internal/githubapp"
	"github.com/hoshinojian/ciorch/internal/incident"
	"github.com/hoshinojian/ciorch/internal/server"
	"github.com/hoshinojian/ciorch/internal/stats"
)

// 审查修复 1：secret 文件末尾换行被去掉；过短 secret 拒绝。
func TestReadWebhookSecretTrimsAndValidates(t *testing.T) {
	dir := t.TempDir()
	// shell 重定向生成的文件普遍带末尾换行
	p := filepath.Join(dir, "webhook.secret")
	if err := os.WriteFile(p, []byte("a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	secret, err := readWebhookSecret(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(secret) != "a1b2c3d4e5f6a7b8c9d0e1f2a3b4c5d6" {
		t.Fatalf("应去末尾换行：%q", secret)
	}
	// 空白/过短拒绝
	for _, bad := range []string{"\n", "short\n", "   \n"} {
		bp := filepath.Join(dir, "bad.secret")
		if err := os.WriteFile(bp, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readWebhookSecret(bp); err == nil {
			t.Fatalf("%q 应拒绝（<16 字节 = 任何人可伪造）", bad)
		}
	}
}

// 审查修复 1+2 端到端：secret 文件带换行，用不带换行的 secret 签名的
// issues.closed webhook → 验签通过 → 事故模块 HumanResolved → 熔断被清。
func TestWebhookIssuesClosedClearsBreakerEndToEnd(t *testing.T) {
	// secret：文件带换行（runbook 的 openssl 生成方式），GitHub 签名不带
	secretFile := filepath.Join(t.TempDir(), "webhook.secret")
	const secret = "0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(secretFile, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readWebhookSecret(secretFile)
	if err != nil {
		t.Fatal(err)
	}

	// 引擎：预置 open 熔断
	cfg := &config.Config{
		StateDir: t.TempDir(),
		Global:   config.GlobalCfg{MaxMachines: 2, DailyBudgetUSD: 5},
		Profiles: map[string]config.Profile{"go-heavy": {Pools: []string{"p"}, RunnersPerDroplet: 1}},
		Repos:    []config.RepoEntry{{Repo: "o/runner", Profile: "go-heavy", MaxRunners: 2}},
	}
	eng := engine.New(cfg, nil, nil, nil, nil, nil, log.New(io.Discard, "", 0))
	eng.States["o/runner"] = decide.RepoState{Breaker: decide.Breaker{State: "open", Fails: 3}}

	// 事故模块：issue #1 已开（复用 fake），托管仓 o/runner
	issues := &e2eFakeIssues{next: 1}
	mgr := incident.New(issues, eng, incident.Options{MaintainerLogin: "maint"}, t.TempDir(), log.New(io.Discard, "", 0))
	mgr.Now = func() time.Time { return time.Now() }
	if err := mgr.Handle(context.Background(), "o/runner", decide.Action{Kind: decide.ActIncident, IncidentType: "B", IncidentKey: "m1", Reason: "熔断"}); err != nil {
		t.Fatal(err)
	}
	if issues.created != 1 {
		t.Fatalf("前置：应开 1 个 issue，got %d", issues.created)
	}

	// server：模拟 cmd 装配（OnIssueClosed 桥接 + 白名单）
	h := server.New(server.Deps{
		WebhookSecret: got,
		Repos:         map[string]bool{"o/runner": true},
		OnIssueClosed: func(repo string, number int) { mgr.HumanResolved(repo, int64(number)) },
	})
	body := []byte(`{"action":"closed","repository":{"full_name":"o/runner"},
		"issue":{"number":1,"labels":[{"name":"ciorch"}]},
		"sender":{"login":"maintainer","type":"User"}}`)
	mac := hmac.New(sha256.New, []byte(secret)) // 签名用不带换行的 secret
	mac.Write(body)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(body))
	req.Header.Set("X-GitHub-Event", "issues")
	req.Header.Set("X-Hub-Signature-256", sig)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("带换行 secret 文件应能验签通过：%d %s", rec.Code, rec.Body.String())
	}
	if st := eng.States["o/runner"]; st.Breaker.State != "closed" || st.Breaker.Fails != 0 {
		t.Fatalf("人工关闭 issue 应清熔断：%+v", st.Breaker)
	}
}

// e2eFakeIssues：cmd 级端到端用的最小 issue 假实现。
type e2eFakeIssues struct {
	next, created int
}

func (f *e2eFakeIssues) EnsureLabels(ctx context.Context, repo string, labels []string) error {
	return nil
}
func (f *e2eFakeIssues) CreateIssue(ctx context.Context, repo, title, body string, labels []string) (githubapp.Issue, error) {
	f.created++
	return githubapp.Issue{Number: int64(f.created), State: "open"}, nil
}
func (f *e2eFakeIssues) AddIssueComment(ctx context.Context, repo string, number int64, body string) error {
	return nil
}
func (f *e2eFakeIssues) AddIssueLabels(ctx context.Context, repo string, number int64, labels []string) error {
	return nil
}
func (f *e2eFakeIssues) CloseIssue(ctx context.Context, repo string, number int64) error { return nil }
func (f *e2eFakeIssues) ReopenIssue(ctx context.Context, repo string, number int64) error {
	return nil
}

// plan / daemon -dry-run 必须零副作用：事故模块也要 DryRun，否则 D/E/G 等
// 事故场景会真开 issue、真调 LLM、真执行 LLM 动作（engine dry-run 分支仍
// fireIncident）。只读装配之外（真 daemon）不得误开 DryRun。
func TestWiringReadOnlyMarksIncidentsDryRun(t *testing.T) {
	cfg := &config.Config{
		StateDir: t.TempDir(),
		LLM:      config.LLMCfg{MaxCallsPerIncident: 1, MaxCallsPerDay: 4},
		Pools: map[string]config.PoolCfg{"p": {Provider: "vpsctl", MaxMachines: 1,
			Raw: []byte(`{"bin":"/bin/true","account":"a","region":"sgp1","size":"s","image":"i","hourly_cost_hint":0.1}`)}},
		Global:   config.GlobalCfg{MaxMachines: 1, DailyBudgetUSD: 1},
		Profiles: map[string]config.Profile{"g": {Pools: []string{"p"}, RunnersPerDroplet: 1}},
		Repos:    []config.RepoEntry{{Repo: "o/r", Profile: "g", MaxRunners: 1}},
	}
	for _, readOnly := range []bool{true, false} {
		rt, err := wiring(cfg, "TESTTOKEN123456", readOnly)
		if err != nil {
			t.Fatal(err)
		}
		if rt.incidents.Opt.MaxLLMPerIncident != 1 || rt.incidents.Opt.MaxLLMPerDay != 4 {
			t.Fatal("事故模块未使用配置的调用上限")
		}
		if rt.incidents.DryRun != readOnly {
			t.Fatalf("readOnly=%v：incidents.DryRun 应为 %v", readOnly, readOnly)
		}
	}
}

// cirunner diag 在机器不健康时 exit 1 但 stdout 仍是完整 JSON（正是事故最需要
// 的证据）：保留输出；ssh 连不上（255）或输出非 JSON 才算失败。
func TestDiagOutputKeepsUnhealthyJSON(t *testing.T) {
	exit := func(code int) error {
		return exec.Command("sh", "-c", fmt.Sprintf("exit %d", code)).Run()
	}
	body := []byte(`{"health":{"ok":false}}`)
	if out, err := diagOutput(body, exit(1)); err != nil || string(out) != string(body) {
		t.Fatalf("exit 1 + JSON 应保留输出：%q %v", out, err)
	}
	if _, err := diagOutput(nil, exit(255)); err == nil {
		t.Fatal("ssh 连不上（255）应报错")
	}
	if _, err := diagOutput([]byte("not json"), exit(1)); err == nil {
		t.Fatal("exit 1 但非 JSON 应报错")
	}
	if out, err := diagOutput(body, nil); err != nil || string(out) != string(body) {
		t.Fatalf("exit 0 原样返回：%q %v", out, err)
	}
}

// stats 与 daemon 同走 ghClient：配了 App 就不依赖 gh 子进程（编排器机器
// 没装 gh，此前 stats 回退 gh auth token 直接失败）。
func TestGHClientPrefersAppWithoutGH(t *testing.T) {
	t.Setenv("PATH", "")
	t.Setenv("CIORCH_TOKEN", "")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemFile := filepath.Join(t.TempDir(), "app.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(pemFile, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{GitHubApp: config.GitHubAppCfg{AppID: 1, PrivateKeyFile: pemFile}}
	if _, err := ghClient(cfg, ""); err != nil {
		t.Fatalf("配了 App 应直接走 App 认证，不碰 gh：%v", err)
	}
	if _, err := ghClient(&config.Config{}, ""); err == nil {
		t.Fatal("未配 App、无 token、无 gh 时应报错")
	}
}

type missingLogs struct{ reads []int64 }

func (*missingLogs) ListRuns(context.Context, string, time.Time) ([]githubapp.Run, error) {
	var runs []githubapp.Run
	for i := range 8 {
		runs = append(runs, githubapp.Run{ID: int64(i + 1), Status: "completed"})
	}
	return runs, nil
}

func (*missingLogs) ListJobs(_ context.Context, _ string, id int64) ([]githubapp.Job, error) {
	return []githubapp.Job{{ID: id * 10, Conclusion: "failure"}, {ID: id*10 + 1, Conclusion: "failure"}}, nil
}

func (f *missingLogs) GetJobLog(_ context.Context, _ string, id int64) ([]byte, error) {
	f.reads = append(f.reads, id)
	return nil, io.ErrUnexpectedEOF
}

func TestRerunLogLimitCountsFailedReads(t *testing.T) {
	gh := &missingLogs{}
	ev := incidentEvidence{gh: gh}
	got := ev.RerunnableRuns(t.Context(), "o/r")
	if len(got) != 0 || fmt.Sprint(gh.reads) != "[10 20 30 40 50]" {
		t.Fatalf("只允许查各 run 的首个失败任务，读失败也占用额度: %v", gh.reads)
	}
}

func TestStatsRequiresStartedJobs(t *testing.T) {
	now := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	jobs := convertJobs([]githubapp.Job{
		{Name: "queued", Status: "queued", CreatedAt: now, StartedAt: now, RunnerID: 3},
		{Name: "skipped", Status: "completed", Conclusion: "skipped", CreatedAt: now, StartedAt: now, RunnerID: 3},
		{Name: "cancelled", Status: "completed", Conclusion: "cancelled", CreatedAt: now, StartedAt: now},
		{Name: "missing-origin", Status: "completed", StartedAt: now, RunnerID: 4},
		{Name: "test", Status: "in_progress", CreatedAt: now, StartedAt: now.Add(2 * time.Minute), RunnerID: 3},
		{Name: "lint", Status: "completed", Conclusion: "success", CreatedAt: now, StartedAt: now.Add(3 * time.Minute), RunnerID: 4},
	})
	rep := stats.Compute("a/b", []stats.Run{{CreatedAt: now, Jobs: jobs}})
	if rep.JobsStarted != 2 || rep.QueueWaitP50 != 2*time.Minute || rep.QueueWaitMax != 3*time.Minute ||
		rep.ColdStart.Samples != 2 || rep.ColdStart.Avg != 150*time.Second || len(rep.ByJob) != 2 {
		t.Fatalf("排队占位、未执行和缺时间的 job 不得污染样本: %+v", rep)
	}
}

func Example_printReport() {
	printReport(stats.Report{Repo: "a/b", RerunRuns: 1, RerunExcludedJobs: 2}, 1, time.Hour)
	// Output:
	// == a/b（近 1h0m0s，1 个 run）==
	// 有效开跑 job 数 0
	// 排队等待   p50=0s       p95=0s       max=0s
	// run 总时长 p50=0s       p95=0s       max=0s
	// 冷启代理（窗口内各 runner 首次有效开跑的等待） n=0 avg=0s max=0s
	// 重跑 run 1（总时长按最新 attempt 起点），因重跑排除 job 2 个（时间失真或无法确认属于最新 attempt）
	// 按 job 名：
}
