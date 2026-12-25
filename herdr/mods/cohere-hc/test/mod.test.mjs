import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { createModController, groupPanelsByAttention } from "../controller.js";
import { navigateToAttempt, navigateToPanel } from "../nav.js";
import { buildApprovalCards } from "../cards.js";
import {
  parseAppleLanguagesFirst,
  normalizeLocaleToLang,
  resolveEffectiveLang,
  tr,
} from "../i18n.js";
import {
  withAlpha,
  resolveThemeBorders,
  isLightHexColor,
  isLightTheme,
  isCohereHCLayout,
  shouldShowAppSettingsButton,
  resolveEffectiveLayoutName,
  findCohereSidebarInfo,
  resolveDockControlMode,
  shouldShowClosePanelButton,
  insertCohereSidebarBlock,
  dockCohereSidebar,
  undockCohereSidebar,
  parseCommandArgv,
  patchCohereBlockWindowDrag,
  needsCohereBlockWindowDrag,
  syncPersonalLayoutWindowDragFile,
  hostDotColor,
  classifyAgentBrand,
  classifyHostKind,
  formatPanelTitle,
  formatStatusLabel,
  formatCompactPath,
  formatTransportLabel,
  formatClusterPill,
  summarizeHostActivity,
  filterPanelGroups,
  summarizeReplyTail,
  extractReplyConclusion,
  resolveFocusedSourcePanel,
  splitScrollableLines,
  estimateScrollBoxHeight,
} from "../ui_helpers.js";

const SAMPLE_SNAPSHOT = {
  seq: 42,
  projects: [{ id: "proj_1", name: "bio-study", restricted: true }],
  hosts: [
    { id: "core-b", name: "node-b", online: true, total_resources: { slots: 2 }, used_resources: { slots: 2 } },
    { id: "core-a", name: "desktop-a", online: true, total_resources: { slots: 1 }, used_resources: { slots: 0 } },
  ],
  mounts: [{ host_id: "core-b", domain_id: "lab", root_id: "papers", local_path: "/data/lab", rw_mode: "rw" }],
  tasks: [
    { id: "t1", project_id: "proj_1", title: "Analyze CSV", status: "waiting_human", active_attempt_id: "att_1" },
    { id: "t2", project_id: "proj_2", title: "Other Project", status: "queued" },
  ],
  task_total: 2,
  attempts: [
    { id: "att_1", task_id: "t1", host_id: "core-b", epoch: 1, terminal_address: "b/t7", osc_state: "blocked", osc_message: "Approve schema?" },
  ],
  panel_calls: [
    {
      id: "pcall_1",
      source_host_id: "core-a",
      source_terminal: "t1",
      target_host_id: "core-b",
      target_terminal: "t3",
      prompt: "Run benchmark",
      auto_reply: true,
      status: "blocked",
      blocked_message: "Approve GPU script?",
    },
  ],
  approvals: [
    {
      id: "appr_plan",
      type: "plan",
      status: "pending",
      project_id: "proj_1",
      target_revision: 1,
      payload_json: JSON.stringify({ revision: 1, task_count: 2, summary: "Run pipeline" }),
    },
    {
      id: "appr_busy",
      type: "busy_exception",
      status: "pending",
      project_id: "proj_1",
      task_id: "t1",
      payload_json: JSON.stringify({
        task_title: "Analyze CSV",
        busy_hosts: [{ host_id: "core-b" }],
        exception_options: [{ host_id: "core-a", host_name: "desktop-a", needs_cross_domain_transfer: true }],
      }),
    },
    {
      id: "appr_xfr",
      type: "transfer_in",
      status: "pending",
      project_id: "proj_1",
      task_id: "t1",
      transfer_id: "xfr_1",
      payload_json: JSON.stringify({
        source_host_id: "core-b",
        target_host_id: "core-a",
        total_bytes: 2048,
        expires_at: "2026-12-22T09:00:00Z",
        items: [{ logical_uri: "lab/papers:in.csv", expected_sha256: "abc", size_bytes: 2048 }],
      }),
    },
    {
      id: "appr_unk",
      type: "unknown_resolve",
      status: "pending",
      project_id: "proj_1",
      task_id: "t1",
      attempt_id: "att_1",
      payload_json: JSON.stringify({ reason: "lost connection after launch" }),
    },
  ],
  artifacts: [],
};

const SAMPLE_PANELS = {
  panels: [
    { host_id: "core-a", host_name: "desktop-a", address: "t1", name: "lead", state: "live", osc_state: "idle", cwd: "/work" },
    { host_id: "core-b", host_name: "node-b", hc_machine_name: "nodeb", address: "t3", name: "trainer", state: "live", osc_state: "blocked", osc_message: "Approve GPU script?", cwd: "/srv/exp" },
  ],
  panel_calls: SAMPLE_SNAPSHOT.panel_calls,
};

test("checking() mode performs zero side effects", () => {
  let called = false;
  const ctrl = createModController({
    checking: () => true,
    exec: () => {
      called = true;
    },
  });
  assert.equal(ctrl.isChecking, true);
  assert.equal(called, false);
});

