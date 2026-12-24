package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
)

type detCtxKey struct{}

// DeterministicMeta pins time, Raft leader term, and a deterministic ID seed so
// every Raft replica applying the same LogCommand produces identical SQLite rows.
type DeterministicMeta struct {
	Seed    string
	Now     time.Time
	Term    uint64
	counter atomic.Int64
}

// WithDeterministic attaches deterministic time/ID/term metadata to ctx.
func WithDeterministic(ctx context.Context, seed string, now time.Time, term uint64) context.Context {
	return context.WithValue(ctx, detCtxKey{}, &DeterministicMeta{
		Seed: seed,
		Now:  now.UTC(),
		Term: term,
	})
}

func detFromCtx(ctx context.Context) *DeterministicMeta {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(detCtxKey{}).(*DeterministicMeta)
	return m
}

func nowTimeCtx(ctx context.Context) time.Time {
	if m := detFromCtx(ctx); m != nil && !m.Now.IsZero() {
		return m.Now
	}
	return time.Now().UTC()
}

func nowStrCtx(ctx context.Context) string {
	return nowTimeCtx(ctx).Format(time.RFC3339Nano)
}

func termFromCtx(ctx context.Context) uint64 {
	if m := detFromCtx(ctx); m != nil {
		return m.Term
	}
	return 0
}

func newIDCtx(ctx context.Context, prefix string) string {
	if m := detFromCtx(ctx); m != nil && m.Seed != "" {
		seq := m.counter.Add(1)
		h := sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%d", m.Seed, prefix, seq)))
		return fmt.Sprintf("%s_%s", prefix, hex.EncodeToString(h[:8]))
	}
	return NewID(prefix)
}

// runMigrations applies additive schema migrations safely to existing V1 SQLite databases.
func runMigrations(db *sql.DB) error {
	migrations := []struct {
		table  string
		column string
		ddl    string
	}{
		{"hosts", "transport_mode", "ALTER TABLE hosts ADD COLUMN transport_mode TEXT NOT NULL DEFAULT ''"},
		{"hosts", "ssh_target", "ALTER TABLE hosts ADD COLUMN ssh_target TEXT NOT NULL DEFAULT ''"},
		{"hosts", "ssh_port", "ALTER TABLE hosts ADD COLUMN ssh_port INTEGER NOT NULL DEFAULT 0"},
		{"hosts", "hc_binary", "ALTER TABLE hosts ADD COLUMN hc_binary TEXT NOT NULL DEFAULT ''"},
		{"hosts", "hc_session", "ALTER TABLE hosts ADD COLUMN hc_session TEXT NOT NULL DEFAULT ''"},
		{"hosts", "ephemeral", "ALTER TABLE hosts ADD COLUMN ephemeral INTEGER NOT NULL DEFAULT 0"},
		{"hosts", "schedule_mode", "ALTER TABLE hosts ADD COLUMN schedule_mode TEXT NOT NULL DEFAULT ''"},
		{"attempts", "leader_term", "ALTER TABLE attempts ADD COLUMN leader_term INTEGER NOT NULL DEFAULT 0"},
		{"cluster_peers", "ssh_port", "ALTER TABLE cluster_peers ADD COLUMN ssh_port INTEGER NOT NULL DEFAULT 0"},
	}
	for _, m := range migrations {
		has, err := tableHasColumn(db, m.table, m.column)
		if err != nil {
			return err
		}
		if !has {
			if _, err := db.Exec(m.ddl); err != nil {
				return fmt.Errorf("migrate %s.%s: %w", m.table, m.column, err)
			}
		}
	}
	return nil
}

func tableHasColumn(db *sql.DB, table, column string) (bool, error) {
	rows, err := db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// ExportSnapshotTo writes a consistent online SQLite snapshot (via VACUUM INTO) to w.
func (s *Store) ExportSnapshotTo(ctx context.Context, w io.Writer) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	tmpFile := filepath.Join(filepath.Dir(s.dbPath), fmt.Sprintf(".snap-%d.db", time.Now().UnixNano()))
	if s.dbPath == ":memory:" {
		tmpFile = filepath.Join(os.TempDir(), fmt.Sprintf("cohere-snap-%d.db", time.Now().UnixNano()))
	}
	defer os.Remove(tmpFile)

	if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", tmpFile); err != nil {
		return fmt.Errorf("vacuum snapshot: %w", err)
	}
	f, err := os.Open(tmpFile)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(w, f)
	return err
}

