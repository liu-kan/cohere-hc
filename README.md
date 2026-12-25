# Cohere HC (`cohere-hc`)

**English** | [简体中文](README.zh-CN.md)

`cohere-hc` is a standalone, single-binary Go task coordinator and native Herdr JS Mod built on top of **`herdr-core` (`hc`)**, **`herdr-app`**, and **embedded Raft**.

It scales smoothly from **1 machine (coordinating multiple local coding agents)** to **2+1 Witness or 3+ node high-availability clusters over Tailscale Mesh**—with zero external database dependencies and optional **zero Herdr/hc components on coordinator nodes**.

## Key Capabilities

- **Elastic 1 → 2+1 → 3+ High Availability (Embedded Raft)**:
  - **Single Machine (`--mode single`)**: Zero Raft overhead; coordinates Claude Code, Codex, Gemini CLI, or arbitrary commands in ordinary non-Git folders.
  - **2+1 Witness / 3+ Cluster (`--mode cluster`)**: Pure Go `hashicorp/raft` + BoltDB log store + deterministic SQLite WAL FSM. If a coordinator goes offline, remaining voters elect a new Leader in seconds, reconcile live/finished `hc` terminals, reset any interrupted staging transfers, and resume scheduling without split-brain.
  - **Isolated Recovery**: When a node loses quorum it locks writes automatically (read-only safety mode); an operator can intentionally downgrade a stranded node back to single-node authority via `cohere-hc coord recover-single`.
- **Zero-Daemon Execution Nodes & Optional Zero-Herdr Coordinators**:
  - Execution nodes only need `hc`.
  - With `--transport ssh` (`SSHDirectTransport`), coordinators invoke the system `ssh` client (`--ssh-bin /path/to/ssh` or `COHERE_HC_SSH_BIN`, default `ssh`) to run `ssh <host> hc connect` / `hc events` over your Tailscale/LAN network (inheriting `~/.ssh/config`, keys, `ProxyJump`, and `ssh-agent` without relying on `tailscale ssh`)—requiring **no `hc` or `herdr-app` on coordinator hosts** and zero per-coordinator `hc machine` syncing on failover.
- **Storage Domain Safety & Anti-Escape**: Logical URIs (`domain/root:relative/path`) are verified per host against non-empty mountpoints, optional sentinel SHA-256 files, and `EvalSymlinks` containment—never auto-creating empty mountpoints.
- **Same-Domain Zero Copy & Cross-Domain Two-Way Approval**: Shared verified `StorageDomain` nodes transfer `0` bytes. One-time busy exceptions compete via SQLite CAS (`dispatch_version`), and cross-domain file staging requires explicit human manifest approval (`transfer_in` and independent `transfer_out`), chunked resumable transfer (`> 8 MiB` safe), SHA-256 verification, atomic rename, and automatic TTL cleanup.
- **Ramulus Reliability Primitives**: Permanent `hc core.id` host identity, `unknown` safety lock on uncertain side effects, Raft term fencing (`cohere.term`), client `command_id` idempotent receipts, reference-first `ContextBundle` (`context.json` + `BRIEF.md`), and human/agent role separation.
- **Native Herdr Experience (gpui-kit Mod + Layout)**: Native GPUI Mod (`herdr/mods/cohere-hc/` with `mod.json` + `main.js`) and layout (`herdr/layouts/cohere-hc.json`) with **click-driven cross-node Agent Panel orchestration** (`+ New Agent`, live OSC 7501 status badges, inline screen preview, send message, context handoff, and Raft-replicated `panel.call` auto-reply even when `herdr-app` closes or Raft Leader fails over), plus label-verified terminal navigation (`pane.focus` / `terminal.peek` / `terminal.keep`), cluster status badges, and offline / no-quorum write lockout.

## Quick Start (1 Machine · Local Non-Git Folder)

