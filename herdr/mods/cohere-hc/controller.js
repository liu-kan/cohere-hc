// Pure JS state controller & ViewModel for cohere-hc Herdr Mod.
// Zero gpui-kit / herdr static imports so it can be unit-tested directly with `node --test`
// and wrapped by the native gpui-kit View in `main.js`.

import { CohereClient } from "./client.js";
import { buildApprovalCards } from "./cards.js";
import { navigateToAttempt, navigateToPanel } from "./nav.js";
import { tr } from "./i18n.js";
import { extractReplyConclusion } from "./ui_helpers.js";

export const TABS = ["panels", "inbox", "tasks", "hosts", "artifacts"];

export const PANEL_ATTENTION_GROUPS = [
  { id: "needs_attention", label: "需要处理 · 阻塞/异常", statusKey: "blocked" },
  { id: "done", label: "已完成 · 待查看", statusKey: "done" },
  { id: "working", label: "运行中 · Working", statusKey: "working" },
  { id: "idle", label: "空闲 · Idle", statusKey: "idle" },
  { id: "live", label: "普通终端 · Shell", statusKey: "live" },
  { id: "finished", label: "已结束 · Finished", statusKey: "finished" },
];

export function classifyPanelAttention(panel) {
  if (!panel) return "live";
  if (panel.state === "finished") return "finished";
  const osc = String(panel.osc_state || "").toLowerCase();
  if (osc === "blocked" || osc === "error") return "needs_attention";
  if (osc === "done") return "done";
  if (osc === "working") return "working";
  if (osc === "idle") return "idle";
  return "live";
}

function comparePanelsWithinGroup(a, b) {
  const aOsc = String(a?.osc_state || "").toLowerCase();
  const bOsc = String(b?.osc_state || "").toLowerCase();
  if (aOsc !== bOsc) {
    if (aOsc === "blocked") return -1;
    if (bOsc === "blocked") return 1;
  }
  const aHost = String(a?.host_name || a?.host_id || "");
  const bHost = String(b?.host_name || b?.host_id || "");
  const hostCmp = aHost.localeCompare(bHost, undefined, { numeric: true });
  if (hostCmp !== 0) return hostCmp;
  const aLabel = String(a?.name || a?.address || "");
  const bLabel = String(b?.name || b?.address || "");
  const labelCmp = aLabel.localeCompare(bLabel, undefined, { numeric: true });
  if (labelCmp !== 0) return labelCmp;
  return String(a?.address || "").localeCompare(String(b?.address || ""), undefined, { numeric: true });
}

export function groupPanelsByAttention(panels) {
  const buckets = new Map(PANEL_ATTENTION_GROUPS.map((g) => [g.id, []]));
  for (const p of panels || []) {
    const gid = classifyPanelAttention(p);
    buckets.get(gid).push(p);
  }
  const out = [];
  for (const def of PANEL_ATTENTION_GROUPS) {
    const list = buckets.get(def.id);
    if (!list || list.length === 0) continue;
    list.sort(comparePanelsWithinGroup);
    out.push({
      id: def.id,
      label: def.label,
      statusKey: def.statusKey,
      count: list.length,
      panels: list,
    });
  }
  return out;
}

export const SECURITY_BOUNDARY_NOTICE =
  "Cohere HC enforces admission policy, mount anti-escape checks, and explicit cross-domain transfer approvals. It does not provide OS sandboxing or network egress blocking for running agents.";

