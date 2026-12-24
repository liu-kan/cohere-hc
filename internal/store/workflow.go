package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
)

// CreateGoal creates a new goal under a project.
func (s *Store) CreateGoal(ctx context.Context, g domain.Goal) (domain.Goal, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if g.ID == "" {
		g.ID = newIDCtx(ctx, "goal")
	}
	if g.Status == "" {
		g.Status = "draft"
	}
	ts := nowStrCtx(ctx)
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO goals(id, project_id, title, description, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, g.ID, g.ProjectID, g.Title, g.Description, g.Status, ts, ts)
	if err != nil {
		return domain.Goal{}, err
	}
	g.CreatedAt = parseTime(ts)
	g.UpdatedAt = g.CreatedAt
	return g, nil
}

// CreatePlanRevision validates the DAG, persists the PlanRevision + Tasks + Deps,
// and creates a pending `plan` approval Inbox card atomically.
func (s *Store) CreatePlanRevision(
	ctx context.Context,
	goalID string,
	summary string,
	tasks []domain.Task,
	deps []domain.TaskDep,
) (domain.PlanRevision, domain.Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.PlanRevision{}, domain.Approval{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var projectID string
	if err := tx.QueryRowContext(ctx, `SELECT project_id FROM goals WHERE id = ?`, goalID).Scan(&projectID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return domain.PlanRevision{}, domain.Approval{}, fmt.Errorf("%w: goal %s", ErrNotFound, goalID)
		}
		return domain.PlanRevision{}, domain.Approval{}, err
	}

	proj, err := scanProject(tx.QueryRowContext(ctx, `
		SELECT id, name, description, allowed_hosts_json, allowed_models_json, restricted, policy_version, created_at, updated_at
		FROM projects WHERE id = ?
	`, projectID))
	if err != nil {
		return domain.PlanRevision{}, domain.Approval{}, err
	}

	normTasks, err := domain.ValidateAndNormalizePlan(proj, tasks, deps)
	if err != nil {
		return domain.PlanRevision{}, domain.Approval{}, err
	}

	var maxRev int
	_ = tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision), 0) FROM plan_revisions WHERE goal_id = ?`, goalID).Scan(&maxRev)

	plan := domain.PlanRevision{
		ID:            newIDCtx(ctx, "plan"),
		GoalID:        goalID,
		ProjectID:     projectID,
		Revision:      maxRev + 1,
		Status:        "pending_approval",
		PolicyVersion: proj.PolicyVersion,
		Summary:       summary,
	}
	ts := nowStrCtx(ctx)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO plan_revisions(id, goal_id, project_id, revision, status, policy_version, summary, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, plan.ID, plan.GoalID, plan.ProjectID, plan.Revision, plan.Status, plan.PolicyVersion, plan.Summary, ts); err != nil {
		return domain.PlanRevision{}, domain.Approval{}, err
	}
	plan.CreatedAt = parseTime(ts)

	for i := range normTasks {
		t := &normTasks[i]
		t.PlanRevisionID = plan.ID
		t.ProjectID = projectID
		t.Status = domain.TaskPendingApproval
		t.WaitReason = domain.WaitAwaitingPlanApproval
		if t.Resources.Slots <= 0 {
			t.Resources.Slots = 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO tasks(
				id, plan_revision_id, project_id, title, command_json, workdir_uri,
				inputs_json, outputs_json, required_tools_json, resources_json,
				model_service, allowed_hosts_json, verify_command_json,
				requires_human_review, idempotent_retryable, restricted,
				status, wait_reason, wait_details, dispatch_version, active_epoch,
				active_attempt_id, exception_host_id, exception_approval_id, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', 0, 0, '', '', '', ?, ?)
		`,
			t.ID, t.PlanRevisionID, t.ProjectID, t.Title, mustJSON(t.Command), t.WorkdirURI,
			mustJSON(t.Inputs), mustJSON(t.Outputs), mustJSON(t.RequiredTools), mustJSON(t.Resources),
			t.ModelService, mustJSON(t.AllowedHosts), mustJSON(t.VerifyCommand),
			boolToInt(t.RequiresHumanReview), boolToInt(t.IdempotentRetryable), boolToInt(t.Restricted),
			string(t.Status), string(t.WaitReason), ts, ts,
		); err != nil {
			return domain.PlanRevision{}, domain.Approval{}, err
		}
	}

	for _, d := range deps {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO task_deps(task_id, upstream_task_id) VALUES (?, ?)`, d.TaskID, d.UpstreamTaskID); err != nil {
			return domain.PlanRevision{}, domain.Approval{}, err
		}
	}

	app := domain.Approval{
		ID:             newIDCtx(ctx, "appr"),
		Type:           domain.ApprovalPlan,
		Status:         domain.ApprovalPending,
		ProjectID:      projectID,
		PlanRevisionID: plan.ID,
		DedupKey:       fmt.Sprintf("plan:%s", plan.ID),
		TargetRevision: int64(plan.Revision),
		PolicyVersion:  proj.PolicyVersion,
		PayloadJSON: mustJSON(map[string]any{
			"goal_id":    goalID,
			"plan_id":    plan.ID,
			"revision":   plan.Revision,
			"summary":    summary,
			"task_count": len(normTasks),
			"tasks":      normTasks,
			"deps":       deps,
		}),
		CreatedAt: parseTime(ts),
		UpdatedAt: parseTime(ts),
	}
	if err := insertApprovalTx(ctx, tx, app); err != nil {
		return domain.PlanRevision{}, domain.Approval{}, err
	}

	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "plan.created",
		ProjectID:   projectID,
		ApprovalID:  app.ID,
		PayloadJSON: mustJSON(map[string]any{"plan_id": plan.ID, "goal_id": goalID, "task_count": len(normTasks)}),
	}); err != nil {
		return domain.PlanRevision{}, domain.Approval{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.PlanRevision{}, domain.Approval{}, err
	}
	return plan, app, nil
}

func insertApprovalTx(ctx context.Context, tx *sql.Tx, a domain.Approval) error {
	ts := nowStrCtx(ctx)
	if a.CreatedAt.IsZero() {
		a.CreatedAt = parseTime(ts)
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO approvals(
			id, type, status, project_id, plan_revision_id, task_id, attempt_id, transfer_id,
			dedup_key, target_revision, target_sha256, policy_version, payload_json,
			decision_json, decided_by, expires_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		a.ID, string(a.Type), string(a.Status), a.ProjectID, a.PlanRevisionID, a.TaskID, a.AttemptID, a.TransferID,
		a.DedupKey, a.TargetRevision, a.TargetSHA256, a.PolicyVersion, a.PayloadJSON,
		a.DecisionJSON, a.DecidedBy, nullTimeStr(a.ExpiresAt),
		a.CreatedAt.UTC().Format(time.RFC3339Nano), ts,
	)
	return err
}

// ApprovePlanRevisionTx approves a pending PlanRevision idempotently via commandID.
// Root tasks enter `queued`; tasks with upstream dependencies enter `waiting_deps`.
func (s *Store) ApprovePlanRevisionTx(ctx context.Context, commandID, approvalID, decidedBy string) (IdempotentResult, error) {
	return s.WithIdempotentTx(ctx, commandID, "approve_plan", domain.RoleHuman, func(tx *sql.Tx) (int, any, error) {
		app, err := getApprovalTx(ctx, tx, approvalID)
		if err != nil {
			return 404, nil, err
		}
		if app.Type != domain.ApprovalPlan || app.Status != domain.ApprovalPending {
			return 409, nil, fmt.Errorf("%w: approval %s status=%s", ErrApprovalInvalid, approvalID, app.Status)
		}
		var projPolicy int64
		if err := tx.QueryRowContext(ctx, `SELECT policy_version FROM projects WHERE id = ?`, app.ProjectID).Scan(&projPolicy); err != nil {
			return 500, nil, err
		}
		if projPolicy != app.PolicyVersion {
			return 409, nil, fmt.Errorf("%w: project policy version changed", ErrApprovalInvalid)
		}

		ts := nowStrCtx(ctx)
		if _, err := tx.ExecContext(ctx, `
			UPDATE approvals SET status = 'approved', decided_by = ?, decision_json = '{"approved":true}', updated_at = ?
			WHERE id = ? AND status = 'pending'
		`, decidedBy, ts, approvalID); err != nil {
			return 500, nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE plan_revisions SET status = 'approved' WHERE id = ?`, app.PlanRevisionID); err != nil {
			return 500, nil, err
		}

		// Tasks with no dependencies -> queued; tasks with dependencies -> waiting_deps.
		rows, err := tx.QueryContext(ctx, `SELECT id FROM tasks WHERE plan_revision_id = ?`, app.PlanRevisionID)
		if err != nil {
			return 500, nil, err
		}
		var taskIDs []string
		for rows.Next() {
			var tid string
			if err := rows.Scan(&tid); err != nil {
				rows.Close()
				return 500, nil, err
			}
			taskIDs = append(taskIDs, tid)
		}
		rows.Close()

		for _, tid := range taskIDs {
			var depCount int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_deps WHERE task_id = ?`, tid).Scan(&depCount); err != nil {
				return 500, nil, err
			}
			nextStatus := domain.TaskQueued
			waitReason := domain.WaitNone
			if depCount > 0 {
				nextStatus = domain.TaskWaitingDeps
				waitReason = domain.WaitAwaitingDeps
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET status = ?, wait_reason = ?, updated_at = ? WHERE id = ?
			`, string(nextStatus), string(waitReason), ts, tid); err != nil {
				return 500, nil, err
			}
		}

		if _, err := appendEventTx(ctx, tx, domain.Event{
			Type:        "plan.approved",
			ProjectID:   app.ProjectID,
			ApprovalID:  app.ID,
			PayloadJSON: mustJSON(map[string]any{"plan_id": app.PlanRevisionID, "decided_by": decidedBy}),
		}); err != nil {
			return 500, nil, err
		}
		return 200, map[string]any{"approved": true, "plan_revision_id": app.PlanRevisionID, "tasks_activated": len(taskIDs)}, nil
	})
}