```bash
# 1. Build static binary (no cgo required)
CGO_ENABLED=0 go build -o cohere-hc ./cmd/cohere-hc

# 2. Start local coordinator (auto-registers local hc and writes 0600 client config)
./cohere-hc coord serve --local

# 3. Verify health
./cohere-hc doctor

# 4. Register an ordinary non-Git folder as a StorageDomain mount
HOST_ID=$(./cohere-hc host ls | python3 -c 'import sys,json; print(json.load(sys.stdin)[0]["id"])')
./cohere-hc domain create --id local --name "Local Workspace"
./cohere-hc mount add --host "$HOST_ID" --domain local --root work --path /path/to/my-folder --rw rw

# 5. Create project, goal, and plan, then approve
./cohere-hc project create --name "my-study" --hosts "$HOST_ID"
./cohere-hc goal create --project <proj_id> --title "Run analysis"
./cohere-hc plan create --file plan.json
./cohere-hc approve ls
./cohere-hc approve plan <approval_id>
```

## Multi-Node High Availability over Tailscale Mesh (2+1 Witness or 3+ Nodes)

Passing `--bootstrap`, `--join`, or `--witness` automatically enables `--mode cluster`, uses the host's hostname as `--node-id`, and auto-detects the matching local bind IP (matching the `--join` CIDR, Tailscale `100.64.0.0/10`, or OS route table) on default ports `7420` (HTTP) and `7421` (Raft) with `--advertise-http` derived automatically.

### Generating & Distributing `tokens.json`

All coordinator nodes in a cluster must share the same `<state-dir>/tokens.json` (default `~/.local/state/cohere-hc/tokens.json`, mode `0600`):

1. **Auto-generated on first start**: Starting the initial leader **Node B1** with `cohere-hc coord serve --bootstrap ...` (or single-node `--local`) automatically creates `<state-dir>/tokens.json` (`0600`) if absent:
   ```json
   {
     "human_token": "chc_h_<48-hex-chars>",
     "agent_token": "chc_a_<48-hex-chars>",
     "cluster_secret": "chc_c_<48-hex-chars>"
   }
   ```
   *(If you prefer to pre-create it before starting B1, write the same JSON structure using e.g. `openssl rand -hex 24` for each suffix and `chmod 0600`—existing valid files are reused without overwriting.)*
2. **Copy to joining nodes (B2 / B3) before running `--join`**:
   ```bash
   for host in user@100.64.0.2 user@100.64.0.3; do
     ssh "$host" 'mkdir -p ~/.local/state/cohere-hc && chmod 700 ~/.local/state/cohere-hc'
     scp ~/.local/state/cohere-hc/tokens.json "$host:~/.local/state/cohere-hc/tokens.json"
     ssh "$host" 'chmod 600 ~/.local/state/cohere-hc/tokens.json'
   done
   ```
3. **Field mapping for clients**:
   - Human CLI / `herdr-app` Mod (`~/.config/cohere-hc/client.json`): use `"token": "<human_token>"`, `"cluster_secret": "<cluster_secret>"`, `"role": "human"` (passing `--write-client-config` on B1 writes a local copy automatically).
   - Scoped autonomous agents (`~/.config/cohere-hc/agent.json`): run `cohere-hc coord write-agent-config` (or use `"token": "<agent_token>"`, `"role": "agent"`, without `cluster_secret`).

### Minimal Default Commands (Recommended)

```bash
# Node B1 (Initial Leader — --advertise-http is required; --listen and --raft-addr derive from its IP automatically)
# Optional: pass --ssh-port 2222 if this node's sshd runs on a non-22 port (persisted in cluster after join)
cohere-hc coord serve --bootstrap --advertise-http http://100.64.0.1:7420

# Node B2 (Full Hot-Standby Voter — auto-selects local IP matching seed CIDR/route)
cohere-hc coord serve --join http://100.64.0.1:7420 --ssh-port 2222

# Node B3 (Lightweight Voting Witness — auto-enables cluster + ssh transport + local IP)
cohere-hc coord serve --witness --join http://100.64.0.1:7420
```

> Add `--transport ssh` on B1/B2 if those coordinators have no local `hc` installed (or rely on the default `--transport auto`, which automatically uses system `ssh` when local `hc` is absent). Pass `--ssh-bin /path/to/ssh` (or `COHERE_HC_SSH_BIN`) if your `ssh` binary is in a custom path, and `--ssh-port <N>` (or `COHERE_HC_SSH_PORT`, or `"ssh_port"` in `<state-dir>/coord.json`) to announce a non-22 local SSH port—it is persisted in Raft `cluster_peers` across restarts and automatically inherited by `host add` and RTT probing.

