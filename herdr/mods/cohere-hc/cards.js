// Attention & Approval card view-model builders for cohere-hc Herdr Mod.
// Covers all 4 approval categories + live OSC 7501 questions + blocked cross-panel calls.

import { tr } from "./i18n.js";

export function buildApprovalCards(snapshot, online, lang = "en") {
  const approvals = snapshot.approvals || [];
  const tasks = snapshot.tasks || [];
  const attempts = snapshot.attempts || [];
  const panelCalls = snapshot.panel_calls || [];
  const cards = [];

  // 1. Live OSC 7501 `waiting_human` attention cards (direct terminal jump).
  for (const task of tasks) {
    if (task.status === "waiting_human") {
      const att = attempts.find((a) => a.id === task.active_attempt_id);
      cards.push({
        id: `osc:${task.id}`,
        category: "question",
        severity: "high",
        title: tr(lang, "card_question_title", { title: task.title }),
        subtitle: att?.osc_message || tr(lang, "card_question_sub"),
        taskId: task.id,
        attempt: att || null,
        actionsDisabled: false, // Terminal navigation works directly via local hc
        actions: [
          { id: "open_terminal", label: tr(lang, "card_open_terminal"), kind: "navigate" },
          { id: "keep_terminal", label: tr(lang, "card_keep_terminal"), kind: "navigate_keep" },
        ],
      });
    }
  }

  // 1b. Blocked cross-panel calls waiting for human intervention on target panel.
  for (const call of panelCalls) {
    if (call.status === "blocked") {
      cards.push({
        id: `pcall:${call.id}`,
        category: "panel_call_blocked",
        severity: "high",
        title: tr(lang, "card_pcall_blocked_title", { target: call.target_terminal }),
        subtitle: call.blocked_message || tr(lang, "card_pcall_blocked_sub", { host: call.target_host_id }),
        callId: call.id,
        panelTarget: { host_id: call.target_host_id, address: call.target_terminal },
        actionsDisabled: false,
        actions: [
          { id: "jump_panel", label: tr(lang, "card_jump_panel"), kind: "navigate_panel" },
          {
            id: "cancel_call",
            label: tr(lang, "card_cancel_call"),
            action: "panel.call_cancel",
            payload: { call_id: call.id, kill_target: false },
          },
        ],
      });
    }
  }

  // 2. Pending authoritative approval cards from coordinator SQLite store.
  for (const app of approvals) {
    if (app.status !== "pending") continue;
    let payload = {};
    try {
      payload = JSON.parse(app.payload_json || "{}");
    } catch {
      payload = {};
    }

    switch (app.type) {
      case "plan":
        cards.push({
          id: app.id,
          category: "plan_approval",
          severity: "normal",
          title: tr(lang, "card_plan_title", {
            rev: payload.revision || app.target_revision,
            count: payload.task_count || 0,
          }),
          subtitle: payload.summary || tr(lang, "card_plan_sub", { goal: payload.goal_id || "" }),
          approvalId: app.id,
          projectId: app.project_id,
          tasks: payload.tasks || [],
          actionsDisabled: !online,
          actions: [
            { id: "approve_plan", label: tr(lang, "card_approve_plan"), action: "plan.approve", payload: { approval_id: app.id } },
            { id: "reject_plan", label: tr(lang, "card_reject"), action: "approval.reject", payload: { approval_id: app.id, reason: "rejected in UI" } },
          ],
        });
        break;

      case "busy_exception":
        cards.push({
          id: app.id,
          category: "busy_exception",
          severity: "normal",
          title: tr(lang, "card_busy_title", { title: payload.task_title || app.task_id }),
          subtitle: tr(lang, "card_busy_sub", { count: (payload.busy_hosts || []).length }),
          approvalId: app.id,
          projectId: app.project_id,
          taskId: app.task_id,
          busyHosts: payload.busy_hosts || [],
          exceptionOptions: payload.exception_options || [],
          actionsDisabled: !online,
          actions: [
            ...(payload.exception_options || []).map((opt) => ({
              id: `exc_${opt.host_id}`,
              label: opt.needs_cross_domain_transfer
                ? tr(lang, "card_busy_use_transfer", { host: opt.host_name || opt.host_id })
                : tr(lang, "card_busy_use_same", { host: opt.host_name || opt.host_id }),
              action: "busy_exception.approve",
              payload: { approval_id: app.id, host_id: opt.host_id },
            })),
            { id: "keep_waiting", label: tr(lang, "card_keep_waiting"), kind: "noop" },
          ],
        });
        break;

      case "transfer_in":
      case "transfer_out": {
        const dirLabel = app.type === "transfer_in" ? tr(lang, "card_dir_in") : tr(lang, "card_dir_out");
        const items = (payload.items || []).map((it) => ({
          logicalURI: it.logical_uri,
          sha256: it.expected_sha256,
          sizeBytes: it.size_bytes,
          sourcePath: it.source_local_path,
          targetPath: it.target_local_path,
        }));
        cards.push({
          id: app.id,
          category: "transfer_approval",
          direction: app.type === "transfer_in" ? "in" : "out",
          severity: "high",
          title: tr(lang, "card_transfer_title", {
            dir: dirLabel,
            count: items.length,
            size: formatBytes(payload.total_bytes || 0),
          }),
          subtitle: `${payload.source_host_id} -> coordinator staging -> ${payload.target_host_id} (expires ${payload.expires_at || "n/a"})`,
          approvalId: app.id,
          transferId: app.transfer_id,
          projectId: app.project_id,
          taskId: app.task_id,
          stagingDir: payload.staging_dir,
          expiresAt: payload.expires_at,
          items,
          actionsDisabled: !online,
          actions: [
            {
              id: "approve_transfer",
              label: tr(lang, "card_approve_transfer"),
              action: "transfer.approve",
              payload: { approval_id: app.id, execute_now: false },
              followUpAction: { action: "transfer.execute", payload: { transfer_id: app.transfer_id } },
            },
            {
              id: "reject_transfer",
              label: tr(lang, "card_deny_transfer"),
              action: "approval.reject",
              payload: { approval_id: app.id, reason: "transfer denied by operator" },
            },
          ],
        });
        break;
      }

      case "artifact_review":
        cards.push({
          id: app.id,
          category: "review",
          severity: "normal",
          title: tr(lang, "card_review_title", { task: app.task_id }),
          subtitle: tr(lang, "card_review_sub", { count: (payload.artifacts || []).length }),
          approvalId: app.id,
          projectId: app.project_id,
          taskId: app.task_id,
          artifacts: payload.artifacts || [],
          actionsDisabled: !online,
          actions: [
            { id: "signoff", label: tr(lang, "card_approve_publish"), action: "artifact.review", payload: { approval_id: app.id, approve: true, note: "approved" } },
            { id: "reject", label: tr(lang, "card_reject_outputs"), action: "artifact.review", payload: { approval_id: app.id, approve: false, note: "rejected" } },
          ],
        });
        break;

      case "unknown_resolve": {
        const att = attempts.find((a) => a.id === app.attempt_id);
        cards.push({
          id: app.id,
          category: "unknown",
          severity: "critical",
          title: tr(lang, "card_unknown_title", { task: app.task_id }),
          subtitle: payload.reason || tr(lang, "card_unknown_sub"),
          approvalId: app.id,
          projectId: app.project_id,
          taskId: app.task_id,
          attempt: att || null,
          actionsDisabled: !online,
          actions: [
            { id: "inspect_terminal", label: tr(lang, "card_inspect_terminal"), kind: "navigate" },
            { id: "mark_failed", label: tr(lang, "card_mark_failed"), action: "task.resolve_unknown", payload: { task_id: app.task_id, resolution: "fail", note: "confirmed failed by operator" } },
            { id: "controlled_retry", label: tr(lang, "card_controlled_retry"), action: "task.resolve_unknown", payload: { task_id: app.task_id, resolution: "retry", note: "controlled retry" } },
          ],
        });
        break;
      }
    }
  }

  return cards;
}

export function formatBytes(n) {
  if (!n || n <= 0) return "0 B";
  const units = ["B", "KiB", "MiB", "GiB"];
  let idx = 0;
  let val = n;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx++;
  }
  return `${val.toFixed(idx === 0 ? 0 : 1)} ${units[idx]}`;
}