// GetTask loads a single task.
func (s *Store) GetTask(ctx context.Context, taskID string) (domain.Task, error) {
	row := s.db.QueryRowContext(ctx, taskSelectBase+` WHERE id = ?`, taskID)
	return scanTask(row)
}

// ListTasks lists tasks optionally filtered by status or projectID.
func (s *Store) ListTasks(ctx context.Context, projectID string, statuses ...domain.TaskStatus) ([]domain.Task, error) {
	query := taskSelectBase
	var args []any
	var conds []string
	if projectID != "" {
		conds = append(conds, "project_id = ?")
		args = append(args, projectID)
	}
	if len(statuses) > 0 {
		placeholders := ""
		for i, st := range statuses {
			if i > 0 {
				placeholders += ","
			}
			placeholders += "?"
			args = append(args, string(st))
		}
		conds = append(conds, fmt.Sprintf("status IN (%s)", placeholders))
	}
	if len(conds) > 0 {
		query += " WHERE "
		for i, c := range conds {
			if i > 0 {
				query += " AND "
			}
			query += c
		}
	}
	query += " ORDER BY created_at ASC, id ASC"

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

const taskSelectBase = `
	SELECT id, plan_revision_id, project_id, title, command_json, workdir_uri,
	       inputs_json, outputs_json, required_tools_json, resources_json,
	       model_service, allowed_hosts_json, verify_command_json,
	       requires_human_review, idempotent_retryable, restricted,
	       status, wait_reason, wait_details, dispatch_version, active_epoch,
	       active_attempt_id, exception_host_id, exception_approval_id, created_at, updated_at
	FROM tasks`

func scanTask(row scannable) (domain.Task, error) {
	var t domain.Task
	var cmdJSON, inJSON, outJSON, toolsJSON, resJSON, hostsJSON, verifyJSON string
	var rev, retry, restr int
	var status, waitReason string
	var created, updated string
	err := row.Scan(
		&t.ID, &t.PlanRevisionID, &t.ProjectID, &t.Title, &cmdJSON, &t.WorkdirURI,
		&inJSON, &outJSON, &toolsJSON, &resJSON,
		&t.ModelService, &hostsJSON, &verifyJSON,
		&rev, &retry, &restr,
		&status, &waitReason, &t.WaitDetails, &t.DispatchVersion, &t.ActiveEpoch,
		&t.ActiveAttemptID, &t.ExceptionHostID, &t.ExceptionApprovalID, &created, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	if err != nil {
		return t, err
	}
	_ = json.Unmarshal([]byte(cmdJSON), &t.Command)
	_ = json.Unmarshal([]byte(inJSON), &t.Inputs)
	_ = json.Unmarshal([]byte(outJSON), &t.Outputs)
	_ = json.Unmarshal([]byte(toolsJSON), &t.RequiredTools)
	_ = json.Unmarshal([]byte(resJSON), &t.Resources)
	_ = json.Unmarshal([]byte(hostsJSON), &t.AllowedHosts)
	_ = json.Unmarshal([]byte(verifyJSON), &t.VerifyCommand)
	t.RequiresHumanReview = rev != 0
	t.IdempotentRetryable = retry != 0
	t.Restricted = restr != 0
	t.Status = domain.TaskStatus(status)
	t.WaitReason = domain.WaitReason(waitReason)
	t.CreatedAt = parseTime(created)
	t.UpdatedAt = parseTime(updated)
	return t, nil
}

// ListUpstreamTaskIDs returns all upstream dependency IDs of a task.
func (s *Store) ListUpstreamTaskIDs(ctx context.Context, taskID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT upstream_task_id FROM task_deps WHERE task_id = ?`, taskID)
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

// MarkTaskBlocked updates a queued/waiting_busy task's exact blockage reason without creating a busy card.
func (s *Store) MarkTaskBlocked(ctx context.Context, taskID string, reason domain.WaitReason, details string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := nowStrCtx(ctx)
	_, err := s.db.ExecContext(ctx, `
		UPDATE tasks SET wait_reason = ?, wait_details = ?, updated_at = ?
		WHERE id = ? AND status IN ('queued', 'waiting_busy')
	`, string(reason), details, ts, taskID)
	return err
}

// MarkTaskWaitingBusyTx transitions a queued task to waiting_busy and ensures AT MOST ONE
// active `busy_exception` approval card exists for (task_id, plan_revision_id).
func (s *Store) MarkTaskWaitingBusyTx(ctx context.Context, taskID string, policyVersion int64, payload map[string]any) (domain.Approval, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Approval{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	t, err := scanTask(tx.QueryRowContext(ctx, taskSelectBase+` WHERE id = ?`, taskID))
	if err != nil {
		return domain.Approval{}, false, err
	}
	if t.Status != domain.TaskQueued && t.Status != domain.TaskWaitingBusy {
		return domain.Approval{}, false, ErrConflict
	}

	ts := nowStrCtx(ctx)
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks SET status = 'waiting_busy', wait_reason = 'busy_all_eligible', wait_details = ?, updated_at = ?
		WHERE id = ? AND status IN ('queued', 'waiting_busy')
	`, mustJSON(payload), ts, taskID); err != nil {
		return domain.Approval{}, false, err
	}

	dedupKey := fmt.Sprintf("busy_exception:%s:%s", t.ID, t.PlanRevisionID)
	var existingID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM approvals WHERE dedup_key = ? AND status = 'pending'`, dedupKey).Scan(&existingID)
	if err == nil {
		// Update payload in place without creating a duplicate card.
		if _, err := tx.ExecContext(ctx, `UPDATE approvals SET payload_json = ?, updated_at = ? WHERE id = ?`, mustJSON(payload), ts, existingID); err != nil {
			return domain.Approval{}, false, err
		}
		app, err := getApprovalTx(ctx, tx, existingID)
		if err != nil {
			return domain.Approval{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return domain.Approval{}, false, err
		}
		return app, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return domain.Approval{}, false, err
	}

	app := domain.Approval{
		ID:             newIDCtx(ctx, "appr"),
		Type:           domain.ApprovalBusyException,
		Status:         domain.ApprovalPending,
		ProjectID:      t.ProjectID,
		PlanRevisionID: t.PlanRevisionID,
		TaskID:         t.ID,
		DedupKey:       dedupKey,
		TargetRevision: t.DispatchVersion,
		PolicyVersion:  policyVersion,
		PayloadJSON:    mustJSON(payload),
		CreatedAt:      parseTime(ts),
		UpdatedAt:      parseTime(ts),
	}
	if err := insertApprovalTx(ctx, tx, app); err != nil {
		return domain.Approval{}, false, err
	}
	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "approval.busy_exception_created",
		ProjectID:   t.ProjectID,
		TaskID:      t.ID,
		ApprovalID:  app.ID,
		PayloadJSON: app.PayloadJSON,
	}); err != nil {
		return domain.Approval{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Approval{}, false, err
	}
	return app, true, nil
}

// ClaimTaskForDispatchTx atomically claims a queued/waiting_busy task via CAS on dispatch_version,
// reserves resources on hostID, supersedes any active busy_exception card, and creates a new Attempt.
func (s *Store) ClaimTaskForDispatchTx(
	ctx context.Context,
	taskID string,
	expectedDispatchVersion int64,
	hostID string,
	isException bool,
	exceptionApprovalID string,
) (domain.Attempt, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Attempt{}, err
	}
	defer func() { _ = tx.Rollback() }()

	attempt, err := claimTaskInTx(ctx, tx, taskID, expectedDispatchVersion, hostID, isException, exceptionApprovalID)
	if err != nil {
		return domain.Attempt{}, err
	}
	if err := tx.Commit(); err != nil {
		return domain.Attempt{}, err
	}
	return attempt, nil
}

func claimTaskInTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID string,
	expectedDispatchVersion int64,
	hostID string,
	isException bool,
	exceptionApprovalID string,
) (domain.Attempt, error) {
	t, err := scanTask(tx.QueryRowContext(ctx, taskSelectBase+` WHERE id = ?`, taskID))
	if err != nil {
		return domain.Attempt{}, err
	}
	allowedFrom := t.Status == domain.TaskQueued || t.Status == domain.TaskWaitingBusy || t.Status == domain.TaskTransferring
	if !allowedFrom || t.DispatchVersion != expectedDispatchVersion {
		return domain.Attempt{}, fmt.Errorf("%w: task %s status=%s dispatch_version=%d want=%d", ErrConflict, taskID, t.Status, t.DispatchVersion, expectedDispatchVersion)
	}

	h, err := scanHost(tx.QueryRowContext(ctx, hostSelectBase+` WHERE id = ?`, hostID))
	if err != nil {
		return domain.Attempt{}, err
	}
	if !h.Online {
		return domain.Attempt{}, fmt.Errorf("%w: host %s is offline", ErrConflict, hostID)
	}
	free := h.FreeResources()
	need := t.Resources
	if need.Slots <= 0 {
		need.Slots = 1
	}
	if free.Slots < need.Slots || free.CPU < need.CPU || free.GPU < need.GPU || free.MemoryMB < need.MemoryMB {
		return domain.Attempt{}, fmt.Errorf("%w: insufficient resources on host %s", ErrConflict, hostID)
	}

	// Reserve host resources.
	h.UsedResources.Slots += need.Slots
	h.UsedResources.CPU += need.CPU
	h.UsedResources.GPU += need.GPU
	h.UsedResources.MemoryMB += need.MemoryMB
	ts := nowStrCtx(ctx)
	if _, err := tx.ExecContext(ctx, `UPDATE hosts SET used_resources_json = ?, updated_at = ? WHERE id = ?`, mustJSON(h.UsedResources), ts, hostID); err != nil {
		return domain.Attempt{}, err
	}

	newEpoch := t.ActiveEpoch + 1
	attempt := domain.Attempt{
		ID:             newIDCtx(ctx, "att"),
		TaskID:         t.ID,
		PlanRevisionID: t.PlanRevisionID,
		ProjectID:      t.ProjectID,
		HostID:         hostID,
		Epoch:          newEpoch,
		LeaderTerm:     termFromCtx(ctx),
		Status:         domain.AttemptStarting,
		IsException:    isException,
		StartedAt:      parseTime(ts),
		UpdatedAt:      parseTime(ts),
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET status = 'running', wait_reason = '', wait_details = '',
		    dispatch_version = dispatch_version + 1,
		    active_epoch = ?, active_attempt_id = ?,
		    exception_host_id = ?, exception_approval_id = ?, updated_at = ?
		WHERE id = ? AND dispatch_version = ? AND status IN ('queued', 'waiting_busy', 'transferring')
	`, newEpoch, attempt.ID,
		func() string {
			if isException {
				return hostID
			}
			return ""
		}(),
		exceptionApprovalID, ts, t.ID, expectedDispatchVersion)
	if err != nil {
		return domain.Attempt{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return domain.Attempt{}, ErrConflict
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO attempts(
			id, task_id, plan_revision_id, project_id, host_id, epoch, leader_term, status,
			publish_revoked, is_exception, terminal_address, staging_dir,
			cancel_confirmed, error_message, osc_state, osc_kind, osc_message,
			started_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, '', '', 0, '', '', '', '', ?, ?)
	`, attempt.ID, attempt.TaskID, attempt.PlanRevisionID, attempt.ProjectID, attempt.HostID, attempt.Epoch, attempt.LeaderTerm, string(attempt.Status), boolToInt(attempt.IsException), ts, ts); err != nil {
		return domain.Attempt{}, err
	}

	// Automatically supersede any pending busy_exception card for this task!
	if _, err := tx.ExecContext(ctx, `
		UPDATE approvals SET status = 'superseded', updated_at = ?
		WHERE task_id = ? AND type = 'busy_exception' AND status = 'pending' AND id != ?
	`, ts, t.ID, exceptionApprovalID); err != nil {
		return domain.Attempt{}, err
	}

	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "attempt.claimed",
		ProjectID:   t.ProjectID,
		TaskID:      t.ID,
		AttemptID:   attempt.ID,
		PayloadJSON: mustJSON(map[string]any{"host_id": hostID, "epoch": newEpoch, "is_exception": isException}),
	}); err != nil {
		return domain.Attempt{}, err
	}

	return attempt, nil
}

// ApproveBusyExceptionTx competes atomically via tasks.dispatch_version CAS against normal queue recovery.
// If requiresTransfer is true, the task transitions to `waiting_transfer_approval` with ZERO file copy and ZERO launch.
// If requiresTransfer is false (same verified StorageDomain), it atomically claims and dispatches on targetHostID.
func (s *Store) ApproveBusyExceptionTx(
	ctx context.Context,
	commandID string,
	approvalID string,
	targetHostID string,
	requiresTransfer bool,
	decidedBy string,
) (IdempotentResult, error) {
	return s.WithIdempotentTx(ctx, commandID, "approve_busy_exception", domain.RoleHuman, func(tx *sql.Tx) (int, any, error) {
		app, err := getApprovalTx(ctx, tx, approvalID)
		if err != nil {
			return 404, nil, err
		}
		if app.Type != domain.ApprovalBusyException || app.Status != domain.ApprovalPending {
			return 409, nil, fmt.Errorf("%w: approval %s is %s", ErrApprovalInvalid, approvalID, app.Status)
		}

		t, err := scanTask(tx.QueryRowContext(ctx, taskSelectBase+` WHERE id = ?`, app.TaskID))
		if err != nil {
			return 404, nil, err
		}
		if t.Status != domain.TaskQueued && t.Status != domain.TaskWaitingBusy {
			return 409, nil, fmt.Errorf("%w: task already moved to %s", ErrConflict, t.Status)
		}
		if t.DispatchVersion != app.TargetRevision {
			return 409, nil, fmt.Errorf("%w: task dispatch_version changed (%d != %d)", ErrConflict, t.DispatchVersion, app.TargetRevision)
		}

		// Verify project policy version has not changed.
		var projPolicy int64
		if err := tx.QueryRowContext(ctx, `SELECT policy_version FROM projects WHERE id = ?`, app.ProjectID).Scan(&projPolicy); err != nil {
			return 500, nil, err
		}
		if projPolicy != app.PolicyVersion {
			return 409, nil, fmt.Errorf("%w: project policy version changed", ErrApprovalInvalid)
		}

		ts := nowStrCtx(ctx)
		if _, err := tx.ExecContext(ctx, `
			UPDATE approvals SET status = 'approved', decided_by = ?, decision_json = ?, updated_at = ?
			WHERE id = ? AND status = 'pending'
		`, decidedBy, mustJSON(map[string]any{"target_host_id": targetHostID, "requires_transfer": requiresTransfer}), ts, approvalID); err != nil {
			return 500, nil, err
		}

		if requiresTransfer {
			// Choosing an exception node != approving file transfer!
			// Transition to waiting_transfer_approval and increment dispatch_version so normal queue cannot race.
			res, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET status = 'waiting_transfer_approval', wait_reason = 'awaiting_transfer_approval',
				    dispatch_version = dispatch_version + 1,
				    exception_host_id = ?, exception_approval_id = ?, updated_at = ?
				WHERE id = ? AND dispatch_version = ? AND status IN ('queued', 'waiting_busy')
			`, targetHostID, approvalID, ts, t.ID, t.DispatchVersion)
			if err != nil {
				return 500, nil, err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return 409, nil, ErrConflict
			}
			if _, err := appendEventTx(ctx, tx, domain.Event{
				Type:        "task.exception_awaiting_transfer",
				ProjectID:   t.ProjectID,
				TaskID:      t.ID,
				ApprovalID:  approvalID,
				PayloadJSON: mustJSON(map[string]any{"target_host_id": targetHostID}),
			}); err != nil {
				return 500, nil, err
			}
			return 200, map[string]any{
				"task_id":           t.ID,
				"target_host_id":    targetHostID,
				"status":            domain.TaskWaitingTransferApproval,
				"requires_transfer": true,
			}, nil
		}

		// Same storage domain -> zero-copy direct claim!
		attempt, err := claimTaskInTx(ctx, tx, t.ID, t.DispatchVersion, targetHostID, true, approvalID)
		if err != nil {
			return 409, nil, err
		}
		return 200, map[string]any{
			"task_id":           t.ID,
			"target_host_id":    targetHostID,
			"status":            domain.TaskRunning,
			"requires_transfer": false,
			"attempt":           attempt,
		}, nil
	})
}

