# Cohere HC (`cohere-hc`) 人工复核测试手册

[English](MANUAL_TEST_GUIDE.md) | **简体中文**

本手册用于对 `cohere-hc` 的核心功能、多节点调度、数据合规红线、故障恢复与 Herdr 桌面体验进行系统性人工复核与验收。

---

## 0. 复核前准备与隔离约定

### 0.1 前置依赖
- **Go 1.23+**（用于构建 `CGO_ENABLED=0` 静态单二进制与运行 `-race` 测试）
- **`hc` (`herdr-core`) 0.1.22+**（执行节点与 Agent 节点必须；`--transport ssh` / `auto` 协调端可选，Witness 节点不需要）
- **`cohere-hc` 二进制**：纯被动 SSH 执行节点**无需**安装 `cohere-hc`；桌面 UI 机、`reverse_hc` worker 节点以及需要主动发起调度的自主 Agent 节点则需以客户端/worker 模式安装 `cohere-hc`（无需跑 `coord serve`）
- **Python 3**（用于远端挂载核验与分块传输）
- **Node.js 18+**（运行 Herdr Mod 单元测试）
- **桌面端 `herdr-app`**（仅第 7 节桌面 UI 联调需要，要求 macOS 或 glibc ≥ 2.35 的 Linux）

### 0.2 构建静态二进制
```bash
CGO_ENABLED=0 go build -o ./cohere-hc ./cmd/cohere-hc
./cohere-hc version
file ./cohere-hc   # 应显示 statically linked
```

### 0.3 隔离测试环境（避免影响日常 `hc` 会话）
本地人工测试建议在独立临时目录和独立 `HC_SESSION` 中进行，结束后执行 `hc server stop` 清理：
```bash
export TEST_ROOT="$(mktemp -d /tmp/chc-manual.XXXXXX)"
mkdir -p "$TEST_ROOT"/{st,cf,rn,state,work}
export XDG_STATE_HOME="$TEST_ROOT/st"
export XDG_CONFIG_HOME="$TEST_ROOT/cf"
export XDG_RUNTIME_DIR="$TEST_ROOT/rn"
export HC_SESSION="man"
export COHERE_HC_CONFIG="$TEST_ROOT/cf/cohere-hc/client.json"
export COHERE_HC_STATE_DIR="$TEST_ROOT/state"
```
> 注意：Unix Domain Socket 路径存在 107 字节长度上限，因此 `TEST_ROOT` 与 `HC_SESSION` 应保持简短（例如 `/tmp/chc-manual.XXXXXX` + `man`）。

---

## 1. 自动化基线复核

在进行实机手测前，先运行全部自动化回归验证作为基线：

```bash
# 1. 全量 Go 竞态测试（覆盖 DAG、挂载防逃逸、SQLite CAS、9 MiB 分块中转、多节点与角色鉴权）
go test -race -count=1 ./...

# 2. Herdr Mod 逻辑与契约单测
node --test herdr/mods/cohere-hc/test/mod.test.mjs

# 3. 实机 hc 能力验证（core.id、OSC 7501、hc connect、>1 MiB 分块读写）
./scripts/verify_hc.sh

# 4. 实机纯本地非 Git 端到端回归
./scripts/e2e_local.sh
```

**预期结果**：4 条命令全部退出码 `0`，无竞态告警或校验失败。

---

## 2. 场景一：纯本地无 Git 目录全闭环（命令 + Agent + OSC 7501 + 人工签收）

**目标**：验证在普通文件夹（不含 `.git`）下，本地协调端完成“计划审批 → 执行 → OSC 7501 人工问答接管 → 产物校验 → 按版本人工签收”。

### 2.1 启动协调端并检查健康度
在终端 1 运行：
```bash
./cohere-hc coord serve --local --listen 127.0.0.1:7420 --state-dir "$COHERE_HC_STATE_DIR"
```
在终端 2（需导出相同隔离环境变量）验证：
```bash
# 检查 client.json 权限为 0600
ls -l "$COHERE_HC_CONFIG"

# 健康检查
./cohere-hc doctor
```
**复核要点**：
- `doctor` 输出中 `hc.ok == true`、`sqlite.ok == true`、`coordinator.ok == true`。
- `client.json` 权限严格为 `-rw-------`（`0600`）。

### 2.2 准备普通非 Git 目录并登记挂载
```bash
echo "study-sentinel-v1" > "$TEST_ROOT/work/.sentinel"
SENT_SHA="$(sha256sum "$TEST_ROOT/work/.sentinel" | awk '{print $1}')"
printf "sample,value\nA,10\nB,25\n" > "$TEST_ROOT/work/input.csv"

HOST_ID="$(./cohere-hc host ls | python3 -c 'import sys,json; print(json.load(sys.stdin)[0]["id"])')"
./cohere-hc domain create --id local --name "Local Study"
./cohere-hc mount add \
  --host "$HOST_ID" \
  --domain local \
  --root study \
  --path "$TEST_ROOT/work" \
  --rw rw \
  --sentinel .sentinel \
  --sentinel-sha "$SENT_SHA"
```
确认 `$TEST_ROOT/work` 下不存在 `.git` 目录。

### 2.3 提交含 OSC 7501 阻塞与人工签收的计划
```bash
PROJ_ID="$(./cohere-hc project create --name "manual-local" --hosts "$HOST_ID" | python3 -c 'import sys,json; print(json.load(sys.stdin)["result"]["id"])')"
GOAL_ID="$(./cohere-hc goal create --project "$PROJ_ID" --title "Manual Local Check" | python3 -c 'import sys,json; print(json.load(sys.stdin)["result"]["id"])')"

cat > "$TEST_ROOT/plan1.json" <<EOF
{
  "goal_id": "$GOAL_ID",
  "summary": "Local non-Git task with OSC 7501 blocked pause",
  "tasks": [
    {
      "id": "t-local-1",
      "title": "Interactive Shell Step",
      "command": [
        "/bin/sh", "-c",
        "printf '\\\\033]7501;state=working;msg=preparing\\\\007'; printf '\\\\033]7501;state=blocked;kind=question;msg=Press Enter to continue\\\\007'; read _ans; printf '\\\\033]7501;state=working;msg=writing\\\\007'; wc -l input.csv > report.txt; printf '\\\\033]7501;state=done\\\\007'"
      ],
      "workdir_uri": "local/study",
      "inputs": [{"uri": "local/study:input.csv", "required": true}],
      "outputs": [{"uri": "local/study:report.txt", "required": true}],
      "requires_human_review": true
    }
  ]
}
EOF

PLAN_APP="$(./cohere-hc plan create --file "$TEST_ROOT/plan1.json" | python3 -c 'import sys,json; print(json.load(sys.stdin)["result"]["approval"]["id"])')"
./cohere-hc approve plan "$PLAN_APP"
```

### 2.4 人工接管 OSC 7501 阻塞并签收成果
1. 等待 1~2 秒后执行 `./cohere-hc task ls`，确认 `t-local-1` 状态变为 `waiting_human`。
2. 检查节点本地生成的引用优先上下文包：
   ```bash
   ls -la "$TEST_ROOT/work/.cohere-attempts"/*/
   cat "$TEST_ROOT/work/.cohere-attempts"/*/BRIEF.md
   ```
   确认只引用了授权输入路径与摘要，未拷贝整目录树。
3. 通过 `hc` 接管终端并按回车放行：
   ```bash
   hc ls --label cohere.task=t-local-1
   # 记下地址如 t1，执行 attach（按回车继续，或用 hc keys t1 enter）
   hc attach t1
   ```
