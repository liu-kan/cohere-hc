# Cohere HC (`cohere-hc`)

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
- **Native Herdr Experience**: Thin native JS Mod (`herdr/mods/cohere-hc/`) and layout (`herdr/layouts/cohere-hc.json`) with label-verified terminal navigation (`pane.focus` / `terminal.peek` / `terminal.keep`), cluster status badges, and offline / no-quorum write lockout.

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

All coordinator nodes share the same `tokens.json` (`0600`). Passing `--bootstrap`, `--join`, or `--witness` automatically enables `--mode cluster`, uses the host's hostname as `--node-id`, and auto-detects the matching local bind IP (matching the `--join` CIDR, Tailscale `100.64.0.0/10`, or OS route table) on default ports `7420` (HTTP) and `7421` (Raft) with `--advertise-http` derived automatically.

### Minimal Default Commands (Recommended)

```bash
# Node B1 (Initial Leader — --advertise-http is required; --listen and --raft-addr derive from its IP automatically)
cohere-hc coord serve --bootstrap --advertise-http http://100.64.0.1:7420

# Node B2 (Full Hot-Standby Voter — auto-selects local IP matching seed CIDR/route)
cohere-hc coord serve --join http://100.64.0.1:7420

# Node B3 (Lightweight Voting Witness — auto-enables cluster + ssh transport + local IP)
cohere-hc coord serve --witness --join http://100.64.0.1:7420
```

> Add `--transport ssh` on B1/B2 if those coordinators have no local `hc` installed (or rely on the default `--transport auto`, which automatically uses system `ssh` when local `hc` is absent). Pass `--ssh-bin /path/to/ssh` (or `COHERE_HC_SSH_BIN`) if your `ssh` binary is in a custom path.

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

Register execution nodes (which only need `hc` installed and standard `sshd` reachable over Tailscale/LAN via your configured system `ssh` binary):

```bash
cohere-hc host add --ssh liuk@gpu-c.tailnet.ts.net --slots 4 --gpu 1 --models local-llm
cohere-hc coord cluster status
```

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