// ReleaseAttemptFailureTx releases reserved resources if pre-launch checks fail before running.
func (s *Store) ReleaseAttemptPreLaunchTx(ctx context.Context, attemptID string, reason domain.WaitReason, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	att, err := getAttemptTx(ctx, tx, attemptID)
	if err != nil {
		return err
	}
	t, err := scanTask(tx.QueryRowContext(ctx, taskSelectBase+` WHERE id = ?`, att.TaskID))
	if err != nil {
		return err
	}
	if err := releaseHostResourcesTx(ctx, tx, att.HostID, t.Resources); err != nil {
		return err
	}
	ts := nowStrCtx(ctx)
	if _, err := tx.ExecContext(ctx, `UPDATE attempts SET status = 'failed', error_message = ?, finished_at = ?, updated_at = ? WHERE id = ?`, errMsg, ts, ts, attemptID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks SET status = 'queued', wait_reason = ?, wait_details = ?, active_attempt_id = '', updated_at = ?
		WHERE id = ? AND active_attempt_id = ?
	`, string(reason), errMsg, ts, t.ID, attemptID); err != nil {
		return err
	}
	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "attempt.prelaunch_aborted",
		ProjectID:   t.ProjectID,
		TaskID:      t.ID,
		AttemptID:   attemptID,
		PayloadJSON: mustJSON(map[string]any{"reason": reason, "error": errMsg}),
	}); err != nil {
		return err
	}
	return tx.Commit()
}

func releaseHostResourcesTx(ctx context.Context, tx *sql.Tx, hostID string, need domain.ResourceSpec) error {
	h, err := scanHost(tx.QueryRowContext(ctx, hostSelectBase+` WHERE id = ?`, hostID))
	if err != nil {
		return err
	}
	if need.Slots <= 0 {
		need.Slots = 1
	}
	h.UsedResources.Slots = max(0, h.UsedResources.Slots-need.Slots)
	h.UsedResources.CPU = max(0, h.UsedResources.CPU-need.CPU)
	h.UsedResources.GPU = max(0, h.UsedResources.GPU-need.GPU)
	h.UsedResources.MemoryMB = max(0, h.UsedResources.MemoryMB-need.MemoryMB)
	_, err = tx.ExecContext(ctx, `UPDATE hosts SET used_resources_json = ?, updated_at = ? WHERE id = ?`, mustJSON(h.UsedResources), nowStrCtx(ctx), hostID)
	return err
}

// CreateTransferWithApprovalTx creates a cross-domain transfer manifest and its explicit human approval card.
func (s *Store) CreateTransferWithApprovalTx(ctx context.Context, tr domain.Transfer, items []domain.TransferItem) (domain.Transfer, domain.Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return domain.Transfer{}, domain.Approval{}, err
	}
	defer func() { _ = tx.Rollback() }()

	if tr.ID == "" {
		tr.ID = newIDCtx(ctx, "xfr")
	}
	if tr.Status == "" {
		tr.Status = domain.TransferPendingApproval
	}
	ts := nowStrCtx(ctx)

	appType := domain.ApprovalTransferIn
	if tr.Direction == domain.TransferOut {
		appType = domain.ApprovalTransferOut
	}
	appID := newIDCtx(ctx, "appr")
	tr.ApprovalID = appID

	var totalBytes int64
	for i := range items {
		if items[i].ID == "" {
			items[i].ID = newIDCtx(ctx, "xfri")
		}
		items[i].TransferID = tr.ID
		if items[i].Status == "" {
			items[i].Status = "pending"
		}
		totalBytes += items[i].SizeBytes
	}
	tr.TotalBytes = totalBytes

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO transfers(
			id, direction, status, project_id, plan_revision_id, task_id, attempt_id, approval_id,
			source_host_id, target_host_id, manifest_sha256, policy_version, total_bytes, moved_bytes,
			staging_dir, expires_at, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?)
	`, tr.ID, string(tr.Direction), string(tr.Status), tr.ProjectID, tr.PlanRevisionID, tr.TaskID, tr.AttemptID, tr.ApprovalID,
		tr.SourceHostID, tr.TargetHostID, tr.ManifestSHA256, tr.PolicyVersion, tr.TotalBytes,
		tr.StagingDir, tr.ExpiresAt.UTC().Format(time.RFC3339Nano), ts, ts); err != nil {
		return domain.Transfer{}, domain.Approval{}, err
	}

	for _, it := range items {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO transfer_items(
				id, transfer_id, logical_uri, source_local_path, target_local_path, staging_path,
				expected_sha256, size_bytes, pulled_offset, pushed_offset, status, error_message
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, '')
		`, it.ID, it.TransferID, it.LogicalURI, it.SourceLocalPath, it.TargetLocalPath, it.StagingPath, it.ExpectedSHA256, it.SizeBytes, it.Status); err != nil {
			return domain.Transfer{}, domain.Approval{}, err
		}
	}

	exp := tr.ExpiresAt
	app := domain.Approval{
		ID:             appID,
		Type:           appType,
		Status:         domain.ApprovalPending,
		ProjectID:      tr.ProjectID,
		PlanRevisionID: tr.PlanRevisionID,
		TaskID:         tr.TaskID,
		AttemptID:      tr.AttemptID,
		TransferID:     tr.ID,
		DedupKey:       fmt.Sprintf("transfer:%s:%s:%s", tr.Direction, tr.TaskID, tr.ManifestSHA256),
		TargetSHA256:   tr.ManifestSHA256,
		PolicyVersion:  tr.PolicyVersion,
		ExpiresAt:      &exp,
		PayloadJSON: mustJSON(map[string]any{
			"transfer_id":     tr.ID,
			"direction":       tr.Direction,
			"source_host_id":  tr.SourceHostID,
			"target_host_id":  tr.TargetHostID,
			"staging_dir":     tr.StagingDir,
			"manifest_sha256": tr.ManifestSHA256,
			"total_bytes":     tr.TotalBytes,
			"expires_at":      tr.ExpiresAt.UTC().Format(time.RFC3339),
			"items":           items,
		}),
		CreatedAt: parseTime(ts),
		UpdatedAt: parseTime(ts),
	}
	if err := insertApprovalTx(ctx, tx, app); err != nil {
		return domain.Transfer{}, domain.Approval{}, err
	}
	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "transfer.approval_requested",
		ProjectID:   tr.ProjectID,
		TaskID:      tr.TaskID,
		ApprovalID:  app.ID,
		PayloadJSON: app.PayloadJSON,
	}); err != nil {
		return domain.Transfer{}, domain.Approval{}, err
	}

	if err := tx.Commit(); err != nil {
		return domain.Transfer{}, domain.Approval{}, err
	}
	tr.Items = items
	tr.CreatedAt = parseTime(ts)
	tr.UpdatedAt = tr.CreatedAt
	return tr, app, nil
}

// ApproveTransferTx explicitly authorizes a pending inbound or outbound transfer manifest.
func (s *Store) ApproveTransferTx(ctx context.Context, commandID, approvalID, decidedBy string) (IdempotentResult, error) {
	return s.WithIdempotentTx(ctx, commandID, "approve_transfer", domain.RoleHuman, func(tx *sql.Tx) (int, any, error) {
		app, err := getApprovalTx(ctx, tx, approvalID)
		if err != nil {
			return 404, nil, err
		}
		if (app.Type != domain.ApprovalTransferIn && app.Type != domain.ApprovalTransferOut) || app.Status != domain.ApprovalPending {
			return 409, nil, fmt.Errorf("%w: approval %s status=%s", ErrApprovalInvalid, approvalID, app.Status)
		}
		if app.ExpiresAt != nil && nowTimeCtx(ctx).After(*app.ExpiresAt) {
			_, _ = tx.ExecContext(ctx, `UPDATE approvals SET status = 'expired', updated_at = ? WHERE id = ?`, nowStrCtx(ctx), approvalID)
			_, _ = tx.ExecContext(ctx, `UPDATE transfers SET status = 'expired', updated_at = ? WHERE id = ?`, nowStrCtx(ctx), app.TransferID)
			return 409, nil, fmt.Errorf("%w: transfer approval expired", ErrApprovalInvalid)
		}

		var projPolicy int64
		if err := tx.QueryRowContext(ctx, `SELECT policy_version FROM projects WHERE id = ?`, app.ProjectID).Scan(&projPolicy); err != nil {
			return 500, nil, err
		}
		if projPolicy != app.PolicyVersion {
			return 409, nil, fmt.Errorf("%w: project policy version changed", ErrApprovalInvalid)
		}

		var manifestSHA string
		var trStatus string
		if err := tx.QueryRowContext(ctx, `SELECT manifest_sha256, status FROM transfers WHERE id = ?`, app.TransferID).Scan(&manifestSHA, &trStatus); err != nil {
			return 404, nil, err
		}
		if trStatus != string(domain.TransferPendingApproval) || manifestSHA != app.TargetSHA256 {
			return 409, nil, fmt.Errorf("%w: transfer manifest changed or status=%s", ErrApprovalInvalid, trStatus)
		}

		ts := nowStrCtx(ctx)
		if _, err := tx.ExecContext(ctx, `
			UPDATE approvals SET status = 'approved', decided_by = ?, decision_json = '{"approved":true}', updated_at = ?
			WHERE id = ? AND status = 'pending'
		`, decidedBy, ts, approvalID); err != nil {
			return 500, nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE transfers SET status = 'approved', updated_at = ? WHERE id = ?`, ts, app.TransferID); err != nil {
			return 500, nil, err
		}
		if app.Type == domain.ApprovalTransferIn {
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'transferring', wait_reason = '', updated_at = ? WHERE id = ? AND status = 'waiting_transfer_approval'`, ts, app.TaskID); err != nil {
				return 500, nil, err
			}
		}

		if _, err := appendEventTx(ctx, tx, domain.Event{
			Type:        "transfer.approved",
			ProjectID:   app.ProjectID,
			TaskID:      app.TaskID,
			ApprovalID:  app.ID,
			PayloadJSON: mustJSON(map[string]any{"transfer_id": app.TransferID, "direction": app.Type}),
		}); err != nil {
			return 500, nil, err
		}
		return 200, map[string]any{"approved": true, "transfer_id": app.TransferID}, nil
	})
}

// GetTransfer loads a transfer along with all its items.
func (s *Store) GetTransfer(ctx context.Context, transferID string) (domain.Transfer, error) {
	var tr domain.Transfer
	var dir, status, exp, created, updated string
	err := s.db.QueryRowContext(ctx, `
		SELECT id, direction, status, project_id, plan_revision_id, task_id, attempt_id, approval_id,
		       source_host_id, target_host_id, manifest_sha256, policy_version, total_bytes, moved_bytes,
		       staging_dir, expires_at, created_at, updated_at
		FROM transfers WHERE id = ?
	`, transferID).Scan(
		&tr.ID, &dir, &status, &tr.ProjectID, &tr.PlanRevisionID, &tr.TaskID, &tr.AttemptID, &tr.ApprovalID,
		&tr.SourceHostID, &tr.TargetHostID, &tr.ManifestSHA256, &tr.PolicyVersion, &tr.TotalBytes, &tr.MovedBytes,
		&tr.StagingDir, &exp, &created, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return tr, ErrNotFound
	}
	if err != nil {
		return tr, err
	}
	tr.Direction = domain.TransferDirection(dir)
	tr.Status = domain.TransferStatus(status)
	tr.ExpiresAt = parseTime(exp)
	tr.CreatedAt = parseTime(created)
	tr.UpdatedAt = parseTime(updated)

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, transfer_id, logical_uri, source_local_path, target_local_path, staging_path,
		       expected_sha256, size_bytes, pulled_offset, pushed_offset, status, error_message
		FROM transfer_items WHERE transfer_id = ? ORDER BY id
	`, transferID)
	if err != nil {
		return tr, err
	}
	defer rows.Close()
	for rows.Next() {
		var it domain.TransferItem
		if err := rows.Scan(&it.ID, &it.TransferID, &it.LogicalURI, &it.SourceLocalPath, &it.TargetLocalPath, &it.StagingPath,
			&it.ExpectedSHA256, &it.SizeBytes, &it.PulledOffset, &it.PushedOffset, &it.Status, &it.ErrorMessage); err != nil {
			return tr, err
		}
		tr.Items = append(tr.Items, it)
	}
	return tr, rows.Err()
}

