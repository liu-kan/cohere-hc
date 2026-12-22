// Cohere HC native Herdr JS Mod (zero Bun / zero Flockbook dependencies).
// Switching Herdr Space only changes the optional project filter; global queue & inbox never drop approvals.

import { CohereClient } from "./client.js";
import { buildApprovalCards } from "./cards.js";
import { navigateToAttempt } from "./nav.js";

export const TABS = ["inbox", "tasks", "hosts", "artifacts"];

export const SECURITY_BOUNDARY_NOTICE =
  "V1 enforces admission policy, mount anti-escape checks, and explicit cross-domain transfer approvals. It does not provide OS sandboxing or network egress blocking for running agents.";

export function createModController(env) {
  // Zero side effects when Herdr runs `herdr-app check`!
  const isChecking = typeof env.checking === "function" && env.checking();
  const client = new CohereClient(env.exec);

  const state = {
    activeTab: "inbox",
    spaceProjectFilter: "", // Optional filter updated by Herdr Space switch; never hides global inbox count
    hostBindings: env.hostBindings || {},
    lastNavResult: null,
    pollTimer: null,
  };

  async function refresh() {
    if (isChecking) return getViewModel();
    await client.fetchSnapshot(state.spaceProjectFilter, 100, 0);
    return getViewModel();
  }

  async function tickEvents() {
    if (isChecking) return getViewModel();
    const res = await client.pollEvents(200);
    if (res.ok && res.changed) {
      await client.fetchSnapshot(state.spaceProjectFilter, 100, 0);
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
      return navRes;
    }

    const res = await client.sendAction(actionDef.action, actionDef.payload);
    if (res.ok && actionDef.followUpAction) {
      const follow = await client.sendAction(
        actionDef.followUpAction.action,
        actionDef.followUpAction.payload
      );
      if (!follow.ok) return follow;
    }
    if (res.ok) {
      await client.fetchSnapshot(state.spaceProjectFilter, 100, 0);
    }
    return res;
  }

  function getViewModel() {
    const snap = client.snapshot;
    const hasQuorum = client.hasQuorum();
    const writesEnabled = client.online && hasQuorum;
    const cards = buildApprovalCards(snap, writesEnabled);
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

    return {
      online: client.online,
      hasQuorum,
      clusterStatus: cst,
      lastSeq: client.lastSeq,
      banner,
      securityNotice: SECURITY_BOUNDARY_NOTICE,
      activeTab: state.activeTab,
      spaceProjectFilter: state.spaceProjectFilter,
      inboxCount: cards.length,
      cards,
      tasks: filteredTasks,
      taskTotal: snap.task_total,
      hosts: snap.hosts,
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
    tickEvents,
    setSpaceFilter,
    setActiveTab,
    bindHostAlias,
    triggerCardAction,
    getViewModel,
  };
}

// Default Herdr Mod entry hook (no side effects during `checking()`).
export default function initMod(herdrEnv = {}) {
  const controller = createModController(herdrEnv);
  if (!controller.isChecking && typeof herdrEnv.onMount === "function") {
    herdrEnv.onMount(() => {
      void controller.refresh();
    });
  }
  return controller;
}