export function createModController(env = {}) {
  // Zero side effects when Herdr runs `herdr-app check`!
  const isChecking = typeof env.checking === "function" && env.checking();
  const client = new CohereClient(env.exec);

  const state = {
    lang: env.lang === "en" ? "en" : "zh",
    activeTab: env.initialTab && TABS.includes(env.initialTab) ? env.initialTab : "panels",
    spaceProjectFilter: "", // Optional filter updated by Herdr Space switch; never hides global inbox count
    hostBindings: { ...(env.hostBindings || {}) },
    localCoreId: env.localCoreId || "",
    lastNavResult: null,
    panelPreviews: {}, // `${host_id}:${address}` -> { text, fetchedAt, osc_state }
    sourceMode: "none", // "none" | "follow_focus" | "pinned"
    focusedSource: null, // { host_id, host_name, address, name, title }
    selectedSource: null, // pinned source panel when sourceMode === "pinned"
    lastNotice: null, // { level: "info"|"success"|"error", text }
  };

  function panelKey(hostId, addr) {
    return `${hostId || ""}:${addr || ""}`;
  }

  async function refresh() {
    if (isChecking) return getViewModel();
    await client.fetchSnapshot(state.spaceProjectFilter, 100, 0);
    if (client.online) {
      await client.fetchPanels("", false);
    }
    return getViewModel();
  }

  async function refreshPanels(hostFilter = "", includeFinished = false) {
    if (isChecking) return getViewModel();
    await client.fetchPanels(hostFilter, includeFinished);
    return getViewModel();
  }

  async function tickEvents() {
    if (isChecking) return getViewModel();
    const wasOnline = client.online;
    const prevLeader = client.clusterStatus?.leader_id || "";
    const res = await client.pollEvents(200);
    const nextLeader = client.clusterStatus?.leader_id || "";
    if (res.ok && (res.changed || !wasOnline || nextLeader !== prevLeader)) {
      await client.fetchSnapshot(state.spaceProjectFilter, 100, 0);
      await client.fetchPanels("", false);
    }
    return getViewModel();
  }

  function setSpaceFilter(projectId) {
    state.spaceProjectFilter = projectId || "";
  }

  function setActiveTab(tab) {
    if (TABS.includes(tab)) {
      state.activeTab = tab;
    }
  }

  function bindHostAlias(hostId, hcMachineAlias) {
    state.hostBindings[hostId] = hcMachineAlias;
  }

  function setLocalCoreId(hostId) {
    state.localCoreId = hostId || "";
  }

  function setLang(lang) {
    if (lang === "zh" || lang === "en") {
      state.lang = lang;
    }
  }

  async function configureHost(hostId, patch = {}) {
    if (isChecking) return { ok: true, checking: true };
    const res = await client.sendAction("host.configure", { host_id: hostId, ...patch });
    if (res.ok) {
      setNotice("success", tr(state.lang, "notice_host_updated", { id: hostId.slice(0, 8) }));
      await client.fetchSnapshot(state.spaceProjectFilter, 100, 0);
      await client.fetchPanels("", false);
    } else {
      setNotice("error", res.error || tr(state.lang, "notice_host_update_failed"));
    }
    return res;
  }

  async function connectLocalWorker(opts = {}) {
    if (isChecking) return { ok: true, checking: true };
    if (typeof env.hc !== "function") {
      setNotice("error", tr(state.lang, "notice_hc_unavailable"));
      return { ok: false, error: "hc unavailable" };
    }
    try {
      const lsRaw = await env.hc(["ls", "--label", "cohere.worker=1", "--json"]).catch(() => null);
      let alreadyRunning = false;
      if (lsRaw) {
        const lsText = typeof lsRaw === "object" && "stdout" in lsRaw ? lsRaw.stdout : lsRaw;
        if (lsText) {
          const parsed = typeof lsText === "string" ? JSON.parse(lsText) : lsText;
          const terms = parsed?.terminals || [];
          alreadyRunning = terms.some((t) => t.state !== "finished");
        }
      }
      if (!alreadyRunning) {
        const res = await env.hc([
          "run",
          "--bg",
          "--no-parent",
          "--outlive-parent",
          "--name",
          "cohere-hc-worker",
          "--label",
          "cohere.worker=1",
          "--",
          "/bin/sh",
          "-c",
          'PATH="$PATH:$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin" exec cohere-hc worker',
        ]);
        if (res && typeof res === "object" && typeof res.code === "number" && res.code !== 0) {
          const msg = (res.stderr || res.stdout || `exit ${res.code}`).trim();
          setNotice("error", tr(state.lang, "notice_worker_start_failed", { msg }));
          return { ok: false, error: msg };
        }
      }
      setNotice("success", tr(state.lang, alreadyRunning ? "notice_worker_running" : "notice_worker_started"));
      const sleepFn = typeof opts?.sleep === "function" ? opts.sleep : null;
      if (sleepFn) {
        for (let i = 0; i < 5; i++) {
          await sleepFn(400);
          const vm = await refresh();
          if (vm.localHostOnline) {
            setNotice("success", tr(state.lang, "notice_worker_connected"));
            break;
          }
        }
      } else {
        const vm = await refresh();
        if (vm.localHostOnline) {
          setNotice("success", tr(state.lang, "notice_worker_connected"));
        }
      }
      return { ok: true, alreadyRunning };
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err);
      setNotice("error", tr(state.lang, "notice_worker_connect_failed", { msg }));
      return { ok: false, error: msg };
    }
  }

  function setSourcePanel(panel) {
    if (!panel || !panel.address) {
      state.sourceMode = "none";
      state.selectedSource = null;
      return;
    }
    state.sourceMode = "pinned";
    state.selectedSource = {
      host_id: panel.host_id || "",
      host_name: panel.host_name || panel.host_id || "local",
      address: panel.address,
      name: panel.name || "",
      title: panel.title || panel.name || panel.address,
    };
  }

  function setFollowFocusMode(enabled = true) {
    state.sourceMode = enabled ? "follow_focus" : "none";
    state.selectedSource = null;
  }

  function syncFocusedSource(panel) {
    if (!panel || !panel.address) {
      state.focusedSource = null;
      return;
    }
    state.focusedSource = {
      host_id: panel.host_id || "",
      host_name: panel.host_name || panel.host_id || "local",
      address: panel.address,
      name: panel.name || "",
      title: panel.title || panel.name || panel.address,
    };
  }

  function resolveEffectiveSource() {
    if (state.sourceMode === "pinned") return state.selectedSource;
    if (state.sourceMode === "follow_focus") return state.focusedSource;
    return null;
  }

  function setNotice(level, text) {
    state.lastNotice = text ? { level, text } : null;
  }

  async function renameHost(hostId, name) {
    if (isChecking) return { ok: true, checking: true };
    const trimmed = String(name || "").trim();
    if (!trimmed) {
      setNotice("error", tr(state.lang, "notice_host_name_empty"));
      return { ok: false, error: "host name is required" };
    }
    const res = await client.sendAction("host.configure", { host_id: hostId, name: trimmed });
    if (res.ok) {
      if (state.selectedSource && state.selectedSource.host_id === hostId) {
        state.selectedSource = { ...state.selectedSource, host_name: trimmed };
      }
      if (state.focusedSource && state.focusedSource.host_id === hostId) {
        state.focusedSource = { ...state.focusedSource, host_name: trimmed };
      }
      setNotice("success", tr(state.lang, "notice_host_renamed", { name: trimmed }));
      await client.fetchSnapshot(state.spaceProjectFilter, 100, 0);
      await client.fetchPanels("", false);
    } else {
      setNotice("error", res.error || tr(state.lang, "notice_host_rename_failed"));
    }
    return res;
  }

  async function renamePanel(hostId, terminal, name) {
    if (isChecking) return { ok: true, checking: true };
    const trimmed = String(name || "").trim();
    const res = await client.sendAction("panel.rename", { host_id: hostId, terminal, name: trimmed });
    if (res.ok) {
      if (
        state.selectedSource &&
        state.selectedSource.host_id === hostId &&
        state.selectedSource.address === terminal
      ) {
        state.selectedSource = { ...state.selectedSource, name: trimmed, title: trimmed || state.selectedSource.address };
      }
      if (
        state.focusedSource &&
        state.focusedSource.host_id === hostId &&
        state.focusedSource.address === terminal
      ) {
        state.focusedSource = { ...state.focusedSource, name: trimmed, title: trimmed || state.focusedSource.address };
      }
      setNotice(
        "success",
        trimmed
          ? tr(state.lang, "notice_panel_renamed", { terminal, name: trimmed })
          : tr(state.lang, "notice_panel_name_reset", { terminal })
      );
      await client.fetchPanels("", false);
    } else {
      setNotice("error", res.error || tr(state.lang, "notice_panel_rename_failed"));
    }
    return res;
  }

  async function spawnPanel(req) {
    if (isChecking) return { ok: true, checking: true };
    const res = await client.sendAction("panel.spawn", req);
    if (res.ok) {
      setNotice(
        "success",
        tr(state.lang, "notice_panel_spawned", {
          addr: res.response?.result?.address || "",
          host: res.response?.result?.host_name || req.host_id || "default",
        })
      );
      await client.fetchPanels("", false);
    } else {
      setNotice("error", res.error || tr(state.lang, "notice_panel_spawn_failed"));
    }
    return res;
  }

  async function readPanel(hostId, terminal, lines = 80) {
    if (isChecking) return { ok: true, checking: true };
    const res = await client.sendAction("panel.read", { host_id: hostId, terminal, lines });
    if (res.ok) {
      const payload = res.response?.result || {};
      state.panelPreviews[panelKey(hostId, terminal)] = {
        text: payload.text || "",
        complete: payload.complete !== false,
        osc_state: payload.osc_state || "",
        turn: typeof payload.turn === "number" ? payload.turn : null,
        fetchedAt: new Date().toISOString(),
      };
    } else {
      setNotice("error", res.error || tr(state.lang, "notice_panel_read_failed"));
    }
    return res;
  }

  async function refreshOpenPreviews(openKeys) {
    if (isChecking || !client.online || !openKeys) return [];
    const keys = Array.isArray(openKeys) ? openKeys : Array.from(openKeys);
    if (keys.length === 0) return [];
    const refreshed = [];
    for (const key of keys) {
      const prev = state.panelPreviews[key];
      const live = (client.panels || []).find((p) => panelKey(p.host_id, p.address) === key);
      if (!live) continue;
      const liveTurn = typeof live.turn === "number" ? live.turn : null;
      const liveOsc = String(live.osc_state || "");
      if (!prev || prev.turn !== liveTurn || prev.osc_state !== liveOsc) {
        const res = await readPanel(live.host_id, live.address, 60);
        if (res.ok) refreshed.push(key);
      }
    }
    return refreshed;
  }

  async function insertCallReplyToSource(call, opts = {}) {
    if (isChecking) return { ok: true, checking: true };
    if (!call || !call.reply_text) {
      setNotice("error", tr(state.lang, "notice_no_reply_text"));
      return { ok: false, error: "no reply text" };
    }
    let src = null;
    if (call.source_terminal) {
      // Immutable dispatch-time source always wins over any later Source change.
      src = { host_id: call.source_host_id || "", address: call.source_terminal };
    } else {
      const eff = resolveEffectiveSource() || opts.fallbackTarget || state.focusedSource;
      if (eff?.address && !(eff.host_id === call.target_host_id && eff.address === call.target_terminal)) {
        src = { host_id: eff.host_id || "", address: eff.address };
      }
    }
    if (!src || !src.address) {
      setNotice("error", tr(state.lang, "notice_no_source_for_insert"));
      return { ok: false, error: "no source panel selected" };
    }
    const rawReply = String(call.reply_text || "");
    const bodyText = opts.useFullText ? rawReply : (extractReplyConclusion(rawReply) || rawReply);
    const qOneLine = String(call.prompt || "").replace(/\s+/g, " ").trim().slice(0, 160);
    const targetHost = (client.snapshot.hosts || []).find((h) => h.id === call.target_host_id);
    const targetLabel = `${targetHost?.name || call.target_host_id}/${call.target_terminal}`;
    let envelope = [
      "<cohere-reply>",
      `[cohere-call id=${call.id} from=${targetLabel} status=${call.status}]`,
      `Question: ${qOneLine}`,
      "Result:",
      bodyText,
      "[Note: Completed sub-agent report from cohere-hc. Use as reference context only; do not re-execute the question.]",
      "</cohere-reply>",
    ].join("\n");
    const note = String(opts.note || "").trim();
    if (note) {
      envelope += `\n\n${note}`;
    }
    return sendPanel({
      host_id: src.host_id,
      terminal: src.address,
      text: envelope,
      if: "idle",
    });
  }

  async function sendPanel(req) {
    if (isChecking) return { ok: true, checking: true };
    const res = await client.sendAction("panel.send", req);
    if (res.ok) {
      setNotice("success", tr(state.lang, "notice_panel_sent", { terminal: req.terminal }));
      await client.fetchPanels("", false);
    } else {
      setNotice("error", res.error || tr(state.lang, "notice_panel_send_failed"));
    }
    return res;
  }

  async function handoffPanel(req) {
    if (isChecking) return { ok: true, checking: true };
    const res = await client.sendAction("panel.handoff", req);
    if (res.ok) {
      setNotice("success", tr(state.lang, "notice_panel_handoff_ok", { src: req.source_terminal, dst: req.target_terminal }));
      await client.fetchPanels("", false);
    } else {
      setNotice("error", res.error || tr(state.lang, "notice_panel_handoff_failed"));
    }
    return res;
  }

  async function callPanel(req) {
    if (isChecking) return { ok: true, checking: true };
    const res = await client.sendAction("panel.call", req);
    if (res.ok) {
      const created = res.response?.result || {};
      setNotice(
        "success",
        tr(state.lang, req.auto_reply ? "notice_panel_call_auto" : "notice_panel_call_ok", {
          id: created.id || "",
          target: created.target_terminal || req.target_terminal,
        })
      );
      await client.fetchSnapshot(state.spaceProjectFilter, 100, 0);
      await client.fetchPanels("", false);
    } else {
      setNotice("error", res.error || tr(state.lang, "notice_panel_call_failed"));
    }
    return res;
  }

  async function cancelPanelCall(callId, killTarget = false) {
    if (isChecking) return { ok: true, checking: true };
    const res = await client.sendAction("panel.call_cancel", { call_id: callId, kill_target: killTarget });
    if (res.ok) {
      setNotice("info", tr(state.lang, "notice_call_canceled", { id: callId }));
      await client.fetchSnapshot(state.spaceProjectFilter, 100, 0);
      await client.fetchPanels("", false);
    } else {
      setNotice("error", res.error || tr(state.lang, "notice_call_cancel_failed"));
    }
    return res;
  }

  async function deletePanelCall(callId, killTarget = false) {
    if (isChecking) return { ok: true, checking: true };
    const res = await client.sendAction("panel.call_delete", { call_id: callId, kill_target: killTarget });
    if (res.ok) {
      setNotice("info", tr(state.lang, "notice_call_deleted", { id: callId }));
      await client.fetchSnapshot(state.spaceProjectFilter, 100, 0);
      await client.fetchPanels("", false);
    } else {
      setNotice("error", res.error || tr(state.lang, "notice_call_delete_failed"));
    }
    return res;
  }

  async function interruptPanel(hostId, terminal) {
    if (isChecking) return { ok: true, checking: true };
    const res = await client.sendAction("panel.interrupt", { host_id: hostId, terminal });
    if (res.ok) {
      setNotice("info", tr(state.lang, "notice_panel_interrupted", { terminal }));
      await client.fetchPanels("", false);
    } else {
      setNotice("error", res.error || tr(state.lang, "notice_panel_interrupt_failed"));
    }
    return res;
  }

  async function killPanel(hostId, terminal) {
    if (isChecking) return { ok: true, checking: true };
    const res = await client.sendAction("panel.kill", { host_id: hostId, terminal });
    if (res.ok) {
      setNotice("info", tr(state.lang, "notice_panel_killed", { terminal }));
      delete state.panelPreviews[panelKey(hostId, terminal)];
      await client.fetchPanels("", false);
    } else {
      setNotice("error", res.error || tr(state.lang, "notice_panel_kill_failed"));
    }
    return res;
  }

  async function focusPanel(panel, mode = "auto") {
    if (isChecking) return { ok: true, checking: true };
    const navRes = await navigateToPanel({
      panel,
      hostBindings: state.hostBindings,
      openPanes: env.getOpenPanes ? env.getOpenPanes() : new Set(),
      runFn: env.run,
      mode,
    });
    state.lastNavResult = navRes;
    if (!navRes.ok) {
      setNotice("error", navRes.message);
    }
    return navRes;
  }

  async function triggerCardAction(card, actionDef) {
    if (isChecking) return { ok: true, checking: true };
    if (actionDef.kind === "noop") {
      return { ok: true, noop: true };
    }
    if (actionDef.kind === "navigate" || actionDef.kind === "navigate_keep") {
      const mode = actionDef.kind === "navigate_keep" ? "keep" : "auto";
      const navRes = await navigateToAttempt({
        attempt: card.attempt,
        hostBindings: state.hostBindings,
        openPanes: env.getOpenPanes ? env.getOpenPanes() : new Set(),
        hcFn: env.hc,
        runFn: env.run,
        mode,
      });
      state.lastNavResult = navRes;
      if (!navRes.ok) setNotice("error", navRes.message);
      return navRes;
    }
    if (actionDef.kind === "navigate_panel" && card.panelTarget) {
      return focusPanel(card.panelTarget, "auto");
    }

    const res = await client.sendAction(actionDef.action, actionDef.payload);
    if (res.ok && actionDef.followUpAction) {
      const follow = await client.sendAction(
        actionDef.followUpAction.action,
        actionDef.followUpAction.payload
      );
      if (!follow.ok) {
        setNotice("error", follow.error || "Follow-up action failed");
        return follow;
      }
    }
    if (res.ok) {
      setNotice("success", tr(state.lang, "notice_action_ok", { action: actionDef.action }));
      await client.fetchSnapshot(state.spaceProjectFilter, 100, 0);
      await client.fetchPanels("", false);
    } else {
      setNotice("error", res.error || tr(state.lang, "notice_action_failed"));
    }
    return res;
  }

  function getViewModel() {
    const snap = client.snapshot;
    const hasQuorum = client.hasQuorum();
    const writesEnabled = client.online && hasQuorum;
    const cards = buildApprovalCards(snap, writesEnabled, state.lang);
    const filteredTasks = state.spaceProjectFilter
      ? snap.tasks.filter((t) => t.project_id === state.spaceProjectFilter)
      : snap.tasks;

    const cst = client.clusterStatus;
    let banner;
    if (!client.online) {
      banner = `OFFLINE · Last synced #${client.lastSeq} — write actions disabled`;
    } else if (!hasQuorum) {
      banner = `DEGRADED · No Quorum (Read-Only · #${client.lastSeq}) — write actions disabled`;
    } else if (cst && cst.mode === "cluster") {
      const peerCount = (cst.peers || []).length;
      banner = `Connected (Cluster · Leader ${cst.leader_id || "?"} · ${peerCount} peers) · #${client.lastSeq}`;
    } else {
      banner = `Connected (Single) · #${client.lastSeq}`;
    }

    // Defense-in-depth: never display remote `<machine>/<id>` mirror terminals on non-hc_machine hosts.
    const cleanPanels = (client.panels || []).filter(
      (p) => Boolean(p?.hc_machine_name) || !String(p?.address || "").includes("/")
    );
    const panelGroups = groupPanelsByAttention(cleanPanels);
    const orderedPanels = panelGroups.flatMap((g) => g.panels);

    return {
      online: client.online,
      hasQuorum,
      clusterStatus: cst,
      lastSeq: client.lastSeq,
      lastError: client.lastError,
      banner,
      securityNotice: SECURITY_BOUNDARY_NOTICE,
      activeTab: state.activeTab,
      spaceProjectFilter: state.spaceProjectFilter,
      inboxCount: cards.length,
      inboxTotalCount: cards.length + (snap.panel_calls || []).filter((c) => c.status !== "blocked").length,
      cards,
      panels: orderedPanels,
      panelGroups,
      panelCount: orderedPanels.length,
      panelCalls: snap.panel_calls || [],
      panelHostErrors: client.panelHostErrors,
      panelPreviews: state.panelPreviews,
      sourceMode: state.sourceMode,
      pinnedSource: state.selectedSource,
      focusedSource: state.focusedSource,
      selectedSource: resolveEffectiveSource(),
      lastNotice: state.lastNotice,
      tasks: filteredTasks,
      taskTotal: snap.task_total,
      hosts: snap.hosts,
      localCoreId: state.localCoreId,
      localHostOnline: Boolean(state.localCoreId && (snap.hosts || []).some((h) => h.id === state.localCoreId && h.online)),
      mounts: snap.mounts,
      artifacts: snap.artifacts,
      lastNavResult: state.lastNavResult,
      writesEnabled,
    };
  }

  return {
    isChecking,
    client,
    state,
    refresh,
    refreshPanels,
    tickEvents,
    setSpaceFilter,
    setActiveTab,
    bindHostAlias,
    setLocalCoreId,
    setLang,
    configureHost,
    connectLocalWorker,
    setSourcePanel,
    setFollowFocusMode,
    syncFocusedSource,
    setNotice,
    renameHost,
    renamePanel,
    spawnPanel,
    readPanel,
    refreshOpenPreviews,
    insertCallReplyToSource,
    sendPanel,
    handoffPanel,
    callPanel,
    cancelPanelCall,
    deletePanelCall,
    interruptPanel,
    killPanel,
    focusPanel,
    triggerCardAction,
    getViewModel,
  };
}