// RestoreSnapshotFrom atomically replaces the underlying SQLite database with a Raft snapshot
// and re-opens the WAL connection.
func (s *Store) RestoreSnapshotFrom(ctx context.Context, r io.Reader) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.dbPath == ":memory:" {
		return fmt.Errorf("cannot restore snapshot into :memory: database")
	}

	tmpFile := s.dbPath + fmt.Sprintf(".restore-%d.tmp", time.Now().UnixNano())
	f, err := os.OpenFile(tmpFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		_ = os.Remove(tmpFile)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmpFile)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmpFile)
		return err
	}

	if err := s.db.Close(); err != nil {
		_ = os.Remove(tmpFile)
		return fmt.Errorf("close db before restore: %w", err)
	}
	_ = os.Remove(s.dbPath + "-wal")
	_ = os.Remove(s.dbPath + "-shm")

	if err := os.Rename(tmpFile, s.dbPath); err != nil {
		return fmt.Errorf("replace db with snapshot: %w", err)
	}

	db, err := openSQLiteConn(s.dbPath)
	if err != nil {
		return fmt.Errorf("reopen db after restore: %w", err)
	}
	s.db = db
	return nil
}

// ResetInterruptedTransfers resets chunk offsets on any `transferring` transfer whose local staging
// directory does not exist on the newly elected Leader, allowing clean SHA-256 verified resumption.
func (s *Store) ResetInterruptedTransfers(ctx context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	rows, err := s.db.QueryContext(ctx, `SELECT id, staging_dir FROM transfers WHERE status = 'transferring'`)
	if err != nil {
		return nil, err
	}
	type pair struct {
		id  string
		dir string
	}
	var candidates []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.id, &p.dir); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, p)
	}
	rows.Close()

	var resetIDs []string
	ts := nowStrCtx(ctx)
	for _, p := range candidates {
		if p.dir == "" {
			continue
		}
		if _, err := os.Stat(p.dir); os.IsNotExist(err) {
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return resetIDs, err
			}
			_, _ = tx.ExecContext(ctx, `UPDATE transfer_items SET pulled_offset = 0, pushed_offset = 0, status = 'pending', error_message = '' WHERE transfer_id = ? AND status NOT IN ('verified', 'cleaned')`, p.id)
			_, _ = tx.ExecContext(ctx, `UPDATE transfers SET status = 'approved', updated_at = ? WHERE id = ?`, ts, p.id)
			if err := tx.Commit(); err != nil {
				_ = tx.Rollback()
				return resetIDs, err
			}
			resetIDs = append(resetIDs, p.id)
		}
	}
	return resetIDs, nil
}

// UpsertClusterPeer persists a Raft cluster peer's HTTP URL, announced SSH port, and witness metadata in SQLite.
func (s *Store) UpsertClusterPeer(ctx context.Context, p domain.ClusterPeer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO cluster_peers(node_id, raft_addr, http_url, ssh_port, is_voter, is_witness, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(node_id) DO UPDATE SET
			raft_addr = excluded.raft_addr,
			http_url = excluded.http_url,
			ssh_port = CASE WHEN excluded.ssh_port > 0 THEN excluded.ssh_port ELSE cluster_peers.ssh_port END,
			is_voter = excluded.is_voter,
			is_witness = excluded.is_witness,
			updated_at = excluded.updated_at
	`, p.NodeID, p.RaftAddr, p.HTTPURL, p.SSHPort, boolToInt(p.Voter), boolToInt(p.Witness), nowStrCtx(ctx))
	return err
}

// DeleteClusterPeer removes a peer from the replicated metadata table.
func (s *Store) DeleteClusterPeer(ctx context.Context, nodeID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM cluster_peers WHERE node_id = ?`, nodeID)
	return err
}