// UpdateTransferProgress records chunk progress and status on a transfer item and its parent transfer.
func (s *Store) UpdateTransferProgress(ctx context.Context, transferID string, trStatus domain.TransferStatus, movedBytes int64, itemID string, pulledOffset, pushedOffset int64, itemStatus, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ts := nowStrCtx(ctx)
	if itemID != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE transfer_items SET pulled_offset = ?, pushed_offset = ?, status = ?, error_message = ? WHERE id = ?
		`, pulledOffset, pushedOffset, itemStatus, errMsg, itemID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE transfers SET status = ?, moved_bytes = ?, updated_at = ? WHERE id = ?
	`, string(trStatus), movedBytes, ts, transferID); err != nil {
		return err
	}
	return tx.Commit()
}

// ListExpiredOrTerminalTransfers returns transfers whose staging directories should be cleaned up.
func (s *Store) ListTransfers(ctx context.Context, statuses ...domain.TransferStatus) ([]domain.Transfer, error) {
	q := `SELECT id FROM transfers`
	var args []any
	if len(statuses) > 0 {
		q += " WHERE status IN ("
		for i, st := range statuses {
			if i > 0 {
				q += ","
			}
			q += "?"
			args = append(args, string(st))
		}
		q += ")"
	}
	q += " ORDER BY created_at ASC"
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	out := make([]domain.Transfer, 0, len(ids))
	for _, id := range ids {
		tr, err := s.GetTransfer(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, tr)
	}
	return out, nil
}

