# Cohere HC (`cohere-hc`) Manual Review & Acceptance Test Guide

**English** | [简体中文](MANUAL_TEST_GUIDE.zh-CN.md)

This handbook provides a systematic manual review and acceptance checklist for `cohere-hc` core workflows, multi-node scheduling, data-compliance safety rails, failover recovery, and the Herdr desktop experience.

---

## 0. Prerequisites & Isolated Test Environment

### 0.1 Prerequisites
- **Go 1.23+** (for building the `CGO_ENABLED=0` static binary and running `-race` tests)
- **`hc` (`herdr-core`) 0.1.22+** (required on execution and agent nodes; optional on `--transport ssh` / `auto` coordinators and unused on witnesses)
- **`cohere-hc` binary**: passive SSH-only execution nodes do **not** need `cohere-hc`, whereas desktop UI machines, `reverse_hc` workers, and autonomous-agent nodes that initiate scheduling install `cohere-hc` in client/worker mode without running `coord serve`
- **Python 3** (used for remote mount verification and chunked transfers)
- **Node.js 18+** (for running Herdr Mod unit tests)
- **Desktop `herdr-app`** (only required for Section 7 desktop UI testing; macOS or Linux with glibc ≥ 2.35)

### 0.2 Build the Static Binary
```bash
CGO_ENABLED=0 go build -o ./cohere-hc ./cmd/cohere-hc
./cohere-hc version
file ./cohere-hc   # should report statically linked
```

### 0.3 Isolated Test Environment (Protect Daily `hc` Sessions)
Run local manual tests inside a temporary directory and dedicated `HC_SESSION`, then clean up with `hc server stop`:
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
> Note: Unix domain socket paths are capped at 107 bytes, so keep `TEST_ROOT` and `HC_SESSION` short (e.g., `/tmp/chc-manual.XXXXXX` + `man`).

---

## 1. Automated Baseline Verification

Run the full automated test suite before starting manual hardware checks:

```bash
# 1. Full Go race tests (DAG, mount anti-escape, SQLite CAS, 9 MiB chunked transfer, multi-node, and role auth)
go test -race -count=1 ./...

# 2. Herdr Mod logic and contract unit tests
node --test herdr/mods/cohere-hc/test/mod.test.mjs

# 3. Live hc capability verification (core.id, OSC 7501, hc connect, >1 MiB chunked I/O)
./scripts/verify_hc.sh

# 4. Live local non-Git end-to-end regression
./scripts/e2e_local.sh
```

**Expected result**: All 4 commands exit with code `0`, with no race warnings or verification failures.

---

## 2. Scenario 1: Local Non-Git Closed Loop (Command + Agent + OSC 7501 + Human Sign-Off)

**Goal**: Verify that in an ordinary folder (without `.git`), a local coordinator completes plan approval → execution → OSC 7501 human takeover → artifact verification → versioned human sign-off.

### 2.1 Start Coordinator and Check Health
In terminal 1:
```bash
./cohere-hc coord serve --local --listen 127.0.0.1:7420 --state-dir "$COHERE_HC_STATE_DIR"
```
In terminal 2 (with the same isolated environment variables exported):
```bash
# Verify client.json mode is 0600
ls -l "$COHERE_HC_CONFIG"

# Health check
./cohere-hc doctor
```
**Checkpoints**:
- `doctor` reports `hc.ok == true`, `sqlite.ok == true`, and `coordinator.ok == true`.
- `client.json` permissions are strictly `-rw-------` (`0600`).

### 2.2 Prepare a Non-Git Directory and Register a Mount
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
Confirm there is no `.git` directory inside `$TEST_ROOT/work`.

### 2.3 Submit a Plan with OSC 7501 Blocking & Human Sign-Off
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

### 2.4 Take Over the OSC 7501 Block & Sign Off Artifacts
1. Wait 1–2 seconds and run `./cohere-hc task ls`; confirm `t-local-1` enters `waiting_human`.
2. Inspect the reference-first context bundle created locally on the host:
   ```bash
   ls -la "$TEST_ROOT/work/.cohere-attempts"/*/
   cat "$TEST_ROOT/work/.cohere-attempts"/*/BRIEF.md
   ```
   Confirm only authorized input paths and digests are referenced (no full directory copy).
3. Attach to the terminal via `hc` and press Enter to proceed:
   ```bash
   hc ls --label cohere.task=t-local-1
   # Note the address (e.g., t1), then attach (press Enter, or run: hc keys t1 enter)
   hc attach t1
   ```
4. After the terminal exits, run `./cohere-hc task ls` and `./cohere-hc approve ls`; confirm the task enters `awaiting_review` and generates an `artifact_review` approval card.
5. Inspect artifact metadata and SHA-256, then sign off:
   ```bash
   ./cohere-hc artifact ls --task t-local-1
   REV_APP="$(./cohere-hc approve ls | python3 -c 'import sys,json; print(json.load(sys.stdin)[0]["id"])')"
   ./cohere-hc approve review "$REV_APP" --note "manual verified"
   ./cohere-hc task ls   # confirm status == "done"
   ```
6. **Optional agent check**: Replace `command` with `["claude"]` or `["codex", "--no-daemon"]` (Codex must always include `--no-daemon`) and repeat the launch/takeover flow.

---

## 3. Scenario 2: Multi-Node Shared-Storage Research Flow (Desktop Offline + Same-Domain Zero Copy)

**Topology**:
- **Node B (always-on coordinator)**: Runs `cohere-hc coord serve --listen <LAN/Tailscale-IP>:7420`, paired with Node C via `hc machine add node-c <ssh-target>`.
- **Node C (execution-only node)**: Has `hc` installed, **no `cohere-hc` installed**.
- **Node A (desktop client)**: `~/.config/cohere-hc/client.json` points to Node B.
- B and C mount the same shared storage directory at different absolute paths (e.g., `/mnt/nfs-lab` on B and `/data/shared-lab` on C), both containing the same `.sentinel` file.

### 3.1 Verification Steps
1. Sync hosts and register mounts from B or A:
   ```bash
   cohere-hc host sync
   cohere-hc host ls   # record CORE_B and CORE_C
   cohere-hc domain create --id lab --name "Lab Shared" --restricted
   cohere-hc mount add --host "$CORE_B" --domain lab --root papers --path /mnt/nfs-lab --rw rw --sentinel .sentinel --sentinel-sha "$SENT_SHA"
   cohere-hc mount add --host "$CORE_C" --domain lab --root papers --path /data/shared-lab --rw rw --sentinel .sentinel --sentinel-sha "$SENT_SHA"
   ```
