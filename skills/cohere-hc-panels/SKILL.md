---
name: cohere-hc-panels
description: Spawn, query, message, hand off context to, and coordinate sub-agent panels on the same node or across different herdr-core nodes via cohere-hc, hc, and herdr-app. Use whenever an agent inside herdr-app or herdr-core needs to launch a helper agent, inspect another panel's progress/output, delegate work across machines, or receive automatic replies when a remote sub-agent finishes.
---

# cohere-hc: Multi-Node Agent Panel Coordination Manual

You are running inside a persistent `herdr-core` (`hc`) terminal (address `$HC_TERMINAL_ID`, host `$COHERE_HOST_ID`).
Use `cohere-hc` + `hc` to spawn, inspect, message, hand off context to, and coordinate sub-agent panels on **this node or any other `herdr-core` node** managed by the `cohere-hc` cluster—even when nodes do not have direct SSH between each other and even if the operator closes `herdr-app`.

## 1. Choose the Right Tool (Decision Tree)

| Situation | Use | Why |
| :--- | :--- | :--- |
| Cross-node sub-agent on another `herdr-core` host (no direct `hc machine` link, or you want Raft auto-reply + `herdr-app` sidebar tracking) | **`cohere-hc panel ...`** | Routed through the active Raft Leader over SSH/`hc connect`; persists auto-reply calls across failover and desktop offline periods. |
| Same-node quick helper when `cohere-hc` coordinator is not running | **`hc run --bg` / `hc send` / `hc wait --children`** | Zero coordinator dependency; read `hc --skill` for details. |
| Change what the human operator sees in the desktop window (only when asked) | **`herdr-app do ...`** or **`--space <id>`** on `panel spawn` | `hc` / `cohere-hc` run terminals; `herdr-app` drives spaces/tabs/panes (read `herdr-app --skill`). |
| Multi-task DAG with restricted storage domains or human sign-off gates | **`cohere-hc plan create`** | Enforces mount anti-escape, zero-copy shared domains, and explicit transfer approvals. |

## 2. Inspect Before Acting

Always inspect online hosts and existing panels before spawning duplicates:

```sh
cohere-hc host ls              # online herdr-core nodes (permanent core.id, slots, GPU, tools)
cohere-hc panel ls             # all live panels across all online nodes + tracked panel_calls
cohere-hc panel ls --host <id> # panels on one specific host
```

Each panel entry includes `host_id`, `host_name`, `address` (e.g. `t3`), `name`, `state` (`live`/`finished`), `osc_state` (`idle`/`working`/`done`/`blocked`/`error`), `osc_message`, `turn`, and `cwd`.

## 3. Spawn a Sub-Agent Panel (Same Node or Remote Node)

- **Always launch agents interactively** (`claude`, `codex --no-daemon`, `gemini`, `pi`, or a `herdr-core` template)—NEVER use one-shot print flags like `claude -p` or `pi -p`. Sub-agents must stay watchable, steerable, and inspectable by the human operator.
- **Codex rule**: always pass `--no-daemon` (`codex --no-daemon`).
- Give every sub-agent a clear `--name`, explicit `--cwd`, and a tightly scoped `--prompt`.
- Only pass `--space <space_id>` if the operator asked to see the new panel in `herdr-app`; otherwise keep helpers in the background.

```sh
# Spawn an interactive Claude sub-agent on another node (e.g., GPU node)
cohere-hc panel spawn \
  --host "$TARGET_HOST_ID" \
  --name gpu-bench \
  --cwd /srv/exp \
  --prompt "Run benchmark A only. Write summary to /srv/exp/summary.md. Do not spawn more agents." \
  -- claude

# Spawn a Codex sub-agent (must include --no-daemon)
cohere-hc panel spawn \
  --host "$TARGET_HOST_ID" \
  --name fix-tests \
  --cwd /srv/repo \
  --prompt "Fix failing unit test in pkg/foo_test.go only." \
  -- codex --no-daemon
```

Every panel spawned via `cohere-hc` automatically receives `COHERE_HOST_ID`, `COHERE_HOST_NAME`, and label `cohere.panel=1`, and appears live in the `herdr-app` Cohere HC sidebar (`Panels` tab).

## 4. Query Status & Read Output

```sh
# Check status across nodes (do NOT guess status from screen text; use osc_state)
cohere-hc panel ls --host "$TARGET_HOST_ID"

# Read screen + scrollback history from any local or remote panel
cohere-hc panel read --host "$TARGET_HOST_ID" --terminal "$TARGET_ADDR" --lines 80
```

