# Cohere HC (`cohere-hc`)

[English](README.md) | **简体中文**

`cohere-hc` 是一个基于 **`herdr-core` (`hc`)**、**`herdr-app`** 与**嵌入式 Raft** 构建的独立单二进制 Go 任务协调器及原生 Herdr JS Mod。

它可以在**单机（协调本机多个编程 Agent）**与**基于 Tailscale Mesh 的 2+1 Witness / 3+ 节点高可用集群**之间平滑伸缩，无任何外部数据库依赖，并且支持**协调端零 Herdr / 零 `hc` 组件部署**。

## 核心特性

- **弹性 1 → 2+1 → 3+ 高可用（嵌入式 Raft）**：
  - **单机模式（`--mode single`）**：零 Raft 开销，在普通非 Git 目录中直接协调 Claude Code、Codex、Gemini CLI 或任意命令。
  - **2+1 Witness / 3+ 集群模式（`--mode cluster`）**：纯 Go `hashicorp/raft` + BoltDB 日志存储 + 确定性 SQLite WAL 状态机。任一协调节点离线后，其余投票节点可在数秒内选出新 Leader、对账存活/已结束的 `hc` 终端、复位中断中的分块中转并无脑裂恢复调度。
  - **失多数派安全保护与孤岛恢复**：节点失去多数派（quorum）时自动锁定写入（只读安全模式）；如需让孤立存活节点主动降级为单机继续运行，可执行 `cohere-hc coord recover-single`。
- **零守护进程执行节点与可选零 Herdr 协调端**：
  - 执行节点仅需安装 `hc`。
  - 使用 `--transport ssh`（`SSHDirectTransport`）时，协调端直接调用系统 `ssh` 客户端（`--ssh-bin /path/to/ssh` 或 `COHERE_HC_SSH_BIN`，默认 `ssh`）通过 Tailscale/局域网执行 `ssh <host> hc connect` / `hc events`（完整继承 `~/.ssh/config`、密钥、`ProxyJump` 与 `ssh-agent`，不依赖 `tailscale ssh`）——**协调端无需安装 `hc` 或 `herdr-app`**，切主时也无需在多台协调端之间同步 `hc machine` 配置。
- **存储域安全与防逃逸**：逻辑 URI（`domain/root:relative/path`）按节点核验非空挂载点、可选哨兵文件 SHA-256 及 `EvalSymlinks` 越界 containment，绝不自动创建空挂载目录。
- **同域零复制与跨域双向审批**：共享同一已验证 `StorageDomain` 的节点间传输 **0 字节**。一次性忙碌豁免通过 SQLite CAS（`dispatch_version`）竞争；跨域文件暂存必须经过显式人工清单审批（`transfer_in` 与独立的 `transfer_out`），支持分块断点续传（`> 8 MiB` 安全）、SHA-256 校验、原子重命名与 TTL 自动清理。
- **Ramulus 可靠性原语**：永久 `hc core.id` 节点身份、不确定副作用时的 `unknown` 安全锁、Raft 任期围栏（`cohere.term`）、客户端 `command_id` 幂等回执、引用优先上下文包 `ContextBundle`（`context.json` + `BRIEF.md`），以及 `human` / `agent` 角色权限隔离。
- **原生 Herdr 体验（gpui-kit Mod + Layout）**：原生 GPUI Mod（`herdr/mods/cohere-hc/`，含 `mod.json` + `main.js`）与独立布局（`herdr/layouts/cohere-hc.json`），支持**点击式跨节点 Agent 面板协同**（右上角 `+` 新建、实时 OSC 7501 状态徽章、内联屏幕预览、发消息、上下文转交，以及在 Raft 中持久化的 `panel.call` 自动回传——即使关闭 `herdr-app` 或发生 Raft 切主也不丢失），并提供基于标签核验的终端跳转（`pane.focus` / `terminal.peek` / `terminal.keep`）、集群状态徽章以及离线/无多数派禁写保护。

## 快速上手（单机 · 普通非 Git 目录）

```bash
# 1. 构建静态单二进制（无需 cgo）
CGO_ENABLED=0 go build -o cohere-hc ./cmd/cohere-hc

# 2. 启动单机协调端（自动注册本机 hc 并写出 0600 权限 client.json）
./cohere-hc coord serve --local

# 3. 健康检查
./cohere-hc doctor

# 4. 将普通非 Git 目录注册为 StorageDomain 挂载
HOST_ID=$(./cohere-hc host ls | python3 -c 'import sys,json; print(json.load(sys.stdin)[0]["id"])')
./cohere-hc domain create --id local --name "Local Workspace"
./cohere-hc mount add --host "$HOST_ID" --domain local --root work --path /path/to/my-folder --rw rw

# 5. 创建项目、目标与计划并批准执行
./cohere-hc project create --name "my-study" --hosts "$HOST_ID"
./cohere-hc goal create --project <proj_id> --title "Run analysis"
./cohere-hc plan create --file plan.json
./cohere-hc approve ls
./cohere-hc approve plan <approval_id>
```

