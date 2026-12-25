package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/liu-kan/cohere-hc/internal/domain"
)

const panelCallSelectBase = `
	SELECT id, source_host_id, source_terminal, target_host_id, target_terminal,
	       prompt, auto_reply, result_file, sent_turn, status,
	       blocked_message, reply_text, error_message, created_by,
	       created_at, updated_at, completed_at
	FROM panel_calls`

func scanPanelCall(row scannable) (domain.PanelCall, error) {
	var pc domain.PanelCall
	var autoReply int
	var status, created, updated string
	var completed sql.NullString
	err := row.Scan(
		&pc.ID, &pc.SourceHostID, &pc.SourceTerminal, &pc.TargetHostID, &pc.TargetTerminal,
		&pc.Prompt, &autoReply, &pc.ResultFile, &pc.SentTurn, &status,
		&pc.BlockedMessage, &pc.ReplyText, &pc.ErrorMessage, &pc.CreatedBy,
		&created, &updated, &completed,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return pc, ErrNotFound
	}
	if err != nil {
		return pc, err
	}
	pc.AutoReply = autoReply != 0
	pc.Status = domain.PanelCallStatus(status)
	pc.CreatedAt = parseTime(created)
	pc.UpdatedAt = parseTime(updated)
	pc.CompletedAt = parseTimePtr(completed)
	return pc, nil
}

// CreatePanelCall persists a new cross-panel or same-panel call and emits a panel_call.created event.
func (s *Store) CreatePanelCall(ctx context.Context, pc domain.PanelCall) (domain.PanelCall, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.PanelCall{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if pc.ID == "" {
		pc.ID = newIDCtx(ctx, "pcall")
	}
	if pc.Status == "" {
		pc.Status = domain.PanelCallWaiting
	}
	ts := nowStrCtx(ctx)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO panel_calls(
			id, source_host_id, source_terminal, target_host_id, target_terminal,
			prompt, auto_reply, result_file, sent_turn, status,
			blocked_message, reply_text, error_message, created_by,
			created_at, updated_at, completed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, pc.ID, pc.SourceHostID, pc.SourceTerminal, pc.TargetHostID, pc.TargetTerminal,
		pc.Prompt, boolToInt(pc.AutoReply), pc.ResultFile, pc.SentTurn, string(pc.Status),
		pc.BlockedMessage, pc.ReplyText, pc.ErrorMessage, pc.CreatedBy,
		ts, ts, nullTimeStr(pc.CompletedAt))
	if err != nil {
		return domain.PanelCall{}, err
	}

	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type: "panel_call.created",
		PayloadJSON: mustJSON(map[string]any{
			"call_id":         pc.ID,
			"source_host_id":  pc.SourceHostID,
			"source_terminal": pc.SourceTerminal,
			"target_host_id":  pc.TargetHostID,
			"target_terminal": pc.TargetTerminal,
			"auto_reply":      pc.AutoReply,
			"status":          pc.Status,
		}),
	}); err != nil {
		return domain.PanelCall{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.PanelCall{}, err
	}
	pc.CreatedAt = parseTime(ts)
	pc.UpdatedAt = pc.CreatedAt
	return pc, nil
}

// GetPanelCall loads one PanelCall by ID.
func (s *Store) GetPanelCall(ctx context.Context, callID string) (domain.PanelCall, error) {
	return scanPanelCall(s.db.QueryRowContext(ctx, panelCallSelectBase+` WHERE id = ?`, callID))
}

// ListPanelCalls returns recent panel calls, optionally filtered by status.
func (s *Store) ListPanelCalls(ctx context.Context, limit int, statuses ...domain.PanelCallStatus) ([]domain.PanelCall, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := panelCallSelectBase
	var args []any
	if len(statuses) > 0 {
		q += ` WHERE status IN (`
		for i, st := range statuses {
			if i > 0 {
				q += `,`
			}
			q += `?`
			args = append(args, string(st))
		}
		q += `)`
	}
	q += ` ORDER BY created_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.PanelCall
	for rows.Next() {
		pc, err := scanPanelCall(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, pc)
	}
	return out, rows.Err()
}

// UpdatePanelCallState transitions a PanelCall status and records reply/blocked/error details.
func (s *Store) UpdatePanelCallState(ctx context.Context, callID string, status domain.PanelCallStatus, blockedMsg, replyText, errMsg string) (domain.PanelCall, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.PanelCall{}, err
	}
	defer func() { _ = tx.Rollback() }()

	pc, err := scanPanelCall(tx.QueryRowContext(ctx, panelCallSelectBase+` WHERE id = ?`, callID))
	if err != nil {
		return domain.PanelCall{}, err
	}

	ts := nowStrCtx(ctx)
	var completed any = nullTimeStr(pc.CompletedAt)
	if status == domain.PanelCallReplied || status == domain.PanelCallFailed || status == domain.PanelCallCanceled {
		completed = ts
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE panel_calls
		SET status = ?, blocked_message = ?, reply_text = ?, error_message = ?, updated_at = ?, completed_at = ?
		WHERE id = ?
	`, string(status), blockedMsg, replyText, errMsg, ts, completed, callID); err != nil {
		return domain.PanelCall{}, err
	}

	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type: "panel_call.updated",
		PayloadJSON: mustJSON(map[string]any{
			"call_id":         callID,
			"status":          status,
			"target_host_id":  pc.TargetHostID,
			"target_terminal": pc.TargetTerminal,
			"blocked_message": blockedMsg,
			"error_message":   errMsg,
		}),
	}); err != nil {
		return domain.PanelCall{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.PanelCall{}, err
	}
	return s.GetPanelCall(ctx, callID)
}

// DeletePanelCall removes a PanelCall row permanently and emits a panel_call.deleted event.
func (s *Store) DeletePanelCall(ctx context.Context, callID string) (domain.PanelCall, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.PanelCall{}, err
	}
	defer func() { _ = tx.Rollback() }()

	pc, err := scanPanelCall(tx.QueryRowContext(ctx, panelCallSelectBase+` WHERE id = ?`, callID))
	if err != nil {
		return domain.PanelCall{}, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM panel_calls WHERE id = ?`, callID); err != nil {
		return domain.PanelCall{}, err
	}
	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type: "panel_call.deleted",
		PayloadJSON: mustJSON(map[string]any{
			"call_id":         pc.ID,
			"source_host_id":  pc.SourceHostID,
			"source_terminal": pc.SourceTerminal,
			"target_host_id":  pc.TargetHostID,
			"target_terminal": pc.TargetTerminal,
			"status":          pc.Status,
		}),
	}); err != nil {
		return domain.PanelCall{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.PanelCall{}, err
	}
	return pc, nil
}