## 5. Message or Hand Off Context to Another Panel

```sh
# Send a follow-up instruction (prefer --if idle so you don't interrupt an active turn)
cohere-hc panel send \
  --host "$TARGET_HOST_ID" \
  --terminal "$TARGET_ADDR" \
  --if idle \
  --text "Focus on the p99 latency regression in batch_loader.py"

# Hand off recent screen context from your current panel to another panel
# (--from-host and --from auto-detect from $COHERE_HOST_ID / local hc and $HC_TERMINAL_ID!)
cohere-hc panel handoff \
  --to-host "$TARGET_HOST_ID" \
  --to "$TARGET_ADDR" \
  --note "Please reproduce and profile this failure on GPU" \
  --lines 60
```

## 6. Call a Sub-Agent Panel & Receive Automatic Reply (`panel call` + `panel wait`)

`cohere-hc panel call` is the primary primitive for delegating work to another panel (existing OR freshly spawned) with **Raft-persisted automatic reply**:

```sh
# Option A: Call an existing idle sub-agent panel on another node
cohere-hc panel call \
  --to-host "$TARGET_HOST_ID" \
  --to "$TARGET_ADDR" \
  --auto-reply=true \
  --result-file /srv/exp/summary.md \
  --prompt "Run suite B, write findings to /srv/exp/summary.md, and stop when done."

# Option B: Spawn a fresh helper panel AND track auto-reply in one atomic call
cohere-hc panel call \
  --to-host "$TARGET_HOST_ID" \
  --spawn-argv '["claude"]' \
  --name reviewer-b \
  --cwd /srv/repo \
  --auto-reply=true \
  --prompt "Review internal/api/panels.go for race conditions. Read-only; no sub-agents."
```

How auto-reply works:
1. `--from-host` and `--from` are auto-filled from `$COHERE_HOST_ID` (or local `hc`) and `$HC_TERMINAL_ID`.
2. The `cohere-hc` Raft Leader watches the target's OSC 7501 status and turn counter.
3. When the target finishes (`done`, `idle` on a newer turn, or clean exit `0`), the Leader automatically reads `--result-file` (if set) or the target's terminal output and injects `[cohere-call id=<id> from=<host>/<term>]\n<summary>` directly into your terminal!
4. Keep doing useful work, or wait cleanly without shell `sleep`:

```sh
# Wait synchronously for a specific call without polling sleep loops
cohere-hc panel wait "$CALL_ID" --timeout 180s

# Inspect all active/recent calls
cohere-hc panel calls
```

## 7. Safety Rules & Guardrails (Strictly Enforced)

1. **Never bypass `blocked` prompts**: If `panel ls` or `panel wait` reports `status: "blocked"`, the target sub-agent is waiting for a human permission decision or question.
   - Agents are **forbidden** from using `--force` (`HTTP 403 agent_force_forbidden`).
   - Run `cohere-hc panel read` to see what it is asking, and report it to your human user (the operator also sees a high-priority `Panel Call Blocked` card in `herdr-app` Inbox with 1-click jump).
2. **Never approve human gates**: With an agent token (`role: "agent"`), `plan.approve`, `transfer.approve`, `busy_exception.approve`, and `artifact.review` are strictly blocked (`403 agent_role_forbidden`).
3. **Never exfiltrate restricted data**: Do not copy restricted file contents into prompts sent to hosts outside the project's allowed host list.
4. **Only clean up sub-agents you spawned**:
   ```sh
   cohere-hc panel interrupt --host "$TARGET_HOST_ID" --terminal "$TARGET_ADDR"
   cohere-hc panel kill --host "$TARGET_HOST_ID" --terminal "$TARGET_ADDR"
   ```
   Agents can only interrupt/kill `cohere.panel=1` terminals (never arbitrary user shells).
5. **Prevent runaway recursion**: Instruct child sub-agents `"Do not spawn additional sub-agents unless explicitly requested."`

## 8. Same-Node Fallback (Direct `hc` Commands)

If you only need a fast helper on the **same** `herdr-core` host and do not need cross-node routing or `herdr-app` Cohere HC tracking:

```sh
hc run --bg --name helper --cwd /path/to/repo claude "Inspect x.rs only. Report with hc send $HC_TERMINAL_ID when done or stuck."
hc wait --children any
hc read --lines 80 helper
hc kill helper && hc rm helper
```
