// Pure UI view-model helpers for cohere-hc Herdr Mod.
// Zero gpui-kit / herdr static imports so every helper is unit-testable with `node --test`.

import { tr } from "./i18n.js";

const HOST_DOT_PALETTE = [
  "#F472B6", // rose-pink
  "#84CC16", // lime
  "#A78BFA", // lavender
  "#38BDF8", // sky
  "#FBBF24", // amber
  "#34D399", // emerald
  "#FB923C", // coral-orange
];

export const AGENT_BRANDS = {
  antigravity: {
    id: "antigravity",
    label: "Antigravity CLI",
    iconPath: "mods/cohere-hc/icons/agent-antigravity.svg",
    accent: "#38BDF8",
  },
  claude: {
    id: "claude",
    label: "Claude",
    iconPath: "mods/cohere-hc/icons/agent-claude.svg",
    accent: "#E58E65",
  },
  codex: {
    id: "codex",
    label: "Codex",
    iconPath: "mods/cohere-hc/icons/agent-codex.svg",
    accent: "#818CF8",
  },
  grok: {
    id: "grok",
    label: "Grok Build",
    iconPath: "mods/cohere-hc/icons/agent-grok.svg",
    accent: "#E2E8F0",
  },
  copilot: {
    id: "copilot",
    label: "Copilot CLI",
    iconPath: "mods/cohere-hc/icons/agent-copilot.svg",
    accent: "#34D399",
  },
  gemini: {
    id: "gemini",
    label: "Gemini",
    iconPath: "mods/cohere-hc/icons/agent-gemini.svg",
    accent: "#A78BFA",
  },
  pi: {
    id: "pi",
    label: "Pi",
    iconPath: "mods/cohere-hc/icons/agent-pi.svg",
    accent: "#7C93F5",
  },
  opencode: {
    id: "opencode",
    label: "OpenCode",
    iconPath: "mods/cohere-hc/icons/agent-opencode.svg",
    accent: "#60A5FA",
  },
  cursor: {
    id: "cursor",
    label: "Cursor Agent",
    iconPath: "mods/cohere-hc/icons/agent-opencode.svg",
    accent: "#60A5FA",
  },
  aider: {
    id: "aider",
    label: "Aider",
    iconPath: "mods/cohere-hc/icons/agent-custom.svg",
    accent: "#34D399",
  },
  amp: {
    id: "amp",
    label: "Amp",
    iconPath: "mods/cohere-hc/icons/agent-custom.svg",
    accent: "#FB923C",
  },
  custom: {
    id: "custom",
    label: "Agent",
    iconPath: "mods/cohere-hc/icons/agent-custom.svg",
    accent: "#FBBF24",
  },
  cohere: {
    id: "cohere",
    label: "Cohere Agent",
    iconPath: "mods/cohere-hc/icons/agent-cohere.svg",
    accent: "#22D3EE",
  },
  terminal: {
    id: "terminal",
    label: "终端",
    iconPath: "mods/cohere-hc/icons/agent-terminal.svg",
    accent: "#94A3B8",
  },
};

/**
 * Safely normalizes #rgb, #rrggbb, or #rrggbbaa hex color strings into #rrggbbaa.
 * For 8-digit #rrggbbaa inputs (like Herdr's translucent `theme().border`, e.g. `#ffffff14`),
 * `alphaHex` is MULTIPLIED with the existing alpha instead of overwriting it so subtle borders
 * never get accidentally boosted into bright opaque white lines.
 * GPUI Kit strictly requires `#...` hex strings (never `rgba(...)` or `transparent`).
 */
