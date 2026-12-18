# ciorch 运维手册（runbook）

维护者操作手册：GitHub App 创建 → 部署 → 日常运维 → 回滚。设计依据
`docs/REDESIGN.md`；工程细节见各节引用。

## 一、GitHub App 创建操作清单（只做一次）

1. 用维护者账号打开 **https://github.com/settings/apps/new**（Org 仓则在
   Org Settings → Developer settings → GitHub Apps → New GitHub App）。
2. 填写：
   - **GitHub App name**：`ciorch`（如被占用加后缀，如 `ciorch-orchestrator`）
   - **Homepage URL**：`https://github.com/hoshinojian/ciorch`
   - **Webhook URL**：`https://<编排器公网IP以-连接>.sslip.io/webhook`
     （例：IP `203.0.113.10` → `203-0-113-10.sslip.io`；部署后才有——可先
     填占位、部署后回改，或按"先部署后建 App"顺序执行 §二）
   - **Webhook secret**：随机 32 字节 hex（`openssl rand -hex 32`），存为
     编排器上的 `/etc/ciorch/webhook.secret`（文件末尾的换行会被 ciorch 自动
     去掉——两边口径一致；去空白后不足 16 字节会拒绝启动）
3. 权限（Repository permissions）：
   - **Administration: Read and write**（铸 runner registration token、列/删 runner）
   - **Actions: Read and write**（读 runs/jobs/日志；rerun-failed-jobs）
   - **Issues: Read and write**（开/评论/关闭事故 issue）
   - Metadata: Read（默认自带）
4. 订阅事件（Subscribe to events）：勾 **Workflow job** 与 **Issues** 两个。
5. 点 **Create GitHub App**，随后：
   - 记下 **App ID**（About 面板）→ 填 config `github_app.app_id`
   - 记下 **App slug**（About 面板，App name 的小写连字符形式）→ 填 config
     `github_app.app_slug`（bot 账号登录名为 `<slug>[bot]`；编排器自己关闭
     issue 触发的 webhook 据此识别并忽略，不算人工关闭。不填则该过滤关闭，
     仍有事故侧状态防护兜底）
   - 页面底部 **Private keys → Generate a private key**，下载的 `.pem`
     存为编排器上的 `/etc/ciorch/app.pem`（chmod 600）
6. 安装（Install App）：**Only select repositories** → 先只选
   `hoshinojian/ciorch-sandbox`（**暂不选 nms**——阶段 6 切换前才加）。

## 二、部署步骤（编排器机器）

前置：DO 机器已由 vpsctl 建好（规格见 REDESIGN §3.14：与 runner 同账号
同区、最小 1vCPU 档、tag `ciorch-host`），Ubuntu 24.04，root 可登录。

**建机命令（2026-11-21 实测通过）**——`-authorized-keys` 对无密码账号
（team2-ci）不会生效（vpsctl 只在密码账号的自动 cloud-init 里合并它），须
自带 `-user-data`（cloud-config）注入公钥；且 DO 对未传**账号级** SSH key
的建机请求会生成随机 root 密码并标记 expired，PAM 会拦住密钥登录
（`Password change required but no TTY available`）——`chpasswd:
expire: false` 不解决（没有密码被设置），要靠 `runcmd` 里的 `chage`：

```sh
~/vpsctl/bin/vpsctl create -only team2-ci -region sgp1 -size s-1vcpu-512mb-10gb \
  -image ubuntu-24-04-x64 -name-prefix ciorch -tags ciorch-host \
  -user-data orchestrator-userdata.yml -count 1 -wait 300s
```

```yaml
# orchestrator-userdata.yml
#cloud-config
ssh_authorized_keys:
  - <维护者公钥一行（~/.ssh/id_ed25519.pub）>
chpasswd:
  expire: false
runcmd:
  - chage -d "$(date +%Y-%m-%d)" root
```

**坏 IP 处理**（§11 V8）：个别新分到的 IP 从本机全 TCP 被丢（ICMP 通、
22/80/443/2222 全超时、power cycle 无效）——删机重建换 IP 即可，不要去
改 ssh 端口或折腾 ssh.exe。

