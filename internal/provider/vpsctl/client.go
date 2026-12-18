// 本文件是 vpsctl 子进程封装（自 internal/vpsctlapi 并入——实施计划 PR ③）。
// vpsctl 全部库代码在 vpsctl 仓 internal/ 下（Go 禁止跨仓 import），子进程是
// 唯一依赖形态。命令契约见 REDESIGN §4：create 不带 -wait（受理即返回）、
// 允许公网 IP 为空（DO 异步分配）、Droplet 含 ipv4_private 与 price_monthly。

package vpsctl

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/hoshinojian/ciorch/internal/machine"
)

// Client 是 vpsctl 子进程封装。
type Client struct {
	Bin          string // vpsctl 二进制路径
	AccountsFile string // 可选 -accounts（CI 专用账号文件，§2.3）
	Run          func(ctx context.Context, name string, args ...string) ([]byte, error)
}

// NewClient 构造客户端；Run 可在测试中替换。
func NewClient(bin, accountsFile string) *Client {
	c := &Client{Bin: bin, AccountsFile: accountsFile}
	c.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).Output()
	}
	return c
}

// Droplet 是 vpsctl JSON 输出里的节点（字段名与 vpsctl 输出对齐）。
type Droplet struct {
	Provider       string    `json:"provider,omitempty"`
	AccountAliasOf string    `json:"account_alias_of,omitempty"`
	Account        string    `json:"account"`
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	Status         string    `json:"status"`
	Region         string    `json:"region"`
	Size           string    `json:"size"`
	IPv4Public     string    `json:"ipv4_public"`
	IPv4Private    string    `json:"ipv4_private"`
	PriceMonthly   float64   `json:"price_monthly"`
	Tags           []string  `json:"tags"`
	CreatedAt      time.Time `json:"created_at"`
}

// CreateOpts 是建机参数（单台；账号固定 -only，防全账号误建——2026-11-13 教训）。
type CreateOpts struct {
	Account      string
	Region       string
	Size         string
	Image        string
	NamePrefix   string
	StartIndex   int // 显式指定，保证 droplet 名与预渲染的 runner 名一致
	Tags         []string
	UserDataFile string // cloud-init 文件路径（vpsctl --user-data 收路径）
}

type createResult struct {
	Batch   string        `json:"batch"`
	Created []Droplet     `json:"created"`
	Errors  []createError `json:"errors"`
}

type createError struct {
	OutcomeUnknown bool   `json:"outcome_unknown"`
	Account        string `json:"account"`
	Name           string `json:"name"`
	Error          string `json:"error"`
}

type listResult struct {
	Droplets []Droplet   `json:"droplets"`
	Errors   []listError `json:"errors"`
}

type listError struct {
	Account string `json:"account"`
	Error   string `json:"error"`
}

type opResult struct {
	Account string `json:"account"`
	ID      string `json:"id"`
	OK      bool   `json:"ok"`
	Error   string `json:"error"`
}

func (c *Client) baseArgs(sub string) []string {
	args := []string{sub}
	if c.AccountsFile != "" {
		args = append(args, "-accounts", c.AccountsFile)
	}
	return args
}

// 单个池只对应一个账号，不能把空值或 CSV 传成 vpsctl 的全账号/多账号选择。
func validSelector(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && !strings.ContainsAny(s, ",/")
}