// GetAttempt loads an attempt by ID.
func (s *Store) GetAttempt(ctx context.Context, attemptID string) (domain.Attempt, error) {
	return scanAttempt(s.db.QueryRowContext(ctx, attemptSelectBase+` WHERE id = ?`, attemptID))
}

func getAttemptTx(ctx context.Context, tx *sql.Tx, attemptID string) (domain.Attempt, error) {
	return scanAttempt(tx.QueryRowContext(ctx, attemptSelectBase+` WHERE id = ?`, attemptID))
}

// ListAttempts returns attempts optionally filtered by statuses.
func (s *Store) ListAttempts(ctx context.Context, statuses ...domain.AttemptStatus) ([]domain.Attempt, error) {
	q := attemptSelectBase
	var args []any
	if len(statuses) > 0 {
		q += " WHERE status IN ("
		for i, st := range statuses {
			if i > 0 {
				q += ","
			}
			q += "?"
			args = append(args, string(st))
		}
		q += ")"
	}
	q += " ORDER BY started_at ASC"
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Attempt
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

const attemptSelectBase = `
	SELECT id, task_id, plan_revision_id, project_id, host_id, epoch, leader_term, status,
	       publish_revoked, is_exception, terminal_address, staging_dir, exit_code,
	       cancel_confirmed, error_message, osc_state, osc_kind, osc_message,
	       started_at, finished_at, updated_at
	FROM attempts`

func scanAttempt(row scannable) (domain.Attempt, error) {
	var a domain.Attempt
	var status string
	var pubRevoked, isExc, cancelConf int
	var exitCode sql.NullInt64
	var started, updated string
	var finished sql.NullString
	err := row.Scan(
		&a.ID, &a.TaskID, &a.PlanRevisionID, &a.ProjectID, &a.HostID, &a.Epoch, &a.LeaderTerm, &status,
		&pubRevoked, &isExc, &a.TerminalAddress, &a.StagingDir, &exitCode,
		&cancelConf, &a.ErrorMessage, &a.OSCState, &a.OSCKind, &a.OSCMessage,
		&started, &finished, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	if err != nil {
		return a, err
	}
	a.Status = domain.AttemptStatus(status)
	a.PublishRevoked = pubRevoked != 0
	a.IsException = isExc != 0
	a.CancelConfirmed = cancelConf != 0
	if exitCode.Valid {
		ec := int(exitCode.Int64)
		a.ExitCode = &ec
	}
	a.StartedAt = parseTime(started)
	a.FinishedAt = parseTimePtr(finished)
	a.UpdatedAt = parseTime(updated)
	return a, nil
}

// MarkAttemptRunning records the launched hc terminal address and staging dir on the attempt.
func (s *Store) MarkAttemptRunning(ctx context.Context, attemptID, terminalAddr, stagingDir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	ts := nowStrCtx(ctx)
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts SET status = 'running', terminal_address = ?, staging_dir = ?, updated_at = ?
		WHERE id = ?
	`, terminalAddr, stagingDir, ts, attemptID); err != nil {
		return err
	}
	att, err := getAttemptTx(ctx, tx, attemptID)
	if err != nil {
		return err
	}
	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "attempt.started",
		ProjectID:   att.ProjectID,
		TaskID:      att.TaskID,
		AttemptID:   attemptID,
		PayloadJSON: mustJSON(map[string]any{"terminal_address": terminalAddr, "host_id": att.HostID, "epoch": att.Epoch}),
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// UpdateAttemptOSC applies OSC 7501 status transitions (`blocked` -> waiting_human, `working` -> running).
func (s *Store) UpdateAttemptOSC(ctx context.Context, attemptID, state, kind, msg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	att, err := getAttemptTx(ctx, tx, attemptID)
	if err != nil {
		return err
	}
	if att.Status != domain.AttemptRunning && att.Status != domain.AttemptWaitingHuman && att.Status != domain.AttemptStarting {
		return nil
	}
	ts := nowStrCtx(ctx)
	newAttStatus := att.Status
	newTaskStatus := domain.TaskRunning
	if state == "blocked" {
		newAttStatus = domain.AttemptWaitingHuman
		newTaskStatus = domain.TaskWaitingHuman
	} else if state == "working" || state == "idle" {
		newAttStatus = domain.AttemptRunning
		newTaskStatus = domain.TaskRunning
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts SET status = ?, osc_state = ?, osc_kind = ?, osc_message = ?, updated_at = ?
		WHERE id = ?
	`, string(newAttStatus), state, kind, msg, ts, attemptID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks SET status = ?, updated_at = ?
		WHERE id = ? AND active_attempt_id = ? AND status IN ('running', 'waiting_human')
	`, string(newTaskStatus), ts, att.TaskID, attemptID); err != nil {
		return err
	}
	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "attempt.osc_status",
		ProjectID:   att.ProjectID,
		TaskID:      att.TaskID,
		AttemptID:   attemptID,
		PayloadJSON: mustJSON(map[string]any{"state": state, "kind": kind, "msg": msg}),
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// TransitionAttemptUnknown places a running attempt & task into the Ramulus `unknown` safety lock
// (blocks writes and downstream progression until reconciled or explicitly resolved by a human).
func (s *Store) TransitionAttemptUnknown(ctx context.Context, attemptID, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	att, err := getAttemptTx(ctx, tx, attemptID)
	if err != nil {
		return err
	}
	ts := nowStrCtx(ctx)
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts SET status = 'unknown', error_message = ?, updated_at = ? WHERE id = ?
	`, reason, ts, attemptID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks SET status = 'unknown', wait_reason = 'unknown_locked', wait_details = ?, updated_at = ?
		WHERE id = ? AND active_attempt_id = ?
	`, reason, ts, att.TaskID, attemptID); err != nil {
		return err
	}

	// Create deduplicated unknown_resolve Inbox card.
	dedupKey := fmt.Sprintf("unknown_resolve:%s:%s", att.TaskID, att.ID)
	var existing string
	err = tx.QueryRowContext(ctx, `SELECT id FROM approvals WHERE dedup_key = ? AND status = 'pending'`, dedupKey).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		app := domain.Approval{
			ID:             newIDCtx(ctx, "appr"),
			Type:           domain.ApprovalUnknownResolve,
			Status:         domain.ApprovalPending,
			ProjectID:      att.ProjectID,
			PlanRevisionID: att.PlanRevisionID,
			TaskID:         att.TaskID,
			AttemptID:      att.ID,
			DedupKey:       dedupKey,
			TargetRevision: att.Epoch,
			PayloadJSON: mustJSON(map[string]any{
				"task_id":          att.TaskID,
				"attempt_id":       att.ID,
				"host_id":          att.HostID,
				"terminal_address": att.TerminalAddress,
				"reason":           reason,
			}),
			CreatedAt: parseTime(ts),
			UpdatedAt: parseTime(ts),
		}
		if err := insertApprovalTx(ctx, tx, app); err != nil {
			return err
		}
	}

	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "attempt.unknown_locked",
		ProjectID:   att.ProjectID,
		TaskID:      att.TaskID,
		AttemptID:   attemptID,
		PayloadJSON: mustJSON(map[string]any{"reason": reason}),
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// BeginCancelTaskTx atomically revokes publish rights on the active attempt FIRST before
// sending any interrupt/kill signal to hc.
func (s *Store) BeginCancelTaskTx(ctx context.Context, commandID, taskID, decidedBy string) (IdempotentResult, error) {
	return s.WithIdempotentTx(ctx, commandID, "cancel_task", domain.RoleHuman, func(tx *sql.Tx) (int, any, error) {
		t, err := scanTask(tx.QueryRowContext(ctx, taskSelectBase+` WHERE id = ?`, taskID))
		if err != nil {
			return 404, nil, err
		}
		if t.Status == domain.TaskDone || t.Status == domain.TaskCanceled {
			return 409, nil, fmt.Errorf("%w: task already %s", ErrConflict, t.Status)
		}

		ts := nowStrCtx(ctx)
		nextTaskStatus := domain.TaskCanceled
		var targetAttempt *domain.Attempt

		if t.ActiveAttemptID != "" && (t.Status == domain.TaskRunning || t.Status == domain.TaskWaitingHuman || t.Status == domain.TaskUnknown) {
			nextTaskStatus = domain.TaskCanceling
			if _, err := tx.ExecContext(ctx, `
				UPDATE attempts SET publish_revoked = 1, status = 'canceling', updated_at = ?
				WHERE id = ?
			`, ts, t.ActiveAttemptID); err != nil {
				return 500, nil, err
			}
			att, err := getAttemptTx(ctx, tx, t.ActiveAttemptID)
			if err == nil {
				targetAttempt = &att
			}
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET status = ?, wait_reason = '', dispatch_version = dispatch_version + 1, updated_at = ?
			WHERE id = ?
		`, string(nextTaskStatus), ts, taskID); err != nil {
			return 500, nil, err
		}
		// Invalidate pending approvals & transfers for this task.
		if _, err := tx.ExecContext(ctx, `UPDATE approvals SET status = 'invalidated', updated_at = ? WHERE task_id = ? AND status = 'pending'`, ts, taskID); err != nil {
			return 500, nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE transfers SET status = 'canceled', updated_at = ? WHERE task_id = ? AND status IN ('pending_approval', 'approved', 'transferring')`, ts, taskID); err != nil {
			return 500, nil, err
		}

		if _, err := appendEventTx(ctx, tx, domain.Event{
			Type:        "task.cancel_requested",
			ProjectID:   t.ProjectID,
			TaskID:      taskID,
			AttemptID:   t.ActiveAttemptID,
			PayloadJSON: mustJSON(map[string]any{"status": nextTaskStatus, "decided_by": decidedBy}),
		}); err != nil {
			return 500, nil, err
		}

		resp := map[string]any{
			"task_id":          taskID,
			"status":           nextTaskStatus,
			"publish_revoked":  true,
			"cancel_confirmed": nextTaskStatus == domain.TaskCanceled,
		}
		if targetAttempt != nil {
			resp["attempt_id"] = targetAttempt.ID
			resp["host_id"] = targetAttempt.HostID
			resp["terminal_address"] = targetAttempt.TerminalAddress
		}
		return 200, resp, nil
	})
}

// ConfirmCancelAttemptTx marks an attempt's termination confirmed and releases host capacity.
func (s *Store) ConfirmCancelAttemptTx(ctx context.Context, attemptID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	att, err := getAttemptTx(ctx, tx, attemptID)
	if err != nil {
		return err
	}
	t, err := scanTask(tx.QueryRowContext(ctx, taskSelectBase+` WHERE id = ?`, att.TaskID))
	if err != nil {
		return err
	}
	if !att.CancelConfirmed {
		if err := releaseHostResourcesTx(ctx, tx, att.HostID, t.Resources); err != nil {
			return err
		}
	}
	ts := nowStrCtx(ctx)
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts SET status = 'canceled', cancel_confirmed = 1, publish_revoked = 1, finished_at = COALESCE(finished_at, ?), updated_at = ?
		WHERE id = ?
	`, ts, ts, attemptID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks SET status = 'canceled', updated_at = ? WHERE id = ? AND status = 'canceling'
	`, ts, att.TaskID); err != nil {
		return err
	}
	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "attempt.cancel_confirmed",
		ProjectID:   att.ProjectID,
		TaskID:      att.TaskID,
		AttemptID:   attemptID,
		PayloadJSON: `{"cancel_confirmed":true}`,
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// PublishArtifactsTx validates epoch monotonicity and publish_revoked flag, commits immutable
// ArtifactVersions, releases host capacity, and advances the task (waiting_output_transfer / awaiting_review / done).
// When advancing to `done`, it unlocks downstream `waiting_deps` tasks whose dependencies are all done.
func (s *Store) PublishArtifactsTx(
	ctx context.Context,
	attemptID string,
	exitCode int,
	artifacts []domain.ArtifactVersion,
	needsOutputTransfer bool,
) (domain.TaskStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	att, err := getAttemptTx(ctx, tx, attemptID)
	if err != nil {
		return "", err
	}
	t, err := scanTask(tx.QueryRowContext(ctx, taskSelectBase+` WHERE id = ?`, att.TaskID))
	if err != nil {
		return "", err
	}

	// Stale epoch guard: NEVER publish or unlock downstream from an outdated epoch.
	if att.Epoch < t.ActiveEpoch {
		_, _ = appendEventTx(ctx, tx, domain.Event{
			Type:        "attempt.stale_epoch_rejected",
			ProjectID:   att.ProjectID,
			TaskID:      att.TaskID,
			AttemptID:   attemptID,
			PayloadJSON: mustJSON(map[string]any{"attempt_epoch": att.Epoch, "active_epoch": t.ActiveEpoch}),
		})
		_ = tx.Commit()
		return "", fmt.Errorf("%w: attempt epoch %d < active epoch %d", ErrStaleEpoch, att.Epoch, t.ActiveEpoch)
	}

	// Revoked publish right guard (cancel won first).
	if att.PublishRevoked {
		_, _ = appendEventTx(ctx, tx, domain.Event{
			Type:        "attempt.publish_revoked_rejected",
			ProjectID:   att.ProjectID,
			TaskID:      att.TaskID,
			AttemptID:   attemptID,
			PayloadJSON: `{"reason":"publish_revoked"}`,
		})
		_ = tx.Commit()
		return "", ErrPublishRevoked
	}

	ts := nowStrCtx(ctx)
	if err := releaseHostResourcesTx(ctx, tx, att.HostID, t.Resources); err != nil {
		return "", err
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts SET status = 'succeeded', exit_code = ?, finished_at = ?, updated_at = ? WHERE id = ?
	`, exitCode, ts, ts, attemptID); err != nil {
		return "", err
	}

	nextStatus := domain.TaskDone
	effective := true
	if needsOutputTransfer {
		nextStatus = domain.TaskWaitingOutputTransfer
		effective = false
	} else if t.RequiresHumanReview {
		nextStatus = domain.TaskAwaitingReview
		effective = false
	}

	for i := range artifacts {
		av := artifacts[i]
		if av.ID == "" {
			av.ID = newIDCtx(ctx, "art")
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO artifact_versions(
				id, task_id, attempt_id, epoch, logical_uri, host_id, local_path,
				sha256, size_bytes, is_effective, reviewed_by, summary, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?)
		`, av.ID, t.ID, att.ID, att.Epoch, av.LogicalURI, av.HostID, av.LocalPath,
			av.SHA256, av.SizeBytes, boolToInt(effective), av.Summary, ts); err != nil {
			return "", err
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks SET status = ?, wait_reason = '', updated_at = ? WHERE id = ?
	`, string(nextStatus), ts, t.ID); err != nil {
		return "", err
	}

	if nextStatus == domain.TaskAwaitingReview {
		app := domain.Approval{
			ID:             newIDCtx(ctx, "appr"),
			Type:           domain.ApprovalArtifactReview,
			Status:         domain.ApprovalPending,
			ProjectID:      t.ProjectID,
			PlanRevisionID: t.PlanRevisionID,
			TaskID:         t.ID,
			AttemptID:      att.ID,
			DedupKey:       fmt.Sprintf("artifact_review:%s:%s", t.ID, att.ID),
			TargetRevision: att.Epoch,
			PayloadJSON:    mustJSON(map[string]any{"task_id": t.ID, "attempt_id": att.ID, "artifacts": artifacts}),
			CreatedAt:      parseTime(ts),
			UpdatedAt:      parseTime(ts),
		}
		if err := insertApprovalTx(ctx, tx, app); err != nil {
			return "", err
		}
	}

	if nextStatus == domain.TaskDone {
		if err := unlockDownstreamTasksTx(ctx, tx, t.ID); err != nil {
			return "", err
		}
	}

	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "attempt.verified",
		ProjectID:   t.ProjectID,
		TaskID:      t.ID,
		AttemptID:   att.ID,
		PayloadJSON: mustJSON(map[string]any{"next_status": nextStatus, "artifact_count": len(artifacts)}),
	}); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return nextStatus, nil
}

