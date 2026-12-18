package vpsctl

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/hoshinojian/ciorch/internal/machine"
)

func fakeRun(out string, captured *[]string) func(ctx context.Context, name string, args ...string) ([]byte, error) {
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if captured != nil {
			*captured = append(*captured, strings.Join(args, " "))
		}
		return []byte(out), nil
	}
}

// create 不带 -wait；受理即返回、公网 IP 为空不是错误（§3.8/§4 改造点）。
func TestCreateNoWaitEmptyIPOK(t *testing.T) {
	var cmds []string
	c := NewClient("/x/vpsctl", "/x/accounts.json")
	c.Run = fakeRun(`{"batch":"b1","created":[{"account":"team2-ci","id":"123","name":"ci-nms-team2-ci-sgp1-04"}],"errors":[]}`, &cmds)
	d, err := c.Create(context.Background(), CreateOpts{
		Account: "team2-ci", Region: "sgp1", Size: "c2-4vcpu-8gb", Image: "ubuntu-24-04-x64",
		NamePrefix: "ci-nms", StartIndex: 4, Tags: []string{"ciorch", "repo"}, UserDataFile: "/tmp/ci.yaml",
	})
	if err != nil {
		t.Fatalf("空 IP 应成功: %v", err)
	}
	if d.ID != "123" {
		t.Fatalf("解析不对: %+v", d)
	}
	last := cmds[len(cmds)-1]
	if strings.Contains(last, "-wait") {
		t.Fatalf("create 不应带 -wait：%s", last)
	}
	for _, want := range []string{"-only team2-ci", "-start-index 4", "-user-data /tmp/ci.yaml", "-accounts /x/accounts.json"} {
		if !strings.Contains(last, want) {
			t.Fatalf("create 参数缺 %q：%s", want, last)
		}
	}
}

func TestCreateErrorsSurface(t *testing.T) {
	c := NewClient("/x/vpsctl", "")
	c.Run = fakeRun(`{"batch":"b1","created":[],"errors":[{"account":"team2-ci","error":"quota exceeded"}]}`, nil)
	if _, err := c.Create(context.Background(), CreateOpts{Account: "team2-ci", UserDataFile: "/x"}); err == nil || !strings.Contains(err.Error(), "quota") {
		t.Fatalf("errors[] 应透传: %v", err)
	}
}

// list：ipv4_private / price_monthly 解析；errors[] 非空即失败（§4）。
func TestListParsesNewFieldsAndErrors(t *testing.T) {
	c := NewClient("/x/vpsctl", "")
	c.Run = fakeRun(`{"droplets":[{"account":"a","id":"1","name":"n1","ipv4_public":"1.2.3.4","ipv4_private":"10.0.0.1","price_monthly":141,"tags":["ciorch"]}],"errors":[]}`, nil)
	ds, err := c.ListByTag(context.Background(), "ciorch", "a")
	if err != nil {
		t.Fatal(err)
	}
	if ds[0].IPv4Private != "10.0.0.1" || ds[0].PriceMonthly != 141 {
		t.Fatalf("新字段解析不对: %+v", ds[0])
	}
	c.Run = fakeRun(`{"droplets":[],"errors":[{"account":"a","error":"boom"}]}`, nil)
	if _, err := c.ListByTag(context.Background(), "ciorch", "a"); err == nil {
		t.Fatal("errors[] 非空应报错")
	}
}

func TestDeleteConfirmGate(t *testing.T) {
	var cmds []string
	c := NewClient("/x/vpsctl", "")
	c.Run = fakeRun(`[{"account":"a","id":"1","ok":true}]`, &cmds)
	if err := c.Delete(context.Background(), "a", "1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cmds[0], "-ids a/1 -confirm 1") {
		t.Fatalf("精确删除安全闸参数不对：%s", cmds[0])
	}
	c.Run = fakeRun(`[{"account":"a","id":"1","ok":false,"error":"not found"}]`, nil)
	if err := c.Delete(context.Background(), "a", "1"); err == nil {
		t.Fatal("ok=false 应报错")
	}
}