## 基于 Tailscale Mesh 的多节点高可用（2+1 Witness 或 3+ 节点）

只要传入 `--bootstrap`、`--join` 或 `--witness`，程序即自动启用 `--mode cluster`、以本机主机名作为 `--node-id`，并根据 `--join` 网段、Tailscale `100.64.0.0/10` 或系统路由表自动选择本地监听 IP（默认端口 `7420` HTTP / `7421` Raft），并自动推导 `--advertise-http`。

### 生成与分发 `tokens.json`

集群内所有协调端节点必须共享同一份 `<state-dir>/tokens.json`（默认 `~/.local/state/cohere-hc/tokens.json`，权限 `0600`）：

1. **首次启动自动生成**：在首节点 **B1** 上运行 `cohere-hc coord serve --bootstrap ...`（或单机 `--local`）时，若 `<state-dir>/tokens.json` 不存在，会自动创建该文件（权限 `0600`）：
   ```json
   {
     "human_token": "chc_h_<48位随机十六进制>",
     "agent_token": "chc_a_<48位随机十六进制>",
     "cluster_secret": "chc_c_<48位随机十六进制>"
   }
   ```
   *（如需在启动 B1 前预创建，可使用 `openssl rand -hex 24` 按相同结构写入并执行 `chmod 0600`；已存在的有效文件会被直接复用而不会被覆盖。）*
2. **在运行 `--join` 之前拷贝至其余节点（B2 / B3）**：
   ```bash
   for host in user@100.64.0.2 user@100.64.0.3; do
     ssh "$host" 'mkdir -p ~/.local/state/cohere-hc && chmod 700 ~/.local/state/cohere-hc'
     scp ~/.local/state/cohere-hc/tokens.json "$host:~/.local/state/cohere-hc/tokens.json"
     ssh "$host" 'chmod 600 ~/.local/state/cohere-hc/tokens.json'
   done
   ```
3. **客户端字段映射**：
   - 人类操作端 CLI / `herdr-app` Mod（`~/.config/cohere-hc/client.json`）：填写 `"token": "<human_token>"`、`"cluster_secret": "<cluster_secret>"`、`"role": "human"`（在 B1 启动时传入 `--write-client-config` 可自动生成本机副本）。
   - 受限自主 Agent（`~/.config/cohere-hc/agent.json`）：运行 `cohere-hc coord write-agent-config`（或填写 `"token": "<agent_token>"`、`"role": "agent"`，**不要**填写 `cluster_secret`）。

### 最简默认启动命令（推荐）

```bash
# 节点 B1（首节点建群——必须显式指定 --advertise-http；--listen 与 --raft-addr 据此自动推导）
# 若本机 sshd 使用非 22 端口，可附加 --ssh-port 2222（加入集群后会持久化）
cohere-hc coord serve --bootstrap --advertise-http http://100.64.0.1:7420

# 节点 B2（全量热备 Voter——自动选择与种子节点网段/路由匹配的本地 IP）
cohere-hc coord serve --join http://100.64.0.1:7420 --ssh-port 2222

# 节点 B3（轻量见证 Witness——自动启用 cluster + ssh 传输并自动推导本地 IP）
cohere-hc coord serve --witness --join http://100.64.0.1:7420
```

> 若 B1/B2 协调端未安装本机 `hc`，可显式加 `--transport ssh`（或依赖默认 `--transport auto`，本机无 `hc` 时会自动切换为系统 `ssh`）。若 `ssh` 程序位于非默认路径，可传入 `--ssh-bin /path/to/ssh`（或设环境变量 `COHERE_HC_SSH_BIN`）。传入 `--ssh-port <N>`（或环境变量 `COHERE_HC_SSH_PORT`，或在 `<state-dir>/coord.json` 中设置 `"ssh_port"`）可宣告本机非 22 的 SSH 端口——该端口会持久化在 Raft `cluster_peers` 中，后续重启无需重复传参，且 `host add` 与 RTT 探测会自动继承。

### 配置 Linux `systemd --user` 后台服务（`cohere-hc-coord.service`）

#### 方式 A：使用 `scripts/install.sh` 自动生成

