---
name: cohere-hc-panels
description: Spawn, execute, query, message, hand off context to, and coordinate sub-agents on the same node (in-node) or across different herdr-core nodes (cross-node) in both Panel (interactive/visible) and NoPanel (headless background or one-shot exec) modes via cohere-hc, hc, and herdr-app. Use whenever an existing coding agent needs to delegate work, inspect another panel's output, run remote commands, or receive replies across machines.
---

# cohere-hc: In-Node & Cross-Node Agent Orchestration (Panel & NoPanel)

Use `cohere-hc` + `hc` to orchestrate helper agents and headless commands across the **2×2 matrix** of **in-node / cross-node** × **Panel / NoPanel**—even when nodes lack direct SSH between each other, even when a laptop sits behind NAT (`reverse_hc`), and even if `herdr-app` is closed.

## 1. Choose the Right Mode (2×2 Decision Tree)

| Scope | **Panel** (interactive terminal; optional window pane) | **NoPanel** (headless background / one-shot RPC) |
| :--- | :--- | :--- |
| **In-Node** (omit `--host`/`--to-host` or pass `self`) | `cohere-hc panel spawn --space <id> ...` or `panel call --to <addr> --auto-reply=true` (or `hc run --bg` when no coordinator runs) | `cohere-hc panel call --no-panel --auto-clean --wait --spawn-argv '["claude"]' --prompt "..."` or `cohere-hc panel exec [--raw] -- <argv...>` |
| **Cross-Node** (pass `--host <name\|core.id>`) | `cohere-hc panel spawn --host "$HOST" ...` or `panel call --to-host "$HOST" --to <addr> --auto-reply=true` | `cohere-hc panel call --to-host "$HOST" --no-panel --auto-clean --wait --spawn-argv '["claude"]' --prompt "..."` or `cohere-hc panel exec --host "$HOST" [--raw] -- <argv...>` |

Also use:
- **`herdr-app do ...`** only when asked to change what the human sees in the desktop window (read `herdr-app --skill`).
- **`cohere-hc plan create`** for multi-task DAGs with restricted storage domains or explicit human approval gates.

## 2. Config Auto-Discovery & Inspect Before Acting

`cohere-hc` automatically resolves `COHERE_HC_CLIENT_CONFIG`, then `COHERE_HC_CONFIG`, then `~/.config/cohere-hc/client.json`, falling back cleanly to `~/.config/cohere-hc/agent.json` (`role: "agent"`).

Always inspect online hosts and existing panels before spawning duplicates:

```sh
cohere-hc host ls                  # online herdr-core nodes (name, permanent core.id, slots, GPU, tools)
cohere-hc panel ls                 # all live panels across all online nodes + tracked panel_calls
cohere-hc panel ls --host gpu.pve  # accepts host name, core.id prefix (>=6 chars), full core.id, or self
```

Each panel entry includes `host_id`, `host_name`, `address` (e.g. `t3`), `name`, `state` (`live`/`finished`), `osc_state` (`idle`/`working`/`done`/`blocked`/`error`), `osc_message`, `turn`, and `cwd`.

## 3. Panel Mode: Spawn & Manage Interactive Sub-Agents

- **Always launch agents interactively**—never one-shot print flags like `claude -p`, `grok -p`, `copilot -p`, or `pi -p`.
- **Supported Agent CLIs (not limited to)**:
  - `claude` (Claude Code)
  - `codex --no-daemon` (OpenAI Codex CLI; always include `--no-daemon`)
  - `grok` (xAI Grok Build CLI)
  - `copilot` (GitHub Copilot CLI; `cohere-hc` automatically passes `-i <prompt>` when `--prompt` is set)
  - `gemini` (Gemini CLI; `-i <prompt>` added automatically when `--prompt` is set)
  - `opencode` (OpenCode; `--prompt <prompt>` added automatically when `--prompt` is set)
  - `aider` (`--message <prompt>` added automatically when `--prompt` is set)
  - `pi`, `agy` (Antigravity CLI), `cursor-agent`, `amp`, or **any custom agent CLI** (`-- <custom-cli ...>`)
- Give every sub-agent a clear `--name`, explicit `--cwd`, and a tightly scoped `--prompt`.
- Only pass `--space <space_id>` when the operator wants the panel shown in `herdr-app`; omit `--space` or pass `--no-panel` to keep helpers strictly headless.

```sh
# In-node interactive sub-agent (omitting --host targets this node via local hc / $COHERE_HOST_ID)
cohere-hc panel spawn \
  --name local-reviewer \
  --cwd /path/to/repo \
  --prompt "Review pkg/foo.go only. Do not spawn more agents." \
  -- claude

# Cross-node interactive sub-agent (accepts host name or core.id)
cohere-hc panel spawn \
  --host gpu.pve \
  --name gpu-bench \
  --cwd /srv/exp \
  --prompt "Run benchmark A only. Write summary to /srv/exp/summary.md. Do not spawn more agents." \
  -- claude
```

Every spawned panel receives `COHERE_HOST_ID`, `COHERE_HOST_NAME`, and label `cohere.panel=1`.

## 4. NoPanel Mode: Headless Sub-Agents & One-Shot `panel exec`