// Create 建一台机，**不带 -wait**（§3.8：异步，不等 IP；建机 API 受理即返回，
// IP 可能尚空——runner online 由编排器从 GitHub 侧确认）。超时由 ctx 控制。
func (c *Client) Create(ctx context.Context, o CreateOpts) (Droplet, error) {
	if !validSelector(o.Account) {
		return Droplet{}, fmt.Errorf("vpsctl create 需要单个账号")
	}
	if o.UserDataFile == "" {
		return Droplet{}, fmt.Errorf("UserDataFile 必填（cloud-init 文件路径）")
	}
	args := append(c.baseArgs("create"),
		"-only", o.Account,
		"-region", o.Region,
		"-size", o.Size,
		"-image", o.Image,
		"-name-prefix", o.NamePrefix,
		"-count", "1",
		"-tags", strings.Join(o.Tags, ","),
		"-user-data", o.UserDataFile,
	)
	if o.StartIndex > 0 {
		args = append(args, "-start-index", fmt.Sprint(o.StartIndex))
	}
	out, err := c.Run(ctx, c.Bin, args...)
	if err != nil && len(out) == 0 {
		// 尚未启动的进程一定没有发出请求。其他退出原因可能发生在 POST 之后。
		var lookup *exec.Error
		var start *os.PathError
		if errors.As(err, &lookup) || errors.As(err, &start) {
			return Droplet{}, fmt.Errorf("vpsctl create: %w", err)
		}
		return Droplet{}, fmt.Errorf("%w: vpsctl create: %w", machine.ErrCreateUnknown, err)
	}
	var res createResult
	if perr := json.Unmarshal(out, &res); perr != nil {
		return Droplet{}, fmt.Errorf("%w: vpsctl create 输出解析失败: %w", machine.ErrCreateUnknown, perr)
	}
	if len(res.Errors) > 0 {
		item := res.Errors[0]
		// 兼容上一版仅通过错误消息报告的未知结果。
		if len(res.Errors) != 1 || len(res.Created) > 0 || item.Account != o.Account || item.Error == "" || item.OutcomeUnknown || strings.Contains(item.Error, "提交结果未知") {
			return Droplet{}, fmt.Errorf("%w: vpsctl create: %s", machine.ErrCreateUnknown, item.Error)
		}
		return Droplet{}, fmt.Errorf("vpsctl create 部分失败: %s", item.Error)
	}
	if err != nil {
		return Droplet{}, fmt.Errorf("%w: vpsctl create: %w", machine.ErrCreateUnknown, err)
	}
	if len(res.Created) != 1 {
		return Droplet{}, fmt.Errorf("%w: vpsctl create 期望 1 台，实得 %d 台", machine.ErrCreateUnknown, len(res.Created))
	}
	if d := res.Created[0]; d.Account != o.Account || !validSelector(d.ID) || d.Name == "" {
		return Droplet{}, fmt.Errorf("%w: vpsctl create 机器身份不符合请求", machine.ErrCreateUnknown)
	}
	return res.Created[0], nil // IP 可为空（DO 异步分配）
}

// ListByTag 按 DO tag 精确过滤列机。account 非空时透传 -only（同 token 多账号
// 会让同一台 droplet 在每个账号名下重复出现，必须钉死账号）。
// errors[] 非空即观察失败（§4）。
func (c *Client) ListByTag(ctx context.Context, tag, account string) ([]Droplet, error) {
	args := append(c.baseArgs("list"), "-tag", tag)
	if account != "" {
		args = append(args, "-only", account)
	}
	out, err := c.Run(ctx, c.Bin, args...)
	if err != nil && len(out) == 0 {
		return nil, fmt.Errorf("vpsctl list: %w", err)
	}
	var res listResult
	if perr := json.Unmarshal(out, &res); perr != nil {
		return nil, fmt.Errorf("vpsctl list 输出解析失败: %v", perr)
	}
	if len(res.Errors) > 0 {
		return nil, fmt.Errorf("vpsctl list 部分账号失败: %+v", res.Errors)
	}
	if err != nil {
		return nil, fmt.Errorf("vpsctl list: %w", err)
	}
	if res.Droplets == nil {
		return nil, fmt.Errorf("vpsctl list 缺少 droplets 数组")
	}
	seen := make(map[[2]string]bool, len(res.Droplets))
	for _, d := range res.Droplets {
		id := [2]string{d.Account, d.ID}
		if !validSelector(d.Account) || (d.AccountAliasOf != "" && !validSelector(d.AccountAliasOf)) || !validSelector(d.ID) || d.Name == "" || seen[id] || (account != "" && d.Account != account) || (tag != "" && !slices.Contains(d.Tags, tag)) {
			return nil, fmt.Errorf("vpsctl list 机器重复、身份缺失或与账号/标签不符")
		}
		seen[id] = true
	}
	return res.Droplets, nil
}

// Delete 非交互精确单删（vpsctl 安全闸：--ids account/id --confirm 1）。
func (c *Client) Delete(ctx context.Context, account string, id string) error {
	if !validSelector(account) || !validSelector(id) {
		return fmt.Errorf("vpsctl delete 需要单个账号和 ID")
	}
	args := append(c.baseArgs("delete"),
		"-only", account,
		"-ids", account+"/"+id,
		"-confirm", "1",
	)
	out, err := c.Run(ctx, c.Bin, args...)
	if err != nil && len(out) == 0 {
		return fmt.Errorf("vpsctl delete: %w", err)
	}
	var res []opResult
	if perr := json.Unmarshal(out, &res); perr != nil {
		return fmt.Errorf("vpsctl delete 输出解析失败: %v", perr)
	}
	if len(res) != 1 || res[0].Account != account || res[0].ID != id {
		return fmt.Errorf("vpsctl delete 回执与目标 %s/%s 不符", account, id)
	}
	op := res[0]
	if !op.OK {
		return fmt.Errorf("vpsctl delete %s/%s 失败: %s", op.Account, op.ID, op.Error)
	}
	if err != nil {
		return fmt.Errorf("vpsctl delete: %w", err)
	}
	return nil
}