`scripts/install.sh` 会将静态二进制编译到 `~/.local/bin/cohere-hc`、同步 Agent Skill（除非传 `--no-install-skills` 或 `--role witness`），并生成 `~/.config/systemd/user/cohere-hc-coord.service`（`witness` 角色为 `cohere-hc-witness.service`），不会硬编码覆盖 `coord serve` 自动探测的主机名、集群模式或 Tailscale 绑定 IP：

```bash
# 单机本地协调端
./scripts/install.sh --role local

# 集群 B1（首节点 / 初始 Leader）
./scripts/install.sh --role coordinator --bootstrap --advertise-http http://100.64.0.1:7420

# 集群 B2（热备 Voter）
./scripts/install.sh --role coordinator --join http://100.64.0.1:7420 --ssh-port 2222

# 集群 B3（Witness 见证节点——生成 cohere-hc-witness.service）
./scripts/install.sh --role witness --join http://100.64.0.1:7420
```

#### 方式 B：手工创建 `~/.config/systemd/user/cohere-hc-coord.service`

```ini
[Unit]
Description=Cohere HC (coordinator)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
Environment="PATH=%h/.local/bin:/usr/local/bin:/usr/bin:/bin"
ExecStart=%h/.local/bin/cohere-hc coord serve --state-dir %h/.local/state/cohere-hc --bootstrap --advertise-http http://100.64.0.1:7420
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
```

*（加入节点将 `--bootstrap --advertise-http ...` 替换为 `--join http://100.64.0.1:7420`，按需加 `--ssh-port <N>`。）*

#### 启用、退出保活（`linger`）、从前台/`screen` 迁移与运维

1. 若本机已有前台或滚动发布 `screen` 包装进程（如 `SCREEN -dmS cohere-hc-... roll.py` 启动的 `~/.local/state/cohere-hc/releases/.../cohere-hc coord serve`），请先停止该 `screen` 包装进程及其子 `cohere-hc` 进程（`kill <old_pid>`），以释放 `7420`/`7421` 端口与 BoltDB/SQLite 锁。随后 `systemd --user` 会自动复用现有 `~/.local/state/cohere-hc` 中的 Raft 与 SQLite 状态（`cohere.db` 与 `raft/raft.db`，检测到 `raft/raft.db` 已存在时会自动跳过重复 `--bootstrap` / `--join`）。
2. 加载并启动用户服务：
   ```bash
   systemctl --user daemon-reload
   systemctl --user enable --now cohere-hc-coord.service
   ```
3. 开启用户 lingering，保证 SSH 登出后服务不退出、系统重启后自动拉起：
   ```bash
   sudo loginctl enable-linger "$USER"
   ```
4. 查看状态、实时日志与升级重启：
   ```bash
   systemctl --user status cohere-hc-coord.service
   journalctl --user -u cohere-hc-coord.service -f
   systemctl --user restart cohere-hc-coord.service
   ```

### 基于 RTT 的全自动择优切主

集群模式下，每个协调端节点默认每隔 `lt_timeout`（默认 **`60s`**）按严格的三层优先级评估一次延时：
1. **`herdr-app` 在线**：测量各 `cohere-hc` 节点到在线 `herdr-app` 客户端的延时（由 `cohere-hc mod` 心跳自动上报，也可通过 `herdr_app_probe_addr` 配置直连 TCP 探测）。
2. **`herdr-app` 不在线且有活跃任务**：测量各 `cohere-hc` 节点到当前运行有活跃任务的 `herdr-core`（`hc`）节点的平均延时。
3. **`herdr-app` 不在线且无活跃任务**：测量各 `cohere-hc` 节点到所有在线 `herdr-core`（`hc`）节点的平均延时。

当某个非 Witness 的全量候选节点连续 **`lt_times` 轮**（默认 **`2`**）有效延时比当前 Leader 改善至少 `lt_torr`（默认 **`50` ms**，设为 `0` 关闭）时，当前 Leader 会自动触发 `LeadershipTransferToServer`。

- 可通过启动参数（`--lt-torr 50 --lt-times 2 --lt-timeout 60s`）或 `<state-dir>/coord.json`（`--config`）配置：
  ```json
  {
    "lt_torr": 50,
    "lt_times": 2,
    "lt_timeout": "60s"
  }
  ```
- **后启动节点仅覆盖同名参数**：新节点加入或重启时若显式指定参数，**只有本次显式设置的参数**会覆盖现有集群策略，未指定的参数保留集群当前值。也可通过 `cohere-hc coord cluster rtt-policy [--lt-torr N] [--lt-times N] [--lt-timeout 60s]` 实时查看或修改。

### Raft 参数默认与覆盖配置