4. 终端退出后执行 `./cohere-hc task ls` 与 `./cohere-hc approve ls`，确认任务进入 `awaiting_review` 且生成 `artifact_review` 审批卡。
5. 查看产物清单与 SHA-256，并签收：
   ```bash
   ./cohere-hc artifact ls --task t-local-1
   REV_APP="$(./cohere-hc approve ls | python3 -c 'import sys,json; print(json.load(sys.stdin)[0]["id"])')"
   ./cohere-hc approve review "$REV_APP" --note "manual verified"
   ./cohere-hc task ls   # 确认 status == "done"
   ```
6. **可选 Agent 实测**：将 `command` 替换为 `["claude"]` 或 `["codex", "--no-daemon"]`（注意 Codex 必须带 `--no-daemon`），重复上述启动与接管流程。

---

## 3. 场景二：多节点共享存储科研流（桌面离线 + 同域零复制）

**前置拓扑**：
- **节点 B（常在线协调端）**：运行 `cohere-hc coord serve --listen <内网/Tailscale-IP>:7420`，并通过 `hc machine add node-c <ssh-target>` 连接节点 C。
- **节点 C（纯执行节点）**：仅安装 `hc`，**不安装 `cohere-hc`**。
- **节点 A（桌面端）**：`~/.config/cohere-hc/client.json` 指向节点 B。
- B 与 C 将同一共享存储目录分别挂载到不同绝对路径（例如 B 上 `/mnt/nfs-lab`，C 上 `/data/shared-lab`），两处均包含同一哨兵文件 `.sentinel`。

### 3.1 复核步骤
1. 在 B 或 A 上执行节点同步并登记挂载：
   ```bash
   cohere-hc host sync
   cohere-hc host ls   # 记录 B 的 CORE_B 与 C 的 CORE_C
   cohere-hc domain create --id lab --name "Lab Shared" --restricted
   cohere-hc mount add --host "$CORE_B" --domain lab --root papers --path /mnt/nfs-lab --rw rw --sentinel .sentinel --sentinel-sha "$SENT_SHA"
   cohere-hc mount add --host "$CORE_C" --domain lab --root papers --path /data/shared-lab --rw rw --sentinel .sentinel --sentinel-sha "$SENT_SHA"
   ```
2. 创建受限项目（白名单仅含 `CORE_B,CORE_C`）：
   ```bash
   cohere-hc project create --name "shared-research" --hosts "$CORE_B,$CORE_C" --restricted
   ```
3. 提交三任务 DAG 计划：
   - `t-csv`（限定 `allowed_hosts: [CORE_B]`，读 `lab/papers:study/input.csv`，产出 `lab/papers:study/csv_summary.json`）
   - `t-paper`（限定 `allowed_hosts: [CORE_C]`，读 `lab/papers:study/paper.txt`，产出 `lab/papers:study/paper_notes.md`）
   - `t-report`（依赖 `t-csv` 与 `t-paper`，`requires_human_review: true`，产出 `lab/papers:study/final_report.md`）
4. 在桌面 A 上批准计划（`cohere-hc approve plan <id>`）后，**立即关闭桌面 A 的 Herdr 并断开 A 的网络**。
5. 等待任务运行完毕后恢复 A 的连接，执行：
   ```bash
   cohere-hc task ls
   cohere-hc artifact ls
   ```

### 3.2 复核要点
- 桌面 A 离线期间，B 与 C 并行完成 `t-csv` / `t-paper`，并自动解锁执行 `t-report` 直至 `awaiting_review`。
- 在 B 上检查 `$COHERE_HC_STATE_DIR/staging/` 为空，数据库中 `transfers` 表无记录（同域共享存储**零拷贝、传输字节数为 0**）。
- A 未获传输批准前，通过 CLI/Mod 仅能看到元数据、SHA-256 与摘要，无法直接拉取原始受限文件。

---

## 4. 场景三：白名单拥塞、去重忙碌卡与双向破例授权

**目标**：验证白名单满载时的去重忙碌卡、等待恢复自动作废、以及“选破例节点 ≠ 批传输”与双向独立审批。

### 4.1 复核步骤
1. 将白名单节点（如 B）槽位设为 `1`：`cohere-hc host configure --id "$CORE_B" --slots 1 --models local-llm`。
2. 确保非白名单节点 A 在线且不挂载 `lab/papers`，配置 `cohere-hc host configure --id "$CORE_A" --slots 1 --models local-llm`。
3. 提交两个任务：`t-01-occupy`（长时间占用 B 的唯一槽位，如 `sleep 60`）与 `t-02-csv`（输入包含 `lab/papers:study/desensitized.csv` 与 `lab/papers:study/raw_paper.pdf`，输出 `lab/papers:study/result.csv`）。
4. 批准计划，等待 2 个调度周期，执行 `cohere-hc approve ls`：
   - **复核点 1（去重）**：尽管经过多次调度扫描，同一 `(t-02-csv, plan_revision_id)` 仅存在 **1 张** `busy_exception` 卡。
5. **分支 A（继续等待自动恢复）**：等待或取消 `t-01-occupy` 释放 B 的槽位，确认 `t-02-csv` 自动在 B 上启动，且原 `busy_exception` 卡状态自动变为 `superseded`。
6. **分支 B（一次性破例指派到 A + 双向清单审批）**：重新制造拥塞，对 `busy_exception` 卡执行：
   ```bash
   cohere-hc approve busy "$BUSY_APP_ID" --host "$CORE_A"
   ```
   - **复核点 2（选节点 ≠ 批传输）**：此时查看 `cohere-hc task ls`，`t-02-csv` 必须处于 `waiting_transfer_approval`；核验节点 A 上未收到任何文件且 `hc ls` 无新终端启动（**零复制、零启动**）。
7. 仅准备脱敏 CSV 的入站传输清单（故意排除 `raw_paper.pdf`）：
   ```bash
   cohere-hc transfer prepare-in t-02-csv --host "$CORE_A" --only lab/papers:study/desensitized.csv --dest-dir /tmp/node-a-in
   ```
   查看 `cohere-hc approve ls` 中生成的 `transfer_in` 卡片，逐项核对文件 URI、SHA-256、大小与 TTL，然后批准并执行：
   ```bash
   cohere-hc approve transfer "$XFR_IN_APP_ID"
   cohere-hc transfer execute "$XFR_IN_ID"
   ```
   - **复核点 3（最小授权落盘）**：确认 `/tmp/node-a-in/lab/papers/study/desensitized.csv` 存在且内容一致，而 `raw_paper.pdf` **绝对不存在**于节点 A，且协调端临时中转目录已被自动清理。
8. 待节点 A 上的 `t-02-csv` 将产物写入尝试暂存目录并退出 `0` 后，检查 `cohere-hc approve ls`：
   - **复核点 4（独立回传审批）**：确认任务处于 `waiting_output_transfer` 并生成独立的 `transfer_out` 审批卡。批准并执行后，产物经 SHA-256 校验原子落盘回节点 B 的 `lab/papers:study/result.csv`，任务进入 `done`（或 `awaiting_review`）。
9. **模型策略不可放宽复核**：提交 `model_service: "unapproved-model"` 的任务，确认在计划创建或调度时直接拒绝（`model_policy_denied`），即使破例也不放宽。

---

## 5. 场景四：故障、安全红线、角色隔离与备份恢复复核