1. 放二进制：本仓 CI 产物或本地 `go build`（linux/amd64 静态：
   `CGO_ENABLED=0 go build`），拷到 `/usr/local/bin/ciorch`；同法放置
   vpsctl 二进制与账号文件（路径写进 config 的 `pools.<名>.vpsctl.bin` /
   `accounts_file`——账号文件**只含 CI 专用账号**条目，从维护者本机
   `~/.config/vpsctl/accounts.json` 只拷 team2-ci 一条到
   `/etc/ciorch/vpsctl-accounts.json`，0600 属 ciorch）。
2. 凭据（全部 `chmod 600`、属主 ciorch——install.sh 会检查）：
   - `/etc/ciorch/ciorch.json`（config；`github_app.app_id` 按上节）
   - `/etc/ciorch/app.pem`（App 私钥）
   - `/etc/ciorch/webhook.secret`（可直接机器上生成：
     `openssl rand -hex 32 | tr -d '\n' > /etc/ciorch/webhook.secret`）
   - `/etc/ciorch/status.token`（`openssl rand -hex 24 | tr -d '\n'`）
     在 `ciorch.json` 顶层设置 `"status_token_file": "/etc/ciorch/status.token"` 后启用 `/status`。留空时返回 401。
   - 可选的 `orphan_issue_repo` 填 `owner/repo`。先确认 App 在该仓有 issue 写权限。留空只在本地记录孤儿事件。任何情况下都不会自动回收孤儿。
   - `/etc/ciorch/ssh/id_ed25519`（编排器对 runner 的 ssh 私钥，可机器上
     `ssh-keygen -t ed25519 -N '' -C ciorch-orchestrator -f …` 生成）。
     **公钥 `/etc/ciorch/ssh/id_ed25519.pub` 与 `/etc/ciorch/maintainer.pub`
     （维护者公钥一份）即 config `ssh_public_key_files` 引用的两个文件，
     建 runner 时随 cloud-init 写入机器 authorized_keys——config 里别漏**。
   - `/etc/ciorch/deepseek.key`（阶段 5 事故管线用，可后放）
3. 运行 `deploy/install.sh`（幂等；凭据缺/权限错会报错退出）。**先机后
   凭据顺序**（App/Key 未到手时）：手动做 install.sh 的用户/目录/权限/
   unit 步骤但**不 enable**，等凭据齐再跑 install.sh 收尾（它才会
   enable——2026-11-21 首次部署即此形态）。
4. Caddy：`apt install caddy`（Ubuntu 24.04 universe 版即可），把
   `deploy/Caddyfile` 中 `<PUBLIC_IP>` 替换为实际 IP 放到
   `/etc/caddy/Caddyfile`，`systemctl reload caddy`（证书自动申请——
   LE 对 sslip.io 签发已实测顺利，§11 V5，暂无需自有域名）。
5. ufw 按 `deploy/README.md` 只开 22/80/443。
6. 回 GitHub App 设置页确认 Webhook URL 无误；仓变量配置：ciorch 仓
   Settings → Secrets and variables → Actions → Variables →
   `CIORCH_HOST = <ip>.sslip.io`（激活 healthcheck workflow；**必配**——
   2026-11-21 冒烟 S8 教训：漏配时外检曾被静默跳过且 run 报 success，现已
   改为缺变量直接红叉，但部署后仍须按下条验证真实探测）。
7. 验收：
   - `systemctl status ciorch`（active）
   - `curl -s localhost:8080/healthz` → `ok`
   - App 设置页 Recent Deliveries 出现 ping/workflow_job 且验签通过（200）
   - 沙箱仓 dispatch 一个 job → ciorch 日志出现该仓 reconcile 行
   - **手动 dispatch 一次 healthcheck**（ciorch 仓 Actions → healthcheck →
     Run workflow）：run 应 success，且点开 "探测编排器 /healthz" 步骤日志
     确认**确实执行了 curl**（有 `ok` 响应体输出）——没有仓变量时该步骤
     会以 ::error 红叉失败，监控失效必须看得见
   - 用 `ciorch plan` 核对当前观察和决策，不执行计划中的动作。

## 三、日常运维