当 `<state-dir>/coord.json` 不存在或未设置对应字段时使用以下默认值。可在该文件中或 `coord serve --config` 指定的配置文件里覆盖任一字段：

| `coord.json` 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `raft_commit_timeout` | `1s` | 设置 Raft 的 `CommitTimeout`。调大可减少空闲期空的 `AppendEntries` RPC，但可能延后 Follower 在空闲期应用已提交条目的时机；新写入仍会立即触发复制。 |
| `raft_election_timeout` | `1500ms` | 设置 `HeartbeatTimeout` 与基础 `ElectionTimeout`；`LeaderLeaseTimeout` 取其一半（默认 `750ms`）。Witness 仅将其候选 `ElectionTimeout` 加倍（默认 `3s`）。调大可降低心跳流量，同时会延长检测 Leader 故障的时间。 |

请使用 Go duration 字符串（如 `"500ms"` 或 `"2s"`）。每个节点仅在启动时读取该配置；如需在全集群生效，请在所有投票节点上设置相同值并逐台重启。

### 完整显式参数（自定义端口 / Node ID / 同机多实例）

```bash
# 节点 B1
cohere-hc coord serve --mode cluster --transport ssh --ssh-bin /usr/bin/ssh --bootstrap \
  --node-id b1 --listen 100.64.0.1:7420 --raft-addr 100.64.0.1:7421 \
  --advertise-http http://100.64.0.1:7420

# 节点 B2
cohere-hc coord serve --mode cluster --transport ssh \
  --node-id b2 --listen 100.64.0.2:7420 --raft-addr 100.64.0.2:7421 \
  --advertise-http http://100.64.0.2:7420 --join http://100.64.0.1:7420

# 节点 B3（Witness 见证节点）
cohere-hc coord serve --mode cluster --witness --transport ssh \
  --node-id b3 --listen 100.64.0.3:7420 --raft-addr 100.64.0.3:7421 \
  --advertise-http http://100.64.0.3:7420 --join http://100.64.0.1:7420
```

注册执行节点（执行节点只需安装 `hc` 并开放可经所配系统 `ssh` 连接的常规 `sshd`；非 22 端口支持 `--ssh-port`、`user@host:port`、`ssh://user@host:port`，或自动继承集群节点的 `--ssh-port`）：

```bash
# 常驻 SSH 执行节点
cohere-hc host add --ssh liuk@gpu-c.tailnet.ts.net --ssh-port 2222 --slots 4 --gpu 1 --models local-llm

# 临时在线的笔记本 / macOS 节点——双路线兼容（共享同一永久 core.id）：
#   路线 B（免开 sshd 的出站反向桥接，推荐个人 Mac 使用）：
#     在 Herdr Mod「主机」页点击「一键接入本机 Agent」，或运行：
cohere-hc worker --name macbook --ephemeral=true --schedule-mode overflow
#     或通过 LaunchAgent / systemd 用户服务开机自启：
./scripts/install.sh --role desktop --with-worker
#   路线 A（入站 Tailscale/OpenSSH，支持快速离线检测与唤醒）：
cohere-hc host add --ssh liuk@macbook.tailnet.ts.net --name macbook --ephemeral --schedule-mode overflow

cohere-hc coord cluster status
```

**临时节点调度策略（`--schedule-mode`，可在 `主机` 页实时切换）**：
- `overflow`（`ephemeral` 节点默认，UI 显示为 `常驻优先`）：优先使用常驻 `normal` 节点；服务器忙碌或被显式指定时，临时节点自动承接溢出任务。
- `normal`（UI 显示为 `平等调度`）：在线期间与常驻节点平等参与调度。
- `manual_only`（UI 显示为 `仅面板协同`）：不参与自动批处理队列派发，但在 `会话` 页中支持完整跨节点消息、调用与手动启动。
- 若笔记本在跨节点 `panel.call` 自动回传途中休眠，已完成的结果会以 `pending_reply` 暂存在 Raft 中，待笔记本唤醒重连后自动补推。

### 跨节点 Agent 面板协同（UI 与 CLI）

除了 DAG 任务外，操作者还可以在 `cohere-hc` Herdr Mod 的 `会话` 标签页点击（或直接执行 `cohere-hc panel ...` CLI）来在同节点或不同 `herdr-core` 节点之间新建、查询、发消息、转交上下文或调用另一个 Agent 面板，并支持基于 OSC 7501 的自动监控与 Raft 持久化自动回传。