### 5.1 Agent 角色越权拦截（人工控制红线）
读取 `$COHERE_HC_STATE_DIR/tokens.json` 中的 `agent_token`，构造临时 Agent 配置文件：
```bash
AGENT_TOK="$(python3 -c "import json; print(json.load(open('$COHERE_HC_STATE_DIR/tokens.json'))['agent_token'])")"
COORD_URL="$(python3 -c "import json; print(json.load(open('$COHERE_HC_CONFIG'))['coordinator_url'])")"
cat > "$TEST_ROOT/agent.json" <<EOF
{"coordinator_url": "$COORD_URL", "token": "$AGENT_TOK", "role": "agent", "actor_name": "test-agent"}
EOF
chmod 0600 "$TEST_ROOT/agent.json"

# 尝试使用 Agent Token 审批计划（必须返回 HTTP 403 agent_role_forbidden）
COHERE_HC_CONFIG="$TEST_ROOT/agent.json" ./cohere-hc approve plan appr_dummy
```
**预期结果**：返回 `coordinator HTTP 403: {"detail":"action \"plan.approve\" requires human operator role","error":"agent_role_forbidden"}`。

### 5.2 存储挂载与防逃逸安全核验
```bash
# 1. 空目录挂载必须被拒绝，且缺失目录绝不被自动创建
mkdir -p "$TEST_ROOT/empty_mnt"
./cohere-hc mount add --host "$HOST_ID" --domain local --root bad1 --path "$TEST_ROOT/empty_mnt"
./cohere-hc mount add --host "$HOST_ID" --domain local --root bad2 --path "$TEST_ROOT/nonexistent_mnt"
test ! -e "$TEST_ROOT/nonexistent_mnt"   # 必须不存在

# 2. 路径穿越 URI 必须在 plan.create 时被拒绝
# （将 plan JSON 中的输入 URI 改为 "local/study:../secret.txt"，应报 invalid logical URI）

# 3. 符号链接指向挂载外目录必须在派发前被拦截并释放槽位
ln -s /etc/hosts "$TEST_ROOT/work/escape.txt"
# 提交读取 local/study:escape.txt 的任务并批准，确认被拦截且未启动终端
```

### 5.3 双击幂等（`command_id`）核验
```bash
./cohere-hc mod action --command-id "cmd-manual-idem-1" --action "plan.approve" --payload "{\"approval_id\":\"$PLAN_APP\"}"
./cohere-hc mod action --command-id "cmd-manual-idem-1" --action "plan.approve" --payload "{\"approval_id\":\"$PLAN_APP\"}"
```
**预期结果**：第二次调用返回 `"replayed": true` 且 `result` 与第一次完全一致，无二次执行。

### 5.4 协调端重启对账与在线备份恢复
1. 启动一个耗时 15 秒的任务（如 `sleep 15 && echo ok > after_restart.txt`）。
2. 在任务运行期间执行在线备份：
   ```bash
   ./cohere-hc coord backup --dest "$TEST_ROOT/cohere-backup.db"
   ls -lh "$TEST_ROOT/cohere-backup.db"
   ```
3. `Ctrl-C` 停止 `cohere-hc coord serve`，等待 16 秒（期间 `hc` 终端仍在后台独立跑完并退出）。
4. 重新启动 `cohere-hc coord serve --local --listen 127.0.0.1:7420 --state-dir "$COHERE_HC_STATE_DIR"`。
5. 执行 `./cohere-hc task ls`：
   - **预期结果**：协调端自动通过 `hc ls --all` 对账，发现已干净退出的终端并核验 `after_restart.txt`，自动流转至 `done` / `awaiting_review`。

### 5.5 取消语义与 `unknown` 安全锁核验
- **取消**：对运行中长任务执行 `./cohere-hc task cancel <task_id>`，确认先撤销发布权再终止终端，最终状态 `canceled` 且主机槽位释放，下游任务保持 `waiting_deps`。
- **`unknown` 锁**：若在任务运行中人为 kill 掉远端 `hc` 节点或断开网络，对账后任务进入 `unknown` 并生成 `unknown_resolve` 卡，下游保持阻塞；对非幂等任务执行 `task resolve-unknown <id> --resolution retry` 必须被拒绝，仅允许 `--resolution fail`。

---

## 6. 场景五：V2 嵌入式 Raft 弹性集群 + 零 `hc` 协调端 + 切主与孤岛恢复复核

**目标**：验证通过 Tailscale Mesh 组建 2+1（Witness）或 3 节点高可用协调集群、协调端完全不装 `hc` 经 SSH 直连执行节点、Follower 透明转发、Leader 宕机自动接管对账，以及失多数派只读锁定与 `recover-single` 显式恢复。

### 6.1 零 `hc` 协调端与系统 SSH 节点纳管
1. **生成并分发集群凭据 `tokens.json`（权限 `0600`）**：
   - **自动生成**：首次在首节点 **B1** 启动 `cohere-hc coord serve --bootstrap --advertise-http http://100.64.0.1:7420` 时，程序会自动在 `<state-dir>/tokens.json`（默认 `~/.local/state/cohere-hc/tokens.json`，权限 `0600`）生成 3 组随机密钥：
     ```json
     {
       "human_token": "chc_h_<48位随机十六进制>",
       "agent_token": "chc_a_<48位随机十六进制>",
       "cluster_secret": "chc_c_<48位随机十六进制>"
     }
     ```
     （也支持启动前手工用 `openssl rand -hex 24` 按同结构预创建并 `chmod 0600`，程序检测到有效文件后会直接复用、不会覆盖。）
   - **拷贝到后续节点 B2 / B3**（务必在 B2 / B3 执行 `--join` 之前完成）：
     ```bash
     for host in user@100.64.0.2 user@100.64.0.3; do
       ssh "$host" 'mkdir -p ~/.local/state/cohere-hc && chmod 700 ~/.local/state/cohere-hc'
       scp ~/.local/state/cohere-hc/tokens.json "$host:~/.local/state/cohere-hc/tokens.json"
       ssh "$host" 'chmod 600 ~/.local/state/cohere-hc/tokens.json'
     done
     ```