test("snapshot, ExecResult unwrapping, panel_call_blocked card, space filter, and offline write lockout", async () => {
  let failExec = false;
  const calls = [];
  const ctrl = createModController({
    checking: () => false,
    // Simulate real herdr-app ExecResult ({ code, stdout, stderr })!
    exec: async (bin, args) => {
      calls.push([bin, args]);
      if (failExec) return { code: 1, stdout: "", stderr: "coordinator unreachable" };
      if (args[1] === "snapshot") return { code: 0, stdout: JSON.stringify(SAMPLE_SNAPSHOT), stderr: "" };
      if (args[1] === "panels") return { code: 0, stdout: JSON.stringify(SAMPLE_PANELS), stderr: "" };
      if (args[1] === "events") return { code: 0, stdout: JSON.stringify({ events: [{ seq: 43, type: "task.updated" }], latest_seq: 43 }), stderr: "" };
      if (args[1] === "action") return { code: 0, stdout: JSON.stringify({ ok: true, replayed: false, result: { text: "screen ok" } }), stderr: "" };
      throw new Error("unexpected args");
    },
  });

  const vm = await ctrl.refresh();
  assert.equal(vm.online, true);
  assert.equal(vm.lastSeq, 42);
  assert.equal(vm.writesEnabled, true);
  assert.equal(vm.panelCount, 2);
  // 1 OSC question + 1 blocked panel_call + 4 pending approvals = 6 cards
  assert.equal(vm.inboxCount, 6);
  assert.deepEqual(
    vm.cards.map((c) => c.category),
    ["question", "panel_call_blocked", "plan_approval", "busy_exception", "transfer_approval", "unknown"]
  );

  // Switching Space only filters tasks; global inbox remains intact.
  ctrl.setSpaceFilter("proj_1");
  const filteredVm = ctrl.getViewModel();
  assert.equal(filteredVm.tasks.length, 1);
  assert.equal(filteredVm.inboxCount, 6);

  // Test panel read, send, handoff, and auto-reply call actions.
  const readRes = await ctrl.readPanel("core-b", "t3", 60);
  assert.equal(readRes.ok, true);
  assert.equal(ctrl.getViewModel().panelPreviews["core-b:t3"].text, "screen ok");

  const sendRes = await ctrl.sendPanel({ host_id: "core-b", terminal: "t3", text: "status?", if: "idle" });
  assert.equal(sendRes.ok, true);

  const callRes = await ctrl.callPanel({
    source_host_id: "core-a",
    source_terminal: "t1",
    target_host_id: "core-b",
    target_terminal: "t3",
    prompt: "summarize loss",
    auto_reply: true,
  });
  assert.equal(callRes.ok, true);

  // Poll events advances cursor and refreshes snapshot.
  await ctrl.tickEvents();
  assert.equal(ctrl.client.lastSeq, 42);

  // Simulate coordinator offline -> banner shows last seq and write actions are strictly disabled.
  failExec = true;
  await ctrl.tickEvents();
  const offlineVm = ctrl.getViewModel();
  assert.equal(offlineVm.online, false);
  assert.equal(offlineVm.writesEnabled, false);
  assert.match(offlineVm.banner, /OFFLINE.*#42/);

  const planCard = offlineVm.cards.find((c) => c.category === "plan_approval");
  const actRes = await ctrl.triggerCardAction(planCard, planCard.actions[0]);
  assert.equal(actRes.ok, false);
  assert.equal(actRes.blockedOffline, true);
});

test("verified terminal and cross-node panel navigation", async () => {
  const ran = [];
  const attempt = { id: "att_1", host_id: "core-b", epoch: 2 };

  // 1. Unbound host -> refuses blindly guessing and asks to rebind.
  const unbound = await navigateToAttempt({
    attempt,
    hostBindings: {},
    hcFn: async () => {
      throw new Error("should not call hc when unbound");
    },
    runFn: async () => {},
  });
  assert.equal(unbound.ok, false);
  assert.equal(unbound.requiresRebind, true);

  // 2. Open pane -> calls pane.focus after verifying cohere.attempt & cohere.epoch labels (with ExecResult shape).
  const focused = await navigateToAttempt({
    attempt,
    hostBindings: { "core-b": "nodeb" },
    openPanes: new Set(["nodeb/t7"]),
    hcFn: async () => ({
      code: 0,
      stdout: JSON.stringify({
        terminals: [{ address: "nodeb/t7", labels: { "cohere.attempt": "att_1", "cohere.epoch": "2" } }],
      }),
      stderr: "",
    }),
    runFn: async (cmd, params) => ran.push([cmd, params]),
  });
  assert.equal(focused.ok, true);
  assert.equal(focused.action, "pane.focus");
  assert.deepEqual(ran[0], ["pane.focus", { terminal: "nodeb/t7" }]);

  // 3. Cross-node panel focus & peek via navigateToPanel.
  const pFocus = await navigateToPanel({
    panel: { host_id: "core-b", address: "t3" },
    hostBindings: { "core-b": "nodeb" },
    openPanes: new Set(["nodeb/t3"]),
    runFn: async (cmd, params) => ran.push([cmd, params]),
  });
  assert.equal(pFocus.ok, true);
  assert.equal(pFocus.action, "pane.focus");
  assert.deepEqual(ran[1], ["pane.focus", { terminal: "nodeb/t3" }]);

  // 4. Epoch mismatch -> refuses to jump!
  const mismatch = await navigateToAttempt({
    attempt,
    hostBindings: { "core-b": "nodeb" },
    hcFn: async () =>
      JSON.stringify({
        terminals: [{ address: "nodeb/t7", labels: { "cohere.attempt": "att_1", "cohere.epoch": "1" } }],
      }),
    runFn: async () => {
      throw new Error("must not jump on epoch mismatch");
    },
  });
  assert.equal(mismatch.ok, false);
  assert.equal(mismatch.status, "mismatch");
});

test("cluster mode banner and degraded no-quorum read-only lockout", async () => {
  let clusterStatus = {
    mode: "cluster",
    node_id: "b1",
    role: "leader",
    has_quorum: true,
    leader_id: "b1",
    peers: [{ node_id: "b1" }, { node_id: "b2" }, { node_id: "b3", witness: true }],
  };
  const ctrl = createModController({
    checking: () => false,
    exec: async (_bin, args) => {
      if (args[1] === "snapshot") {
        return JSON.stringify({ ...SAMPLE_SNAPSHOT, cluster_status: clusterStatus });
      }
      if (args[1] === "panels") {
        return JSON.stringify({ ...SAMPLE_PANELS, cluster_status: clusterStatus });
      }
      throw new Error("unexpected exec");
    },
  });

  const healthy = await ctrl.refresh();
  assert.equal(healthy.writesEnabled, true);
  assert.match(healthy.banner, /Cluster · Leader b1 · 3 peers/);

  // Lose quorum -> reads still work, writes strictly disabled!
  clusterStatus = { mode: "cluster", node_id: "b2", role: "follower", has_quorum: false, leader_id: "" };
  const degraded = await ctrl.refresh();
  assert.equal(degraded.online, true);
  assert.equal(degraded.hasQuorum, false);
  assert.equal(degraded.writesEnabled, false);
  assert.match(degraded.banner, /DEGRADED · No Quorum/);

  const planCard = degraded.cards.find((c) => c.category === "plan_approval");
  assert.equal(planCard.actionsDisabled, true);
  const res = await ctrl.triggerCardAction(planCard, planCard.actions[0]);
  assert.equal(res.ok, false);
  assert.equal(res.blockedNoQuorum, true);
});

test("renameHost and renamePanel invoke host.configure and panel.rename and update selectedSource", async () => {
  const actions = [];
  const ctrl = createModController({
    checking: () => false,
    exec: async (_bin, args) => {
      if (args[1] === "snapshot") return { code: 0, stdout: JSON.stringify(SAMPLE_SNAPSHOT), stderr: "" };
      if (args[1] === "panels") return { code: 0, stdout: JSON.stringify(SAMPLE_PANELS), stderr: "" };
      if (args[1] === "action") {
        const actionIdx = args.indexOf("--action");
        const payloadIdx = args.indexOf("--payload");
        actions.push({
          action: args[actionIdx + 1],
          payload: JSON.parse(args[payloadIdx + 1]),
        });
        return { code: 0, stdout: JSON.stringify({ ok: true, result: { ok: true } }), stderr: "" };
      }
      throw new Error("unexpected args");
    },
  });

  await ctrl.refresh();
  ctrl.setSourcePanel({ host_id: "core-a", host_name: "desktop-a", address: "t1", name: "lead" });

  // Empty host name rejected locally before exec.
  const emptyHost = await ctrl.renameHost("core-a", "   ");
  assert.equal(emptyHost.ok, false);
  assert.equal(actions.length, 0);

  // Valid host rename dispatches host.configure and updates selectedSource.host_name.
  const hostRes = await ctrl.renameHost("core-a", "mac-studio");
  assert.equal(hostRes.ok, true);
  assert.deepEqual(actions[0], { action: "host.configure", payload: { host_id: "core-a", name: "mac-studio" } });
  assert.equal(ctrl.getViewModel().selectedSource.host_name, "mac-studio");

  // Live panel rename dispatches panel.rename and updates selectedSource.name.
  const panelRes = await ctrl.renamePanel("core-a", "t1", "lead-v2");
  assert.equal(panelRes.ok, true);
  assert.deepEqual(actions[1], { action: "panel.rename", payload: { host_id: "core-a", terminal: "t1", name: "lead-v2" } });
  assert.equal(ctrl.getViewModel().selectedSource.name, "lead-v2");

  // Empty panel name clears custom label override.
  const clearRes = await ctrl.renamePanel("core-a", "t1", "");
  assert.equal(clearRes.ok, true);
  assert.deepEqual(actions[2], { action: "panel.rename", payload: { host_id: "core-a", terminal: "t1", name: "" } });
  assert.equal(ctrl.getViewModel().selectedSource.name, "");
});

test("groupPanelsByAttention orders groups by human attention urgency and sorts naturally within groups", () => {
  const mixed = [
    { host_id: "h1", host_name: "gpu.pve", address: "t38", state: "live", osc_state: "" },
    { host_id: "h1", host_name: "gpu.pve", address: "t10", state: "live", osc_state: "idle" },
    { host_id: "h1", host_name: "gpu.pve", address: "t2", state: "live", osc_state: "idle" },
    { host_id: "h1", host_name: "gpu.pve", address: "t30", state: "live", osc_state: "working" },
    { host_id: "h1", host_name: "gpu.pve", address: "t35", state: "live", osc_state: "done" },
    { host_id: "h1", host_name: "gpu.pve", address: "t34", state: "live", osc_state: "done" },
    { host_id: "h1", host_name: "gpu.pve", address: "t99", state: "live", osc_state: "error" },
    { host_id: "h1", host_name: "gpu.pve", address: "t12", state: "live", osc_state: "blocked" },
    { host_id: "h1", host_name: "gpu.pve", address: "t1", state: "finished", osc_state: "done" },
  ];

  const groups = groupPanelsByAttention(mixed);
  assert.deepEqual(
    groups.map((g) => g.id),
    ["needs_attention", "done", "working", "idle", "live", "finished"]
  );
  assert.deepEqual(
    groups[0].panels.map((p) => p.address),
    ["t12", "t99"] // blocked before error
  );
  assert.deepEqual(
    groups[1].panels.map((p) => p.address),
    ["t34", "t35"]
  );
  assert.deepEqual(
    groups[3].panels.map((p) => p.address),
    ["t2", "t10"] // natural numeric sort
  );
  assert.deepEqual(
    groups[5].panels.map((p) => p.address),
    ["t1"] // finished state overrides stale osc_state
  );
});

test("tickEvents triggers full snapshot+panel refresh on offline recovery and leader switch even without new seq", async () => {
  let fail = false;
  let leaderId = "b1";
  let snapshotCount = 0;
  let panelsCount = 0;
  const ctrl = createModController({
    checking: () => false,
    exec: async (_bin, args) => {
      if (fail) return { code: 1, stdout: "", stderr: "dial tcp 100.106.69.28:7420: connect: connection refused" };
      const cst = { mode: "cluster", has_quorum: true, leader_id: leaderId, peers: [{ node_id: "b1" }, { node_id: "b2" }, { node_id: "b3" }] };
      if (args[1] === "snapshot") {
        snapshotCount++;
        return { code: 0, stdout: JSON.stringify({ ...SAMPLE_SNAPSHOT, cluster_status: cst }), stderr: "" };
      }
      if (args[1] === "panels") {
        panelsCount++;
        return { code: 0, stdout: JSON.stringify({ ...SAMPLE_PANELS, cluster_status: cst }), stderr: "" };
      }
      if (args[1] === "events") {
        return { code: 0, stdout: JSON.stringify({ events: [], latest_seq: 42, cluster_status: cst }), stderr: "" };
      }
      throw new Error("unexpected args");
    },
  });

  await ctrl.refresh();
  assert.equal(snapshotCount, 1);
  assert.equal(panelsCount, 1);

  // Leader fails over to b2 without advancing seq -> tickEvents must refresh snapshot & panels.
  leaderId = "b2";
  const switched = await ctrl.tickEvents();
  assert.equal(switched.online, true);
  assert.match(switched.banner, /Leader b2/);
  assert.equal(snapshotCount, 2);
  assert.equal(panelsCount, 2);

  // Go offline -> exposes lastError; recover -> triggers full refresh even with same seq.
  fail = true;
  const off = await ctrl.tickEvents();
  assert.equal(off.online, false);
  assert.match(off.lastError, /connection refused/);

  fail = false;
  const back = await ctrl.tickEvents();
  assert.equal(back.online, true);
  assert.equal(back.lastError, null);
  assert.equal(snapshotCount, 3);
  assert.equal(panelsCount, 3);
});

test("configureHost updates ephemeral/schedule_mode and connectLocalWorker spawns cohere-hc worker idempotently", async () => {
  const hcCalls = [];
  const execActions = [];
  let workerExists = false;
  const ctrl = createModController({
    checking: () => false,
    hc: async (args) => {
      hcCalls.push(args);
      if (args[0] === "ls") {
        return { code: 0, stdout: JSON.stringify({ terminals: workerExists ? [{ address: "t9", state: "live" }] : [] }), stderr: "" };
      }
      if (args[0] === "run") {
        workerExists = true;
        return { code: 0, stdout: "t9\n", stderr: "" };
      }
      return { code: 0, stdout: "", stderr: "" };
    },
    exec: async (_bin, args) => {
      if (args[1] === "snapshot") return { code: 0, stdout: JSON.stringify(SAMPLE_SNAPSHOT), stderr: "" };
      if (args[1] === "panels") return { code: 0, stdout: JSON.stringify(SAMPLE_PANELS), stderr: "" };
      if (args[1] === "action") {
        const ai = args.indexOf("--action");
        const pi = args.indexOf("--payload");
        execActions.push({ action: args[ai + 1], payload: JSON.parse(args[pi + 1]) });
        return { code: 0, stdout: JSON.stringify({ ok: true }), stderr: "" };
      }
      throw new Error("unexpected args");
    },
  });

  await ctrl.refresh();
  ctrl.setLocalCoreId("core-mac");
  assert.equal(ctrl.getViewModel().localHostOnline, false);

  const cfgRes = await ctrl.configureHost("core-a", { ephemeral: true, schedule_mode: "overflow" });
  assert.equal(cfgRes.ok, true);
  assert.deepEqual(execActions[0], {
    action: "host.configure",
    payload: { host_id: "core-a", ephemeral: true, schedule_mode: "overflow" },
  });

  // Temporarily disable globalThis.setTimeout just like herdr-app's gpui-shell runtime.
  const origSetTimeout = globalThis.setTimeout;
  const slept = [];
  globalThis.setTimeout = () => {
    throw new Error("`setTimeout` is not available in the shell: use cx.timer.after(ms, callback)");
  };
  try {
    // First connect spawns worker detached with --bg, --no-parent, --outlive-parent, and cohere.worker=1.
    const c1 = await ctrl.connectLocalWorker({
      sleep: async (ms) => {
        slept.push(ms);
      },
    });
    assert.equal(c1.ok, true);
    assert.equal(c1.alreadyRunning, false);
    assert.equal(slept.length, 5);
    assert.ok(slept.every((ms) => ms === 400));
    assert.ok(
      hcCalls.some(
        (a) =>
          a[0] === "run" &&
          a.includes("--bg") &&
          a.includes("--no-parent") &&
          a.includes("--outlive-parent") &&
          a.includes("cohere.worker=1") &&
          a.some((tok) => tok.includes("cohere-hc worker"))
      )
    );

    // Second connect sees existing live worker and does NOT spawn a duplicate (works even without sleep helper).
    const runCountBefore = hcCalls.filter((a) => a[0] === "run").length;
    const c2 = await ctrl.connectLocalWorker();
    assert.equal(c2.ok, true);
    assert.equal(c2.alreadyRunning, true);
    assert.equal(hcCalls.filter((a) => a[0] === "run").length, runCountBefore);
  } finally {
    globalThis.setTimeout = origSetTimeout;
  }
});

test("ui_helpers classifies agent brands, host kinds, paths, cluster pills, host summaries, and filters", () => {
  // withAlpha handles #rgb, #rrggbb, proportional scaling for 8-digit #rrggbbaa, and invalid fallback
  assert.equal(withAlpha("#fff", "22"), "#ffffff22");
  assert.equal(withAlpha("#38BDF8", "1a"), "#38bdf81a");
  assert.equal(withAlpha("#38BDF8FF", "33"), "#38bdf833");
  assert.equal(withAlpha("#ffffff14", "88"), "#ffffff0b");
  assert.equal(withAlpha("transparent", "44", "#112233"), "#11223344");

  // dynamic theme & layout divider color resolution
  const defBorders = resolveThemeBorders({ border: "#ffffff14", input: "#ffffff24", accent: "#a7b4c6" }, null);
  assert.equal(defBorders.line, "#ffffff14");
  assert.equal(defBorders.card, "#ffffff14");
  assert.equal(defBorders.hairline, "#ffffff0b");
  assert.equal(defBorders.activeNeutralBorder, "#ffffff24");
  assert.equal(defBorders.activeUnderline, "#a7b4c6");
  const layoutBorders = resolveThemeBorders(
    { border: "#ffffff14", custom_div: "#2a2d34" },
    { divider: { width: 1, color: "custom_div" } }
  );
  assert.equal(layoutBorders.line, "#2a2d34");
  assert.equal(layoutBorders.card, "#2a2d34");

  // deterministic host dot color
  assert.equal(hostDotColor("gpu.pve"), hostDotColor("gpu.pve"));
  assert.match(hostDotColor("gpu.pve"), /^#[0-9A-Fa-f]{6}$/);

  // agent brand detection via foreground_name, liveMeta, argv, and title
  assert.equal(classifyAgentBrand({ foreground_name: "agy", argv: ["bash"] }).id, "antigravity");
  assert.equal(classifyAgentBrand({ argv: ["zsh"] }, { app: "claude-code" }).id, "claude");
  assert.equal(classifyAgentBrand({ foreground_argv: ["codex", "--no-daemon"] }).id, "codex");
  assert.equal(classifyAgentBrand({ title: "gemini chat" }).id, "gemini");
  assert.equal(classifyAgentBrand({ foreground_name: "pi" }).id, "pi");
  assert.equal(classifyAgentBrand({ argv: ["cohere-worker"] }).id, "cohere");
  assert.equal(classifyAgentBrand({ argv: ["bash"], foreground_name: "bash" }).id, "terminal");

  // host kind classification
  assert.equal(classifyHostKind({ name: "liuks-macbook-pro", ephemeral: true, transport_mode: "reverse_hc" }).kind, "macos");
  assert.equal(classifyHostKind({ name: "gpu.pve", total_resources: { gpu: 2 } }).kind, "gpu");
  assert.equal(classifyHostKind({ name: "hz1" }).kind, "linux");

  // title & status formatting
  assert.equal(formatPanelTitle({ name: "reviewer", title: "ignored" }), "reviewer");
  assert.equal(formatPanelTitle({ title: "Fix login bug — zsh", address: "t5" }), "Fix login bug");
  assert.equal(formatPanelTitle({ address: "t9" }, classifyAgentBrand({ foreground_name: "pi" })), "Pi");
  assert.equal(formatStatusLabel({ state: "live", osc_state: "blocked" }), "待确认");
  assert.equal(formatStatusLabel({ state: "live", osc_state: "working" }), "运行中");
  assert.equal(formatStatusLabel({ state: "live", osc_state: "done" }), "已完成");
  assert.equal(formatStatusLabel({ state: "finished", osc_state: "done" }), "已结束");

  // compact path & transport label
  assert.equal(formatCompactPath("/Users/liuk/src/cohere-hc", "/Users/liuk"), "~/src/cohere-hc");
  assert.equal(formatCompactPath("/home/liuk", "/home/liuk"), "~");
  assert.equal(formatCompactPath("/home/alice/work/app"), "~/work/app");
  assert.equal(formatTransportLabel({ transport_mode: "reverse_hc" }), "反向桥接");
  assert.equal(formatTransportLabel({ transport_mode: "ssh_hc", ssh_port: 22007 }), "SSH :22007");
  assert.equal(formatTransportLabel({ transport_mode: "local_hc" }), "本机直连");

  // cluster pill
  assert.deepEqual(formatClusterPill({ online: false }), { text: "离线", state: "offline" });
  assert.deepEqual(formatClusterPill({ online: true, hasQuorum: false }), { text: "无多数派 · 只读", state: "degraded" });
  assert.deepEqual(
    formatClusterPill({ online: true, hasQuorum: true, clusterStatus: { mode: "cluster", leader_id: "hz1", peers: [{}, {}, {}] } }),
    { text: "Leader hz1 · 3 节点", state: "online" }
  );

  // host summary & filterPanelGroups
  const host = {
    id: "core-gpu",
    name: "gpu.pve",
    online: true,
    total_resources: { slots: 4, cpu: 16, gpu: 2, memory_mb: 65536 },
    used_resources: { slots: 2, cpu: 8, gpu: 1, memory_mb: 32768 },
  };
  const panels = [
    { host_id: "core-gpu", address: "t1", state: "live", osc_state: "working", foreground_name: "agy" },
    { host_id: "core-gpu", address: "t2", state: "live", osc_state: "done", foreground_name: "agy" },
    { host_id: "core-gpu", address: "t3", state: "live", osc_state: "blocked", argv: ["claude"] },
    { host_id: "core-mac", address: "t4", state: "live", osc_state: "working", argv: ["pi"] },
  ];
  const summary = summarizeHostActivity(host, panels, { rtt_report: { target_rtts: { "core-gpu": 12.4 } } });
  assert.equal(summary.totalPanels, 3);
  assert.equal(summary.workingCount, 1);
  assert.equal(summary.doneCount, 1);
  assert.equal(summary.blockedCount, 1);
  assert.equal(summary.rttMs, 12);
  assert.equal(summary.slotPct, 50);
  assert.equal(summary.gpuPct, 50);
  assert.equal(summary.brandBreakdown[0].id, "antigravity");
  assert.equal(summary.brandBreakdown[0].count, 2);

  const grouped = groupPanelsByAttention(panels);
  const filteredAll = filterPanelGroups(grouped, "all", "core-gpu");
  assert.equal(filteredAll.counts.all, 3);
  assert.equal(filteredAll.counts.attention, 1);
  assert.equal(filteredAll.counts.working, 1);
  assert.equal(filteredAll.counts.done, 1);
  const filteredWork = filterPanelGroups(grouped, "working", "");
  assert.equal(filteredWork.groups.length, 1);
  assert.equal(filteredWork.groups[0].panels.length, 2);
});

test("controller filters out leaked cross-machine mirror panels on non-hc_machine hosts", async () => {
  const ctrl = createModController({
    checking: () => false,
    exec: async (_bin, args) => {
      if (args[1] === "snapshot") return { code: 0, stdout: JSON.stringify(SAMPLE_SNAPSHOT), stderr: "" };
      if (args[1] === "panels") {
        return {
          code: 0,
          stdout: JSON.stringify({
            panels: [
              { host_id: "core-mac", host_name: "mac", address: "t1", state: "live", osc_state: "idle" },
              { host_id: "core-mac", host_name: "mac", address: "10.140.109.159/t30", state: "live", osc_state: "working" },
              { host_id: "core-b", host_name: "node-b", hc_machine_name: "nodeb", address: "nodeb/t3", state: "live", osc_state: "working" },
            ],
            panel_calls: [],
          }),
          stderr: "",
        };
      }
      throw new Error("unexpected args");
    },
  });
  const vm = await ctrl.refresh();
  assert.deepEqual(
    vm.panels.map((p) => p.address),
    ["nodeb/t3", "t1"]
  );
  assert.equal(vm.panelCount, 2);
});

test("isLightTheme and shouldShowAppSettingsButton handle dark/light themes and exclusive layouts", () => {
  assert.equal(isLightHexColor("#1F2126"), false);
  assert.equal(isLightHexColor("#E5B48C"), true);
  assert.equal(isLightHexColor("#FFFFFF"), true);
  assert.equal(isLightTheme({ surface: "#1F2126", canvas: "#16181C" }), false);
  assert.equal(isLightTheme({ surface: "#FFFFFF", canvas: "#F5F5F4" }), true);

  const cohereLayout = {
    title: "Cohere HC",
    type: "row",
    children: [
      { id: "cohere-hc", content: { mod: "cohere-hc" } },
      { id: "work", type: "column", children: [{ content: { mod: "tabs" } }] },
    ],
  };
  const mainLayout = {
    title: "Herdr",
    type: "row",
    children: [
      { id: "cohere-hc", content: { mod: "cohere-hc" } },
      { id: "work", type: "column", children: [{ content: { mod: "tabs" } }] },
    ],
  };
  const mainEditedNoTitle = {
    type: "row",
    children: [
      { id: "cohere-hc", content: { mod: "cohere-hc" } },
      { content: { mod: "tabs" } },
    ],
  };

  assert.equal(isCohereHCLayout("cohere-hc", cohereLayout), true);
  assert.equal(isCohereHCLayout("", { title: "Cohere HC" }), true);
  assert.equal(isCohereHCLayout("cohere-hc", { type: "row", children: [] }), true);
  assert.equal(isCohereHCLayout("my-cohere", { cloned_from: { name: "cohere-hc" } }), true);
  assert.equal(isCohereHCLayout("main", mainLayout), false);
  assert.equal(isCohereHCLayout("main-edited", mainEditedNoTitle), false);
  assert.equal(isCohereHCLayout("cohere-hc", { title: "Herdr" }), false);

  assert.equal(shouldShowAppSettingsButton("cohere-hc", cohereLayout, {}), true);
  assert.equal(shouldShowAppSettingsButton("", { title: "Cohere HC" }, {}), true);
  assert.equal(shouldShowAppSettingsButton("cohere-hc", { type: "row", children: [] }, {}), true);
  assert.equal(shouldShowAppSettingsButton("my-cohere", { cloned_from: { name: "cohere-hc" } }, {}), true);
  assert.equal(shouldShowAppSettingsButton("main", mainLayout, {}), false);
  assert.equal(shouldShowAppSettingsButton("main-edited", mainEditedNoTitle, {}), false);
  assert.equal(shouldShowAppSettingsButton("cohere-hc", { title: "Herdr" }, {}), false);
  assert.equal(shouldShowAppSettingsButton("cohere-hc", cohereLayout, { overlay: "ov1" }), false);
  assert.equal(shouldShowAppSettingsButton("cohere-hc", cohereLayout, { pane: "p1" }), false);

  assert.equal(classifyHostKind({ name: "liuks-macbook-pro", ephemeral: true, transport_mode: "reverse_hc" }).lightBannerBg, "#EEF2FF");
  assert.equal(classifyHostKind({ name: "gpu.pve", total_resources: { gpu: 2 } }).lightBannerBg, "#ECFDF5");
  assert.equal(classifyHostKind({ name: "hz1" }).lightBannerBg, "#FFF7ED");
});

test("i18n detects system locale accurately, supports explicit override, and localizes UI helpers and cards", () => {
  // Primary macOS AppleLanguages parsing (never false-matches secondary language!)
  assert.equal(parseAppleLanguagesFirst('(\n    "en-US",\n    "zh-Hans-US"\n)'), "en-US");
  assert.equal(parseAppleLanguagesFirst('(\n    "zh-Hans-CN",\n    "en-US"\n)'), "zh-Hans-CN");
  assert.equal(parseAppleLanguagesFirst(""), "");

  // Locale normalization
  assert.equal(normalizeLocaleToLang("zh_CN.UTF-8"), "zh");
  assert.equal(normalizeLocaleToLang("zh-Hant-TW"), "zh");
  assert.equal(normalizeLocaleToLang("en_US.UTF-8"), "en");
  assert.equal(normalizeLocaleToLang("en-CN"), "en");
  assert.equal(normalizeLocaleToLang("ja-JP"), "en");
  assert.equal(normalizeLocaleToLang("C"), null);
  assert.equal(normalizeLocaleToLang("C.UTF-8"), null);
  assert.equal(normalizeLocaleToLang("POSIX"), null);
  assert.equal(normalizeLocaleToLang(""), null);

  // Override precedence
  assert.equal(resolveEffectiveLang({ pref: "system", systemLang: "zh-Hans-CN", intlLocale: "en-US" }), "zh");
  assert.equal(resolveEffectiveLang({ pref: "system", systemLang: "en-US", intlLocale: "zh-CN" }), "en");
  assert.equal(resolveEffectiveLang({ pref: "system", systemLang: "C", intlLocale: "zh-CN" }), "zh");
  assert.equal(resolveEffectiveLang({ pref: "en", systemLang: "zh-Hans-CN" }), "en");
  assert.equal(resolveEffectiveLang({ pref: "zh", systemLang: "en-US" }), "zh");

  // English vs Chinese helpers
  assert.equal(formatStatusLabel({ state: "live", osc_state: "working" }, "en"), "Working");
  assert.equal(formatStatusLabel({ state: "live", osc_state: "blocked" }, "en"), "Blocked");
  assert.equal(formatStatusLabel({ state: "live", osc_state: "done" }, "en"), "Done");
  assert.equal(formatTransportLabel({ transport_mode: "reverse_hc" }, "en"), "Reverse Bridge");
  assert.equal(formatTransportLabel({ transport_mode: "ssh_hc", ssh_port: 22007 }, "en"), "SSH :22007");
  assert.equal(formatTransportLabel({ transport_mode: "local_hc" }, "en"), "Local Core");
  assert.equal(formatClusterPill({ online: false }, "en").text, "Offline");
  assert.equal(formatClusterPill({ online: true, hasQuorum: false }, "en").text, "No Quorum · Read-Only");
  assert.equal(
    formatClusterPill(
      { online: true, hasQuorum: true, clusterStatus: { mode: "cluster", leader_id: "b1", peers: [{}, {}, {}] } },
      "en"
    ).text,
    "Leader b1 · 3 peers"
  );
  assert.equal(tr("en", "tab_panels"), "Sessions");
  assert.equal(tr("zh", "tab_panels"), "会话");

  // Approval cards localized in both zh & en
  const zhCards = buildApprovalCards(SAMPLE_SNAPSHOT, true, "zh");
  const enCards = buildApprovalCards(SAMPLE_SNAPSHOT, true, "en");
  assert.match(zhCards.find((c) => c.category === "plan_approval").title, /审批计划/);
  assert.match(enCards.find((c) => c.category === "plan_approval").title, /Approve Plan/);
  assert.equal(zhCards.find((c) => c.category === "question").actions[0].label, "跳转到终端");
  assert.equal(enCards.find((c) => c.category === "question").actions[0].label, "Jump to Terminal (Focus/Peek)");
});

test("multi-agent brand detection, parseCommandArgv, and patchCohereBlockWindowDrag", () => {
  // Known new CLIs
  assert.equal(classifyAgentBrand({ argv: ["grok"] }).id, "grok");
  assert.equal(classifyAgentBrand({ argv: ["copilot"] }).id, "copilot");
  assert.equal(classifyAgentBrand({ argv: ["opencode"] }).id, "opencode");
  assert.equal(classifyAgentBrand({ argv: ["cursor-agent"] }).id, "cursor");
  assert.equal(classifyAgentBrand({ argv: ["aider"] }).id, "aider");
  assert.equal(classifyAgentBrand({ argv: ["amp"] }).id, "amp");

  // Unknown custom agent reporting OSC 7501 status -> custom agent tile (not plain terminal)
  const customBrand = classifyAgentBrand({ argv: ["/opt/bin/qwen-code"], osc_state: "working" }, null, "en");
  assert.equal(customBrand.id, "custom");
  assert.equal(customBrand.label, "qwen-code");

  // Plain zsh shell without OSC status -> terminal
  assert.equal(classifyAgentBrand({ argv: ["zsh"] }, null, "en").id, "terminal");

  // Quote-aware custom command parser
  assert.deepEqual(parseCommandArgv(`grok -m "grok-4 latest" --dir '/tmp/my dir'`), [
    "grok",
    "-m",
    "grok-4 latest",
    "--dir",
    "/tmp/my dir",
  ]);
  assert.deepEqual(parseCommandArgv(`my\\ agent --flag`), ["my agent", "--flag"]);
  assert.deepEqual(parseCommandArgv("   "), []);

  // Personal borderless layout patching (herdr-t3)
  const t3Layout = {
    id: "root",
    titlebar: "none",
    type: "row",
    children: [
      { id: "cohere-hc", type: "block", content: { mod: "cohere-hc" } },
      { id: "work", type: "block", content: { tab: "active" } },
    ],
    floating: [{ id: "float-chc", content: { mod: "cohere-hc" } }],
  };
  const patched = patchCohereBlockWindowDrag(t3Layout, "herdr-t3");
  assert.ok(patched);
  assert.equal(patched.children[0].window_drag, true);
  assert.equal(patched.floating[0].window_drag, undefined);
  assert.equal(t3Layout.children[0].window_drag, undefined); // original not mutated
  assert.equal(patchCohereBlockWindowDrag(patched, "herdr-t3"), null); // idempotent

  // Shipped read-only layouts & empty names are untouched
  assert.equal(patchCohereBlockWindowDrag(t3Layout, "main"), null);
  assert.equal(patchCohereBlockWindowDrag(t3Layout, "terminals"), null);
  assert.equal(patchCohereBlockWindowDrag(t3Layout, "win98"), null);
  assert.equal(patchCohereBlockWindowDrag(t3Layout, ""), null);
});

test("needsCohereBlockWindowDrag and syncPersonalLayoutWindowDragFile patch herdr-t3.json safely with optimistic retry and fallback", async () => {
  const realisticT3 = {
    id: "root",
    cloned_from: { name: "main", version: "0.1.10" },
    type: "row",
    preview: "layouts/herdr-t3.svg",
    options: {
      after_away: {
        kind: "choice",
        label: "After putting away",
        default: "home",
        choices: [
          { value: "home", label: "Home" },
          { value: "next", label: "Next card" },
        ],
      },
    },
    titlebar: "none",
    traffic_lights: [16, 12],
    floating: [{ id: "float-chc", content: { mod: "cohere-hc" } }],
    children: [
      { id: "cohere-hc", type: "block", size: { px: 340 }, content: { mod: "cohere-hc" } },
      {
        id: "sidebar",
        type: "column",
        min: 208,
        children: [{ id: "brand", type: "block", size: { px: 40 }, window_drag: true, content: { mod: "t3-chrome" } }],
      },
    ],
  };

  assert.equal(needsCohereBlockWindowDrag(realisticT3, "herdr-t3"), true);
  assert.equal(needsCohereBlockWindowDrag(realisticT3, "main"), false);
  assert.equal(needsCohereBlockWindowDrag(realisticT3, ""), false);

  // 1. Patches disk file and preserves cloned_from, options, traffic_lights, sidebar.min, and floating.
  const files = new Map([["/mock-home/.config/herdr-app/layouts/herdr-t3.json", JSON.stringify(realisticT3, null, 2)]]);
  const writes = [];
  const commands = [];
  const res1 = await syncPersonalLayoutWindowDragFile({
    activeLayoutName: "herdr-t3",
    appHomeDir: "/mock-home/.config/herdr-app/",
    readTextFile: async (p) => files.get(p) ?? null,
    writeTextFile: async (p, text, expected) => {
      assert.equal(files.get(p), expected);
      files.set(p, text);
      writes.push({ p, text });
    },
    getLiveLayout: () => realisticT3,
    runCommand: (cmd, args) => commands.push({ cmd, args }),
  });
  assert.deepEqual(res1, {
    patched: true,
    method: "file",
    filePath: "/mock-home/.config/herdr-app/layouts/herdr-t3.json",
  });
  assert.equal(writes.length, 1);
  assert.equal(commands.length, 0);

  const writtenText = writes[0].text;
  const parsed = JSON.parse(writtenText);
  assert.equal(parsed.children[0].window_drag, true);
  assert.equal(parsed.floating[0].window_drag, undefined);
  assert.deepEqual(parsed.cloned_from, realisticT3.cloned_from);
  assert.deepEqual(parsed.options, realisticT3.options);
  assert.deepEqual(parsed.traffic_lights, [16, 12]);
  assert.equal(needsCohereBlockWindowDrag(parsed, "herdr-t3"), false);

  // Verify t3-chrome's exact regex replacements still round-trip cleanly on our serialized output.
  const expectedLights = JSON.parse(writtenText);
  expectedLights.traffic_lights = [16, 14.5];
  const afterLights = writtenText.replace(
    /("traffic_lights"\s*:\s*)\[[^\]]*\]/,
    (_match, key) => key + JSON.stringify(expectedLights.traffic_lights)
  );
  assert.equal(JSON.stringify(JSON.parse(afterLights)), JSON.stringify(expectedLights));

  const expectedMin = JSON.parse(afterLights);
  expectedMin.children[1].min = 232;
  const wantMinJson = JSON.stringify(expectedMin);
  let matchedMin = null;
  for (const m of afterLights.matchAll(/("min"\s*:\s*)-?\d+(?:\.\d+)?/g)) {
    const tried = afterLights.slice(0, m.index) + m[1] + 232 + afterLights.slice(m.index + m[0].length);
    if (JSON.stringify(JSON.parse(tried)) === wantMinJson) {
      matchedMin = tried;
      break;
    }
  }
  assert.ok(matchedMin, "t3-chrome min regex replacement must match cleanly");

  // 2. Second call is idempotent (no-op write).
  const res2 = await syncPersonalLayoutWindowDragFile({
    activeLayoutName: "herdr-t3",
    appHomeDir: "/mock-home/.config/herdr-app",
    readTextFile: async (p) => files.get(p) ?? null,
    writeTextFile: async (p, text) => {
      writes.push({ p, text });
    },
    getLiveLayout: () => parsed,
    runCommand: (cmd, args) => commands.push({ cmd, args }),
  });
  assert.equal(res2.patched, false);
  assert.equal(res2.method, "already_set");
  assert.equal(writes.length, 1);

  // 3. Optimistic-lock retry on concurrent write conflict (e.g. t3-chrome alignLayout).
  let conflictOnce = true;
  let diskText = JSON.stringify(realisticT3, null, 2);
  let writeAttempts = 0;
  const resRetry = await syncPersonalLayoutWindowDragFile({
    activeLayoutName: "herdr-t3",
    appHomeDir: "/mock-home/.config/herdr-app",
    readTextFile: async () => diskText,
    writeTextFile: async (_p, text, expected) => {
      writeAttempts++;
      if (conflictOnce) {
        conflictOnce = false;
        const concurrent = JSON.parse(diskText);
        concurrent.traffic_lights = [16, 15];
        diskText = JSON.stringify(concurrent, null, 2);
        throw new Error("stale snapshot");
      }
      assert.equal(diskText, expected);
      diskText = text;
    },
  });
  assert.equal(resRetry.patched, true);
  assert.equal(resRetry.method, "file");
  assert.equal(writeAttempts, 2);
  const afterRetry = JSON.parse(diskText);
  assert.deepEqual(afterRetry.traffic_lights, [16, 15]);
  assert.equal(afterRetry.children[0].window_drag, true);

  // 4. Falls back to layout.set when file lacks cohere-hc block (only in live click state).
  const diskWithoutMod = { id: "root", type: "row", children: [{ id: "work", type: "block", content: { tab: "active" } }] };
  const fallbackCmds = [];
  const resFallback1 = await syncPersonalLayoutWindowDragFile({
    activeLayoutName: "herdr-t3",
    appHomeDir: "/mock-home/.config/herdr-app",
    readTextFile: async () => JSON.stringify(diskWithoutMod),
    writeTextFile: async () => {
      throw new Error("should not write disk when block is absent");
    },
    getLiveLayout: () => realisticT3,
    runCommand: (cmd, args) => fallbackCmds.push({ cmd, args }),
  });
  assert.equal(resFallback1.patched, true);
  assert.equal(resFallback1.method, "layout_set");
  assert.equal(fallbackCmds.length, 1);
  assert.equal(fallbackCmds[0].cmd, "layout.set");
  assert.equal(fallbackCmds[0].args.layout.children[0].window_drag, true);

  // 5. Falls back to layout.set when disk already has window_drag: true but live layout() is stale.
  const staleLiveCmds = [];
  const resFallback2 = await syncPersonalLayoutWindowDragFile({
    activeLayoutName: "herdr-t3",
    appHomeDir: "/mock-home/.config/herdr-app",
    readTextFile: async () => JSON.stringify(parsed),
    writeTextFile: async () => {
      throw new Error("should not rewrite disk when already set");
    },
    getLiveLayout: () => realisticT3,
    runCommand: (cmd, args) => staleLiveCmds.push({ cmd, args }),
  });
  assert.equal(resFallback2.patched, true);
  assert.equal(resFallback2.method, "layout_set");
  assert.equal(staleLiveCmds.length, 1);

  // 6. Skips shipped read-only layouts with zero I/O.
  for (const shipped of ["main", "terminals", "win98", ""]) {
    let ioCount = 0;
    const resSkip = await syncPersonalLayoutWindowDragFile({
      activeLayoutName: shipped,
      appHomeDir: "/mock-home/.config/herdr-app",
      readTextFile: async () => {
        ioCount++;
        return null;
      },
      writeTextFile: async () => {
        ioCount++;
      },
      getLiveLayout: () => {
        ioCount++;
        return realisticT3;
      },
      runCommand: () => {
        ioCount++;
      },
    });
    assert.equal(resSkip.patched, false);
    assert.equal(resSkip.method, "skipped_shipped");
    assert.equal(ioCount, 0);
  }
});

test("main.js keeps root free of track_focus hitbox and avoids setTimeout/setInterval across mod JS files", () => {
  const modDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
  const mainSrc = fs.readFileSync(path.join(modDir, "main.js"), "utf8");

  const renderStart = mainSrc.indexOf("  render(cx) {");
  assert.ok(renderStart >= 0, "render(cx) must exist");
  const renderSrc = mainSrc.slice(renderStart);
  const headerCallIdx = renderSrc.indexOf(".child(this.renderHeader(");
  assert.ok(headerCallIdx > 0, "render(cx) must render header");

  const beforeHeader = renderSrc.slice(0, headerCallIdx);
  assert.equal(beforeHeader.includes(".track_focus("), false, "root v_flex must not call .track_focus() above header");
  assert.equal(beforeHeader.includes('.id("cohere-hc-root")'), false, "root v_flex must not hold a stateful root id above header");

  const bodyIdx = renderSrc.indexOf('.id("cohere-hc-body")');
  assert.ok(bodyIdx > headerCallIdx, "cohere-hc-body must appear below header");
  const bodySnippet = renderSrc.slice(bodyIdx, bodyIdx + 120);
  assert.ok(bodySnippet.includes(".track_focus(this.focusHandle)"), "cohere-hc-body must hold track_focus(this.focusHandle)");

  const headerStart = mainSrc.indexOf("  renderHeader(t, vm, lang) {");
  assert.ok(headerStart >= 0);
  const headerSrc = mainSrc.slice(headerStart, mainSrc.indexOf("  renderNotice(", headerStart));
  assert.ok(
    headerSrc.includes("div().w_full().h(32).flex_shrink_0()"),
    "renderHeader must include plain stateless macOS top drag strip"
  );

  // Verify no setTimeout / setInterval anywhere in mod JS files (Herdr gpui-shell forbids them).
  for (const entry of fs.readdirSync(modDir)) {
    if (!entry.endsWith(".js")) continue;
    const content = fs.readFileSync(path.join(modDir, entry), "utf8");
    assert.equal(/\bsetTimeout\s*\(/.test(content), false, `${entry} must not use setTimeout`);
    assert.equal(/\bsetInterval\s*\(/.test(content), false, `${entry} must not use setInterval`);
  }
});

test("resolveDockControlMode, shouldShowClosePanelButton, and Dock/Undock orchestrations match the 5-row layout matrix", async () => {
  const cohereLayout = {
    title: "Cohere HC",
    type: "row",
    children: [
      { id: "cohere-hc", type: "block", window_drag: true, content: { mod: "cohere-hc" } },
      { id: "work", type: "block", content: { tab: "active" } },
    ],
  };
  const mainShippedLayout = {
    title: "Herdr",
    type: "row",
    titlebar: "none",
    traffic_lights: [16, 12],
    children: [
      { id: "sidebar", type: "column", children: [{ id: "spaces", type: "block", content: { mod: "sheet-side" } }] },
      { id: "work", type: "block", content: { tab: "active" } },
    ],
  };
  const mainCohereVisible = {
    title: "Herdr",
    type: "row",
    children: [
      { id: "cohere-hc", type: "block", window_drag: true, content: { mod: "cohere-hc" } },
      { id: "sidebar", type: "column", children: [{ id: "spaces", type: "block", content: { mod: "sheet-side" } }] },
      { id: "work", type: "block", content: { tab: "active" } },
    ],
  };
  const mainCohereHidden = {
    title: "Herdr",
    type: "row",
    children: [
      { id: "cohere-hc", type: "block", window_drag: true, hidden: true, content: { mod: "cohere-hc" } },
      { id: "work", type: "block", content: { tab: "active" } },
    ],
  };
  const mainCohereAncestorHidden = {
    title: "Herdr",
    type: "row",
    children: [
      { id: "side-wrap", type: "column", hidden: true, children: [{ id: "cohere-hc", type: "block", content: { mod: "cohere-hc" } }] },
      { id: "work", type: "block", content: { tab: "active" } },
    ],
  };

  // Row 1: Cohere HC layout, docked left sidebar
  assert.equal(shouldShowAppSettingsButton("cohere-hc", cohereLayout, {}), true);
  assert.equal(resolveDockControlMode("cohere-hc", cohereLayout, {}), null);
  assert.equal(shouldShowClosePanelButton("cohere-hc", cohereLayout, {}), false);

  // Row 2: Cohere HC layout, floating Overlay (Fig. 2)
  assert.equal(shouldShowAppSettingsButton("cohere-hc", cohereLayout, { overlay: "ov-1" }), false);
  assert.equal(resolveDockControlMode("cohere-hc", cohereLayout, { overlay: "ov-1" }), null);
  assert.equal(shouldShowClosePanelButton("cohere-hc", cohereLayout, { overlay: "ov-1" }), true);

  // Row 3: Other layouts (main-cohere / herdr-t3), docked left sidebar itself (no Undock button)
  assert.equal(shouldShowAppSettingsButton("main-cohere", mainCohereVisible, {}), false);
  assert.equal(resolveDockControlMode("main-cohere", mainCohereVisible, {}), null);
  assert.equal(shouldShowClosePanelButton("main-cohere", mainCohereVisible, {}), true);
  assert.equal(resolveDockControlMode("herdr-t3", mainCohereVisible, {}), null);

  // Row 4: Other layouts, Overlay when sidebar absent or hidden (Fig. 1)
  assert.equal(resolveDockControlMode("main", mainShippedLayout, { overlay: "ov-1" }), "dock");
  assert.equal(resolveDockControlMode("", mainShippedLayout, { overlay: "ov-1" }), "dock");
  assert.equal(resolveEffectiveLayoutName("", mainShippedLayout), "main");
  assert.equal(resolveEffectiveLayoutName("", cohereLayout), "cohere-hc");
  assert.equal(resolveDockControlMode("main-cohere", mainCohereHidden, { overlay: "ov-1" }), "dock");
  assert.equal(resolveDockControlMode("main-cohere", mainCohereAncestorHidden, { overlay: "ov-1" }), "dock");
  assert.equal(shouldShowClosePanelButton("main", mainShippedLayout, { overlay: "ov-1" }), true);

  // Row 5: Other layouts, Overlay when left sidebar is already visible
  assert.equal(resolveDockControlMode("main-cohere", mainCohereVisible, { overlay: "ov-1" }), "undock");
  assert.equal(shouldShowAppSettingsButton("main-cohere", mainCohereVisible, { overlay: "ov-1" }), false);
  assert.equal(shouldShowClosePanelButton("main-cohere", mainCohereVisible, { overlay: "ov-1" }), true);

  // Split pane inside a tab
  assert.equal(resolveDockControlMode("main-cohere", mainCohereVisible, { pane: "p1" }), null);
  assert.equal(shouldShowClosePanelButton("cohere-hc", cohereLayout, { pane: "p1" }), true);

  // findCohereSidebarInfo tracks ancestorHidden
  assert.equal(findCohereSidebarInfo(mainCohereAncestorHidden).hidden, true);
  assert.equal(findCohereSidebarInfo(mainCohereAncestorHidden).selfHidden, false);
  assert.equal(findCohereSidebarInfo(mainCohereHidden).selfHidden, true);

  // insertCohereSidebarBlock: row root, column root (preserving root-only keys), and unhide existing
  const insertedRow = insertCohereSidebarBlock(mainShippedLayout);
  assert.equal(insertedRow.children[0].id, "cohere-hc");
  assert.equal(insertedRow.children[0].window_drag, true);
  assert.equal(insertedRow.children[0].size.px, 380);
  assert.equal(insertedRow.children.length, 3);

  const terminalsColumnRoot = {
    id: "root",
    title: "Terminals",
    titlebar: "none",
    options: { compact: { kind: "switch", label: "Compact", default: false } },
    type: "column",
    children: [{ id: "tabs", type: "block", size: { px: 32 }, content: { mod: "tabs" } }],
  };
  const insertedCol = insertCohereSidebarBlock(terminalsColumnRoot);
  assert.equal(insertedCol.type, "row");
  assert.equal(insertedCol.title, "Terminals");
  assert.equal(insertedCol.titlebar, "none");
  assert.deepEqual(insertedCol.options, terminalsColumnRoot.options);
  assert.equal(insertedCol.children[0].id, "cohere-hc");
  assert.equal(insertedCol.children[1].type, "column");
  assert.equal(insertedCol.children[1].title, undefined);

  const revealed = insertCohereSidebarBlock(mainCohereAncestorHidden);
  assert.equal(revealed.children[0].hidden, false);
  assert.equal(revealed.children[0].children[0].hidden, false);
  assert.equal(revealed.children[0].children[0].window_drag, true);

  // dockCohereSidebar Branch A: existing hidden block -> layout.show + closeOverlay
  const cmdsA = [];
  const closedA = [];
  const dockA = await dockCohereSidebar({
    activeLayoutName: "main-cohere",
    liveLayout: mainCohereHidden,
    overlayId: "ov-a",
    runCommand: (cmd, args) => cmdsA.push({ cmd, args }),
    closeOverlay: (id) => closedA.push(id),
  });
  assert.equal(dockA.ok, true);
  assert.equal(dockA.method, "layout_show");
  assert.deepEqual(cmdsA, [{ cmd: "layout.show", args: { id: "cohere-hc" } }]);
  assert.deepEqual(closedA, ["ov-a"]);

  // dockCohereSidebar Branch B: personal layout without block -> writeTextFile + closeOverlay
  const filesB = new Map([["/h/.config/herdr-app/layouts/herdr-t3.json", JSON.stringify(mainShippedLayout, null, 2)]]);
  const closedB = [];
  const dockB = await dockCohereSidebar({
    activeLayoutName: "herdr-t3",
    liveLayout: mainShippedLayout,
    overlayId: "ov-b",
    appHomeDir: "/h/.config/herdr-app",
    readTextFile: async (p) => filesB.get(p) ?? null,
    writeTextFile: async (p, text, expected) => {
      assert.equal(filesB.get(p), expected);
      filesB.set(p, text);
    },
    closeOverlay: (id) => closedB.push(id),
  });
  assert.equal(dockB.ok, true);
  assert.equal(dockB.method, "file_insert");
  assert.equal(JSON.parse(filesB.get("/h/.config/herdr-app/layouts/herdr-t3.json")).children[0].content.mod, "cohere-hc");
  assert.deepEqual(closedB, ["ov-b"]);

  // dockCohereSidebar Branch C: shipped main layout -> copies settings options, writes main-cohere.json, sets pending flag, switches & closes overlay
  const filesC = new Map([
    [
      "/h/.config/herdr-app/settings.json",
      JSON.stringify({ layouts: { main: { pane_gaps: "8", sidebar_button: "rail" } } }, null, 2),
    ],
  ]);
  const cmdsC = [];
  const closedC = [];
  const pendingC = [];
  const dockC = await dockCohereSidebar({
    activeLayoutName: "main",
    liveLayout: mainShippedLayout,
    overlayId: "ov-c",
    appHomeDir: "/h/.config/herdr-app",
    readTextFile: async (p) => filesC.get(p) ?? null,
    writeTextFile: async (p, text, expected) => {
      assert.equal(filesC.get(p) ?? null, expected);
      filesC.set(p, text);
    },
    runCommand: (cmd, args) => cmdsC.push({ cmd, args }),
    closeOverlay: (id) => closedC.push(id),
    setPendingShowDock: (target) => pendingC.push(target),
  });
  assert.equal(dockC.ok, true);
  assert.equal(dockC.method, "clone_and_switch");
  assert.equal(dockC.layoutName, "main-cohere");
  const mainCohereJson = JSON.parse(filesC.get("/h/.config/herdr-app/layouts/main-cohere.json"));
  assert.equal(mainCohereJson.children[0].content.mod, "cohere-hc");
  assert.equal(mainCohereJson.children[0].window_drag, true);
  const updatedSettings = JSON.parse(filesC.get("/h/.config/herdr-app/settings.json"));
  assert.deepEqual(updatedSettings.layouts["main-cohere"], { pane_gaps: "8", sidebar_button: "rail" });
  assert.deepEqual(pendingC, ["main-cohere"]);
  assert.deepEqual(cmdsC, [{ cmd: "layout.switch", args: { name: "main-cohere" } }]);
  assert.deepEqual(closedC, ["ov-c"]);

  // undockCohereSidebar: from docked sidebar without open overlay -> layout.hide + mod.open
  const undockCmds1 = [];
  const u1 = await undockCohereSidebar({
    activeLayoutName: "main-cohere",
    liveLayout: mainCohereVisible,
    isOverlay: false,
    hasOpenOverlay: false,
    runCommand: (cmd, args) => undockCmds1.push({ cmd, args }),
  });
  assert.equal(u1.ok, true);
  assert.equal(u1.openedOverlay, true);
  assert.deepEqual(undockCmds1, [
    { cmd: "layout.hide", args: { id: "cohere-hc" } },
    { cmd: "mod.open", args: { name: "cohere-hc" } },
  ]);

  // undockCohereSidebar: from docked sidebar with overlay already open -> layout.hide only
  const undockCmds2 = [];
  const u2 = await undockCohereSidebar({
    activeLayoutName: "main-cohere",
    liveLayout: mainCohereVisible,
    isOverlay: false,
    hasOpenOverlay: true,
    runCommand: (cmd, args) => undockCmds2.push({ cmd, args }),
  });
  assert.equal(u2.ok, true);
  assert.equal(u2.openedOverlay, false);
  assert.deepEqual(undockCmds2, [{ cmd: "layout.hide", args: { id: "cohere-hc" } }]);

  // undockCohereSidebar: from overlay -> layout.hide only (never layout.switch!)
  const undockCmds3 = [];
  const u3 = await undockCohereSidebar({
    activeLayoutName: "main-cohere",
    liveLayout: mainCohereVisible,
    isOverlay: true,
    hasOpenOverlay: true,
    runCommand: (cmd, args) => undockCmds3.push({ cmd, args }),
  });
  assert.equal(u3.ok, true);
  assert.equal(u3.method, "overlay_hide");
  assert.deepEqual(undockCmds3, [{ cmd: "layout.hide", args: { id: "cohere-hc" } }]);
});

test("refreshOpenPreviews tracks turn/osc_state changes and insertCallReplyToSource sends idle-gated cohere-reply envelope", async () => {
  const calls = [];
  let panelsData = [
    { host_id: "h1", host_name: "gpu.pve", address: "t34", state: "live", osc_state: "working", turn: 10 },
  ];
  let readText = "working line";

  const ctrl = createModController({
    checking: () => false,
    exec: async (_bin, args) => {
      if (args[1] === "snapshot") {
        return { code: 0, stdout: JSON.stringify(SAMPLE_SNAPSHOT), stderr: "" };
      }
      if (args[1] === "panels") {
        return { code: 0, stdout: JSON.stringify({ panels: panelsData, panel_calls: [] }), stderr: "" };
      }
      if (args[1] === "action") {
        const ai = args.indexOf("--action");
        const pi = args.indexOf("--payload");
        const action = args[ai + 1];
        const payload = JSON.parse(args[pi + 1]);
        calls.push({ action, payload });
        if (action === "panel.read") {
          return {
            code: 0,
            stdout: JSON.stringify({
              ok: true,
              result: {
                text: readText,
                osc_state: panelsData[0].osc_state,
                turn: panelsData[0].turn,
              },
            }),
            stderr: "",
          };
        }
        return { code: 0, stdout: JSON.stringify({ ok: true, result: { ok: true } }), stderr: "" };
      }
      throw new Error(`unexpected exec: ${args.join(" ")}`);
    },
  });

  await ctrl.refresh();
  await ctrl.readPanel("h1", "t34", 60);
  assert.equal(ctrl.getViewModel().panelPreviews["h1:t34"].turn, 10);

  // Unchanged turn/osc_state -> no redundant read.
  const r0 = await ctrl.refreshOpenPreviews(new Set(["h1:t34"]));
  assert.deepEqual(r0, []);

  // Turn advances and status becomes done -> automatically refreshes open preview.
  panelsData = [{ host_id: "h1", host_name: "gpu.pve", address: "t34", state: "live", osc_state: "done", turn: 11 }];
  readText = "GPU 2 and GPU 3 free";
  await ctrl.refreshPanels("", false);
  const r1 = await ctrl.refreshOpenPreviews(new Set(["h1:t34"]));
  assert.deepEqual(r1, ["h1:t34"]);
  assert.equal(ctrl.getViewModel().panelPreviews["h1:t34"].text, "GPU 2 and GPU 3 free");

  // insertCallReplyToSource sends a read-only <cohere-reply> envelope strictly with if:"idle".
  ctrl.setSourcePanel({ host_id: "core-a", host_name: "desktop-a", address: "t23", name: "lead" });
  const ins = await ctrl.insertCallReplyToSource({
    id: "pcall_xyz",
    target_host_id: "core-b",
    target_terminal: "t34",
    status: "replied",
    prompt: "Check free GPUs",
    reply_text: "2 GPUs free (GPU 2, GPU 3)",
  });
  assert.equal(ins.ok, true);
  const sendCall = calls.find((c) => c.action === "panel.send");
  assert.ok(sendCall);
  assert.equal(sendCall.payload.host_id, "core-a");
  assert.equal(sendCall.payload.terminal, "t23");
  assert.equal(sendCall.payload.if, "idle");
  assert.match(sendCall.payload.text, /<cohere-reply>/);
  assert.match(sendCall.payload.text, /2 GPUs free \(GPU 2, GPU 3\)/);
  assert.match(sendCall.payload.text, /do not re-execute/i);
});

test("deletePanelCall dispatches panel.call_delete and inboxTotalCount deduplicates blocked calls", async () => {
  const actions = [];
  const snapshotWithReplies = {
    ...SAMPLE_SNAPSHOT,
    panel_calls: [
      ...SAMPLE_SNAPSHOT.panel_calls, // 1 blocked call (already counted in cards as panel_call_blocked)
      {
        id: "pcall_2",
        source_host_id: "core-a",
        source_terminal: "t1",
        target_host_id: "core-b",
        target_terminal: "t34",
        prompt: "Check free GPUs",
        status: "replied",
        reply_text: "2 GPUs free",
      },
    ],
  };

  const ctrl = createModController({
    checking: () => false,
    exec: async (_bin, args) => {
      if (args[1] === "snapshot") {
        return { code: 0, stdout: JSON.stringify(snapshotWithReplies), stderr: "" };
      }
      if (args[1] === "panels") {
        return {
          code: 0,
          stdout: JSON.stringify({ ...SAMPLE_PANELS, panel_calls: snapshotWithReplies.panel_calls }),
          stderr: "",
        };
      }
      if (args[1] === "action") {
        const ai = args.indexOf("--action");
        const pi = args.indexOf("--payload");
        actions.push({
          action: args[ai + 1],
          payload: JSON.parse(args[pi + 1]),
        });
        return { code: 0, stdout: JSON.stringify({ ok: true, result: { id: "pcall_2" } }), stderr: "" };
      }
      throw new Error(`unexpected exec: ${args.join(" ")}`);
    },
  });

  const vm = await ctrl.refresh();
  // Urgent inboxCount stays 6 (1 question + 1 blocked call + 4 pending approvals),
  // while inboxTotalCount adds only the 1 non-blocked call (pcall_2) => 7.
  assert.equal(vm.inboxCount, 6);
  assert.equal(vm.inboxTotalCount, 7);

  const delRes = await ctrl.deletePanelCall("pcall_2", false);
  assert.equal(delRes.ok, true);
  assert.deepEqual(actions[0], {
    action: "panel.call_delete",
    payload: { call_id: "pcall_2", kill_target: false },
  });
  assert.equal(ctrl.getViewModel().lastNotice?.level, "info");
  assert.match(ctrl.getViewModel().lastNotice?.text || "", /pcall_2/);
});

test("summarizeReplyTail preserves ending conclusion and main.js wires ScrollHandle outside render()", () => {
  const sampleReply = [
    "PY",
    'run=$(python3 -c \'import json; print(json.load(open("results/quality/status.json"))["run"])\'); tail -18 "results/quality/runs/$run/run.log" | cut -c1-260 (timeout 12s)',
    "",
    "... (25 earlier lines, ctrl+o to expand)",
    "[strata] still starting (283 s) - please wait ...",
    "[strata] still starting (363 s) - please wait ...",
    "Took 1.4s",
    "",
    "通过 strata-gpu-scheduler skill 确认，GPU 0 正在加载 Qwen4-35B-A3B GSQ-RCO-IQ3_XXS，准备接着跑 PubMedQA。",
    "┌────────────────────┬──────────────────────────────────────┐",
    "│ GPU                │ 当前状态                             │",
    "├────────────────────┼──────────────────────────────────────┤",
    "│ 0 · TITAN V        │ 正在加载模型，约 9.4 GiB 剩余显存    │",
    "├────────────────────┼──────────────────────────────────────┤",
    "│ 2、3 · GTX 1080 Ti │ 均空闲可分配，各约 10.9 GiB 可用显存 │",
    "└────────────────────┴──────────────────────────────────────┘",
    "",
    "HLE 纯文本上一轮已跑完，得分 5.61%（121/2,158），采用本机精确匹配规则。评分表",
  ].join("\n");

  const tail = summarizeReplyTail(sampleReply, 180);
  assert.match(tail, /HLE 纯文本上一轮已跑完，得分 5\.61%/);
  assert.ok(!tail.includes("[strata] still starting"), `expected leading bash log dropped, got: ${tail}`);
  assert.ok(!tail.includes("└────"), `expected pure border lines dropped, got: ${tail}`);
  assert.equal(summarizeReplyTail("", 180), "");
  assert.equal(summarizeReplyTail("   \n────\n│   │\n", 180), "│ │");

  const modDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "..");
  const mainSrc = fs.readFileSync(path.join(modDir, "main.js"), "utf8");
  assert.match(mainSrc, /import\s*\{[^}]*\bScrollHandle\b[^}]*\}\s*from\s*"gpui-base"/);
  assert.match(mainSrc, /import\s*\{[^}]*\bScrollbar\b[^}]*\}\s*from\s*"gpui-base"/);
  assert.match(mainSrc, /renderScrollableOutputBox\([\s\S]*?\.h\(boxHeight\)[\s\S]*?\.flex_shrink_0\(\)[\s\S]*?\.overflow_y_scroll\(\)[\s\S]*?\.track_scroll\(scrollHandle\)[\s\S]*?Scrollbar\.vertical\(scrollId\)\.mode\("always"\)/);
  assert.match(mainSrc, /scrollId:\s*`call-reply-full-\$\{call\.id\}`[\s\S]*?scrollHandle:\s*replyScrollHandle/);
  assert.match(mainSrc, /call-view-conc-\$\{call\.id\}[\s\S]*?this\.expandCallCard\(call,\s*cx\)/);
  assert.match(mainSrc, /call-view-full-\$\{call\.id\}[\s\S]*?this\.expandCallCard\(call,\s*cx\)/);
  assert.match(mainSrc, /cmd\s*===\s*"tab_inbox"[\s\S]*?this\.scrollExpandedCallsForInbox\(cx\)/);
  assert.match(mainSrc, /call-reply-preview-\$\{call\.id\}[\s\S]*?\.text_ellipsis_start\(\)/);
  const renderIdx = mainSrc.indexOf("  render(cx) {");
  assert.ok(renderIdx > 0, "expected render(cx) in main.js");
  const renderBody = mainSrc.slice(renderIdx);
  assert.ok(!renderBody.includes("ScrollHandle.new("), "ScrollHandle.new() must never be called inside render(cx)");
});