**Herdr 侧边栏 `Cohere HC` 界面速览**：
- **顶部操作栏**：`+` 新建跨节点 Agent 会话；`↻` 刷新集群与面板；在非 `Cohere HC` 布局的浮层内，提供 **`靠边停靠`**（左侧栏未停靠或已隐藏时显示；在 `main` 等内置只读布局下会自动克隆/复用 `main-cohere`）与 **`取消停靠`**（左侧栏已可见时显示）；停靠在边栏时均不显示停靠按钮；`×` 隐藏侧边栏或关闭浮层（独占 `Cohere HC` 布局的固定侧栏不显示 `×` 与停靠按钮）。随时可在命令面板搜索 **`Cohere HC: Open / Toggle Overlay`** 打开浮层，或选择 **`Cohere HC: Switch to Cohere Layout`** 切换到独立布局。
- **主标签页**：**`会话`**（跨节点实时 Agent 会话编排）、**`主机`**（双区主机卡片、点击详情监控与 `一键接入本机 Agent` 引导）、**`审批`**（审批、联动 macOS Dock 角标的阻塞告警，以及**`跨面板调用记录`**——手动/非 `auto_reply` 调用完成时会弹出可点击通知直达 `审批` 并展开对应卡片；卡片内提供 **`净结论` | `完整输出`** 切换，两种视图均配备常显垂直滚动条、支持滚轮/触控板滚动并在展开/切换/进入 `审批` 页时自动滚至底部；同时支持一行可选追问备注、一键 **`发回原源 (<name>)` / `插入焦点 (<name>)`** 仅 idle 投递，以及仅限人工角色的删除按钮，`agent` 返回 `403`）、**`任务`**（内置 `调度任务` | `验证产物` 切换）。标签栏最右侧的 **`⚙`** 设置图标**仅当当前活跃布局为 `Cohere HC`**（`cohere-hc` 或其克隆布局）时显示，在其他布局与浮层/面板中自动隐藏。
- **界面语言切换**：默认自动跟随系统语言；按 **`Cmd+Shift+P`** 打开命令面板，选择 **`Cohere HC: Language / 界面语言...`** 即可在 `跟随系统` / `简体中文` / `English` 间切换并持久化到 `~/.config/herdr-app/shared.json`。
- **会话页顶部控件**：筛选胶囊（**`全部`**、**`待处理`**、**`运行中`**、**`已完成`**）与源面板标签（点击 **`取当前聚焦为源`** 后显示 **`源(聚焦): "<当前标题>" ×`** 并随焦点实时切换；在列表手动点 **`设为源`** 则锁定为 **`源: host · name ×`**）。每次派发 `panel.call` 时均固化当时的源面板，后续焦点变化不影响回传目标。会话按紧急度自动分组（`待处理` → `已完成` → `运行中` → `空闲` → `终端` → `已结束`）。
- **点击会话行展开操作**（同一时刻仅展开一行）：
  - **`调用`**（主按钮）：向目标面板派发子任务（存在非自身源面板时默认开启 **`自动回传`**，并自动剥离工具过程日志仅回传末尾净结论），可配合 **`仅 idle 发送`**，点击 **`派发调用`**——Raft Leader 自动监控 OSC 7501 状态（阻塞时在 `审批` 页告警；完成后即使关闭 `herdr-app`、切换焦点或发生切主也能按派发时的源面板精准回传）。
  - **`聚焦`**（每行右侧另带 **`↗`** 快捷跳转按钮）：聚焦已打开的窗格（`pane.focus`）或预览后台终端（`terminal.peek`）。
  - **`预览`**：通过协调端内联读取任意本地/远端面板最近 60 行输出（常显垂直滚动条，自动滚动至底部最新输出）。
  - **`发消息`**：向目标面板发送文本（支持 **`仅 idle 发送`**）。
  - 次级操作：**`设为源`** / **`★ 当前源`**、**`转交上下文`**（选定源面板后出现在其他行，截取源面板最近 60 行及可选附注）、**`改名`**（仅运行中面板）、**`中断`**（`hc interrupt`）、**`结束`**（`hc kill`）。
- **典型 3 步联动流程**：点击 **`取当前聚焦为源`**（或在面板 A 展开后点 **`设为源`**）→ 展开面板 B 点击 **`调用`** → 填写子任务并保持 **`自动回传`** 选中，点击 **`派发调用`**。