Use **NoPanel** mode when you want zero UI clutter, when you are calling from outside `hc` (`$HC_TERMINAL_ID` is empty), or when you want a synchronous RPC return value:

```sh
# A. Headless background sub-agent with automatic cleanup after reply capture (synchronous --wait)
#    (--wait defaults --auto-reply=false so it returns final JSON to stdout cleanly for Panel & NoPanel callers)
cohere-hc panel call \
  --to-host gpu.pve \
  --no-panel \
  --auto-clean \
  --wait \
  --timeout 180s \
  --spawn-argv '["claude"]' \
  --name temp-check \
  --cwd /srv/repo \
  --prompt "Check test failures in internal/api and summarize. Do not spawn more agents."

# B. Headless one-shot command on this node or any remote node (including zero-sshd reverse_hc laptops)
cohere-hc panel exec --host gpu.pve --cwd /srv/repo --raw -- pytest -q tests/smoke.py
cohere-hc panel exec --host self --timeout 60s -- uname -a
```

`--no-panel` sets label `cohere.nopanel=1` and never attaches `herdr.space` / `herdr.tab`. `--auto-clean` is allowed **only** on newly spawned temporary panels (`--spawn-argv`) and terminates the terminal after capturing the reply (or `--result-file`).

## 5. Query Status, Read Output, Message & Hand Off Context

```sh
# Check status via osc_state (do not guess from screen text)
cohere-hc panel ls --host gpu.pve

# Read screen + scrollback history from any local or remote panel
cohere-hc panel read --host gpu.pve --terminal "$TARGET_ADDR" --lines 80

# Send a follow-up instruction (prefer --if idle so you don't interrupt an active turn)
cohere-hc panel send --host gpu.pve --terminal "$TARGET_ADDR" --if idle --text "Focus on p99 latency"

# Hand off recent screen context from your current panel to another panel
# (--from-host and --from auto-detect from $COHERE_HOST_ID / local hc and $HC_TERMINAL_ID)
cohere-hc panel handoff \
  --to-host gpu.pve \
  --to "$TARGET_ADDR" \
  --note "Please reproduce and profile this failure on GPU" \
  --lines 60
```

## 6. Async `panel call` with Raft-Backed Auto-Reply (Panel Callers)

When you are running inside an `hc` panel (`$HC_TERMINAL_ID` is set) and want to keep working while a sub-agent runs:

```sh
# Existing panel (async auto-reply back into your terminal)
cohere-hc panel call \
  --to-host gpu.pve \
  --to "$TARGET_ADDR" \
  --auto-reply=true \
  --result-file /srv/exp/summary.md \
  --prompt "Run suite B, write findings to /srv/exp/summary.md, and stop when done."

# Fresh sub-agent (async auto-reply back into your terminal)
cohere-hc panel call \
  --to-host gpu.pve \
  --spawn-argv '["claude"]' \
  --name reviewer-b \
  --cwd /srv/repo \
  --auto-reply=true \
  --prompt "Review internal/api/panels.go for race conditions. Read-only; no sub-agents."

# Wait synchronously without shell sleep loops, or list all calls
cohere-hc panel wait "$CALL_ID" --timeout 180s
cohere-hc panel calls
```

When the target finishes (`done`, `idle` on a newer turn, or clean exit `0`), the Raft Leader captures `--result-file` (if set) or the terminal output and injects `[cohere-call id=<id> from=<host>/<term>]\n<summary>` back into your panel—queuing as `pending_reply` automatically if your host temporarily sleeps.

## 7. Safety Rules & Guardrails (Strictly Enforced)

1. **Never bypass `blocked` prompts**: If `panel ls` or `panel wait` reports `status: "blocked"`, the target sub-agent is waiting for a human permission decision or question.
   - Agents are **forbidden** from using `--force` (`HTTP 403 agent_force_forbidden`).
   - Run `cohere-hc panel read` to see what it is asking, and report it to your human user.
2. **Never approve human gates**: With an agent token (`role: "agent"`), `plan.approve`, `transfer.approve`, `busy_exception.approve`, and `artifact.review` are strictly blocked (`403 agent_role_forbidden`).
3. **Never exfiltrate restricted data**: Do not copy restricted file contents into prompts sent to hosts outside the project's allowed host list.
4. **Only clean up sub-agents you spawned**:
   ```sh
   cohere-hc panel interrupt --host gpu.pve --terminal "$TARGET_ADDR"
   cohere-hc panel kill --host gpu.pve --terminal "$TARGET_ADDR"
   ```
   Agents can only interrupt/kill/rename `cohere.panel=1` terminals (never arbitrary user shells).
5. **Prevent runaway recursion**: Instruct child sub-agents `"Do not spawn additional sub-agents unless explicitly requested."`

## 8. Same-Node Fallback (Direct `hc` Commands)

If no `cohere-hc` coordinator is running and you only need a fast helper on the **same** `herdr-core` host:

```sh
hc run --bg --name helper --cwd /path/to/repo claude "Inspect x.rs only. Report with hc send $HC_TERMINAL_ID when done or stuck."
hc wait --children any
hc read --lines 80 helper
hc kill helper && hc rm helper
```