// MarkAttemptFailedTx records verification or execution failure and releases host capacity.
func (s *Store) MarkAttemptFailedTx(ctx context.Context, attemptID string, exitCode *int, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	att, err := getAttemptTx(ctx, tx, attemptID)
	if err != nil {
		return err
	}
	t, err := scanTask(tx.QueryRowContext(ctx, taskSelectBase+` WHERE id = ?`, att.TaskID))
	if err != nil {
		return err
	}
	if att.Epoch < t.ActiveEpoch {
		return fmt.Errorf("%w: stale epoch %d < %d", ErrStaleEpoch, att.Epoch, t.ActiveEpoch)
	}
	if err := releaseHostResourcesTx(ctx, tx, att.HostID, t.Resources); err != nil {
		return err
	}
	ts := nowStrCtx(ctx)
	var ec any
	if exitCode != nil {
		ec = *exitCode
	}
	if _, err := tx.ExecContext(ctx, `UPDATE attempts SET status = 'failed', exit_code = ?, error_message = ?, finished_at = ?, updated_at = ? WHERE id = ?`, ec, errMsg, ts, ts, attemptID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'failed', wait_reason = '', wait_details = ?, updated_at = ? WHERE id = ? AND active_attempt_id = ?`, errMsg, ts, t.ID, attemptID); err != nil {
		return err
	}
	if _, err := appendEventTx(ctx, tx, domain.Event{
		Type:        "attempt.failed",
		ProjectID:   t.ProjectID,
		TaskID:      t.ID,
		AttemptID:   attemptID,
		PayloadJSON: mustJSON(map[string]any{"error": errMsg}),
	}); err != nil {
		return err
	}
	return tx.Commit()
}

// CompleteOutputTransferTx advances a task from waiting_output_transfer to awaiting_review or done.
func (s *Store) CompleteOutputTransferTx(ctx context.Context, taskID, attemptID string, updatedArtifacts []domain.ArtifactVersion) (domain.TaskStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	t, err := scanTask(tx.QueryRowContext(ctx, taskSelectBase+` WHERE id = ?`, taskID))
	if err != nil {
		return "", err
	}
	if t.Status != domain.TaskWaitingOutputTransfer {
		return "", fmt.Errorf("%w: task status=%s", ErrConflict, t.Status)
	}
	ts := nowStrCtx(ctx)
	nextStatus := domain.TaskDone
	effective := true
	if t.RequiresHumanReview {
		nextStatus = domain.TaskAwaitingReview
		effective = false
	}
	for _, av := range updatedArtifacts {
		if _, err := tx.ExecContext(ctx, `
			UPDATE artifact_versions SET host_id = ?, local_path = ?, is_effective = ?
			WHERE attempt_id = ? AND logical_uri = ?
		`, av.HostID, av.LocalPath, boolToInt(effective), attemptID, av.LogicalURI); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = ?, updated_at = ? WHERE id = ?`, string(nextStatus), ts, taskID); err != nil {
		return "", err
	}
	if nextStatus == domain.TaskAwaitingReview {
		app := domain.Approval{
			ID:             newIDCtx(ctx, "appr"),
			Type:           domain.ApprovalArtifactReview,
			Status:         domain.ApprovalPending,
			ProjectID:      t.ProjectID,
			PlanRevisionID: t.PlanRevisionID,
			TaskID:         t.ID,
			AttemptID:      attemptID,
			DedupKey:       fmt.Sprintf("artifact_review:%s:%s", t.ID, attemptID),
			TargetRevision: t.ActiveEpoch,
			PayloadJSON:    mustJSON(map[string]any{"task_id": t.ID, "attempt_id": attemptID, "artifacts": updatedArtifacts}),
			CreatedAt:      parseTime(ts),
			UpdatedAt:      parseTime(ts),
		}
		if err := insertApprovalTx(ctx, tx, app); err != nil {
			return "", err
		}
	} else if nextStatus == domain.TaskDone {
		if err := unlockDownstreamTasksTx(ctx, tx, taskID); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return nextStatus, nil
}

// ReviewArtifactTx handles human sign-off or rejection of an awaiting_review task.
func (s *Store) ReviewArtifactTx(ctx context.Context, commandID, approvalID string, approve bool, decidedBy, note string) (IdempotentResult, error) {
	return s.WithIdempotentTx(ctx, commandID, "review_artifact", domain.RoleHuman, func(tx *sql.Tx) (int, any, error) {
		app, err := getApprovalTx(ctx, tx, approvalID)
		if err != nil {
			return 404, nil, err
		}
		if app.Type != domain.ApprovalArtifactReview || app.Status != domain.ApprovalPending {
			return 409, nil, fmt.Errorf("%w: approval status=%s", ErrApprovalInvalid, app.Status)
		}
		ts := nowStrCtx(ctx)
		if approve {
			if _, err := tx.ExecContext(ctx, `UPDATE approvals SET status = 'approved', decided_by = ?, decision_json = ?, updated_at = ? WHERE id = ?`,
				decidedBy, mustJSON(map[string]any{"approved": true, "note": note}), ts, approvalID); err != nil {
				return 500, nil, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE artifact_versions SET is_effective = 1, reviewed_by = ? WHERE attempt_id = ?`, decidedBy, app.AttemptID); err != nil {
				return 500, nil, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'done', updated_at = ? WHERE id = ?`, ts, app.TaskID); err != nil {
				return 500, nil, err
			}
			if err := unlockDownstreamTasksTx(ctx, tx, app.TaskID); err != nil {
				return 500, nil, err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `UPDATE approvals SET status = 'rejected', decided_by = ?, decision_json = ?, updated_at = ? WHERE id = ?`,
				decidedBy, mustJSON(map[string]any{"approved": false, "note": note}), ts, approvalID); err != nil {
				return 500, nil, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET status = 'failed', wait_details = ?, updated_at = ? WHERE id = ?`, note, ts, app.TaskID); err != nil {
				return 500, nil, err
			}
		}
		if _, err := appendEventTx(ctx, tx, domain.Event{
			Type:        "artifact.reviewed",
			ProjectID:   app.ProjectID,
			TaskID:      app.TaskID,
			AttemptID:   app.AttemptID,
			ApprovalID:  app.ID,
			PayloadJSON: mustJSON(map[string]any{"approved": approve, "decided_by": decidedBy}),
		}); err != nil {
			return 500, nil, err
		}
		return 200, map[string]any{"task_id": app.TaskID, "approved": approve}, nil
	})
}

// ResolveUnknownTaskTx lets a human resolve an `unknown`-locked task:
// resolution in {"fail", "retry"} ("verify" goes through runner reconciliation + PublishArtifactsTx).
func (s *Store) ResolveUnknownTaskTx(ctx context.Context, commandID, taskID, resolution, decidedBy, note string) (IdempotentResult, error) {
	return s.WithIdempotentTx(ctx, commandID, "resolve_unknown", domain.RoleHuman, func(tx *sql.Tx) (int, any, error) {
		t, err := scanTask(tx.QueryRowContext(ctx, taskSelectBase+` WHERE id = ?`, taskID))
		if err != nil {
			return 404, nil, err
		}
		if t.Status != domain.TaskUnknown {
			return 409, nil, fmt.Errorf("%w: task is not in unknown state (status=%s)", ErrConflict, t.Status)
		}
		att, err := getAttemptTx(ctx, tx, t.ActiveAttemptID)
		if err != nil {
			return 404, nil, err
		}
		ts := nowStrCtx(ctx)
		switch resolution {
		case "fail":
			if err := releaseHostResourcesTx(ctx, tx, att.HostID, t.Resources); err != nil {
				return 500, nil, err
			}
			_, _ = tx.ExecContext(ctx, `UPDATE attempts SET status = 'failed', publish_revoked = 1, error_message = ?, finished_at = ?, updated_at = ? WHERE id = ?`, note, ts, ts, att.ID)
			_, _ = tx.ExecContext(ctx, `UPDATE tasks SET status = 'failed', wait_reason = '', wait_details = ?, updated_at = ? WHERE id = ?`, note, ts, taskID)
		case "retry":
			if !t.IdempotentRetryable || !att.CancelConfirmed {
				return 409, nil, ErrRetryForbidden
			}
			if err := releaseHostResourcesTx(ctx, tx, att.HostID, t.Resources); err != nil {
				return 500, nil, err
			}
			_, _ = tx.ExecContext(ctx, `UPDATE attempts SET status = 'failed', publish_revoked = 1, finished_at = ?, updated_at = ? WHERE id = ?`, ts, ts, att.ID)
			_, _ = tx.ExecContext(ctx, `UPDATE tasks SET status = 'queued', wait_reason = '', wait_details = '', active_attempt_id = '', dispatch_version = dispatch_version + 1, updated_at = ? WHERE id = ?`, ts, taskID)
		default:
			return 400, nil, fmt.Errorf("unsupported resolution %q", resolution)
		}
		_, _ = tx.ExecContext(ctx, `UPDATE approvals SET status = 'approved', decided_by = ?, decision_json = ?, updated_at = ? WHERE task_id = ? AND type = 'unknown_resolve' AND status = 'pending'`,
			decidedBy, mustJSON(map[string]any{"resolution": resolution, "note": note}), ts, taskID)
		_, _ = appendEventTx(ctx, tx, domain.Event{
			Type:        "task.unknown_resolved",
			ProjectID:   t.ProjectID,
			TaskID:      taskID,
			AttemptID:   att.ID,
			PayloadJSON: mustJSON(map[string]any{"resolution": resolution, "decided_by": decidedBy}),
		})
		return 200, map[string]any{"task_id": taskID, "resolution": resolution}, nil
	})
}

func unlockDownstreamTasksTx(ctx context.Context, tx *sql.Tx, completedTaskID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT task_id FROM task_deps WHERE upstream_task_id = ?`, completedTaskID)
	if err != nil {
		return err
	}
	var downstream []string
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			rows.Close()
			return err
		}
		downstream = append(downstream, tid)
	}
	rows.Close()

	ts := nowStrCtx(ctx)
	for _, tid := range downstream {
		var unfinished int
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM task_deps d
			JOIN tasks u ON u.id = d.upstream_task_id
			WHERE d.task_id = ? AND u.status != 'done'
		`, tid).Scan(&unfinished); err != nil {
			return err
		}
		if unfinished == 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET status = 'queued', wait_reason = '', updated_at = ?
				WHERE id = ? AND status = 'waiting_deps'
			`, ts, tid); err != nil {
				return err
			}
			_, _ = appendEventTx(ctx, tx, domain.Event{
				Type:        "task.unblocked",
				TaskID:      tid,
				PayloadJSON: mustJSON(map[string]any{"unblocked_by": completedTaskID}),
			})
		}
	}
	return nil
}