2. **启动 3 节点集群**：
   - **最简默认启动形式（推荐）**：首节点 `--bootstrap` 必须显式指定 `--advertise-http`（程序自动据此推导本机 `--listen` 与 `--raft-addr`）；后续节点只要传入 `--join` 或 `--witness --join`，即自动开启 `--mode cluster`、以本机主机名为 `--node-id`、按 `--join` 目标 IP 所属网段 / Tailscale `100.64.0.0/10` / 系统路由表自动选出本机监听 IP，默认端口为 `7420`（HTTP）与 `7421`（Raft），`--advertise-http` 自动推导；本机无 `hc` 时默认 `--transport auto` 会自动走系统 `ssh`：
     ```bash
     # 节点 B1（首节点建群：显式指定 --advertise-http，自动推导 --listen 与 --raft-addr；如本机 sshd 非 22 端口可加 --ssh-port 2222）
     cohere-hc coord serve --bootstrap --advertise-http http://100.64.0.1:7420

     # 节点 B2（自动匹配 --join 所属网段的本机 IP；可选 --ssh-port 2222 宣告本机非 22 SSH 端口并持久化到 Raft 集群）
     cohere-hc coord serve --join http://100.64.0.1:7420 --ssh-port 2222

     # 节点 B3（轻量见证 Witness：不跑调度与中转，仅投票）
     cohere-hc coord serve --witness --join http://100.64.0.1:7420
     ```
   - **非 22 端口 SSH 说明**：`coord serve` 支持 `--ssh-port <N>`（或环境变量 `COHERE_HC_SSH_PORT` / `coord.json` 的 `"ssh_port"`）宣告本机 SSH 端口。节点加入集群后，该端口会持久化在 Raft 复制的 `cluster_peers` 中（后续重启无需重复传 `--ssh-port` 也会保留），执行 `host add --ssh user@100.64.0.2` 时也会自动继承对应节点的持久化 SSH 端口；对非集群纯执行节点，可直接在 `host add` / `host configure` 传 `--ssh-port 2222` 或 `--ssh user@host:2222` / `ssh://user@host:2222`，SSH 直连与 RTT 探测均自动使用该端口。
   - **显式全参数形式（自定义端口、`node-id`、`--ssh-bin` 或同机多实例测试）**：
     ```bash
     # 节点 B1（初始 Leader）
     cohere-hc coord serve --mode cluster --transport ssh --ssh-bin /usr/bin/ssh --bootstrap \
       --node-id b1 --listen 100.64.0.1:7420 --raft-addr 100.64.0.1:7421 \
       --advertise-http http://100.64.0.1:7420 --state-dir ~/.local/state/cohere-b1

     # 节点 B2（热备全量 Voter）
     cohere-hc coord serve --mode cluster --transport ssh \
       --node-id b2 --listen 100.64.0.2:7420 --raft-addr 100.64.0.2:7421 \
       --advertise-http http://100.64.0.2:7420 --join http://100.64.0.1:7420 \
       --state-dir ~/.local/state/cohere-b2

     # 节点 B3（轻量见证 Witness）
     cohere-hc coord serve --mode cluster --witness --transport ssh \
       --node-id b3 --listen 100.64.0.3:7420 --raft-addr 100.64.0.3:7421 \
       --advertise-http http://100.64.0.3:7420 --join http://100.64.0.1:7420 \
       --state-dir ~/.local/state/cohere-b3
     ```
2. 将客户端 `~/.config/cohere-hc/client.json` 配置为多地址 `coordinator_urls: ["http://100.64.0.2:7420", "http://100.64.0.1:7420", "http://100.64.0.3:7420"]`（故意把 Follower B2 放第一位验证透明转发）。
3. 通过 SSH 直连纳管执行节点 C（协调端 B1/B2/B3 本机无需安装 `hc`）：
   ```bash
   cohere-hc host add --ssh liuk@gpu-c.tailnet.ts.net --slots 4 --gpu 1
   cohere-hc coord cluster status
   ```
   **复核要点**：
   - `cluster status` 显示 `mode: "cluster"`、`has_quorum: true`、3 个 peers（其中 `b3.witness == true`）。
   - `host ls` 中节点 C 的 `transport_mode == "ssh_hc"` 且已锁定永久 `core.id`。

### 6.2 运行中杀掉 Leader B1 验证无损切主与幂等重试