### Running as a Linux `systemd --user` Service (`cohere-hc-coord.service`)

#### Option A: Generate automatically via `scripts/install.sh`

`scripts/install.sh` builds the static binary into `~/.local/bin/cohere-hc`, syncs agent skills (unless `--no-install-skills` or `--role witness`), and writes `~/.config/systemd/user/cohere-hc-coord.service` (or `cohere-hc-witness.service` for witnesses) without overriding `coord serve`'s auto-detected hostname, cluster mode, or Tailscale bind IP:

```bash
# Single-node local coordinator
./scripts/install.sh --role local

# Cluster B1 (Initial Leader)
./scripts/install.sh --role coordinator --bootstrap --advertise-http http://100.64.0.1:7420

# Cluster B2 (Hot-Standby Voter)
./scripts/install.sh --role coordinator --join http://100.64.0.1:7420 --ssh-port 2222

# Cluster B3 (Witness — writes cohere-hc-witness.service)
./scripts/install.sh --role witness --join http://100.64.0.1:7420
```

#### Option B: Create `~/.config/systemd/user/cohere-hc-coord.service` manually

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

*(For joining voter nodes, replace `--bootstrap --advertise-http ...` with `--join http://100.64.0.1:7420` and optional `--ssh-port <N>`.)*

#### Enable, survive logout (`linger`), migrate, and manage

1. If an older foreground process or rolling-release `screen` wrapper (e.g., `SCREEN -dmS cohere-hc-... roll.py` running `~/.local/state/cohere-hc/releases/.../cohere-hc coord serve`) is active, stop that `screen` wrapper and child `cohere-hc` process first (`kill <old_pid>`) so ports `7420`/`7421` and BoltDB/SQLite locks are released. Existing `~/.local/state/cohere-hc` Raft and SQLite state (`cohere.db` and `raft/raft.db`) is reused automatically (`--bootstrap` and `--join` are safely skipped once `raft/raft.db` exists).
2. Enable and start the user service:
   ```bash
   systemctl --user daemon-reload
   systemctl --user enable --now cohere-hc-coord.service
   ```
3. Allow the user service to start on boot and stay running after SSH logout:
   ```bash
   sudo loginctl enable-linger "$USER"
   ```
4. Inspect status, follow logs, or restart after upgrading the binary:
   ```bash
   systemctl --user status cohere-hc-coord.service
   journalctl --user -u cohere-hc-coord.service -f
   systemctl --user restart cohere-hc-coord.service
   ```

### Automatic RTT-Aware Leader Selection

In cluster mode, every coordinator node periodically evaluates latency every `lt_timeout` (default **`60s`**) using a strict 3-tier target priority:
1. **`herdr-app` online**: latency from each `cohere-hc` node to the online `herdr-app` client(s) (reported automatically via `cohere-hc mod` heartbeat, or direct TCP probe if `herdr_app_probe_addr` is configured).
2. **`herdr-app` offline + active tasks**: average latency from each `cohere-hc` node to the `herdr-core` (`hc`) hosts currently running active attempts.
3. **`herdr-app` offline + no active tasks**: average latency from each `cohere-hc` node to all online `herdr-core` (`hc`) hosts.

When an eligible non-witness voter improves latency over the current Leader by at least `lt_torr` (default **`50` ms**, set `0` to disable) for **`lt_times` consecutive rounds** (default **`2`**), the Leader automatically triggers `LeadershipTransferToServer`.

- Configure via CLI flags (`--lt-torr 50 --lt-times 2 --lt-timeout 60s`) or `<state-dir>/coord.json` (`--config`):
  ```json
  {
    "lt_torr": 50,
    "lt_times": 2,
    "lt_timeout": "60s"
  }
  ```
- **Later-started node named-parameter override**: when a new node joins or restarts with explicit parameters, **only the named parameters it sets** override the existing cluster policy while unset parameters preserve the cluster's current values. You can also inspect or patch live via `cohere-hc coord cluster rtt-policy [--lt-torr N] [--lt-times N] [--lt-timeout 60s]`.