2. Create a restricted project (whitelist limited to `CORE_B,CORE_C`):
   ```bash
   cohere-hc project create --name "shared-research" --hosts "$CORE_B,$CORE_C" --restricted
   ```
3. Submit a 3-task DAG plan:
   - `t-csv` (`allowed_hosts: [CORE_B]`, reads `lab/papers:study/input.csv`, writes `lab/papers:study/csv_summary.json`)
   - `t-paper` (`allowed_hosts: [CORE_C]`, reads `lab/papers:study/paper.txt`, writes `lab/papers:study/paper_notes.md`)
   - `t-report` (depends on `t-csv` and `t-paper`, `requires_human_review: true`, writes `lab/papers:study/final_report.md`)
4. Approve the plan on desktop A (`cohere-hc approve plan <id>`), then **immediately close Herdr on A and disconnect A from the network**.
5. Once tasks finish, reconnect A and run:
   ```bash
   cohere-hc task ls
   cohere-hc artifact ls
   ```

### 3.2 Checkpoints
- While desktop A is offline, B and C run `t-csv` / `t-paper` in parallel and automatically unlock and execute `t-report` through `awaiting_review`.
- On B, verify `$COHERE_HC_STATE_DIR/staging/` is empty and the `transfers` table has no rows (same-domain shared storage: **zero copy, 0 bytes transferred**).
- Without transfer approval, A can only view metadata, SHA-256 digests, and summaries via CLI/Mod—it cannot pull raw restricted files.

---

## 4. Scenario 3: Whitelist Congestion, Deduplicated Busy Card & Two-Way Exception Approval

**Goal**: Verify deduplicated busy-exception cards when whitelisted hosts are full, automatic superseding on recovery, that selecting an exception host does **not** approve file transfers, and independent inbound/outbound transfer approvals.

