// Verified terminal navigation for cohere-hc.
// Resolves permanent host_id -> local desktop hc machine alias and verifies
// terminal labels (cohere.attempt / cohere.epoch) before calling pane.focus / terminal.peek / terminal.keep.
// Never guesses or blindly jumps to a mismatched terminal.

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
  const parsed = typeof rawList === "string" ? JSON.parse(rawList) : rawList;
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
