// Thin client for cohere-hc coordinator via `exec("cohere-hc", ["mod", ...])`.
// Credentials are never embedded in Mod source or passed on the command line;
// the cohere-hc binary reads ~/.config/cohere-hc/client.json (mode 0600) privately.

const BASE_BACKOFF_MS = 1000;
const MAX_BACKOFF_MS = 15000;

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
    };
  }

  async fetchSnapshot(projectFilter = "", limit = 100, offset = 0) {
    const args = ["mod", "snapshot", "--limit", String(limit), "--offset", String(offset)];
    if (projectFilter) {
      args.push("--project", projectFilter);
    }
    try {
      const raw = await this.execFn(this.binary, args);
      const data = typeof raw === "string" ? JSON.parse(raw) : raw;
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

  async pollEvents(limit = 200) {
    const args = ["mod", "events", "--since", String(this.lastSeq), "--limit", String(limit)];
    try {
      const raw = await this.execFn(this.binary, args);
      const data = typeof raw === "string" ? JSON.parse(raw) : raw;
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
      const raw = await this.execFn(this.binary, [
        "mod",
        "action",
        "--command-id",
        commandId,
        "--action",
        action,
        "--payload",
        JSON.stringify(payload),
      ]);
      const data = typeof raw === "string" ? JSON.parse(raw) : raw;
      this.inFlightCommands.delete(dedupKey);
      return { ok: true, commandId, response: data };
    } catch (err) {
      this.markOffline(err);
      // Keep commandId mapped so a retry reuses the exact same idempotent command_id!
      return { ok: false, commandId, error: this.lastError };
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
