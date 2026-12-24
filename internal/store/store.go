package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schemaSQL string

var (
	ErrNetworkFSUnsupported = errors.New("sqlite state directory cannot reside on a network filesystem")
	ErrNotFound             = errors.New("record not found")
	ErrConflict             = errors.New("optimistic lock or state conflict")
	ErrStaleEpoch           = errors.New("stale attempt epoch rejected")
	ErrPublishRevoked       = errors.New("attempt publish right was revoked")
	ErrApprovalInvalid      = errors.New("approval is not pending, expired, or invalidated")
	ErrRetryForbidden       = errors.New("controlled retry is only allowed for idempotent_retryable tasks with confirmed stop")
)

// Store is the single-writer authoritative SQLite WAL coordinator store.
type Store struct {
	db     *sql.DB
	dbPath string
	mu     sync.Mutex // serializes write transactions cleanly across goroutines
}

// Open opens or initializes the SQLite WAL database on local disk.
func Open(dbPath string) (*Store, error) {
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file::memory:") {
		if err := rejectNetworkFS(dbPath); err != nil {
			return nil, err
		}
	}
	db, err := openSQLiteConn(dbPath)
	if err != nil {
		return nil, err
	}
	return &Store{db: db, dbPath: dbPath}, nil
}

func openSQLiteConn(dbPath string) (*sql.DB, error) {
	dsn := dbPath
	if dbPath != ":memory:" && !strings.Contains(dbPath, "?") {
		dsn = dbPath + "?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)"
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)

	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=FULL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			db.Close()
			return nil, fmt.Errorf("apply pragma %s: %w", p, err)
		}
	}

	if _, err := db.Exec(schemaSQL); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	if err := runMigrations(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	return s.db.Close()
}

// DBPath returns the database file path.
func (s *Store) DBPath() string {
	return s.dbPath
}

// Backup writes a consistent online SQLite snapshot to destPath using VACUUM INTO.
func (s *Store) Backup(ctx context.Context, destPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, "VACUUM INTO ?", destPath)
	return err
}

// NewID generates a random prefixed identifier.
func NewID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(b[:]))
}

func nowStr() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func parseTime(v string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, v)
	return t
}

func parseTimePtr(v sql.NullString) *time.Time {
	if !v.Valid || v.String == "" {
		return nil
	}
	t := parseTime(v.String)
	return &t
}