test("splitScrollableLines and estimateScrollBoxHeight produce bounded bottom-anchored scroll layouts", () => {
  // Short multi-line & CRLF normalization preserving blank lines.
  assert.deepEqual(splitScrollableLines("line1\r\n\r\nline3\rline4"), ["line1", "", "line3", "line4"]);
  assert.deepEqual(splitScrollableLines(""), [""]);

  // Long output > maxBlocks chunks head lines while preserving last 40 individual lines.
  const longLines = Array.from({ length: 260 }, (_, i) => `row-${i + 1}`);
  const blocks = splitScrollableLines(longLines.join("\n"), 180);
  assert.ok(blocks.length <= 180, `expected <= 180 blocks, got ${blocks.length}`);
  assert.deepEqual(blocks.slice(-40), longLines.slice(-40));
  assert.equal(blocks.join("\n"), longLines.join("\n"));

  // Height estimation: compact for 1 line, scaled for medium, clamped at 240 for overflowing text.
  const hSingle = estimateScrollBoxHeight("Done.");
  const hMedium = estimateScrollBoxHeight("Line 1\nLine 2\nLine 3\nLine 4\nLine 5\nLine 6");
  const hLong = estimateScrollBoxHeight(longLines.slice(0, 40).join("\n"));
  const hConc = estimateScrollBoxHeight(
    Array.from({ length: 25 }, (_, i) => `结论第 ${i + 1} 行：当前 GPU 正在运行 SciBench 评测`).join("\n")
  );
  assert.equal(hSingle, 56);
  assert.ok(hMedium > hSingle && hMedium < 240, `expected intermediate height, got ${hMedium}`);
  assert.equal(hLong, 240);
  assert.equal(hConc, 240);
});

