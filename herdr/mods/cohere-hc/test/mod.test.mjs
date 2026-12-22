import test from "node:test";
import assert from "node:assert/strict";
import initMod, { createModController } from "../main.js";
import { navigateToAttempt } from "../nav.js";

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

test("checking() mode performs zero side effects", () => {
  let called = false;
  const ctrl = initMod({
    checking: () => true,
    exec: () => {
      called = true;
    },
    onMount: (fn) => fn(),
  });
  assert.equal(ctrl.isChecking, true);
  assert.equal(called, false);
});

test("snapshot, all 4 approval cards, space filter, and offline write lockout", async () => {
  let failExec = false;
  const calls = [];
  const ctrl = createModController({
    checking: () => false,
    exec: async (bin, args) => {
      calls.push([bin, args]);
      if (failExec) throw new Error("coordinator unreachable");
      if (args[1] === "snapshot") return JSON.stringify(SAMPLE_SNAPSHOT);
      if (args[1] === "events") return JSON.stringify({ events: [{ seq: 43, type: "task.updated" }], latest_seq: 43 });
      if (args[1] === "action") return JSON.stringify({ ok: true, replayed: false });
      throw new Error("unexpected args");
    },
  });

  const vm = await ctrl.refresh();
  assert.equal(vm.online, true);
  assert.equal(vm.lastSeq, 42);
  assert.equal(vm.writesEnabled, true);
  // 1 OSC question + 4 pending approvals = 5 cards
  assert.equal(vm.inboxCount, 5);
  assert.deepEqual(
    vm.cards.map((c) => c.category),
    ["question", "plan_approval", "busy_exception", "transfer_approval", "unknown"]
  );

  // Switching Space only filters tasks; global inbox remains intact.
  ctrl.setSpaceFilter("proj_1");
  const filteredVm = ctrl.getViewModel();
  assert.equal(filteredVm.tasks.length, 1);
  assert.equal(filteredVm.inboxCount, 5);

  // Poll events advances cursor and refreshes snapshot.
  await ctrl.tickEvents();
  assert.equal(ctrl.client.lastSeq, 42); // snapshot returned seq 42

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

test("verified terminal navigation: focus open pane, peek background, refuse mismatch", async () => {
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

  // 2. Open pane -> calls pane.focus after verifying cohere.attempt & cohere.epoch labels.
  const focused = await navigateToAttempt({
    attempt,
    hostBindings: { "core-b": "nodeb" },
    openPanes: new Set(["nodeb/t7"]),
    hcFn: async () =>
      JSON.stringify({
        terminals: [{ address: "nodeb/t7", labels: { "cohere.attempt": "att_1", "cohere.epoch": "2" } }],
      }),
    runFn: async (cmd, params) => ran.push([cmd, params]),
  });
  assert.equal(focused.ok, true);
  assert.equal(focused.action, "pane.focus");
  assert.deepEqual(ran[0], ["pane.focus", { terminal: "nodeb/t7" }]);

  // 3. Background terminal -> calls terminal.peek and provides attach command.
  const peeked = await navigateToAttempt({
    attempt,
    hostBindings: { "core-b": "nodeb" },
    openPanes: new Set(),
    hcFn: async () =>
      JSON.stringify({
        terminals: [{ address: "nodeb/t7", labels: { "cohere.attempt": "att_1", "cohere.epoch": "2" } }],
      }),
    runFn: async (cmd, params) => ran.push([cmd, params]),
  });
  assert.equal(peeked.ok, true);
  assert.equal(peeked.action, "terminal.peek");
  assert.equal(peeked.attachCommand, "hc attach nodeb/t7");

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
