// Cohere HC native Herdr App Mod (gpui-kit + gpui-base + herdr).
// Click-driven multi-node Agent Panel orchestration (spawn, query, preview, send, handoff,
// cross-node call with Raft-backed auto-reply) + Global Approval Inbox.

import { View, div, image } from "gpui-kit";
import { v_flex, h_flex, InputState, Input, TextareaState, Textarea } from "gpui-base";
import {
  exec,
  hc,
  run,
  theme,
  panes,
  focused,
  layout,
  props,
  closeOverlay,
  window as herdrWindow,
  checking,
  notify,
  nextCommand,
  setBadge,
} from "herdr";
import { createModController, TABS } from "./controller.js";
import { formatBytes } from "./cards.js";

const AGENT_PRESETS = [
  { id: "cohere-lead", label: "Lead Agent", argv: ["cohere-lead"] },
  { id: "cohere-worker", label: "Worker Agent", argv: ["cohere-worker"] },
  { id: "claude", label: "Claude", argv: ["claude"] },
  { id: "codex", label: "Codex", argv: ["codex", "--no-daemon"] },
  { id: "gemini", label: "Gemini", argv: ["gemini"] },
  { id: "pi", label: "Pi", argv: ["pi"] },
  { id: "shell", label: "Shell", argv: ["sh"] },
];

function findModBlock(node, modName) {
  if (!node || typeof node !== "object") return null;
  if (node.content && typeof node.content === "object" && node.content.mod === modName && node.id) {
    return node;
  }
  if (Array.isArray(node.children)) {
    for (const child of node.children) {
      const hit = findModBlock(child, modName);
      if (hit) return hit;
    }
  }
  return null;
}

export default class CohereHCMod extends View {
  init(_props, cx) {
    this.focusHandle = cx.focus_handle();
    this.pollTask = null;
    this.pollInFlight = false;
    this.lastBadge = null;

    // UI composer state (retained text states created ONLY in init, released in close).
    this.showSpawnForm = false;
    this.spawnHostId = "";
    this.spawnPreset = "claude";
    this.spawnInSpace = true;
    this.spawnNameState = InputState.new({ placeholder: "name (e.g. reviewer)" });
    this.spawnCwdState = InputState.new({ placeholder: "working dir (optional)" });
    this.spawnPromptState = TextareaState.new({ placeholder: "initial prompt (optional)", rows: 2 });

    // Per-panel active composer: null | { mode: "send" | "call" | "handoff", hostId, address, hostName }
    this.activeComposer = null;
    this.composerIfIdle = false;
    this.composerAutoReply = true;
    this.composerTextState = TextareaState.new({ placeholder: "Type instruction or sub-task prompt...", rows: 3 });
    this.composerResultFileState = InputState.new({ placeholder: "optional result file on target host" });

    // Inline rename states for Hosts & live Panels (created once in init, released in close).
    this.renamingHostId = null;
    this.renameHostState = InputState.new({ placeholder: "输入新主机名称 (如 gpu-node)" });
    this.renamingPanelKey = null;
    this.renamePanelState = InputState.new({ placeholder: "输入面板名称 (留空恢复默认)" });

    // Expanded screen previews: Set of `${host_id}:${address}`
    this.expandedPreviews = new Set();
    // Collapsed panel attention groups: Set of group.id
    this.collapsedPanelGroups = new Set();

    this.ctrl = createModController({
      checking,
      exec: (bin, args) => exec(bin, args),
      hc: (args) => hc(args),
      run: (cmd, args) => run(cmd, args),
      getOpenPanes: () => {
        const open = new Set();
        for (const p of panes() || []) {
          if (p.terminal) open.add(p.terminal);
        }
        return open;
      },
    });

    // Zero side effects during `herdr-app check`!
    if (checking()) return;

    this.syncLocalHostBindings(cx);
    this.startPolling(cx);

    // Handle palette / key commands & focusable `pane.go`.
    cx.spawn(async (cx) => {
      for (;;) {
        const cmd = await nextCommand();
        if (cmd === "focus") {
          this.focusHandle.focus();
        } else if (cmd === "refresh") {
          await this.ctrl.refresh();
          this.syncBadge();
          cx.notify();
        } else if (cmd === "tab_panels") {
          this.ctrl.setActiveTab("panels");
          cx.notify();
        } else if (cmd === "tab_inbox") {
          this.ctrl.setActiveTab("inbox");
          cx.notify();
        }
      }
    });
  }

  async close() {
    if (this.pollTask) {
      this.pollTask.cancel();
      this.pollTask = null;
    }
    this.spawnNameState?.release();
    this.spawnCwdState?.release();
    this.spawnPromptState?.release();
    this.composerTextState?.release();
    this.composerResultFileState?.release();
    this.renameHostState?.release();
    this.renamePanelState?.release();
  }

  syncLocalHostBindings(cx) {
    cx.spawn(async (cx) => {
      try {
        const [helloRes, machRes] = await Promise.all([
          hc(["server", "status", "--json"]).catch(() => null),
          hc(["machine", "ls", "--json"]).catch(() => null),
        ]);
        if (helloRes && helloRes.code === 0 && helloRes.stdout) {
          const h = JSON.parse(helloRes.stdout);
          const cid = h?.core?.id || h?.id;
          if (cid) {
            this.ctrl.bindHostAlias(cid, "");
            this.ctrl.setLocalCoreId(cid);
          }
        }
        if (machRes && machRes.code === 0 && machRes.stdout) {
          const m = JSON.parse(machRes.stdout);
          for (const item of m?.machines || []) {
            if (item.id && item.name) {
              this.ctrl.bindHostAlias(item.id, item.name);
            }
          }
        }
      } catch {
        // Non-fatal: panel preview/send/call still works via cohere-hc coordinator!
      }
      await this.ctrl.refresh();
      this.syncBadge();
      cx.notify();
    });
  }