func TestRejectMalformedAndFailedReplies(t *testing.T) {
	c := NewClient("/fake", "")
	for _, body := range []string{"null", "{}", `{"droplets":null}`, `{"droplets":[{"account":"other","id":"1","name":"n","tags":["ci"]}]}`, `{"droplets":[{"account":"a","id":"1","name":"n","tags":["other"]}]}`} {
		c.Run = fakeRun(body, nil)
		if _, err := c.ListByTag(t.Context(), "ci", "a"); err == nil {
			t.Errorf("不完整或越界 list 应报错: %s", body)
		}
	}
	for _, body := range []string{"null", "[]", `[{"account":"b","id":"1","ok":true}]`, `[{"account":"a","id":"2","ok":true}]`, `[{"account":"a","id":"1","ok":true},{"account":"a","id":"1","ok":true}]`} {
		c.Run = fakeRun(body, nil)
		if err := c.Delete(t.Context(), "a", "1"); err == nil {
			t.Errorf("错误回执不能确认删除: %s", body)
		}
	}
	c.Run = func(ctx context.Context, _ string, args ...string) ([]byte, error) {
		out := map[string]string{"list": `{"droplets":[]}`, "create": `{"created":[{"account":"a","id":"1","name":"n"}]}`, "delete": `[{"account":"a","id":"1","ok":true}]`}
		return []byte(out[args[0]]), context.DeadlineExceeded
	}
	if _, err := c.ListByTag(t.Context(), "ci", "a"); err == nil {
		t.Error("失败的 list 不能当成空池")
	}
	if _, err := c.Create(t.Context(), CreateOpts{Account: "a", UserDataFile: "f"}); err == nil {
		t.Error("不能忽略 create 退出码")
	}
	if err := c.Delete(t.Context(), "a", "1"); err == nil {
		t.Error("不能忽略 delete 退出码")
	}
}

func TestAccountScope(t *testing.T) {
	c := NewClient("/fake", "")
	var calls []string
	c.Run = fakeRun(`[{"account":"a","id":"1","ok":true}]`, &calls)
	for _, account := range []string{"", "  ", "a,b"} {
		_, _ = c.Create(t.Context(), CreateOpts{Account: account, UserDataFile: "f"})
	}
	if len(calls) != 0 {
		t.Errorf("建机前应拒绝无效账号: %v", calls)
	}
	if err := c.Delete(t.Context(), "a", "1"); err != nil || !strings.Contains(calls[len(calls)-1], "-only a ") {
		t.Fatalf("删除应仅盘点指定账号: %v %v", calls, err)
	}
}

func TestUncertainCreate(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		err        error
		unknown    bool
	}{
		{"explicit", `{"errors":[{"account":"a","error":"503","outcome_unknown":true}]}`, errors.New("exit"), true},
		{"old client", `{"errors":[{"account":"a","error":"POST /droplets: 提交结果未知，请先核对云端状态: 503"}]}`, nil, true},
		{"quota", `{"errors":[{"account":"a","error":"quota exceeded"}]}`, errors.New("exit"), false},
		{"empty", "", context.DeadlineExceeded, true},
		{"missing binary", "", &exec.Error{Name: "fixture", Err: exec.ErrNotFound}, false},
		{"truncated", `{"created":`, nil, true},
		{"ambiguous", `{"created":[],"errors":[]}`, nil, true},
		{"wrong account", `{"created":[{"account":"b","name":"n","id":"1"}]}`, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewClient("fixture", "")
			c.Run = func(context.Context, string, ...string) ([]byte, error) { return []byte(tc.body), tc.err }
			_, err := c.Create(t.Context(), CreateOpts{Account: "a", UserDataFile: "fixture"})
			if err == nil || errors.Is(err, machine.ErrCreateUnknown) != tc.unknown {
				t.Fatalf("err=%v, want unknown=%t", err, tc.unknown)
			}
		})
	}
}
