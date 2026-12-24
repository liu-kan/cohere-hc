// Cohere HC native Herdr App Mod (gpui-kit + gpui-base + herdr).
// Sculpted multi-node Agent Panel orchestration UI modeled on inset-grouped session lists,
// atmospheric two-zone host cards, and click-through host monitoring dashboards.

import { View, div, svg, image } from "gpui-kit";
import { v_flex, h_flex, InputState, Input, TextareaState, Textarea } from "gpui-base";
import {
  exec,
  hc,
  run,
  theme,
  panes,
  agents,
  focused,
  layout,
  props,
  closeOverlay,
  window as herdrWindow,
  checking,
  notify,
  nextCommand,
  setBadge,
  home,
} from "herdr";
import { createModController } from "./controller.js";
import { formatBytes } from "./cards.js";
import {
  withAlpha,
  resolveThemeBorders,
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
} from "./ui_helpers.js";

const AGENT_PRESETS = [
  { id: "claude", label: "Claude", argv: ["claude"] },
  { id: "codex", label: "Codex", argv: ["codex", "--no-daemon"] },
  { id: "gemini", label: "Gemini", argv: ["gemini"] },
  { id: "pi", label: "Pi", argv: ["pi"] },
  { id: "cohere-lead", label: "Lead", argv: ["cohere-lead"] },
  { id: "cohere-worker", label: "Worker", argv: ["cohere-worker"] },
  { id: "shell", label: "Shell", argv: ["sh"] },
];

const PRIMARY_TABS = [
  { id: "panels", label: "会话" },
  { id: "hosts", label: "主机" },
  { id: "inbox", label: "审批" },
  { id: "tasks", label: "任务" },
];

const GROUP_DISPLAY_TITLES = {
  needs_attention: "待处理",
  done: "已完成",
  working: "运行中",
  idle: "空闲",
  live: "终端",
  finished: "已结束",
};