### Raft timing defaults and overrides

These defaults apply when `<state-dir>/coord.json` is absent or the relevant key is omitted. Override either key in that file or in the file selected by `coord serve --config`.

| `coord.json` key | Default | Effect |
| --- | --- | --- |
| `raft_commit_timeout` | `1s` | Sets Raft's `CommitTimeout`. A higher value reduces empty `AppendEntries` calls during idle periods and can delay when followers apply an already-committed entry. New writes still trigger replication immediately. |
| `raft_election_timeout` | `1500ms` | Sets `HeartbeatTimeout` and the base `ElectionTimeout`. `LeaderLeaseTimeout` is half that value (`750ms` by default). A witness doubles only its candidate `ElectionTimeout` (`3s` by default). A higher value reduces heartbeat traffic and increases the time to detect a failed leader. |

Use Go duration strings such as `"500ms"` or `"2s"`. Each node reads these settings at startup. For a cluster-wide change, use the same values on all voting nodes and restart them one at a time.

### Full Explicit Flags (Custom Ports / Node IDs / Multi-Instance on One Host)

```bash
# Node B1
cohere-hc coord serve --mode cluster --transport ssh --ssh-bin /usr/bin/ssh --bootstrap \
  --node-id b1 --listen 100.64.0.1:7420 --raft-addr 100.64.0.1:7421 \
  --advertise-http http://100.64.0.1:7420

# Node B2
cohere-hc coord serve --mode cluster --transport ssh \
  --node-id b2 --listen 100.64.0.2:7420 --raft-addr 100.64.0.2:7421 \
  --advertise-http http://100.64.0.2:7420 --join http://100.64.0.1:7420

# Node B3 (Witness)
cohere-hc coord serve --mode cluster --witness --transport ssh \
  --node-id b3 --listen 100.64.0.3:7420 --raft-addr 100.64.0.3:7421 \
  --advertise-http http://100.64.0.3:7420 --join http://100.64.0.1:7420
```

Register execution nodes (which only need `hc` installed and standard `sshd` reachable over Tailscale/LAN via your configured system `ssh` binary; supports non-22 SSH ports via `--ssh-port`, `user@host:port`, `ssh://user@host:port`, or auto-inherited from cluster peer `--ssh-port`):

```bash
# Always-on SSH execution node
cohere-hc host add --ssh liuk@gpu-c.tailnet.ts.net --ssh-port 2222 --slots 4 --gpu 1 --models local-llm

# Intermittent laptop / macOS node — dual-compatible routes (share the same permanent core.id):
#   Route B (Zero-sshd outbound reverse bridge, recommended for personal Macs):
#     Click "Connect Local Agent" in the Herdr Mod Hosts tab, or run:
cohere-hc worker --name macbook --ephemeral=true --schedule-mode overflow
#     Or auto-start at login via LaunchAgent / systemd user service:
./scripts/install.sh --role desktop --with-worker
#   Route A (Inbound Tailscale/OpenSSH with fast offline detection & wake):
cohere-hc host add --ssh liuk@macbook.tailnet.ts.net --name macbook --ephemeral --schedule-mode overflow

cohere-hc coord cluster status
```

**Ephemeral scheduling modes (`--schedule-mode`, switchable live in `Hosts` tab)**:
- `overflow` (default for `ephemeral` hosts): always-on `normal` nodes run tasks first; ephemeral nodes absorb overflow automatically when servers are busy or explicitly targeted.
- `normal`: participates equally with always-on servers while online.
- `manual_only`: excluded from automatic batch queue dispatch, but fully managed in `Panels` for cross-node messaging/calls and manual spawning.
- If a laptop sleeps during a cross-node `panel.call` auto-reply, the finished result is queued as `pending_reply` in Raft and auto-delivered once the laptop wakes up and reconnects.

### Cross-Node Agent Panel Control (UI & CLI)

In addition to DAG tasks, operators can click inside the `Panels` tab of the `cohere-hc` Herdr Mod (or run CLI `cohere-hc panel ...`) to spawn, inspect, message, hand off context, or call another Agent panel across the same or different `herdr-core` hosts—with automatic OSC 7501 monitoring and Raft-persisted auto-reply.