- 状态：`curl -H "Authorization: Bearer $(cat /etc/ciorch/status.token)" localhost:8080/status`
- 日志：`journalctl -u ciorch -f`
- 健康外检：ciorch 仓 Actions → healthcheck（每小时自动；**60 天无仓内
  活动 GitHub 会停用 schedule**——长期无 PR 时定期 workflow_dispatch 一次）
- 事故处理：编排器开的 issue 带 `ciorch` 标签；处理完**关闭 issue** 即
  清熔断/解除 pause（阶段 5 语义）
- 查看 `/status` 的 `MachineStates`、`OpenIncidents` 和 `PausedUntil`。各仓的 `GlobalSpentTodayUSD` 都是同一个全局估算，按 `BudgetAsOf` 核对采样时间。当天未成功盘点时为 `null`。
- `daemon -dry-run` 用 `state_dir/shadow/` 保存状态与事故日志，仍与正式守护进程共用锁。关闭孤儿 issue 只确认对应机器的告警。

### 建机结果未知与跨池核对

- `/status` 中的 `PendingCreate` 表示建机回执不确定。编排器立即报告场景 I、暂停该仓扩容和替换，并在跨仓预算中继续保留名额与估价。仓状态写盘后重启仍生效。普通失败仍按原退避策略处理。
- 按 `Pool`、`Name` 和 `Key` 核对清单。只有完整观察中唯一同池同名且带本次请求标记的机器能自动确认。云端尚未可见时不要直接重试。确认没有待处理的创建请求且已处置异常实例后，人工关闭对应的 I 事故。关闭其他事故不会解除该请求的保护。
- 新机带 `ciorch-p-…` 池标记和 `ciorch-req-…` 请求标记。同一账号下跨池的同一实例只计一次，删除费用按当天的实例指纹去重。账号别名需要新版 vpsctl 返回 `account_alias_of`，各池应指向同一账号配置文件。旧实例缺少标记且无法由区域和规格唯一归池时，先核对云端归属。仓标签对应的机器仍留在旧池时，观察可能一直不完整。
- 强删前再查机器和在跑任务。共享账号多池的回收还会复核全局清单。观察与云端删除之间仍有派单时间窗。统计时排除排队占位、跳过和无法确认本次尝试的样本，冷启动采用每个 runner 首个有效任务的等待时长。
- 推荐先更新 vpsctl，再部署使用新版 cirunner 模块的 ciorch。单独更新机器上的 agent 不会替换编排器内嵌的 cloud-init 模板。

## 四、回滚步骤

1. 停服务：`systemctl stop ciorch`（runner 机器上的 job 不受影响——
   只是不再有自动建删）。
2. 回滚二进制：恢复上一版本到 `/usr/local/bin/ciorch`，`systemctl start ciorch`。
3. 回滚配置：`/etc/ciorch/ciorch.json` 有误 → 修正后 restart（config 错
   会在启动时校验失败退出，journal 有中文错误与字段路径）。
4. 彻底退役：停服务、关 App 安装（GitHub App 设置 → Uninstall）或删除
   webhook、`vpsctl` 清 tag `ciorch-host` 机器；state 目录 `/var/lib/ciorch`
   可归档后删除。
5. 灾难恢复：编排器机器丢失不影响在跑 CI（GitHub 派发不经过编排器）；
   重建后 state.json 缺失 → 机器冷启记忆清零但 droplet CreatedAt 仍是
   判龄依据，已在线机器不会被误判冷启超时。

## 五、已知门槛与注意

- **V1 已实测（2026-11-21）**：GitHub 拒绝删除忙碌 runner（422）——Drain
  的"先注销后删机"防竞态成立，无需额外 busy 复查。
- **V5 已实测（2026-11-21）**：LE 对 sslip.io 签发顺利（§11 V5），暂无需
  自有域名。
- **ssh 可达性已实测（2026-11-21）**：WSL 直连 DO sgp1 机器 22 端口可用；
  个别新 IP 全 TCP 被丢时删机重建换 IP（§11 V8），不动 ssh 端口。
- 编排器机器**绝不注册为 runner**（持有全部凭据；REDESIGN §2.2 原则 12）。
- runner 规格与区域不得改（nms：c2-4vcpu-8gb/sgp1，覆盖率口径依赖）。