test("extractReplyConclusion, resolveFocusedSourcePanel, dynamic Source(Focus), and immutable dispatch source", async () => {
  const piReply = [
    "PY",
    "$ echo checking",
    "[strata] still starting (283 s) - please wait ...",
    "Took 1.4s",
    "",
    "$ ps -p 3035305",
    "3035305 strata",
    "Took 0.3s",
    "",
    "通过 strata-gpu-scheduler 确认 GPU 2、3 空闲。",
    "┌────┬───────┐",
    "│ 2  │ free  │",
    "└────┴───────┘",
    "HLE 得分 5.61%。",
  ].join("\n");

  const conc = extractReplyConclusion(piReply);
  assert.ok(!conc.includes("[strata] still starting") && !conc.includes("3035305"));
  assert.ok(conc.includes("通过 strata-gpu-scheduler 确认 GPU 2、3 空闲。") && conc.includes("5.61%"));
  assert.equal(
    extractReplyConclusion("Checking...\n> Ran 4 commands\nAll green."),
    "All green."
  );
  assert.equal(extractReplyConclusion("Direct concise reply"), "Direct concise reply");

  // resolveFocusedSourcePanel handles bare local and qualified remote terminals.
  const panels = [
    { host_id: "core-mac", host_name: "mac", address: "t4", name: "mac-lead", state: "live" },
    { host_id: "core-gpu", host_name: "gpu.pve", hc_machine_name: "10.140.109.159", address: "t23", title: "AST Review", state: "live" },
  ];
  const hosts = [
    { id: "core-mac", name: "mac", online: true },
    { id: "core-gpu", name: "gpu.pve", online: true },
  ];
  const localSrc = resolveFocusedSourcePanel({
    focusedTerminal: "t4",
    panels,
    hosts,
    hostBindings: { "core-mac": "", "core-gpu": "10.140.109.159" },
    localCoreId: "core-mac",
    lang: "en",
  });
  assert.equal(localSrc.host_id, "core-mac");
  assert.equal(localSrc.address, "t4");
  assert.equal(localSrc.title, "mac-lead");

  const remoteSrc = resolveFocusedSourcePanel({
    focusedTerminal: "10.140.109.159/t23",
    panels,
    hosts,
    hostBindings: { "core-mac": "", "core-gpu": "10.140.109.159" },
    localCoreId: "core-mac",
    lang: "en",
  });
  assert.equal(remoteSrc.host_id, "core-gpu");
  assert.equal(remoteSrc.address, "t23");
  assert.equal(remoteSrc.title, "AST Review");

  // Controller sourceMode: follow_focus tracks dynamically, pinned stays locked.
  const sent = [];
  const ctrl = createModController({
    checking: () => false,
    exec: async (_bin, args) => {
      if (args[1] === "snapshot") return { code: 0, stdout: JSON.stringify(SAMPLE_SNAPSHOT), stderr: "" };
      if (args[1] === "panels") return { code: 0, stdout: JSON.stringify(SAMPLE_PANELS), stderr: "" };
      if (args[1] === "action") {
        const ai = args.indexOf("--action");
        const pi = args.indexOf("--payload");
        sent.push({ action: args[ai + 1], payload: JSON.parse(args[pi + 1]) });
        return { code: 0, stdout: JSON.stringify({ ok: true, result: { ok: true } }), stderr: "" };
      }
      throw new Error(`unexpected exec: ${args.join(" ")}`);
    },
  });
  await ctrl.refresh();

  ctrl.syncFocusedSource(localSrc);
  ctrl.setFollowFocusMode(true);
  assert.equal(ctrl.getViewModel().sourceMode, "follow_focus");
  assert.equal(ctrl.getViewModel().selectedSource.title, "mac-lead");

  // Focus moves to remote panel -> follow_focus updates automatically.
  ctrl.syncFocusedSource(remoteSrc);
  assert.equal(ctrl.getViewModel().selectedSource.title, "AST Review");

  // Pinning Panel A locks selectedSource even when focus moves back to mac-lead.
  ctrl.setSourcePanel({ host_id: "core-a", host_name: "desktop-a", address: "t1", name: "pinned-lead", title: "pinned-lead" });
  assert.equal(ctrl.getViewModel().sourceMode, "pinned");
  ctrl.syncFocusedSource(localSrc);
  assert.equal(ctrl.getViewModel().selectedSource.address, "t1");

  // insertCallReplyToSource MUST send back to call's immutable dispatch source (t99),
  // NOT the current pinned/focused source (t1 / t4), with clean conclusion by default.
  await ctrl.insertCallReplyToSource({
    id: "pcall_bound",
    source_host_id: "core-orig",
    source_terminal: "t99",
    target_host_id: "core-gpu",
    target_terminal: "t34",
    status: "replied",
    prompt: "Check GPUs",
    reply_text: piReply,
  }, { note: "Proceed on GPU 2" });
  const boundSend = sent.at(-1);
  assert.equal(boundSend.action, "panel.send");
  assert.equal(boundSend.payload.host_id, "core-orig");
  assert.equal(boundSend.payload.terminal, "t99");
  assert.equal(boundSend.payload.if, "idle");
  assert.ok(!boundSend.payload.text.includes("[strata] still starting"));
  assert.ok(boundSend.payload.text.includes("HLE 得分 5.61%"));
  assert.ok(boundSend.payload.text.endsWith("\n\nProceed on GPU 2"));

  // Full text option preserves raw tool logs.
  await ctrl.insertCallReplyToSource({
    id: "pcall_full",
    source_host_id: "core-orig",
    source_terminal: "t99",
    target_host_id: "core-gpu",
    target_terminal: "t34",
    status: "replied",
    prompt: "Check GPUs",
    reply_text: piReply,
  }, { useFullText: true });
  assert.ok(sent.at(-1).payload.text.includes("[strata] still starting"));

  // Un-sourced operator call falls back to active/focused source.
  ctrl.setFollowFocusMode(true);
  ctrl.syncFocusedSource(localSrc);
  await ctrl.insertCallReplyToSource({
    id: "pcall_op",
    source_host_id: "",
    source_terminal: "",
    target_host_id: "core-gpu",
    target_terminal: "t34",
    status: "replied",
    prompt: "Check GPUs",
    reply_text: piReply,
  });
  assert.equal(sent.at(-1).payload.host_id, "core-mac");
  assert.equal(sent.at(-1).payload.terminal, "t4");
});
