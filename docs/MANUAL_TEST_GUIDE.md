# Cohere HC (`cohere-hc`) 人工复核测试手册

本手册用于对 `cohere-hc` V1 的核心功能、多节点调度、数据合规红线、故障恢复与 Herdr 桌面体验进行系统性人工复核与验收。

---

## 0. 复核前准备与隔离约定

### 0.1 前置依赖
- **Go 1.23+**（用于构建 `CGO_ENABLED=0` 静态单二进制与运行 `-race` 测试）
- **`hc` (`herdr-core`) 0.1.22+**（协调端与所有执行节点）
- **Python 3**（用于远端挂载核验与分块传输，无需在执行节点安装 `cohere-hc`）
- **Node.js 18+**（运行 Herdr Mod 单元测试）
- **桌面端 `herdr-app`**（仅场景 6 桌面 UI 联调需要，要求 macOS 或 glibc ≥ 2.35 的 Linux）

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
1. 提交一个运行 20 秒的任务并在审批时显式指定固定 `command_id`：
   ```bash
   cohere-hc mod action --command-id "cmd-failover-test-1" --action "plan.approve" --payload "{\"approval_id\":\"$PLAN_APP\"}"
   ```
2. 确认任务在节点 C 上启动后，**直接 `kill -9` 杀掉 Leader B1**。
3. 等待 2~3 秒执行 `cohere-hc coord cluster status`：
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
   - **复核点 3（防脑裂锁写）**：必须返回 `503 no_quorum_leader`，拒绝写入与派发；Herdr Mod 顶部高亮显示 `DEGRADED · No Quorum (Read-Only)` 且写按钮全部禁用。
3. 停止 B2 后执行显式孤岛降级恢复：
   ```bash
   cohere-hc coord recover-single --state-dir ~/.local/state/cohere-b2 --node-id b2 --raft-addr 100.64.0.2:7421
   ```
   重新启动 B2（不加 `--bootstrap` 与 `--join`），确认 B2 恢复可写并保留原有全部项目、审批与任务历史。

---

## 7. Herdr 桌面端（macOS）手动安装与测试

> **当前状态提示**：`herdr/mods/cohere-hc/`（`mod.json` + 原生 `gpui-kit` `main.js` + 可单测的 `controller.js` / `client.js` / `cards.js` / `nav.js`）与 `herdr/layouts/cohere-hc.json` 已严格按本机导出的 `AGENTS.md`、`herdr.d.ts` 与 `gpui-kit.d.ts` 实现并通过 `node --test` 契约单测，但在 EL9 Linux 环境中因缺少 `GLIBC_2.35` 尚未运行 `herdr-app check` 与实机截图。请在 macOS 桌面机按以下步骤完成安装、`herdr-app check` 校验与点击交互复核。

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

- **方式 A（使用脚本安装桌面角色）**：
  ```bash
  ./scripts/install.sh --role desktop
  ```