// ListClusterPeers returns all replicated cluster peer metadata records.
func (s *Store) ListClusterPeers(ctx context.Context) ([]domain.ClusterPeer, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT node_id, raft_addr, http_url, ssh_port, is_voter, is_witness FROM cluster_peers ORDER BY node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ClusterPeer
	for rows.Next() {
		var p domain.ClusterPeer
		var v, w int
		if err := rows.Scan(&p.NodeID, &p.RaftAddr, &p.HTTPURL, &p.SSHPort, &v, &w); err != nil {
			return nil, err
		}
		p.Voter = v != 0
		p.Witness = w != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

// MergeClusterRTTPolicy applies only the non-nil fields in patch onto the existing cluster policy
// (initializing from defaults if none exists yet), so later-started nodes override only matching named parameters.
func (s *Store) MergeClusterRTTPolicy(ctx context.Context, patch domain.ClusterRTTPolicyPatch) (domain.ClusterRTTPolicy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cur := domain.DefaultClusterRTTPolicy(patch.UpdatedBy)
	var raw string
	if err := s.db.QueryRowContext(ctx, `SELECT value_json FROM cluster_settings WHERE key = 'rtt_policy'`).Scan(&raw); err == nil {
		_ = json.Unmarshal([]byte(raw), &cur)
	}

	if patch.LTTorrMS != nil {
		cur.LTTorrMS = *patch.LTTorrMS
		cur.Enabled = cur.LTTorrMS > 0
	}
	if patch.LTTimes != nil {
		if *patch.LTTimes >= 1 {
			cur.LTTimes = *patch.LTTimes
		}
	}
	if patch.LTTimeoutMS != nil {
		if *patch.LTTimeoutMS > 0 {
			cur.LTTimeoutMS = *patch.LTTimeoutMS
		}
	}
	if patch.UpdatedBy != "" {
		cur.UpdatedBy = patch.UpdatedBy
	}
	if !patch.UpdatedAt.IsZero() {
		cur.UpdatedAt = patch.UpdatedAt.UTC()
	} else {
		cur.UpdatedAt = nowTimeCtx(ctx)
	}
	cur.Enabled = cur.LTTorrMS > 0

	b, err := json.Marshal(cur)
	if err != nil {
		return domain.ClusterRTTPolicy{}, err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO cluster_settings(key, value_json, updated_at)
		VALUES ('rtt_policy', ?, ?)
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at
	`, string(b), nowStrCtx(ctx))
	return cur, err
}

// GetClusterRTTPolicy loads the replicated cluster RTT policy, or returns ErrNotFound if not set yet.
func (s *Store) GetClusterRTTPolicy(ctx context.Context) (domain.ClusterRTTPolicy, error) {
	var raw string
	err := s.db.QueryRowContext(ctx, `SELECT value_json FROM cluster_settings WHERE key = 'rtt_policy'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ClusterRTTPolicy{}, ErrNotFound
	}
	if err != nil {
		return domain.ClusterRTTPolicy{}, err
	}
	var p domain.ClusterRTTPolicy
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return domain.ClusterRTTPolicy{}, err
	}
	return p, nil
}

// UpsertHerdrAppPresence records an online herdr-app desktop client and its latest RTT measurements.
func (s *Store) UpsertHerdrAppPresence(ctx context.Context, p domain.HerdrAppPresence) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.ClientID == "" {
		return fmt.Errorf("client_id is required")
	}
	if p.LastSeenAt.IsZero() {
		p.LastSeenAt = nowTimeCtx(ctx)
	}
	if p.ExpiresAt.IsZero() {
		p.ExpiresAt = p.LastSeenAt.Add(2 * time.Minute)
	}
	rtts := p.ReportedRTTs
	if rtts == nil {
		rtts = map[string]int64{}
	}
	b, _ := json.Marshal(rtts)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO herdr_app_clients(client_id, probe_addr, reported_rtts_json, last_seen_at, expires_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(client_id) DO UPDATE SET
			probe_addr = excluded.probe_addr,
			reported_rtts_json = excluded.reported_rtts_json,
			last_seen_at = excluded.last_seen_at,
			expires_at = excluded.expires_at
	`, p.ClientID, p.ProbeAddr, string(b), p.LastSeenAt.UTC().Format(time.RFC3339Nano), p.ExpiresAt.UTC().Format(time.RFC3339Nano))
	return err
}

// ListActiveHerdrAppPresences returns all herdr-app desktop clients whose presence has not expired.
func (s *Store) ListActiveHerdrAppPresences(ctx context.Context, now time.Time) ([]domain.HerdrAppPresence, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT client_id, probe_addr, reported_rtts_json, last_seen_at, expires_at
		FROM herdr_app_clients ORDER BY client_id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.HerdrAppPresence
	for rows.Next() {
		var p domain.HerdrAppPresence
		var rttsJSON, seenStr, expStr string
		if err := rows.Scan(&p.ClientID, &p.ProbeAddr, &rttsJSON, &seenStr, &expStr); err != nil {
			return nil, err
		}
		p.LastSeenAt = parseTime(seenStr)
		p.ExpiresAt = parseTime(expStr)
		if !p.ExpiresAt.After(now) {
			continue
		}
		_ = json.Unmarshal([]byte(rttsJSON), &p.ReportedRTTs)
		out = append(out, p)
	}
	return out, rows.Err()
}

// ListActiveAttemptHostIDs returns the deduplicated set of host IDs currently running active attempts.
func (s *Store) ListActiveAttemptHostIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT host_id FROM attempts
		WHERE status IN ('starting', 'running', 'waiting_human', 'canceling')
		ORDER BY host_id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
