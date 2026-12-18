# ciorch — CI 执行面编排器

给我的所有 GitHub 项目按需起 CI 机器：常驻一台小机（不跑任何 CI），观察排队 →
建/删 DigitalOcean runner 机器（经 vpsctl）→ 自愈 → 出事开 issue 并调用大模型诊断。
机器侧配套见 [cirunner](https://github.com/hoshinojian/cirunner)（cloud-init 配方 + 机器上的
`cirunner health/diag/act`）。

完整设计（唯一依据）：[docs/REDESIGN.md](docs/REDESIGN.md)。
机器来源已抽象为 Provider 接口（vpsctl/DO 是第一个、目前唯一的实现），配置
按"池"组织：[docs/PROVIDER-ABSTRACTION.md](docs/PROVIDER-ABSTRACTION.md)
（示例配置见 [configs/ciorch.example.json](configs/ciorch.example.json)，全部占位符）。

## 运行模式

`plan` 和 `status` 只读。首次接入建议先用 `daemon -dry-run` 观察决策。
正常启动 `daemon` 后，编排器可通过 vpsctl 建机、注销与回收 runner、处理
webhook 和事故。双 runner 模式仍需真机验证。部署与排障见
[运行手册](docs/HANDBOOK.md)，命令及配置以当前分支为准。

```
ciorch [-config path] stats  [-repo owner/name] [-since 7d]   基线统计
ciorch [-config path] plan   [-repo owner/name]               观察+决策，打印本轮动作（不执行）
ciorch [-config path] status [-repo owner/name]               观察各仓 Q/runner/droplet
ciorch [-config path] daemon [-dry-run]                       守护循环（-dry-run = shadow 模式）
```

配置 GitHub App 的 ID 和私钥文件后，编排器按仓使用 installation token。
未配置 App 时依次尝试 `-token`、`CIORCH_TOKEN`、`token_file` 和 `gh auth token`。

`daemon -dry-run` 把模拟状态和事故日志写入 `state_dir/shadow/`。正式守护与模拟守护共用一把锁。
孤儿机器默认只记本地日志，填写 `orphan_issue_repo` 后可在指定仓开单，不自动删机。
`status_token_file` 留空时 `/status` 返回 401。配置方法见[运行手册](docs/runbook.md)。

## 开发

```
make lint    # gofmt + go vet（+ golangci-lint，未装则跳过）
make test    # go test ./...
make build   # 构建到 bin/ciorch
```

纪律：文档中文，代码/标识符/JSON 字段英文；conventional commits（中文描述）；
单一目的 PR，draft 打开，描述五段（变更/验证/风险/测试/关联）。