export function withAlpha(hexColor, alphaHex = "ff", fallback = "#888888") {
  let cleanAlpha = String(alphaHex || "ff").replace(/^0x/i, "").trim().toLowerCase();
  if (cleanAlpha.length === 1) cleanAlpha = cleanAlpha + cleanAlpha;
  if (!/^[0-9a-f]{2}$/.test(cleanAlpha)) cleanAlpha = "ff";
  const targetAlpha = parseInt(cleanAlpha, 16);

  const raw = typeof hexColor === "string" ? hexColor.trim() : "";
  const body = raw.startsWith("#") ? raw.slice(1) : "";
  let rgb = "";
  let baseAlpha = 255;
  if (/^[0-9a-f]{3}$/i.test(body)) {
    rgb = body
      .split("")
      .map((ch) => ch + ch)
      .join("");
  } else if (/^[0-9a-f]{6}$/i.test(body)) {
    rgb = body;
  } else if (/^[0-9a-f]{8}$/i.test(body)) {
    rgb = body.slice(0, 6);
    baseAlpha = parseInt(body.slice(6, 8), 16);
  } else {
    const fb = String(fallback || "#888888").replace(/^#/, "");
    rgb = /^[0-9a-f]{6}$/i.test(fb) ? fb : "888888";
  }

  const finalAlpha = Math.max(0, Math.min(255, Math.round((baseAlpha * targetAlpha) / 255)));
  return `#${rgb.toLowerCase()}${finalAlpha.toString(16).padStart(2, "0")}`;
}

/**
 * Returns true when the given hex color is visually light (perceived luminance > 0.56).
 */
export function isLightHexColor(hexColor) {
  const raw = typeof hexColor === "string" ? hexColor.trim() : "";
  const body = raw.startsWith("#") ? raw.slice(1) : "";
  let rgb = "";
  if (/^[0-9a-f]{3}$/i.test(body)) {
    rgb = body
      .split("")
      .map((ch) => ch + ch)
      .join("");
  } else if (/^[0-9a-f]{6}$/i.test(body) || /^[0-9a-f]{8}$/i.test(body)) {
    rgb = body.slice(0, 6);
  } else {
    return false;
  }
  const r = parseInt(rgb.slice(0, 2), 16);
  const g = parseInt(rgb.slice(2, 4), 16);
  const b = parseInt(rgb.slice(4, 6), 16);
  const luminance = (0.299 * r + 0.587 * g + 0.114 * b) / 255;
  return luminance > 0.56;
}

/** Detects whether the active Herdr theme() is a light theme (e.g. `paper`). */
export function isLightTheme(t = {}) {
  const bg = t?.surface || t?.canvas || t?.background || "#16181C";
  return isLightHexColor(bg);
}

/**
 * Returns true ONLY when the active Herdr layout is `Cohere HC` (`cohere-hc` or a clone of it).
 * Prefers the live `layout()` tree's `cloned_from` / `title` when present so a stale `shared("layout")`
 * name cannot cause false positives on other layouts (e.g. `Herdr` / `main`).
 */
export function isCohereHCLayout(activeLayoutName, layoutTree = null) {
  const name = String(activeLayoutName || "").trim().toLowerCase();
  const title = typeof layoutTree?.title === "string" ? layoutTree.title.trim().toLowerCase() : "";
  const clonedFrom =
    typeof layoutTree?.cloned_from?.name === "string" ? layoutTree.cloned_from.name.trim().toLowerCase() : "";

  if (clonedFrom === "cohere-hc") return true;
  if (title) return title === "cohere hc" || title === "cohere-hc";
  return name === "cohere-hc";
}

/**
 * Shows the Herdr App settings button (`app.settings`) ONLY when Cohere HC is rendered
 * inside the active `Cohere HC` layout (not as an overlay, pane, or sidebar in another layout).
 */
export function shouldShowAppSettingsButton(activeLayoutName, layoutTree = null, modProps = null) {
  if (modProps?.overlay || modProps?.pane) return false;
  return isCohereHCLayout(activeLayoutName, layoutTree);
}

const SHIPPED_HERDR_LAYOUTS = new Set(["main", "terminals", "win98"]);

export function hasCohereModBlock(layoutTree) {
  if (!layoutTree || typeof layoutTree !== "object") return false;
  if (layoutTree.content && typeof layoutTree.content === "object" && layoutTree.content.mod === "cohere-hc") {
    return true;
  }
  if (Array.isArray(layoutTree.children)) {
    for (const child of layoutTree.children) {
      if (hasCohereModBlock(child)) return true;
    }
  }
  return false;
}

/**
 * Zero-allocation read-only check returning true when any non-floating `cohere-hc` block
 * in a personal layout tree lacks `"window_drag": true`.
 */
export function needsCohereBlockWindowDrag(layoutTree, activeLayoutName) {
  const name = String(activeLayoutName || "").trim();
  if (!name || SHIPPED_HERDR_LAYOUTS.has(name) || !layoutTree || typeof layoutTree !== "object") {
    return false;
  }
  const walk = (node) => {
    if (!node || typeof node !== "object") return false;
    if (node.content && typeof node.content === "object" && node.content.mod === "cohere-hc") {
      if (node.window_drag !== true) return true;
    }
    if (Array.isArray(node.children)) {
      for (const child of node.children) {
        if (walk(child)) return true;
      }
    }
    return false;
  };
  return walk(layoutTree);
}

/**
 * Ensures the `cohere-hc` sidebar block in personal borderless layouts (e.g. `herdr-t3`, `cohere-hc`,
 * clones) carries `"window_drag": true` so holding and dragging the blank top header strip moves
 * the window on macOS/Linux/Windows. Skips shipped read-only layouts and floating blocks.
 * Returns a deep-cloned patched layout tree when changes are needed, or `null` otherwise.
 */
export function patchCohereBlockWindowDrag(layoutTree, activeLayoutName) {
  const name = String(activeLayoutName || "").trim();
  if (!name || SHIPPED_HERDR_LAYOUTS.has(name) || !layoutTree || typeof layoutTree !== "object") {
    return null;
  }
  const cloned = JSON.parse(JSON.stringify(layoutTree));
  let changed = false;
  const walk = (node) => {
    if (!node || typeof node !== "object") return;
    if (node.content && typeof node.content === "object" && node.content.mod === "cohere-hc") {
      if (node.window_drag !== true) {
        node.window_drag = true;
        changed = true;
      }
    }
    if (Array.isArray(node.children)) {
      for (const child of node.children) {
        walk(child);
      }
    }
  };
  walk(cloned);
  return changed ? cloned : null;
}

/**
 * Persists `"window_drag": true` on the `cohere-hc` block inside a personal layout file
 * (`${appHome}/layouts/${activeLayoutName}.json`) using optimistic-locked `readTextFile` /
 * `writeTextFile` (matching `herdr-t3`'s `t3-chrome` pattern), falling back to `layout.set`
 * when the file is unavailable or the block only exists in live click state.
 */
export async function syncPersonalLayoutWindowDragFile({
  activeLayoutName,
  appHomeDir = "",
  readTextFile = null,
  writeTextFile = null,
  getLiveLayout = null,
  runCommand = null,
  maxAttempts = 4,
} = {}) {
  const name = String(activeLayoutName || "").trim();
  if (!name || SHIPPED_HERDR_LAYOUTS.has(name)) {
    return { patched: false, method: "skipped_shipped" };
  }
  const homeDir = String(appHomeDir || "").replace(/\/+$/, "");
  const filePath = homeDir ? `${homeDir}/layouts/${name}.json` : "";
  const attempts = Math.max(1, Number(maxAttempts) || 4);

  if (filePath && typeof readTextFile === "function" && typeof writeTextFile === "function") {
    for (let attempt = 0; attempt < attempts; attempt++) {
      let before = null;
      try {
        before = await readTextFile(filePath);
      } catch {
        before = null;
      }
      if (before === null) break;

      let saved;
      try {
        saved = JSON.parse(before);
      } catch {
        break;
      }
      if (!hasCohereModBlock(saved)) break;

      const patchedDisk = patchCohereBlockWindowDrag(saved, name);
      if (!patchedDisk) {
        const patchedLive = patchCohereBlockWindowDrag(getLiveLayout?.(), name);
        if (patchedLive && typeof runCommand === "function") {
          runCommand("layout.set", { layout: patchedLive });
          return { patched: true, method: "layout_set", filePath };
        }
        return { patched: false, method: "already_set", filePath };
      }

      const after = `${JSON.stringify(patchedDisk, null, 2)}\n`;
      try {
        await writeTextFile(filePath, after, before);
        return { patched: true, method: "file", filePath };
      } catch {
        // Optimistic-lock conflict (e.g. concurrent t3-chrome alignLayout write); retry with fresh read.
      }
    }
  }

  const patchedLive = patchCohereBlockWindowDrag(getLiveLayout?.(), name);
  if (patchedLive && typeof runCommand === "function") {
    runCommand("layout.set", { layout: patchedLive });
    return { patched: true, method: "layout_set", filePath };
  }
  return { patched: false, method: "noop", filePath };
}

/**
 * Quote-aware command tokenizer for custom agent launches (supports `'...'`, `"..."`, and `\ `).
 */
export function parseCommandArgv(cmdLine) {
  const s = String(cmdLine || "").trim();
  if (!s) return [];
  const out = [];
  let cur = "";
  let inSingle = false;
  let inDouble = false;
  let escaped = false;
  let hasToken = false;

  for (let i = 0; i < s.length; i++) {
    const ch = s[i];
    if (escaped) {
      cur += ch;
      escaped = false;
      hasToken = true;
      continue;
    }
    if (ch === "\\" && !inSingle) {
      escaped = true;
      hasToken = true;
      continue;
    }
    if (ch === "'" && !inDouble) {
      inSingle = !inSingle;
      hasToken = true;
      continue;
    }
    if (ch === '"' && !inSingle) {
      inDouble = !inDouble;
      hasToken = true;
      continue;
    }
    if (/\s/.test(ch) && !inSingle && !inDouble) {
      if (hasToken) {
        out.push(cur);
        cur = "";
        hasToken = false;
      }
      continue;
    }
    cur += ch;
    hasToken = true;
  }
  if (hasToken) {
    out.push(cur);
  }
  return out;
}

/**
 * Dynamically resolves panel boundary & divider colors from Herdr's active theme()
 * and live layout() tree so cards/hairlines match Herdr's native pane dividers 1:1.
 */
export function resolveThemeBorders(t = {}, layoutTree = null) {
  const resolveColorToken = (val) => {
    if (typeof val !== "string") return "";
    const s = val.trim();
    if (!s) return "";
    if (s.startsWith("#")) return s;
    if (t && typeof t[s] === "string" && t[s].trim().startsWith("#")) {
      return t[s].trim();
    }
    return "";
  };

  const line =
    resolveColorToken(layoutTree?.divider?.color) ||
    resolveColorToken(layoutTree?.colors?.border) ||
    resolveColorToken(t?.border) ||
    "#ffffff14";

  return {
    line,
    card: line,
    hairline: withAlpha(line, "8c"),
    pill: withAlpha(line, "a6"),
    activeNeutralBorder: resolveColorToken(t?.input) || line,
    activeUnderline: resolveColorToken(t?.accent) || resolveColorToken(t?.working) || "#E5B48C",
  };
}

/** Deterministic vivid dot color for a host name or ID (Photo 1 & 4 style). */
export function hostDotColor(hostNameOrId) {
  const s = String(hostNameOrId || "local");
  let hash = 0;
  for (let i = 0; i < s.length; i++) {
    hash = (hash * 31 + s.charCodeAt(i)) >>> 0;
  }
  return HOST_DOT_PALETTE[hash % HOST_DOT_PALETTE.length];
}

const PLAIN_SHELLS = new Set(["sh", "bash", "zsh", "fish", "dash", "ksh", "pwsh", "powershell", "cmd", "cmd.exe"]);

function matchBrandToken(text) {
  const s = String(text || "").toLowerCase();
  if (!s) return null;
  if (s.includes("antigravity") || /\bagy\b/.test(s)) return "antigravity";
  if (s.includes("claude")) return "claude";
  if (s.includes("codex") || s.includes("openai")) return "codex";
  if (/\bgrok\b/.test(s) || s.includes("grok-build")) return "grok";
  if (s.includes("copilot") || s.includes("gh-copilot")) return "copilot";
  if (s.includes("opencode")) return "opencode";
  if (s.includes("cursor-agent") || /\bcursor\b/.test(s)) return "cursor";
  if (/\baider\b/.test(s)) return "aider";
  if (/\bamp\b/.test(s)) return "amp";
  if (s.includes("gemini")) return "gemini";
  if (s.includes("cohere-lead") || s.includes("cohere-worker") || s.includes("cohere-hc")) return "cohere";
  if (/(^|[\/\s_-])pi([\/\s_-]|$)/.test(s)) return "pi";
  return null;
}

/** Classifies a panel into a visual Agent brand tile using live herdr-app metadata & backend fields. */
export function classifyAgentBrand(panel, liveMeta = null, lang = "zh") {
  const candidates = [
    liveMeta?.app,
    liveMeta?.program?.key,
    liveMeta?.program?.name,
    panel?.foreground_name,
    Array.isArray(panel?.foreground_argv) ? panel.foreground_argv.join(" ") : "",
    panel?.title,
    panel?.name,
    Array.isArray(panel?.argv) ? panel.argv.join(" ") : "",
  ];
  for (const c of candidates) {
    const key = matchBrandToken(c);
    if (key && AGENT_BRANDS[key]) {
      return AGENT_BRANDS[key];
    }
  }
  const primaryBin =
    Array.isArray(panel?.argv) && panel.argv[0]
      ? String(panel.argv[0]).trim().split("/").pop().toLowerCase()
      : "";
  const isCustomAgent =
    Boolean(panel?.osc_state) ||
    liveMeta?.program?.agent === true ||
    (panel?.labels?.["cohere.panel"] === "1" && Boolean(primaryBin) && !PLAIN_SHELLS.has(primaryBin));
  if (isCustomAgent) {
    const label =
      liveMeta?.program?.name ||
      panel?.foreground_name ||
      (Array.isArray(panel?.argv) && panel.argv[0] ? String(panel.argv[0]).split("/").pop() : "") ||
      tr(lang, "brand_agent");
    return { ...AGENT_BRANDS.custom, label };
  }
  return { ...AGENT_BRANDS.terminal, label: tr(lang, "brand_terminal") };
}

/** Classifies a host node into macos / gpu / linux visual identity for Host Cards & Detail view. */
export function classifyHostKind(host) {
  const name = String(host?.name || "").toLowerCase();
  const gpuCount = Number(host?.total_resources?.gpu || 0);
  const mode = String(host?.transport_mode || "").toLowerCase();

  if (
    name.includes("mac") ||
    name.includes("mbp") ||
    name.includes("imac") ||
    name.includes("darwin") ||
    name.includes("apple") ||
    (host?.ephemeral && mode === "reverse_hc" && gpuCount <= 0 && !name.includes("linux") && !name.includes("ubuntu"))
  ) {
    return {
      kind: "macos",
      iconPath: "mods/cohere-hc/icons/host-macos.svg",
      bannerTint: "#3B3759",
      lightBannerBg: "#EEF2FF",
      accent: "#A78BFA",
    };
  }
  if (gpuCount > 0 || name.includes("gpu") || name.includes("cuda") || name.includes("nv")) {
    return {
      kind: "gpu",
      iconPath: "mods/cohere-hc/icons/host-gpu.svg",
      bannerTint: "#1E3A34",
      lightBannerBg: "#ECFDF5",
      accent: "#34D399",
    };
  }
  return {
    kind: "linux",
    iconPath: "mods/cohere-hc/icons/host-linux.svg",
    bannerTint: "#402620",
    lightBannerBg: "#FFF7ED",
    accent: "#FB923C",
  };
}

/** Returns a clean, readable title for a session row (custom name -> title -> message -> brand/addr). */
export function formatPanelTitle(panel, brand = AGENT_BRANDS.terminal) {
  const customName = String(panel?.name || "").trim();
  if (customName) return customName;

  const rawTitle = String(panel?.title || "").trim();
  if (rawTitle) {
    // Strip trailing shell-style host/path separators if redundant.
    const cleaned = rawTitle
      .replace(/^[^:]{1,32}:\s*(~|\/[^\s]+)\s*$/, "")
      .replace(/\s+[—-]\s+(zsh|bash|fish|sh)$/i, "")
      .trim();
    if (cleaned) return cleaned;
  }

  const msg = String(panel?.osc_message || "").trim();
  if (msg) return msg;

  if (brand && brand.id !== "terminal") {
    return brand.label;
  }
  if (panel?.foreground_name) {
    return panel.foreground_name;
  }
  return String(panel?.address || "terminal");
}

/** Concise localized panel status word. */
export function formatStatusLabel(panel, lang = "zh") {
  if (!panel) return tr(lang, "status_live");
  if (panel.state === "finished") return tr(lang, "status_finished");
  const osc = String(panel.osc_state || "").toLowerCase();
  if (osc === "blocked") return tr(lang, "status_blocked");
  if (osc === "error") return tr(lang, "status_error");
  if (osc === "working") return tr(lang, "status_working");
  if (osc === "done") return tr(lang, "status_done");
  if (osc === "idle") return tr(lang, "status_idle");
  return tr(lang, "status_live");
}

/** Shortens /Users/<name>/... or /home/<name>/... (or explicit homeDir) to ~/... */
export function formatCompactPath(cwd, homeDir = "") {
  const raw = String(cwd || "").trim();
  if (!raw) return "";
  if (raw === "~" || raw.startsWith("~/")) return raw;

  const normHome = String(homeDir || "").trim().replace(/\/+$/, "");
  if (normHome) {
    if (raw === normHome) return "~";
    if (raw.startsWith(normHome + "/")) {
      return "~" + raw.slice(normHome.length);
    }
  }

  const m = raw.match(/^\/(?:Users|home)\/[^/]+(\/.*)?$/);
  if (m) {
    return m[1] ? `~${m[1]}` : "~";
  }
  return raw;
}

/** Concise localized transport label for host cards & detail view. */
export function formatTransportLabel(host, lang = "zh") {
  const mode = String(host?.transport_mode || "").toLowerCase();
  if (mode === "reverse_hc") return tr(lang, "transport_reverse");
  if (mode === "ssh_hc") {
    return host?.ssh_port ? tr(lang, "transport_ssh_port", { port: host.ssh_port }) : tr(lang, "transport_ssh");
  }
  if (mode === "hc_machine") {
    return host?.hc_machine_name
      ? tr(lang, "transport_hc_named", { name: host.hc_machine_name })
      : tr(lang, "transport_hc");
  }
  if (host?.ssh_target) {
    return host?.ssh_port ? tr(lang, "transport_ssh_port", { port: host.ssh_port }) : tr(lang, "transport_ssh");
  }
  return tr(lang, "transport_local");
}

/** Compact cluster status badge for the single-row brand header. */
export function formatClusterPill(vm, lang = "zh") {
  if (!vm?.online) {
    return { text: tr(lang, "cluster_offline"), state: "offline" };
  }
  if (!vm.hasQuorum) {
    return { text: tr(lang, "cluster_no_quorum"), state: "degraded" };
  }
  const cst = vm.clusterStatus;
  if (cst && cst.mode === "cluster") {
    const peerCount = Array.isArray(cst.peers) ? cst.peers.length : 0;
    const leader = cst.leader_id || "?";
    return {
      text: peerCount > 0
        ? tr(lang, "cluster_leader_peers", { leader, count: peerCount })
        : tr(lang, "cluster_leader_only", { leader }),
      state: "online",
    };
  }
  return { text: tr(lang, "cluster_single_online"), state: "online" };
}

/** Aggregates live panels, RTT, brand distribution, and slot/resource utilization for a host. */
export function summarizeHostActivity(host, panels = [], clusterStatus = null, liveMetaMap = null, lang = "zh") {
  const hostPanels = (panels || []).filter((p) => p.host_id === host?.id && p.state !== "finished");
  let workingCount = 0;
  let doneCount = 0;
  let blockedCount = 0;
  let idleCount = 0;
  let shellCount = 0;

  const brandCounts = new Map();
  for (const p of hostPanels) {
    const osc = String(p.osc_state || "").toLowerCase();
    if (osc === "blocked" || osc === "error") blockedCount++;
    else if (osc === "working") workingCount++;
    else if (osc === "done") doneCount++;
    else if (osc === "idle") idleCount++;
    else shellCount++;

    const liveMeta = liveMetaMap ? liveMetaMap.get(`${p.host_id}:${p.address}`) || null : null;
    const brand = classifyAgentBrand(p, liveMeta, lang);
    const prev = brandCounts.get(brand.id) || { id: brand.id, label: brand.label, accent: brand.accent, iconPath: brand.iconPath, count: 0 };
    prev.count++;
    brandCounts.set(brand.id, prev);
  }

  const totalPanels = hostPanels.length;
  const brandBreakdown = Array.from(brandCounts.values())
    .sort((a, b) => b.count - a.count || a.label.localeCompare(b.label))
    .map((entry) => ({
      ...entry,
      pct: totalPanels > 0 ? Math.max(4, Math.round((entry.count / totalPanels) * 100)) : 0,
    }));

  const targetRtts = clusterStatus?.rtt_report?.target_rtts || {};
  let rttMs = null;
  if (host?.id && typeof targetRtts[host.id] === "number" && Number.isFinite(targetRtts[host.id])) {
    rttMs = Math.max(0, Math.round(targetRtts[host.id]));
  } else if (
    host?.online &&
    (host.transport_mode === "local_hc" || !host.transport_mode) &&
    clusterStatus?.node_id &&
    host.name === clusterStatus.node_id
  ) {
    rttMs = 0;
  }

  const clampPct = (used, total) => {
    const u = Number(used || 0);
    const t = Number(total || 0);
    if (t <= 0) return 0;
    return Math.max(0, Math.min(100, Math.round((u / t) * 100)));
  };

  return {
    totalPanels,
    workingCount,
    doneCount,
    blockedCount,
    idleCount,
    shellCount,
    rttMs,
    brandBreakdown,
    slotPct: clampPct(host?.used_resources?.slots, host?.total_resources?.slots),
    cpuPct: clampPct(host?.used_resources?.cpu, host?.total_resources?.cpu),
    gpuPct: clampPct(host?.used_resources?.gpu, host?.total_resources?.gpu),
    memPct: clampPct(host?.used_resources?.memory_mb, host?.total_resources?.memory_mb),
  };
}

/** Filters grouped panels by attention filter pill & optional host filter, computing pill counts. */
export function filterPanelGroups(panelGroups = [], filterMode = "all", hostFilterId = "") {
  const counts = { all: 0, attention: 0, working: 0, done: 0 };
  const out = [];

  for (const group of panelGroups || []) {
    const hostMatched = hostFilterId
      ? (group.panels || []).filter((p) => p.host_id === hostFilterId)
      : group.panels || [];
    if (hostMatched.length === 0) continue;

    counts.all += hostMatched.length;
    if (group.id === "needs_attention") counts.attention += hostMatched.length;
    else if (group.id === "working") counts.working += hostMatched.length;
    else if (group.id === "done") counts.done += hostMatched.length;

    const include =
      filterMode === "all" ||
      (filterMode === "attention" && group.id === "needs_attention") ||
      (filterMode === "working" && group.id === "working") ||
      (filterMode === "done" && group.id === "done");

    if (include) {
      out.push({
        ...group,
        count: hostMatched.length,
        panels: hostMatched,
      });
    }
  }

  return { groups: out, counts };
}
