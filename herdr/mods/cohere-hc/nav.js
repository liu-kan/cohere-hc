// Verified terminal navigation for cohere-hc.
// Resolves permanent host_id -> local desktop hc machine alias and verifies
// terminal labels (cohere.attempt / cohere.epoch) before calling pane.focus / terminal.peek / terminal.keep.
// Also supports direct cross-node Panel navigation when desktop hc has the machine paired.

import { unwrapExecResult } from "./client.js";

export async function navigateToAttempt({
  attempt,
  hostBindings = {},
  openPanes = new Set(),
  hcFn,
  runFn,
  mode = "auto", // "auto" | "peek" | "keep"
}) {
  if (!attempt || !attempt.id) {
    return { ok: false, status: "invalid", message: "Missing attempt metadata." };
  }

  const hasBinding = Object.prototype.hasOwnProperty.call(hostBindings, attempt.host_id);
  if (!hasBinding) {
    return {
      ok: false,
      status: "rebind_required",
      requiresRebind: true,
      hostId: attempt.host_id,
      message: `Host ${attempt.host_id} is not bound to local hc or a desktop hc machine alias. Bind it before opening its terminal.`,
    };
  }

  const localMachineAlias = hostBindings[attempt.host_id] || ""; // "" = desktop local hc
  const rawList = await hcFn([
    "ls",
    "--all",
    "--json",
    "--label",
    `cohere.attempt=${attempt.id}`,
  ]);
  const text = unwrapExecResult(rawList);
  const parsed = typeof text === "string" ? JSON.parse(text) : text;
  const terminals = parsed.terminals || [];

  // Match terminal strictly by machine routing prefix + attempt/epoch labels (when returned).
  const expectedPrefix = localMachineAlias ? `${localMachineAlias}/` : "";
  const match = terminals.find((t) => {
    const addr = t.address || "";
    if (expectedPrefix && !addr.startsWith(expectedPrefix)) {
      return false;
    }
    if (!expectedPrefix && addr.includes("/")) {
      return false;
    }
    if (t.labels) {
      if (t.labels["cohere.attempt"] && t.labels["cohere.attempt"] !== attempt.id) {
        return false;
      }
      if (
        attempt.epoch != null &&
        t.labels["cohere.epoch"] &&
        String(t.labels["cohere.epoch"]) !== String(attempt.epoch)
      ) {
        return false;
      }
    }
    return true;
  });

  if (!match) {
    return {
      ok: false,
      status: "mismatch",
      requiresRebind: true,
      message: `No verified hc terminal found for attempt ${attempt.id} (epoch ${attempt.epoch}) on binding "${localMachineAlias || "local"}". Refusing to guess.`,
    };
  }

  const terminal = match.address;
  const attachCommand = `hc attach ${terminal}`;

  if (mode === "peek") {
    await runFn("terminal.peek", { terminal });
    return { ok: true, action: "terminal.peek", terminal, attachCommand };
  }
  if (mode === "keep") {
    await runFn("terminal.keep", { terminal });
    return { ok: true, action: "terminal.keep", terminal, attachCommand };
  }

  if (openPanes.has(terminal)) {
    await runFn("pane.focus", { terminal });
    return { ok: true, action: "pane.focus", terminal, attachCommand };
  }

  // Background terminal not currently visible in a pane: open non-destructively via terminal.peek
  // and return attach/keep options.
  await runFn("terminal.peek", { terminal });
  return {
    ok: true,
    action: "terminal.peek",
    terminal,
    attachCommand,
    canKeep: true,
  };
}

// Resolves a cross-node PanelInfo ({ host_id, address, hc_machine_name }) to a desktop herdr-app terminal
// address and focuses/peeks/keeps it in the window.
export async function navigateToPanel({
  panel,
  hostBindings = {},
  openPanes = new Set(),
  runFn,
  mode = "auto", // "auto" | "peek" | "keep"
}) {
  if (!panel || !panel.address) {
    return { ok: false, status: "invalid", message: "Missing panel address." };
  }
  const hasBinding = Object.prototype.hasOwnProperty.call(hostBindings, panel.host_id);
  let alias = hasBinding ? hostBindings[panel.host_id] : (panel.hc_machine_name || "");
  if (!hasBinding && panel.host_id && !panel.hc_machine_name && !openPanes.has(panel.address)) {
    // Allow bare local addresses if no binding table is populated, otherwise warn cleanly.
    if (Object.keys(hostBindings).length > 0) {
      return {
        ok: false,
        status: "rebind_required",
        requiresRebind: true,
        hostId: panel.host_id,
        message: `Host ${panel.host_id} is not paired in desktop hc machine ls. Pair it with 'hc machine add <name> <ssh>' or use Preview/Send via cohere-hc.`,
      };
    }
  }
  const bareAddr = panel.address.includes("/")
    ? panel.address.slice(panel.address.lastIndexOf("/") + 1)
    : panel.address;
  const terminal = alias ? `${alias}/${bareAddr}` : bareAddr;
  const attachCommand = `hc attach ${terminal}`;

  if (mode === "keep") {
    await runFn("terminal.keep", { terminal });
    return { ok: true, action: "terminal.keep", terminal, attachCommand };
  }
  if (mode === "peek") {
    await runFn("terminal.peek", { terminal });
    return { ok: true, action: "terminal.peek", terminal, attachCommand };
  }
  if (openPanes.has(terminal)) {
    await runFn("pane.focus", { terminal });
    return { ok: true, action: "pane.focus", terminal, attachCommand };
  }
  await runFn("terminal.peek", { terminal });
  return { ok: true, action: "terminal.peek", terminal, attachCommand, canKeep: true };
}
