// Cohere HC native Herdr App Mod (gpui-kit + gpui-base + herdr).
// Sculpted multi-node Agent Panel orchestration UI modeled on inset-grouped session lists,
// atmospheric two-zone host cards, and click-through host monitoring dashboards.

import { View, div, svg, image } from "gpui-kit";
import { v_flex, h_flex, InputState, Input, TextareaState, Textarea, ScrollHandle, Scrollbar } from "gpui-base";
import {
  exec,
  hc,
  run,
  theme,
  panes,
  agents,
  focused,
  knownAgents,
  layout,
  props,
  closeOverlay,
  window as herdrWindow,
  checking,
  notify,
  nextCommand,
  setBadge,
  home,
  appHome,
  readTextFile,
  writeTextFile,
  shared,
  setShared,
  openOverlay,
} from "herdr";
import { createModController } from "./controller.js";
import { formatBytes } from "./cards.js";
import {
  SHARED_LANG_PREF_KEY,
  SHARED_SYS_LANG_KEY,
  parseAppleLanguagesFirst,
  normalizeLocaleToLang,
  detectRuntimeIntlLocale,
  normalizeLangPref,
  resolveEffectiveLang,
  tr,
} from "./i18n.js";
import {
  withAlpha,
  resolveThemeBorders,
  isLightHexColor,
  isLightTheme,
  shouldShowAppSettingsButton,
  SHARED_PENDING_SHOW_DOCK_KEY,
  resolveEffectiveLayoutName,
  findCohereSidebarInfo,
  resolveDockControlMode,
  shouldShowClosePanelButton,
  dockCohereSidebar,
  undockCohereSidebar,
  parseCommandArgv,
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
} from "./ui_helpers.js";

const AGENT_PRESETS = [
  { id: "claude", label: "Claude", argv: ["claude"] },
  { id: "codex", label: "Codex", argv: ["codex", "--no-daemon"] },
  { id: "grok", label: "Grok", argv: ["grok"] },
  { id: "copilot", label: "Copilot", argv: ["copilot"] },
  { id: "gemini", label: "Gemini", argv: ["gemini"] },
  { id: "antigravity", label: "Antigravity", argv: ["agy"] },
  { id: "pi", label: "Pi", argv: ["pi"] },
  { id: "opencode", label: "OpenCode", argv: ["opencode"] },
  { id: "cohere-lead", label: "Lead", argv: ["cohere-lead"] },
  { id: "cohere-worker", label: "Worker", argv: ["cohere-worker"] },
  { id: "shell", label: "Shell", argv: ["sh"] },
];

const PRIMARY_TABS = [
  { id: "panels", labelKey: "tab_panels" },
  { id: "hosts", labelKey: "tab_hosts" },
  { id: "inbox", labelKey: "tab_inbox" },
  { id: "tasks", labelKey: "tab_tasks" },
];

const GROUP_DISPLAY_TITLE_KEYS = {
  needs_attention: "group_needs_attention",
  done: "group_done",
  working: "group_working",
  idle: "group_idle",
  live: "group_live",
  finished: "group_finished",
};

const SCHED_OPTIONS = [
  { id: "overflow", shortKey: "sched_overflow_short", labelKey: "sched_overflow_label" },
  { id: "normal", shortKey: "sched_normal_short", labelKey: "sched_normal_label" },
  { id: "manual_only", shortKey: "sched_manual_short", labelKey: "sched_manual_label" },
];