Raft 的默认提交间隔为 `1s`，心跳超时和普通节点的选举超时均为 `1500ms`，Leader 租约为 `750ms`。Witness 的候选选举超时为 `3s`。可通过各节点的 `coord.json` 覆盖 `raft_commit_timeout` 和 `raft_election_timeout`。调整后逐台重启节点。详见 [Raft 参数默认与覆盖配置](../README.zh-CN.md#raft-参数默认与覆盖配置)。

1. 提交一个运行 20 秒的任务并在审批时显式指定固定 `command_id`：
   ```bash
   cohere-hc mod action --command-id "cmd-failover-test-1" --action "plan.approve" --payload "{\"approval_id\":\"$PLAN_APP\"}"
   ```
2. 确认任务在节点 C 上启动后，**直接 `kill -9` 杀掉 Leader B1**。
3. 每隔 1 秒运行 `cohere-hc coord cluster status`，等待新 Leader 和 `has_quorum: true`。记录从 B1 退出到新 Leader 接管的用时。
   - **复核点 1（Witness 不抢调度权）**：新 Leader 必须为全量节点 `b2`（即使 `b3` 短暂当选也会自动让权给 `b2`），且 `term` 严格递增。
4. 再次重放同一条 `command_id`：
   ```bash
   cohere-hc mod action --command-id "cmd-failover-test-1" --action "plan.approve" --payload "{\"approval_id\":\"$PLAN_APP\"}"
   ```
   - **复核点 2（跨切主幂等）**：客户端自动切至 `b2`，返回 `"replayed": true`，绝不重复派发。
5. 等待节点 C 上的任务跑完，确认 `b2` 自动经 SSH 对账完成产物核验并将任务推进至 `done`（若原任务处于跨机中转阶段，确认 `b2` 自动复位缺失分块并完整经 SHA-256 落盘）。

### 6.3 自动按 RTT 择优切主与“后启动节点同名参数覆盖”复核
1. **三层优先级延时测量目标**（每隔 `lt_timeout`，默认 `60s` 评估一轮）：
   - **优先级 1（`herdr-app` 在线）**：测量各 `cohere-hc` 节点到在线 `herdr-app` 的延时（`cohere-hc mod` 轮询时自动上报在线心跳与往返 RTT，也支持在 `client.json` 中配 `herdr_app_probe_addr` 直探）。
   - **优先级 2（`herdr-app` 不在线且有活跃任务）**：测量到**所有有活跃任务的 `herdr-core` 节点**的平均延时。
   - **优先级 3（`herdr-app` 不在线且无活跃任务）**：测量到**所有在线 `herdr-core` 节点**的平均延时。
2. **连续改善切主条件**：当某非 Witness 全量候选节点的有效延时比当前 Leader **连续 `lt_times` 次**（默认 `2` 次）均改善 **≥ `lt_torr`**（默认 `50ms`，设 `0` 关闭）时，自动触发 `LeadershipTransfer`；中途任意一轮未达标或测速层级切换都会重置连续计数，Witness 绝不被选为 Leader。
3. 支持通过启动参数 `--lt-torr` / `--lt-times` / `--lt-timeout` 或配置文件 `<state-dir>/coord.json`（`--config`）独立设置：
   ```json
   {
     "lt_torr": 50,
     "lt_times": 2,
     "lt_timeout": "60s"
   }
   ```
4. **验证“后启动节点仅覆盖同名参数”**：
   - B1 启动时指定 `--lt-torr 80 --lt-times 3 --lt-timeout 30s`；
   - 后启动的 B2 仅传 `--lt-torr 40` 加入集群（未显式设置 `--lt-times` 与 `--lt-timeout`）；
   - 执行 `cohere-hc coord cluster rtt-policy`，确认集群策略合并为 `lt_torr == 40`、`lt_times == 3`、`lt_timeout_ms == 30000`（仅覆盖了同名参数 `lt_torr`，原有 `lt_times` 与 `lt_timeout` 完整保留）。

### 6.4 失多数派只读锁定与孤岛显式恢复
1. 再关闭 Witness B3（此时 3 节点仅剩 B2 存活，失去多数派）。
2. 执行任意写操作（如 `cohere-hc project create --name should-fail`）：
   - **复核点 3（防脑裂锁写）**：必须返回 `503 no_quorum_leader`，拒绝写入与派发；Herdr Mod 顶部状态胶囊显示 **`无多数派 · 只读`** 且全部写操作按钮禁用。
3. 停止 B2 后执行显式孤岛降级恢复：
   ```bash
   cohere-hc coord recover-single --state-dir ~/.local/state/cohere-b2 --node-id b2 --raft-addr 100.64.0.2:7421
   ```
   重新启动 B2（不加 `--bootstrap` 与 `--join`），确认 B2 恢复可写并保留原有全部项目、审批与任务历史。

### 6.5 使用 `systemd --user` 托管协调端服务（`cohere-hc-coord.service`）
1. 生成服务单元（若本机已有前台或滚动发布 `screen` 包装进程如 `SCREEN -dmS cohere-hc-... roll.py` 启动的 `cohere-hc coord serve`，请先停止该包装进程及子进程以释放 `7420`/`7421` 端口与数据库锁；现有 `raft/raft.db` 与 `cohere.db` 会自动复用）：
   ```bash
   ./scripts/install.sh --role coordinator --bootstrap --advertise-http http://100.64.0.1:7420
   ```
2. 重载 systemd、开启 lingering（确保 SSH 退出后继续运行、开机自启）并启动服务：
   ```bash
   systemctl --user daemon-reload
   systemctl --user enable --now cohere-hc-coord.service
   sudo loginctl enable-linger "$USER"
   ```
3. 检查日志与集群成员状态：
   ```bash
   journalctl --user -u cohere-hc-coord.service -n 50
   cohere-hc coord cluster status
   ```

---

## 7. Herdr 桌面端（macOS）手动安装与测试

> **当前状态提示**：`herdr/mods/cohere-hc/`（`mod.json` + 原生 `gpui-kit` `main.js` + 可单测的 `controller.js` / `client.js` / `cards.js` / `nav.js` / `ui_helpers.js` / `i18n.js`）与 `herdr/layouts/cohere-hc.json` 已按本机导出的 `AGENTS.md`、`herdr.d.ts` 与 `gpui-kit.d.ts` 实现并通过 `node --test` 契约单测，但在 EL9 Linux 环境中因缺少 `GLIBC_2.35` 尚未运行 `herdr-app check` 与实机截图。请在 macOS 桌面机按以下步骤完成安装、`herdr-app check` 校验与点击交互复核。

### 7.1 准备 macOS 版 `cohere-hc` 客户端二进制
- **方式 A（在 macOS 上直接编译，需 Go 1.23+）**：
  ```bash
  cd /path/to/cohere-hc
  CGO_ENABLED=0 go build -o ~/.local/bin/cohere-hc ./cmd/cohere-hc
  chmod 0755 ~/.local/bin/cohere-hc
  ```
- **方式 B（在 Linux 构建机交叉编译后拷到 macOS）**：
  ```bash
  # Apple Silicon (M1/M2/M3/M4)
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o cohere-hc-darwin-arm64 ./cmd/cohere-hc
  # Intel Mac
  CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -o cohere-hc-darwin-amd64 ./cmd/cohere-hc
  ```
  拷到 macOS 后放入 `~/.local/bin/cohere-hc`（确保 `~/.local/bin` 在 `PATH` 中，若 macOS Gatekeeper 拦截可执行 `xattr -d com.apple.quarantine ~/.local/bin/cohere-hc`）。

### 7.2 手动安装 Mod 与 Layout 到 `~/.config/herdr-app/`
可选择脚本一键安装或纯手动软链（便于独立排障）：

- **方式 A（使用脚本安装桌面角色：编译 `~/.local/bin/cohere-hc`、软链 Mod 与 Layout，并同步执行 `cohere-hc skill install --target all`）**：
  ```bash
  ./scripts/install.sh --role desktop
  ```
- **方式 B（纯手动软链 + 同步安装 Skill）**：
  ```bash
  REPO_DIR="/path/to/cohere-hc"
  mkdir -p ~/.local/bin ~/.config/herdr-app/mods ~/.config/herdr-app/layouts ~/.config/cohere-hc

  # 软链 Mod 目录与 Layout 文件（不触碰 ~/.config/herdr-app 下其他已有配置）
  ln -sfn "$REPO_DIR/herdr/mods/cohere-hc" ~/.config/herdr-app/mods/cohere-hc
  ln -sfn "$REPO_DIR/herdr/layouts/cohere-hc.json" ~/.config/herdr-app/layouts/cohere-hc.json

  # 同步安装全部 Agent Skill、herdr-core 模板与 AGENTS.local.md
  cohere-hc skill install --target all

  # 检查软链是否有效
  ls -la ~/.config/herdr-app/mods/cohere-hc ~/.config/herdr-app/layouts/cohere-hc.json
  ```

### 7.3 配置客户端凭据与先验连通性检查（先测 CLI 再进 Herdr）
1. **获取凭据并写入 `~/.config/cohere-hc/client.json`（权限 `0600`）**：
   - **单机模式**：本机运行 `cohere-hc coord serve --local` 会自动在 `~/.local/state/cohere-hc/tokens.json` 生成密钥，并自动写出 `~/.config/cohere-hc/client.json`，无需手工填。
   - **多机集群模式**：在首节点 B1 上查看首次启动时自动生成的 `~/.local/state/cohere-hc/tokens.json`（`cat ~/.local/state/cohere-hc/tokens.json`），将其中的 `human_token` 填入 `token`、`cluster_secret` 填入 `cluster_secret`（如在 B1 本机使用也可启动时加 `--write-client-config` 自动写出），写入 macOS 的 `~/.config/cohere-hc/client.json`：
   ```bash
   cat > ~/.config/cohere-hc/client.json <<'EOF'
   {
     "coordinator_urls": [
       "http://100.64.0.1:7420",
       "http://100.64.0.2:7420",
       "http://100.64.0.3:7420"
     ],
     "token": "chc_h_REPLACE_WITH_HUMAN_TOKEN",
     "cluster_secret": "chc_c_REPLACE_WITH_CLUSTER_SECRET",
     "role": "human",
     "actor_name": "mac-operator"
   }
   EOF
   chmod 0600 ~/.config/cohere-hc/client.json
   ```
   - **各节点角色组件清单（`cohere-hc` / `SKILL.md` / `tokens.json` / `client.json` / `agent.json`）与 `actor_name` 命名建议**：
     - `cohere-hc` 是服务端与客户端合一的单文件二进制。**`cohere-hc coord serve` 服务端本身不读 `client.json`**（只读 `state-dir` 下的 `tokens.json`）。任何需要主动发起调度的节点（桌面 UI 或自主 Agent Skill），即便不跑 `coord serve`，也需安装 `cohere-hc` 作为 **CLI 客户端**：

     | 服务器 / 节点角色 | `cohere-hc` 二进制与服务 | `hc`（`herdr-core`） | Agent `SKILL.md` | `tokens.json` | `client.json` / `agent.json` 与 `actor_name` |
     | :--- | :--- | :--- | :--- | :--- | :--- |
     | **桌面操作端（macOS `herdr-app`）** | **必须**（Mod/CLI 客户端；可选 `cohere-hc worker`；无需 `coord serve`） | 本机会话需要 | **已安装**（`--role desktop` 同步 `--target all`） | 不需要 | `client.json` **必须**（`role: "human"`，`actor_name: "mac-operator"`，`human_token` + `cluster_secret`） |
     | **跑自主 Agent 的 `herdr-core` 节点**（里面的 Agent 需要自己执行 `cohere-hc panel ...` 调度子 Agent） | **必须**（仅作 CLI 客户端，无需 `coord serve`） | **必须** | **必须** | 不需要 | `agent.json` 或 `client.json` **必须**（`role: "agent"`，推荐 **`actor_name: "agent-<节点名>"`**，仅填 `agent_token`，**不要填 `cluster_secret`**；无 `client.json` 时自动回退读取 `agent.json`） |
     | **纯被动 SSH 调度节点**（只接任务/调用，不主动调 `cohere-hc` CLI） | **非必须**（仅免 `sshd` 的 `reverse_hc` worker 必装；若子 Agent 需 `panel reply` 可选装） | **必须** | **可选**（装了 `cohere-hc` 时推荐；否则 OSC `done` + 增量提取自动兜底） | 不需要 | 不需要（若子 Agent 用 `cohere-hc panel reply` 可配 `agent.json`） |
     | **协调端节点（Leader / Hot-Standby Voter）** | **必须**（`cohere-hc coord serve`） | 可选（`--transport ssh` / `auto`） | 若本机也跑 Agent 则默认同步 | **必须**（集群一致） | 自动维护 `agent.json`；`client.json` 可选（`--write-client-config`，`actor_name: "coord-<node-id>"`） |
     | **纯 Witness 见证节点（NAS / 小 VPS）** | **必须**（`cohere-hc coord serve --witness`） | **不需要** | **不需要** | **必须**（集群一致） | **不需要** |

     - **一键下发提示**：在持有 `tokens.json` 的协调端执行 `cohere-hc skill install --host <节点名或all> --target all` 会同时推送全部 10 个 Agent 的 `SKILL.md`、`herdr-core` 模板和 `0600` 权限的 `~/.config/cohere-hc/agent.json`；若该节点上的 Agent 需要运行 `cohere-hc` CLI，请确保该节点的 `PATH` 中已安装 `cohere-hc` 二进制（如 `~/.local/bin/cohere-hc`）。

     - **为什么推荐 `agent-<节点名>`？** `actor_name` 不参与鉴权或路由（鉴权看 `token`，路由看永久 `core.id`），它随请求头 `X-Cohere-Actor` 写入子面板标签 `cohere.created_by`（Mod 卡片显示 `t12 · by agent-gpu`）、`跨面板调用记录`（`t3 -> t8 (agent-hz1)`）及审计日志。按 `agent-<节点名>` 命名可以一眼分清是哪台机器上的自主 Agent 发起的操作，不会多台机器全撞成默认的 `herdr-agent`。
     - **跑自主 Agent 的 `herdr-core` 节点 `client.json` 配置示例**（权限 `0600`，`token` 填协调端 `tokens.json` 里的 `agent_token`，即 `chc_a_...` 开头，**不要写 `cluster_secret`**）：
       ```bash
       mkdir -p ~/.config/cohere-hc
       cat > ~/.config/cohere-hc/client.json <<'EOF'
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
       EOF
       chmod 0600 ~/.config/cohere-hc/client.json
       ```
       也可以直接在协调端一键生成再拷过去：
       ```bash
       cohere-hc coord write-agent-config \
         --urls http://100.64.0.1:7420,http://100.64.0.2:7420,http://100.64.0.3:7420 \
         --actor agent-gpu \
         --dest /tmp/agent-gpu.json
       # 复制到目标节点 ~/.config/cohere-hc/client.json（或 agent.json 并设 COHERE_HC_CLIENT_CONFIG），chmod 0600
       ```
2. 验证 Mod 底层调用的薄客户端命令全部畅通：
   ```bash
   cohere-hc doctor
   cohere-hc mod snapshot | head -n 40
   cohere-hc mod panels | head -n 40
   cohere-hc mod events --since 0 | head -n 40
   ```
   **预期结果**：`doctor` 显示 `coordinator.ok == true`（以及 `cluster.has_quorum == true`），`mod snapshot` 与 `mod panels` 返回合法 JSON 且不含任何明文 token。

### 7.4 macOS 实机 `herdr-app check`、Layout 切换与截图验证
1. 检查 `herdr-app` 与 `hc` 版本：
   ```bash
   herdr-app --version
   hc --version
   ```
2. 执行 Mod 静态与首帧渲染校验（`checking()` 守卫保证零副作用）：
   ```bash
   herdr-app check ~/.config/herdr-app/mods/cohere-hc
   ```
3. 在 Herdr 中切换布局并截图核验：
   ```bash
   herdr-app do layout.switch '{"name":"cohere-hc"}'
   herdr-app status
   herdr-app shot /tmp/cohere-hc-mod.png
   ```
   - 也可按 `ctrl-shift-l` 切换至 `cohere-hc` 布局（左栏 380px 为 `cohere-hc` Mod，右侧保留原生 Herdr `tabs` + 终端 Pane 区）。
   - 若希望点击“聚焦”时能直接把远端节点终端拉入桌面窗口，请确认 macOS 端 `hc machine ls` 中已配对对应主机（即使未配对，Mod 里的**新建、预览、发消息、转交、调用与自动回传**也全部经 `cohere-hc` 协调集群畅通工作）。

### 7.5 侧边栏 `Cohere HC` 界面使用说明

#### 1. 顶部栏与开关面板
- **精简品牌栏**：左侧显示项目图标、角标健康点与实时集群状态摘要（如 `Leader hz1 · 3 节点` / `单机在线` / `无多数派 · 只读` / `离线`）；右侧为 **`+`**（新建跨节点 Agent 会话）、**`↻`**（手动刷新）及按布局动态切换的停靠/关闭控件：在独占 **`Cohere HC`** 布局中，固定左侧栏隐藏 **`靠边停靠`** / **`取消停靠`** 与 **`×`**（其浮层仅显示 **`×`**）；在其他布局（`main`、`herdr-t3`、`terminals` 等）中，左侧已停靠栏不显示 **`靠边停靠`** / **`取消停靠`**、仅显示 **`×`**（仅隐藏侧栏），浮层在左侧栏未停靠或已隐藏时显示 **`靠边停靠`**（个人布局直接写入侧栏块，只读内置布局自动创建/复用 `<layout>-cohere`），在左侧栏已可见时显示 **`取消停靠`**。在无系统标题栏（`titlebar: "none"`）的个人布局（如 **`herdr-t3`** 与 **`cohere-hc`**）中，Mod 会自动为侧栏块补写 `"window_drag": true`，按住顶部空白区或品牌标题即可拖动窗口（双击最大化/还原），所有按钮、标签页与滚动列表均不会误触拖动。
- 隐藏侧边栏后，可在命令面板（`Cmd+Shift+P` / `app.palette`）搜索 **`Cohere HC: Open / Toggle Overlay`** 打开浮层，再点顶部 **`靠边停靠`** 即可恢复停靠栏（或选 **`Cohere HC: Switch to Cohere Layout`** 切换到独立布局）。
- **4 个下划线主标签页**：**`会话`**（跨节点实时 Agent 会话编排）、**`主机`**（双区主机卡片与节点详情监控看板）、**`审批`**（审批、联动 macOS Dock 角标的阻塞告警，以及支持点击展开完整回答和单条删除的**`跨面板调用记录`**）、**`任务`**（内置 `调度任务` | `验证产物` 两段切换）。**仅当当前活跃布局为 `Cohere HC`（`cohere-hc` 或其克隆布局）时**，标签栏最右侧会自动显示 **`⚙`** 设置图标直达 Herdr App 设置；在其他布局（如 `Herdr` / `main`、`Terminals` 等）或作为浮层/面板显示时自动隐藏。
- **中英文界面切换**：默认自动跟随系统语言（macOS 读取首选 `AppleLanguages`，Linux/Windows 读取系统 locale）；如需手动覆盖，按 **`Cmd+Shift+P`** 打开命令面板，选择 **`Cohere HC: Language / 界面语言...`**，在弹窗中切换 `跟随系统` / `简体中文` / `English`（持久化保存在 `~/.config/herdr-app/shared.json`）。

#### 2. `会话` 标签页：分组卡片列表与点选展开操作抽屉
- **顶部筛选胶囊 & 源面板标签**：
  - 筛选胶囊：`全部`、`待处理`、`运行中`、`已完成`（若从主机详情点击 `会话 N` 跳转，还会显示可关闭的 `节点: <名> ×` 过滤标签）。
  - 源面板胶囊（三态模型）：未选定时显示 **`取当前聚焦为源`**；点击后进入动态 **`源(聚焦): "<当前标题>" ×`** 并随焦点实时切换；在列表手动点击 **`设为源`** 则锁定为暖色 **`源: host · name ×`**（对应会话的 Agent 图标左上角出现橙色图钉角标）。每次派发 `panel.call` 都会在派发瞬间固化源面板，后续焦点切换不影响回传目标。
- **分组圆角列表**：自动按紧急程度分组（`待处理` → `已完成` → `运行中` → `空闲` → `终端` → `已结束`），点击分组标题可折叠/展开。每行仅展示：
  - 左侧 `34×34` Agent 品牌彩色圆角图标（自动识别 Antigravity / Claude / Codex / Grok Build / Copilot CLI / Gemini / Pi / OpenCode / Cursor / Aider / Amp / Cohere，以及任意报告 OSC 7501 或在 `programs.json` 中配置的自定义 Agent）；
  - 中间两行信息：`● 主机名 · 会话标题` 与 `状态 · 编号 · ~/实时目录`（目录左侧自动省略，优先显示最深层目录）；
  - 右侧可选 **`↗`** 快捷跳转/聚焦按钮（本地或已配对 `hc machine` 主机可直接一键跳转）与动态状态图标（`运行中` 旋转环 / `已完成` 绿勾 / `待处理` 红色感叹号）。
- **点击任意会话行**：高亮选中并就地展开操作抽屉（**同一时刻仅展开一行**，保持列表清爽）：
  - **主操作 4 格**：**`调用`**（暖色主按钮，支持勾选 `自动回传` 与 `仅 idle 发送`）、**`聚焦`**、**`预览`**（远程抓屏 60 行，常显垂直滚动条、支持滚轮/触控板滚动并自动滚动到底部）、**`发消息`**；
  - **次级底栏**：`设为源` / `★ 当前源`、`转交上下文`（选定源面板后出现在其他行）、`改名`（仅运行中面板）、`中断`、`结束`。

#### 3. `主机` 标签页：双区主机卡片与节点详情监控看板
- **主机列表**：支持按 `全部` / `在线` / `常驻` / `临时` 筛选；本机尚未接入时会显示 **`一键接入本机 Agent`** 引导卡（免开 `sshd` 反向桥接）。每张主机卡片包含：
  - **上半区状态横幅**：显示 `● 在线 · X ms · 通道` 徽章与右侧迷你终端摘要（实时会话数、`run / done` 与槽位占用）；
  - **下半区身份栏**：OS/GPU 图标、主机名、SSH 地址或永久 `core.id` 前缀、调度策略与角色标签。
- **点击任意主机卡片进入节点详情看板**（点左上角 `‹ 返回主机列表` 退回）：
  - **4 格快捷操作**：**`新建`**（带入该主机打开新建 Agent 表单）、**`会话 N`**（跳转 `会话` 页并筛选该主机）、**`设临时 / 设常驻`**、**`改名`**（永久绑定 `core.id`，防 `localhost` 冲突）；
  - **调度策略分段卡**：`常驻优先`（`overflow`）/ `平等调度`（`normal`）/ `仅面板协同`（`manual_only`）；
  - **Agent 会话分布**：按该节点真实活跃会话统计各 Agent CLI 占比进度条；
  - **节点资源与连接监控**：`Slots / CPU / GPU / 内存` 进度条与连接通道、`Core ID`、`HC 版本`、`测量 RTT` 摘要。
- **休眠防丢回传**：源面板在临时节点发起 `panel.call` 后若中途合盖休眠，远端完成的结果会以 `pending_reply` 暂存在 Raft 中，待该节点重新唤醒上线后自动补推回源面板。

#### 4. 典型 3 步联动示例（面板 A 调面板 B 干活并自动回收结果）
1. 点击顶部 **`取当前聚焦为源`**，或在源会话 A 展开后点 **`设为源`**（图标左上角出现橙色图钉）；
2. 点击同节点或远端节点目标会话 B 展开 → 点 **`调用`** → 填写子任务（存在非自身源面板时默认开启 **`自动回传`** 并仅投递剥离工具日志后的净结论；如需先审后发可关闭）→ 点 **`派发调用`**；
3. 在 **`审批` → `跨面板调用记录`** 中实时追踪 `waiting` / `blocked` / `pending_reply` / `replied` 状态（手动/非 `auto_reply` 调用完成时会弹出可点击通知直达 `审批` 并展开卡片）；点击任意调用卡片可切换 **`净结论` | `完整输出`**（两种视图均配备常显垂直滚动条、支持滚轮/触控板滚动，且在展开、切换视图与切入 `审批` 页时自动初始化滚至底部），一键 **`复制结论`**、通过仅限人工角色的删除按钮移除记录，或填写可选一行追问备注并点击 **`发回原源 (<name>)`** / **`插入焦点 (<name>)`**（仅 idle 投递）。

---

### 7.6 macOS Herdr UI 点击交互核验清单（含跨节点 Agent Panel 联动）
在 `cohere-hc` 布局成功加载后逐项点选复核：
- [ ] **`会话` 标签页 · 点选新建 Agent 会话**：
  - 点击右上角 **`+`** 打开 **`新建跨节点 Agent 会话`** 抽屉，选择本机或任意远端在线 `herdr-core` 节点、Agent 预设（如 `Claude` / `Codex` / `Grok` / `Copilot` / `Gemini` / `OpenCode`、`programs.json` 自动发现的扩展 Agent，或 **`自定义...`** 输入任意命令）、名称、工作目录（可点 **`当前目录`** 一键填入）和首条任务提示词（后端自动按 CLI 适配 `-i` / `--prompt` / `--message` 参数）；保持 **`在当前 Space 显示`** 选中后点击 **`启动 Agent`**，确认目标节点成功启动并出现在对应分组与右侧终端中。
- [ ] **`会话` 标签页 · 分组展示、实时查询与预览**：
  - 确认会话按 `待处理` / `已完成` / `运行中` / `空闲` / `终端` / `已结束` 分组排列，并展示实时 OSC 7501 状态；展开目标会话后点击 **`预览`** 折叠展开远端屏幕输出，点击 **`聚焦`**（或行右侧 **`↗`** 快捷跳转图标）跳转到对应终端面板。
- [ ] **`会话` 标签页 · 发消息与跨面板上下文转交**：
  - 点击 **`发消息`**，输入指令并测试 **`仅 idle 发送`**，确认指令送达目标面板。
  - 在源面板 A 点击 **`设为源`**（或点击顶部 **`取当前聚焦为源`**），再在同节点或另一节点的目标面板 B 展开后点击 **`转交上下文`**，确认自动抽取 A 的末屏摘要并注入 B（带 `[cohere-handoff from=...]` 标记）。
- [ ] **`会话` 标签页 · 跨节点调用与自动回传（`panel.call`）**：
  - 选定源面板 A 后，在目标面板 B 展开并点击 **`调用`**，输入子任务、保持 **`自动回传`** 选中并点击 **`派发调用`**。
  - 切换到 **`审批`** 标签页，观察 **`跨面板调用记录`** 进入 `waiting`（确认手动/非 `auto_reply` 调用完成会弹出通知并可点击直达展开卡片；切换 **`净结论` | `完整输出`** 并确认两者均显示常显垂直滚动条、可通过滚轮/触控板顺畅滚动且在展开/切换/切入 `审批` 页时自动滚至底部；确认可选一行追问备注 + 仅 idle **`发回原源` / `插入焦点`** 按钮及状态徽章左侧仅限人工角色的删除按钮可用）。若 B 触发权限确认进入 `blocked`，确认 **`审批`** 标签页立即出现 **`面板调用阻塞`** 高亮卡片且可一键 **`跳转到目标面板`** 处理。
  - B 完成后（哪怕期间关闭 macOS `herdr-app` 或发生 Raft 切主），确认协调端 Leader 自动抓取 B 的输出（或指定结果文件）并自动注入回源面板 A（带 `[cohere-call id=... from=...]`），调用记录自动变为 `replied`。
- [ ] **动态 `⚙` 设置按钮与中英文切换**：
  - 切换到 **`Cohere HC`** 布局时，确认标签栏最右侧显示 **`⚙`** 设置图标并可直达 Herdr App 设置；切回 **`Herdr`**（`main`）等其他布局或以浮层打开时自动隐藏。
  - 按 **`Cmd+Shift+P`** 选择 **`Cohere HC: Language / 界面语言...`**，切换 `跟随系统` / `简体中文` / `English`，确认界面文案与弹窗实时更新且持久化生效。
- [ ] **Agent 自主启动与协调子 Agent 复核（Skill + 模板 + 安全护栏 · Panel 与 NoPanel）**：
  - 执行 `cohere-hc skill install --target all`（或通过 `./scripts/install.sh --role desktop|worker|coordinator` 自动安装，或用 `cohere-hc skill install --host all --target all` 远端批量下发），确认 `SKILL.md` 已写入全部 10 个 Agent 目录（`~/.claude/skills/`、`~/.codex/skills/`、`~/.grok/skills/`、`~/.copilot/skills/`、`~/.gemini/skills/`、`~/.gemini/config/skills/`、`~/.pi/agent/skills/`、`~/.config/opencode/skills/`、`~/.cursor/skills/` 与 `~/.agents/skills/cohere-hc-panels/SKILL.md`），以及 `~/.config/herdr-core/templates/cohere-lead.md`、`cohere-worker.md` 与 `~/.config/herdr-app/AGENTS.local.md`。
  - 确认非 Witness 协调端已自动维护 `agent.json`（`role: "agent"`，无 `client.json` 时自动回退读取，也支持 `COHERE_HC_CLIENT_CONFIG`）；在 `herdr-app` 中启动 `Lead Agent`（`cohere-lead` 模板）并复核：
    1. 子 Agent 卡片在 Mod 中标注 `by <actor>` / `from <source>`；
    2. **Panel 与 NoPanel 流程**在本机（省略 `--host` 或传 `self`）与跨节点（`--host <节点名|core.id>`）下均正常：`panel spawn / read / send / handoff / call / status / reply / wait [--children any|all]`、无界面 `panel call --no-panel --auto-clean --result-file auto --wait -- <argv...>` 及一次性 `panel exec [--raw]`；
    3. Agent 尝试 `--force` 绕过 `blocked` 提示返回 `403 agent_force_forbidden`，尝试 `panel kill` 普通用户 shell 返回 `403 agent_panel_scope_forbidden`，尝试 `approve plan` 仍返回 `403 agent_role_forbidden`。
- [ ] **全局池与 4 类审批卡完整展示与操作**：
  - 切换 **`审批`** 标签页，复核计划审批、忙碌豁免、传输审批（入站/回传）、问答/产物签收/`unknown` 安全锁卡片及 Dock 未读角标（`setBadge`）。
- [ ] **离线与无 Quorum 安全态**：
  - 停止协调端（或断开 macOS 网络）后，顶部状态胶囊显示 **`离线`**，全部写/发送/审批按钮禁用，绝不出现伪成功。
  - 集群失去多数派时，顶部状态胶囊显示 **`无多数派 · 只读`**，全部写按钮禁用。

### 7.7 沙盒与 macOS 手动卸载复核
- **自动化脚本沙盒演练（Linux/macOS 通用，不影响真实配置）**：
  ```bash
  TMP_HOME="$(mktemp -d /tmp/chc-inst.XXXXXX)"
  HOME="$TMP_HOME" ./scripts/install.sh --role local --bin-dir "$TMP_HOME/bin" --state-dir "$TMP_HOME/state"
  HOME="$TMP_HOME" ./scripts/install.sh --role witness --node-id w1 --listen 127.0.0.1:7430 --raft-addr 127.0.0.1:7431 --bin-dir "$TMP_HOME/bin" --state-dir "$TMP_HOME/wstate"
  ls -la "$TMP_HOME/bin/cohere-hc" \
         "$TMP_HOME/.config/herdr-app/mods/cohere-hc" \
         "$TMP_HOME/.config/herdr-app/layouts/cohere-hc.json"
  HOME="$TMP_HOME" ./scripts/uninstall.sh --bin-dir "$TMP_HOME/bin" --state-dir "$TMP_HOME/state" --purge-state
  rm -rf "$TMP_HOME"
  ```
- **macOS 真实环境手动卸载**（仅清理 `cohere-hc` 自身文件，绝不影响其他 Herdr Mod/Layout）：
  ```bash
  ./scripts/uninstall.sh
  # 或手动删除：
  rm -f ~/.local/bin/cohere-hc \
        ~/.config/herdr-app/mods/cohere-hc \
        ~/.config/herdr-app/layouts/cohere-hc.json \
        ~/Library/LaunchAgents/dev.cohere.hc.coord.plist \
        ~/Library/LaunchAgents/dev.cohere.hc.witness.plist
  ```

---

## 8. 最终人工复核签收表

| 编号 | 复核项目 | 通过标准 | 结果 |
| --- | --- | --- | --- |
| R1 | 自动化基线（Go `-race` + Mod + `verify_hc.sh` + `e2e_local.sh`） | 全部绿灯，无竞态与泄漏 | [ ] |
| R2 | 静态单二进制构建（`CGO_ENABLED=0`） | 无外部 C 依赖，单文件可执行 | [ ] |
| R3 | 场景 1：纯本地非 Git 闭环 + OSC 7501 + 人工签收 | 无需 `.git`，接管与签收完整 | [ ] |
| R4 | 场景 2：多节点共享存储科研流 + 桌面离线容错 | A 离线 B/C 继续完成，域内传输 0 字节 | [ ] |
| R5 | 场景 3：忙碌去重卡 + 破例互斥 + 双向独立传输审批 | 仅 1 张卡，未批零复制，回传独立审批 | [ ] |
| R6 | 场景 4：Agent 403 红线、防逃逸、幂等、`unknown` 锁、重启对账、备份 | 全部红线精准拦截且可恢复 | [ ] |
| R7 | 场景 5：V2 嵌入式 Raft 2+1/3 节点、零 `hc` SSH 协调端、切主对账与孤岛恢复 | 杀 Leader 自动接管、失 Quorum 锁写、`recover-single` 正常 | [ ] |
| R8 | Herdr 桌面 Mod + 分角色安装/卸载（含 `--role witness`） | 离线/无 Quorum 禁写、精确跳终端、卸载干净 | [ ] |
