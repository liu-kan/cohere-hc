// Thin client for cohere-hc coordinator via `exec("cohere-hc", ["mod", ...])`.
// Credentials are never embedded in Mod source or passed on the command line;
// the cohere-hc binary reads ~/.config/cohere-hc/client.json (mode 0600) privately.
// Compatible with both real herdr-app ExecResult ({ code, stdout, stderr }) and raw string mocks.

const BASE_BACKOFF_MS = 1000;
const MAX_BACKOFF_MS = 15000;

export function unwrapExecResult(raw) {
  if (raw && typeof raw === "object" && "stdout" in raw) {
    if (typeof raw.code === "number" && raw.code !== 0) {
      const detail = (raw.stderr || raw.stdout || "").trim();
      throw new Error(detail || `command exited with code ${raw.code}`);
    }
    return raw.stdout;
  }
  return raw;
}

export class CohereClient {
  constructor(execFn, options = {}) {
    this.execFn = execFn;
    this.binary = options.binary || "cohere-hc";
    this.online = false;
    this.clusterStatus = null;
    this.lastSeq = 0;
    this.lastSyncAt = null;
    this.lastError = null;
    this.backoffMs = BASE_BACKOFF_MS;
    this.inFlightCommands = new Map();
    this.panels = [];
    this.panelHostErrors = {};
    this.snapshot = {
      seq: 0,
      projects: [],
      hosts: [],
      mounts: [],
      tasks: [],
      task_total: 0,
      approvals: [],
      artifacts: [],
      attempts: [],
      panel_calls: [],
    };
  }

  async runJSON(args) {
    const raw = await this.execFn(this.binary, args);
    const text = unwrapExecResult(raw);
    return typeof text === "string" ? JSON.parse(text) : text;
  }

  async fetchSnapshot(projectFilter = "", limit = 100, offset = 0) {
    const args = ["mod", "snapshot", "--limit", String(limit), "--offset", String(offset)];
    if (projectFilter) {
      args.push("--project", projectFilter);
    }
    try {
      const data = await this.runJSON(args);
      this.snapshot = {
        seq: data.seq || 0,
        projects: data.projects || [],
        hosts: data.hosts || [],
        mounts: data.mounts || [],
        tasks: data.tasks || [],
        task_total: data.task_total || 0,
        approvals: data.approvals || [],
        artifacts: data.artifacts || [],
        attempts: data.attempts || [],
        panel_calls: data.panel_calls || [],
      };
      this.lastSeq = this.snapshot.seq;
      this.clusterStatus = data.cluster_status || null;
      this.online = true;
      this.lastSyncAt = new Date().toISOString();
      this.lastError = null;
      this.backoffMs = BASE_BACKOFF_MS;
      return { ok: true, snapshot: this.snapshot };
    } catch (err) {
      this.markOffline(err);
      return { ok: false, error: this.lastError, lastSeq: this.lastSeq };
    }
  }

  async fetchPanels(hostFilter = "", includeFinished = false) {
    const args = ["mod", "panels"];
    if (hostFilter) {
      args.push("--host", hostFilter);
    }
    if (includeFinished) {
      args.push("--all");
    }
    try {
      const data = await this.runJSON(args);
      this.panels = data.panels || [];
      this.panelHostErrors = data.host_errors || {};
      if (Array.isArray(data.panel_calls)) {
        this.snapshot.panel_calls = data.panel_calls;
      }
      if (data.cluster_status) {
        this.clusterStatus = data.cluster_status;
      }
      this.online = true;
      this.lastError = null;
      this.backoffMs = BASE_BACKOFF_MS;
      return { ok: true, panels: this.panels, panelCalls: this.snapshot.panel_calls };
    } catch (err) {
      this.markOffline(err);
      return { ok: false, error: this.lastError };
    }
  }

  async pollEvents(limit = 200) {
    const args = ["mod", "events", "--since", String(this.lastSeq), "--limit", String(limit)];
    try {
      const data = await this.runJSON(args);
      const events = data.events || [];
      const latestSeq = data.latest_seq || this.lastSeq;
      if (data.cluster_status) {
        this.clusterStatus = data.cluster_status;
      }
      this.online = true;
      this.lastSyncAt = new Date().toISOString();
      this.lastError = null;
      this.backoffMs = BASE_BACKOFF_MS;

      if (events.length > 0 || latestSeq > this.lastSeq) {
        this.lastSeq = Math.max(this.lastSeq, latestSeq);
        return { ok: true, changed: true, events, latestSeq: this.lastSeq };
      }
      return { ok: true, changed: false, events: [], latestSeq: this.lastSeq };
    } catch (err) {
      this.markOffline(err);
      return { ok: false, changed: false, error: this.lastError, backoffMs: this.backoffMs };
    }
  }

  hasQuorum() {
    if (!this.clusterStatus) return true;
    return this.clusterStatus.has_quorum !== false;
  }

  // Executes an idempotent write command. Strictly refused when offline or without cluster quorum.
  async sendAction(action, payload = {}, explicitCommandId = "") {
    if (!this.online) {
      return {
        ok: false,
        blockedOffline: true,
        error: `Coordinator offline (last synced #${this.lastSeq}); write actions are disabled.`,
      };
    }
    if (!this.hasQuorum()) {
      return {
        ok: false,
        blockedNoQuorum: true,
        error: `Cluster has no quorum leader (read-only safety mode #${this.lastSeq}); write actions are disabled.`,
      };
    }

    const dedupKey = `${action}:${JSON.stringify(payload)}`;
    const commandId =
      explicitCommandId ||
      this.inFlightCommands.get(dedupKey) ||
      generateCommandId();
    this.inFlightCommands.set(dedupKey, commandId);

    try {
      const data = await this.runJSON([
        "mod",
        "action",
        "--command-id",
        commandId,
        "--action",
        action,
        "--payload",
        JSON.stringify(payload),
      ]);
      this.inFlightCommands.delete(dedupKey);
      return { ok: true, commandId, response: data };
    } catch (err) {
      const msg = err instanceof Error ? err.message : String(err);
      // Only mark offline if this looks like a transport/connectivity error rather than a 4xx business rejection.
      if (!msg.includes("coordinator HTTP 4")) {
        this.markOffline(err);
      } else {
        this.inFlightCommands.delete(dedupKey);
      }
      return { ok: false, commandId, error: msg };
    }
  }

  markOffline(err) {
    this.online = false;
    this.lastError = err instanceof Error ? err.message : String(err);
    this.backoffMs = Math.min(this.backoffMs * 2, MAX_BACKOFF_MS);
  }
}

export function generateCommandId() {
  const rand = Math.random().toString(16).slice(2, 10);
  return `cmd_${Date.now().toString(36)}_${rand}`;
}