```bash
# 列出所有在线 herdr-core 节点上的活跃 Agent 面板
cohere-hc panel ls

# 在远端节点启动交互式 Agent 面板（可选 --space 让其显示在 herdr-app 窗口中）
cohere-hc panel spawn --host "$CORE_B" --name trainer --cwd /srv/exp -- claude

# 读取最近输出、重命名运行中面板、发消息（仅在 idle 时发送）或跨面板转交上下文
cohere-hc panel read --host "$CORE_B" --terminal t1 --lines 80
cohere-hc panel rename --host "$CORE_B" --terminal t1 --name "gpu-benchmark"
cohere-hc panel send --host "$CORE_B" --terminal t1 --if idle --text "Check GPU memory"
cohere-hc panel handoff --from-host "$CORE_A" --from t1 --to-host "$CORE_B" --to t1 --note "Profile this bottleneck"

# 调用另一面板（默认 Pull 模式 --auto-reply=false，不污染源面板 stdin 上下文）
# （--from-host 与 --from 会自动从 $COHERE_HOST_ID / 本机 hc 及 $HC_TERMINAL_ID 探测）
cohere-hc panel call --to-host "$CORE_B" --to t1 \
  --result-file auto --wait --timeout 60s --prompt "Run benchmark suite and summarize p99 latency"
cohere-hc panel status <call_id>
cohere-hc panel wait --children any --timeout 60s
cohere-hc panel reply <call_id> --text "Summary ready"
cohere-hc panel calls
```

### 让 `herdr-app` 与 `herdr-core` 中的 Agent 自主协调子 Agent

`cohere-hc` 内置了 Agent 技能手册（`cohere-hc --skill`）以及即用型 `herdr-core` 模板（`cohere-lead`、`cohere-worker`），让已有编程 Agent（**Claude Code**、**Codex**、**Grok Build CLI**、**GitHub Copilot CLI**、**Gemini CLI**、**Antigravity CLI**、**Pi**、**OpenCode**、**Cursor**、`.agents` 及任意自定义 CLI）自动发现并安全执行 **2×2 本机 / 跨节点 × Panel / NoPanel** 协同调度：

```bash
# 1. 打印内置 Agent 技能手册（与 `hc --skill`、`herdr-app --skill` 一致）
cohere-hc --skill

# 2. 在本机安装 SKILL.md（覆盖全部 10 大 Agent 目录：
#    Claude / Codex / Grok / Copilot / Gemini CLI / Antigravity / Pi / OpenCode / Cursor / .agents）、
#    herdr-core 模板与 herdr-app AGENTS.local.md
#    （注：`./scripts/install.sh --role desktop` 及 `local`、`worker`、`coordinator` 会自动执行此步骤）
cohere-hc skill install --target all

# 3. 一键推送 SKILL.md + 模板 + 受限 agent.json（0600）到所有在线远端节点
cohere-hc skill install --host all --target all

# 4. 可选：手工生成受限 role="agent" 客户端配置
#    （非 Witness 协调端启动时会自动维护 ~/.config/cohere-hc/agent.json，
#    且无 client.json 时 CLI 会自动回退读取 agent.json；
#    允许 panel spawn/exec/read/send/handoff/call，禁止 --force 绕过阻塞及结束非 cohere 普通 shell，
#    并对人类审批闸门严格返回 403 agent_role_forbidden）
cohere-hc coord write-agent-config --actor agent-gpu --dest ~/.config/cohere-hc/agent.json
```

**2×2 本机 / 跨节点 × Panel / NoPanel 速查**：
- **省略 `--host` / `--to-host`（或传 `self`）**：自动经本机 `hc` / `$COHERE_HOST_ID` 路由到当前 Agent 所在节点；传入**主机名**（如 `gpu.pve`）、**`core.id` 前缀**（≥ 6 位）或完整 `core.id` 可路由到其他节点。
- **Panel 模式**（交互式终端，可选 `--space <id>`）：`cohere-hc panel spawn` 或 `cohere-hc panel call --to <addr> --result-file auto --wait`。
- **NoPanel 模式**（无界面后台或一次性 RPC，即使在 `hc` 外部 `$HC_TERMINAL_ID` 为空也同样可用）：
  ```bash
  # 无界面子 Agent，完成后自动清理并按有界 Check-in 等待返回 JSON（默认 --auto-reply=false）
  cohere-hc panel call --to-host gpu.pve --no-panel --auto-clean --result-file auto --wait --prompt "Summarize failing tests" -- claude

  # 在本机或任意远端节点执行无界面一次性命令（含免开 sshd 的 reverse_hc 笔记本）
  cohere-hc panel exec --host gpu.pve --raw -- pytest -q tests/smoke.py
  ```

### 自闭环多 Agent 协同协议与 `herdr-core` 解耦设计

