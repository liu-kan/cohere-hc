CREATE TABLE IF NOT EXISTS hosts (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    hc_machine_name TEXT NOT NULL DEFAULT '',
    transport_mode TEXT NOT NULL DEFAULT '',
    ssh_target TEXT NOT NULL DEFAULT '',
    ssh_port INTEGER NOT NULL DEFAULT 0,
    hc_binary TEXT NOT NULL DEFAULT '',
    hc_session TEXT NOT NULL DEFAULT '',
    ephemeral INTEGER NOT NULL DEFAULT 0,
    schedule_mode TEXT NOT NULL DEFAULT '',
    generation INTEGER NOT NULL DEFAULT 0,
    online INTEGER NOT NULL DEFAULT 0,
    keeps_running_after_logout INTEGER,
    logout_linger_user TEXT NOT NULL DEFAULT '',
    hc_version TEXT NOT NULL DEFAULT '',
    total_resources_json TEXT NOT NULL,
    used_resources_json TEXT NOT NULL,
    available_tools_json TEXT NOT NULL DEFAULT '[]',
    allowed_models_json TEXT NOT NULL DEFAULT '[]',
    last_seen_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS storage_domains (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    restricted INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS host_mounts (
    host_id TEXT NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
    domain_id TEXT NOT NULL REFERENCES storage_domains(id) ON DELETE CASCADE,
    root_id TEXT NOT NULL,
    local_path TEXT NOT NULL,
    rw_mode TEXT NOT NULL DEFAULT 'rw',
    sentinel_relpath TEXT NOT NULL DEFAULT '',
    sentinel_sha256 TEXT NOT NULL DEFAULT '',
    verified_at TEXT,
    last_error TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (host_id, domain_id, root_id)
);

CREATE TABLE IF NOT EXISTS projects (
    id TEXT PRIMARY KEY,
    name TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    allowed_hosts_json TEXT NOT NULL DEFAULT '[]',
    allowed_models_json TEXT NOT NULL DEFAULT '[]',
    restricted INTEGER NOT NULL DEFAULT 0,
    policy_version INTEGER NOT NULL DEFAULT 1,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS project_mounts (
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    domain_id TEXT NOT NULL REFERENCES storage_domains(id) ON DELETE CASCADE,
    root_id TEXT NOT NULL,
    is_primary INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (project_id, domain_id, root_id)
);

CREATE TABLE IF NOT EXISTS goals (
    id TEXT PRIMARY KEY,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    title TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'draft',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS plan_revisions (
    id TEXT PRIMARY KEY,
    goal_id TEXT NOT NULL REFERENCES goals(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    revision INTEGER NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending_approval',
    policy_version INTEGER NOT NULL DEFAULT 1,
    summary TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    UNIQUE(goal_id, revision)
);

CREATE TABLE IF NOT EXISTS tasks (
    id TEXT PRIMARY KEY,
    plan_revision_id TEXT NOT NULL REFERENCES plan_revisions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    title TEXT NOT NULL,
    command_json TEXT NOT NULL,
    workdir_uri TEXT NOT NULL DEFAULT '',
    inputs_json TEXT NOT NULL DEFAULT '[]',
    outputs_json TEXT NOT NULL DEFAULT '[]',
    required_tools_json TEXT NOT NULL DEFAULT '[]',
    resources_json TEXT NOT NULL,
    model_service TEXT NOT NULL DEFAULT '',
    allowed_hosts_json TEXT NOT NULL DEFAULT '[]',
    verify_command_json TEXT NOT NULL DEFAULT '[]',
    requires_human_review INTEGER NOT NULL DEFAULT 0,
    idempotent_retryable INTEGER NOT NULL DEFAULT 0,
    restricted INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL,
    wait_reason TEXT NOT NULL DEFAULT '',
    wait_details TEXT NOT NULL DEFAULT '',
    dispatch_version INTEGER NOT NULL DEFAULT 0,
    active_epoch INTEGER NOT NULL DEFAULT 0,
    active_attempt_id TEXT NOT NULL DEFAULT '',
    exception_host_id TEXT NOT NULL DEFAULT '',
    exception_approval_id TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks(status);
CREATE INDEX IF NOT EXISTS idx_tasks_plan ON tasks(plan_revision_id);

CREATE TABLE IF NOT EXISTS task_deps (
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    upstream_task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    PRIMARY KEY (task_id, upstream_task_id)
);

CREATE TABLE IF NOT EXISTS attempts (
    id TEXT PRIMARY KEY,
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    plan_revision_id TEXT NOT NULL REFERENCES plan_revisions(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    host_id TEXT NOT NULL REFERENCES hosts(id),
    epoch INTEGER NOT NULL,
    leader_term INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL,
    publish_revoked INTEGER NOT NULL DEFAULT 0,
    is_exception INTEGER NOT NULL DEFAULT 0,
    terminal_address TEXT NOT NULL DEFAULT '',
    staging_dir TEXT NOT NULL DEFAULT '',
    exit_code INTEGER,
    cancel_confirmed INTEGER NOT NULL DEFAULT 0,
    error_message TEXT NOT NULL DEFAULT '',
    osc_state TEXT NOT NULL DEFAULT '',
    osc_kind TEXT NOT NULL DEFAULT '',
    osc_message TEXT NOT NULL DEFAULT '',
    started_at TEXT NOT NULL,
    finished_at TEXT,
    updated_at TEXT NOT NULL,
    UNIQUE(task_id, epoch)
);

CREATE INDEX IF NOT EXISTS idx_attempts_task ON attempts(task_id);
CREATE INDEX IF NOT EXISTS idx_attempts_status ON attempts(status);

CREATE TABLE IF NOT EXISTS artifact_versions (
    id TEXT PRIMARY KEY,
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    attempt_id TEXT NOT NULL REFERENCES attempts(id) ON DELETE CASCADE,
    epoch INTEGER NOT NULL,
    logical_uri TEXT NOT NULL,
    host_id TEXT NOT NULL REFERENCES hosts(id),
    local_path TEXT NOT NULL,
    sha256 TEXT NOT NULL,
    size_bytes INTEGER NOT NULL,
    is_effective INTEGER NOT NULL DEFAULT 0,
    reviewed_by TEXT NOT NULL DEFAULT '',
    summary TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_artifacts_task ON artifact_versions(task_id);

CREATE TABLE IF NOT EXISTS approvals (
    id TEXT PRIMARY KEY,
    type TEXT NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending',
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    plan_revision_id TEXT NOT NULL DEFAULT '',
    task_id TEXT NOT NULL DEFAULT '',
    attempt_id TEXT NOT NULL DEFAULT '',
    transfer_id TEXT NOT NULL DEFAULT '',
    dedup_key TEXT NOT NULL DEFAULT '',
    target_revision INTEGER NOT NULL DEFAULT 0,
    target_sha256 TEXT NOT NULL DEFAULT '',
    policy_version INTEGER NOT NULL DEFAULT 1,
    payload_json TEXT NOT NULL DEFAULT '{}',
    decision_json TEXT NOT NULL DEFAULT '',
    decided_by TEXT NOT NULL DEFAULT '',
    expires_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_approvals_pending_dedup
    ON approvals(dedup_key)
    WHERE status = 'pending' AND dedup_key != '';

CREATE INDEX IF NOT EXISTS idx_approvals_status ON approvals(status);

CREATE TABLE IF NOT EXISTS transfers (
    id TEXT PRIMARY KEY,
    direction TEXT NOT NULL,
    status TEXT NOT NULL,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    plan_revision_id TEXT NOT NULL,
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    attempt_id TEXT NOT NULL DEFAULT '',
    approval_id TEXT NOT NULL DEFAULT '',
    source_host_id TEXT NOT NULL REFERENCES hosts(id),
    target_host_id TEXT NOT NULL REFERENCES hosts(id),
    manifest_sha256 TEXT NOT NULL,
    policy_version INTEGER NOT NULL DEFAULT 1,
    total_bytes INTEGER NOT NULL DEFAULT 0,
    moved_bytes INTEGER NOT NULL DEFAULT 0,
    staging_dir TEXT NOT NULL DEFAULT '',
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS transfer_items (
    id TEXT PRIMARY KEY,
    transfer_id TEXT NOT NULL REFERENCES transfers(id) ON DELETE CASCADE,
    logical_uri TEXT NOT NULL,
    source_local_path TEXT NOT NULL,
    target_local_path TEXT NOT NULL,
    staging_path TEXT NOT NULL DEFAULT '',
    expected_sha256 TEXT NOT NULL,
    size_bytes INTEGER NOT NULL,
    pulled_offset INTEGER NOT NULL DEFAULT 0,
    pushed_offset INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'pending',
    error_message TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_transfer_items_transfer ON transfer_items(transfer_id);

CREATE TABLE IF NOT EXISTS command_receipts (
    command_id TEXT PRIMARY KEY,
    action TEXT NOT NULL,
    actor_role TEXT NOT NULL,
    status_code INTEGER NOT NULL,
    response_json TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS events (
    seq INTEGER PRIMARY KEY AUTOINCREMENT,
    type TEXT NOT NULL,
    project_id TEXT NOT NULL DEFAULT '',
    task_id TEXT NOT NULL DEFAULT '',
    attempt_id TEXT NOT NULL DEFAULT '',
    approval_id TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS cluster_peers (
    node_id TEXT PRIMARY KEY,
    raft_addr TEXT NOT NULL,
    http_url TEXT NOT NULL DEFAULT '',
    ssh_port INTEGER NOT NULL DEFAULT 0,
    is_voter INTEGER NOT NULL DEFAULT 1,
    is_witness INTEGER NOT NULL DEFAULT 0,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS cluster_settings (
    key TEXT PRIMARY KEY,
    value_json TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS herdr_app_clients (
    client_id TEXT PRIMARY KEY,
    probe_addr TEXT NOT NULL DEFAULT '',
    reported_rtts_json TEXT NOT NULL DEFAULT '{}',
    last_seen_at TEXT NOT NULL,
    expires_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS panel_calls (
    id TEXT PRIMARY KEY,
    source_host_id TEXT NOT NULL DEFAULT '',
    source_terminal TEXT NOT NULL DEFAULT '',
    target_host_id TEXT NOT NULL,
    target_terminal TEXT NOT NULL,
    prompt TEXT NOT NULL DEFAULT '',
    auto_reply INTEGER NOT NULL DEFAULT 1,
    result_file TEXT NOT NULL DEFAULT '',
    sent_turn INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL DEFAULT 'waiting',
    blocked_message TEXT NOT NULL DEFAULT '',
    reply_text TEXT NOT NULL DEFAULT '',
    error_message TEXT NOT NULL DEFAULT '',
    created_by TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    completed_at TEXT
);

CREATE INDEX IF NOT EXISTS idx_panel_calls_status ON panel_calls(status);