func nullTimeStr(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullBoolToAny(b *bool) any {
	if b == nil {
		return nil
	}
	return boolToInt(*b)
}

func scanNullBool(v sql.NullInt64) *bool {
	if !v.Valid {
		return nil
	}
	b := v.Int64 != 0
	return &b
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func appendEventTx(ctx context.Context, tx *sql.Tx, ev domain.Event) (int64, error) {
	if ev.PayloadJSON == "" {
		ev.PayloadJSON = "{}"
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO events(type, project_id, task_id, attempt_id, approval_id, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, ev.Type, ev.ProjectID, ev.TaskID, ev.AttemptID, ev.ApprovalID, ev.PayloadJSON, nowStrCtx(ctx))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// IdempotentResult holds the outcome of a command executed via WithIdempotentTx.
type IdempotentResult struct {
	Receipt  domain.CommandReceipt
	Replayed bool
}

// WithIdempotentTx executes fn atomically inside a SQLite transaction keyed by commandID.
// If commandID was already committed, fn is NOT invoked and the cached receipt is returned verbatim.
func (s *Store) WithIdempotentTx(
	ctx context.Context,
	commandID string,
	action string,
	actorRole domain.Role,
	fn func(tx *sql.Tx) (statusCode int, resp any, err error),
) (IdempotentResult, error) {
	if strings.TrimSpace(commandID) == "" {
		return IdempotentResult{}, fmt.Errorf("command_id is required for idempotent write")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return IdempotentResult{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var existing domain.CommandReceipt
	var createdAt string
	err = tx.QueryRowContext(ctx, `
		SELECT command_id, action, actor_role, status_code, response_json, created_at
		FROM command_receipts WHERE command_id = ?
	`, commandID).Scan(&existing.CommandID, &existing.Action, &existing.ActorRole, &existing.StatusCode, &existing.ResponseJSON, &createdAt)
	if err == nil {
		existing.CreatedAt = parseTime(createdAt)
		if err := tx.Commit(); err != nil {
			return IdempotentResult{}, err
		}
		return IdempotentResult{Receipt: existing, Replayed: true}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return IdempotentResult{}, err
	}

	statusCode, resp, fnErr := fn(tx)
	if fnErr != nil {
		return IdempotentResult{}, fnErr
	}
	if statusCode == 0 {
		statusCode = 200
	}
	respJSON := mustJSON(resp)
	ts := nowStrCtx(ctx)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO command_receipts(command_id, action, actor_role, status_code, response_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, commandID, action, string(actorRole), statusCode, respJSON, ts); err != nil {
		return IdempotentResult{}, err
	}

	if err := tx.Commit(); err != nil {
		return IdempotentResult{}, err
	}
	return IdempotentResult{
		Receipt: domain.CommandReceipt{
			CommandID:    commandID,
			Action:       action,
			ActorRole:    actorRole,
			StatusCode:   statusCode,
			ResponseJSON: respJSON,
			CreatedAt:    parseTime(ts),
		},
		Replayed: false,
	}, nil
}

// UpsertHost registers or updates a node keyed by permanent hc core.id.
func (s *Store) UpsertHost(ctx context.Context, h domain.Host) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if h.TotalResources.Slots <= 0 {
		h.TotalResources.Slots = 1
	}
	if h.AvailableTools == nil {
		h.AvailableTools = []string{}
	}
	if h.AllowedModels == nil {
		h.AllowedModels = []string{}
	}
	ts := nowStrCtx(ctx)
	if h.LastSeenAt.IsZero() {
		h.LastSeenAt = nowTimeCtx(ctx)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO hosts(
			id, name, hc_machine_name, transport_mode, ssh_target, ssh_port, hc_binary, hc_session,
			ephemeral, schedule_mode,
			generation, online, keeps_running_after_logout,
			logout_linger_user, hc_version, total_resources_json, used_resources_json,
			available_tools_json, allowed_models_json, last_seen_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			hc_machine_name = excluded.hc_machine_name,
			transport_mode = excluded.transport_mode,
			ssh_target = excluded.ssh_target,
			ssh_port = CASE WHEN excluded.ssh_port > 0 THEN excluded.ssh_port ELSE hosts.ssh_port END,
			hc_binary = excluded.hc_binary,
			hc_session = excluded.hc_session,
			ephemeral = excluded.ephemeral,
			schedule_mode = excluded.schedule_mode,
			generation = excluded.generation,
			online = excluded.online,
			keeps_running_after_logout = excluded.keeps_running_after_logout,
			logout_linger_user = excluded.logout_linger_user,
			hc_version = excluded.hc_version,
			total_resources_json = excluded.total_resources_json,
			available_tools_json = excluded.available_tools_json,
			allowed_models_json = excluded.allowed_models_json,
			last_seen_at = excluded.last_seen_at,
			updated_at = excluded.updated_at
	`,
		h.ID, h.Name, h.HCMachineName, h.TransportMode, h.SSHTarget, h.SSHPort, h.HCBinary, h.HCSession,
		boolToInt(h.Ephemeral), string(h.ScheduleMode),
		h.Generation, boolToInt(h.Online),
		nullBoolToAny(h.KeepsRunningAfterLogout), h.LogoutLingerUser, h.HCVersion,
		mustJSON(h.TotalResources), mustJSON(h.UsedResources),
		mustJSON(h.AvailableTools), mustJSON(h.AllowedModels),
		h.LastSeenAt.UTC().Format(time.RFC3339Nano), ts, ts,
	)
	if err != nil {
		return err
	}
	_, err = appendEventTx(ctx, tx, domain.Event{
		Type:        "host.upserted",
		PayloadJSON: mustJSON(map[string]any{"host_id": h.ID, "name": h.Name, "online": h.Online}),
	})
	if err != nil {
		return err
	}
	return tx.Commit()
}

const hostSelectBase = `
	SELECT id, name, hc_machine_name, transport_mode, ssh_target, ssh_port, hc_binary, hc_session,
	       ephemeral, schedule_mode,
	       generation, online, keeps_running_after_logout,
	       logout_linger_user, hc_version, total_resources_json, used_resources_json,
	       available_tools_json, allowed_models_json, last_seen_at, created_at, updated_at
	FROM hosts`

// GetHost loads a single host by its permanent core.id.
func (s *Store) GetHost(ctx context.Context, hostID string) (domain.Host, error) {
	row := s.db.QueryRowContext(ctx, hostSelectBase+` WHERE id = ?`, hostID)
	return scanHost(row)
}

// ListHosts returns all registered hosts ordered by ID.
func (s *Store) ListHosts(ctx context.Context) ([]domain.Host, error) {
	rows, err := s.db.QueryContext(ctx, hostSelectBase+` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Host
	for rows.Next() {
		h, err := scanHost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

type scannable interface {
	Scan(dest ...any) error
}

func scanHost(row scannable) (domain.Host, error) {
	var h domain.Host
	var ephemeral int
	var schedMode string
	var online int
	var linger sql.NullInt64
	var totalJSON, usedJSON, toolsJSON, modelsJSON string
	var lastSeen, created, updated string
	err := row.Scan(
		&h.ID, &h.Name, &h.HCMachineName, &h.TransportMode, &h.SSHTarget, &h.SSHPort, &h.HCBinary, &h.HCSession,
		&ephemeral, &schedMode,
		&h.Generation, &online, &linger,
		&h.LogoutLingerUser, &h.HCVersion, &totalJSON, &usedJSON,
		&toolsJSON, &modelsJSON, &lastSeen, &created, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return h, ErrNotFound
	}
	if err != nil {
		return h, err
	}
	h.Ephemeral = ephemeral != 0
	h.ScheduleMode = domain.HostScheduleMode(schedMode)
	h.Online = online != 0
	h.KeepsRunningAfterLogout = scanNullBool(linger)
	_ = json.Unmarshal([]byte(totalJSON), &h.TotalResources)
	_ = json.Unmarshal([]byte(usedJSON), &h.UsedResources)
	_ = json.Unmarshal([]byte(toolsJSON), &h.AvailableTools)
	_ = json.Unmarshal([]byte(modelsJSON), &h.AllowedModels)
	h.LastSeenAt = parseTime(lastSeen)
	h.CreatedAt = parseTime(created)
	h.UpdatedAt = parseTime(updated)
	return h, nil
}

// SetHostOnline updates online connectivity status for a host.
func (s *Store) SetHostOnline(ctx context.Context, hostID string, online bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ts := nowStrCtx(ctx)
	res, err := tx.ExecContext(ctx, `UPDATE hosts SET online = ?, last_seen_at = ?, updated_at = ? WHERE id = ?`, boolToInt(online), ts, ts, hostID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	_, err = appendEventTx(ctx, tx, domain.Event{
		Type:        "host.connectivity",
		PayloadJSON: mustJSON(map[string]any{"host_id": hostID, "online": online}),
	})
	if err != nil {
		return err
	}
	return tx.Commit()
}

// CreateStorageDomain registers a logical storage domain.
func (s *Store) CreateStorageDomain(ctx context.Context, d domain.StorageDomain) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d.Name == "" {
		d.Name = d.ID
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO storage_domains(id, name, description, restricted, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET name=excluded.name, description=excluded.description, restricted=excluded.restricted
	`, d.ID, d.Name, d.Description, boolToInt(d.Restricted), nowStrCtx(ctx))
	return err
}

// ListStorageDomains lists all storage domains.
func (s *Store) ListStorageDomains(ctx context.Context) ([]domain.StorageDomain, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, description, restricted, created_at FROM storage_domains ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.StorageDomain
	for rows.Next() {
		var d domain.StorageDomain
		var restr int
		var created string
		if err := rows.Scan(&d.ID, &d.Name, &d.Description, &restr, &created); err != nil {
			return nil, err
		}
		d.Restricted = restr != 0
		d.CreatedAt = parseTime(created)
		out = append(out, d)
	}
	return out, rows.Err()
}

// UpsertHostMount binds (domain_id, root_id) to a host's verified local path.
func (s *Store) UpsertHostMount(ctx context.Context, m domain.HostMount) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.RWMode == "" {
		m.RWMode = "rw"
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO host_mounts(host_id, domain_id, root_id, local_path, rw_mode, sentinel_relpath, sentinel_sha256, verified_at, last_error)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(host_id, domain_id, root_id) DO UPDATE SET
			local_path=excluded.local_path,
			rw_mode=excluded.rw_mode,
			sentinel_relpath=excluded.sentinel_relpath,
			sentinel_sha256=excluded.sentinel_sha256,
			verified_at=excluded.verified_at,
			last_error=excluded.last_error
	`, m.HostID, m.DomainID, m.RootID, m.LocalPath, m.RWMode, m.SentinelRelPath, m.SentinelSHA256, nullTimeStr(m.VerifiedAt), m.LastError)
	return err
}

// ListHostMounts lists mounts, optionally filtered by hostID (empty = all).
func (s *Store) ListHostMounts(ctx context.Context, hostID string) ([]domain.HostMount, error) {
	var rows *sql.Rows
	var err error
	if hostID != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT host_id, domain_id, root_id, local_path, rw_mode, sentinel_relpath, sentinel_sha256, verified_at, last_error
			FROM host_mounts WHERE host_id = ? ORDER BY domain_id, root_id
		`, hostID)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT host_id, domain_id, root_id, local_path, rw_mode, sentinel_relpath, sentinel_sha256, verified_at, last_error
			FROM host_mounts ORDER BY host_id, domain_id, root_id
		`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.HostMount
	for rows.Next() {
		var m domain.HostMount
		var verified sql.NullString
		if err := rows.Scan(&m.HostID, &m.DomainID, &m.RootID, &m.LocalPath, &m.RWMode, &m.SentinelRelPath, &m.SentinelSHA256, &verified, &m.LastError); err != nil {
			return nil, err
		}
		m.VerifiedAt = parseTimePtr(verified)
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetHostMount fetches one specific mount mapping.
func (s *Store) GetHostMount(ctx context.Context, hostID, domainID, rootID string) (domain.HostMount, error) {
	var m domain.HostMount
	var verified sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT host_id, domain_id, root_id, local_path, rw_mode, sentinel_relpath, sentinel_sha256, verified_at, last_error
		FROM host_mounts WHERE host_id = ? AND domain_id = ? AND root_id = ?
	`, hostID, domainID, rootID).Scan(&m.HostID, &m.DomainID, &m.RootID, &m.LocalPath, &m.RWMode, &m.SentinelRelPath, &m.SentinelSHA256, &verified, &m.LastError)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	if err != nil {
		return m, err
	}
	m.VerifiedAt = parseTimePtr(verified)
	return m, nil
}

// CreateProject creates a composite project across hosts/storage domains.
func (s *Store) CreateProject(ctx context.Context, p domain.Project) (domain.Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.ID == "" {
		p.ID = newIDCtx(ctx, "proj")
	}
	if p.PolicyVersion <= 0 {
		p.PolicyVersion = 1
	}
	if p.AllowedHosts == nil {
		p.AllowedHosts = []string{}
	}
	if p.AllowedModels == nil {
		p.AllowedModels = []string{}
	}
	ts := nowStrCtx(ctx)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO projects(id, name, description, allowed_hosts_json, allowed_models_json, restricted, policy_version, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, p.ID, p.Name, p.Description, mustJSON(p.AllowedHosts), mustJSON(p.AllowedModels), boolToInt(p.Restricted), p.PolicyVersion, ts, ts)
	if err != nil {
		return domain.Project{}, err
	}
	p.CreatedAt = parseTime(ts)
	p.UpdatedAt = p.CreatedAt
	return p, nil
}

// UpdateProjectPolicy updates allowed hosts/models/restricted flags, bumps policy_version,
// and invalidates any pending approvals bound to an older policy version.
func (s *Store) UpdateProjectPolicy(ctx context.Context, projectID string, allowedHosts, allowedModels []string, restricted bool) (domain.Project, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Project{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if allowedHosts == nil {
		allowedHosts = []string{}
	}
	if allowedModels == nil {
		allowedModels = []string{}
	}
	ts := nowStrCtx(ctx)
	res, err := tx.ExecContext(ctx, `
		UPDATE projects
		SET allowed_hosts_json = ?, allowed_models_json = ?, restricted = ?, policy_version = policy_version + 1, updated_at = ?
		WHERE id = ?
	`, mustJSON(allowedHosts), mustJSON(allowedModels), boolToInt(restricted), ts, projectID)
	if err != nil {
		return domain.Project{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.Project{}, ErrNotFound
	}

	var newVersion int64
	if err := tx.QueryRowContext(ctx, `SELECT policy_version FROM projects WHERE id = ?`, projectID).Scan(&newVersion); err != nil {
		return domain.Project{}, err
	}

	// Invalidate pending approvals bound to older policy versions.
	if _, err := tx.ExecContext(ctx, `
		UPDATE approvals SET status = 'invalidated', updated_at = ?
		WHERE project_id = ? AND status = 'pending' AND policy_version < ?
	`, ts, projectID, newVersion); err != nil {
		return domain.Project{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE transfers SET status = 'invalidated', updated_at = ?
		WHERE project_id = ? AND status IN ('pending_approval', 'approved') AND policy_version < ?
	`, ts, projectID, newVersion); err != nil {
		return domain.Project{}, err
	}

	_, err = appendEventTx(ctx, tx, domain.Event{
		Type:        "project.policy_updated",
		ProjectID:   projectID,
		PayloadJSON: mustJSON(map[string]any{"policy_version": newVersion}),
	})
	if err != nil {
		return domain.Project{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Project{}, err
	}
	return s.GetProject(ctx, projectID)
}

// GetProject loads a project by ID.
func (s *Store) GetProject(ctx context.Context, projectID string) (domain.Project, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, name, description, allowed_hosts_json, allowed_models_json, restricted, policy_version, created_at, updated_at
		FROM projects WHERE id = ?
	`, projectID)
	return scanProject(row)
}

// ListProjects lists all projects.
func (s *Store) ListProjects(ctx context.Context) ([]domain.Project, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, description, allowed_hosts_json, allowed_models_json, restricted, policy_version, created_at, updated_at
		FROM projects ORDER BY created_at DESC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Project
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func scanProject(row scannable) (domain.Project, error) {
	var p domain.Project
	var hostsJSON, modelsJSON string
	var restr int
	var created, updated string
	err := row.Scan(&p.ID, &p.Name, &p.Description, &hostsJSON, &modelsJSON, &restr, &p.PolicyVersion, &created, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	if err != nil {
		return p, err
	}
	p.Restricted = restr != 0
	_ = json.Unmarshal([]byte(hostsJSON), &p.AllowedHosts)
	_ = json.Unmarshal([]byte(modelsJSON), &p.AllowedModels)
	p.CreatedAt = parseTime(created)
	p.UpdatedAt = parseTime(updated)
	return p, nil
}

// BindProjectMount binds a storage domain root to a project.
func (s *Store) BindProjectMount(ctx context.Context, pm domain.ProjectMount) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO project_mounts(project_id, domain_id, root_id, is_primary)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(project_id, domain_id, root_id) DO UPDATE SET is_primary = excluded.is_primary
	`, pm.ProjectID, pm.DomainID, pm.RootID, boolToInt(pm.Primary))
	return err
}

// ListEventsSince fetches incremental events strictly after sinceSeq.
func (s *Store) ListEventsSince(ctx context.Context, sinceSeq int64, limit int) ([]domain.Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT seq, type, project_id, task_id, attempt_id, approval_id, payload_json, created_at
		FROM events WHERE seq > ? ORDER BY seq ASC LIMIT ?
	`, sinceSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Event
	for rows.Next() {
		var ev domain.Event
		var created string
		if err := rows.Scan(&ev.Seq, &ev.Type, &ev.ProjectID, &ev.TaskID, &ev.AttemptID, &ev.ApprovalID, &ev.PayloadJSON, &created); err != nil {
			return nil, err
		}
		ev.CreatedAt = parseTime(created)
		out = append(out, ev)
	}
	return out, rows.Err()
}

// LatestEventSeq returns the latest committed event sequence number.
func (s *Store) LatestEventSeq(ctx context.Context) (int64, error) {
	var seq sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(seq) FROM events`).Scan(&seq); err != nil {
		return 0, err
	}
	if !seq.Valid {
		return 0, nil
	}
	return seq.Int64, nil
}