1. **全拓扑与 NAT / 隔离网段穿透**：所有跨面板调用（`panel.call` / `status` / `wait` / `reply`）统一经 `cohere-hc` 协调集群中转，不要求执行节点之间直连 SSH 或互相配对 `hc machine`。因此在处于 NAT 后的 macOS 笔记本（`reverse_hc` `cohere-hc worker`）以及 B、C 节点无法互连 SSH 的隔离算力网段下同样畅通。
2. **Pull 优先的 CLI/Skill 安全机制与仅 idle 投递的 `<cohere-reply>` 信封**：
   - 自主 Agent CLI 调用默认 `--auto-reply=false`（Pull 优先），避免子 Agent 结果在父 Agent 回合中途插入 stdin 打乱上下文；父 Agent 通过 `cohere-hc panel status <call_id>`（返回 `should_wait` / `recommended_action`）查看状态，并通过 `cohere-hc panel wait <call_id>` 或 `cohere-hc panel wait --children any|all --timeout 60s` 等待（免 `sleep` 轮询；有界 check-in 超时以退出码 `0` 返回 `should_wait: true`）。
   - UI 的 `自动回传` 与 `审批` 页一键投递会注入 `<cohere-reply> ... </cohere-reply>` 参考信封，并严格受 `--if idle` 保护（源面板忙碌或休眠时自动暂存为 `pending_reply`）。
3. **双通道结果回收（显式 `panel reply` + OSC 7501 `done` 增量兜底与净结论提取）**：
   - 已安装 `cohere-hc` 与 `SKILL.md` 的子 Agent 会收到 `$COHERE_CALL_ID`，可通过 `cohere-hc panel reply --text/--file`（或 `--blocked`）主动回传干净结论。
   - 即使目标节点未安装 `cohere-hc` 或 `SKILL.md`，协调端也会记录派发前基线、监听 OSC 7501 `done`/退出事件，提取 UTF-8 rune 安全的终端增量输出，并自动剥离前置工具/shell 日志（如 Pi `Took X.Xs`、Codex `Ran N commands`、Claude `⎿` 轨迹），将 **`净结论`** 与 **`完整输出`** 分离展示。
4. **与 `herdr-core`（`hc`）低耦合**：
   - `cohere-hc` 仅依赖 `hc` 的单节点终端生命周期与 I/O CLI 原语（`server status`、`ls`、`run`、`screen`、`send`、`interrupt`、`kill`、`events` / OSC 7501），不绑定 `hc` 内部的多 Agent 树。只要 `herdr-core` 保持基础终端 CLI 兼容，即使其变更内部多 Agent 协同机制，`cohere-hc` 仍可继续兼容。

#### 各节点角色需要安装哪些组件（`cohere-hc` / Skill / `tokens.json` / `client.json`）？

`cohere-hc` 是服务端与客户端合一的单文件二进制。`cohere-hc coord serve` 服务端本身**从不读取 `client.json`**（只读 `~/.local/state/cohere-hc/tokens.json`）；而任何需要主动发起调度的节点（桌面 UI 或自主 Agent Skill），即便不跑 `coord serve`，也必须安装 `cohere-hc` 作为 **CLI 客户端**：

| 节点角色 | `cohere-hc` 二进制与后台服务 | `hc`（`herdr-core`） | Agent `SKILL.md` | `tokens.json` | `client.json` / `agent.json` 与 `actor_name` |
| --- | --- | --- | --- | --- | --- |
| 桌面控制端（`herdr-app` / 人工 CLI） | **必须**（Mod/CLI 客户端模式；本机 Agent 接入可选跑 `cohere-hc worker`；无需 `coord serve`） | 本机会话需要 | **已安装**（`./scripts/install.sh --role desktop` 同步 `--target all`） | 不需要 | `client.json` **必须**（`role: "human"`，`human_token` + `cluster_secret`，`actor_name: "mac-operator"`） |
| 跑自主 Agent 的 `herdr-core` 节点（Agent 通过 Skill 发起调度） | **必须**（仅作 CLI 客户端使用，无需跑 `coord serve` 服务） | **必须** | **必须** | 不需要 | `agent.json` 或 `client.json` **必须**（`role: "agent"`，仅填 `agent_token`，`actor_name: "agent-<节点名>"`；不要填 `cluster_secret`；无 `client.json` 时 CLI 自动回退读取 `agent.json`） |
| 纯被动 SSH 调度 `herdr-core` 节点（仅接任务/调用，不调别人） | **非必须**（仅免 `sshd` 的 `reverse_hc` `cohere-hc worker` 必装；若子 Agent 想主动 `cohere-hc panel reply` 可选装） | **必须** | **可选**（装了 `cohere-hc` 时推荐安装；不装时 OSC `done` + 增量提取自动兜底） | 不需要 | 不需要（若子 Agent 用 `cohere-hc panel reply` 可配 `agent.json`） |
| 协调端节点（Leader / 热备 Voter） | **必须**（通过 `systemd --user` 运行 `cohere-hc coord serve`） | 可选（`--transport ssh` / `auto` 支持零 `hc`） | 若本机也跑 Agent 则默认同步 | **必须**（集群一致） | 自动维护 `agent.json`；`client.json` 可选（本地管理 CLI 用 `--write-client-config`，`actor_name: "coord-<node-id>"`） |
| 纯 Witness 见证节点（`--role witness`） | **必须**（运行 `cohere-hc coord serve --witness`） | **不需要** | **不需要** | **必须**（集群一致） | **不需要** |