const ACTIVE_OVERLAY_IDS = new Set();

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
  getLangPref() {
    return normalizeLangPref(shared(SHARED_LANG_PREF_KEY));
  }

  getDetectedSysLang() {
    return (
      normalizeLocaleToLang(shared(SHARED_SYS_LANG_KEY)) ||
      this.detectedSysLang ||
      normalizeLocaleToLang(detectRuntimeIntlLocale()) ||
      "en"
    );
  }

  currentLang() {
    return resolveEffectiveLang({
      pref: this.getLangPref(),
      systemLang: this.getDetectedSysLang(),
      intlLocale: detectRuntimeIntlLocale(),
    });
  }

  createTextStates(lang, values = null) {
    this.textStatesLang = lang;
    this.spawnNameState = InputState.new({ placeholder: tr(lang, "spawn_ph_name"), value: values?.spawnName || "" });
    this.spawnCustomCmdState = InputState.new({ placeholder: tr(lang, "spawn_ph_custom_cmd"), value: values?.spawnCustomCmd || "" });
    this.spawnCwdState = InputState.new({ placeholder: tr(lang, "spawn_ph_cwd"), value: values?.spawnCwd || "" });
    this.spawnPromptState = TextareaState.new({ placeholder: tr(lang, "spawn_ph_prompt"), value: values?.spawnPrompt || "", rows: 2 });
    this.composerTextState = TextareaState.new({ placeholder: tr(lang, "comp_ph_text"), value: values?.composerText || "", rows: 3 });
    this.composerResultFileState = InputState.new({ placeholder: tr(lang, "comp_ph_result_file"), value: values?.composerResultFile || "" });
    this.renameHostState = InputState.new({ placeholder: tr(lang, "ph_rename_host"), value: values?.renameHost || "" });
    this.renamePanelState = InputState.new({ placeholder: tr(lang, "ph_rename_panel"), value: values?.renamePanel || "" });
    this.callFollowUpState = InputState.new({ placeholder: tr(lang, "ph_call_followup"), value: values?.callFollowUp || "" });
  }

  releaseTextStates() {
    this.spawnNameState?.release();
    this.spawnCustomCmdState?.release();
    this.spawnCwdState?.release();
    this.spawnPromptState?.release();
    this.composerTextState?.release();
    this.composerResultFileState?.release();
    this.renameHostState?.release();
    this.renamePanelState?.release();
    this.callFollowUpState?.release();
    this.spawnNameState = null;
    this.spawnCustomCmdState = null;
    this.spawnCwdState = null;
    this.spawnPromptState = null;
    this.composerTextState = null;
    this.composerResultFileState = null;
    this.renameHostState = null;
    this.renamePanelState = null;
    this.callFollowUpState = null;
  }

  rebuildTextStatesForLang(lang) {
    if (this.isLanguageDialog || this.textStatesLang === lang) return;
    const values = {
      spawnName: this.spawnNameState?.value?.() || "",
      spawnCustomCmd: this.spawnCustomCmdState?.value?.() || "",
      spawnCwd: this.spawnCwdState?.value?.() || "",
      spawnPrompt: this.spawnPromptState?.value?.() || "",
      composerText: this.composerTextState?.value?.() || "",
      composerResultFile: this.composerResultFileState?.value?.() || "",
      renameHost: this.renameHostState?.value?.() || "",
      renamePanel: this.renamePanelState?.value?.() || "",
      callFollowUp: this.callFollowUpState?.value?.() || "",
    };
    this.releaseTextStates();
    this.createTextStates(lang, values);
  }

  allSpawnPresets(lang) {
    return [
      ...AGENT_PRESETS,
      ...(this.extraAgentPresets || []),
      { id: "custom", label: tr(lang, "preset_custom"), isCustom: true, argv: [] },
    ];
  }

  loadKnownAgentsAsync(cx) {
    cx.spawn(async (cx) => {
      try {
        const list = await knownAgents().catch(() => []);
        if (!Array.isArray(list) || list.length === 0) return;
        const knownBins = new Set(
          AGENT_PRESETS.map((p) => String(p.argv?.[0] || "").trim().split("/").pop().toLowerCase()).filter(Boolean)
        );
        const extras = [];
        for (const ag of list) {
          if (!Array.isArray(ag?.run) || ag.run.length === 0) continue;
          const bin = String(ag.run[0] || "").trim().split("/").pop().toLowerCase();
          if (!bin || knownBins.has(bin)) continue;
          knownBins.add(bin);
          extras.push({
            id: `prog-${ag.key || bin}`,
            label: ag.name || ag.key || bin,
            argv: ag.run,
          });
        }
        if (extras.length > 0) {
          this.extraAgentPresets = extras;
          cx.notify();
        }
      } catch {
        // Ignore if host runtime lacks knownAgents
      }
    });
  }

  ensurePersonalLayoutWindowDrag(cx, delayMs = 120) {
    if (checking() || props()?.overlay || props()?.pane || this.windowDragSyncInFlight) return;
    this.windowDragSyncInFlight = true;
    this.lastWindowDragSyncAt = Date.now();
    cx.timer.after(delayMs, () => {
      cx.spawn(async () => {
        try {
          const activeName = String(shared("layout") || "").trim();
          await syncPersonalLayoutWindowDragFile({
            activeLayoutName: activeName,
            appHomeDir: appHome(),
            readTextFile: (p) => readTextFile(p),
            writeTextFile: (p, next, prev) => writeTextFile(p, next, prev),
            getLiveLayout: () => layout(),
            runCommand: (cmd, args) => run(cmd, args),
          });
        } catch {
          // Ignore if layout file or layout tree is temporarily unavailable
        } finally {
          this.windowDragSyncInFlight = false;
        }
      });
    });
  }

  detectSystemLanguageAsync(cx) {
    cx.spawn(async (cx) => {
      let rawLocale = "";
      try {
        const plat = herdrWindow()?.platform || "";
        if (plat === "macos") {
          const res = await exec("/usr/bin/defaults", ["read", "-g", "AppleLanguages"]).catch(() => null);
          if (res && res.code === 0 && res.stdout) {
            rawLocale = parseAppleLanguagesFirst(res.stdout);
          }
          if (!rawLocale) {
            const envRes = await exec("/bin/sh", ["-c", 'printf "%s" "${LC_ALL:-${LC_MESSAGES:-${LANG:-}}}"']).catch(() => null);
            if (envRes && envRes.code === 0) rawLocale = envRes.stdout || "";
          }
        } else if (plat === "windows") {
          const res = await exec("powershell", ["-NoProfile", "-Command", "(Get-UICulture).Name"]).catch(() => null);
          if (res && res.code === 0) rawLocale = (res.stdout || "").trim();
        } else {
          const res = await exec("/bin/sh", ["-c", 'printf "%s" "${LC_ALL:-${LC_MESSAGES:-${LANGUAGE:-${LANG:-}}}}"']).catch(() => null);
          if (res && res.code === 0) rawLocale = res.stdout || "";
        }
      } catch {
        // Fallback cleanly to runtime Intl locale / "en"
      }
      const detected = normalizeLocaleToLang(rawLocale) || normalizeLocaleToLang(detectRuntimeIntlLocale()) || "en";
      this.detectedSysLang = detected;
      if (shared(SHARED_SYS_LANG_KEY) !== detected) {
        setShared(SHARED_SYS_LANG_KEY, detected);
      }
      if (!this.isLanguageDialog && this.ctrl) {
        const effective = this.currentLang();
        this.ctrl.setLang(effective);
        this.rebuildTextStatesForLang(effective);
      }
      cx.notify();
    });
  }

  init(_props, cx) {
    this.focusHandle = cx.focus_handle();
    this.pollTask = null;
    this.pollInFlight = false;
    this.windowDragSyncInFlight = false;
    this.lastWindowDragSyncAt = 0;
    this.lastBadge = null;
    this.detectedSysLang = normalizeLocaleToLang(shared(SHARED_SYS_LANG_KEY)) || normalizeLocaleToLang(detectRuntimeIntlLocale()) || "en";
    this.isLanguageDialog = _props?.view === "language_picker";
    this.overlayId = _props?.overlay && !this.isLanguageDialog ? String(_props.overlay) : "";

    if (this.isLanguageDialog) {
      if (!checking() && !shared(SHARED_SYS_LANG_KEY)) {
        this.detectSystemLanguageAsync(cx);
      }
      return;
    }

    const initialLang = this.currentLang();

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
    this.extraAgentPresets = [];

    // Per-panel active composer: null | { mode: "send" | "call" | "handoff", hostId, address, hostName }
    this.activeComposer = null;
    this.composerIfIdle = false;
    this.composerAutoReply = false;

    // Inline rename states (created once in init, released in close)
    this.renamingHostId = null;
    this.renamingPanelKey = null;
    this.createTextStates(initialLang);

    // Expanded screen previews, expanded call ledger entries & collapsed session groups
    this.expandedPreviews = new Set();
    this.expandedCallIds = new Set();
    this.fullViewCallIds = new Set();
    this.collapsedPanelGroups = new Set();
    this.callReplyScrollHandles = new Map(); // callId -> ScrollHandle
    this.lastScrolledReplySig = new Map(); // callId -> `${status}:${len}`
    this.previewScrollHandles = new Map(); // panelKey -> ScrollHandle
    this.lastObservedFocusedTerm = "";
    this.knownCallStates = new Map();
    this.seededCallStates = false;

    this.ctrl = createModController({
      checking,
      lang: initialLang,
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

    if (this.overlayId) {
      ACTIVE_OVERLAY_IDS.add(this.overlayId);
    }

    this.detectSystemLanguageAsync(cx);
    this.loadKnownAgentsAsync(cx);
    if (!_props?.overlay && !_props?.pane) {
      const pendingLayout = String(shared(SHARED_PENDING_SHOW_DOCK_KEY) || "").trim();
      const curLayout = resolveEffectiveLayoutName(shared("layout"), layout());
      if (pendingLayout && pendingLayout === curLayout) {
        setShared(SHARED_PENDING_SHOW_DOCK_KEY, null);
        cx.timer.after(40, () => {
          const info = findCohereSidebarInfo(layout());
          if (info?.id && info.hidden) {
            run("layout.show", { id: info.id });
          }
        });
      }
      this.ensurePersonalLayoutWindowDrag(cx);
    }
    this.syncLocalHostBindings(cx);
    this.startPolling(cx);

    cx.spawn(async (cx) => {
      for (;;) {
        const cmd = await nextCommand();
        if (cmd === "focus") {
          this.focusHandle.focus();
        } else if (cmd === "refresh") {
          await this.ctrl.refresh();
          this.checkCallCompletionToasts(cx);
          this.syncExpandedReplyScrolls(cx);
          this.syncBadge();
          cx.notify();
        } else if (cmd === "tab_panels") {
          this.ctrl.setActiveTab("panels");
          cx.notify();
        } else if (cmd === "tab_inbox") {
          this.ctrl.setActiveTab("inbox");
          this.scrollExpandedCallsForInbox(cx);
          cx.notify();
        } else if (cmd === "choose_language") {
          openOverlay({
            mod: "cohere-hc",
            props: { view: "language_picker" },
            kind: "dialog",
            width: 320,
          });
        } else if (cmd === "sync_language") {
          const nextLang = this.currentLang();
          this.ctrl.setLang(nextLang);
          this.rebuildTextStatesForLang(nextLang);
          cx.notify();
        }
      }
    });
  }

  async close() {
    if (this.overlayId) {
      ACTIVE_OVERLAY_IDS.delete(this.overlayId);
    }
    if (this.pollTask) {
      this.pollTask.cancel();
      this.pollTask = null;
    }
    if (!this.isLanguageDialog) {
      this.releaseTextStates();
      this.releaseScrollHandles();
    }
  }

  releaseScrollHandles() {
    if (this.callReplyScrollHandles) {
      for (const h of this.callReplyScrollHandles.values()) {
        try {
          h.release();
        } catch {}
      }
      this.callReplyScrollHandles.clear();
    }
    if (this.lastScrolledReplySig) {
      this.lastScrolledReplySig.clear();
    }
    if (this.previewScrollHandles) {
      for (const h of this.previewScrollHandles.values()) {
        try {
          h.release();
        } catch {}
      }
      this.previewScrollHandles.clear();
    }
  }

  scrollHandleToBottom(handle, targetIndex, isStillOpenFn, cx, attempt = 0) {
    if (!handle) return;
    const idx = Math.max(1, Number(targetIndex) || 1);
    handle.scroll_to_item(idx);
    if (!checking() && cx?.timer?.after && attempt < 3) {
      const delay = attempt === 0 ? 24 : attempt === 1 ? 65 : 140;
      cx.timer.after(delay, (cx) => {
        if (!isStillOpenFn()) return;
        try {
          const contentH = handle.content_size()?.height || 0;
          const viewH = handle.viewport_size()?.height || 0;
          const offY = handle.offset()?.y || 0;
          if (viewH <= 0 || (contentH > viewH && offY + viewH < contentH - 2)) {
            this.scrollHandleToBottom(handle, idx, isStillOpenFn, cx, attempt + 1);
            cx.notify();
          }
        } catch {
          // Ignore if handle was released
        }
      });
    }
  }

  resolveDisplayedCallReply(call) {
    const rawReply = call?.reply_text || "";
    const conclusionText = extractReplyConclusion(rawReply);
    const hasDistinctConclusion = Boolean(
      rawReply && conclusionText && conclusionText.trim() !== rawReply.trim()
    );
    const showingFull = !hasDistinctConclusion || this.fullViewCallIds.has(call.id);
    const displayedReply = showingFull ? rawReply : conclusionText;
    return { rawReply, conclusionText, hasDistinctConclusion, showingFull, displayedReply };
  }

  expandCallCard(call, cx) {
    if (!call?.id) return;
    this.expandedCallIds.add(call.id);
    let handle = this.callReplyScrollHandles.get(call.id);
    if (!handle) {
      handle = ScrollHandle.new();
      this.callReplyScrollHandles.set(call.id, handle);
    }
    const { showingFull, displayedReply } = this.resolveDisplayedCallReply(call);
    if (!displayedReply || this.ctrl?.state?.activeTab !== "inbox") {
      this.lastScrolledReplySig.delete(call.id);
      return;
    }
    const blocks = splitScrollableLines(displayedReply);
    const targetIndex = blocks.length;
    const sig = `${call.status || ""}:${showingFull ? "full" : "conc"}:${displayedReply.length}`;
    this.lastScrolledReplySig.set(call.id, sig);
    this.scrollHandleToBottom(
      handle,
      targetIndex,
      () => this.expandedCallIds.has(call.id) && this.ctrl?.state?.activeTab === "inbox",
      cx
    );
  }

  scrollExpandedCallsForInbox(cx) {
    this.lastScrolledReplySig.clear();
    const calls = this.ctrl?.getViewModel()?.panelCalls || [];
    for (const call of calls) {
      if (this.expandedCallIds.has(call.id) && call.reply_text) {
        this.expandCallCard(call, cx);
      }
    }
  }

  collapseCallCard(callId) {
    this.expandedCallIds.delete(callId);
    this.fullViewCallIds.delete(callId);
    const handle = this.callReplyScrollHandles.get(callId);
    if (handle) {
      this.callReplyScrollHandles.delete(callId);
      try {
        handle.release();
      } catch {}
    }
    this.lastScrolledReplySig.delete(callId);
  }

  syncLiveFocusedPanel(lang) {
    if (checking()) return;
    const liveTerm = focused()?.terminal || "";
    if (liveTerm) {
      this.lastObservedFocusedTerm = liveTerm;
    }
    const vm = this.ctrl.getViewModel();
    const liveMaps = this.buildLiveMetaMaps();
    const resolved = resolveFocusedSourcePanel({
      focusedTerminal: this.lastObservedFocusedTerm,
      panels: vm.panels,
      hosts: vm.hosts,
      hostBindings: this.ctrl.state.hostBindings,
      localCoreId: this.ctrl.state.localCoreId,
      liveByTerm: liveMaps.byTerm,
      lang,
    });
    this.ctrl.syncFocusedSource(resolved);
  }

  checkCallCompletionToasts(cx) {
    if (checking()) return;
    const calls = this.ctrl?.getViewModel()?.panelCalls || [];
    if (!this.seededCallStates) {
      for (const call of calls) {
        this.knownCallStates.set(call.id, call.status);
      }
      this.seededCallStates = true;
      return;
    }
    const lang = this.currentLang();
    for (const call of calls) {
      const prev = this.knownCallStates.get(call.id);
      this.knownCallStates.set(call.id, call.status);
      if (call.status === "replied" && prev && prev !== "replied" && !call.auto_reply) {
        this.expandCallCard(call, cx);
        const body =
          summarizeReplyTail(extractReplyConclusion(call.reply_text || ""), 100) ||
          call.prompt ||
          "";
        notify({
          title: tr(lang, "toast_call_replied_title", { target: call.target_terminal }),
          body,
          level: "success",
          timeout: 6000,
          action: { name: "cohere-hc.tab_inbox", args: {} },
        });
      }
    }
  }

  syncExpandedReplyScrolls(cx) {
    const calls = this.ctrl?.getViewModel()?.panelCalls || [];
    const liveIds = new Set(calls.map((c) => c.id));
    for (const id of Array.from(this.callReplyScrollHandles.keys())) {
      if (!liveIds.has(id) || !this.expandedCallIds.has(id)) {
        this.collapseCallCard(id);
      }
    }
    if (this.ctrl?.state?.activeTab !== "inbox") return;
    for (const call of calls) {
      if (!this.expandedCallIds.has(call.id) || !call.reply_text) continue;
      const { showingFull, displayedReply } = this.resolveDisplayedCallReply(call);
      if (!displayedReply) continue;
      const sig = `${call.status || ""}:${showingFull ? "full" : "conc"}:${displayedReply.length}`;
      if (this.lastScrolledReplySig.get(call.id) !== sig) {
        this.expandCallCard(call, cx);
      }
    }
  }

  ensurePreviewScrollToBottom(key, text, cx) {
    let handle = this.previewScrollHandles.get(key);
    if (!handle) {
      handle = ScrollHandle.new();
      this.previewScrollHandles.set(key, handle);
    }
    const targetIndex = splitScrollableLines(text || "").length;
    this.scrollHandleToBottom(
      handle,
      targetIndex,
      () => this.expandedPreviews.has(key) && this.ctrl?.state?.activeTab === "panels",
      cx
    );
  }

  renderScrollableOutputBox(
    t,
    { scrollId, text, scrollHandle, maxHeight = 240, minHeight = 56, lineHeight = 1.45, textColor }
  ) {
    const p = this.palette(t);
    const blocks = splitScrollableLines(text);
    const boxHeight = estimateScrollBoxHeight(text, { minHeight, maxHeight });
    return v_flex()
      .relative()
      .w_full()
      .h(boxHeight)
      .flex_shrink_0()
      .rounded(6)
      .bg(p.isLight ? t.background || "#F8FAFC" : "#0D0F13")
      .border_1()
      .border_color(p.borderCard)
      .overflow_hidden()
      .child(
        v_flex()
          .id(scrollId)
          .size_full()
          .pt(8)
          .pl(8)
          .pr(14)
          .pb(0)
          .gap(0)
          .overflow_y_scroll()
          .when(Boolean(scrollHandle), (box) => box.track_scroll(scrollHandle))
          .children(
            blocks.map((line) =>
              line.length === 0
                ? div().w_full().h(9).flex_shrink_0()
                : div()
                    .w_full()
                    .min_w_0()
                    .flex_shrink_0()
                    .whitespace_normal()
                    .text_size(11)
                    .line_height(lineHeight)
                    .text_color(textColor)
                    .child(line)
            )
          )
          .child(div().w_full().h(8).flex_shrink_0())
      )
      .child(Scrollbar.vertical(scrollId).mode("always").absolute().inset_0());
  }

  releasePreviewScrollHandle(key) {
    const handle = this.previewScrollHandles.get(key);
    if (handle) {
      this.previewScrollHandles.delete(key);
      try {
        handle.release();
      } catch {}
    }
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
      this.checkCallCompletionToasts(cx);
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
          this.checkCallCompletionToasts(cx);
          this.syncExpandedReplyScrolls(cx);
          if (this.ctrl.state.activeTab === "panels" && this.ctrl.client.online) {
            await this.ctrl.refreshPanels("", false);
            if (this.expandedPreviews.size > 0) {
              const refreshed = await this.ctrl.refreshOpenPreviews(this.expandedPreviews);
              for (const k of refreshed || []) {
                const previewText = this.ctrl.getViewModel().panelPreviews?.[k]?.text || "";
                this.ensurePreviewScrollToBottom(k, previewText, cx);
              }
            }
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
    const isLight = isLightTheme(t);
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
      isLight,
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
    const size = opts.size || 24;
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
      .rounded(5)
      .bg(bg)
      .border_1()
      .border_color(borderCol)
      .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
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
      .px(8)
      .py(2)
      .rounded(6)
      .bg(bg)
      .border_1()
      .border_color(borderCol)
      .text_size(11)
      .font_medium()
      .text_color(fg)
      .whitespace_nowrap()
      .cursor_pointer()
      .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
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
      ? isLightHexColor(p.warm)
        ? "#181512"
        : "#FFFFFF"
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
      .px(compact ? 7 : 9)
      .py(compact ? 4 : 5)
      .gap(4)
      .items_center()
      .justify_center()
      .rounded(compact ? 5 : 6)
      .bg(bg)
      .border_1()
      .border_color(borderCol)
      .text_size(compact ? 11 : 12)
      .font_medium()
      .text_color(fg)
      .whitespace_nowrap()
      .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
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
    if (mode === "call") {
      const vm = this.ctrl?.getViewModel?.();
      const src = vm?.selectedSource;
      const isSelfTarget = Boolean(
        src && src.host_id === panel.host_id && src.address === panel.address
      );
      this.composerAutoReply = Boolean(src?.address && !isSelfTarget);
    }
    this.composerTextState.set_value("");
    this.composerResultFileState.set_value("");
    this.composerTextState.focus();
  }

  handleDockSidebar(cx) {
    if (checking()) return;
    const pr = props();
    const overlayId = pr?.overlay ? String(pr.overlay) : "";
    cx.spawn(async (cx) => {
      try {
        await dockCohereSidebar({
          activeLayoutName: String(shared("layout") || ""),
          liveLayout: layout(),
          overlayId,
          appHomeDir: appHome(),
          readTextFile: (p) => readTextFile(p),
          writeTextFile: (p, next, prev) => writeTextFile(p, next, prev),
          runCommand: (cmd, args) => run(cmd, args),
          closeOverlay: (id) => closeOverlay(id),
          setPendingShowDock: (target) => setShared(SHARED_PENDING_SHOW_DOCK_KEY, target),
        });
      } catch (err) {
        this.ctrl?.setNotice("error", String(err?.message || err));
      }
      cx.notify();
    });
  }

  handleUndockSidebar(cx) {
    if (checking()) return;
    const pr = props();
    const isOverlay = Boolean(pr?.overlay);
    const hasOpenOverlay = ACTIVE_OVERLAY_IDS.size > 0;
    cx.spawn(async (cx) => {
      try {
        await undockCohereSidebar({
          activeLayoutName: String(shared("layout") || ""),
          liveLayout: layout(),
          isOverlay,
          hasOpenOverlay,
          appHomeDir: appHome(),
          readTextFile: (p) => readTextFile(p),
          writeTextFile: (p, next, prev) => writeTextFile(p, next, prev),
          runCommand: (cmd, args) => run(cmd, args),
        });
      } catch (err) {
        this.ctrl?.setNotice("error", String(err?.message || err));
      }
      cx.notify();
    });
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
    const lang = this.currentLang();
    notify({
      title: tr(lang, "dock_hidden_title"),
      body: tr(lang, "dock_hidden_body", { id: blockId }),
      level: "info",
      timeout: 5000,
      action: { name: "layout.show", args: { id: blockId } },
    });
  }

  renderHeader(t, vm, lang) {
    const p = this.palette(t);
    const pill = formatClusterPill(vm, lang);
    const statusDotColor =
      pill.state === "online" ? p.emerald : pill.state === "degraded" ? p.warm : p.coral;

    const pr = props();
    const win = herdrWindow();
    const isOverlay = Boolean(pr?.overlay);
    const liveLayout = checking() ? null : layout();
    const activeLayoutName = checking() ? "" : String(shared("layout") || "");
    const showSettingsBtn = shouldShowAppSettingsButton(activeLayoutName, liveLayout, pr);
    const dockMode = checking() ? null : resolveDockControlMode(activeLayoutName, liveLayout, pr);
    const showCloseBtn = checking() ? true : shouldShowClosePanelButton(activeLayoutName, liveLayout, pr);
    const needsMacTrafficLightPad =
      !isOverlay &&
      win?.platform === "macos" &&
      win?.titlebar === "none" &&
      !win?.fullscreen;

    return v_flex()
      .w_full()
      .px(10)
      .pt(needsMacTrafficLightPad ? 0 : 8)
      .gap(6)
      .bg(p.chrome)
      .border_b_1()
      .border_color(p.borderCard)
      .when(needsMacTrafficLightPad, (el) => el.child(div().w_full().h(32).flex_shrink_0()))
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
              .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
              .when(dockMode === "dock", (row) =>
                row.child(
                  this.actionButton(
                    t,
                    "btn-dock-sidebar",
                    tr(lang, "dock_sidebar"),
                    (_e, cx) => this.handleDockSidebar(cx),
                    { compact: true }
                  )
                )
              )
              .when(dockMode === "undock", (row) =>
                row.child(
                  this.actionButton(
                    t,
                    "btn-undock-sidebar",
                    tr(lang, "undock_sidebar"),
                    (_e, cx) => this.handleUndockSidebar(cx),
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
                    this.checkCallCompletionToasts(cx);
                    this.syncExpandedReplyScrolls(cx);
                    this.syncBadge();
                    cx.notify();
                  });
                })
              )
              .when(showCloseBtn, (row) =>
                row.child(
                  this.iconButton(t, "btn-close-mod", "ic-close.svg", () => {
                    this.closePanel();
                  })
                )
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
            .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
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
          .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
          .children(
            PRIMARY_TABS.map((tab) => {
              const active = vm.activeTab === tab.id || (tab.id === "tasks" && vm.activeTab === "artifacts");
              let count = 0;
              if (tab.id === "panels") count = vm.panelCount;
              else if (tab.id === "hosts") count = vm.hosts.length;
              else if (tab.id === "inbox") count = vm.inboxTotalCount ?? vm.inboxCount;
              else if (tab.id === "tasks") count = vm.tasks.length + vm.artifacts.length;
              const isAlertBadge = tab.id === "inbox" && vm.inboxCount > 0;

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
                  const enteringInbox = tab.id === "inbox" && vm.activeTab !== "inbox";
                  if (tab.id === "hosts" && vm.activeTab !== "hosts") {
                    this.selectedHostId = null;
                  }
                  this.ctrl.setActiveTab(tab.id);
                  if (enteringInbox) {
                    this.scrollExpandedCallsForInbox(cx);
                  }
                  if (tab.id === "panels" && vm.online) {
                    cx.spawn(async (cx) => {
                      await this.ctrl.refreshPanels("", false);
                      cx.notify();
                    });
                  } else if (tab.id === "inbox" && vm.online) {
                    cx.spawn(async (cx) => {
                      await this.ctrl.refresh();
                      this.checkCallCompletionToasts(cx);
                      this.syncExpandedReplyScrolls(cx);
                      this.syncBadge();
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
                        .child(tr(lang, tab.labelKey))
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
          .when(showSettingsBtn, (bar) =>
            bar.child(
              div()
                .id("btn-herdr-settings")
                .mb(3)
                .w(24)
                .h(24)
                .flex()
                .flex_shrink_0()
                .items_center()
                .justify_center()
                .rounded(5)
                .bg(withAlpha(p.raised, "55"))
                .cursor_pointer()
                .hover((s) => s.bg(p.hover))
                .on_click(() => {
                  run("app.settings");
                })
                .child(svg("mods/cohere-hc/icons/ic-settings.svg").w(13).h(13).text_color(p.muted))
            )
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
      .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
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

  renderSpawnDrawer(t, vm, lang) {
    if (!this.showSpawnForm) return null;
    const p = this.palette(t);
    const onlineHosts = (vm.hosts || []).filter((h) => h.online);
    const chosenHost = this.spawnHostId || (onlineHosts[0]?.id ?? "");

    return v_flex()
      .w_full()
      .p(12)
      .gap(10)
      .rounded(7)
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
              .child(div().text_size(12).font_semibold().text_color(p.fg).child(tr(lang, "spawn_title")))
          )
          .child(
            this.actionButton(
              t,
              "btn-close-spawn",
              tr(lang, "btn_collapse"),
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
          .child(div().text_size(10).font_medium().text_color(p.muted).child(tr(lang, "spawn_target_host")))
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
                  : [div().text_size(11).text_color(p.coral).child(tr(lang, "spawn_no_online_hosts"))]
              )
          )
      )
      .child(
        v_flex()
          .w_full()
          .gap(5)
          .child(div().text_size(10).font_medium().text_color(p.muted).child(tr(lang, "spawn_agent_type")))
          .child(
            h_flex()
              .w_full()
              .gap(4)
              .flex_wrap()
              .children(
                this.allSpawnPresets(lang).map((preset) =>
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
      .when(this.spawnPreset === "custom", (el) =>
        el.child(
          Input.new(this.spawnCustomCmdState)
            .w_full()
            .px(9)
            .py(5)
            .rounded(5)
            .bg(p.canvas)
            .border_1()
            .border_color(withAlpha(p.warm, "66"))
            .text_size(12)
            .text_color(p.fg)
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
              .rounded(5)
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
                  .rounded(5)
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
                  tr(lang, "btn_current_cwd"),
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
              .rounded(5)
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
              this.spawnInSpace ? tr(lang, "spawn_show_in_space") : tr(lang, "spawn_bg_only"),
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
              tr(lang, "btn_launch_agent"),
              (_e, cx) => {
                const presets = this.allSpawnPresets(lang);
                const preset = presets.find((pr) => pr.id === this.spawnPreset) || presets[0];
                let launchArgv = preset.argv;
                if (preset.isCustom) {
                  launchArgv = parseCommandArgv(this.spawnCustomCmdState.value());
                  if (launchArgv.length === 0) {
                    this.ctrl.setNotice("error", tr(lang, "notice_custom_cmd_empty"));
                    cx.notify();
                    return;
                  }
                }
                const f = focused();
                const req = {
                  host_id: chosenHost,
                  name: this.spawnNameState.value().trim(),
                  argv: launchArgv,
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
                    if (preset.isCustom) this.spawnCustomCmdState.set_value("");
                    notify({
                      title: tr(lang, "toast_spawn_ok_title"),
                      body: tr(lang, "toast_spawn_ok_body", { name: req.name || launchArgv[0] || preset.label, host: chosenHost }),
                      level: "success",
                    });
                  }
                  cx.notify();
                });
              },
              { primary: true, icon: "ic-sparkle.svg", disabled: !vm.writesEnabled || !chosenHost }
            )
          )
      );
  }

  renderComposer(t, vm, panel, lang) {
    const comp = this.activeComposer;
    if (!comp || comp.hostId !== panel.host_id || comp.address !== panel.address) return null;
    const p = this.palette(t);

    const isCall = comp.mode === "call";
    const isHandoff = comp.mode === "handoff";
    const targetName = panel.name || panel.address;
    const rawSrc = vm.selectedSource;
    const isSelfTarget = Boolean(
      rawSrc && rawSrc.host_id === panel.host_id && rawSrc.address === panel.address
    );
    const effectiveSrc = isSelfTarget ? null : rawSrc;
    const replySuffix = effectiveSrc
      ? tr(lang, "comp_call_reply_suffix", { addr: effectiveSrc.title || effectiveSrc.name || effectiveSrc.address })
      : isSelfTarget
        ? tr(lang, "comp_call_self_hint")
        : "";
    const title = isCall
      ? tr(lang, "comp_call_title", { target: targetName, replySuffix })
      : isHandoff
        ? tr(lang, "comp_handoff_title", { target: targetName })
        : tr(lang, "comp_send_title", { target: targetName });

    return v_flex()
      .w_full()
      .p(9)
      .gap(7)
      .rounded(6)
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
              tr(lang, "btn_cancel"),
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
          .rounded(5)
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
            .rounded(5)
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
                  this.composerIfIdle ? tr(lang, "comp_if_idle") : tr(lang, "comp_send_now"),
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
                    this.composerAutoReply ? tr(lang, "comp_auto_reply") : tr(lang, "comp_no_reply"),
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
              isCall ? tr(lang, "btn_dispatch_call") : isHandoff ? tr(lang, "btn_confirm_handoff") : tr(lang, "btn_send"),
              (_e, cx) => {
                const text = this.composerTextState.value().trim();
                if (!text && !isHandoff) {
                  this.ctrl.setNotice("error", tr(lang, "notice_empty_msg"));
                  cx.notify();
                  return;
                }
                const ifStatus = this.composerIfIdle ? "idle" : "";
                const resFile = this.composerResultFileState.value().trim();
                const src = effectiveSrc;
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

  renderPanelRow(t, vm, panel, idx, liveMaps, userHome, lang) {
    const p = this.palette(t);
    const key = `${panel.host_id}:${panel.address}`;
    const isExpanded = this.selectedPanelKey === key;
    const isSrc =
      vm.selectedSource &&
      vm.selectedSource.host_id === panel.host_id &&
      vm.selectedSource.address === panel.address;
    const isPinnedSrc = vm.sourceMode === "pinned" && isSrc;
    const isRenaming = this.renamingPanelKey === key && panel.state !== "finished";
    const preview = vm.panelPreviews[key];
    const showPreview = this.expandedPreviews.has(key);

    const live = this.resolveLiveMeta(panel, liveMaps);
    const brand = classifyAgentBrand(panel, live?.meta, lang);
    const displayTitle = formatPanelTitle(panel, brand);
    const statusLabel = formatStatusLabel(panel, lang);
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
          .px(8)
          .py(6)
          .gap(8)
          .items_center()
          .cursor_pointer()
          .hover((s) => s.bg(isExpanded ? withAlpha(p.warm, "16") : withAlpha(p.hover, "88")))
          .on_click((_e, cx) => {
            this.selectedPanelKey = isExpanded ? null : key;
            cx.notify();
          })
          .child(
            // 30x30 Agent squircle tile + optional top-left amber pin badge for selected Source Panel
            div()
              .relative()
              .w(32)
              .h(32)
              .flex_shrink_0()
              .flex()
              .items_center()
              .justify_center()
              .child(image(brand.iconPath).w(30).h(30))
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
                    .w(22)
                    .h(22)
                    .flex()
                    .items_center()
                    .justify_center()
                    .rounded(5)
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
            .px(8)
            .pb(8)
            .pt(2)
            .gap(6)
            .child(
              // 4 balanced primary action tiles
              h_flex()
                .w_full()
                .gap(5)
                .child(
                  this.actionButton(
                    t,
                    `p-call-${key}`,
                    tr(lang, "act_call"),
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
                    tr(lang, "act_focus"),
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
                    showPreview ? tr(lang, "act_hide_preview") : tr(lang, "act_preview"),
                    (_e, cx) => {
                      if (showPreview) {
                        this.expandedPreviews.delete(key);
                        this.releasePreviewScrollHandle(key);
                        cx.notify();
                        return;
                      }
                      this.expandedPreviews.add(key);
                      cx.spawn(async (cx) => {
                        await this.ctrl.readPanel(panel.host_id, panel.address, 60);
                        const previewText = this.ctrl.getViewModel().panelPreviews?.[key]?.text || "";
                        this.ensurePreviewScrollToBottom(key, previewText, cx);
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
                    tr(lang, "act_send"),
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
                        .text_color(isPinnedSrc ? p.warm : p.muted)
                        .cursor_pointer()
                        .hover((s) => s.bg(withAlpha(p.fg, "12")).text_color(p.fg))
                        .on_click((_e, cx) => {
                          this.ctrl.setSourcePanel(isPinnedSrc ? null : { ...panel, title: displayTitle });
                          cx.notify();
                        })
                        .child(isPinnedSrc ? tr(lang, "act_is_src") : tr(lang, "act_set_src"))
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
                          .child(tr(lang, "act_handoff"))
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
                          .child(isRenaming ? tr(lang, "act_close_rename") : tr(lang, "act_rename"))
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
                        .child(tr(lang, "act_interrupt"))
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
                    .child(div().text_size(11).font_medium().text_color(p.coral).child(tr(lang, "act_kill")))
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
                      .rounded(5)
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
                      tr(lang, "btn_save"),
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
                      tr(lang, "btn_cancel"),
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
              const text = preview?.text ? preview.text.slice(-1600) : tr(lang, "preview_empty");
              const previewScrollHandle = this.previewScrollHandles.get(key) || null;
              return col.child(
                this.renderScrollableOutputBox(t, {
                  scrollId: `panel-preview-${key}`,
                  text,
                  scrollHandle: previewScrollHandle,
                  maxHeight: 180,
                  minHeight: 56,
                  lineHeight: 1.4,
                  textColor: p.isLight ? p.fg : "#D1D5DB",
                })
              );
            })
            .when(
              Boolean(
                this.activeComposer &&
                  this.activeComposer.hostId === panel.host_id &&
                  this.activeComposer.address === panel.address
              ),
              (col) => col.child(this.renderComposer(t, vm, panel, lang))
            )
        )
      );
  }

  renderPanelsTab(t, vm, lang) {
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
          this.filterPill(t, "pf-all", tr(lang, "filter_all", { count: counts.all }), this.panelFilter === "all", (_e, cx) => {
            this.panelFilter = "all";
            cx.notify();
          })
        )
        .when(counts.attention > 0 || this.panelFilter === "attention", (row) =>
          row.child(
            this.filterPill(
              t,
              "pf-attention",
              tr(lang, "filter_attention", { count: counts.attention }),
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
            tr(lang, "filter_working", { count: counts.working }),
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
            tr(lang, "filter_done", { count: counts.done }),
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
          vm.sourceMode === "follow_focus"
            ? h_flex()
                .id("src-active-chip")
                .px(8)
                .py(2)
                .gap(5)
                .items_center()
                .rounded(6)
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
                    .child(
                      vm.focusedSource
                        ? tr(lang, "src_focus_active", {
                            title: vm.focusedSource.title || vm.focusedSource.name || vm.focusedSource.address,
                          })
                        : tr(lang, "src_focus_empty")
                    )
                )
                .child(
                  div()
                    .id("src-clear-btn")
                    .cursor_pointer()
                    .on_click((_e, cx) => {
                      this.ctrl.setFollowFocusMode(false);
                      cx.notify();
                    })
                    .child(svg("mods/cohere-hc/icons/ic-close.svg").w(10).h(10).text_color(p.warm))
                )
            : vm.sourceMode === "pinned" && vm.selectedSource
              ? h_flex()
                  .id("src-active-chip")
                  .px(8)
                  .py(2)
                  .gap(5)
                  .items_center()
                  .rounded(6)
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
                      .child(
                        tr(lang, "src_active", {
                          host: vm.selectedSource.host_name,
                          name: vm.selectedSource.title || vm.selectedSource.name || vm.selectedSource.address,
                        })
                      )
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
                  .px(8)
                  .py(2)
                  .gap(4)
                  .items_center()
                  .rounded(6)
                  .bg(withAlpha(p.surface, "cc"))
                  .border_1()
                  .border_color(p.borderCard)
                  .cursor_pointer()
                  .hover((s) => s.bg(p.hover).border_color(p.border))
                  .on_click((_e, cx) => {
                    const liveTerm = f?.terminal || focused()?.terminal || "";
                    if (liveTerm) {
                      this.lastObservedFocusedTerm = liveTerm;
                    }
                    this.syncLiveFocusedPanel(lang);
                    this.ctrl.setFollowFocusMode(true);
                    this.ctrl.setNotice("info", tr(lang, "notice_src_follow_on"));
                    cx.notify();
                  })
                  .child(svg("mods/cohere-hc/icons/ic-pin.svg").w(10).h(10).text_color(p.muted))
                  .child(div().text_size(11).text_color(p.muted).child(tr(lang, "src_pick_focused")))
        )
        .when(Boolean(this.panelHostFilter), (row) =>
          row.child(
            h_flex()
              .id("host-filter-chip")
              .px(8)
              .py(2)
              .gap(5)
              .items_center()
              .rounded(6)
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
                  .child(
                    tr(lang, "host_filter_chip", {
                      name: hostNameMap.get(this.panelHostFilter) || this.panelHostFilter.slice(0, 8),
                    })
                  )
              )
              .child(svg("mods/cohere-hc/icons/ic-close.svg").w(10).h(10).text_color(p.sky))
          )
        )
    );

    const spawnDrawer = this.renderSpawnDrawer(t, vm, lang);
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
          .rounded(6)
          .bg(withAlpha(p.warm, "16"))
          .border_1()
          .border_color(withAlpha(p.warm, "44"))
          .child(div().text_size(11).font_semibold().text_color(p.warm).child(tr(lang, "partial_fetch_err")))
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
          .rounded(7)
          .bg(p.surface)
          .border_1()
          .border_color(p.borderCard)
          .child(
            div()
              .text_size(12)
              .text_color(p.muted)
              .child(
                !vm.online
                  ? tr(lang, "empty_offline")
                  : vm.panelCount === 0
                    ? tr(lang, "empty_no_panels")
                    : tr(lang, "empty_filtered_panels")
              )
          )
          .when(this.panelFilter !== "all" || Boolean(this.panelHostFilter), (box) =>
            box.child(
              this.actionButton(
                t,
                "btn-reset-filters",
                tr(lang, "btn_show_all_panels"),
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
      const groupTitle = GROUP_DISPLAY_TITLE_KEYS[group.id]
        ? tr(lang, GROUP_DISPLAY_TITLE_KEYS[group.id])
        : group.label;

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
                .rounded(7)
                .bg(p.surface)
                .border_1()
                .border_color(p.borderCard)
                .overflow_hidden()
                .children(
                  group.panels.map((panel, idx) =>
                    this.renderPanelRow(t, vm, panel, idx, liveMaps, userHome, lang)
                  )
                )
            )
          )
      );
    }

    return items;
  }

  renderCallLedger(t, vm, lang) {
    const p = this.palette(t);
    const hostNameMap = new Map((vm.hosts || []).map((h) => [h.id, h.name || h.id]));
    const calls = vm.panelCalls || [];

    return v_flex()
      .w_full()
      .gap(5)
      .pt(vm.cards.length > 0 ? 4 : 0)
      .child(
        div()
          .px(4)
          .text_size(11)
          .font_semibold()
          .text_color(p.muted)
          .child(tr(lang, "call_ledger_title", { count: calls.length }))
      )
      .child(
        v_flex()
          .w_full()
          .rounded(7)
          .bg(p.surface)
          .border_1()
          .border_color(p.borderCard)
          .overflow_hidden()
          .children(
            calls.slice(0, 50).map((call, idx) => {
              const active = call.status === "waiting" || call.status === "blocked" || call.status === "pending_reply";
              const stCol = this.statusColor(t, call.status);
              const isExpanded = this.expandedCallIds.has(call.id);
              const latestExpandedId = Array.from(this.expandedCallIds).pop() || "";
              const { conclusionText, hasDistinctConclusion, showingFull, displayedReply } =
                this.resolveDisplayedCallReply(call);
              const replyTail = summarizeReplyTail(conclusionText || call.reply_text, 180);
              const replyScrollHandle = this.callReplyScrollHandles.get(call.id) || null;
              let insertInfo = null;
              if (call.source_terminal) {
                const boundPanel = (vm.panels || []).find(
                  (pn) => (!call.source_host_id || pn.host_id === call.source_host_id) && pn.address === call.source_terminal
                );
                const rawLbl = boundPanel?.name || call.source_terminal;
                insertInfo = {
                  kind: "bound",
                  target: { host_id: call.source_host_id || "", address: call.source_terminal },
                  label: rawLbl.length > 18 ? `${rawLbl.slice(0, 18)}…` : rawLbl,
                };
              } else {
                const fb = vm.selectedSource || vm.focusedSource;
                if (fb?.address && !(fb.host_id === call.target_host_id && fb.address === call.target_terminal)) {
                  const rawLbl = fb.title || fb.name || fb.address;
                  insertInfo = {
                    kind: "focus",
                    target: fb,
                    label: rawLbl.length > 18 ? `${rawLbl.slice(0, 18)}…` : rawLbl,
                  };
                }
              }
              const showFollowUpInput = Boolean(call.reply_text && insertInfo && call.id === latestExpandedId);
              const noteVal = showFollowUpInput ? this.callFollowUpState.value().trim() : "";
              const crossHost = Boolean(
                call.source_host_id && call.target_host_id && call.source_host_id !== call.target_host_id
              );
              const srcLabel = crossHost
                ? `${hostNameMap.get(call.source_host_id) || call.source_host_id}/${call.source_terminal || "operator"}`
                : call.source_terminal || "operator";
              const dstLabel = crossHost
                ? `${hostNameMap.get(call.target_host_id) || call.target_host_id}/${call.target_terminal}`
                : call.target_terminal;
              return v_flex()
                .id(`call-card-${call.id}`)
                .w_full()
                .px(10)
                .py(8)
                .gap(4)
                .when(idx > 0, (el) => el.border_t_1().border_color(p.borderHairline))
                .when(isExpanded, (el) => el.bg(withAlpha(p.warm, "0c")))
                .child(
                  h_flex()
                    .id(`call-head-${call.id}`)
                    .w_full()
                    .items_center()
                    .justify_between()
                    .gap(6)
                    .cursor_pointer()
                    .on_click((_e, cx) => {
                      if (this.expandedCallIds.has(call.id)) {
                        this.collapseCallCard(call.id);
                      } else {
                        this.expandCallCard(call, cx);
                      }
                      cx.notify();
                    })
                    .child(
                      div()
                        .flex_1()
                        .min_w_0()
                        .text_size(11)
                        .font_semibold()
                        .text_color(p.fg)
                        .truncate()
                        .child(`${srcLabel} → ${dstLabel}`)
                    )
                    .child(
                      h_flex()
                        .items_center()
                        .gap(5)
                        .flex_shrink_0()
                        .child(
                          div()
                            .id(`call-del-${call.id}`)
                            .w(20)
                            .h(20)
                            .flex()
                            .flex_shrink_0()
                            .items_center()
                            .justify_center()
                            .rounded(5)
                            .bg(withAlpha(p.raised, "55"))
                            .border_1()
                            .border_color(p.borderPill)
                            .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
                            .when(vm.writesEnabled, (btn) =>
                              btn
                                .cursor_pointer()
                                .hover((s) =>
                                  s
                                    .bg(withAlpha(p.coral, "24"))
                                    .border_color(withAlpha(p.coral, "66"))
                                )
                                .on_click((_e, cx) => {
                                  cx.stop_propagation();
                                  cx.spawn(async (cx) => {
                                    const res = await this.ctrl.deletePanelCall(call.id, false);
                                    if (res?.ok) this.collapseCallCard(call.id);
                                    this.syncBadge();
                                    cx.notify();
                                  });
                                })
                            )
                            .when(!vm.writesEnabled, (btn) => btn.opacity(0.4))
                            .child(
                              svg("mods/cohere-hc/icons/ic-trash.svg")
                                .w(11)
                                .h(11)
                                .text_color(p.muted)
                            )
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
                        .child(
                          svg(`mods/cohere-hc/icons/${isExpanded ? "ic-chevron-down.svg" : "ic-chevron-right.svg"}`)
                            .w(11)
                            .h(11)
                            .text_color(p.dim)
                        )
                    )
                )
                .when(!isExpanded, (el) =>
                  el
                    .child(
                      div()
                        .id(`call-summary-${call.id}`)
                        .text_size(11)
                        .text_color(p.muted)
                        .truncate()
                        .cursor_pointer()
                        .on_click((_e, cx) => {
                          this.expandCallCard(call, cx);
                          cx.notify();
                        })
                        .child(call.prompt || "")
                    )
                    .when(Boolean(call.blocked_message), (sub) =>
                      sub.child(
                        div()
                          .text_size(10)
                          .text_color(p.coral)
                          .truncate()
                          .child(tr(lang, "call_blocked_prefix", { msg: call.blocked_message }))
                      )
                    )
                    .when(Boolean(replyTail), (sub) =>
                      sub.child(
                        h_flex()
                          .id(`call-reply-preview-${call.id}`)
                          .w_full()
                          .min_w_0()
                          .items_center()
                          .gap(4)
                          .cursor_pointer()
                          .on_click((_e, cx) => {
                            this.expandCallCard(call, cx);
                            cx.notify();
                          })
                          .child(
                            div()
                              .flex_shrink_0()
                              .text_size(10)
                              .font_medium()
                              .text_color(p.emerald)
                              .child(tr(lang, "call_reply_label"))
                          )
                          .child(
                            div()
                              .flex_1()
                              .min_w_0()
                              .overflow_hidden()
                              .whitespace_nowrap()
                              .text_ellipsis_start()
                              .text_size(10)
                              .text_color(p.emerald)
                              .child(replyTail)
                          )
                      )
                    )
                )
                .when(isExpanded, (el) =>
                  el
                    .child(
                      v_flex()
                        .w_full()
                        .gap(2)
                        .pt(2)
                        .child(div().text_size(10).font_semibold().text_color(p.dim).child(tr(lang, "call_prompt_full_label")))
                        .child(
                          div()
                            .text_size(11)
                            .line_height(1.4)
                            .text_color(p.muted)
                            .child(call.prompt || "")
                        )
                    )
                    .when(Boolean(call.blocked_message), (sub) =>
                      sub.child(
                        div()
                          .text_size(11)
                          .text_color(p.coral)
                          .child(tr(lang, "call_blocked_prefix", { msg: call.blocked_message }))
                      )
                    )
                    .when(Boolean(call.reply_text), (sub) =>
                      sub.child(
                        v_flex()
                          .w_full()
                          .gap(3)
                          .pt(2)
                          .child(
                            h_flex()
                              .w_full()
                              .items_center()
                              .justify_between()
                              .gap(6)
                              .child(
                                div()
                                  .text_size(10)
                                  .font_semibold()
                                  .text_color(p.emerald)
                                  .child(showingFull ? tr(lang, "call_reply_full_label") : tr(lang, "view_conclusion"))
                              )
                              .when(hasDistinctConclusion, (bar) =>
                                bar.child(
                                  h_flex()
                                    .items_center()
                                    .gap(4)
                                    .child(
                                      this.filterPill(
                                        t,
                                        `call-view-conc-${call.id}`,
                                        tr(lang, "view_conclusion"),
                                        !showingFull,
                                        (_e, cx) => {
                                          this.fullViewCallIds.delete(call.id);
                                          this.expandCallCard(call, cx);
                                          cx.notify();
                                        },
                                        p.emerald
                                      )
                                    )
                                    .child(
                                      this.filterPill(
                                        t,
                                        `call-view-full-${call.id}`,
                                        tr(lang, "view_full_output"),
                                        showingFull,
                                        (_e, cx) => {
                                          this.fullViewCallIds.add(call.id);
                                          this.expandCallCard(call, cx);
                                          cx.notify();
                                        },
                                        p.warm
                                      )
                                    )
                                )
                              )
                          )
                          .child(
                            this.renderScrollableOutputBox(t, {
                              scrollId: `call-reply-full-${call.id}`,
                              text: displayedReply,
                              scrollHandle: replyScrollHandle,
                              maxHeight: 240,
                              minHeight: 56,
                              lineHeight: 1.45,
                              textColor: p.isLight ? p.fg : "#E5E7EB",
                            })
                          )
                      )
                    )
                    .when(Boolean(call.error_message), (sub) =>
                      sub.child(div().text_size(10).text_color(p.coral).child(call.error_message))
                    )
                    .when(showFollowUpInput, (sub) =>
                      sub.child(
                        Input.new(this.callFollowUpState)
                          .w_full()
                          .px(8)
                          .py(4)
                          .rounded(5)
                          .bg(p.canvas)
                          .border_1()
                          .border_color(p.input)
                          .text_size(11)
                          .text_color(p.fg)
                      )
                    )
                    .child(
                      h_flex()
                        .gap(5)
                        .pt(3)
                        .flex_wrap()
                        .when(Boolean(call.reply_text), (bar) =>
                          bar.child(
                            this.actionButton(
                              t,
                              `call-copy-${call.id}`,
                              showingFull ? tr(lang, "btn_copy_reply") : tr(lang, "btn_copy_conclusion"),
                              (_e, cx) => {
                                cx.write_to_clipboard(displayedReply);
                                this.ctrl.setNotice("success", tr(lang, "notice_reply_copied"));
                                cx.notify();
                              },
                              { compact: true }
                            )
                          )
                        )
                        .when(Boolean(call.reply_text && insertInfo), (bar) =>
                          bar.child(
                            this.actionButton(
                              t,
                              `call-insert-${call.id}`,
                              noteVal
                                ? tr(lang, "btn_send_with_note", { target: insertInfo.label })
                                : tr(
                                    lang,
                                    insertInfo.kind === "bound" ? "btn_insert_bound_src" : "btn_insert_focus_src",
                                    { target: insertInfo.label }
                                  ),
                              (_e, cx) => {
                                cx.spawn(async (cx) => {
                                  const res = await this.ctrl.insertCallReplyToSource(call, {
                                    useFullText: showingFull,
                                    note: noteVal,
                                    fallbackTarget: insertInfo.target,
                                  });
                                  if (res?.ok && showFollowUpInput) {
                                    this.callFollowUpState.set_value("");
                                    this.callFollowUpState.blur();
                                  }
                                  cx.notify();
                                });
                              },
                              { primary: true, compact: true, disabled: !vm.writesEnabled }
                            )
                          )
                        )
                        .child(
                          this.actionButton(
                            t,
                            `call-jump-${call.id}`,
                            tr(lang, "btn_jump_target"),
                            (_e, cx) => {
                              cx.spawn(async (cx) => {
                                await this.ctrl.focusPanel({ host_id: call.target_host_id, address: call.target_terminal }, "auto");
                                cx.notify();
                              });
                            },
                            { compact: true }
                          )
                        )
                        .when(active, (bar) =>
                          bar.child(
                            this.actionButton(
                              t,
                              `call-cancel-${call.id}`,
                              tr(lang, "btn_cancel"),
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
                    )
                )
                .when(!isExpanded && active, (el) =>
                  el.child(
                    h_flex()
                      .gap(5)
                      .pt(2)
                      .child(
                        this.actionButton(
                          t,
                          `call-jump-${call.id}`,
                          tr(lang, "btn_jump_target"),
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
                          tr(lang, "btn_cancel"),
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
      );
  }

  renderHostCard(t, vm, h, liveMaps, hostLiveMeta, lang) {
    const p = this.palette(t);
    const kind = classifyHostKind(h);
    const stats = summarizeHostActivity(h, vm.panels, vm.clusterStatus, hostLiveMeta, lang);
    const transportLabel = formatTransportLabel(h, lang);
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
        ? tr(lang, "host_online_rtt", { rtt: stats.rttMs, transport: transportLabel })
        : tr(lang, "host_online", { transport: transportLabel })
      : tr(lang, "host_offline", { transport: transportLabel });
    const statusCol = h.online ? p.emerald : p.coral;

    return v_flex()
      .id(`host-card-${h.id}`)
      .w_full()
      .rounded(8)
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
        // Upper atmospheric banner zone (dark unchanged; light uses clean pastel wash)
        v_flex()
          .w_full()
          .p(10)
          .gap(10)
          .bg(p.isLight ? kind.lightBannerBg : withAlpha(kind.bannerTint, "aa"))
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
                      .rounded(6)
                      .bg(p.isLight ? "#FFFFFFe6" : "#0F1419cc")
                      .border_1()
                      .border_color(withAlpha(statusCol, p.isLight ? "48" : "44"))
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
                      .child(div().text_size(10).text_color(withAlpha(p.fg, "aa")).child(tr(lang, "host_card_hint")))
                      .child(svg("mods/cohere-hc/icons/ic-chevron-right.svg").w(10).h(10).text_color(withAlpha(p.fg, "88")))
                  )
              )
              .child(
                // Right mini-terminal telemetry widget (dark unchanged; light uses frosted paper card)
                v_flex()
                  .w(122)
                  .flex_shrink_0()
                  .p(7)
                  .gap(3)
                  .rounded(6)
                  .bg(p.isLight ? "#FFFFFFf2" : "#0C0E12e6")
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
                      .text_color(p.isLight ? p.muted : "#9CA3AF")
                      .truncate()
                      .child(`$ panels ${stats.totalPanels}`)
                  )
                  .child(
                    div()
                      .text_size(10)
                      .text_color(
                        p.isLight
                          ? stats.workingCount > 0
                            ? "#B45309"
                            : "#059669"
                          : stats.workingCount > 0
                            ? "#FBBF24"
                            : "#34D399"
                      )
                      .truncate()
                      .child(`  ${stats.workingCount} run · ${stats.doneCount} done`)
                  )
                  .child(
                    div()
                      .text_size(10)
                      .text_color(p.isLight ? p.fg : "#CBD5E1")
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
                  .child(tr(lang, modeObj.shortKey))
              )
              .child(
                div()
                  .px(6)
                  .py(2)
                  .rounded(6)
                  .bg(h.ephemeral ? withAlpha(p.warm, "22") : p.raised)
                  .border_1()
                  .border_color(h.ephemeral ? withAlpha(p.warm, "55") : p.borderCard)
                  .text_size(10)
                  .text_color(h.ephemeral ? p.warm : p.muted)
                  .child(h.ephemeral ? tr(lang, "host_role_ephem") : tr(lang, "host_role_perm"))
              )
          )
      );
  }

  renderGaugeBar(t, label, used, total, pct, color, lang) {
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
              .child(total > 0 ? `${used} / ${total} (${pct}%)` : tr(lang, "gauge_unconfigured"))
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

  renderHostDetail(t, vm, h, hostLiveMeta, lang) {
    const p = this.palette(t);
    const kind = classifyHostKind(h);
    const stats = summarizeHostActivity(h, vm.panels, vm.clusterStatus, hostLiveMeta, lang);
    const transportLabel = formatTransportLabel(h, lang);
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
            .py(3)
            .gap(4)
            .items_center()
            .rounded(6)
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
            .child(div().text_size(11).font_medium().text_color(p.fg).child(tr(lang, "btn_host_back")))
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
            .child(h.ephemeral ? tr(lang, "host_role_ephem_full") : tr(lang, "host_role_perm_full"))
        )
    );

    // Hero identity card (Photo 2 top)
    items.push(
      v_flex()
        .w_full()
        .p(12)
        .gap(10)
        .rounded(8)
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
                              ? tr(lang, "host_online_rtt", { rtt: stats.rttMs, transport: transportLabel })
                              : tr(lang, "host_online", { transport: transportLabel })
                            : tr(lang, "host_offline", { transport: transportLabel })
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
                tr(lang, "hd_new"),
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
                tr(lang, "hd_sessions", { count: stats.totalPanels }),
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
                h.ephemeral ? tr(lang, "hd_set_perm") : tr(lang, "hd_set_ephem"),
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
                isRenaming ? tr(lang, "btn_collapse") : tr(lang, "act_rename"),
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
                  .rounded(5)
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
                  tr(lang, "btn_save"),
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
                  tr(lang, "btn_cancel"),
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
        .rounded(7)
        .bg(p.surface)
        .border_1()
        .border_color(p.borderCard)
        .child(div().text_size(11).font_semibold().text_color(p.muted).child(tr(lang, "hd_sched_policy")))
        .child(
          h_flex()
            .w_full()
            .p(3)
            .gap(3)
            .rounded(6)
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
                  .rounded(5)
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
                  .child(tr(lang, opt.labelKey));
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
        .rounded(7)
        .bg(p.surface)
        .border_1()
        .border_color(p.borderCard)
        .child(
          h_flex()
            .w_full()
            .items_center()
            .justify_between()
            .child(div().text_size(11).font_semibold().text_color(p.muted).child(tr(lang, "hd_agent_breakdown")))
            .child(
              div()
                .px(6)
                .py(1)
                .rounded_full()
                .bg(p.raised)
                .text_size(10)
                .text_color(p.fg)
                .child(tr(lang, "hd_active_count", { count: stats.totalPanels }))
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
                          .child(div().text_size(11).text_color(p.muted).child(`${b.count} · ${b.pct}%`))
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
            : div().text_size(11).text_color(p.dim).child(tr(lang, "hd_no_active_sessions"))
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
        .rounded(7)
        .bg(p.surface)
        .border_1()
        .border_color(p.borderCard)
        .child(
          h_flex()
            .w_full()
            .items_center()
            .justify_between()
            .child(div().text_size(11).font_semibold().text_color(p.muted).child(tr(lang, "hd_telemetry")))
            .child(
              div()
                .text_size(10)
                .text_color(p.dim)
                .child(tr(lang, "hd_telemetry_summary", { run: stats.workingCount, blocked: stats.blockedCount }))
            )
        )
        .child(this.renderGaugeBar(t, tr(lang, "gauge_slots"), usd.slots || 0, tot.slots || 0, stats.slotPct, p.warm, lang))
        .when(Boolean(tot.cpu > 0), (el) =>
          el.child(this.renderGaugeBar(t, tr(lang, "gauge_cpu"), usd.cpu || 0, tot.cpu || 0, stats.cpuPct, p.sky, lang))
        )
        .when(Boolean(tot.gpu > 0), (el) =>
          el.child(this.renderGaugeBar(t, tr(lang, "gauge_gpu"), usd.gpu || 0, tot.gpu || 0, stats.gpuPct, p.emerald, lang))
        )
        .when(Boolean(tot.memory_mb > 0), (el) =>
          el.child(
            this.renderGaugeBar(
              t,
              tr(lang, "gauge_mem"),
              usd.memory_mb || 0,
              tot.memory_mb || 0,
              stats.memPct,
              "#A78BFA",
              lang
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
                    .child(div().text_size(10).text_color(p.dim).child(tr(lang, "meta_transport")))
                    .child(div().text_size(11).font_medium().text_color(p.fg).truncate().child(transportLabel))
                )
                .child(
                  v_flex()
                    .flex_1()
                    .min_w_0()
                    .gap(1)
                    .child(div().text_size(10).text_color(p.dim).child(tr(lang, "meta_core_id")))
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
                    .child(div().text_size(10).text_color(p.dim).child(tr(lang, "meta_hc_version")))
                    .child(div().text_size(11).font_medium().text_color(p.fg).truncate().child(h.hc_version || "—"))
                )
                .child(
                  v_flex()
                    .flex_1()
                    .min_w_0()
                    .gap(1)
                    .child(div().text_size(10).text_color(p.dim).child(tr(lang, "meta_rtt")))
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

  renderHostsTab(t, vm, lang) {
    const p = this.palette(t);
    const liveMaps = this.buildLiveMetaMaps();
    const hostLiveMeta = this.buildHostLiveMetaMap(vm.panels, liveMaps);

    // Inline Host Detail Dashboard (Photo 2)
    if (this.selectedHostId) {
      const target = (vm.hosts || []).find((h) => h.id === this.selectedHostId);
      if (target) {
        return this.renderHostDetail(t, vm, target, hostLiveMeta, lang);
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
          this.filterPill(t, "hf-all", tr(lang, "filter_all", { count: allHosts.length }), this.hostFilter === "all", (_e, cx) => {
            this.hostFilter = "all";
            cx.notify();
          })
        )
        .child(
          this.filterPill(t, "hf-online", tr(lang, "filter_online", { count: onlineCount }), this.hostFilter === "online", (_e, cx) => {
            this.hostFilter = "online";
            cx.notify();
          }, p.emerald)
        )
        .child(
          this.filterPill(t, "hf-perm", tr(lang, "filter_permanent", { count: permCount }), this.hostFilter === "permanent", (_e, cx) => {
            this.hostFilter = "permanent";
            cx.notify();
          })
        )
        .when(ephemCount > 0 || this.hostFilter === "ephemeral", (row) =>
          row.child(
            this.filterPill(t, "hf-ephem", tr(lang, "filter_ephemeral", { count: ephemCount }), this.hostFilter === "ephemeral", (_e, cx) => {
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
          .rounded(8)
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
                  .child(div().text_size(12).font_semibold().text_color(p.fg).child(tr(lang, "local_onboard_title")))
                  .child(div().text_size(11).text_color(p.muted).child(tr(lang, "local_onboard_desc")))
              )
          )
          .child(
            this.actionButton(
              t,
              "btn-connect-local-worker",
              tr(lang, "btn_connect_local"),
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
          .rounded(7)
          .bg(p.surface)
          .border_1()
          .border_color(p.borderCard)
          .text_size(12)
          .text_color(p.muted)
          .child(allHosts.length === 0 ? tr(lang, "empty_no_hosts") : tr(lang, "empty_filtered_hosts"))
      );
      return items;
    }

    for (const h of filteredHosts) {
      items.push(this.renderHostCard(t, vm, h, liveMaps, hostLiveMeta, lang));
    }

    return items;
  }

  renderInboxTab(t, vm, lang) {
    const p = this.palette(t);
    const panelCalls = vm.panelCalls || [];
    if (vm.cards.length === 0 && panelCalls.length === 0) {
      return [
        v_flex()
          .w_full()
          .p(20)
          .gap(6)
          .items_center()
          .rounded(8)
          .bg(p.surface)
          .border_1()
          .border_color(p.borderCard)
          .child(svg("mods/cohere-hc/icons/ic-check.svg").w(20).h(20).text_color(p.emerald))
          .child(div().text_size(12).font_semibold().text_color(p.fg).child(tr(lang, "inbox_empty_title")))
          .child(div().text_size(11).text_color(p.muted).child(tr(lang, "inbox_empty_desc"))),
      ];
    }
    const items = vm.cards.map((card) => {
      const urgent = card.severity === "critical" || card.severity === "high";
      const accent = urgent ? p.coral : p.warm;
      return v_flex()
        .w_full()
        .p(12)
        .gap(8)
        .rounded(7)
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
    if (panelCalls.length > 0) {
      items.push(this.renderCallLedger(t, vm, lang));
    }
    return items;
  }

  renderTasksAndArtifactsTab(t, vm, lang) {
    const p = this.palette(t);
    const showingArtifacts = vm.activeTab === "artifacts" || this.tasksSubTab === "artifacts";
    const items = [];

    // 2-segment switcher: 调度任务 | 验证产物
    items.push(
      h_flex()
        .w_full()
        .p(3)
        .gap(3)
        .rounded(6)
        .bg(p.surface)
        .border_1()
        .border_color(p.borderCard)
        .child(
          div()
            .id("subtab-tasks")
            .flex_1()
            .py(5)
            .rounded(5)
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
            .child(tr(lang, "subtab_tasks", { count: vm.tasks.length }))
        )
        .child(
          div()
            .id("subtab-artifacts")
            .flex_1()
            .py(5)
            .rounded(5)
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
            .child(tr(lang, "subtab_artifacts", { count: vm.artifacts.length }))
        )
    );

    if (showingArtifacts) {
      if (vm.artifacts.length === 0) {
        items.push(
          div()
            .w_full()
            .p(16)
            .rounded(7)
            .bg(p.surface)
            .border_1()
            .border_color(p.borderCard)
            .text_size(12)
            .text_color(p.muted)
            .child(tr(lang, "empty_no_artifacts"))
        );
        return items;
      }
      items.push(
        v_flex()
          .w_full()
          .rounded(7)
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
                    .child(
                      tr(lang, "artifact_meta", {
                        size: formatBytes(a.size_bytes),
                        sha: (a.sha256 || "").slice(0, 12),
                        state: tr(lang, a.is_effective ? "artifact_effective" : "artifact_pending"),
                      })
                    )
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
          .rounded(7)
          .bg(p.surface)
          .border_1()
          .border_color(p.borderCard)
          .text_size(12)
          .text_color(p.muted)
          .child(tr(lang, "empty_no_tasks"))
      );
      return items;
    }

    items.push(
      v_flex()
        .w_full()
        .rounded(7)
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

  renderLanguagePickerDialog(t) {
    const p = this.palette(t);
    const pr = props();
    const pref = this.getLangPref();
    const detected = this.getDetectedSysLang();
    const uiLang = this.currentLang();
    const detectedLabel = tr(uiLang, detected === "zh" ? "lang_name_zh" : "lang_name_en");
    const options = [
      { id: "system", title: tr(uiLang, "lang_opt_system"), desc: tr(uiLang, "lang_opt_system_desc", { detected: detectedLabel }) },
      { id: "zh", title: tr(uiLang, "lang_opt_zh"), desc: tr(uiLang, "lang_opt_zh_desc") },
      { id: "en", title: tr(uiLang, "lang_opt_en"), desc: tr(uiLang, "lang_opt_en_desc") },
    ];

    return v_flex()
      .id("cohere-hc-lang-dialog")
      .w_full()
      .p(14)
      .gap(10)
      .rounded(8)
      .bg(p.surface)
      .text_color(p.fg)
      .child(
        h_flex()
          .w_full()
          .items_center()
          .justify_between()
          .child(
            v_flex()
              .flex_1()
              .min_w_0()
              .gap(2)
              .child(div().text_size(14).font_semibold().text_color(p.fg).child(tr(uiLang, "lang_dialog_title")))
              .child(div().text_size(11).text_color(p.muted).child(tr(uiLang, "lang_dialog_subtitle")))
          )
          .child(
            this.iconButton(t, "btn-lang-close", "ic-close.svg", () => {
              if (pr?.overlay) closeOverlay(pr.overlay);
            })
          )
      )
      .child(
        v_flex()
          .w_full()
          .rounded(7)
          .bg(p.canvas)
          .border_1()
          .border_color(p.borderCard)
          .overflow_hidden()
          .children(
            options.map((opt, idx) => {
              const selected = pref === opt.id;
              return h_flex()
                .id(`lang-opt-${opt.id}`)
                .w_full()
                .px(11)
                .py(9)
                .gap(8)
                .items_center()
                .justify_between()
                .when(idx > 0, (el) => el.border_t_1().border_color(p.borderHairline))
                .when(selected, (el) => el.bg(withAlpha(p.warm, "16")))
                .cursor_pointer()
                .hover((s) => s.bg(selected ? withAlpha(p.warm, "22") : p.hover))
                .on_click(() => {
                  setShared(SHARED_LANG_PREF_KEY, opt.id);
                  const nextEffective = resolveEffectiveLang({
                    pref: opt.id,
                    systemLang: detected,
                    intlLocale: detectRuntimeIntlLocale(),
                  });
                  run("cohere-hc.sync_language");
                  const chosenLabel =
                    opt.id === "system"
                      ? `${tr(nextEffective, "lang_opt_system")} (${tr(nextEffective, nextEffective === "zh" ? "lang_name_zh" : "lang_name_en")})`
                      : opt.title;
                  notify({
                    title: tr(nextEffective, "lang_toast_updated", { label: chosenLabel }),
                    level: "info",
                    timeout: 2500,
                  });
                  if (pr?.overlay) closeOverlay(pr.overlay);
                })
                .child(
                  v_flex()
                    .flex_1()
                    .min_w_0()
                    .gap(2)
                    .child(
                      div()
                        .text_size(12)
                        .font_semibold()
                        .text_color(selected ? p.warm : p.fg)
                        .child(opt.title)
                    )
                    .child(div().text_size(10).text_color(p.muted).child(opt.desc))
                )
                .when(selected, (row) =>
                  row.child(svg("mods/cohere-hc/icons/ic-check.svg").w(14).h(14).flex_shrink_0().text_color(p.warm))
                );
            })
          )
      );
  }

  render(cx) {
    const t = theme();
    if (this.isLanguageDialog || props()?.view === "language_picker") {
      return this.renderLanguagePickerDialog(t);
    }

    if (!checking() && !this.pollTask && herdrWindow()?.visible !== false) {
      this.startPolling(cx);
    }

    if (!checking() && !props()?.overlay && !props()?.pane) {
      const activeLayoutName = String(shared("layout") || "").trim();
      if (
        activeLayoutName &&
        !this.windowDragSyncInFlight &&
        Date.now() - (this.lastWindowDragSyncAt || 0) > 2000 &&
        needsCohereBlockWindowDrag(layout(), activeLayoutName)
      ) {
        this.ensurePersonalLayoutWindowDrag(cx, 80);
      }
    }

    const lang = this.currentLang();
    this.ctrl.setLang(lang);
    this.syncLiveFocusedPanel(lang);

    const p = this.palette(t);
    const vm = this.ctrl.getViewModel();
    const notice = this.renderNotice(t, vm);

    let bodyItems;
    switch (vm.activeTab) {
      case "inbox":
        bodyItems = this.renderInboxTab(t, vm, lang);
        break;
      case "tasks":
      case "artifacts":
        bodyItems = this.renderTasksAndArtifactsTab(t, vm, lang);
        break;
      case "hosts":
        bodyItems = this.renderHostsTab(t, vm, lang);
        break;
      default:
        bodyItems = this.renderPanelsTab(t, vm, lang);
        break;
    }

    return v_flex()
      .size_full()
      .bg(p.canvas)
      .text_color(p.fg)
      .child(this.renderHeader(t, vm, lang))
      .when(Boolean(notice), (el) => el.child(notice))
      .child(
        v_flex()
          .id("cohere-hc-body")
          .track_focus(this.focusHandle)
          .flex_1()
          .w_full()
          .min_h_0()
          .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
          .child(
            v_flex()
              .id("cohere-hc-scroll")
              .size_full()
              .p(8)
              .gap(7)
              .overflow_y_scrollbar()
              .on_mouse_down("left", (_e, cx) => cx.stop_propagation())
              .children(bodyItems)
          )
      );
  }
}