- **方式 B（纯手动安装）**：
  ```bash
  REPO_DIR="/path/to/cohere-hc"
  mkdir -p ~/.local/bin ~/.config/herdr-app/mods ~/.config/herdr-app/layouts ~/.config/cohere-hc

  # 软链 Mod 目录与 Layout 文件（不触碰 ~/.config/herdr-app 下其他已有配置）
  ln -sfn "$REPO_DIR/herdr/mods/cohere-hc" ~/.config/herdr-app/mods/cohere-hc
  ln -sfn "$REPO_DIR/herdr/layouts/cohere-hc.json" ~/.config/herdr-app/layouts/cohere-hc.json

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
   - **各角色服务器是否需要 `client.json` 与 `actor_name` 命名建议**：
     - **`cohere-hc coord serve` 服务端本身不读 `client.json`**（只读 `state-dir` 下的 `tokens.json`）。只有需要主动发起 `cohere-hc <子命令>` 或运行 Herdr Mod 的机器才需要 `client.json`（或通过 `COHERE_HC_CLIENT_CONFIG` 指定配置文件路径）：

     | 服务器 / 节点角色 | `tokens.json` | `client.json` | 推荐 `role` 与 `actor_name` |
     | :--- | :--- | :--- | :--- |
     | **桌面操作端（macOS `herdr-app`）** | 不需要 | **必须** | `role: "human"`，`actor_name: "mac-operator"`（或操作者姓名），填 `human_token` + `cluster_secret` |
     | **跑自主 Agent 的 `herdr-core` 节点**（里面的 Agent 需要自己执行 `cohere-hc panel ...` 调度子 Agent） | 不需要 | **需要**（或 `agent.json` + `COHERE_HC_CLIENT_CONFIG`） | `role: "agent"`，推荐 **`actor_name: "agent-<节点名>"`**（如 `agent-gpu`、`agent-hz1`，与 `Hosts` 面板自定义名一致），只填 `agent_token`（**不要填 `cluster_secret`**） |
     | **协调端节点（Leader / Hot-Standby Voter）** | **必须**（集群一致） | **可选**（仅当需要在该机本机敲管理 CLI 时生成） | `role: "human"`，`actor_name: "coord-<node-id>"`（可用 `--write-client-config` 自动写出） |
     | **纯 Witness 见证节点（NAS / 小 VPS）** | **必须**（集群一致） | **不需要** | — |
     | **纯被动计算节点**（只跑 `herdr-core` 被协调端经 SSH 调度，不主动调 `cohere-hc` CLI） | **不需要** | **不需要** | — |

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
- **`刷新`**：手动拉取最新集群状态、审批卡与所有在线节点面板。
- **`×`**：隐藏侧边栏（或关闭浮层）。隐藏后，可在命令面板（`Cmd+Shift+P` / `app.palette`）搜索 **`Cohere HC: Open / Toggle Overlay`** 打开浮层，再点顶部 **`恢复侧栏`** 即可无损恢复原停靠栏（或选 **`Cohere HC: Switch to Cohere Layout`** 切换到独立布局）。
- **5 个标签页**：`Panels`（跨节点实时 Agent 面板控制）、`Inbox`（审批与阻塞告警收件箱，联动 macOS Dock 角标）、`Tasks`（DAG 任务）、`Hosts`（已纳管节点与槽位）、`Artifacts`（已验证产物）。
- **源面板工具栏**：
  - **`+ 新建 Agent Panel`**：展开创建表单，可选择目标在线节点、Agent 预设（`Lead Agent` / `Worker Agent` / `Claude` / `Codex` / `Gemini` / `Pi` / `Shell`）、名称、目录（点 `当前目录` 自动填入当前聚焦终端路径）与首条提示词；勾选 `☑ 在当前 Space 显示` 可直接显现在 `herdr-app` 窗口中。
  - **`用当前聚焦面板为源`**：一键把右侧当前聚焦的终端设为“源面板”，作为后续「转交上下文」和「调用/回传」的发起方/回传接收方。

#### 2. 每张 Panel 卡片上的按钮说明
`Panels` 列表自动按**需要人关注的紧急程度**从上到下聚合分组（与 Herdr 原生关注度一致），点击任意分组标题栏可一键折叠/展开：
1. **需要处理 · 阻塞/异常**（`blocked` / `error`，红框高亮置顶）
2. **已完成 · 待查看**（`done`）
3. **运行中 · Working**（`working`）
4. **空闲 · Idle**（`idle`）
5. **普通终端 · Shell**（无 OSC 7501 状态的 `live` 终端）

卡片右上角展示实时 OSC 7501 状态，目录路径右对齐并优先展示最深层目录（左侧自动省略为 `…/最深目录`）。

| 按钮 | 作用 |
| :--- | :--- |
| **`聚焦`** | 跳转到该终端（窗口已打开则 `pane.focus`，后台终端则 `terminal.peek` 浮窗预览）。 |
| **`预览`** | 经协调端抓取目标面板最近 60 行输出并在卡片下方展开（即使目标在远端且桌面未配 `hc machine` 也可直接查看）。 |
| **`发消息`** | 粘贴并提交一条指令到该面板；支持勾选 `☑ 仅 idle 发送` 避免打断正在执行的回合。 |
| **`调用/回传`** | 向目标面板派发子任务；勾选 **`☑ 自动回传源面板`**（并可选填目标机结果文件路径）后，由 Raft Leader 后台持续监听其 OSC 7501 状态：遇 `blocked` 自动在 `Inbox` 生成高亮卡片提醒处理，完成后自动读取结果并回注到「源面板」（桌面关闭或 Raft 切主均不丢失）。 |
| **`转交上下文`** | 选定「源面板」后出现在其他目标面板卡片上：自动抽取源面板最近 60 行输出并附带你的补充说明，一键打包 `[cohere-handoff]` 发送给目标面板。 |
| **`设为源` / `★ 当前源`** | 将该卡片设为/取消当前源面板。 |
| **`改名`** | 仅对运行中（未结束）的面板显示：随时修改其显示名称（写入 `herdr-core` 的 `cohere.name` 标签；留空保存可恢复默认终端编号如 `t22`）。 |
| **`中断`** | 中断目标面板当前这一轮执行（`hc interrupt`），不杀进程。 |
| **`结束`** | 强制终止目标面板进程（`hc kill`）。 |

#### 3. `Hosts` 标签页主机改名（按永久 `core.id` 持久化）与临时节点接入/调度
- 很多节点默认上报的 `hostname` 都是 `localhost`。切到 **`Hosts`** 标签页后，每张主机卡片右下角都会显示该节点永久 `core.id` 前缀（如 `id:fed5bab1`），点右上角 **`改名`** 即可直接改成易区分的名称（如 `gpu-node`、`hz1`）。
- 改名通过 Raft 持久写入 `hosts` 表并永久绑定该 `core.id`：后续 `host sync`、重启或重新接入同 `core.id` 节点时，都会自动保留你设置的名称，不会被 `localhost` 覆盖。
- **macOS / 笔记本等临时开关机节点双兼容接入**：
  - **路线 B（免开 `sshd` 主动出站 `reverse_hc`，推荐）**：在 `Hosts` 顶部点 **`接入本机 Agent`**，或在终端运行 `cohere-hc worker --name macbook --ephemeral=true --schedule-mode overflow`（也可 `./scripts/install.sh --role desktop --with-worker` 生成开机自启 `LaunchAgent`）。开机/唤醒自动上线，关机/合盖毫秒级离线。
  - **路线 A（Tailscale/OpenSSH 反向连入 `ssh_hc`）**：`cohere-hc host add --ssh user@mac-ip --name macbook --ephemeral --schedule-mode overflow`。同一 `core.id` 同时配两条路线时优先走在线反向通道，断开自动回退 SSH。
- **3 档调度策略（每张 Host 卡片可实时切换）**：
  - **`常驻优先`（`overflow`，临时节点默认）**：常驻服务器优先接任务，满载或任务显式指定时自动调度到在线临时节点；
  - **`平等调度`（`normal`）**：在线期间与常驻节点同等参与自动调度；
  - **`仅面板协同`（`manual_only`）**：不自动接后台队列任务，但完全纳入 `Panels` 统一管控与跨节点互调。
- **休眠防丢回传**：源面板在临时节点发起 `panel.call` 后若中途合盖休眠，远端完成的结果会以 `pending_reply` 暂存在 Raft 中，待该节点重新唤醒上线后自动补推回源面板。

#### 4. 典型 3 步联动示例（面板 A 调面板 B 干活并自动回收结果）
1. 在源面板 A 卡片上点 **`设为源`**（变为 `★ 当前源`），或点顶部 **`用当前聚焦面板为源`**；
2. 在同节点或另一节点的目标面板 B 卡片上点 **`调用/回传`** → 填写子任务 → 保持勾选 **`☑ 自动回传源面板`** → 点 **`派发调用`**；
3. 无需盯屏，底部 `跨面板调用记录` 实时追踪 `waiting` / `blocked` / `replied` 状态，B 完成后结果自动注入回面板 A。

---

### 7.6 macOS Herdr UI 点击交互核验清单（含跨节点 Agent Panel 联动）
在 `cohere-hc` 布局成功加载后逐项点选复核：
- [ ] **`Panels` 标签页 · 点选新建 Agent Panel**：
  - 点击 **`+ 新建 Agent Panel`**，选择本机或任意远端在线 `herdr-core` 节点、Agent 预设（如 `Claude` / `Codex`）、名称、工作目录（可点 `当前目录` 一键填入）和首条任务提示词；勾选 `☑ 在当前 Space 显示` 后点击 **`启动 Agent`**，确认目标节点成功启动并出现在列表与右侧终端中。
- [ ] **`Panels` 标签页 · 实时查询与预览**：
  - 确认各节点 Agent 卡片均展示实时 OSC 7501 状态色点与标签（`idle` / `working` / `done` / `blocked` / `error`）；点击 **`预览`** 折叠展开远端屏幕输出，点击 **`聚焦`** 跳转到对应终端面板。
- [ ] **`Panels` 标签页 · 发消息与跨面板上下文转交**：
  - 点击 **`发消息`**，输入指令并测试 `☑ 仅 idle 发送`，确认指令送达目标面板。
  - 在源面板 A 点击 **`设为源`**（或点击顶部 **`用当前聚焦面板为源`**），再在同节点或另一节点的目标面板 B 上点击 **`转交上下文`**，确认自动抽取 A 的末屏摘要并注入 B（带 `[cohere-handoff from=...]` 标记）。
- [ ] **`Panels` 标签页 · 跨节点调用与自动回传（`panel.call`）**：
  - 选定源面板 A 后，在目标面板 B 上点击 **`调用/回传`**，输入子任务、勾选 **`☑ 自动回传源面板`** 并点击 **`派发调用`**。
  - 观察底部 `跨面板调用记录` 进入 `waiting`；若 B 触发权限确认进入 `blocked`，确认左侧 `Inbox` 立即出现 `Panel Call Blocked` 高亮卡片且可一键 **`Jump to Target Panel`** 处理。
  - B 完成后（哪怕期间关闭 macOS `herdr-app` 或发生 Raft 切主），确认协调端 Leader 自动抓取 B 的输出（或指定结果文件）并自动注入回源面板 A（带 `[cohere-call id=... from=...]`），调用记录自动变为 `replied`。
- [ ] **Agent 自主启动与协调子 Agent 复核（Skill + 模板 + 安全护栏）**：
  - 执行 `cohere-hc skill install --target all`（或通过 `./scripts/install.sh --role desktop` 自动安装），确认已写入 `~/.claude/skills/cohere-hc-panels/SKILL.md`、`~/.codex/skills/cohere-hc-panels/SKILL.md`、`~/.gemini/config/skills/cohere-hc-panels/SKILL.md`、`~/.config/herdr-core/templates/cohere-lead.md`、`cohere-worker.md` 与 `~/.config/herdr-app/AGENTS.local.md`。
  - 执行 `cohere-hc coord write-agent-config` 生成受限 `agent.json`（`role: "agent"`）；在 `herdr-app` 中启动 `Lead Agent`（`cohere-lead` 模板）并让它跨节点调用子 Agent，确认：
    1. 子 Agent 卡片在 Mod 中标注 `by <actor>` / `from <source>`；
    2. Agent 可正常 `panel spawn / read / send / handoff / call / wait` 及清理自己创建的 `cohere.panel=1` 子面板；
    3. Agent 尝试 `--force` 绕过 `blocked` 提示返回 `403 agent_force_forbidden`，尝试 `panel kill` 普通用户 shell 返回 `403 agent_panel_scope_forbidden`，尝试 `approve plan` 仍返回 `403 agent_role_forbidden`。
- [ ] **全局池与 4 类审批卡完整展示与操作**：
  - 切换 `Inbox` 标签页，复核 `plan_approval`、`busy_exception`、`transfer_approval`（入站/回传）、`question / review / unknown` 卡片及 Dock 未读角标（`setBadge`）。
- [ ] **离线与无 Quorum 安全态**：
  - 停止协调端（或断开 macOS 网络）后，顶部出现 `OFFLINE · Last synced #<seq> — write actions disabled`，全部写/发送/审批按钮禁用，绝不出现伪成功。
  - 集群失去多数派时，顶部出现 `DEGRADED · No Quorum (Read-Only · #<seq>) — write actions disabled`，全部写按钮禁用。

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