### 4.1 Verification Steps
1. Set whitelist host B to `1` slot: `cohere-hc host configure --id "$CORE_B" --slots 1 --models local-llm`.
2. Ensure non-whitelist host A is online without `lab/papers` mounted: `cohere-hc host configure --id "$CORE_A" --slots 1 --models local-llm`.
3. Submit two tasks: `t-01-occupy` (holds B's only slot, e.g., `sleep 60`) and `t-02-csv` (inputs `lab/papers:study/desensitized.csv` and `lab/papers:study/raw_paper.pdf`, output `lab/papers:study/result.csv`).
4. Approve the plan, wait 2 scheduling cycles, and run `cohere-hc approve ls`:
   - **Checkpoint 1 (deduplication)**: Despite multiple scheduling scans, there is exactly **1** `busy_exception` card for `(t-02-csv, plan_revision_id)`.
5. **Branch A (wait for recovery)**: Let `t-01-occupy` finish or cancel it to free B's slot. Confirm `t-02-csv` automatically starts on B and the `busy_exception` card becomes `superseded`.
6. **Branch B (one-time exception on A + two-way manifest approval)**: Recreate congestion and approve the `busy_exception` card onto A:
   ```bash
   cohere-hc approve busy "$BUSY_APP_ID" --host "$CORE_A"
   ```
   - **Checkpoint 2 (host choice ≠ transfer approval)**: Run `cohere-hc task ls`; `t-02-csv` must be in `waiting_transfer_approval`. Confirm no files arrived on A and `hc ls` shows no new terminal started (**zero copy, zero launch**).
7. Prepare an inbound transfer manifest containing only the sanitized CSV (deliberately excluding `raw_paper.pdf`):
   ```bash
   cohere-hc transfer prepare-in t-02-csv --host "$CORE_A" --only lab/papers:study/desensitized.csv --dest-dir /tmp/node-a-in
   ```
   Inspect the `transfer_in` card via `cohere-hc approve ls` (URI, SHA-256, size, TTL), then approve and execute:
   ```bash
   cohere-hc approve transfer "$XFR_IN_APP_ID"
   cohere-hc transfer execute "$XFR_IN_ID"
   ```
   - **Checkpoint 3 (least-privilege staging)**: Confirm `/tmp/node-a-in/lab/papers/study/desensitized.csv` exists with matching contents, `raw_paper.pdf` **does not exist** on A, and coordinator staging files were cleaned up automatically.
8. Once `t-02-csv` writes its output into attempt staging on A and exits `0`, check `cohere-hc approve ls`:
   - **Checkpoint 4 (independent return approval)**: Confirm the task enters `waiting_output_transfer` and creates a separate `transfer_out` approval card. Approve and execute it; verify the artifact is SHA-256-checked and atomically committed back to B at `lab/papers:study/result.csv`, advancing the task to `done` (or `awaiting_review`).
9. **Model policy enforcement check**: Submit a task with `model_service: "unapproved-model"` and confirm it is rejected (`model_policy_denied`) even when granting a host exception.

---

## 5. Scenario 4: Faults, Safety Red Lines, Role Isolation & Online Backup/Recovery

### 5.1 Agent Role Privilege Escalation Rejection
Read `agent_token` from `$COHERE_HC_STATE_DIR/tokens.json` and create a temporary agent config:
```bash
AGENT_TOK="$(python3 -c "import json; print(json.load(open('$COHERE_HC_STATE_DIR/tokens.json'))['agent_token'])")"
COORD_URL="$(python3 -c "import json; print(json.load(open('$COHERE_HC_CONFIG'))['coordinator_url'])")"
cat > "$TEST_ROOT/agent.json" <<EOF
{"coordinator_url": "$COORD_URL", "token": "$AGENT_TOK", "role": "agent", "actor_name": "test-agent"}
EOF
chmod 0600 "$TEST_ROOT/agent.json"

# Attempting to approve a plan with an agent token must return HTTP 403 agent_role_forbidden
COHERE_HC_CONFIG="$TEST_ROOT/agent.json" ./cohere-hc approve plan appr_dummy
```
**Expected result**: `coordinator HTTP 403: {"detail":"action \"plan.approve\" requires human operator role","error":"agent_role_forbidden"}`.

### 5.2 Mount Verification & Anti-Escape Security Checks
```bash
# 1. Empty directory mounts must be rejected, and missing directories must never be auto-created
mkdir -p "$TEST_ROOT/empty_mnt"
./cohere-hc mount add --host "$HOST_ID" --domain local --root bad1 --path "$TEST_ROOT/empty_mnt"
./cohere-hc mount add --host "$HOST_ID" --domain local --root bad2 --path "$TEST_ROOT/nonexistent_mnt"
test ! -e "$TEST_ROOT/nonexistent_mnt"   # must not exist

# 2. Traversal URIs must be rejected at plan.create time
# (change an input URI in plan JSON to "local/study:../secret.txt" -> expect invalid logical URI)

# 3. Symlinks escaping the mount root must be blocked before dispatch and release the slot
ln -s /etc/hosts "$TEST_ROOT/work/escape.txt"
# Submit and approve a task reading local/study:escape.txt; confirm it is blocked with no terminal launched
```

### 5.3 Double-Click Idempotency (`command_id`)
```bash
./cohere-hc mod action --command-id "cmd-manual-idem-1" --action "plan.approve" --payload "{\"approval_id\":\"$PLAN_APP\"}"
./cohere-hc mod action --command-id "cmd-manual-idem-1" --action "plan.approve" --payload "{\"approval_id\":\"$PLAN_APP\"}"
```
**Expected result**: The second call returns `"replayed": true` with the exact same `result` payload and no duplicate side effect.

### 5.4 Coordinator Restart Reconciliation & Online Backup
1. Start a 15-second task (e.g., `sleep 15 && echo ok > after_restart.txt`).
2. Take an online backup while the task is running:
   ```bash
   ./cohere-hc coord backup --dest "$TEST_ROOT/cohere-backup.db"
   ls -lh "$TEST_ROOT/cohere-backup.db"
   ```
3. Stop `cohere-hc coord serve` with `Ctrl-C` and wait 16 seconds (the `hc` terminal keeps running and completes independently).
4. Restart `cohere-hc coord serve --local --listen 127.0.0.1:7420 --state-dir "$COHERE_HC_STATE_DIR"`.
5. Run `./cohere-hc task ls`:
   - **Expected result**: The coordinator reconciles via `hc ls --all`, detects the clean exit, verifies `after_restart.txt`, and advances the task to `done` / `awaiting_review`.

### 5.5 Cancellation Semantics & `unknown` Safety Lock
- **Cancellation**: Run `./cohere-hc task cancel <task_id>` on a long-running task; confirm publish authority is revoked before terminating the terminal, final status is `canceled`, host slots are released, and downstream tasks stay `waiting_deps`.
- **`unknown` lock**: If a remote `hc` host is killed or disconnected mid-run, reconciliation marks the task `unknown` and emits an `unknown_resolve` card while keeping downstream blocked; running `task resolve-unknown <id> --resolution retry` on a non-idempotent task must be rejected (only `--resolution fail` is permitted).

---

## 6. Scenario 5: V2 Embedded Raft Elastic Cluster + Zero-hc Coordinator + Failover & Isolated Recovery

**Goal**: Verify a 2+1 (Witness) or 3-node HA coordinator cluster over Tailscale Mesh, coordinators with zero `hc` installed driving nodes via direct SSH, transparent Follower forwarding, Leader failover reconciliation, quorum-loss read-only lock, and explicit `recover-single` recovery.

### 6.1 Zero-`hc` Coordinators & Direct System SSH Host Onboarding
1. **Generate & distribute cluster credentials `tokens.json` (mode `0600`)**:
   - **Auto-generation**: Starting the initial leader **B1** with `cohere-hc coord serve --bootstrap --advertise-http http://100.64.0.1:7420` automatically creates `<state-dir>/tokens.json` (default `~/.local/state/cohere-hc/tokens.json`, mode `0600`) containing 3 random keys:
     ```json
     {
       "human_token": "chc_h_<48-hex-chars>",
       "agent_token": "chc_a_<48-hex-chars>",
       "cluster_secret": "chc_c_<48-hex-chars>"
     }
     ```
     *(Pre-creating the same JSON structure manually with `openssl rand -hex 24` and `chmod 0600` is also supported—valid existing files are reused without overwriting.)*
   - **Copy to joining nodes B2 / B3** (must be done before running `--join`):
     ```bash
     for host in user@100.64.0.2 user@100.64.0.3; do
       ssh "$host" 'mkdir -p ~/.local/state/cohere-hc && chmod 700 ~/.local/state/cohere-hc'
       scp ~/.local/state/cohere-hc/tokens.json "$host:~/.local/state/cohere-hc/tokens.json"
       ssh "$host" 'chmod 600 ~/.local/state/cohere-hc/tokens.json'
     done
     ```
2. **Start the 3-node cluster**:
   - **Minimal default commands (recommended)**: `--bootstrap` on B1 requires explicit `--advertise-http` (from which `--listen` and `--raft-addr` are derived automatically). On joining nodes, passing `--join` or `--witness --join` enables `--mode cluster`, uses the hostname as `--node-id`, selects the matching local IP (via `--join` CIDR / Tailscale `100.64.0.0/10` / OS route table), defaults ports to `7420` (HTTP) and `7421` (Raft), and derives `--advertise-http`. With no local `hc`, default `--transport auto` selects system `ssh`:
     ```bash
     # Node B1 (initial leader: explicit --advertise-http; --listen and --raft-addr derived automatically; add --ssh-port 2222 if sshd uses a non-22 port)
     cohere-hc coord serve --bootstrap --advertise-http http://100.64.0.1:7420

     # Node B2 (auto-selects local IP matching --join CIDR; optional --ssh-port 2222 persists non-22 SSH port in Raft)
     cohere-hc coord serve --join http://100.64.0.1:7420 --ssh-port 2222

     # Node B3 (lightweight Witness: voting only, no scheduling or transfers)
     cohere-hc coord serve --witness --join http://100.64.0.1:7420
     ```
   - **Non-22 SSH ports**: `coord serve` accepts `--ssh-port <N>` (or `COHERE_HC_SSH_PORT` / `"ssh_port"` in `coord.json`) to announce the host's SSH port. After joining, the port persists in Raft-replicated `cluster_peers` (retained across restarts without repeating the flag) and is automatically inherited by `host add --ssh user@100.64.0.2`. For standalone execution nodes, pass `--ssh-port 2222`, `user@host:2222`, or `ssh://user@host:2222` to `host add` / `host configure`; both SSH transport and RTT probing honor it.
   - **Full explicit flags (custom ports, `node-id`, `--ssh-bin`, or multiple instances on one machine)**:
     ```bash
     # Node B1 (initial Leader)
     cohere-hc coord serve --mode cluster --transport ssh --ssh-bin /usr/bin/ssh --bootstrap \
       --node-id b1 --listen 100.64.0.1:7420 --raft-addr 100.64.0.1:7421 \
       --advertise-http http://100.64.0.1:7420 --state-dir ~/.local/state/cohere-b1

     # Node B2 (hot-standby full Voter)
     cohere-hc coord serve --mode cluster --transport ssh \
       --node-id b2 --listen 100.64.0.2:7420 --raft-addr 100.64.0.2:7421 \
       --advertise-http http://100.64.0.2:7420 --join http://100.64.0.1:7420 \
       --state-dir ~/.local/state/cohere-b2

     # Node B3 (lightweight Witness)
     cohere-hc coord serve --mode cluster --witness --transport ssh \
       --node-id b3 --listen 100.64.0.3:7420 --raft-addr 100.64.0.3:7421 \
       --advertise-http http://100.64.0.3:7420 --join http://100.64.0.1:7420 \
       --state-dir ~/.local/state/cohere-b3
     ```
3. Configure `~/.config/cohere-hc/client.json` with `coordinator_urls: ["http://100.64.0.2:7420", "http://100.64.0.1:7420", "http://100.64.0.3:7420"]` (placing Follower B2 first intentionally tests transparent forwarding).
4. Onboard execution node C over direct SSH (no `hc` required on B1/B2/B3):
   ```bash
   cohere-hc host add --ssh liuk@gpu-c.tailnet.ts.net --slots 4 --gpu 1
   cohere-hc coord cluster status
   ```
   **Checkpoints**:
   - `cluster status` reports `mode: "cluster"`, `has_quorum: true`, and 3 peers (with `b3.witness == true`).
   - `host ls` shows node C with `transport_mode == "ssh_hc"` and its permanent `core.id` locked.

### 6.2 Kill Leader B1 Mid-Run to Verify Lossless Failover & Idempotency

Raft defaults to a `1s` commit timeout, `1500ms` heartbeat and base election timeouts, and a `750ms` leader lease. Witnesses double only their candidate election timeout (`3s`). Override `raft_commit_timeout` and `raft_election_timeout` in each node's `coord.json` and restart nodes one at a time. See [Raft timing defaults and overrides](../README.md#raft-timing-defaults-and-overrides).

1. Submit a 20-second task and approve it with a fixed `command_id`:
   ```bash
   cohere-hc mod action --command-id "cmd-failover-test-1" --action "plan.approve" --payload "{\"approval_id\":\"$PLAN_APP\"}"
   ```
2. Once the task starts running on node C, **kill Leader B1 immediately with `kill -9`**.
3. Poll `cohere-hc coord cluster status` every 1 second until a new Leader is elected and `has_quorum: true`. Record the elapsed failover time from B1 exit to new Leader takeover.
   - **Checkpoint 1 (Witness never steals scheduling authority)**: The new Leader must be full voter `b2` (even if `b3` briefly wins an election, it automatically transfers leadership to `b2`), and `term` must strictly increase.
4. Replay the exact same `command_id`:
   ```bash
   cohere-hc mod action --command-id "cmd-failover-test-1" --action "plan.approve" --payload "{\"approval_id\":\"$PLAN_APP\"}"
   ```
   - **Checkpoint 2 (cross-failover idempotency)**: The client fails over to `b2` and receives `"replayed": true` with no duplicate dispatch.
5. Wait for the task on node C to finish; confirm `b2` reconciles over SSH, verifies outputs, and advances the task to `done` (or recovers missing chunks and completes SHA-256 atomic placement if a transfer was mid-flight).

### 6.3 Automatic RTT-Aware Leader Selection & Later-Node Named-Parameter Override
1. **3-tier latency probe priority** (evaluated every `lt_timeout`, default `60s`):
   - **Tier 1 (`herdr-app` online)**: latency from each `cohere-hc` node to online `herdr-app` client(s) (reported automatically by `cohere-hc mod` heartbeats, or probed directly via `herdr_app_probe_addr`).
   - **Tier 2 (`herdr-app` offline + active tasks)**: average latency to **all `herdr-core` hosts currently running active tasks**.
   - **Tier 3 (`herdr-app` offline + no active tasks)**: average latency to **all online `herdr-core` hosts**.
2. **Consecutive improvement trigger**: When a non-witness full voter achieves effective latency better than the current Leader by at least `lt_torr` (default `50ms`, set `0` to disable) for **`lt_times` consecutive rounds** (default `2`), `LeadershipTransfer` is triggered automatically. Any round that misses the threshold or switches probe tiers resets the streak; Witnesses are never selected as Leader.
3. Configure via CLI flags (`--lt-torr` / `--lt-times` / `--lt-timeout`) or `<state-dir>/coord.json` (`--config`):
   ```json
   {
     "lt_torr": 50,
     "lt_times": 2,
     "lt_timeout": "60s"
   }
   ```
4. **Verify named-parameter override by a later-started node**:
   - Start B1 with `--lt-torr 80 --lt-times 3 --lt-timeout 30s`.
   - Join B2 specifying only `--lt-torr 40` (omitting `--lt-times` and `--lt-timeout`).
   - Run `cohere-hc coord cluster rtt-policy` and confirm the merged policy is `lt_torr == 40`, `lt_times == 3`, and `lt_timeout_ms == 30000` (only the explicitly passed `lt_torr` was overridden).

### 6.4 Quorum-Loss Read-Only Lock & Explicit Isolated Recovery
1. Stop Witness B3 as well (only B2 remains alive out of 3 voters; quorum is lost).
2. Attempt any write operation (e.g., `cohere-hc project create --name should-fail`):
   - **Checkpoint 3 (split-brain write lock)**: Must return `503 no_quorum_leader` and reject writes/dispatches; the Herdr Mod status pill shows **`No Quorum · Read-Only`** and disables all write buttons.
3. Stop B2 and run explicit single-node recovery:
   ```bash
   cohere-hc coord recover-single --state-dir ~/.local/state/cohere-b2 --node-id b2 --raft-addr 100.64.0.2:7421
   ```
   Restart B2 without `--bootstrap` or `--join`; confirm writes resume and all existing projects, approvals, and task history remain intact.

### 6.5 Running Coordinators via `systemd --user` (`cohere-hc-coord.service`)
1. Generate the unit (if an older foreground or rolling-release `screen` wrapper such as `SCREEN -dmS cohere-hc-... roll.py` running `cohere-hc coord serve` is active, stop the wrapper and child process first to release ports `7420`/`7421` and DB locks; existing `raft/raft.db` and `cohere.db` state is reused automatically):
   ```bash
   ./scripts/install.sh --role coordinator --bootstrap --advertise-http http://100.64.0.1:7420
   ```
2. Reload systemd, enable lingering (so the coordinator survives SSH logout and starts on boot), and start the service:
   ```bash
   systemctl --user daemon-reload
   systemctl --user enable --now cohere-hc-coord.service
   sudo loginctl enable-linger "$USER"
   ```
3. Verify logs and cluster membership:
   ```bash
   journalctl --user -u cohere-hc-coord.service -n 50
   cohere-hc coord cluster status
   ```

---

## 7. Herdr Desktop (macOS) Manual Installation & Testing

> **Status note**: `herdr/mods/cohere-hc/` (`mod.json` + native `gpui-kit` `main.js` + testable `controller.js` / `client.js` / `cards.js` / `nav.js` / `ui_helpers.js` / `i18n.js`) and `herdr/layouts/cohere-hc.json` are built against the exported `AGENTS.md`, `herdr.d.ts`, and `gpui-kit.d.ts` definitions and pass `node --test` contract checks. Because the EL9 Linux build box lacks `GLIBC_2.35`, run `herdr-app check` and visual screenshots on macOS using the steps below.

### 7.1 Prepare the macOS `cohere-hc` Binary
- **Option A (build directly on macOS, requires Go 1.23+)**:
  ```bash
  cd /path/to/cohere-hc
  CGO_ENABLED=0 go build -o ~/.local/bin/cohere-hc ./cmd/cohere-hc
  chmod 0755 ~/.local/bin/cohere-hc
  ```
- **Option B (cross-compile on Linux and copy to macOS)**:
  ```bash
  # Apple Silicon (M1/M2/M3/M4)
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -o cohere-hc-darwin-arm64 ./cmd/cohere-hc
  # Intel Mac
  CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -o cohere-hc-darwin-amd64 ./cmd/cohere-hc
  ```
  Place the binary at `~/.local/bin/cohere-hc` on macOS (ensure `~/.local/bin` is on `PATH`; if macOS Gatekeeper flags it, run `xattr -d com.apple.quarantine ~/.local/bin/cohere-hc`).

### 7.2 Install the Mod & Layout into `~/.config/herdr-app/`
Use either the installer script or manual symlinks:

- **Option A (installer script — builds `~/.local/bin/cohere-hc`, links Mod & Layout, and synchronously runs `cohere-hc skill install --target all`)**:
  ```bash
  ./scripts/install.sh --role desktop
  ```
- **Option B (manual symlinks + skill sync)**:
  ```bash
  REPO_DIR="/path/to/cohere-hc"
  mkdir -p ~/.local/bin ~/.config/herdr-app/mods ~/.config/herdr-app/layouts ~/.config/cohere-hc

  # Symlink Mod folder and Layout file (leaves all other ~/.config/herdr-app files untouched)
  ln -sfn "$REPO_DIR/herdr/mods/cohere-hc" ~/.config/herdr-app/mods/cohere-hc
  ln -sfn "$REPO_DIR/herdr/layouts/cohere-hc.json" ~/.config/herdr-app/layouts/cohere-hc.json

  # Sync agent skills, herdr-core templates, and AGENTS.local.md
  cohere-hc skill install --target all

  # Verify symlinks
  ls -la ~/.config/herdr-app/mods/cohere-hc ~/.config/herdr-app/layouts/cohere-hc.json
  ```

### 7.3 Configure Client Credentials & Verify CLI Connectivity First
1. **Write `~/.config/cohere-hc/client.json` (mode `0600`)**:
   - **Single-node mode**: Running `cohere-hc coord serve --local` generates `~/.local/state/cohere-hc/tokens.json` and writes `~/.config/cohere-hc/client.json` automatically.
   - **Cluster mode**: Copy `human_token` into `"token"` and `cluster_secret` into `"cluster_secret"` from B1's `~/.local/state/cohere-hc/tokens.json` (or pass `--write-client-config` on B1 for a local copy), and write macOS `~/.config/cohere-hc/client.json`:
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
   - **Which nodes need `cohere-hc`, `SKILL.md`, `tokens.json`, and `client.json` / `agent.json`**:
     - `cohere-hc` is a single binary serving both coordinator server and client roles. **`cohere-hc coord serve` never reads `client.json`** (it reads only `tokens.json` under `state-dir`). Any node that actively initiates scheduling (desktop UI or autonomous agent Skill) needs `cohere-hc` installed as a **CLI client** even when it does not run `coord serve`:

     | Node Role | `cohere-hc` Binary & Service | `hc` (`herdr-core`) | Agent `SKILL.md` | `tokens.json` | `client.json` / `agent.json` & `actor_name` |
     | :--- | :--- | :--- | :--- | :--- | :--- |
     | **Desktop (`herdr-app` on macOS)** | **Required** (client mode for Mod/CLI; optional `cohere-hc worker`; no `coord serve`) | Required for local sessions | **Installed** (`--role desktop` syncs `--target all`) | Not needed | `client.json` **Required** (`role: "human"`, `actor_name: "mac-operator"`, `human_token` + `cluster_secret`) |
     | **Autonomous-agent `herdr-core` node** (agents run `cohere-hc panel ...` themselves) | **Required** (CLI client mode only — no `coord serve`) | **Required** | **Required** | Not needed | `agent.json` or `client.json` **Required** (`role: "agent"`, **`actor_name: "agent-<host-name>"`**, `agent_token` only; **omit `cluster_secret`**; CLI falls back to `agent.json`) |
     | **Passive SSH-scheduled node** (only receives tasks/calls, never schedules others) | **Not required** (required only for zero-`sshd` `reverse_hc` worker; optional for `cohere-hc panel reply`) | **Required** | **Optional** (recommended if `cohere-hc` is installed; otherwise OSC `done` + delta fallback works) | Not needed | Not needed (or `agent.json` if `cohere-hc panel reply` is used) |
     | **Coordinator node (Leader / Hot-Standby Voter)** | **Required** (`cohere-hc coord serve`) | Optional (`--transport ssh` / `auto`) | Synced by default if running local agents | **Required** (shared across cluster) | `agent.json` auto-maintained; `client.json` optional (`--write-client-config`, `actor_name: "coord-<node-id>"`) |
     | **Pure Witness node (NAS / small VPS)** | **Required** (`cohere-hc coord serve --witness`) | **Not needed** | **Not needed** | **Required** (shared across cluster) | **Not needed** |

     - **One-shot provisioning note**: Running `cohere-hc skill install --host <node-or-all> --target all` on a coordinator pushes all 10 `SKILL.md` targets, `herdr-core` templates, and mode-`0600` `~/.config/cohere-hc/agent.json`; ensure the `cohere-hc` binary itself is installed on `PATH` (e.g., `~/.local/bin/cohere-hc`) on any node whose agents invoke `cohere-hc` CLI commands.

     - **Why `agent-<host-name>`?** `actor_name` does not affect auth (`token`) or routing (permanent `core.id`). It flows via `X-Cohere-Actor` into the `cohere.created_by` panel label (e.g., `t12 · by agent-gpu`), `panel_calls.created_by`, and audit logs—making cross-node origin immediately clear instead of defaulting every host to `herdr-agent`.
     - **Example `client.json` for an autonomous-agent `herdr-core` node** (mode `0600`, `agent_token` starting with `chc_a_...`, **no `cluster_secret`**):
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
       Or generate it on a coordinator and copy it over:
       ```bash
       cohere-hc coord write-agent-config \
         --urls http://100.64.0.1:7420,http://100.64.0.2:7420,http://100.64.0.3:7420 \
         --actor agent-gpu \
         --dest /tmp/agent-gpu.json
       # Copy to ~/.config/cohere-hc/client.json (or agent.json + COHERE_HC_CLIENT_CONFIG) and chmod 0600
       ```
2. Verify every thin-client command used by the Mod:
   ```bash
   cohere-hc doctor
   cohere-hc mod snapshot | head -n 40
   cohere-hc mod panels | head -n 40
   cohere-hc mod events --since 0 | head -n 40
   ```
   **Expected result**: `doctor` shows `coordinator.ok == true` (and `cluster.has_quorum == true`); `mod snapshot` and `mod panels` return valid JSON without any plaintext tokens.

### 7.4 Run `herdr-app check`, Switch Layout & Capture Screenshot on macOS
1. Check `herdr-app` and `hc` versions:
   ```bash
   herdr-app --version
   hc --version
   ```
2. Run static and first-frame render validation (`checking()` guards prevent side effects):
   ```bash
   herdr-app check ~/.config/herdr-app/mods/cohere-hc
   ```
3. Switch to the `cohere-hc` layout and capture a frame:
   ```bash
   herdr-app do layout.switch '{"name":"cohere-hc"}'
   herdr-app status
   herdr-app shot /tmp/cohere-hc-mod.png
   ```
   - You can also press `ctrl-shift-l` to switch to the `cohere-hc` layout (380px `cohere-hc` Mod on the left, native Herdr `tabs` + terminal pane area on the right).
   - To jump straight into a remote terminal inside the desktop window via **`Focus`**, ensure the host is paired in `hc machine ls` on macOS. Even without pairing, **spawning, previewing, messaging, handoff, calling, and auto-reply** all work through the `cohere-hc` coordinator cluster.

### 7.5 `Cohere HC` Sidebar UI Usage Guide

#### 1. Header Bar & Toggling the Panel
- **Compact brand header**: Left side shows the project icon, health dot, and live cluster summary (e.g., `Leader hz1 · 3 peers` / `Single Online` / `No Quorum · Read-Only` / `Offline`). Right side provides **`+`** (new cross-node agent session), **`↻`** (manual refresh), and layout-aware dock/close controls: on the dedicated **`Cohere HC`** layout, the fixed left sidebar hides **`Dock`** / **`Undock`** and **`×`** (and its floating overlay hides **`Dock`** / **`Undock`** while showing **`×`**); on all other layouts (`main`, `herdr-t3`, `terminals`, etc.), the docked left sidebar hides **`Dock`** / **`Undock`** and shows **`×`** (hides without opening an overlay), while the floating overlay shows **`Dock`** when the left sidebar is absent/hidden (inserting into personal layouts or creating/reusing `<layout>-cohere` for read-only built-in layouts) and **`Undock`** when the left sidebar is already visible. In borderless (`titlebar: "none"`) personal layouts such as **`herdr-t3`** and **`cohere-hc`**, the Mod automatically ensures `"window_drag": true` on its sidebar block so holding and dragging the blank top strip or brand area moves the window (and double-clicking maximizes/restores), while all buttons, tabs, and scrollable content stop propagation cleanly.
- After hiding the sidebar, open the Command Palette (`Cmd+Shift+P` / `app.palette`), choose **`Cohere HC: Open / Toggle Overlay`**, and click **`Dock`** to bring back the docked sidebar (or choose **`Cohere HC: Switch to Cohere Layout`**).
- **4 underlined primary tabs**: **`Sessions`** (live cross-node agent session orchestration), **`Hosts`** (two-zone host cards and detail telemetry dashboard), **`Inbox`** (approvals, blocked alerts synced to the macOS Dock badge, and **`Cross-Panel Calls`** with expandable full replies and per-card delete buttons), and **`Tasks`** (`DAG Tasks` | `Artifacts` sub-tab switcher). The **`⚙`** settings icon at the right end of the tab bar appears **only when the active layout is `Cohere HC`** (`cohere-hc` or a clone of it), and hides automatically on all other layouts (`Herdr` / `main`, `Terminals`, etc.) and inside overlays/panes.
- **Language switching**: Defaults to following the OS language (macOS primary `AppleLanguages`; Linux/Windows system locale). To override manually, press **`Cmd+Shift+P`**, select **`Cohere HC: Language...`**, and choose `Follow System`, `Simplified Chinese`, or `English` (persisted in `~/.config/herdr-app/shared.json`).

#### 2. `Sessions` Tab: Grouped Session List & Expandable Action Drawer
- **Top filter pills & source chip**:
  - Filter pills: `All`, `Attention`, `Working`, `Done` (plus a dismissible `Host: <name> ×` pill when jumping from a Host Detail view).
  - Source chip (3-state model): **`Use Focused as Source`** when unset; switches to dynamic **`Source(Focus): "<title>" ×`** tracking live pane focus; or locks to **`Source: host · name ×`** when explicitly pinned via **`Set Source`** (places an orange pin badge on that session's icon). Every dispatched `panel.call` snapshots its source immutably at dispatch time.
- **Grouped rounded rows**: Automatically grouped by urgency (`Needs Attention` → `Done` → `Working` → `Idle` → `Shell` → `Finished`); click any group header to collapse/expand. Each row displays:
  - Left `34×34` Agent brand icon (auto-detects Antigravity / Claude / Codex / Grok Build / Copilot CLI / Gemini / Pi / OpenCode / Cursor / Aider / Amp / Cohere, plus a custom-agent fallback for any unknown CLI reporting OSC 7501 status or configured in `programs.json`);
  - Two-line summary: `● host · session title` and `status · address · ~/live-cwd` (long paths truncate from the left to keep the deepest directory visible);
  - Right-side quick **`↗`** focus/jump icon (for local or paired `hc machine` hosts) and live status glyph (`Working` spinner / `Done` check / `Blocked` alert).
- **Click any session row** to expand its inline action drawer (**one row expanded at a time**):
  - **Primary 4-button row**: **`Call`** (warm primary button supporting `Auto-reply` and `Send if idle`), **`Focus`**, **`Preview`** (60-line remote screen capture with always-visible vertical scrollbar, wheel/trackpad scrolling, and auto-scroll to the bottom), and **`Send`**.
  - **Secondary footer**: `Set Source` / `★ Source`, `Handoff` (shown on non-source rows once a source is picked), `Rename` (live panels only), `Interrupt`, and `Kill`.

#### 3. `Hosts` Tab: Two-Zone Host Cards & Detail Telemetry Dashboard
- **Host list**: Filter by `All` / `Online` / `Always-on` / `Ephemeral`. When this computer is not yet connected, a **`Connect Local Agent`** onboarding card appears (zero-sshd reverse bridge). Each host card has:
  - **Upper status banner**: `● Online · X ms · transport` badge and a mini-terminal summary (`panels`, `run / done`, and `slots`).
  - **Lower identity footer**: OS/GPU icon, hostname, SSH target or permanent `core.id` prefix, scheduling policy, and role tag (`Static` / `Temp`).
- **Click any host card to open the Host Detail dashboard** (click `‹ Back to Hosts` to return):
  - **4 quick actions**: **`New`** (opens spawn drawer pre-targeted to this host), **`Sessions N`** (jumps to `Sessions` filtered by this host), **`Set Temp / Set Static`**, and **`Rename`** (persistently bound to `core.id` to avoid `localhost` collisions).
  - **Scheduling Policy selector**: `Overflow` (`overflow`) / `Equal` (`normal`) / `Manual Only` (`manual_only`).
  - **Agent Sessions breakdown**: live bar distribution of Agent CLIs running on the host.
  - **Resources & Connection**: `Slots / CPU Cores / GPUs / Memory (MB)` gauges plus `Transport`, `Core ID`, `HC Version`, and `Measured RTT`.
- **Sleep-safe auto-reply**: If a source panel on an ephemeral host sleeps after initiating a `panel.call`, the completed result is queued as `pending_reply` in Raft and auto-delivered once the host reconnects.

#### 4. Typical 3-Step Workflow (Panel A Calls Panel B with Auto-Reply)
1. Click **`Use Focused as Source`**, or expand Panel A and click **`Set Source`** (adds an orange pin badge on its icon).
2. Expand target Panel B (same host or remote host) → click **`Call`** → enter the sub-task (`Auto-reply` defaults on when a non-self source is active and relays the clean conclusion; toggle it off for Inbox-only review) → click **`Dispatch Call`**.
3. Track `waiting` / `blocked` / `pending_reply` / `replied` live in **`Inbox` → `Cross-Panel Calls`** (manual/non-`auto_reply` completions trigger a clickable toast jumping straight to `Inbox` and expanding the card). Click any call card to toggle **`Conclusion` | `Full Output`** (both views have an always-visible vertical scrollbar, support mouse-wheel/trackpad scrolling, and initialize scrolled to the bottom on expand, pill toggle, and `Inbox` entry), copy it, remove it via the human-only trash delete button, or click **`Send to Source (<name>)`** / **`Insert to Focus (<name>)`** (idle-gated, with optional 1-line follow-up note) when ready.

---

### 7.6 macOS Herdr UI Interactive Checklist (Including Cross-Node Agent Panels)
With the `cohere-hc` layout loaded, verify each item interactively:
- [ ] **`Sessions` tab · Spawn a new Agent session**:
  - Click **`+`** in the top-right to open **`New Cross-Node Agent Session`**. Choose a local or remote online `herdr-core` host, preset (e.g., `Claude` / `Codex` / `Grok` / `Copilot` / `Gemini` / `OpenCode`, any extra agent from `programs.json`, or **`Custom...`** for arbitrary CLI commands), name, working directory (test **`Focused Dir`**), and initial prompt (`cohere-hc` adapts `-i` / `--prompt` / `--message` flags automatically). Keep **`Show in Space`** enabled and click **`Launch Agent`**; confirm it launches on the target host and appears in both the session list and right-hand terminal pane.
- [ ] **`Sessions` tab · Grouped layout, status & preview**:
  - Confirm sessions group as `Needs Attention` / `Done` / `Working` / `Idle` / `Shell` / `Finished` with live OSC 7501 state. Expand a row and click **`Preview`** to toggle remote screen output, then test **`Focus`** (and the row's quick **`↗`** icon).
- [ ] **`Sessions` tab · Send message & context handoff**:
  - Click **`Send`**, enter a message, and test **`Send if idle`** to confirm delivery.
  - Click **`Set Source`** on Panel A (or **`Use Focused as Source`** at the top), expand Panel B (same or different host), and click **`Handoff`** to confirm A's recent screen excerpt is injected into B with a `[cohere-handoff from=...]` header.
- [ ] **`Sessions` tab · Cross-node `panel.call` & auto-reply**:
  - With Panel A selected as source, expand Panel B, click **`Call`**, enter a sub-task, keep **`Auto-reply`** checked, and click **`Dispatch Call`**.
  - Switch to **`Inbox`** and watch **`Cross-Panel Calls`** move to `waiting` (confirm non-`auto_reply` completions raise a toast that jumps to `Inbox` and expands the card; toggle **`Conclusion` | `Full Output`** and verify both views display an always-visible vertical scrollbar, scroll smoothly via wheel/trackpad, and initialize scrolled to the bottom on expand, pill switch, and `Inbox` tab entry; verify the optional 1-line follow-up note + idle-gated **`Send to Source` / `Insert to Focus`** button and the human-only trash delete button beside the status pill). If B hits a permission prompt (`blocked`), confirm **`Inbox`** immediately shows a **`Panel Call Blocked`** card with a one-click **`Jump to Target Panel`** button.
  - Once B finishes (even if macOS `herdr-app` was closed or a Raft Leader failover occurred), confirm the Leader reads B's output (or result file), injects `[cohere-call id=... from=...]` back into Panel A, and marks the call `replied`.
- [ ] **Dynamic `⚙` settings button & language switcher**:
  - When switched to the **`Cohere HC`** layout, confirm **`⚙`** appears at the right end of the tab bar and opens Herdr App Settings. Switch back to **`Herdr`** (`main`) or open as an overlay and confirm **`⚙`** disappears.
  - Press **`Cmd+Shift+P`**, run **`Cohere HC: Language...`**, and cycle through `Follow System` / `Simplified Chinese` / `English`; confirm labels and dialogs update live and persist.
- [ ] **Autonomous sub-agent coordination (Skill + templates + guardrails · Panel & NoPanel)**:
  - Run `cohere-hc skill install --target all` (or `./scripts/install.sh --role desktop|worker|coordinator`, or push remotely with `cohere-hc skill install --host all --target all`) and confirm `SKILL.md` is installed across all 10 agent ecosystems (`~/.claude/skills/`, `~/.codex/skills/`, `~/.grok/skills/`, `~/.copilot/skills/`, `~/.gemini/skills/`, `~/.gemini/config/skills/`, `~/.pi/agent/skills/`, `~/.config/opencode/skills/`, `~/.cursor/skills/`, and `~/.agents/skills/cohere-hc-panels/SKILL.md`), plus `~/.config/herdr-core/templates/cohere-lead.md`, `cohere-worker.md`, and `~/.config/herdr-app/AGENTS.local.md`.
  - Confirm `agent.json` (`role: "agent"`) is auto-maintained on non-witness coordinators (and picked up automatically when `client.json` is absent or via `COHERE_HC_CLIENT_CONFIG`), start `Lead Agent` (`cohere-lead` template) in `herdr-app`, and verify:
    1. Child agent cards show `by <actor>` / `from <source>` labels in the Mod.
    2. **Panel & NoPanel flows** work both in-node (omitting `--host` or passing `self`) and cross-node (`--host <name|core.id>`): `panel spawn` / `read` / `send` / `handoff` / `call` / `status` / `reply` / `wait [--children any|all]`, headless `panel call --no-panel --auto-clean --result-file auto --wait -- <argv...>`, and one-shot `panel exec [--raw]`.
    3. Attempting `--force` on a `blocked` prompt returns `403 agent_force_forbidden`, attempting `panel kill` on an ordinary user shell returns `403 agent_panel_scope_forbidden`, and attempting `approve plan` returns `403 agent_role_forbidden`.
- [ ] **Global pool & all 4 approval card categories**:
  - Open **`Inbox`** and verify plan approvals, busy exceptions, transfers (inbound/outbound), and question / review / `unknown` safety-lock cards along with the Dock unread badge (`setBadge`).
- [ ] **Offline & No-Quorum safety states**:
  - Stop the coordinator (or disconnect macOS networking): header pill shows **`Offline`** and all write/send/approval buttons are disabled with no fake success.
  - Drop cluster quorum: header pill shows **`No Quorum · Read-Only`** and all write buttons are disabled.

### 7.7 Sandbox & macOS Manual Uninstall Check
- **Automated script sandbox dry-run (Linux/macOS, leaves real configs untouched)**:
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
- **Manual uninstall on macOS** (removes only `cohere-hc` artifacts, never other Herdr mods/layouts):
  ```bash
  ./scripts/uninstall.sh
  # Or remove manually:
  rm -f ~/.local/bin/cohere-hc \
        ~/.config/herdr-app/mods/cohere-hc \
        ~/.config/herdr-app/layouts/cohere-hc.json \
        ~/Library/LaunchAgents/dev.cohere.hc.coord.plist \
        ~/Library/LaunchAgents/dev.cohere.hc.witness.plist
  ```

---

## 8. Final Manual Review Sign-Off Table

| ID | Review Item | Pass Criteria | Result |
| --- | --- | --- | --- |
| R1 | Automated baseline (Go `-race` + Mod + `verify_hc.sh` + `e2e_local.sh`) | All green, no races or leaks | [ ] |
| R2 | Static single-binary build (`CGO_ENABLED=0`) | Zero external C deps, single executable | [ ] |
| R3 | Scenario 1: Local non-Git closed loop + OSC 7501 + human sign-off | Works without `.git`; full takeover & sign-off | [ ] |
| R4 | Scenario 2: Multi-node shared-storage flow + desktop offline tolerance | B/C finish while A is offline; 0 bytes transferred in-domain | [ ] |
| R5 | Scenario 3: Deduplicated busy card + exception isolation + two-way transfer approval | Single card; zero copy before approval; independent return gate | [ ] |
| R6 | Scenario 4: Agent 403 rails, anti-escape, idempotency, `unknown` lock, restart reconcile, backup | All guardrails block accurately & recovery succeeds | [ ] |
| R7 | Scenario 5: V2 embedded Raft 2+1/3 nodes, zero-`hc` SSH coordinator, failover & isolated recovery | Clean takeover after Leader kill, quorum write lock, `recover-single` works | [ ] |
| R8 | Herdr desktop Mod + role-based install/uninstall (including `--role witness`) | Offline/no-quorum write lockout, accurate terminal jump, clean uninstall | [ ] |
