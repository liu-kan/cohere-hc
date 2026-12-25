// Pure bilingual (Chinese / English) i18n module for cohere-hc Herdr Mod.
// Zero gpui-kit / herdr static imports so it can be unit-tested directly with `node --test`.

export const SHARED_LANG_PREF_KEY = "cohere-hc.lang"; // "system" | "zh" | "en"
export const SHARED_SYS_LANG_KEY = "cohere-hc.sys_lang"; // "zh" | "en"

/**
 * Extracts the PRIMARY (first) language entry from macOS `defaults read -g AppleLanguages`.
 * Example input: `(\n    "en-US",\n    "zh-Hans-US"\n)` -> `"en-US"`.
 */
export function parseAppleLanguagesFirst(stdout) {
  const s = String(stdout || "");
  const m = s.match(/["']?([a-zA-Z]{2,3}(?:[-_][a-zA-Z0-9]+)*)["']?/);
  if (!m) return "";
  return m[1];
}

/**
 * Maps a POSIX/BCP-47 locale tag to `"zh"` or `"en"`, or `null` for non-informative values
 * (`""`, `"C"`, `"C.UTF-8"`, `"POSIX"`, `"und"`).
 */
export function normalizeLocaleToLang(rawLocale) {
  const raw = String(rawLocale || "").trim();
  if (!raw) return null;
  // Take first entry if colon-separated (e.g. LANGUAGE="zh_CN:en_US")
  const first = raw.split(":")[0].trim();
  // Strip encoding/modifier suffixes (e.g. .UTF-8, @euro)
  const clean = first.split(".")[0].split("@")[0].trim().toLowerCase().replace(/_/g, "-");
  if (!clean || clean === "c" || clean === "posix" || clean === "und") {
    return null;
  }
  const primary = clean.split("-")[0];
  if (primary === "zh" || clean.includes("hans") || clean.includes("hant")) {
    return "zh";
  }
  return "en";
}

/** Safely reads the JS runtime locale (synchronous fallback before OS probe completes). */
export function detectRuntimeIntlLocale() {
  try {
    return Intl?.DateTimeFormat?.().resolvedOptions?.().locale || "";
  } catch {
    return "";
  }
}

/** Normalizes user preference into `"system"`, `"zh"`, or `"en"`. */
export function normalizeLangPref(pref) {
  const p = String(pref || "").trim().toLowerCase();
  if (p === "zh" || p === "en") return p;
  return "system";
}

/** Resolves effective UI language (`"zh"` or `"en"`) from preference + detected OS locale. */
export function resolveEffectiveLang({ pref, systemLang, intlLocale } = {}) {
  const normPref = normalizeLangPref(pref);
  if (normPref === "zh") return "zh";
  if (normPref === "en") return "en";
  return normalizeLocaleToLang(systemLang) || normalizeLocaleToLang(intlLocale) || "en";
}

export const MESSAGES = {
  zh: {
    // Tabs & Groups
    tab_panels: "会话",
    tab_hosts: "主机",
    tab_inbox: "审批",
    tab_tasks: "任务",
    subtab_tasks: "调度任务 · {count}",
    subtab_artifacts: "验证产物 · {count}",
    group_needs_attention: "待处理",
    group_done: "已完成",
    group_working: "运行中",
    group_idle: "空闲",
    group_live: "终端",
    group_finished: "已结束",

    // Header & Cluster Status
    cluster_offline: "离线",
    cluster_no_quorum: "无多数派 · 只读",
    cluster_leader_peers: "Leader {leader} · {count} 节点",
    cluster_leader_only: "Leader {leader}",
    cluster_single_online: "单机在线",
    dock_sidebar: "靠边停靠",
    undock_sidebar: "取消停靠",
    restore_dock: "靠边停靠",
    dock_hidden_title: "Cohere HC 面板已隐藏",
    dock_hidden_body: "点此恢复，或用命令面板打开 Cohere HC: Open / Toggle Overlay 再点「靠边停靠」（id: {id}）",

    // Status & Transport
    status_finished: "已结束",
    status_blocked: "待确认",
    status_error: "异常",
    status_working: "运行中",
    status_done: "已完成",
    status_idle: "空闲",
    status_live: "终端",
    transport_reverse: "反向桥接",
    transport_ssh_port: "SSH :{port}",
    transport_ssh: "SSH 直连",
    transport_hc_named: "HC · {name}",
    transport_hc: "HC 节点",
    transport_local: "本机直连",
    brand_terminal: "终端",
    brand_agent: "Agent",

    // Filters & Source Chip
    filter_all: "全部 {count}",
    filter_attention: "待处理 {count}",
    filter_working: "运行中 {count}",
    filter_done: "已完成 {count}",
    filter_online: "在线 {count}",
    filter_permanent: "常驻 {count}",
    filter_ephemeral: "临时 {count}",
    src_active: "源: {host} · {name}",
    src_focus_active: '源(聚焦): "{title}"',
    src_focus_empty: "源(聚焦): (当前无聚焦终端)",
    src_pick_focused: "取当前聚焦为源",
    notice_no_focused_term: "当前没有聚焦的终端面板",
    notice_src_set: "已设源面板: {label}",
    notice_src_follow_on: "已开启跟随当前聚焦面板为源",
    host_filter_chip: "节点: {name}",
    partial_fetch_err: "部分节点面板拉取失败",
    empty_offline: "协调端离线，请检查 cohere-hc coord serve。",
    empty_no_panels: "暂无在线会话，点击右上角 + 在任意节点启动 Agent。",
    empty_filtered_panels: "当前筛选条件下没有会话。",
    btn_show_all_panels: "显示全部会话",

    // Spawn Drawer
    spawn_title: "新建跨节点 Agent 会话",
    btn_collapse: "收起",
    spawn_target_host: "目标主机",
    spawn_no_online_hosts: "暂无在线主机，请先到「主机」页接入",
    spawn_agent_type: "Agent 类型",
    preset_custom: "自定义...",
    spawn_ph_custom_cmd: "输入任意 Agent 命令 (如 grok -m grok-4 或 cursor-agent)",
    notice_custom_cmd_empty: "请输入要启动的自定义 Agent 命令",
    spawn_ph_name: "面板名称 (可选，如 reviewer)",
    spawn_ph_cwd: "工作目录 (可选)",
    spawn_ph_prompt: "初始提示词 (可选)",
    btn_current_cwd: "当前目录",
    spawn_show_in_space: "在当前 Space 显示",
    spawn_bg_only: "仅后台启动",
    btn_launch_agent: "启动 Agent",
    toast_spawn_ok_title: "Agent 会话已启动",
    toast_spawn_ok_body: "{name} · {host}",

    // Composer
    comp_call_title: "调用 {target}{replySuffix}",
    comp_call_reply_suffix: " · 完成后回传 {addr}",
    comp_call_self_hint: " · 当前源即为目标自身，不自动回传",
    comp_handoff_title: "转交上下文 → {target}",
    comp_send_title: "发送消息 → {target}",
    btn_cancel: "取消",
    btn_save: "保存",
    comp_ph_text: "输入指令或子任务提示词...",
    comp_ph_result_file: "目标机结果文件路径 (可选)",
    comp_if_idle: "仅 idle 发送",
    comp_send_now: "立即发送",
    comp_auto_reply: "自动回传",
    comp_no_reply: "不回传",
    btn_dispatch_call: "派发调用",
    btn_confirm_handoff: "确认转交",
    btn_send: "发送",
    notice_empty_msg: "请输入要发送的内容",

    // Session Row Actions
    act_call: "调用",
    act_focus: "聚焦",
    act_hide_preview: "收起",
    act_preview: "预览",
    act_send: "发消息",
    act_is_src: "★ 当前源",
    act_set_src: "设为源",
    act_handoff: "转交上下文",
    act_close_rename: "收起改名",
    act_rename: "改名",
    act_interrupt: "中断",
    act_kill: "结束",
    ph_rename_panel: "输入面板名称 (留空恢复默认)",
    preview_empty: "(加载中或屏幕为空...)",

    // Cross-panel Call Ledger
    call_ledger_title: "跨面板调用记录 · {count}",
    call_blocked_prefix: "阻塞: {msg}",
    call_reply_label: "回传:",
    call_reply_prefix: "回传: {text}",
    btn_jump_target: "跳转目标",
    btn_copy_reply: "复制回答",
    btn_copy_conclusion: "复制结论",
    btn_insert_source: "插入源面板",
    btn_insert_bound_src: "发回原源 ({target})",
    btn_insert_focus_src: "插入焦点 ({target})",
    btn_send_with_note: "带附言发送 ({target})",
    ph_call_followup: "可选：输入下一步指令，与上方回答一并发送...",
    view_conclusion: "净结论",
    view_full_output: "完整输出",
    toast_call_replied_title: "面板调用已完成 ({target})",
    btn_delete_call: "删除记录",
    call_reply_full_label: "完整回答",
    call_prompt_full_label: "任务指令",
    call_click_expand: "轻点展开完整回答",
    notice_reply_copied: "已复制回答到剪贴板",
    notice_no_reply_text: "该调用暂无可插入的回答",
    notice_no_source_for_insert: "请先在上方选定源面板（或取当前聚焦为源）",

    // Hosts & Host Detail
    host_online_rtt: "在线 · {rtt} ms · {transport}",
    host_online: "在线 · {transport}",
    host_offline: "离线 · {transport}",
    host_card_hint: "轻点查看节点详情与监控",
    host_role_ephem: "临时",
    host_role_perm: "常驻",
    host_role_ephem_full: "临时节点",
    host_role_perm_full: "常驻节点",
    sched_overflow_short: "常驻优先",
    sched_normal_short: "平等",
    sched_manual_short: "仅协同",
    sched_overflow_label: "常驻优先",
    sched_normal_label: "平等调度",
    sched_manual_label: "仅面板协同",
    btn_host_back: "返回主机列表",
    hd_new: "新建",
    hd_sessions: "会话 {count}",
    hd_set_perm: "设常驻",
    hd_set_ephem: "设临时",
    ph_rename_host: "输入新主机名称 (如 gpu-node)",
    hd_sched_policy: "调度策略",
    hd_agent_breakdown: "Agent 会话分布",
    hd_active_count: "{count} 个活跃",
    hd_no_active_sessions: "该节点暂无活跃会话。",
    hd_telemetry: "节点资源与连接监控",
    hd_telemetry_summary: "运行 {run} · 待处理 {blocked}",
    gauge_slots: "执行槽位 Slots",
    gauge_cpu: "CPU 核心",
    gauge_gpu: "GPU 卡数",
    gauge_mem: "内存 (MB)",
    gauge_unconfigured: "未配置",
    meta_transport: "连接通道",
    meta_core_id: "Core ID",
    meta_hc_version: "HC 版本",
    meta_rtt: "测量 RTT",
    local_onboard_title: "本机尚未接入协调网络",
    local_onboard_desc: "免开 sshd 反向桥接，开机自动上线、合盖离线",
    btn_connect_local: "一键接入本机 Agent",
    empty_no_hosts: "暂无已注册主机节点。",
    empty_filtered_hosts: "当前筛选条件下没有匹配主机。",

    // Inbox, Tasks & Artifacts
    inbox_empty_title: "收件箱已清空",
    inbox_empty_desc: "当前没有待审批任务、阻塞提醒或跨面板调用记录。",
    empty_no_artifacts: "暂无已验证产物。",
    artifact_meta: "{size} · sha256:{sha} · {state}",
    artifact_effective: "已生效",
    artifact_pending: "待审",
    empty_no_tasks: "暂无调度任务。",

    // Controller Notices
    notice_host_updated: "已更新主机配置 ({id})",
    notice_host_update_failed: "更新主机配置失败",
    notice_hc_unavailable: "当前环境不可调用 hc，请在终端运行 cohere-hc worker",
    notice_worker_start_failed: "启动本机 worker 失败: {msg}",
    notice_worker_running: "本机 worker 已在运行，正在刷新...",
    notice_worker_started: "已启动本机 reverse_hc worker，正在同步...",
    notice_worker_connected: "本机 Agent 已接入协调网络",
    notice_worker_connect_failed: "接入本机 Agent 失败: {msg}",
    notice_host_name_empty: "主机名称不能为空",
    notice_host_renamed: "主机已改名为 {name}（已持久化绑定 core.id）",
    notice_host_rename_failed: "修改主机名称失败",
    notice_panel_renamed: "面板 {terminal} 已改名为 {name}",
    notice_panel_name_reset: "面板 {terminal} 已恢复默认名称",
    notice_panel_rename_failed: "修改面板名称失败",
    notice_panel_spawned: "已启动面板 {addr} · {host}",
    notice_panel_spawn_failed: "启动面板失败",
    notice_panel_read_failed: "读取面板输出失败",
    notice_panel_sent: "已发送消息到 {terminal}",
    notice_panel_send_failed: "发送消息失败",
    notice_panel_handoff_ok: "已转交上下文 {src} → {dst}",
    notice_panel_handoff_failed: "转交上下文失败",
    notice_panel_call_auto: "已派发调用 {id} → {target}（自动回传已开启）",
    notice_panel_call_ok: "已派发调用 {id} → {target}",
    notice_panel_call_failed: "派发调用失败",
    notice_call_canceled: "已取消调用 {id}",
    notice_call_cancel_failed: "取消调用失败",
    notice_call_deleted: "已删除调用记录 {id}",
    notice_call_delete_failed: "删除调用记录失败",
    notice_panel_interrupted: "已中断 {terminal}",
    notice_panel_interrupt_failed: "中断失败",
    notice_panel_killed: "已结束 {terminal}",
    notice_panel_kill_failed: "结束面板失败",
    notice_action_ok: "操作 {action} 已完成",
    notice_action_failed: "操作失败",

    // Approval Cards
    card_question_title: "需要输入: {title}",
    card_question_sub: "Agent 报告了 OSC 7501 阻塞状态",
    card_open_terminal: "跳转到终端",
    card_keep_terminal: "固定到面板",
    card_pcall_blocked_title: "面板调用阻塞: {target}",
    card_pcall_blocked_sub: "节点 {host} 上的目标面板需要人工处理",
    card_jump_panel: "跳转到目标面板",
    card_cancel_call: "取消调用",
    card_plan_title: "审批计划 rev.{rev}（{count} 个任务）",
    card_plan_sub: "目标 {goal}",
    card_approve_plan: "批准计划",
    card_reject: "驳回",
    card_busy_title: "白名单节点忙碌: {title}",
    card_busy_sub: "{count} 个白名单主机正忙，可授予一次性豁免",
    card_busy_use_transfer: "使用 {host}（需审批跨城传输）",
    card_busy_use_same: "使用 {host}（同域 · 零拷贝）",
    card_keep_waiting: "继续排队等待",
    card_dir_in: "入站中转",
    card_dir_out: "出站回传",
    card_transfer_title: "{dir}传输（{count} 个文件，{size}）",
    card_approve_transfer: "批准并执行传输",
    card_deny_transfer: "拒绝传输",
    card_review_title: "产物签收: {task}",
    card_review_sub: "{count} 个已校验产物版本等待确认",
    card_approve_publish: "批准并发布",
    card_reject_outputs: "驳回产物",
    card_unknown_title: "安全锁 (状态未知): {task}",
    card_unknown_sub: "副作用不确定，已锁定写入与下游任务",
    card_inspect_terminal: "查看终端",
    card_mark_failed: "确认失败",
    card_controlled_retry: "受控重试（仅限幂等）",

    // Language Picker Dialog
    lang_dialog_title: "界面语言 / Language",
    lang_dialog_subtitle: "选择 Cohere HC 面板语言（将覆盖系统默认设置）",
    lang_opt_system: "跟随系统",
    lang_opt_system_desc: "当前检测到：{detected}",
    lang_opt_zh: "简体中文",
    lang_opt_zh_desc: "始终使用中文界面",
    lang_opt_en: "English",
    lang_opt_en_desc: "Always display English UI",
    lang_name_zh: "简体中文",
    lang_name_en: "English",
    lang_toast_updated: "界面语言已切换为 {label}",
    btn_close: "关闭",
  },

  en: {
    // Tabs & Groups
    tab_panels: "Sessions",
    tab_hosts: "Hosts",
    tab_inbox: "Inbox",
    tab_tasks: "Tasks",
    subtab_tasks: "DAG Tasks · {count}",
    subtab_artifacts: "Artifacts · {count}",
    group_needs_attention: "Needs Attention",
    group_done: "Done",
    group_working: "Working",
    group_idle: "Idle",
    group_live: "Shell",
    group_finished: "Finished",

    // Header & Cluster Status
    cluster_offline: "Offline",
    cluster_no_quorum: "No Quorum · Read-Only",
    cluster_leader_peers: "Leader {leader} · {count} peers",
    cluster_leader_only: "Leader {leader}",
    cluster_single_online: "Single Online",
    dock_sidebar: "Dock",
    undock_sidebar: "Undock",
    restore_dock: "Dock",
    dock_hidden_title: "Cohere HC panel hidden",
    dock_hidden_body: "Click to restore, or run Cohere HC: Open / Toggle Overlay from the palette and click Dock (id: {id})",

    // Status & Transport
    status_finished: "Finished",
    status_blocked: "Blocked",
    status_error: "Error",
    status_working: "Working",
    status_done: "Done",
    status_idle: "Idle",
    status_live: "Shell",
    transport_reverse: "Reverse Bridge",
    transport_ssh_port: "SSH :{port}",
    transport_ssh: "Direct SSH",
    transport_hc_named: "HC · {name}",
    transport_hc: "HC Machine",
    transport_local: "Local Core",
    brand_terminal: "Terminal",
    brand_agent: "Agent",

    // Filters & Source Chip
    filter_all: "All {count}",
    filter_attention: "Attention {count}",
    filter_working: "Working {count}",
    filter_done: "Done {count}",
    filter_online: "Online {count}",
    filter_permanent: "Always-on {count}",
    filter_ephemeral: "Ephemeral {count}",
    src_active: "Source: {host} · {name}",
    src_focus_active: 'Source(Focus): "{title}"',
    src_focus_empty: "Source(Focus): (none)",
    src_pick_focused: "Use Focused as Source",
    notice_no_focused_term: "No focused terminal panel",
    notice_src_set: "Source panel set: {label}",
    notice_src_follow_on: "Following focused panel as source",
    host_filter_chip: "Host: {name}",
    partial_fetch_err: "Some hosts failed to report panels",
    empty_offline: "Coordinator offline. Check cohere-hc coord serve.",
    empty_no_panels: "No active sessions. Click + above to launch an agent.",
    empty_filtered_panels: "No sessions match the current filter.",
    btn_show_all_panels: "Show All Sessions",

    // Spawn Drawer
    spawn_title: "New Cross-Node Agent Session",
    btn_collapse: "Hide",
    spawn_target_host: "Target Host",
    spawn_no_online_hosts: "No online hosts. Connect one in the Hosts tab.",
    spawn_agent_type: "Agent Type",
    preset_custom: "Custom...",
    spawn_ph_custom_cmd: "Enter any agent command (e.g. grok -m grok-4 or cursor-agent)",
    notice_custom_cmd_empty: "Please enter a custom agent command",
    spawn_ph_name: "Panel name (optional, e.g. reviewer)",
    spawn_ph_cwd: "Working directory (optional)",
    spawn_ph_prompt: "Initial prompt (optional)",
    btn_current_cwd: "Focused Dir",
    spawn_show_in_space: "Show in Space",
    spawn_bg_only: "Background Only",
    btn_launch_agent: "Launch Agent",
    toast_spawn_ok_title: "Agent session started",
    toast_spawn_ok_body: "{name} · {host}",

    // Composer
    comp_call_title: "Call {target}{replySuffix}",
    comp_call_reply_suffix: " · reply to {addr}",
    comp_call_self_hint: " · source is target itself; auto-reply off",
    comp_handoff_title: "Handoff Context → {target}",
    comp_send_title: "Send Message → {target}",
    btn_cancel: "Cancel",
    btn_save: "Save",
    comp_ph_text: "Enter instruction or sub-task prompt...",
    comp_ph_result_file: "Optional result file path on target host",
    comp_if_idle: "Send if idle",
    comp_send_now: "Send now",
    comp_auto_reply: "Auto-reply",
    comp_no_reply: "No reply",
    btn_dispatch_call: "Dispatch Call",
    btn_confirm_handoff: "Handoff",
    btn_send: "Send",
    notice_empty_msg: "Please enter a message",

    // Session Row Actions
    act_call: "Call",
    act_focus: "Focus",
    act_hide_preview: "Hide",
    act_preview: "Preview",
    act_send: "Send",
    act_is_src: "★ Source",
    act_set_src: "Set Source",
    act_handoff: "Handoff",
    act_close_rename: "Cancel Rename",
    act_rename: "Rename",
    act_interrupt: "Interrupt",
    act_kill: "Kill",
    ph_rename_panel: "Panel name (empty resets default)",
    preview_empty: "(Loading or screen is empty...)",

    // Cross-panel Call Ledger
    call_ledger_title: "Cross-Panel Calls · {count}",
    call_blocked_prefix: "Blocked: {msg}",
    call_reply_label: "Reply:",
    call_reply_prefix: "Reply: {text}",
    btn_jump_target: "Jump to Target",
    btn_copy_reply: "Copy Reply",
    btn_copy_conclusion: "Copy Conclusion",
    btn_insert_source: "Insert to Source",
    btn_insert_bound_src: "Send to Source ({target})",
    btn_insert_focus_src: "Insert to Focus ({target})",
    btn_send_with_note: "Send with Note ({target})",
    ph_call_followup: "Optional: add follow-up instruction to send together...",
    view_conclusion: "Conclusion",
    view_full_output: "Full Output",
    toast_call_replied_title: "Call replied ({target})",
    btn_delete_call: "Delete",
    call_reply_full_label: "Full Reply",
    call_prompt_full_label: "Prompt",
    call_click_expand: "Click to expand full reply",
    notice_reply_copied: "Copied reply to clipboard",
    notice_no_reply_text: "No reply text available for this call",
    notice_no_source_for_insert: "Select a source panel first (or click Use Focused as Source)",

    // Hosts & Host Detail
    host_online_rtt: "Online · {rtt} ms · {transport}",
    host_online: "Online · {transport}",
    host_offline: "Offline · {transport}",
    host_card_hint: "Click for host details & telemetry",
    host_role_ephem: "Temp",
    host_role_perm: "Static",
    host_role_ephem_full: "Ephemeral",
    host_role_perm_full: "Always-on",
    sched_overflow_short: "Overflow",
    sched_normal_short: "Equal",
    sched_manual_short: "Manual",
    sched_overflow_label: "Overflow",
    sched_normal_label: "Equal",
    sched_manual_label: "Manual Only",
    btn_host_back: "Back to Hosts",
    hd_new: "New",
    hd_sessions: "Sessions {count}",
    hd_set_perm: "Set Static",
    hd_set_ephem: "Set Temp",
    ph_rename_host: "New host name (e.g. gpu-node)",
    hd_sched_policy: "Scheduling Policy",
    hd_agent_breakdown: "Agent Sessions",
    hd_active_count: "{count} active",
    hd_no_active_sessions: "No active sessions on this host.",
    hd_telemetry: "Resources & Connection",
    hd_telemetry_summary: "{run} working · {blocked} blocked",
    gauge_slots: "Slots",
    gauge_cpu: "CPU Cores",
    gauge_gpu: "GPUs",
    gauge_mem: "Memory (MB)",
    gauge_unconfigured: "Not set",
    meta_transport: "Transport",
    meta_core_id: "Core ID",
    meta_hc_version: "HC Version",
    meta_rtt: "Measured RTT",
    local_onboard_title: "This computer is not connected",
    local_onboard_desc: "Zero-sshd reverse bridge: auto-connects on wake, drops cleanly on sleep",
    btn_connect_local: "Connect Local Agent",
    empty_no_hosts: "No registered hosts yet.",
    empty_filtered_hosts: "No hosts match the current filter.",

    // Inbox, Tasks & Artifacts
    inbox_empty_title: "Inbox is clear",
    inbox_empty_desc: "No pending approvals, blocked alerts, or cross-panel calls.",
    empty_no_artifacts: "No verified artifacts yet.",
    artifact_meta: "{size} · sha256:{sha} · {state}",
    artifact_effective: "effective",
    artifact_pending: "pending",
    empty_no_tasks: "No scheduled tasks.",

    // Controller Notices
    notice_host_updated: "Updated host config ({id})",
    notice_host_update_failed: "Failed to update host config",
    notice_hc_unavailable: "hc is unavailable here; run `cohere-hc worker` in a terminal",
    notice_worker_start_failed: "Failed to start local worker: {msg}",
    notice_worker_running: "Local worker already running, refreshing...",
    notice_worker_started: "Started local reverse_hc worker, syncing...",
    notice_worker_connected: "Local agent connected to coordinator",
    notice_worker_connect_failed: "Failed to connect local agent: {msg}",
    notice_host_name_empty: "Host name cannot be empty",
    notice_host_renamed: "Renamed host to {name} (bound to core.id)",
    notice_host_rename_failed: "Failed to rename host",
    notice_panel_renamed: "Renamed {terminal} to {name}",
    notice_panel_name_reset: "Reset {terminal} to default name",
    notice_panel_rename_failed: "Failed to rename panel",
    notice_panel_spawned: "Spawned {addr} on {host}",
    notice_panel_spawn_failed: "Failed to spawn panel",
    notice_panel_read_failed: "Failed to read panel output",
    notice_panel_sent: "Sent message to {terminal}",
    notice_panel_send_failed: "Failed to send message",
    notice_panel_handoff_ok: "Handed off {src} → {dst}",
    notice_panel_handoff_failed: "Handoff failed",
    notice_panel_call_auto: "Dispatched call {id} → {target} (auto-reply active)",
    notice_panel_call_ok: "Dispatched call {id} → {target}",
    notice_panel_call_failed: "Panel call failed",
    notice_call_canceled: "Canceled call {id}",
    notice_call_cancel_failed: "Cancel call failed",
    notice_call_deleted: "Deleted call {id}",
    notice_call_delete_failed: "Delete call failed",
    notice_panel_interrupted: "Interrupted {terminal}",
    notice_panel_interrupt_failed: "Interrupt failed",
    notice_panel_killed: "Terminated {terminal}",
    notice_panel_kill_failed: "Kill failed",
    notice_action_ok: "Action {action} succeeded",
    notice_action_failed: "Action failed",

    // Approval Cards
    card_question_title: "Input Needed: {title}",
    card_question_sub: "Agent reported OSC 7501 blocked state",
    card_open_terminal: "Jump to Terminal (Focus/Peek)",
    card_keep_terminal: "Pin in Pane (Keep)",
    card_pcall_blocked_title: "Panel Call Blocked: {target}",
    card_pcall_blocked_sub: "Target panel on {host} needs attention",
    card_jump_panel: "Jump to Target Panel",
    card_cancel_call: "Cancel Call",
    card_plan_title: "Approve Plan rev.{rev} ({count} tasks)",
    card_plan_sub: "Goal {goal}",
    card_approve_plan: "Approve Plan",
    card_reject: "Reject",
    card_busy_title: "Whitelist Busy: {title}",
    card_busy_sub: "{count} eligible host(s) busy; one-time exception available",
    card_busy_use_transfer: "Use {host} (Requires Transfer Approval)",
    card_busy_use_same: "Use {host} (Same Domain · 0 Copy)",
    card_keep_waiting: "Keep Waiting in Queue",
    card_dir_in: "Inbound Staging",
    card_dir_out: "Outbound Return",
    card_transfer_title: "{dir} Transfer ({count} file(s), {size})",
    card_approve_transfer: "Approve & Execute Transfer",
    card_deny_transfer: "Deny Transfer",
    card_review_title: "Artifact Sign-Off: {task}",
    card_review_sub: "{count} verified artifact version(s) awaiting review",
    card_approve_publish: "Approve & Publish",
    card_reject_outputs: "Reject Outputs",
    card_unknown_title: "Safety Lock (unknown): {task}",
    card_unknown_sub: "Side effects uncertain; writes & downstream locked",
    card_inspect_terminal: "Inspect Terminal",
    card_mark_failed: "Confirm Failed",
    card_controlled_retry: "Controlled Retry (Idempotent Only)",

    // Language Picker Dialog
    lang_dialog_title: "Language / 界面语言",
    lang_dialog_subtitle: "Choose display language (overrides system default)",
    lang_opt_system: "Follow System",
    lang_opt_system_desc: "Detected: {detected}",
    lang_opt_zh: "简体中文",
    lang_opt_zh_desc: "Always display Chinese UI",
    lang_opt_en: "English",
    lang_opt_en_desc: "Always display English UI",
    lang_name_zh: "简体中文",
    lang_name_en: "English",
    lang_toast_updated: "Language switched to {label}",
    btn_close: "Close",
  },
};

/** Translates `key` in `lang` (`"zh"` or `"en"`) with `{var}` interpolation. */
export function tr(lang, key, vars = {}) {
  const dict = lang === "en" ? MESSAGES.en : MESSAGES.zh;
  let text = dict[key] ?? MESSAGES.zh[key] ?? key;
  if (vars && typeof vars === "object") {
    for (const [k, v] of Object.entries(vars)) {
      text = text.replaceAll(`{${k}}`, v == null ? "" : String(v));
    }
  }
  return text;
}