  startPolling(cx) {
    if (this.pollTask) return;
    this.pollTask = cx.timer.every(3500, (cx) => {
      if (herdrWindow()?.visible === false) {
        if (this.pollTask) {
          this.pollTask.cancel();
          this.pollTask = null;
        }
        return;
      }
      if (this.pollInFlight) return;
      this.pollInFlight = true;
      cx.spawn(async (cx) => {
        try {
          await this.ctrl.tickEvents();
          if (this.ctrl.state.activeTab === "panels" && this.ctrl.client.online) {
            await this.ctrl.refreshPanels("", false);
          }
          this.syncBadge();
        } finally {
          this.pollInFlight = false;
          cx.notify();
        }
      });
    });
  }

  syncBadge() {
    const count = this.ctrl.getViewModel().inboxCount;
    const next = count > 0 ? String(count) : null;
    if (next !== this.lastBadge) {
      this.lastBadge = next;
      setBadge(next);
    }
  }

  statusColor(t, st) {
    switch (st) {
      case "working":
        return t.working || t.accent;
      case "blocked":
      case "error":
      case "failed":
        return t.blocked || t.ansi1;
      case "done":
      case "replied":
        return t.done || t.ansi2;
      case "idle":
        return t.idle || t.muted;
      default:
        return t.unknown || t.dim;
    }
  }

  pillButton(t, id, label, onClick, opts = {}) {
    const primary = Boolean(opts.primary);
    const danger = Boolean(opts.danger);
    const active = Boolean(opts.active);
    const disabled = Boolean(opts.disabled);
    const bg = primary
      ? t.solid
      : danger
        ? t.blocked
        : active
          ? t.selected
          : t.raised;
    const fg = primary
      ? t.solid_foreground
      : danger
        ? t.solid_foreground
        : active
          ? t.foreground
          : t.muted;
    return div()
      .id(id)
      .px(8)
      .py(3)
      .rounded(5)
      .bg(bg)
      .text_color(fg)
      .text_size(11)
      .border_1()
      .border_color(active ? t.accent : t.border)
      .when(!disabled, (el) =>
        el
          .cursor_pointer()
          .hover((s) => s.bg(primary ? t.accent : t.hover).text_color(primary ? t.accent_foreground : t.foreground))
          .on_click(onClick)
      )
      .when(disabled, (el) => el.opacity(0.45))
      .child(label);
  }

  openComposer(mode, panel) {
    this.activeComposer = {
      mode,
      hostId: panel.host_id,
      hostName: panel.host_name || panel.host_id,
      address: panel.address,
    };
    this.composerTextState.set_value("");
    this.composerResultFileState.set_value("");
    this.composerTextState.focus();
  }

  closePanel() {
    const p = props();
    if (p?.overlay) {
      closeOverlay(p.overlay);
      return;
    }
    if (p?.pane) {
      run("pane.close", { pane: p.pane });
      return;
    }
    const blockId = findModBlock(layout(), "cohere-hc")?.id || "cohere-hc";
    run("layout.hide", { id: blockId });
    notify({
      title: "Cohere HC 面板已隐藏",
      body: `点此恢复，或用命令面板打开 Cohere HC: Open Overlay 再点「恢复侧栏」（id: ${blockId}）`,
      level: "info",
      timeout: 5000,
      action: { name: "layout.show", args: { id: blockId } },
    });
  }