const SCHED_OPTIONS = [
  { id: "overflow", short: "常驻优先", label: "常驻优先" },
  { id: "normal", short: "平等", label: "平等调度" },
  { id: "manual_only", short: "仅协同", label: "仅面板协同" },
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

    // Navigation & filter state
    this.selectedPanelKey = null;
    this.panelFilter = "all"; // all | attention | working | done
    this.panelHostFilter = ""; // optional host_id filter when jumping from Host Detail
    this.hostFilter = "all"; // all | online | permanent | ephemeral
    this.selectedHostId = null; // when set in hosts tab, renders Host Detail dashboard
    this.tasksSubTab = "tasks"; // tasks | artifacts

    // Spawn drawer state
    this.showSpawnForm = false;
    this.spawnHostId = "";
    this.spawnPreset = "claude";
    this.spawnInSpace = true;
    this.spawnNameState = InputState.new({ placeholder: "面板名称 (可选，如 reviewer)" });
    this.spawnCwdState = InputState.new({ placeholder: "工作目录 (可选)" });
    this.spawnPromptState = TextareaState.new({ placeholder: "初始提示词 (可选)", rows: 2 });

    // Per-panel active composer: null | { mode: "send" | "call" | "handoff", hostId, address, hostName }
    this.activeComposer = null;
    this.composerIfIdle = false;
    this.composerAutoReply = true;
    this.composerTextState = TextareaState.new({ placeholder: "输入指令或子任务提示词...", rows: 3 });
    this.composerResultFileState = InputState.new({ placeholder: "目标机结果文件路径 (可选)" });

    // Inline rename states (created once in init, released in close)
    this.renamingHostId = null;
    this.renameHostState = InputState.new({ placeholder: "输入新主机名称 (如 gpu-node)" });
    this.renamingPanelKey = null;
    this.renamePanelState = InputState.new({ placeholder: "输入面板名称 (留空恢复默认)" });

    // Expanded screen previews & collapsed session groups
    this.expandedPreviews = new Set();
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

    if (checking()) return;

    this.syncLocalHostBindings(cx);
    this.startPolling(cx);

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
        // Non-fatal: preview/send/call still work via coordinator.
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

  palette(t) {
    const borders = resolveThemeBorders(t, checking() ? null : layout());
    const warm = t.working || "#E5B48C";
    const emerald = t.done || "#34D399";
    const coral = t.blocked || "#F87171";
    const sky = t.accent || "#38BDF8";
    const muted = t.muted || "#9CA3AF";
    const dim = t.dim || muted;
    const fg = t.foreground || "#F3F4F6";
    const surface = t.surface || "#1F2126";
    const raised = t.raised || "#282A30";
    const selected = t.selected || raised;
    const canvas = t.canvas || t.background || "#16181C";
    const chrome = t.chrome || canvas;
    const border = borders.line;
    const hover = t.hover || "#30333B";
    const input = t.input || border;
    const solid = t.solid || fg;
    const solidFg = t.solid_foreground || canvas;
    return {
      warm,
      emerald,
      coral,
      sky,
      muted,
      dim,
      fg,
      surface,
      raised,
      selected,
      canvas,
      chrome,
      border,
      borderCard: borders.card,
      borderHairline: borders.hairline,
      borderPill: borders.pill,
      activeNeutralBorder: borders.activeNeutralBorder,
      activeUnderline: borders.activeUnderline,
      hover,
      input,
      solid,
      solidFg,
    };
  }

  statusColor(t, st) {
    const p = this.palette(t);
    switch (String(st || "").toLowerCase()) {
      case "working":
        return p.warm;
      case "blocked":
      case "error":
      case "failed":
        return p.coral;
      case "done":
      case "replied":
        return p.emerald;
      case "idle":
        return p.muted;
      default:
        return p.dim;
    }
  }

  /** Builds a live lookup map from herdr-app panes() & agents() for zero-latency cwd and brand detection. */
  buildLiveMetaMaps() {
    const byTerm = new Map();
    const openSet = new Set();
    for (const pane of panes() || []) {
      if (!pane?.terminal) continue;
      openSet.add(pane.terminal);
      byTerm.set(pane.terminal, {
        cwd: pane.cwd || "",
        app: pane.app || "",
        program: pane.program || null,
        title: pane.title || "",
      });
    }
    for (const ag of agents() || []) {
      if (!ag?.address) continue;
      const prev = byTerm.get(ag.address) || {};
      byTerm.set(ag.address, {
        cwd: prev.cwd || "",
        app: ag.app || prev.app || "",
        program: ag.program || prev.program || null,
        title: ag.title || prev.title || "",
      });
    }
    return { byTerm, openSet };
  }

  resolveLiveMeta(panel, liveMaps) {
    if (!panel || !liveMaps) return null;
    const alias = this.ctrl.state.hostBindings[panel.host_id];
    if (alias !== undefined) {
      const qualified = alias ? `${alias}/${panel.address}` : panel.address;
      if (liveMaps.byTerm.has(qualified)) {
        return { meta: liveMaps.byTerm.get(qualified), qualified, isOpen: liveMaps.openSet.has(qualified), navigable: true };
      }
      return { meta: null, qualified, isOpen: false, navigable: true };
    }
    if (panel.hc_machine_name) {
      const qualified = `${panel.hc_machine_name}/${panel.address}`;
      return {
        meta: liveMaps.byTerm.get(qualified) || null,
        qualified,
        isOpen: liveMaps.openSet.has(qualified),
        navigable: true,
      };
    }
    if (liveMaps.byTerm.has(panel.address)) {
      return { meta: liveMaps.byTerm.get(panel.address), qualified: panel.address, isOpen: true, navigable: true };
    }
    return { meta: null, qualified: panel.address, isOpen: false, navigable: false };
  }

  buildHostLiveMetaMap(panels, liveMaps) {
    const out = new Map();
    for (const p of panels || []) {
      const resolved = this.resolveLiveMeta(p, liveMaps);
      if (resolved?.meta) {
        out.set(`${p.host_id}:${p.address}`, resolved.meta);
      }
    }
    return out;
  }

  iconButton(t, id, iconFile, onClick, opts = {}) {
    const p = this.palette(t);
    const size = opts.size || 26;
    const iconSize = opts.iconSize || 13;
    const active = Boolean(opts.active);
    const disabled = Boolean(opts.disabled);
    const fg = opts.color || (active ? p.warm : p.muted);
    const bg = active ? withAlpha(p.warm, "22") : withAlpha(p.raised, "88");
    const borderCol = active ? withAlpha(p.warm, "66") : p.borderPill;

    return div()
      .id(id)
      .w(size)
      .h(size)
      .flex()
      .flex_shrink_0()
      .items_center()
      .justify_center()
      .rounded(8)
      .bg(bg)
      .border_1()
      .border_color(borderCol)
      .when(!disabled, (el) =>
        el
          .cursor_pointer()
          .hover((s) => s.bg(p.hover).border_color(p.border))
          .on_click(onClick)
      )
      .when(disabled, (el) => el.opacity(0.4))
      .child(svg(`mods/cohere-hc/icons/${iconFile}`).w(iconSize).h(iconSize).text_color(fg));
  }

  filterPill(t, id, label, active, onClick, toneColor = null) {
    const p = this.palette(t);
    const accent = toneColor || p.fg;
    const bg = active
      ? toneColor
        ? withAlpha(toneColor, "29")
        : p.selected
      : withAlpha(p.surface, "cc");
    const borderCol = active
      ? toneColor
        ? withAlpha(toneColor, "77")
        : p.activeNeutralBorder
      : p.borderPill;
    const fg = active ? (toneColor || p.fg) : p.muted;

    return div()
      .id(id)
      .px(10)
      .py(3)
      .rounded_full()
      .bg(bg)
      .border_1()
      .border_color(borderCol)
      .text_size(11)
      .font_medium()
      .text_color(fg)
      .whitespace_nowrap()
      .cursor_pointer()
      .hover((s) => s.bg(active ? bg : p.hover).text_color(active ? fg : p.fg))
      .on_click(onClick)
      .child(label);
  }

  actionButton(t, id, label, onClick, opts = {}) {
    const p = this.palette(t);
    const primary = Boolean(opts.primary);
    const danger = Boolean(opts.danger);
    const active = Boolean(opts.active);
    const disabled = Boolean(opts.disabled);
    const iconFile = opts.icon || "";
    const compact = Boolean(opts.compact);

    const bg = primary
      ? p.warm
      : danger
        ? withAlpha(p.coral, "1e")
        : active
          ? withAlpha(p.warm, "22")
          : p.raised;
    const fg = primary
      ? "#181512"
      : danger
        ? p.coral
        : active
          ? p.warm
          : p.fg;
    const borderCol = primary
      ? withAlpha(p.warm, "cc")
      : danger
        ? withAlpha(p.coral, "55")
        : active
          ? withAlpha(p.warm, "77")
          : p.borderPill;

    return h_flex()
      .id(id)
      .px(compact ? 8 : 10)
      .py(compact ? 4 : 6)
      .gap(4)
      .items_center()
      .justify_center()
      .rounded(compact ? 6 : 9)
      .bg(bg)
      .border_1()
      .border_color(borderCol)
      .text_size(compact ? 11 : 12)
      .font_medium()
      .text_color(fg)
      .whitespace_nowrap()
      .when(Boolean(opts.flex1), (el) => el.flex_1().min_w_0())
      .when(!disabled, (el) =>
        el
          .cursor_pointer()
          .hover((s) =>
            s.bg(
              primary
                ? withAlpha(p.warm, "e6")
                : danger
                  ? withAlpha(p.coral, "33")
                  : p.hover
            )
          )
          .on_click(onClick)
      )
      .when(disabled, (el) => el.opacity(0.42))
      .when(Boolean(iconFile), (el) =>
        el.child(svg(`mods/cohere-hc/icons/${iconFile}`).w(12).h(12).flex_shrink_0().text_color(fg))
      )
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
    const pr = props();
    if (pr?.overlay) {
      closeOverlay(pr.overlay);
      return;
    }
    if (pr?.pane) {
      run("pane.close", { pane: pr.pane });
      return;
    }
    const blockId = findModBlock(layout(), "cohere-hc")?.id || "cohere-hc";
    run("layout.hide", { id: blockId });
    notify({
      title: "Cohere HC 面板已隐藏",
      body: `点此恢复，或用命令面板打开 Cohere HC: Open / Toggle Overlay 再点「恢复侧栏」（id: ${blockId}）`,
      level: "info",
      timeout: 5000,
      action: { name: "layout.show", args: { id: blockId } },
    });
  }

  renderHeader(t, vm) {
    const p = this.palette(t);
    const pill = formatClusterPill(vm);
    const statusDotColor =
      pill.state === "online" ? p.emerald : pill.state === "degraded" ? p.warm : p.coral;

    const pr = props();
    const win = herdrWindow();
    const isOverlay = Boolean(pr?.overlay);
    const dockedBlock = isOverlay ? findModBlock(layout(), "cohere-hc") : null;
    const needsMacTrafficLightPad =
      !isOverlay &&
      win?.platform === "macos" &&
      win?.titlebar === "none" &&
      !win?.fullscreen;

    return v_flex()
      .w_full()
      .px(12)
      .pt(needsMacTrafficLightPad ? 38 : 10)
      .gap(8)
      .bg(p.chrome)
      .border_b_1()
      .border_color(p.borderCard)
      .child(
        // Row 1: Brand icon + title + live cluster pill + clean icon actions
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .gap(8)
          .child(
            h_flex()
              .flex_1()
              .min_w_0()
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
                      .bg(statusDotColor)
                      .border_2()
                      .border_color(p.chrome)
                  )
              )
              .child(
                v_flex()
                  .flex_1()
                  .min_w_0()
                  .gap(1)
                  .child(
                    div()
                      .text_size(13)
                      .font_semibold()
                      .text_color(p.fg)
                      .truncate()
                      .child("Cohere HC")
                  )
                  .child(
                    h_flex()
                      .items_center()
                      .gap(4)
                      .min_w_0()
                      .child(div().w(5).h(5).rounded_full().flex_shrink_0().bg(statusDotColor))
                      .child(
                        div()
                          .text_size(10)
                          .text_color(pill.state === "online" ? p.muted : statusDotColor)
                          .truncate()
                          .child(pill.text)
                      )
                  )
              )
          )
          .child(
            h_flex()
              .items_center()
              .gap(5)
              .flex_shrink_0()
              .when(Boolean(dockedBlock?.id), (row) =>
                row.child(
                  this.actionButton(
                    t,
                    "btn-restore-dock",
                    "恢复侧栏",
                    () => {
                      run("layout.show", { id: dockedBlock.id });
                      if (pr?.overlay) closeOverlay(pr.overlay);
                    },
                    { compact: true }
                  )
                )
              )
              .child(
                this.iconButton(
                  t,
                  "btn-header-spawn",
                  "ic-plus.svg",
                  (_e, cx) => {
                    this.ctrl.setActiveTab("panels");
                    this.showSpawnForm = !this.showSpawnForm;
                    cx.notify();
                  },
                  { active: this.showSpawnForm, disabled: !vm.writesEnabled }
                )
              )
              .child(
                this.iconButton(t, "btn-refresh", "ic-refresh.svg", (_e, cx) => {
                  cx.spawn(async (cx) => {
                    await this.ctrl.refresh();
                    this.syncBadge();
                    cx.notify();
                  });
                })
              )
              .child(
                this.iconButton(t, "btn-close-mod", "ic-close.svg", () => {
                  this.closePanel();
                })
              )
          )
      )
      .when(!vm.online && vm.lastError, (el) =>
        el.child(
          h_flex()
            .w_full()
            .px(8)
            .py(4)
            .rounded(6)
            .bg(withAlpha(p.coral, "18"))
            .border_1()
            .border_color(withAlpha(p.coral, "44"))
            .items_center()
            .gap(6)
            .child(svg("mods/cohere-hc/icons/ic-alert.svg").w(12).h(12).flex_shrink_0().text_color(p.coral))
            .child(div().flex_1().min_w_0().text_size(10).text_color(p.coral).truncate().child(vm.lastError))
        )
      )
      .child(
        // Row 2: Single-row underlined primary tabs (Photo 3 & 4 style)
        h_flex()
          .w_full()
          .items_center()
          .gap(4)
          .children(
            PRIMARY_TABS.map((tab) => {
              const active = vm.activeTab === tab.id || (tab.id === "tasks" && vm.activeTab === "artifacts");
              let count = 0;
              if (tab.id === "panels") count = vm.panelCount;
              else if (tab.id === "hosts") count = vm.hosts.length;
              else if (tab.id === "inbox") count = vm.inboxCount;
              else if (tab.id === "tasks") count = vm.tasks.length + vm.artifacts.length;
              const isAlertBadge = tab.id === "inbox" && count > 0;

              return v_flex()
                .id(`tab-${tab.id}`)
                .flex_1()
                .min_w_0()
                .items_center()
                .pt(4)
                .pb(0)
                .gap(6)
                .cursor_pointer()
                .hover((s) => s.text_color(p.fg))
                .on_click((_e, cx) => {
                  if (tab.id === "hosts" && vm.activeTab !== "hosts") {
                    this.selectedHostId = null;
                  }
                  this.ctrl.setActiveTab(tab.id);
                  if (tab.id === "panels" && vm.online) {
                    cx.spawn(async (cx) => {
                      await this.ctrl.refreshPanels("", false);
                      cx.notify();
                    });
                  }
                  cx.notify();
                })
                .child(
                  h_flex()
                    .items_center()
                    .gap(4)
                    .child(
                      div()
                        .text_size(12)
                        .font_semibold()
                        .whitespace_nowrap()
                        .text_color(active ? p.fg : p.muted)
                        .child(tab.label)
                    )
                    .when(count > 0, (row) =>
                      row.child(
                        div()
                          .px(4)
                          .py(1)
                          .rounded_full()
                          .bg(isAlertBadge ? withAlpha(p.coral, "26") : withAlpha(p.raised, "cc"))
                          .text_size(10)
                          .font_medium()
                          .text_color(isAlertBadge ? p.coral : active ? p.fg : p.dim)
                          .child(String(count))
                      )
                    )
                )
                .child(
                  div()
                    .w(active ? 22 : 0)
                    .h(2)
                    .rounded_full()
                    .bg(active ? p.activeUnderline : withAlpha(p.fg, "00"))
                );
            })
          )
      );
  }

  renderNotice(t, vm) {
    if (!vm.lastNotice) return null;
    const p = this.palette(t);
    const accent =
      vm.lastNotice.level === "error"
        ? p.coral
        : vm.lastNotice.level === "success"
          ? p.emerald
          : p.sky;
    return h_flex()
      .w_full()
      .px(12)
      .py(6)
      .gap(6)
      .items_center()
      .justify_between()
      .bg(withAlpha(accent, "16"))
      .border_b_1()
      .border_color(withAlpha(accent, "44"))
      .child(div().flex_1().min_w_0().text_size(11).text_color(p.fg).child(vm.lastNotice.text))
      .child(
        div()
          .id("btn-dismiss-notice")
          .w(18)
          .h(18)
          .flex()
          .items_center()
          .justify_center()
          .rounded(4)
          .cursor_pointer()
          .hover((s) => s.bg(withAlpha(p.fg, "18")))
          .on_click((_e, cx) => {
            this.ctrl.setNotice(null, "");
            cx.notify();
          })
          .child(svg("mods/cohere-hc/icons/ic-close.svg").w(10).h(10).text_color(p.muted))
      );
  }

  renderSpawnDrawer(t, vm) {
    if (!this.showSpawnForm) return null;
    const p = this.palette(t);
    const onlineHosts = (vm.hosts || []).filter((h) => h.online);
    const chosenHost = this.spawnHostId || (onlineHosts[0]?.id ?? "");

    return v_flex()
      .w_full()
      .p(12)
      .gap(10)
      .rounded(12)
      .bg(p.surface)
      .border_1()
      .border_color(withAlpha(p.warm, "66"))
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .child(
            h_flex()
              .items_center()
              .gap(6)
              .child(svg("mods/cohere-hc/icons/ic-sparkle.svg").w(13).h(13).text_color(p.warm))
              .child(div().text_size(12).font_semibold().text_color(p.fg).child("新建跨节点 Agent 会话"))
          )
          .child(
            this.actionButton(
              t,
              "btn-close-spawn",
              "收起",
              (_e, cx) => {
                this.showSpawnForm = false;
                cx.notify();
              },
              { compact: true }
            )
          )
      )
      .child(
        v_flex()
          .w_full()
          .gap(5)
          .child(div().text_size(10).font_medium().text_color(p.muted).child("目标主机"))
          .child(
            h_flex()
              .w_full()
              .gap(5)
              .flex_wrap()
              .children(
                onlineHosts.length > 0
                  ? onlineHosts.map((h) =>
                      this.filterPill(
                        t,
                        `spawn-host-${h.id}`,
                        h.name || h.id,
                        chosenHost === h.id,
                        (_e, cx) => {
                          this.spawnHostId = h.id;
                          cx.notify();
                        },
                        hostDotColor(h.name || h.id)
                      )
                    )
                  : [div().text_size(11).text_color(p.coral).child("暂无在线主机，请先到「主机」页接入")]
              )
          )
      )
      .child(
        v_flex()
          .w_full()
          .gap(5)
          .child(div().text_size(10).font_medium().text_color(p.muted).child("Agent 类型"))
          .child(
            h_flex()
              .w_full()
              .gap(4)
              .flex_wrap()
              .children(
                AGENT_PRESETS.map((preset) =>
                  this.filterPill(
                    t,
                    `spawn-preset-${preset.id}`,
                    preset.label,
                    this.spawnPreset === preset.id,
                    (_e, cx) => {
                      this.spawnPreset = preset.id;
                      cx.notify();
                    },
                    p.warm
                  )
                )
              )
          )
      )
      .child(
        v_flex()
          .w_full()
          .gap(6)
          .child(
            Input.new(this.spawnNameState)
              .w_full()
              .px(9)
              .py(5)
              .rounded(7)
              .bg(p.canvas)
              .border_1()
              .border_color(p.input)
              .text_size(12)
              .text_color(p.fg)
          )
          .child(
            h_flex()
              .w_full()
              .gap(5)
              .items_center()
              .child(
                Input.new(this.spawnCwdState)
                  .flex_1()
                  .min_w_0()
                  .px(9)
                  .py(5)
                  .rounded(7)
                  .bg(p.canvas)
                  .border_1()
                  .border_color(p.input)
                  .text_size(12)
                  .text_color(p.fg)
              )
              .child(
                this.actionButton(
                  t,
                  "btn-use-focused-cwd",
                  "当前目录",
                  (_e, cx) => {
                    const cwd = focused()?.cwd || "";
                    if (cwd) this.spawnCwdState.set_value(cwd);
                    cx.notify();
                  },
                  { compact: true }
                )
              )
          )
          .child(
            Textarea.new(this.spawnPromptState)
              .w_full()
              .h(56)
              .px(9)
              .py(5)
              .rounded(7)
              .bg(p.canvas)
              .border_1()
              .border_color(p.input)
              .text_size(12)
              .text_color(p.fg)
          )
      )
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .gap(6)
          .child(
            this.filterPill(
              t,
              "btn-toggle-space",
              this.spawnInSpace ? "在当前 Space 显示" : "仅后台启动",
              this.spawnInSpace,
              (_e, cx) => {
                this.spawnInSpace = !this.spawnInSpace;
                cx.notify();
              },
              p.sky
            )
          )
          .child(
            this.actionButton(
              t,
              "btn-confirm-spawn",
              "启动 Agent",
              (_e, cx) => {
                const preset = AGENT_PRESETS.find((pr) => pr.id === this.spawnPreset) || AGENT_PRESETS[0];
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
                    notify({ title: "Agent 会话已启动", body: `${req.name || preset.label} on ${chosenHost}`, level: "success" });
                  }
                  cx.notify();
                });
              },
              { primary: true, icon: "ic-sparkle.svg", disabled: !vm.writesEnabled || !chosenHost }
            )
          )
      );
  }

  renderComposer(t, vm, panel) {
    const comp = this.activeComposer;
    if (!comp || comp.hostId !== panel.host_id || comp.address !== panel.address) return null;
    const p = this.palette(t);

    const isCall = comp.mode === "call";
    const isHandoff = comp.mode === "handoff";
    const title = isCall
      ? `调用 ${panel.name || panel.address}${vm.selectedSource ? ` · 完成后回传 ${vm.selectedSource.address}` : ""}`
      : isHandoff
        ? `转交上下文 -> ${panel.name || panel.address}`
        : `发送消息 -> ${panel.name || panel.address}`;

    return v_flex()
      .w_full()
      .p(9)
      .gap(7)
      .rounded(9)
      .bg(p.canvas)
      .border_1()
      .border_color(withAlpha(p.warm, "66"))
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .child(div().flex_1().min_w_0().text_size(11).font_semibold().text_color(p.fg).truncate().child(title))
          .child(
            this.actionButton(
              t,
              "btn-close-comp",
              "取消",
              (_e, cx) => {
                this.composerTextState.blur();
                this.activeComposer = null;
                cx.notify();
              },
              { compact: true }
            )
          )
      )
      .child(
        Textarea.new(this.composerTextState)
          .w_full()
          .h(68)
          .px(8)
          .py(5)
          .rounded(7)
          .bg(p.surface)
          .border_1()
          .border_color(p.input)
          .text_size(12)
          .text_color(p.fg)
      )
      .when(isCall, (el) =>
        el.child(
          Input.new(this.composerResultFileState)
            .w_full()
            .px(8)
            .py(4)
            .rounded(7)
            .bg(p.surface)
            .border_1()
            .border_color(p.input)
            .text_size(11)
            .text_color(p.fg)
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
                this.filterPill(
                  t,
                  "btn-comp-ifidle",
                  this.composerIfIdle ? "仅 idle 发送" : "立即发送",
                  this.composerIfIdle,
                  (_e, cx) => {
                    this.composerIfIdle = !this.composerIfIdle;
                    cx.notify();
                  },
                  p.warm
                )
              )
              .when(isCall, (row) =>
                row.child(
                  this.filterPill(
                    t,
                    "btn-comp-autoreply",
                    this.composerAutoReply ? "自动回传" : "不回传",
                    this.composerAutoReply,
                    (_e, cx) => {
                      this.composerAutoReply = !this.composerAutoReply;
                      cx.notify();
                    },
                    p.emerald
                  )
                )
              )
          )
          .child(
            this.actionButton(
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
              { primary: true, compact: true, icon: isCall ? "ic-sparkle.svg" : "ic-send.svg", disabled: !vm.writesEnabled }
            )
          )
      );
  }

  renderStatusGlyph(t, panel) {
    const p = this.palette(t);
    if (panel.state === "finished") {
      return svg("mods/cohere-hc/icons/ic-idle.svg").w(14).h(14).flex_shrink_0().text_color(withAlpha(p.dim, "88"));
    }
    const osc = String(panel.osc_state || "").toLowerCase();
    if (osc === "working") {
      return svg("mods/cohere-hc/icons/ic-spinner.svg")
        .w(15)
        .h(15)
        .flex_shrink_0()
        .text_color(p.warm)
        .spin(1000);
    }
    if (osc === "done") {
      return svg("mods/cohere-hc/icons/ic-check.svg").w(15).h(15).flex_shrink_0().text_color(p.emerald);
    }
    if (osc === "blocked" || osc === "error") {
      return svg("mods/cohere-hc/icons/ic-alert.svg").w(15).h(15).flex_shrink_0().text_color(p.coral);
    }
    return svg("mods/cohere-hc/icons/ic-idle.svg").w(14).h(14).flex_shrink_0().text_color(withAlpha(p.muted, "aa"));
  }

  renderPanelRow(t, vm, panel, idx, liveMaps, userHome) {
    const p = this.palette(t);
    const key = `${panel.host_id}:${panel.address}`;
    const isExpanded = this.selectedPanelKey === key;
    const isSrc =
      vm.selectedSource &&
      vm.selectedSource.host_id === panel.host_id &&
      vm.selectedSource.address === panel.address;
    const isRenaming = this.renamingPanelKey === key && panel.state !== "finished";
    const preview = vm.panelPreviews[key];
    const showPreview = this.expandedPreviews.has(key);

    const live = this.resolveLiveMeta(panel, liveMaps);
    const brand = classifyAgentBrand(panel, live?.meta);
    const displayTitle = formatPanelTitle(panel, brand);
    const statusLabel = formatStatusLabel(panel);
    const stCol = this.statusColor(t, panel.state === "finished" ? "finished" : panel.osc_state || "live");
    const rawCwd = live?.meta?.cwd || panel.cwd || "";
    const shortCwd = formatCompactPath(rawCwd, userHome);
    const dotCol = hostDotColor(panel.host_name || panel.host_id);
    const originTag = panel.labels?.["cohere.call_source"]
      ? `from ${panel.labels["cohere.call_source"]}`
      : panel.labels?.["cohere.created_by"]
        ? `by ${panel.labels["cohere.created_by"]}`
        : "";

    const metaSegments = [panel.address];
    if (originTag) metaSegments.push(originTag);

    return v_flex()
      .id(`panel-row-${key}`)
      .w_full()
      .when(idx > 0 && !isExpanded, (el) => el.border_t_1().border_color(p.borderHairline))
      .when(isExpanded, (el) =>
        el
          .bg(withAlpha(p.warm, "0d"))
          .border_t_1()
          .border_b_1()
          .border_color(withAlpha(p.warm, "2b"))
      )
      .child(
        // Compact 2-line clickable row (Photo 1 & 4 style)
        h_flex()
          .id(`panel-head-${key}`)
          .w_full()
          .px(10)
          .py(9)
          .gap(10)
          .items_center()
          .cursor_pointer()
          .hover((s) => s.bg(isExpanded ? withAlpha(p.warm, "16") : withAlpha(p.hover, "88")))
          .on_click((_e, cx) => {
            this.selectedPanelKey = isExpanded ? null : key;
            cx.notify();
          })
          .child(
            // 34x34 Agent squircle tile + optional top-left amber pin badge for selected Source Panel
            div()
              .relative()
              .w(36)
              .h(36)
              .flex_shrink_0()
              .flex()
              .items_center()
              .justify_center()
              .child(image(brand.iconPath).w(34).h(34))
              .when(Boolean(isSrc), (wrap) =>
                wrap.child(
                  div()
                    .absolute()
                    .top(0)
                    .left(0)
                    .w(14)
                    .h(14)
                    .flex()
                    .items_center()
                    .justify_center()
                    .rounded_full()
                    .bg("#D97706")
                    .border_1()
                    .border_color(p.surface)
                    .child(svg("mods/cohere-hc/icons/ic-pin.svg").w(8).h(8).text_color("#FFF7ED"))
                )
              )
          )
          .child(
            // Center 2-line title + status/addr/cwd metadata
            v_flex()
              .flex_1()
              .min_w_0()
              .gap(3)
              .child(
                h_flex()
                  .w_full()
                  .min_w_0()
                  .items_center()
                  .gap(5)
                  .child(div().w(6).h(6).rounded_full().flex_shrink_0().bg(dotCol))
                  .child(
                    div()
                      .flex_shrink_0()
                      .text_size(12)
                      .font_semibold()
                      .text_color(withAlpha(p.fg, "cc"))
                      .child(panel.host_name || panel.host_id)
                  )
                  .child(div().flex_shrink_0().text_size(12).text_color(p.dim).child("·"))
                  .child(
                    div()
                      .flex_1()
                      .min_w_0()
                      .text_size(12)
                      .font_semibold()
                      .text_color(p.fg)
                      .truncate()
                      .child(displayTitle)
                  )
              )
              .child(
                h_flex()
                  .w_full()
                  .min_w_0()
                  .items_center()
                  .gap(5)
                  .child(
                    div()
                      .flex_shrink_0()
                      .text_size(11)
                      .font_medium()
                      .text_color(stCol)
                      .child(statusLabel)
                  )
                  .child(div().flex_shrink_0().text_size(11).text_color(p.dim).child("·"))
                  .child(
                    div()
                      .flex_shrink_0()
                      .text_size(11)
                      .text_color(p.muted)
                      .child(metaSegments.join(" · "))
                  )
                  .when(Boolean(shortCwd), (row) =>
                    row
                      .child(div().flex_shrink_0().text_size(11).text_color(p.dim).child("·"))
                      .child(
                        div()
                          .flex_1()
                          .min_w_0()
                          .overflow_hidden()
                          .whitespace_nowrap()
                          .text_ellipsis_start()
                          .text_size(11)
                          .text_color(p.muted)
                          .child(shortCwd)
                      )
                  )
              )
              .when(Boolean(panel.osc_message && (panel.osc_state === "blocked" || panel.osc_state === "error")), (col) =>
                col.child(
                  div()
                    .w_full()
                    .text_size(10)
                    .text_color(p.coral)
                    .truncate()
                    .child(panel.osc_message)
                )
              )
          )
          .child(
            // Right quick-focus button + animated status glyph
            h_flex()
              .items_center()
              .gap(6)
              .flex_shrink_0()
              .when(Boolean(live?.navigable), (right) =>
                right.child(
                  div()
                    .id(`p-qfocus-${key}`)
                    .w(24)
                    .h(24)
                    .flex()
                    .items_center()
                    .justify_center()
                    .rounded(6)
                    .bg(withAlpha(p.raised, "88"))
                    .cursor_pointer()
                    .hover((s) => s.bg(p.hover))
                    .on_click((_e, cx) => {
                      cx.stop_propagation();
                      cx.spawn(async (cx) => {
                        await this.ctrl.focusPanel(panel, "auto");
                        cx.notify();
                      });
                    })
                    .child(svg("mods/cohere-hc/icons/ic-focus.svg").w(12).h(12).text_color(p.muted))
                )
              )
              .child(this.renderStatusGlyph(t, panel))
          )
      )
      .when(isExpanded, (row) =>
        row.child(
          v_flex()
            .w_full()
            .px(10)
            .pb(10)
            .pt(2)
            .gap(7)
            .child(
              // 4 balanced primary action tiles
              h_flex()
                .w_full()
                .gap(5)
                .child(
                  this.actionButton(
                    t,
                    `p-call-${key}`,
                    "调用",
                    (_e, cx) => {
                      this.openComposer("call", panel);
                      cx.notify();
                    },
                    { primary: true, compact: true, flex1: true, icon: "ic-sparkle.svg", disabled: !vm.writesEnabled }
                  )
                )
                .child(
                  this.actionButton(
                    t,
                    `p-focus-${key}`,
                    "聚焦",
                    (_e, cx) => {
                      cx.spawn(async (cx) => {
                        await this.ctrl.focusPanel(panel, "auto");
                        cx.notify();
                      });
                    },
                    { compact: true, flex1: true, icon: "ic-focus.svg" }
                  )
                )
                .child(
                  this.actionButton(
                    t,
                    `p-read-${key}`,
                    showPreview ? "收起" : "预览",
                    (_e, cx) => {
                      if (showPreview) {
                        this.expandedPreviews.delete(key);
                        cx.notify();
                        return;
                      }
                      this.expandedPreviews.add(key);
                      cx.spawn(async (cx) => {
                        await this.ctrl.readPanel(panel.host_id, panel.address, 60);
                        cx.notify();
                      });
                    },
                    { compact: true, flex1: true, active: showPreview, icon: "ic-eye.svg", disabled: !vm.writesEnabled }
                  )
                )
                .child(
                  this.actionButton(
                    t,
                    `p-send-${key}`,
                    "发消息",
                    (_e, cx) => {
                      this.openComposer("send", panel);
                      cx.notify();
                    },
                    { compact: true, flex1: true, icon: "ic-send.svg", disabled: !vm.writesEnabled }
                  )
                )
            )
            .child(
              // Hairline-divided secondary strip (Photo 1 bottom-bar feel)
              h_flex()
                .w_full()
                .pt(5)
                .border_t_1()
                .border_color(p.borderHairline)
                .items_center()
                .justify_between()
                .gap(4)
                .flex_wrap()
                .child(
                  h_flex()
                    .items_center()
                    .gap(8)
                    .flex_wrap()
                    .child(
                      div()
                        .id(`p-src-${key}`)
                        .px(5)
                        .py(2)
                        .rounded(5)
                        .text_size(11)
                        .font_medium()
                        .text_color(isSrc ? p.warm : p.muted)
                        .cursor_pointer()
                        .hover((s) => s.bg(withAlpha(p.fg, "12")).text_color(p.fg))
                        .on_click((_e, cx) => {
                          this.ctrl.setSourcePanel(isSrc ? null : panel);
                          cx.notify();
                        })
                        .child(isSrc ? "★ 当前源" : "设为源")
                    )
                    .when(Boolean(vm.selectedSource && !isSrc), (bar) =>
                      bar.child(
                        div()
                          .id(`p-handoff-${key}`)
                          .px(5)
                          .py(2)
                          .rounded(5)
                          .text_size(11)
                          .text_color(p.muted)
                          .cursor_pointer()
                          .hover((s) => s.bg(withAlpha(p.fg, "12")).text_color(p.fg))
                          .on_click((_e, cx) => {
                            if (!vm.writesEnabled) return;
                            this.openComposer("handoff", panel);
                            cx.notify();
                          })
                          .child("转交上下文")
                      )
                    )
                    .when(panel.state !== "finished", (bar) =>
                      bar.child(
                        div()
                          .id(`p-rename-${key}`)
                          .px(5)
                          .py(2)
                          .rounded(5)
                          .text_size(11)
                          .text_color(isRenaming ? p.warm : p.muted)
                          .cursor_pointer()
                          .hover((s) => s.bg(withAlpha(p.fg, "12")).text_color(p.fg))
                          .on_click((_e, cx) => {
                            if (!vm.writesEnabled) return;
                            if (isRenaming) {
                              this.renamePanelState.blur();
                              this.renamingPanelKey = null;
                            } else {
                              this.renamingPanelKey = key;
                              this.renamePanelState.set_value(panel.name || "");
                              this.renamePanelState.focus();
                            }
                            cx.notify();
                          })
                          .child(isRenaming ? "收起改名" : "改名")
                      )
                    )
                    .child(
                      div()
                        .id(`p-int-${key}`)
                        .px(5)
                        .py(2)
                        .rounded(5)
                        .text_size(11)
                        .text_color(p.muted)
                        .cursor_pointer()
                        .hover((s) => s.bg(withAlpha(p.fg, "12")).text_color(p.fg))
                        .on_click((_e, cx) => {
                          if (!vm.writesEnabled) return;
                          cx.spawn(async (cx) => {
                            await this.ctrl.interruptPanel(panel.host_id, panel.address);
                            cx.notify();
                          });
                        })
                        .child("中断")
                    )
                )
                .child(
                  h_flex()
                    .id(`p-kill-${key}`)
                    .px(6)
                    .py(2)
                    .gap(3)
                    .items_center()
                    .rounded(5)
                    .cursor_pointer()
                    .hover((s) => s.bg(withAlpha(p.coral, "22")))
                    .when(!vm.writesEnabled, (el) => el.opacity(0.4))
                    .on_click((_e, cx) => {
                      if (!vm.writesEnabled) return;
                      cx.spawn(async (cx) => {
                        await this.ctrl.killPanel(panel.host_id, panel.address);
                        if (this.selectedPanelKey === key) this.selectedPanelKey = null;
                        cx.notify();
                      });
                    })
                    .child(svg("mods/cohere-hc/icons/ic-close.svg").w(10).h(10).text_color(p.coral))
                    .child(div().text_size(11).font_medium().text_color(p.coral).child("结束"))
                )
            )
            .when(isRenaming, (col) =>
              col.child(
                h_flex()
                  .w_full()
                  .gap(5)
                  .items_center()
                  .child(
                    Input.new(this.renamePanelState)
                      .flex_1()
                      .min_w_0()
                      .px(8)
                      .py(4)
                      .rounded(7)
                      .bg(p.canvas)
                      .border_1()
                      .border_color(p.input)
                      .text_size(12)
                      .text_color(p.fg)
                  )
                  .child(
                    this.actionButton(
                      t,
                      `p-rename-save-${key}`,
                      "保存",
                      (_e, cx) => {
                        const nextName = this.renamePanelState.value().trim();
                        this.renamePanelState.blur();
                        cx.spawn(async (cx) => {
                          const res = await this.ctrl.renamePanel(panel.host_id, panel.address, nextName);
                          if (res?.ok) this.renamingPanelKey = null;
                          cx.notify();
                        });
                      },
                      { primary: true, compact: true, disabled: !vm.writesEnabled }
                    )
                  )
                  .child(
                    this.actionButton(
                      t,
                      `p-rename-cancel-${key}`,
                      "取消",
                      (_e, cx) => {
                        this.renamePanelState.blur();
                        this.renamingPanelKey = null;
                        cx.notify();
                      },
                      { compact: true }
                    )
                  )
              )
            )
            .when(showPreview, (col) => {
              const text = preview?.text ? preview.text.slice(-1600) : "(加载中或屏幕为空...)";
              return col.child(
                v_flex()
                  .w_full()
                  .max_h(180)
                  .p(8)
                  .rounded(8)
                  .bg("#0D0F13")
                  .border_1()
                  .border_color(p.borderCard)
                  .overflow_y_scrollbar()
                  .child(div().text_size(11).line_height(1.4).text_color("#D1D5DB").child(text))
              );
            })
            .when(
              Boolean(
                this.activeComposer &&
                  this.activeComposer.hostId === panel.host_id &&
                  this.activeComposer.address === panel.address
              ),
              (col) => col.child(this.renderComposer(t, vm, panel))
            )
        )
      );
  }

  renderPanelsTab(t, vm) {
    const p = this.palette(t);
    const f = focused();
    const userHome = home() || "";
    const liveMaps = this.buildLiveMetaMaps();
    const { groups: filteredGroups, counts } = filterPanelGroups(
      vm.panelGroups || [],
      this.panelFilter,
      this.panelHostFilter
    );
    const hostNameMap = new Map((vm.hosts || []).map((h) => [h.id, h.name || h.id]));

    const items = [];

    // Filter pills row (Photo 4 style)
    items.push(
      h_flex()
        .w_full()
        .gap(6)
        .flex_wrap()
        .items_center()
        .child(
          this.filterPill(t, "pf-all", `全部 ${counts.all}`, this.panelFilter === "all", (_e, cx) => {
            this.panelFilter = "all";
            cx.notify();
          })
        )
        .when(counts.attention > 0 || this.panelFilter === "attention", (row) =>
          row.child(
            this.filterPill(
              t,
              "pf-attention",
              `待处理 ${counts.attention}`,
              this.panelFilter === "attention",
              (_e, cx) => {
                this.panelFilter = "attention";
                cx.notify();
              },
              p.coral
            )
          )
        )
        .child(
          this.filterPill(
            t,
            "pf-working",
            `运行中 ${counts.working}`,
            this.panelFilter === "working",
            (_e, cx) => {
              this.panelFilter = "working";
              cx.notify();
            },
            p.warm
          )
        )
        .child(
          this.filterPill(
            t,
            "pf-done",
            `已完成 ${counts.done}`,
            this.panelFilter === "done",
            (_e, cx) => {
              this.panelFilter = "done";
              cx.notify();
            },
            p.emerald
          )
        )
    );

    // Compact Source Panel chip + optional active Host filter chip
    items.push(
      h_flex()
        .w_full()
        .items_center()
        .justify_between()
        .gap(6)
        .flex_wrap()
        .child(
          vm.selectedSource
            ? h_flex()
                .id("src-active-chip")
                .px(9)
                .py(3)
                .gap(5)
                .items_center()
                .rounded_full()
                .bg(withAlpha(p.warm, "1e"))
                .border_1()
                .border_color(withAlpha(p.warm, "55"))
                .max_w("100%")
                .child(svg("mods/cohere-hc/icons/ic-pin.svg").w(10).h(10).flex_shrink_0().text_color(p.warm))
                .child(
                  div()
                    .flex_1()
                    .min_w_0()
                    .text_size(11)
                    .font_medium()
                    .text_color(p.warm)
                    .truncate()
                    .child(`源: ${vm.selectedSource.host_name} · ${vm.selectedSource.name || vm.selectedSource.address}`)
                )
                .child(
                  div()
                    .id("src-clear-btn")
                    .cursor_pointer()
                    .on_click((_e, cx) => {
                      this.ctrl.setSourcePanel(null);
                      cx.notify();
                    })
                    .child(svg("mods/cohere-hc/icons/ic-close.svg").w(10).h(10).text_color(p.warm))
                )
            : h_flex()
                .id("btn-use-focused-src")
                .px(9)
                .py(3)
                .gap(4)
                .items_center()
                .rounded_full()
                .bg(withAlpha(p.surface, "cc"))
                .border_1()
                .border_color(p.borderCard)
                .cursor_pointer()
                .hover((s) => s.bg(p.hover).border_color(p.border))
                .on_click((_e, cx) => {
                  const term = f?.terminal;
                  if (!term) {
                    this.ctrl.setNotice("error", "当前没有聚焦的终端面板");
                    cx.notify();
                    return;
                  }
                  const bare = term.includes("/") ? term.slice(term.lastIndexOf("/") + 1) : term;
                  const matched = (vm.panels || []).find((pn) => pn.address === term || pn.address === bare);
                  if (matched) {
                    this.ctrl.setSourcePanel(matched);
                    this.ctrl.setNotice("info", `已设源面板: ${matched.host_name}/${matched.name || matched.address}`);
                  } else {
                    this.ctrl.setSourcePanel({ host_id: vm.hosts[0]?.id || "", host_name: "local", address: bare });
                    this.ctrl.setNotice("info", `已设源面板: ${term}`);
                  }
                  cx.notify();
                })
                .child(svg("mods/cohere-hc/icons/ic-pin.svg").w(10).h(10).text_color(p.muted))
                .child(div().text_size(11).text_color(p.muted).child("取当前聚焦为源"))
        )
        .when(Boolean(this.panelHostFilter), (row) =>
          row.child(
            h_flex()
              .id("host-filter-chip")
              .px(9)
              .py(3)
              .gap(5)
              .items_center()
              .rounded_full()
              .bg(withAlpha(p.sky, "1e"))
              .border_1()
              .border_color(withAlpha(p.sky, "55"))
              .cursor_pointer()
              .on_click((_e, cx) => {
                this.panelHostFilter = "";
                cx.notify();
              })
              .child(
                div()
                  .text_size(11)
                  .text_color(p.sky)
                  .child(`节点: ${hostNameMap.get(this.panelHostFilter) || this.panelHostFilter.slice(0, 8)}`)
              )
              .child(svg("mods/cohere-hc/icons/ic-close.svg").w(10).h(10).text_color(p.sky))
          )
        )
    );

    const spawnDrawer = this.renderSpawnDrawer(t, vm);
    if (spawnDrawer) items.push(spawnDrawer);

    // Partial host fetch warning (compact)
    const hostErrEntries = Object.entries(vm.panelHostErrors || {});
    if (vm.online && hostErrEntries.length > 0) {
      items.push(
        v_flex()
          .w_full()
          .px(10)
          .py(7)
          .gap(3)
          .rounded(10)
          .bg(withAlpha(p.warm, "16"))
          .border_1()
          .border_color(withAlpha(p.warm, "44"))
          .child(div().text_size(11).font_semibold().text_color(p.warm).child("部分节点面板拉取失败"))
          .children(
            hostErrEntries.map(([hid, msg]) =>
              div()
                .text_size(10)
                .text_color(p.muted)
                .truncate()
                .child(`${hostNameMap.get(hid) || hid.slice(0, 8)}: ${msg}`)
            )
          )
      );
    }

    if (filteredGroups.length === 0) {
      items.push(
        v_flex()
          .w_full()
          .p(16)
          .gap(8)
          .items_center()
          .rounded(12)
          .bg(p.surface)
          .border_1()
          .border_color(p.borderCard)
          .child(
            div()
              .text_size(12)
              .text_color(p.muted)
              .child(
                !vm.online
                  ? "协调端离线，请检查 cohere-hc coord serve。"
                  : vm.panelCount === 0
                    ? "暂无在线会话，点击右上角 + 在任意节点启动 Agent。"
                    : "当前筛选条件下没有会话。"
              )
          )
          .when(this.panelFilter !== "all" || Boolean(this.panelHostFilter), (box) =>
            box.child(
              this.actionButton(
                t,
                "btn-reset-filters",
                "显示全部会话",
                (_e, cx) => {
                  this.panelFilter = "all";
                  this.panelHostFilter = "";
                  cx.notify();
                },
                { compact: true }
              )
            )
          )
      );
    }

    // Inset-grouped collapsible containers (Photo 4 architecture!)
    for (const group of filteredGroups) {
      const isCollapsed = this.collapsedPanelGroups.has(group.id);
      const accentColor = this.statusColor(t, group.statusKey);
      const groupTitle = GROUP_DISPLAY_TITLES[group.id] || group.label;

      items.push(
        v_flex()
          .w_full()
          .gap(5)
          .child(
            // Borderless minimalist section heading
            h_flex()
              .id(`panel-group-${group.id}`)
              .w_full()
              .px(4)
              .py(2)
              .items_center()
              .justify_between()
              .cursor_pointer()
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
                  .child(div().w(6).h(6).rounded_full().flex_shrink_0().bg(accentColor))
                  .child(div().text_size(11).font_semibold().text_color(accentColor).child(groupTitle))
                  .child(div().text_size(11).text_color(p.dim).child(`· ${group.count}`))
              )
              .child(
                svg(`mods/cohere-hc/icons/${isCollapsed ? "ic-chevron-right.svg" : "ic-chevron-down.svg"}`)
                  .w(12)
                  .h(12)
                  .text_color(p.dim)
              )
          )
          .when(!isCollapsed, (sec) =>
            sec.child(
              v_flex()
                .w_full()
                .rounded(12)
                .bg(p.surface)
                .border_1()
                .border_color(p.borderCard)
                .overflow_hidden()
                .children(
                  group.panels.map((panel, idx) =>
                    this.renderPanelRow(t, vm, panel, idx, liveMaps, userHome)
                  )
                )
            )
          )
      );
    }

    // Compact cross-panel call ledger
    if (vm.panelCalls.length > 0) {
      items.push(
        v_flex()
          .w_full()
          .gap(5)
          .pt(4)
          .child(
            div()
              .px(4)
              .text_size(11)
              .font_semibold()
              .text_color(p.muted)
              .child(`跨面板调用记录 · ${vm.panelCalls.length}`)
          )
          .child(
            v_flex()
              .w_full()
              .rounded(12)
              .bg(p.surface)
              .border_1()
              .border_color(p.borderCard)
              .overflow_hidden()
              .children(
                vm.panelCalls.slice(0, 10).map((call, idx) => {
                  const active = call.status === "waiting" || call.status === "blocked" || call.status === "pending_reply";
                  const stCol = this.statusColor(t, call.status);
                  return v_flex()
                    .w_full()
                    .px(10)
                    .py(8)
                    .gap(4)
                    .when(idx > 0, (el) => el.border_t_1().border_color(p.borderHairline))
                    .child(
                      h_flex()
                        .w_full()
                        .items_center()
                        .justify_between()
                        .gap(6)
                        .child(
                          div()
                            .flex_1()
                            .min_w_0()
                            .text_size(11)
                            .font_semibold()
                            .text_color(p.fg)
                            .truncate()
                            .child(`${call.source_terminal || "operator"} → ${call.target_terminal}`)
                        )
                        .child(
                          div()
                            .px(6)
                            .py(1)
                            .rounded_full()
                            .bg(withAlpha(stCol, "20"))
                            .text_size(10)
                            .text_color(stCol)
                            .child(call.status)
                        )
                    )
                    .child(div().text_size(11).text_color(p.muted).truncate().child(call.prompt || ""))
                    .when(Boolean(call.blocked_message), (el) =>
                      el.child(div().text_size(10).text_color(p.coral).truncate().child(`阻塞: ${call.blocked_message}`))
                    )
                    .when(Boolean(call.reply_text), (el) =>
                      el.child(div().text_size(10).text_color(p.emerald).truncate().child(`回传: ${call.reply_text.slice(0, 140)}`))
                    )
                    .when(active, (el) =>
                      el.child(
                        h_flex()
                          .gap(5)
                          .pt(2)
                          .child(
                            this.actionButton(
                              t,
                              `call-jump-${call.id}`,
                              "跳转目标",
                              (_e, cx) => {
                                cx.spawn(async (cx) => {
                                  await this.ctrl.focusPanel({ host_id: call.target_host_id, address: call.target_terminal }, "auto");
                                  cx.notify();
                                });
                              },
                              { compact: true }
                            )
                          )
                          .child(
                            this.actionButton(
                              t,
                              `call-cancel-${call.id}`,
                              "取消",
                              (_e, cx) => {
                                cx.spawn(async (cx) => {
                                  await this.ctrl.cancelPanelCall(call.id, false);
                                  cx.notify();
                                });
                              },
                              { danger: true, compact: true, disabled: !vm.writesEnabled }
                            )
                          )
                      )
                    );
                })
              )
          )
      );
    }

    return items;
  }

  renderHostCard(t, vm, h, liveMaps, hostLiveMeta) {
    const p = this.palette(t);
    const kind = classifyHostKind(h);
    const stats = summarizeHostActivity(h, vm.panels, vm.clusterStatus, hostLiveMeta);
    const transportLabel = formatTransportLabel(h);
    const effectiveMode = h.schedule_mode || (h.ephemeral ? "overflow" : "normal");
    const modeObj = SCHED_OPTIONS.find((o) => o.id === effectiveMode) || SCHED_OPTIONS[1];
    const shortId = (h.id || "").slice(0, 8);
    const addrLine = h.ssh_target
      ? `${h.ssh_target}${h.ssh_port ? `:${h.ssh_port}` : ""}`
      : shortId
        ? `id:${shortId}`
        : transportLabel;

    const statusBadgeText = h.online
      ? stats.rttMs !== null
        ? `在线 · ${stats.rttMs} ms · ${transportLabel}`
        : `在线 · ${transportLabel}`
      : `离线 · ${transportLabel}`;
    const statusCol = h.online ? p.emerald : p.coral;

    return v_flex()
      .id(`host-card-${h.id}`)
      .w_full()
      .rounded(14)
      .bg(p.surface)
      .border_1()
      .border_color(p.borderCard)
      .overflow_hidden()
      .cursor_pointer()
      .hover((s) => s.border_color(withAlpha(kind.accent, "88")))
      .on_click((_e, cx) => {
        this.selectedHostId = h.id;
        this.renamingHostId = null;
        cx.notify();
      })
      .child(
        // Upper atmospheric banner zone (Photo 3 style)
        v_flex()
          .w_full()
          .p(10)
          .gap(10)
          .bg(withAlpha(kind.bannerTint, "aa"))
          .child(
            h_flex()
              .w_full()
              .items_start()
              .justify_between()
              .gap(8)
              .child(
                v_flex()
                  .flex_1()
                  .min_w_0()
                  .gap(14)
                  .child(
                    h_flex()
                      .items_center()
                      .gap(5)
                      .px(8)
                      .py(3)
                      .rounded_full()
                      .bg("#0F1419cc")
                      .border_1()
                      .border_color(withAlpha(statusCol, "44"))
                      .child(div().w(6).h(6).rounded_full().flex_shrink_0().bg(statusCol))
                      .child(
                        div()
                          .text_size(10)
                          .font_medium()
                          .text_color(statusCol)
                          .truncate()
                          .child(statusBadgeText)
                      )
                  )
                  .child(
                    h_flex()
                      .items_center()
                      .gap(4)
                      .child(div().text_size(10).text_color(withAlpha(p.fg, "aa")).child("轻点查看节点详情与监控"))
                      .child(svg("mods/cohere-hc/icons/ic-chevron-right.svg").w(10).h(10).text_color(withAlpha(p.fg, "88")))
                  )
              )
              .child(
                // Right dark mini-terminal telemetry widget (Photo 3 preview card)
                v_flex()
                  .w(122)
                  .flex_shrink_0()
                  .p(7)
                  .gap(3)
                  .rounded(8)
                  .bg("#0C0E12e6")
                  .border_1()
                  .border_color(p.borderCard)
                  .child(
                    h_flex()
                      .gap(3)
                      .mb(2)
                      .child(div().w(4).h(4).rounded_full().bg("#EF4444"))
                      .child(div().w(4).h(4).rounded_full().bg("#F59E0B"))
                      .child(div().w(4).h(4).rounded_full().bg("#10B981"))
                  )
                  .child(
                    div()
                      .text_size(10)
                      .text_color("#9CA3AF")
                      .truncate()
                      .child(`$ panels ${stats.totalPanels}`)
                  )
                  .child(
                    div()
                      .text_size(10)
                      .text_color(stats.workingCount > 0 ? "#FBBF24" : "#34D399")
                      .truncate()
                      .child(`  ${stats.workingCount} run · ${stats.doneCount} done`)
                  )
                  .child(
                    div()
                      .text_size(10)
                      .text_color("#CBD5E1")
                      .truncate()
                      .child(`$ slots  ${h.used_resources?.slots || 0}/${h.total_resources?.slots || 0}`)
                  )
              )
          )
      )
      .child(
        // Lower identity bar (Photo 3 style)
        h_flex()
          .w_full()
          .px(11)
          .py(10)
          .gap(10)
          .items_center()
          .justify_between()
          .bg(p.surface)
          .border_t_1()
          .border_color(p.borderHairline)
          .child(
            h_flex()
              .flex_1()
              .min_w_0()
              .items_center()
              .gap(10)
              .child(image(kind.iconPath).w(36).h(36).flex_shrink_0())
              .child(
                v_flex()
                  .flex_1()
                  .min_w_0()
                  .gap(2)
                  .child(
                    h_flex()
                      .items_center()
                      .gap(6)
                      .min_w_0()
                      .child(
                        div()
                          .flex_1()
                          .min_w_0()
                          .text_size(13)
                          .font_semibold()
                          .text_color(p.fg)
                          .truncate()
                          .child(h.name || h.id)
                      )
                  )
                  .child(
                    div()
                      .text_size(11)
                      .text_color(p.muted)
                      .truncate()
                      .child(addrLine)
                  )
              )
          )
          .child(
            h_flex()
              .items_center()
              .gap(4)
              .flex_shrink_0()
              .child(
                div()
                  .px(6)
                  .py(2)
                  .rounded(6)
                  .bg(p.raised)
                  .border_1()
                  .border_color(p.borderCard)
                  .text_size(10)
                  .text_color(p.muted)
                  .child(modeObj.short)
              )
              .child(
                div()
                  .px(6)
                  .py(2)
                  .rounded(6)
                  .bg(h.ephemeral ? withAlpha(p.warm, "22") : p.raised)
                  .border_1()
                  .border_color(h.ephemeral ? withAlpha(p.warm, "55") : withAlpha(p.border, "aa"))
                  .text_size(10)
                  .text_color(h.ephemeral ? p.warm : p.muted)
                  .child(h.ephemeral ? "临时" : "常驻")
              )
          )
      );
  }

  renderGaugeBar(t, label, used, total, pct, color) {
    const p = this.palette(t);
    return v_flex()
      .w_full()
      .gap(4)
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .child(div().text_size(11).font_medium().text_color(p.fg).child(label))
          .child(
            div()
              .text_size(11)
              .text_color(p.muted)
              .child(total > 0 ? `${used} / ${total} (${pct}%)` : "未配置")
          )
      )
      .child(
        div()
          .w_full()
          .h(6)
          .rounded_full()
          .bg(withAlpha(p.border, "aa"))
          .overflow_hidden()
          .when(pct > 0, (track) =>
            track.child(div().w(`${pct}%`).h(6).rounded_full().bg(color))
          )
      );
  }

  renderHostDetail(t, vm, h, hostLiveMeta) {
    const p = this.palette(t);
    const kind = classifyHostKind(h);
    const stats = summarizeHostActivity(h, vm.panels, vm.clusterStatus, hostLiveMeta);
    const transportLabel = formatTransportLabel(h);
    const effectiveMode = h.schedule_mode || (h.ephemeral ? "overflow" : "normal");
    const isRenaming = this.renamingHostId === h.id;
    const statusCol = h.online ? p.emerald : p.coral;
    const addrLine = h.ssh_target
      ? `${h.ssh_target}${h.ssh_port ? `:${h.ssh_port}` : ""}`
      : (h.id || "").slice(0, 12);

    const items = [];

    // Back header
    items.push(
      h_flex()
        .w_full()
        .items_center()
        .justify_between()
        .child(
          h_flex()
            .id("btn-host-back")
            .px(8)
            .py(4)
            .gap(4)
            .items_center()
            .rounded_full()
            .bg(p.surface)
            .border_1()
            .border_color(p.borderCard)
            .cursor_pointer()
            .hover((s) => s.bg(p.hover))
            .on_click((_e, cx) => {
              this.selectedHostId = null;
              this.renamingHostId = null;
              cx.notify();
            })
            .child(svg("mods/cohere-hc/icons/ic-chevron-left.svg").w(12).h(12).text_color(p.fg))
            .child(div().text_size(11).font_medium().text_color(p.fg).child("返回主机列表"))
        )
        .child(
          div()
            .px(7)
            .py(2)
            .rounded_full()
            .bg(h.ephemeral ? withAlpha(p.warm, "22") : withAlpha(p.raised, "cc"))
            .text_size(10)
            .font_medium()
            .text_color(h.ephemeral ? p.warm : p.muted)
            .child(h.ephemeral ? "临时节点" : "常驻节点")
        )
    );

    // Hero identity card (Photo 2 top)
    items.push(
      v_flex()
        .w_full()
        .p(12)
        .gap(10)
        .rounded(14)
        .bg(p.surface)
        .border_1()
        .border_color(p.borderCard)
        .child(
          h_flex()
            .w_full()
            .gap(12)
            .items_center()
            .child(image(kind.iconPath).w(44).h(44).flex_shrink_0())
            .child(
              v_flex()
                .flex_1()
                .min_w_0()
                .gap(3)
                .child(div().text_size(15).font_semibold().text_color(p.fg).truncate().child(h.name || h.id))
                .child(div().text_size(11).text_color(p.muted).truncate().child(addrLine))
                .child(
                  h_flex()
                    .items_center()
                    .gap(5)
                    .child(div().w(6).h(6).rounded_full().flex_shrink_0().bg(statusCol))
                    .child(
                      div()
                        .text_size(11)
                        .font_medium()
                        .text_color(statusCol)
                        .child(
                          h.online
                            ? stats.rttMs !== null
                              ? `在线 · ${stats.rttMs} ms · ${transportLabel}`
                              : `在线 · ${transportLabel}`
                            : `离线 · ${transportLabel}`
                        )
                    )
                )
            )
        )
        .child(
          // 4 quick action tiles (Photo 2 style)
          h_flex()
            .w_full()
            .gap(5)
            .child(
              this.actionButton(
                t,
                `hd-spawn-${h.id}`,
                "新建",
                (_e, cx) => {
                  this.spawnHostId = h.id;
                  this.showSpawnForm = true;
                  this.ctrl.setActiveTab("panels");
                  cx.notify();
                },
                { primary: true, compact: true, flex1: true, icon: "ic-sparkle.svg", disabled: !vm.writesEnabled || !h.online }
              )
            )
            .child(
              this.actionButton(
                t,
                `hd-panels-${h.id}`,
                `会话 ${stats.totalPanels}`,
                (_e, cx) => {
                  this.panelHostFilter = h.id;
                  this.panelFilter = "all";
                  this.ctrl.setActiveTab("panels");
                  cx.notify();
                },
                { compact: true, flex1: true, icon: "ic-focus.svg" }
              )
            )
            .child(
              this.actionButton(
                t,
                `hd-ephem-${h.id}`,
                h.ephemeral ? "设常驻" : "设临时",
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
                { compact: true, flex1: true, active: Boolean(h.ephemeral), disabled: !vm.writesEnabled }
              )
            )
            .child(
              this.actionButton(
                t,
                `hd-rename-${h.id}`,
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
                { compact: true, flex1: true, active: isRenaming, disabled: !vm.writesEnabled }
              )
            )
        )
        .when(isRenaming, (card) =>
          card.child(
            h_flex()
              .w_full()
              .gap(5)
              .items_center()
              .child(
                Input.new(this.renameHostState)
                  .flex_1()
                  .min_w_0()
                  .px(8)
                  .py(4)
                  .rounded(7)
                  .bg(p.canvas)
                  .border_1()
                  .border_color(p.input)
                  .text_size(12)
                  .text_color(p.fg)
              )
              .child(
                this.actionButton(
                  t,
                  `host-rename-save-${h.id}`,
                  "保存",
                  (_e, cx) => {
                    const nextName = this.renameHostState.value().trim();
                    this.renameHostState.blur();
                    cx.spawn(async (cx) => {
                      const res = await this.ctrl.renameHost(h.id, nextName);
                      if (res?.ok) this.renamingHostId = null;
                      cx.notify();
                    });
                  },
                  { primary: true, compact: true, disabled: !vm.writesEnabled }
                )
              )
              .child(
                this.actionButton(
                  t,
                  `host-rename-cancel-${h.id}`,
                  "取消",
                  (_e, cx) => {
                    this.renameHostState.blur();
                    this.renamingHostId = null;
                    cx.notify();
                  },
                  { compact: true }
                )
              )
          )
        )
    );

    // Segmented Schedule Policy Card
    items.push(
      v_flex()
        .w_full()
        .p(11)
        .gap(7)
        .rounded(12)
        .bg(p.surface)
        .border_1()
        .border_color(p.borderCard)
        .child(div().text_size(11).font_semibold().text_color(p.muted).child("调度策略"))
        .child(
          h_flex()
            .w_full()
            .p(3)
            .gap(3)
            .rounded(9)
            .bg(p.canvas)
            .border_1()
            .border_color(p.borderHairline)
            .children(
              SCHED_OPTIONS.map((opt) => {
                const active = effectiveMode === opt.id;
                return div()
                  .id(`host-mode-${h.id}-${opt.id}`)
                  .flex_1()
                  .min_w_0()
                  .py(5)
                  .rounded(7)
                  .bg(active ? p.raised : withAlpha(p.canvas, "00"))
                  .border_1()
                  .border_color(active ? withAlpha(p.warm, "66") : withAlpha(p.canvas, "00"))
                  .text_size(11)
                  .font_medium()
                  .text_color(active ? p.warm : p.muted)
                  .flex()
                  .items_center()
                  .justify_center()
                  .when(vm.writesEnabled, (el) =>
                    el
                      .cursor_pointer()
                      .hover((s) => s.text_color(p.fg))
                      .on_click((_e, cx) => {
                        cx.spawn(async (cx) => {
                          await this.ctrl.configureHost(h.id, { schedule_mode: opt.id });
                          cx.notify();
                        });
                      })
                  )
                  .when(!vm.writesEnabled, (el) => el.opacity(0.45))
                  .child(opt.label);
              })
            )
        )
    );

    // Agent Session Breakdown Card (Photo 2 "AI 用量" style using REAL live panel counts!)
    items.push(
      v_flex()
        .w_full()
        .p(11)
        .gap(8)
        .rounded(12)
        .bg(p.surface)
        .border_1()
        .border_color(p.borderCard)
        .child(
          h_flex()
            .w_full()
            .items_center()
            .justify_between()
            .child(div().text_size(11).font_semibold().text_color(p.muted).child("Agent 会话分布"))
            .child(
              div()
                .px(6)
                .py(1)
                .rounded_full()
                .bg(p.raised)
                .text_size(10)
                .text_color(p.fg)
                .child(`${stats.totalPanels} 个活跃`)
            )
        )
        .child(
          stats.brandBreakdown.length > 0
            ? v_flex()
                .w_full()
                .gap(7)
                .children(
                  stats.brandBreakdown.map((b) =>
                    v_flex()
                      .w_full()
                      .gap(3)
                      .child(
                        h_flex()
                          .w_full()
                          .items_center()
                          .justify_between()
                          .child(
                            h_flex()
                              .items_center()
                              .gap(6)
                              .child(div().w(7).h(7).rounded_full().bg(b.accent))
                              .child(div().text_size(11).font_medium().text_color(p.fg).child(b.label))
                          )
                          .child(div().text_size(11).text_color(p.muted).child(`${b.count} 会话 · ${b.pct}%`))
                      )
                      .child(
                        div()
                          .w_full()
                          .h(5)
                          .rounded_full()
                          .bg(withAlpha(p.border, "aa"))
                          .overflow_hidden()
                          .child(div().w(`${b.pct}%`).h(5).rounded_full().bg(b.accent))
                      )
                  )
                )
            : div().text_size(11).text_color(p.dim).child("该节点暂无活跃会话。")
        )
    );

    // Resource & Connection Telemetry Card (Photo 2 "实时监控" style)
    const tot = h.total_resources || {};
    const usd = h.used_resources || {};
    items.push(
      v_flex()
        .w_full()
        .p(11)
        .gap(9)
        .rounded(12)
        .bg(p.surface)
        .border_1()
        .border_color(p.borderCard)
        .child(
          h_flex()
            .w_full()
            .items_center()
            .justify_between()
            .child(div().text_size(11).font_semibold().text_color(p.muted).child("节点资源与连接监控"))
            .child(div().text_size(10).text_color(p.dim).child(`运行 ${stats.workingCount} · 待处理 ${stats.blockedCount}`))
        )
        .child(this.renderGaugeBar(t, "执行槽位 Slots", usd.slots || 0, tot.slots || 0, stats.slotPct, p.warm))
        .when(Boolean(tot.cpu > 0), (el) =>
          el.child(this.renderGaugeBar(t, "CPU 核心", usd.cpu || 0, tot.cpu || 0, stats.cpuPct, p.sky))
        )
        .when(Boolean(tot.gpu > 0), (el) =>
          el.child(this.renderGaugeBar(t, "GPU 卡数", usd.gpu || 0, tot.gpu || 0, stats.gpuPct, p.emerald))
        )
        .when(Boolean(tot.memory_mb > 0), (el) =>
          el.child(
            this.renderGaugeBar(
              t,
              "内存 (MB)",
              usd.memory_mb || 0,
              tot.memory_mb || 0,
              stats.memPct,
              "#A78BFA"
            )
          )
        )
        .child(
          v_flex()
            .w_full()
            .pt(6)
            .border_t_1()
            .border_color(p.borderHairline)
            .gap(5)
            .child(
              h_flex()
                .w_full()
                .gap(8)
                .child(
                  v_flex()
                    .flex_1()
                    .min_w_0()
                    .gap(1)
                    .child(div().text_size(10).text_color(p.dim).child("连接通道"))
                    .child(div().text_size(11).font_medium().text_color(p.fg).truncate().child(transportLabel))
                )
                .child(
                  v_flex()
                    .flex_1()
                    .min_w_0()
                    .gap(1)
                    .child(div().text_size(10).text_color(p.dim).child("Core ID"))
                    .child(div().text_size(11).font_medium().text_color(p.fg).truncate().child((h.id || "").slice(0, 12)))
                )
            )
            .child(
              h_flex()
                .w_full()
                .gap(8)
                .child(
                  v_flex()
                    .flex_1()
                    .min_w_0()
                    .gap(1)
                    .child(div().text_size(10).text_color(p.dim).child("HC 版本"))
                    .child(div().text_size(11).font_medium().text_color(p.fg).truncate().child(h.hc_version || "—"))
                )
                .child(
                  v_flex()
                    .flex_1()
                    .min_w_0()
                    .gap(1)
                    .child(div().text_size(10).text_color(p.dim).child("测量 RTT"))
                    .child(
                      div()
                        .text_size(11)
                        .font_medium()
                        .text_color(stats.rttMs !== null ? p.emerald : p.muted)
                        .child(stats.rttMs !== null ? `${stats.rttMs} ms` : "—")
                    )
                )
            )
        )
    );

    return items;
  }

  renderHostsTab(t, vm) {
    const p = this.palette(t);
    const liveMaps = this.buildLiveMetaMaps();
    const hostLiveMeta = this.buildHostLiveMetaMap(vm.panels, liveMaps);

    // Inline Host Detail Dashboard (Photo 2)
    if (this.selectedHostId) {
      const target = (vm.hosts || []).find((h) => h.id === this.selectedHostId);
      if (target) {
        return this.renderHostDetail(t, vm, target, hostLiveMeta);
      }
      this.selectedHostId = null;
    }

    const allHosts = vm.hosts || [];
    const onlineCount = allHosts.filter((h) => h.online).length;
    const permCount = allHosts.filter((h) => !h.ephemeral).length;
    const ephemCount = allHosts.filter((h) => Boolean(h.ephemeral)).length;

    const filteredHosts = allHosts.filter((h) => {
      if (this.hostFilter === "online") return Boolean(h.online);
      if (this.hostFilter === "permanent") return !h.ephemeral;
      if (this.hostFilter === "ephemeral") return Boolean(h.ephemeral);
      return true;
    });

    const items = [];

    // Filter pills (Photo 3 style)
    items.push(
      h_flex()
        .w_full()
        .gap(6)
        .flex_wrap()
        .child(
          this.filterPill(t, "hf-all", `全部 ${allHosts.length}`, this.hostFilter === "all", (_e, cx) => {
            this.hostFilter = "all";
            cx.notify();
          })
        )
        .child(
          this.filterPill(t, "hf-online", `在线 ${onlineCount}`, this.hostFilter === "online", (_e, cx) => {
            this.hostFilter = "online";
            cx.notify();
          }, p.emerald)
        )
        .child(
          this.filterPill(t, "hf-perm", `常驻 ${permCount}`, this.hostFilter === "permanent", (_e, cx) => {
            this.hostFilter = "permanent";
            cx.notify();
          })
        )
        .when(ephemCount > 0 || this.hostFilter === "ephemeral", (row) =>
          row.child(
            this.filterPill(t, "hf-ephem", `临时 ${ephemCount}`, this.hostFilter === "ephemeral", (_e, cx) => {
              this.hostFilter = "ephemeral";
              cx.notify();
            }, p.warm)
          )
        )
    );

    // One-click local worker onboarding banner
    if (vm.online && vm.localCoreId && !vm.localHostOnline) {
      items.push(
        v_flex()
          .w_full()
          .p(12)
          .gap(8)
          .rounded(14)
          .bg(withAlpha(p.warm, "16"))
          .border_1()
          .border_color(withAlpha(p.warm, "55"))
          .child(
            h_flex()
              .items_center()
              .gap(8)
              .child(image("mods/cohere-hc/icons/host-macos.svg").w(32).h(32).flex_shrink_0())
              .child(
                v_flex()
                  .flex_1()
                  .min_w_0()
                  .gap(2)
                  .child(div().text_size(12).font_semibold().text_color(p.fg).child("本机尚未接入协调网络"))
                  .child(div().text_size(11).text_color(p.muted).child("免开 sshd 反向桥接，开机自动上线、合盖离线"))
              )
          )
          .child(
            this.actionButton(
              t,
              "btn-connect-local-worker",
              "一键接入本机 Agent",
              (_e, cx) => {
                cx.spawn(async (cx) => {
                  await this.ctrl.connectLocalWorker({
                    sleep: (ms) =>
                      new Promise((resolve) => {
                        cx.timer.after(ms, () => resolve());
                      }),
                  });
                  cx.notify();
                });
              },
              { primary: true, icon: "ic-sparkle.svg", disabled: !vm.writesEnabled }
            )
          )
      );
    }

    if (filteredHosts.length === 0) {
      items.push(
        div()
          .w_full()
          .p(16)
          .rounded(12)
          .bg(p.surface)
          .border_1()
          .border_color(p.borderCard)
          .text_size(12)
          .text_color(p.muted)
          .child(allHosts.length === 0 ? "暂无已注册主机节点。" : "当前筛选条件下没有匹配主机。")
      );
      return items;
    }

    for (const h of filteredHosts) {
      items.push(this.renderHostCard(t, vm, h, liveMaps, hostLiveMeta));
    }

    return items;
  }

  renderInboxTab(t, vm) {
    const p = this.palette(t);
    if (vm.cards.length === 0) {
      return [
        v_flex()
          .w_full()
          .p(20)
          .gap(6)
          .items_center()
          .rounded(14)
          .bg(p.surface)
          .border_1()
          .border_color(p.borderCard)
          .child(svg("mods/cohere-hc/icons/ic-check.svg").w(20).h(20).text_color(p.emerald))
          .child(div().text_size(12).font_semibold().text_color(p.fg).child("收件箱已清空"))
          .child(div().text_size(11).text_color(p.muted).child("当前没有待审批任务或阻塞提醒。")),
      ];
    }
    return vm.cards.map((card) => {
      const urgent = card.severity === "critical" || card.severity === "high";
      const accent = urgent ? p.coral : p.warm;
      return v_flex()
        .w_full()
        .p(12)
        .gap(8)
        .rounded(12)
        .bg(p.surface)
        .border_1()
        .border_color(withAlpha(accent, urgent ? "77" : "44"))
        .child(
          h_flex()
            .items_center()
            .gap(6)
            .child(svg(`mods/cohere-hc/icons/${urgent ? "ic-alert.svg" : "ic-sparkle.svg"}`).w(13).h(13).text_color(accent))
            .child(div().flex_1().min_w_0().text_size(12).font_semibold().text_color(p.fg).child(card.title))
        )
        .when(Boolean(card.subtitle), (el) =>
          el.child(div().text_size(11).line_height(1.4).text_color(p.muted).child(card.subtitle))
        )
        .child(
          h_flex()
            .w_full()
            .gap(5)
            .flex_wrap()
            .children(
              (card.actions || []).map((act, idx) =>
                this.actionButton(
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
                    compact: true,
                    disabled: Boolean(
                      card.actionsDisabled &&
                        act.kind !== "navigate" &&
                        act.kind !== "navigate_keep" &&
                        act.kind !== "navigate_panel" &&
                        act.kind !== "noop"
                    ),
                  }
                )
              )
            )
        );
    });
  }

  renderTasksAndArtifactsTab(t, vm) {
    const p = this.palette(t);
    const showingArtifacts = vm.activeTab === "artifacts" || this.tasksSubTab === "artifacts";
    const items = [];

    // 2-segment switcher: 调度任务 | 验证产物
    items.push(
      h_flex()
        .w_full()
        .p(3)
        .gap(3)
        .rounded(9)
        .bg(p.surface)
        .border_1()
        .border_color(p.borderCard)
        .child(
          div()
            .id("subtab-tasks")
            .flex_1()
            .py(5)
            .rounded(7)
            .bg(!showingArtifacts ? p.raised : withAlpha(p.surface, "00"))
            .text_size(11)
            .font_medium()
            .text_color(!showingArtifacts ? p.fg : p.muted)
            .flex()
            .items_center()
            .justify_center()
            .cursor_pointer()
            .on_click((_e, cx) => {
              this.tasksSubTab = "tasks";
              this.ctrl.setActiveTab("tasks");
              cx.notify();
            })
            .child(`调度任务 · ${vm.tasks.length}`)
        )
        .child(
          div()
            .id("subtab-artifacts")
            .flex_1()
            .py(5)
            .rounded(7)
            .bg(showingArtifacts ? p.raised : withAlpha(p.surface, "00"))
            .text_size(11)
            .font_medium()
            .text_color(showingArtifacts ? p.fg : p.muted)
            .flex()
            .items_center()
            .justify_center()
            .cursor_pointer()
            .on_click((_e, cx) => {
              this.tasksSubTab = "artifacts";
              this.ctrl.setActiveTab("tasks");
              cx.notify();
            })
            .child(`验证产物 · ${vm.artifacts.length}`)
        )
    );

    if (showingArtifacts) {
      if (vm.artifacts.length === 0) {
        items.push(
          div()
            .w_full()
            .p(16)
            .rounded(12)
            .bg(p.surface)
            .border_1()
            .border_color(p.borderCard)
            .text_size(12)
            .text_color(p.muted)
            .child("暂无已验证产物。")
        );
        return items;
      }
      items.push(
        v_flex()
          .w_full()
          .rounded(12)
          .bg(p.surface)
          .border_1()
          .border_color(p.borderCard)
          .overflow_hidden()
          .children(
            vm.artifacts.map((a, idx) =>
              v_flex()
                .w_full()
                .px(11)
                .py(9)
                .gap(3)
                .when(idx > 0, (el) => el.border_t_1().border_color(p.borderHairline))
                .child(div().text_size(11).font_semibold().text_color(p.fg).truncate().child(a.logical_uri))
                .child(
                  div()
                    .text_size(10)
                    .text_color(p.muted)
                    .truncate()
                    .child(`${formatBytes(a.size_bytes)} · sha256:${(a.sha256 || "").slice(0, 12)} · ${a.is_effective ? "已生效" : "待审"}`)
                )
            )
          )
      );
      return items;
    }

    if (vm.tasks.length === 0) {
      items.push(
        div()
          .w_full()
          .p(16)
          .rounded(12)
          .bg(p.surface)
          .border_1()
          .border_color(p.borderCard)
          .text_size(12)
          .text_color(p.muted)
          .child("暂无调度任务。")
      );
      return items;
    }

    items.push(
      v_flex()
        .w_full()
        .rounded(12)
        .bg(p.surface)
        .border_1()
        .border_color(p.borderCard)
        .overflow_hidden()
        .children(
          vm.tasks.map((task, idx) => {
            const stCol = this.statusColor(t, task.status);
            return v_flex()
              .w_full()
              .px(11)
              .py(9)
              .gap(3)
              .when(idx > 0, (el) => el.border_t_1().border_color(p.borderHairline))
              .child(
                h_flex()
                  .w_full()
                  .items_center()
                  .justify_between()
                  .gap(6)
                  .child(div().flex_1().min_w_0().text_size(12).font_semibold().text_color(p.fg).truncate().child(task.title || task.id))
                  .child(
                    div()
                      .px(6)
                      .py(1)
                      .rounded_full()
                      .bg(withAlpha(stCol, "20"))
                      .text_size(10)
                      .text_color(stCol)
                      .child(task.status)
                  )
              )
              .child(
                div()
                  .text_size(11)
                  .text_color(p.muted)
                  .truncate()
                  .child(`${task.id}${task.wait_reason ? ` · ${task.wait_reason}` : ""}`)
              );
          })
        )
    );
    return items;
  }

  render(cx) {
    if (!checking() && !this.pollTask && herdrWindow()?.visible !== false) {
      this.startPolling(cx);
    }

    const t = theme();
    const p = this.palette(t);
    const vm = this.ctrl.getViewModel();
    const notice = this.renderNotice(t, vm);

    let bodyItems;
    switch (vm.activeTab) {
      case "inbox":
        bodyItems = this.renderInboxTab(t, vm);
        break;
      case "tasks":
      case "artifacts":
        bodyItems = this.renderTasksAndArtifactsTab(t, vm);
        break;
      case "hosts":
        bodyItems = this.renderHostsTab(t, vm);
        break;
      default:
        bodyItems = this.renderPanelsTab(t, vm);
        break;
    }

    return v_flex()
      .id("cohere-hc-root")
      .track_focus(this.focusHandle)
      .size_full()
      .bg(p.canvas)
      .text_color(p.fg)
      .child(this.renderHeader(t, vm))
      .when(Boolean(notice), (el) => el.child(notice))
      .child(
        v_flex()
          .id("cohere-hc-scroll")
          .flex_1()
          .w_full()
          .p(10)
          .gap(10)
          .overflow_y_scrollbar()
          .children(bodyItems)
      );
  }
}
