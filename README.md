# Cohere HC (`cohere-hc`)

`cohere-hc` is a standalone, single-binary Go task coordinator and native Herdr JS Mod built directly on top of **`herdr-core` (`hc`)** and **`herdr-app`**.

It orchestrates multi-node research pipelines and coding agents (Claude Code, Codex, Gemini CLI, or arbitrary commands) across ordinary non-Git folders and shared storage domains—without requiring custom daemons on execution nodes.

## Key Capabilities

- **Zero-Daemon Execution Nodes**: Execution nodes only need `hc` reachable via `hc machine` (SSH / Tailscale / `--via`). All node calls sit behind `internal/transport.NodeTransport` so V2 can add reverse-relay / E2EE transports without touching core orchestration.
- **Storage Domain Safety & Anti-Escape**: Logical URIs (`domain/root:relative/path`) are verified per host against non-empty mountpoints, optional sentinel SHA-256 files, and `EvalSymlinks` containment—never auto-creating empty mountpoints.
- **Same-Domain Zero Copy & Cross-Domain Two-Way Approval**: Nodes sharing a verified `StorageDomain` read/write in place (`0` transfer bytes). One-time busy exceptions on non-whitelist nodes compete atomically via SQLite CAS (`dispatch_version`), and cross-domain file staging requires explicit human manifest approval (`transfer_in` and independent `transfer_out`), chunked resumable transfer (`> 8 MiB` safe), SHA-256 verification, atomic rename, and automatic staging TTL cleanup.
- **Ramulus Reliability Primitives**: Permanent `hc core.id` host identity, `unknown` safety lock on uncertain side effects (blocking writes and downstream progression), client `command_id` idempotent receipts, reference-first `ContextBundle` (`context.json` + `BRIEF.md`), and human/agent role separation.
- **Native Herdr Experience**: Thin native JS Mod (`herdr/mods/cohere-hc/`) and standalone layout (`herdr/layouts/cohere-hc.json`) with label-verified terminal navigation (`pane.focus` / `terminal.peek` / `terminal.keep`) and offline write lockout.

## Quick Start (Local Non-Git Folder)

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

## Multi-Node Deployment

1. **Coordinator Host B (always-online)**: Run `./scripts/install.sh --role coordinator --listen <tailscale-ip>:7420`, add execution nodes via `hc machine add node-c ...`, and run `cohere-hc host sync`.
2. **Execution Node C**: Install `hc` only. No `cohere-hc` daemon or install script is required.
3. **Desktop A (macOS / Linux · offline-tolerant)**: Run `./scripts/install.sh --role desktop`, configure `~/.config/cohere-hc/client.json` (`0600`) pointing at Coordinator B, and switch Herdr layout via `layout.switch { name: "cohere-hc" }`.

## Verification & Manual Review

- Automated Go race tests: `go test -race ./...`
- Herdr Mod unit tests: `node --test herdr/mods/cohere-hc/test/mod.test.mjs`
- Live `hc` capability check: `./scripts/verify_hc.sh`
- Live local E2E flow: `./scripts/e2e_local.sh`
- Full human acceptance & review handbook: [docs/MANUAL_TEST_GUIDE.md](docs/MANUAL_TEST_GUIDE.md)

## Online Backup & Recovery

`cohere-hc` stores all state, approvals, artifact versions, transfers, and event logs in a local SQLite WAL database (`~/.local/state/cohere-hc/cohere.db`, strictly refusing NFS/SMB/SSHFS).

```bash
# Online consistent backup while coordinator is running:
cohere-hc coord backup --dest /backups/cohere-$(date +%F).db

# Restore (stop coordinator first, replace cohere.db, then start coordinator):
# On startup, coordinator reconciles live/finished hc terminals via `hc ls --all`.
```

## Security Boundary Disclosure (V1)

V1 enforces host/model admission policies, mount anti-escape checks, role separation (`human` vs `agent` tokens), and explicit manifest approval for coordinator-managed cross-domain transfers. **V1 does not provide OS sandboxing or network egress blocking** for running agents; filesystem permissions, model endpoints, and agent network access remain the operator's responsibility.