  renderHeader(t, vm) {
    const dotColor = !vm.online
      ? t.blocked
      : !vm.hasQuorum
        ? t.working
        : t.done;

    const p = props();
    const win = herdrWindow();
    const isOverlay = Boolean(p?.overlay);
    const dockedBlock = isOverlay ? findModBlock(layout(), "cohere-hc") : null;
    const needsMacTrafficLightPad =
      !isOverlay &&
      win?.platform === "macos" &&
      win?.titlebar === "none" &&
      !win?.fullscreen;

    return v_flex()
      .w_full()
      .px(10)
      .pb(10)
      .pt(needsMacTrafficLightPad ? 38 : 10)
      .gap(6)
      .bg(t.chrome)
      .border_b_1()
      .border_color(t.border)
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .gap(6)
          .child(
            h_flex()
              .items_center()
              .gap(8)
              .child(
                div()
                  .relative()
                  .w(24)
                  .h(22)
                  .flex_shrink_0()
                  .child(image("mods/cohere-hc/icon.svg").w(22).h(22))
                  .child(
                    div()
                      .absolute()
                      .right_0()
                      .bottom_0()
                      .w(8)
                      .h(8)
                      .rounded_full()
                      .bg(dotColor)
                      .border_2()
                      .border_color(t.chrome)
                  )
              )
              .child(div().text_size(13).font_semibold().text_color(t.foreground).child("Cohere HC"))
          )
          .child(
            h_flex()
              .items_center()
              .gap(4)
              .when(dockedBlock?.id, (row) =>
                row.child(
                  this.pillButton(t, "btn-restore-dock", "恢复侧栏", () => {
                    run("layout.show", { id: dockedBlock.id });
                    if (p?.overlay) closeOverlay(p.overlay);
                  })
                )
              )
              .child(
                this.pillButton(t, "btn-refresh", "刷新", (_e, cx) => {
                  cx.spawn(async (cx) => {
                    await this.ctrl.refresh();
                    this.syncBadge();
                    cx.notify();
                  });
                })
              )
              .child(
                this.pillButton(t, "btn-close-mod", "×", () => {
                  this.closePanel();
                })
              )
          )
      )
      .child(div().text_size(11).text_color(t.muted).truncate().child(vm.banner))
      .when(!vm.online && vm.lastError, (el) =>
        el.child(div().text_size(10).text_color(t.blocked).truncate().child(vm.lastError))
      )
      .child(
        h_flex()
          .w_full()
          .gap(4)
          .flex_wrap()
          .children(
            TABS.map((tab) => {
              let label = tab;
              if (tab === "panels") label = `Panels (${vm.panelCount})`;
              else if (tab === "inbox") label = `Inbox (${vm.inboxCount})`;
              else if (tab === "tasks") label = `Tasks (${vm.tasks.length})`;
              else if (tab === "hosts") label = `Hosts (${vm.hosts.length})`;
              else if (tab === "artifacts") label = `Artifacts (${vm.artifacts.length})`;
              return this.pillButton(
                t,
                `tab-${tab}`,
                label,
                (_e, cx) => {
                  this.ctrl.setActiveTab(tab);
                  if (tab === "panels" && vm.online) {
                    cx.spawn(async (cx) => {
                      await this.ctrl.refreshPanels("", false);
                      cx.notify();
                    });
                  }
                  cx.notify();
                },
                { active: vm.activeTab === tab }
              );
            })
          )
      );
  }

  renderNotice(t, vm) {
    if (!vm.lastNotice) return null;
    const borderCol =
      vm.lastNotice.level === "error"
        ? t.blocked
        : vm.lastNotice.level === "success"
          ? t.done
          : t.accent;
    return h_flex()
      .w_full()
      .px(10)
      .py(6)
      .gap(6)
      .items_center()
      .justify_between()
      .bg(t.raised)
      .border_b_1()
      .border_color(borderCol)
      .child(div().flex_1().min_w_0().text_size(11).text_color(t.foreground).child(vm.lastNotice.text))
      .child(
        this.pillButton(t, "btn-dismiss-notice", "×", (_e, cx) => {
          this.ctrl.setNotice(null, "");
          cx.notify();
        })
      );
  }

  renderSpawnDrawer(t, vm) {
    if (!this.showSpawnForm) return null;
    const onlineHosts = (vm.hosts || []).filter((h) => h.online);
    const chosenHost = this.spawnHostId || (onlineHosts[0]?.id ?? "");

    return v_flex()
      .w_full()
      .p(10)
      .gap(8)
      .rounded(8)
      .bg(t.surface)
      .border_1()
      .border_color(t.accent)
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .child(div().text_size(12).font_semibold().text_color(t.foreground).child("新建跨节点 Agent Panel"))
          .child(
            this.pillButton(t, "btn-close-spawn", "收起", (_e, cx) => {
              this.showSpawnForm = false;
              cx.notify();
            })
          )
      )
      .child(
        v_flex()
          .w_full()
          .gap(4)
          .child(div().text_size(11).text_color(t.muted).child("1. 目标节点 (herdr-core):"))
          .child(
            h_flex()
              .w_full()
              .gap(4)
              .flex_wrap()
              .children(
                onlineHosts.length > 0
                  ? onlineHosts.map((h) =>
                      this.pillButton(
                        t,
                        `spawn-host-${h.id}`,
                        h.name || h.id,
                        (_e, cx) => {
                          this.spawnHostId = h.id;
                          cx.notify();
                        },
                        { active: chosenHost === h.id }
                      )
                    )
                  : [div().text_size(11).text_color(t.blocked).child("暂无在线主机（先 host sync / host add）")]
              )
          )
      )
      .child(
        v_flex()
          .w_full()
          .gap(4)
          .child(div().text_size(11).text_color(t.muted).child("2. Agent 类型:"))
          .child(
            h_flex()
              .w_full()
              .gap(4)
              .flex_wrap()
              .children(
                AGENT_PRESETS.map((p) =>
                  this.pillButton(
                    t,
                    `spawn-preset-${p.id}`,
                    p.label,
                    (_e, cx) => {
                      this.spawnPreset = p.id;
                      cx.notify();
                    },
                    { active: this.spawnPreset === p.id }
                  )
                )
              )
          )
      )
      .child(
        v_flex()
          .w_full()
          .gap(4)
          .child(
            Input.new(this.spawnNameState)
              .w_full()
              .px(8)
              .py(4)
              .rounded(5)
              .bg(t.background)
              .border_1()
              .border_color(t.input)
              .text_size(12)
              .text_color(t.foreground)
          )
          .child(
            h_flex()
              .w_full()
              .gap(4)
              .items_center()
              .child(
                Input.new(this.spawnCwdState)
                  .flex_1()
                  .px(8)
                  .py(4)
                  .rounded(5)
                  .bg(t.background)
                  .border_1()
                  .border_color(t.input)
                  .text_size(12)
                  .text_color(t.foreground)
              )
              .child(
                this.pillButton(t, "btn-use-focused-cwd", "当前目录", (_e, cx) => {
                  const cwd = focused()?.cwd || "";
                  if (cwd) this.spawnCwdState.set_value(cwd);
                  cx.notify();
                })
              )
          )
          .child(
            Textarea.new(this.spawnPromptState)
              .w_full()
              .h(54)
              .px(8)
              .py(4)
              .rounded(5)
              .bg(t.background)
              .border_1()
              .border_color(t.input)
              .text_size(12)
              .text_color(t.foreground)
          )
      )
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .gap(6)
          .child(
            this.pillButton(
              t,
              "btn-toggle-space",
              this.spawnInSpace ? "☑ 在当前 Space 显示" : "☐ 仅后台启动",
              (_e, cx) => {
                this.spawnInSpace = !this.spawnInSpace;
                cx.notify();
              },
              { active: this.spawnInSpace }
            )
          )
          .child(
            this.pillButton(
              t,
              "btn-confirm-spawn",
              "启动 Agent",
              (_e, cx) => {
                const preset = AGENT_PRESETS.find((p) => p.id === this.spawnPreset) || AGENT_PRESETS[0];
                const f = focused();
                const req = {
                  host_id: chosenHost,
                  name: this.spawnNameState.value().trim(),
                  argv: preset.argv,
                  cwd: this.spawnCwdState.value().trim(),
                  prompt: this.spawnPromptState.value().trim(),
                  herdr_space: this.spawnInSpace && f?.space ? f.space : "",
                };
                cx.spawn(async (cx) => {
                  const res = await this.ctrl.spawnPanel(req);
                  if (res.ok) {
                    this.showSpawnForm = false;
                    this.spawnNameState.set_value("");
                    this.spawnPromptState.set_value("");
                    notify({ title: "Agent Panel 已启动", body: `${req.name || preset.label} on ${chosenHost}`, level: "success" });
                  }
                  cx.notify();
                });
              },
              { primary: true, disabled: !vm.writesEnabled || !chosenHost }
            )
          )
      );
  }

  renderComposer(t, vm, panel) {
    const comp = this.activeComposer;
    if (!comp || comp.hostId !== panel.host_id || comp.address !== panel.address) return null;

    const isCall = comp.mode === "call";
    const isHandoff = comp.mode === "handoff";
    const title = isCall
      ? `调用 ${panel.name || panel.address}${vm.selectedSource ? ` (完成后自动回传给 ${vm.selectedSource.address})` : ""}`
      : isHandoff
        ? `转交上下文 -> ${panel.name || panel.address}`
        : `发送消息 -> ${panel.name || panel.address}`;

    return v_flex()
      .w_full()
      .p(8)
      .gap(6)
      .rounded(6)
      .bg(t.background)
      .border_1()
      .border_color(t.accent)
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .child(div().text_size(11).font_semibold().text_color(t.foreground).child(title))
          .child(
            this.pillButton(t, "btn-close-comp", "取消", (_e, cx) => {
              this.composerTextState.blur();
              this.activeComposer = null;
              cx.notify();
            })
          )
      )
      .child(
        Textarea.new(this.composerTextState)
          .w_full()
          .h(68)
          .px(8)
          .py(4)
          .rounded(5)
          .bg(t.surface)
          .border_1()
          .border_color(t.input)
          .text_size(12)
          .text_color(t.foreground)
      )
      .when(isCall, (el) =>
        el.child(
          Input.new(this.composerResultFileState)
            .w_full()
            .px(8)
            .py(4)
            .rounded(5)
            .bg(t.surface)
            .border_1()
            .border_color(t.input)
            .text_size(11)
            .text_color(t.foreground)
        )
      )
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .gap(4)
          .flex_wrap()
          .child(
            h_flex()
              .gap(4)
              .child(
                this.pillButton(
                  t,
                  "btn-comp-ifidle",
                  this.composerIfIdle ? "☑ 仅 idle 发送" : "☐ 立即发送",
                  (_e, cx) => {
                    this.composerIfIdle = !this.composerIfIdle;
                    cx.notify();
                  },
                  { active: this.composerIfIdle }
                )
              )
              .when(isCall, (row) =>
                row.child(
                  this.pillButton(
                    t,
                    "btn-comp-autoreply",
                    this.composerAutoReply ? "☑ 自动回传源面板" : "☐ 不自动回传",
                    (_e, cx) => {
                      this.composerAutoReply = !this.composerAutoReply;
                      cx.notify();
                    },
                    { active: this.composerAutoReply }
                  )
                )
              )
          )
          .child(
            this.pillButton(
              t,
              "btn-comp-submit",
              isCall ? "派发调用" : isHandoff ? "确认转交" : "发送",
              (_e, cx) => {
                const text = this.composerTextState.value().trim();
                if (!text && !isHandoff) {
                  this.ctrl.setNotice("error", "请输入要发送的内容");
                  cx.notify();
                  return;
                }
                const ifStatus = this.composerIfIdle ? "idle" : "";
                const resFile = this.composerResultFileState.value().trim();
                const src = vm.selectedSource;
                this.composerTextState.blur();
                cx.spawn(async (cx) => {
                  let res;
                  if (isCall) {
                    res = await this.ctrl.callPanel({
                      source_host_id: src?.host_id || "",
                      source_terminal: src?.address || "",
                      target_host_id: panel.host_id,
                      target_terminal: panel.address,
                      prompt: text,
                      auto_reply: Boolean(this.composerAutoReply && src?.address),
                      result_file: resFile,
                      if: ifStatus,
                    });
                  } else if (isHandoff && src) {
                    res = await this.ctrl.handoffPanel({
                      source_host_id: src.host_id,
                      source_terminal: src.address,
                      target_host_id: panel.host_id,
                      target_terminal: panel.address,
                      note: text,
                      lines: 60,
                      if: ifStatus,
                    });
                  } else {
                    res = await this.ctrl.sendPanel({
                      host_id: panel.host_id,
                      terminal: panel.address,
                      text,
                      if: ifStatus,
                    });
                  }
                  if (res?.ok) {
                    this.activeComposer = null;
                    this.composerTextState.set_value("");
                  }
                  cx.notify();
                });
              },
              { primary: true, disabled: !vm.writesEnabled }
            )
          )
      );
  }

  renderPanelsTab(t, vm) {
    const f = focused();
    const srcLabel = vm.selectedSource
      ? `${vm.selectedSource.host_name}/${vm.selectedSource.name || vm.selectedSource.address}`
      : "未选定（点面板上的「设为源」或用当前聚焦终端）";

    const items = [];

    // Action bar + Source Panel selector
    items.push(
      v_flex()
        .w_full()
        .p(8)
        .gap(6)
        .rounded(8)
        .bg(t.surface)
        .border_1()
        .border_color(t.border)
        .child(
          h_flex()
            .w_full()
            .items_center()
            .justify_between()
            .gap(6)
            .child(
              this.pillButton(
                t,
                "btn-open-spawn",
                "+ 新建 Agent Panel",
                (_e, cx) => {
                  this.showSpawnForm = !this.showSpawnForm;
                  cx.notify();
                },
                { primary: true, disabled: !vm.writesEnabled }
              )
            )
            .child(
              this.pillButton(t, "btn-use-focused-src", "用当前聚焦面板为源", (_e, cx) => {
                const term = f?.terminal;
                if (!term) {
                  this.ctrl.setNotice("error", "当前没有聚焦的终端面板");
                  cx.notify();
                  return;
                }
                const bare = term.includes("/") ? term.slice(term.lastIndexOf("/") + 1) : term;
                const matched = (vm.panels || []).find((p) => p.address === term || p.address === bare);
                if (matched) {
                  this.ctrl.setSourcePanel(matched);
                  this.ctrl.setNotice("info", `已设源面板: ${matched.host_name}/${matched.address}`);
                } else {
                  this.ctrl.setSourcePanel({ host_id: vm.hosts[0]?.id || "", host_name: "local", address: bare });
                  this.ctrl.setNotice("info", `已设源面板: ${term}`);
                }
                cx.notify();
              })
            )
        )
        .child(div().text_size(11).text_color(t.muted).truncate().child(`源面板: ${srcLabel}`))
    );

    const spawnDrawer = this.renderSpawnDrawer(t, vm);
    if (spawnDrawer) items.push(spawnDrawer);

    const hostErrEntries = Object.entries(vm.panelHostErrors || {});
    if (vm.online && hostErrEntries.length > 0) {
      const hostNameMap = new Map((vm.hosts || []).map((h) => [h.id, h.name || h.id]));
      items.push(
        v_flex()
          .w_full()
          .p(8)
          .gap(3)
          .rounded(6)
          .bg(t.raised)
          .border_1()
          .border_color(t.working || t.border)
          .child(div().text_size(11).font_semibold().text_color(t.working || t.foreground).child("部分节点面板拉取失败"))
          .children(
            hostErrEntries.map(([hid, msg]) =>
              div()
                .text_size(10)
                .text_color(t.muted)
                .truncate()
                .child(`${hostNameMap.get(hid) || hid.slice(0, 8)}: ${msg}`)
            )
          )
      );
    }

    if (vm.panels.length === 0) {
      items.push(
        div()
          .w_full()
          .p(12)
          .rounded(8)
          .bg(t.surface)
          .border_1()
          .border_color(t.border)
          .text_size(12)
          .text_color(t.muted)
          .child(vm.online ? "暂无在线 Agent Panel。点上方「+ 新建 Agent Panel」在任意节点拉起。" : "协调端离线，请检查 cohere-hc coord serve。")
      );
    }

    const livePaneCwd = new Map();
    for (const pane of panes() || []) {
      if (pane.terminal && pane.cwd) {
        livePaneCwd.set(pane.terminal, pane.cwd);
      }
    }

    for (const group of vm.panelGroups || []) {
      const isCollapsed = this.collapsedPanelGroups.has(group.id);
      const isUrgent = group.id === "needs_attention";
      const accentColor = this.statusColor(t, group.statusKey);

      items.push(
        h_flex()
          .id(`panel-group-${group.id}`)
          .w_full()
          .px(8)
          .py(5)
          .rounded(6)
          .bg(isUrgent ? t.raised : t.chrome)
          .border_1()
          .border_color(isUrgent ? t.blocked : t.border)
          .items_center()
          .justify_between()
          .gap(6)
          .cursor_pointer()
          .hover((s) => s.bg(t.hover))
          .on_click((_e, cx) => {
            if (this.collapsedPanelGroups.has(group.id)) {
              this.collapsedPanelGroups.delete(group.id);
            } else {
              this.collapsedPanelGroups.add(group.id);
            }
            cx.notify();
          })
          .child(
            h_flex()
              .items_center()
              .gap(6)
              .min_w_0()
              .child(div().w(7).h(7).rounded(4).flex_shrink_0().bg(accentColor))
              .child(
                div()
                  .text_size(11)
                  .font_semibold()
                  .text_color(isUrgent ? t.blocked : t.foreground)
                  .truncate()
                  .child(group.label)
              )
          )
          .child(
            h_flex()
              .items_center()
              .gap(6)
              .flex_shrink_0()
              .child(
                div()
                  .px(5)
                  .py(1)
                  .rounded(4)
                  .bg(t.surface)
                  .text_size(10)
                  .text_color(accentColor)
                  .child(String(group.count))
              )
              .child(div().text_size(11).text_color(t.muted).child(isCollapsed ? "▸" : "▾"))
          )
      );

      if (isCollapsed) continue;

      for (const p of group.panels) {
        items.push(this.renderPanelCard(t, vm, p, livePaneCwd));
      }
    }

    // Tracked cross-panel auto-reply calls
    if (vm.panelCalls.length > 0) {
      items.push(
        div()
          .w_full()
          .pt(4)
          .text_size(11)
          .font_semibold()
          .text_color(t.muted)
          .child(`跨面板调用记录 (${vm.panelCalls.length})`)
      );
      for (const call of vm.panelCalls.slice(0, 12)) {
        const active = call.status === "waiting" || call.status === "blocked";
        items.push(
          v_flex()
            .w_full()
            .p(8)
            .gap(4)
            .rounded(6)
            .bg(t.surface)
            .border_1()
            .border_color(call.status === "blocked" ? t.blocked : t.border)
            .child(
              h_flex()
                .w_full()
                .items_center()
                .justify_between()
                .child(
                  div()
                    .flex_1()
                    .min_w_0()
                    .text_size(11)
                    .font_semibold()
                    .text_color(t.foreground)
                    .truncate()
                    .child(`${call.source_terminal || "operator"} -> ${call.target_terminal}${call.created_by ? ` (${call.created_by})` : ""}`)
                )
                .child(
                  div()
                    .px(6)
                    .py(1)
                    .rounded(4)
                    .bg(t.raised)
                    .text_size(10)
                    .text_color(this.statusColor(t, call.status))
                    .child(call.status)
                )
            )
            .child(div().text_size(11).text_color(t.muted).truncate().child(call.prompt || ""))
            .when(call.blocked_message, (el) =>
              el.child(div().text_size(11).text_color(t.blocked).child(`阻塞: ${call.blocked_message}`))
            )
            .when(call.reply_text, (el) =>
              el.child(div().text_size(11).text_color(t.done).truncate().child(`回传: ${call.reply_text.slice(0, 160)}`))
            )
            .when(active, (el) =>
              el.child(
                h_flex()
                  .gap(4)
                  .child(
                    this.pillButton(t, `call-jump-${call.id}`, "跳转目标", (_e, cx) => {
                      cx.spawn(async (cx) => {
                        await this.ctrl.focusPanel({ host_id: call.target_host_id, address: call.target_terminal }, "auto");
                        cx.notify();
                      });
                    })
                  )
                  .child(
                    this.pillButton(
                      t,
                      `call-cancel-${call.id}`,
                      "取消调用",
                      (_e, cx) => {
                        cx.spawn(async (cx) => {
                          await this.ctrl.cancelPanelCall(call.id, false);
                          cx.notify();
                        });
                      },
                      { danger: true, disabled: !vm.writesEnabled }
                    )
                  )
              )
            )
        );
      }
    }

    return items;
  }

  renderPanelCard(t, vm, p, livePaneCwd = null) {
    const key = `${p.host_id}:${p.address}`;
    const isSrc = vm.selectedSource && vm.selectedSource.host_id === p.host_id && vm.selectedSource.address === p.address;
    const isRenamingPanel = this.renamingPanelKey === key && p.state !== "finished";
    const preview = vm.panelPreviews[key];
    const showPreview = this.expandedPreviews.has(key);
    const stWord = p.osc_state || p.state || "live";
    const isUrgent = p.osc_state === "blocked" || p.osc_state === "error";
    let displayCwd = p.cwd || "";
    if (livePaneCwd && livePaneCwd.size > 0) {
      const alias = this.ctrl.state.hostBindings[p.host_id];
      if (alias !== undefined) {
        const qualified = alias ? `${alias}/${p.address}` : p.address;
        if (livePaneCwd.has(qualified)) {
          displayCwd = livePaneCwd.get(qualified);
        }
      }
    }

    const card = v_flex()
      .w_full()
      .p(8)
      .gap(6)
      .rounded(8)
      .bg(t.surface)
      .border_1()
      .border_color(isSrc ? t.accent : isUrgent ? t.blocked : t.border)
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .gap(6)
          .child(
            h_flex()
              .flex_1()
              .min_w_0()
              .items_center()
              .gap(6)
              .child(div().w(8).h(8).rounded(4).flex_shrink_0().bg(this.statusColor(t, stWord)))
              .child(
                div()
                  .flex_1()
                  .min_w_0()
                  .text_size(12)
                  .font_semibold()
                  .text_color(t.foreground)
                  .truncate()
                  .child(`${p.host_name || p.host_id} · ${p.name || p.address}`)
              )
          )
          .child(
            div()
              .px(6)
              .py(2)
              .rounded(4)
              .bg(t.raised)
              .text_size(10)
              .text_color(this.statusColor(t, stWord))
              .child(stWord)
          )
      )
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .gap(8)
          .child(
            div()
              .flex_shrink_0()
              .text_size(11)
              .text_color(t.muted)
              .child(
                p.labels?.["cohere.call_source"]
                  ? `${p.address} · from ${p.labels["cohere.call_source"]}`
                  : p.labels?.["cohere.created_by"]
                    ? `${p.address} · by ${p.labels["cohere.created_by"]}`
                    : p.address
              )
          )
          .when(displayCwd, (row) =>
            row.child(
              div()
                .flex_1()
                .min_w_0()
                .overflow_hidden()
                .whitespace_nowrap()
                .text_ellipsis_start()
                .text_right()
                .text_size(11)
                .text_color(t.muted)
                .child(displayCwd)
            )
          )
      )
      .when(p.osc_message, (el) =>
        el.child(
          div()
            .w_full()
            .text_size(11)
            .text_color(t.dim || t.muted)
            .truncate()
            .child(p.osc_message)
        )
      )
      .child(
        h_flex()
          .w_full()
          .gap(4)
          .flex_wrap()
          .child(
            this.pillButton(t, `p-focus-${key}`, "聚焦", (_e, cx) => {
              cx.spawn(async (cx) => {
                await this.ctrl.focusPanel(p, "auto");
                cx.notify();
              });
            })
          )
          .child(
            this.pillButton(
              t,
              `p-read-${key}`,
              showPreview ? "收起预览" : "预览",
              (_e, cx) => {
                if (showPreview) {
                  this.expandedPreviews.delete(key);
                  cx.notify();
                  return;
                }
                this.expandedPreviews.add(key);
                cx.spawn(async (cx) => {
                  await this.ctrl.readPanel(p.host_id, p.address, 60);
                  cx.notify();
                });
              },
              { active: showPreview, disabled: !vm.writesEnabled }
            )
          )
          .child(
            this.pillButton(
              t,
              `p-send-${key}`,
              "发消息",
              (_e, cx) => {
                this.openComposer("send", p);
                cx.notify();
              },
              { disabled: !vm.writesEnabled }
            )
          )
          .child(
            this.pillButton(
              t,
              `p-call-${key}`,
              "调用/回传",
              (_e, cx) => {
                this.openComposer("call", p);
                cx.notify();
              },
              { primary: true, disabled: !vm.writesEnabled }
            )
          )
          .when(vm.selectedSource && !isSrc, (row) =>
            row.child(
              this.pillButton(
                t,
                `p-handoff-${key}`,
                "转交上下文",
                (_e, cx) => {
                  this.openComposer("handoff", p);
                  cx.notify();
                },
                { disabled: !vm.writesEnabled }
              )
            )
          )
          .when(p.state !== "finished", (row) =>
            row.child(
              this.pillButton(
                t,
                `p-rename-${key}`,
                isRenamingPanel ? "收起改名" : "改名",
                (_e, cx) => {
                  if (isRenamingPanel) {
                    this.renamePanelState.blur();
                    this.renamingPanelKey = null;
                  } else {
                    this.renamingPanelKey = key;
                    this.renamePanelState.set_value(p.name || "");
                    this.renamePanelState.focus();
                  }
                  cx.notify();
                },
                { active: isRenamingPanel, disabled: !vm.writesEnabled }
              )
            )
          )
          .child(
            this.pillButton(
              t,
              `p-src-${key}`,
              isSrc ? "★ 当前源" : "设为源",
              (_e, cx) => {
                this.ctrl.setSourcePanel(isSrc ? null : p);
                cx.notify();
              },
              { active: isSrc }
            )
          )
          .child(
            this.pillButton(
              t,
              `p-int-${key}`,
              "中断",
              (_e, cx) => {
                cx.spawn(async (cx) => {
                  await this.ctrl.interruptPanel(p.host_id, p.address);
                  cx.notify();
                });
              },
              { disabled: !vm.writesEnabled }
            )
          )
          .child(
            this.pillButton(
              t,
              `p-kill-${key}`,
              "结束",
              (_e, cx) => {
                cx.spawn(async (cx) => {
                  await this.ctrl.killPanel(p.host_id, p.address);
                  cx.notify();
                });
              },
              { danger: true, disabled: !vm.writesEnabled }
            )
          )
      );

    if (isRenamingPanel) {
      card.child(
        h_flex()
          .w_full()
          .gap(4)
          .items_center()
          .child(
            Input.new(this.renamePanelState)
              .flex_1()
              .min_w_0()
              .px(8)
              .py(4)
              .rounded(5)
              .bg(t.background)
              .border_1()
              .border_color(t.input)
              .text_size(12)
              .text_color(t.foreground)
          )
          .child(
            this.pillButton(
              t,
              `p-rename-save-${key}`,
              "保存",
              (_e, cx) => {
                const nextName = this.renamePanelState.value().trim();
                this.renamePanelState.blur();
                cx.spawn(async (cx) => {
                  const res = await this.ctrl.renamePanel(p.host_id, p.address, nextName);
                  if (res?.ok) {
                    this.renamingPanelKey = null;
                  }
                  cx.notify();
                });
              },
              { primary: true, disabled: !vm.writesEnabled }
            )
          )
          .child(
            this.pillButton(t, `p-rename-cancel-${key}`, "取消", (_e, cx) => {
              this.renamePanelState.blur();
              this.renamingPanelKey = null;
              cx.notify();
            })
          )
      );
    }

    if (showPreview) {
      const text = preview?.text ? preview.text.slice(-1600) : "(加载中或屏幕为空...)";
      card.child(
        v_flex()
          .w_full()
          .max_h(180)
          .p(6)
          .rounded(5)
          .bg(t.background)
          .border_1()
          .border_color(t.border)
          .overflow_y_scrollbar()
          .child(div().text_size(11).text_color(t.foreground).child(text))
      );
    }

    const composer = this.renderComposer(t, vm, p);
    if (composer) card.child(composer);

    return card;
  }

  renderInboxTab(t, vm) {
    if (vm.cards.length === 0) {
      return [
        div()
          .w_full()
          .p(12)
          .rounded(8)
          .bg(t.surface)
          .border_1()
          .border_color(t.border)
          .text_size(12)
          .text_color(t.muted)
          .child("Inbox 清空：当前没有待审批任务或阻塞提醒。"),
      ];
    }
    return vm.cards.map((card) =>
      v_flex()
        .w_full()
        .p(10)
        .gap(6)
        .rounded(8)
        .bg(t.surface)
        .border_1()
        .border_color(card.severity === "critical" || card.severity === "high" ? t.blocked : t.border)
        .child(div().text_size(12).font_semibold().text_color(t.foreground).child(card.title))
        .child(div().text_size(11).text_color(t.muted).child(card.subtitle || ""))
        .child(
          h_flex()
            .w_full()
            .gap(4)
            .flex_wrap()
            .children(
              (card.actions || []).map((act, idx) =>
                this.pillButton(
                  t,
                  `card-${card.id}-${act.id}-${idx}`,
                  act.label,
                  (_e, cx) => {
                    cx.spawn(async (cx) => {
                      await this.ctrl.triggerCardAction(card, act);
                      this.syncBadge();
                      cx.notify();
                    });
                  },
                  {
                    primary: idx === 0 && act.kind !== "noop",
                    disabled: Boolean(card.actionsDisabled && act.kind !== "navigate" && act.kind !== "navigate_keep" && act.kind !== "navigate_panel" && act.kind !== "noop"),
                  }
                )
              )
            )
        )
    );
  }

  renderTasksTab(t, vm) {
    if (vm.tasks.length === 0) {
      return [div().p(10).text_size(12).text_color(t.muted).child("暂无任务。")];
    }
    return vm.tasks.map((task) =>
      v_flex()
        .w_full()
        .p(8)
        .gap(4)
        .rounded(6)
        .bg(t.surface)
        .border_1()
        .border_color(t.border)
        .child(
          h_flex()
            .w_full()
            .justify_between()
            .child(div().text_size(12).font_semibold().text_color(t.foreground).truncate().child(task.title || task.id))
            .child(div().text_size(10).text_color(this.statusColor(t, task.status)).child(task.status))
        )
        .child(div().text_size(11).text_color(t.muted).truncate().child(`${task.id}${task.wait_reason ? ` · ${task.wait_reason}` : ""}`))
    );
  }

  renderHostsTab(t, vm) {
    const items = [];
    if (vm.online && vm.localCoreId && !vm.localHostOnline) {
      items.push(
        v_flex()
          .w_full()
          .p(10)
          .gap(6)
          .rounded(8)
          .bg(t.surface)
          .border_1()
          .border_color(t.accent)
          .child(div().text_size(12).font_semibold().text_color(t.foreground).child("本机 (This computer) 尚未接入协调网络"))
          .child(
            div()
              .text_size(11)
              .text_color(t.muted)
              .child("点击一键启动反向桥接 worker（免开 sshd，开机连上、合盖秒级离线），与远端节点统一纳管并弹性调度。")
          )
          .child(
            h_flex()
              .w_full()
              .gap(6)
              .child(
                this.pillButton(
                  t,
                  "btn-connect-local-worker",
                  "接入本机 Agent",
                  (_e, cx) => {
                    cx.spawn(async (cx) => {
                      await this.ctrl.connectLocalWorker();
                      cx.notify();
                    });
                  },
                  { primary: true, disabled: !vm.writesEnabled }
                )
              )
          )
      );
    }

    if (vm.hosts.length === 0) {
      items.push(div().p(10).text_size(12).text_color(t.muted).child("暂无已注册节点。"));
      return items;
    }

    const schedOptions = [
      { id: "overflow", label: "常驻优先" },
      { id: "normal", label: "平等调度" },
      { id: "manual_only", label: "仅面板协同" },
    ];

    for (const h of vm.hosts) {
      const isRenaming = this.renamingHostId === h.id;
      const shortId = (h.id || "").slice(0, 8);
      const effectiveMode = h.schedule_mode || (h.ephemeral ? "overflow" : "normal");
      const sshDetail = h.ssh_target
        ? ` · ${h.ssh_target}${h.ssh_port ? `:${h.ssh_port}` : ""}`
        : "";
      const roleTag = h.ephemeral ? "临时" : "常驻";
      items.push(
        v_flex()
          .w_full()
          .p(8)
          .gap(6)
          .rounded(6)
          .bg(t.surface)
          .border_1()
          .border_color(isRenaming ? t.accent : t.border)
          .child(
            h_flex()
              .w_full()
              .items_center()
              .justify_between()
              .gap(6)
              .child(
                h_flex()
                  .flex_1()
                  .min_w_0()
                  .items_center()
                  .gap(6)
                  .child(
                    div()
                      .flex_1()
                      .min_w_0()
                      .text_size(12)
                      .font_semibold()
                      .text_color(t.foreground)
                      .truncate()
                      .child(h.name || h.id)
                  )
                  .child(
                    div()
                      .px(5)
                      .py(1)
                      .rounded(4)
                      .bg(t.raised)
                      .text_size(10)
                      .flex_shrink_0()
                      .text_color(h.ephemeral ? (t.working || t.accent) : t.muted)
                      .child(roleTag)
                  )
              )
              .child(
                h_flex()
                  .items_center()
                  .gap(6)
                  .flex_shrink_0()
                  .child(div().text_size(10).text_color(h.online ? t.done : t.blocked).child(h.online ? "online" : "offline"))
                  .child(
                    this.pillButton(
                      t,
                      `host-rename-btn-${h.id}`,
                      isRenaming ? "收起" : "改名",
                      (_e, cx) => {
                        if (isRenaming) {
                          this.renameHostState.blur();
                          this.renamingHostId = null;
                        } else {
                          this.renamingHostId = h.id;
                          this.renameHostState.set_value(h.name || "");
                          this.renameHostState.focus();
                        }
                        cx.notify();
                      },
                      { active: isRenaming, disabled: !vm.writesEnabled }
                    )
                  )
              )
          )
          .child(
            div()
              .text_size(11)
              .text_color(t.muted)
              .truncate()
              .child(`${h.transport_mode || "local_hc"} · slots ${h.used_resources?.slots || 0}/${h.total_resources?.slots || 0}${sshDetail}${shortId ? ` · id:${shortId}` : ""}`)
          )
          .child(
            h_flex()
              .w_full()
              .gap(4)
              .flex_wrap()
              .children(
                schedOptions.map((opt) =>
                  this.pillButton(
                    t,
                    `host-mode-${h.id}-${opt.id}`,
                    opt.label,
                    (_e, cx) => {
                      cx.spawn(async (cx) => {
                        await this.ctrl.configureHost(h.id, { schedule_mode: opt.id });
                        cx.notify();
                      });
                    },
                    { active: effectiveMode === opt.id, disabled: !vm.writesEnabled }
                  )
                )
              )
              .child(
                this.pillButton(
                  t,
                  `host-ephem-${h.id}`,
                  h.ephemeral ? "☑ 临时节点" : "☐ 常驻节点",
                  (_e, cx) => {
                    const nextEphem = !h.ephemeral;
                    cx.spawn(async (cx) => {
                      await this.ctrl.configureHost(h.id, {
                        ephemeral: nextEphem,
                        ...(nextEphem && !h.schedule_mode ? { schedule_mode: "overflow" } : {}),
                      });
                      cx.notify();
                    });
                  },
                  { active: Boolean(h.ephemeral), disabled: !vm.writesEnabled }
                )
              )
          )
          .when(isRenaming, (card) =>
            card.child(
              h_flex()
                .w_full()
                .gap(4)
                .items_center()
                .child(
                  Input.new(this.renameHostState)
                    .flex_1()
                    .min_w_0()
                    .px(8)
                    .py(4)
                    .rounded(5)
                    .bg(t.background)
                    .border_1()
                    .border_color(t.input)
                    .text_size(12)
                    .text_color(t.foreground)
                )
                .child(
                  this.pillButton(
                    t,
                    `host-rename-save-${h.id}`,
                    "保存",
                    (_e, cx) => {
                      const nextName = this.renameHostState.value().trim();
                      this.renameHostState.blur();
                      cx.spawn(async (cx) => {
                        const res = await this.ctrl.renameHost(h.id, nextName);
                        if (res?.ok) {
                          this.renamingHostId = null;
                        }
                        cx.notify();
                      });
                    },
                    { primary: true, disabled: !vm.writesEnabled }
                  )
                )
                .child(
                  this.pillButton(t, `host-rename-cancel-${h.id}`, "取消", (_e, cx) => {
                    this.renameHostState.blur();
                    this.renamingHostId = null;
                    cx.notify();
                  })
                )
            )
          )
      );
    }
    return items;
  }

  renderArtifactsTab(t, vm) {
    if (vm.artifacts.length === 0) {
      return [div().p(10).text_size(12).text_color(t.muted).child("暂无已验证产物。")];
    }
    return vm.artifacts.map((a) =>
      v_flex()
        .w_full()
        .p(8)
        .gap(3)
        .rounded(6)
        .bg(t.surface)
        .border_1()
        .border_color(t.border)
        .child(div().text_size(11).font_semibold().text_color(t.foreground).truncate().child(a.logical_uri))
        .child(
          div()
            .text_size(10)
            .text_color(t.muted)
            .truncate()
            .child(`${formatBytes(a.size_bytes)} · sha256:${(a.sha256 || "").slice(0, 12)} · ${a.is_effective ? "effective" : "pending"}`)
        )
    );
  }

  render(cx) {
    // Restart polling if the window became visible again.
    if (!checking() && !this.pollTask && herdrWindow()?.visible !== false) {
      this.startPolling(cx);
    }

    const t = theme();
    const vm = this.ctrl.getViewModel();
    const notice = this.renderNotice(t, vm);

    let bodyItems;
    switch (vm.activeTab) {
      case "inbox":
        bodyItems = this.renderInboxTab(t, vm);
        break;
      case "tasks":
        bodyItems = this.renderTasksTab(t, vm);
        break;
      case "hosts":
        bodyItems = this.renderHostsTab(t, vm);
        break;
      case "artifacts":
        bodyItems = this.renderArtifactsTab(t, vm);
        break;
      default:
        bodyItems = this.renderPanelsTab(t, vm);
        break;
    }

    return v_flex()
      .id("cohere-hc-root")
      .track_focus(this.focusHandle)
      .size_full()
      .bg(t.canvas || t.background)
      .text_color(t.foreground)
      .child(this.renderHeader(t, vm))
      .when(notice, (el) => el.child(notice))
      .child(
        v_flex()
          .id("cohere-hc-scroll")
          .flex_1()
          .w_full()
          .p(10)
          .gap(8)
          .overflow_y_scrollbar()
          .children(bodyItems)
      );
  }
}