// RejectApprovalTx rejects any pending approval card idempotently.
func (s *Store) RejectApprovalTx(ctx context.Context, commandID, approvalID, decidedBy, reason string) (IdempotentResult, error) {
	return s.WithIdempotentTx(ctx, commandID, "reject_approval", domain.RoleHuman, func(tx *sql.Tx) (int, any, error) {
		app, err := getApprovalTx(ctx, tx, approvalID)
		if err != nil {
			return 404, nil, err
		}
		if app.Status != domain.ApprovalPending {
			return 409, nil, fmt.Errorf("%w: approval %s is %s", ErrApprovalInvalid, approvalID, app.Status)
		}
		ts := nowStrCtx(ctx)
		if _, err := tx.ExecContext(ctx, `
			UPDATE approvals SET status = 'rejected', decided_by = ?, decision_json = ?, updated_at = ? WHERE id = ?
		`, decidedBy, mustJSON(map[string]any{"approved": false, "reason": reason}), ts, approvalID); err != nil {
			return 500, nil, err
		}
		switch app.Type {
		case domain.ApprovalPlan:
			_, _ = tx.ExecContext(ctx, `UPDATE plan_revisions SET status = 'rejected' WHERE id = ?`, app.PlanRevisionID)
			_, _ = tx.ExecContext(ctx, `UPDATE tasks SET status = 'canceled', wait_reason = '', updated_at = ? WHERE plan_revision_id = ?`, ts, app.PlanRevisionID)
		case domain.ApprovalTransferIn:
			_, _ = tx.ExecContext(ctx, `UPDATE transfers SET status = 'canceled', updated_at = ? WHERE id = ?`, ts, app.TransferID)
			// Return task to waiting_busy/queued (never auto-launch without approval!).
			_, _ = tx.ExecContext(ctx, `UPDATE tasks SET status = 'queued', wait_reason = '', exception_host_id = '', exception_approval_id = '', updated_at = ? WHERE id = ? AND status = 'waiting_transfer_approval'`, ts, app.TaskID)
		case domain.ApprovalTransferOut:
			_, _ = tx.ExecContext(ctx, `UPDATE transfers SET status = 'canceled', updated_at = ? WHERE id = ?`, ts, app.TransferID)
		}
		_, _ = appendEventTx(ctx, tx, domain.Event{
			Type:        "approval.rejected",
			ProjectID:   app.ProjectID,
			TaskID:      app.TaskID,
			ApprovalID:  app.ID,
			PayloadJSON: mustJSON(map[string]any{"type": app.Type, "reason": reason}),
		})
		return 200, map[string]any{"rejected": true, "approval_id": app.ID}, nil
	})
}