**自主 Agent 节点“仅作客户端（不跑协调服务）”极简部署**：
1. 编译或拷贝静态单文件二进制到 `~/.local/bin/cohere-hc`（`CGO_ENABLED=0 go build -o ~/.local/bin/cohere-hc ./cmd/cohere-hc`，零 C 动态库依赖）。
2. 在持有 `tokens.json` 的协调端执行一条命令，即可同时下发全部 10 个 Agent 的 `SKILL.md`、`herdr-core` 模板与 `0600` 权限的 `~/.config/cohere-hc/agent.json`：
   ```bash
   cohere-hc skill install --host <节点名或all> --target all
   ```

> **为什么推荐 `agent-<节点名>`？** `actor_name` 会随请求头 `X-Cohere-Actor` 写入新启动面板的标签 `cohere.created_by`（如 Mod 卡片显示 `t5 · by agent-gpu`）、`panel_calls.created_by` 以及 SQLite 审计日志。与节点自定义名保持一致可以直观分辨跨节点调用来源，且不影响路由（基于 `core.id`）或鉴权（基于 `token`）。

在桌面/CLI 客户端配置 `~/.config/cohere-hc/client.json`（权限 `0600`），写入全部协调端地址以支持自动发现 Leader 与故障切换：

```json
{
  "coordinator_urls": [
    "http://100.64.0.1:7420",
    "http://100.64.0.2:7420",
    "http://100.64.0.3:7420"
  ],
  "token": "chc_h_...",
  "cluster_secret": "chc_c_...",
  "role": "human",
  "actor_name": "alice"
}
```

自主 Agent `herdr-core` 节点的受限配置示例（`~/.config/cohere-hc/client.json`，权限 `0600`，使用 `agent_token` 且不填 `cluster_secret`）：

```json
{
  "coordinator_urls": [
    "http://100.64.0.1:7420",
    "http://100.64.0.2:7420",
    "http://100.64.0.3:7420"
  ],
  "token": "chc_a_REPLACE_WITH_AGENT_TOKEN",
  "role": "agent",
  "actor_name": "agent-gpu"
}
```

### 紧急孤岛恢复（单节点降级续跑）

当集群永久失去多数派且你确定需要让唯一存活节点独立续跑时：

```bash
# 请先停止该节点上的协调端服务，再执行孤岛恢复：
cohere-hc coord recover-single --state-dir ~/.local/state/cohere-hc --node-id b2 --raft-addr 100.64.0.2:7421
```

## 验证与人工复核

- 自动化 Go 竞态测试（覆盖 3 节点 / Witness Raft 切主与 SSH 直连传输）：`go test -race -count=1 ./...`
- Herdr Mod 单元测试：`node --test herdr/mods/cohere-hc/test/mod.test.mjs`
- 实机 `hc` 能力检测：`./scripts/verify_hc.sh`
- 实机本地端到端回归：`./scripts/e2e_local.sh`
- 完整人工复核与验收手册：[docs/MANUAL_TEST_GUIDE.zh-CN.md](docs/MANUAL_TEST_GUIDE.zh-CN.md)

## 在线备份与恢复

`cohere-hc` 将全部状态、审批、产物版本、中转记录与事件日志持久化在本地 SQLite WAL 数据库中（`~/.local/state/cohere-hc/cohere.db`，严格拒绝 NFS/SMB/SSHFS）。

```bash
# 协调端运行期间执行在线一致性备份：
cohere-hc coord backup --dest /backups/cohere-$(date +%F).db
```

## 安全边界声明

`cohere-hc` 负责执行主机/模型准入策略、挂载防逃逸检查、角色权限隔离（`human` 与 `agent` Token）、Raft 多数派围栏，以及对协调端托管的跨域传输进行显式清单审批。**它不提供操作系统级沙箱或网络出口封禁**；运行中 Agent 的文件系统权限、模型端点访问与网络边界仍由操作者自行保障。

## 许可证

本项目采用 GNU Affero 通用公共许可证第 3 版（`AGPL-3.0-only`）。[许可证全文](LICENSE)