**Herdr Sidebar UI Quick Guide (`Cohere HC` Mod)**:
- **Header**: `+` spawns a new cross-node agent session; `↻` refreshes cluster & panels; inside the floating overlay on non-`Cohere HC` layouts, **`Dock`** (when the left sidebar is absent/hidden; clones read-only built-in layouts like `main` to `main-cohere` automatically) and **`Undock`** (when the left sidebar is visible) toggle docking cleanly (docked sidebars hide these buttons); `×` hides the sidebar or closes the overlay (hidden on the fixed sidebar of the dedicated `Cohere HC` layout). Re-open anytime via Command Palette → **`Cohere HC: Open / Toggle Overlay`** or switch via **`Cohere HC: Switch to Cohere Layout`**.
- **Primary Tabs**: **`Sessions`** (live cross-node agent session orchestration), **`Hosts`** (two-zone host cards with click-through telemetry & `Connect Local Agent` onboarding), **`Inbox`** (approvals, `blocked` intervention alerts synced to the macOS Dock badge, and **`Cross-Panel Calls`** — manual/non-`auto_reply` completions trigger a clickable toast jumping straight to `Inbox` and expanding the card, with **`Conclusion` | `Full Output`** toggle pills where both views feature an always-visible vertical scrollbar, mouse-wheel/trackpad scrolling, and initialize scrolled to the bottom on expand/toggle/`Inbox` entry, an optional 1-line follow-up instruction input, 1-click idle-gated **`Send to Source (<name>)` / `Insert to Focus (<name>)`** delivery, and a human-only trash delete button; `403` for `agent`), **`Tasks`** (`DAG Tasks` | `Artifacts` switcher). The **`⚙`** settings button at the right end of the tab bar is shown **only** when the active layout is **`Cohere HC`** (`cohere-hc` or a clone of it), and automatically hidden in all other layouts and overlays/panes.
- **Language Switching**: Follows your OS language automatically by default. Override it anytime via **`Cmd+Shift+P`** → **`Cohere HC: Language...`** (`Follow System` / `Simplified Chinese` / `English`, persisted in `~/.config/herdr-app/shared.json`).
- **Top Session Controls**: filter pills (**`All`**, **`Attention`**, **`Working`**, **`Done`**) and the source chip (**`Use Focused as Source`** → **`Source(Focus): "<title>" ×`**, tracking focus dynamically; or **`Source: host · name ×`** when locked via **`Set Source`**). Every dispatched `panel.call` snapshots its source at dispatch time so replies always return to the originating panel even if focus later changes. Sessions are grouped by urgency (`Needs Attention` → `Done` → `Working` → `Idle` → `Shell` → `Finished`).
- **Per-Row Expanded Actions** (click any row to expand; one row open at a time):
  - **`Call`** (primary button): dispatch a sub-task to the panel (`Auto-reply` defaults on whenever a non-self source is active; clean conclusions are extracted automatically to avoid polluting caller context) with optional **`Send if idle`**, then click **`Dispatch Call`**—the Raft Leader watches OSC 7501 status (`blocked` alerts in `Inbox`, completion auto-relays the clean conclusion or a result file back to the dispatch-time source panel even if `herdr-app` closes, focus shifts, or the Leader fails over).
  - **`Focus`** (plus quick **`↗`** icon on each row): focus an open pane (`pane.focus`) or peek a background terminal (`terminal.peek`).
  - **`Preview`**: read the latest 60 lines from any local or remote panel inline via the coordinator (vertical scrollbar always visible; auto-scrolls to the latest bottom output).
  - **`Send`**: send text to the panel (with optional **`Send if idle`**).
  - Secondary row: **`Set Source`** / **`★ Source`**, **`Handoff`** (shown on non-source panels once a source panel is selected; excerpts the source panel's latest 60 lines + optional note), **`Rename`** (live panels), **`Interrupt`** (`hc interrupt`), **`Kill`** (`hc kill`).
- **Typical 3-step workflow**: click **`Use Focused as Source`** (or **`Set Source`** on Panel A) → expand Panel B and click **`Call`** → enter the sub-task with **`Auto-reply`** checked and click **`Dispatch Call`**.

```bash
# List live agent panels across all online herdr-core nodes
cohere-hc panel ls

# Spawn an interactive agent panel on a remote node (optional --space surfaces it in herdr-app)
cohere-hc panel spawn --host "$CORE_B" --name trainer --cwd /srv/exp -- claude

# Read recent output, rename a live panel, send a message (only when idle), or hand off context between panels
cohere-hc panel read --host "$CORE_B" --terminal t1 --lines 80
cohere-hc panel rename --host "$CORE_B" --terminal t1 --name "gpu-benchmark"
cohere-hc panel send --host "$CORE_B" --terminal t1 --if idle --text "Check GPU memory"
cohere-hc panel handoff --from-host "$CORE_A" --from t1 --to-host "$CORE_B" --to t1 --note "Profile this bottleneck"

# Call another agent panel (pull-first by default: --auto-reply=false keeps caller stdin clean)
# (--from-host and --from auto-detect from $COHERE_HOST_ID / local hc and $HC_TERMINAL_ID)
cohere-hc panel call --to-host "$CORE_B" --to t1 \
  --result-file auto --wait --timeout 60s --prompt "Run benchmark suite and summarize p99 latency"
cohere-hc panel status <call_id>
cohere-hc panel wait --children any --timeout 60s
cohere-hc panel reply <call_id> --text "Summary ready"
cohere-hc panel calls
```

### Teaching Agents in `herdr-app` & `herdr-core` to Coordinate Sub-Agents Autonomously

`cohere-hc` embeds an agent skill manual (`cohere-hc --skill`) and ready-made `herdr-core` templates (`cohere-lead`, `cohere-worker`) so existing coding agents (**Claude Code**, **Codex**, **Grok Build CLI**, **GitHub Copilot CLI**, **Gemini CLI**, **Antigravity CLI**, **Pi**, **OpenCode**, **Cursor**, `.agents`, and any custom CLI) can automatically discover and run **2×2 in-node / cross-node × Panel / NoPanel** orchestration safely:

```bash
# 1. Print the built-in agent skill manual (like `hc --skill` and `herdr-app --skill`)
cohere-hc --skill

# 2. Install SKILL.md locally across all 10 agent ecosystems
#    (Claude / Codex / Grok / Copilot / Gemini CLI / Antigravity / Pi / OpenCode / Cursor / .agents),
#    plus herdr-core templates and herdr-app AGENTS.local.md
#    (note: `./scripts/install.sh --role desktop`, `local`, `worker`, and `coordinator` run this automatically)
cohere-hc skill install --target all

# 3. Push SKILL.md + templates + scoped agent.json (0600) to all online remote nodes in one shot
cohere-hc skill install --host all --target all

# 4. Optional: generate a scoped role="agent" client config manually
#    (coord serve already auto-maintains ~/.config/cohere-hc/agent.json on non-witness coordinators,
#    and the CLI automatically falls back to agent.json when client.json is absent;
#    permits panel spawn/exec/read/send/handoff/call, forbids --force bypass and killing non-cohere shells,
#    and strictly preserves 403 agent_role_forbidden on human approval gates!)
cohere-hc coord write-agent-config --actor agent-gpu --dest ~/.config/cohere-hc/agent.json
```

**2×2 In-Node / Cross-Node × Panel / NoPanel Quick Reference**:
- **Omit `--host` / `--to-host` (or pass `self`)** to target the caller agent's own node automatically via local `hc` / `$COHERE_HOST_ID`; pass a **host name** (e.g. `gpu.pve`), **`core.id` prefix** (`>= 6` chars), or full `core.id` to target another node.
- **Panel mode** (interactive terminal, optional `--space <id>`): `cohere-hc panel spawn` or `cohere-hc panel call --to <addr> --result-file auto --wait`.
- **NoPanel mode** (headless background or one-shot RPC, works even outside `hc` when `$HC_TERMINAL_ID` is empty):
  ```bash
  # Headless sub-agent with automatic cleanup and bounded check-in wait (--auto-reply defaults to false)
  cohere-hc panel call --to-host gpu.pve --no-panel --auto-clean --result-file auto --wait --prompt "Summarize failing tests" -- claude

  # Headless one-shot command on this node or any remote node (including zero-sshd reverse_hc laptops)
  cohere-hc panel exec --host gpu.pve --raw -- pytest -q tests/smoke.py
  ```

### Self-Contained Sub-Agent Orchestration Protocol & `herdr-core` Decoupling

1. **Universal topology & NAT/segment traversal**: All cross-panel calls (`panel.call` / `status` / `wait` / `reply`) route through the `cohere-hc` coordinator cluster rather than requiring direct peer-to-peer SSH or `hc machine` pairing between execution hosts. This works identically across NAT-ed macOS laptops (`reverse_hc` `cohere-hc worker`) and isolated compute segments where nodes B and C cannot SSH into each other.
2. **Pull-first CLI/Skill safety vs idle-gated `<cohere-reply>` delivery**:
   - Autonomous Agent CLI calls default to `--auto-reply=false` (pull-first) so sub-agent replies never inject into the caller's stdin mid-turn; callers inspect `cohere-hc panel status <call_id>` (`should_wait` / `recommended_action`) and wait without `sleep` polling via `cohere-hc panel wait <call_id>` or `cohere-hc panel wait --children any|all --timeout 60s` (bounded check-in timeout exits `0` with `should_wait: true`).
   - UI `Auto-reply` and `Inbox` 1-click delivery inject a `<cohere-reply> ... </cohere-reply>` reference envelope gated on `--if idle` (queuing as `pending_reply` while the source panel is busy or asleep).
3. **Dual-channel result capture (Explicit `panel reply` + OSC 7501 `done` delta fallback & clean conclusion extraction)**:
   - Sub-agents with `cohere-hc` + `SKILL.md` receive `$COHERE_CALL_ID` and can push clean results via `cohere-hc panel reply --text/--file` (or `--blocked`).
   - Even without `cohere-hc` or `SKILL.md` on the target node, the coordinator records a pre-dispatch baseline, detects OSC 7501 `done` / exit, extracts only the UTF-8 rune-safe terminal delta, and strips leading tool/shell logs (Pi `Took X.Xs`, Codex `Ran N commands`, Claude `⎿` traces) to separate **`Conclusion`** from **`Full Output`**.
4. **Loose coupling with `herdr-core` (`hc`)**:
   - `cohere-hc` relies only on `hc`'s single-node terminal lifecycle & I/O CLI primitives (`server status`, `ls`, `run`, `screen`, `send`, `interrupt`, `kill`, `events` / OSC 7501), not on `hc`'s internal multi-agent tree. If `herdr-core` evolves its internal multi-agent mechanism while keeping basic terminal CLI compatibility, `cohere-hc` remains fully compatible.

#### Which Nodes Need `cohere-hc`, `SKILL.md`, `tokens.json`, and `client.json`?

`cohere-hc` is a single binary serving both coordinator server and client roles. `cohere-hc coord serve` itself **never reads `client.json`** (it only reads `~/.local/state/cohere-hc/tokens.json`), while any node that initiates scheduling (UI or autonomous agent Skill) needs `cohere-hc` installed as a **CLI client** even if it does not run `coord serve`:

| Node Role | `cohere-hc` Binary & Background Service | `hc` (`herdr-core`) | Agent `SKILL.md` | `tokens.json` | `client.json` / `agent.json` & `actor_name` |
| --- | --- | --- | --- | --- | --- |
| Desktop control machine (`herdr-app` / operator CLI) | **Required** (client mode for Mod/CLI; optional `cohere-hc worker` for local agents; no `coord serve`) | Required for local sessions | **Installed** (`./scripts/install.sh --role desktop` syncs `--target all`) | Not needed | `client.json` **Required** (`role: "human"`, `human_token` + `cluster_secret`, `actor_name: "mac-operator"`) |
| Autonomous-agent `herdr-core` node (agents initiate scheduling via Skill) | **Required** (CLI client mode only — no `coord serve` service needed) | **Required** | **Required** | Not needed | `agent.json` or `client.json` **Required** (`role: "agent"`, `agent_token` only, `actor_name: "agent-<host-name>"`; omit `cluster_secret`; CLI auto-falls back to `agent.json` when `client.json` is absent) |
| Passive SSH-scheduled `herdr-core` node (only receives tasks/calls, never schedules others) | **Not required** (required only for zero-`sshd` `reverse_hc` `cohere-hc worker`; optional if sub-agents want `cohere-hc panel reply`) | **Required** | **Optional** (recommended if `cohere-hc` is installed; otherwise OSC `done` + delta fallback works automatically) | Not needed | Not needed (or `agent.json` if `cohere-hc panel reply` is used) |
| Coordinator node (Leader / Hot-Standby Voter) | **Required** (runs `cohere-hc coord serve` via `systemd --user`) | Optional (`--transport ssh` / `auto` supports zero-`hc`) | Synced by default if also running local agents | **Required** (shared across cluster) | `agent.json` auto-maintained; `client.json` optional (for local admin CLI via `--write-client-config`, `actor_name: "coord-<node-id>"`) |
| Pure Witness node (`--role witness`) | **Required** (runs `cohere-hc coord serve --witness`) | **Not needed** | **Not needed** | **Required** (shared across cluster) | **Not needed** |

**Minimal client-only setup for autonomous-agent nodes (no `coord serve` service needed)**:
1. Build or copy the single static binary `~/.local/bin/cohere-hc` (`CGO_ENABLED=0 go build -o ~/.local/bin/cohere-hc ./cmd/cohere-hc`, zero C dependencies).
2. From a coordinator holding `tokens.json`, push all 10 `SKILL.md` targets, `herdr-core` templates, and mode-`0600` `~/.config/cohere-hc/agent.json` in one command:
   ```bash
   cohere-hc skill install --host <node-or-all> --target all
   ```

> **Why `agent-<host-name>`?** `actor_name` is sent via `X-Cohere-Actor` and recorded as `cohere.created_by` on spawned panels (`t5 · by agent-gpu`), in `panel_calls.created_by`, and in SQLite audit events. Matching each node's custom host name makes cross-node provenance immediately readable without affecting routing (`core.id`) or auth (`token`).

Configure desktop/CLI clients (`~/.config/cohere-hc/client.json`, mode `0600`) with all coordinator endpoints for automatic Leader discovery & failover:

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

Example scoped config for an autonomous-agent `herdr-core` node (`~/.config/cohere-hc/client.json`, mode `0600`, using `agent_token` and omitting `cluster_secret`):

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

### Emergency Isolated Recovery (Stranded Single Node)

If a cluster permanently loses quorum and you intentionally want one surviving node to continue solo:

```bash
# Stop the coordinator service on that node first, then recover:
cohere-hc coord recover-single --state-dir ~/.local/state/cohere-hc --node-id b2 --raft-addr 100.64.0.2:7421
```

## Verification & Manual Review

- Automated Go race tests (including 3-node/witness Raft failover & SSH direct transport): `go test -race -count=1 ./...`
- Herdr Mod unit tests: `node --test herdr/mods/cohere-hc/test/mod.test.mjs`
- Live `hc` capability check: `./scripts/verify_hc.sh`
- Live local E2E flow: `./scripts/e2e_local.sh`
- Full human acceptance & review handbook: [docs/MANUAL_TEST_GUIDE.md](docs/MANUAL_TEST_GUIDE.md)

## Online Backup & Recovery

`cohere-hc` stores all state, approvals, artifact versions, transfers, and event logs in a local SQLite WAL database (`~/.local/state/cohere-hc/cohere.db`, strictly refusing NFS/SMB/SSHFS).

```bash
# Online consistent backup while coordinator is running:
cohere-hc coord backup --dest /backups/cohere-$(date +%F).db
```

## Security Boundary Disclosure

`cohere-hc` enforces host/model admission policies, mount anti-escape checks, role separation (`human` vs `agent` tokens), Raft quorum fencing, and explicit manifest approval for coordinator-managed cross-domain transfers. **It does not provide OS sandboxing or network egress blocking** for running agents; filesystem permissions, model endpoints, and agent network access remain the operator's responsibility.

## License

This project is licensed under the GNU Affero General Public License, version 3 (`AGPL-3.0-only`). [Full license text](LICENSE)