func getApprovalTx(ctx context.Context, tx *sql.Tx, id string) (domain.Approval, error) {
	return scanApproval(tx.QueryRowContext(ctx, approvalSelectBase+` WHERE id = ?`, id))
}

// GetApproval loads one approval card.
func (s *Store) GetApproval(ctx context.Context, id string) (domain.Approval, error) {
	return scanApproval(s.db.QueryRowContext(ctx, approvalSelectBase+` WHERE id = ?`, id))
}

// ListApprovals returns approval cards filtered by status (empty = all).
func (s *Store) ListApprovals(ctx context.Context, status domain.ApprovalStatus) ([]domain.Approval, error) {
	q := approvalSelectBase
	var args []any
	if status != "" {
		q += ` WHERE status = ?`
		args = append(args, string(status))
	}
	q += ` ORDER BY created_at DESC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.Approval
	for rows.Next() {
		a, err := scanApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

const approvalSelectBase = `
	SELECT id, type, status, project_id, plan_revision_id, task_id, attempt_id, transfer_id,
	       dedup_key, target_revision, target_sha256, policy_version, payload_json,
	       decision_json, decided_by, expires_at, created_at, updated_at
	FROM approvals`

func scanApproval(row scannable) (domain.Approval, error) {
	var a domain.Approval
	var typ, status string
	var exp sql.NullString
	var created, updated string
	err := row.Scan(
		&a.ID, &typ, &status, &a.ProjectID, &a.PlanRevisionID, &a.TaskID, &a.AttemptID, &a.TransferID,
		&a.DedupKey, &a.TargetRevision, &a.TargetSHA256, &a.PolicyVersion, &a.PayloadJSON,
		&a.DecisionJSON, &a.DecidedBy, &exp, &created, &updated,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	if err != nil {
		return a, err
	}
	a.Type = domain.ApprovalType(typ)
	a.Status = domain.ApprovalStatus(status)
	a.ExpiresAt = parseTimePtr(exp)
	a.CreatedAt = parseTime(created)
	a.UpdatedAt = parseTime(updated)
	return a, nil
}

// ListArtifacts lists artifact versions, optionally filtered by taskID.
func (s *Store) ListArtifacts(ctx context.Context, taskID string) ([]domain.ArtifactVersion, error) {
	q := `SELECT id, task_id, attempt_id, epoch, logical_uri, host_id, local_path, sha256, size_bytes, is_effective, reviewed_by, summary, created_at FROM artifact_versions`
	var args []any
	if taskID != "" {
		q += ` WHERE task_id = ?`
		args = append(args, taskID)
	}
	q += ` ORDER BY created_at DESC`
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ArtifactVersion
	for rows.Next() {
		var a domain.ArtifactVersion
		var eff int
		var created string
		if err := rows.Scan(&a.ID, &a.TaskID, &a.AttemptID, &a.Epoch, &a.LogicalURI, &a.HostID, &a.LocalPath,
			&a.SHA256, &a.SizeBytes, &eff, &a.ReviewedBy, &a.Summary, &created); err != nil {
			return nil, err
		}
		a.IsEffective = eff != 0
		a.CreatedAt = parseTime(created)
		out = append(out, a)
	}
	return out, rows.Err()
}

// Snapshot is the paginated global pool response served to CLI and Herdr Mod.
type Snapshot struct {
	Seq        int64                    `json:"seq"`
	Timestamp  time.Time                `json:"timestamp"`
	Projects   []domain.Project         `json:"projects"`
	Hosts      []domain.Host            `json:"hosts"`
	Mounts     []domain.HostMount       `json:"mounts"`
	Tasks      []domain.Task            `json:"tasks"`
	TaskTotal  int                      `json:"task_total"`
	Approvals  []domain.Approval        `json:"approvals"`
	Artifacts  []domain.ArtifactVersion `json:"artifacts"`
	Attempts   []domain.Attempt         `json:"attempts"`
	PanelCalls []domain.PanelCall       `json:"panel_calls"`
}

// BuildSnapshot assembles a consistent paginated global snapshot.
func (s *Store) BuildSnapshot(ctx context.Context, projectFilter string, limit, offset int) (Snapshot, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	seq, err := s.LatestEventSeq(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	projects, err := s.ListProjects(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	hosts, err := s.ListHosts(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	mounts, err := s.ListHostMounts(ctx, "")
	if err != nil {
		return Snapshot{}, err
	}
	allTasks, err := s.ListTasks(ctx, projectFilter)
	if err != nil {
		return Snapshot{}, err
	}
	total := len(allTasks)
	var pagedTasks []domain.Task
	if offset < total {
		end := min(offset+limit, total)
		pagedTasks = allTasks[offset:end]
	} else {
		pagedTasks = []domain.Task{}
	}
	approvals, err := s.ListApprovals(ctx, domain.ApprovalPending)
	if err != nil {
		return Snapshot{}, err
	}
	artifacts, err := s.ListArtifacts(ctx, "")
	if err != nil {
		return Snapshot{}, err
	}
	attempts, err := s.ListAttempts(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	panelCalls, err := s.ListPanelCalls(ctx, 100)
	if err != nil {
		return Snapshot{}, err
	}
	if projects == nil {
		projects = []domain.Project{}
	}
	if hosts == nil {
		hosts = []domain.Host{}
	}
	if mounts == nil {
		mounts = []domain.HostMount{}
	}
	if approvals == nil {
		approvals = []domain.Approval{}
	}
	if artifacts == nil {
		artifacts = []domain.ArtifactVersion{}
	}
	if attempts == nil {
		attempts = []domain.Attempt{}
	}
	if panelCalls == nil {
		panelCalls = []domain.PanelCall{}
	}
	return Snapshot{
		Seq:        seq,
		Timestamp:  time.Now().UTC(),
		Projects:   projects,
		Hosts:      hosts,
		Mounts:     mounts,
		Tasks:      pagedTasks,
		TaskTotal:  total,
		Approvals:  approvals,
		Artifacts:  artifacts,
		Attempts:   attempts,
		PanelCalls: panelCalls,
	}, nil
}
