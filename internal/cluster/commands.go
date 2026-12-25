package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
)

var (
	ErrNotLeader      = errors.New("node is not the cluster leader")
	ErrNoQuorumLeader = errors.New("cluster has no leader / quorum unavailable (read-only safety mode)")
)

// LogCommand is the deterministic state-transition envelope replicated through Raft
// (or applied locally in SingleApplier mode).
type LogCommand struct {
	Type      string          `json:"type"`
	CommandID string          `json:"command_id"`
	Actor     string          `json:"actor,omitempty"`
	Now       time.Time       `json:"now"`
	Payload   json.RawMessage `json:"payload"`
}

// ApplyResult is returned synchronously by FSM.Apply and SingleApplier.Apply.
type ApplyResult struct {
	StatusCode int
	Replayed   bool
	Result     json.RawMessage
	Err        error
}

// NewLogCommand constructs a LogCommand with pre-captured UTC timestamp and unique seed.
func NewLogCommand(typ, commandID, actor string, payload any) (LogCommand, error) {
	if commandID == "" {
		commandID = store.NewID("log")
	}
	var raw json.RawMessage
	switch v := payload.(type) {
	case nil:
		raw = json.RawMessage(`{}`)
	case json.RawMessage:
		raw = v
	case []byte:
		raw = v
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return LogCommand{}, err
		}
		raw = b
	}
	return LogCommand{
		Type:      typ,
		CommandID: commandID,
		Actor:     actor,
		Now:       time.Now().UTC(),
		Payload:   raw,
	}, nil
}

// ApplyToStore deterministically executes cmd against st using cmd.CommandID, cmd.Now, and term.
func ApplyToStore(ctx context.Context, st *store.Store, cmd LogCommand, term uint64) ApplyResult {
	seed := cmd.CommandID
	if seed == "" {
		seed = fmt.Sprintf("%s:%d", cmd.Type, cmd.Now.UnixNano())
	}
	dctx := store.WithDeterministic(ctx, seed, cmd.Now, term)

	okJSON := func(v any) ApplyResult {
		b, _ := json.Marshal(v)
		return ApplyResult{StatusCode: 200, Result: b}
	}
	fromIdem := func(res store.IdempotentResult, err error) ApplyResult {
		if err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		code := res.Receipt.StatusCode
		if code == 0 {
			code = 200
		}
		return ApplyResult{
			StatusCode: code,
			Replayed:   res.Replayed,
			Result:     json.RawMessage(res.Receipt.ResponseJSON),
		}
	}

	switch cmd.Type {
	case "cluster.upsert_peer":
		var p domain.ClusterPeer
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.UpsertClusterPeer(dctx, p); err != nil {
			return ApplyResult{StatusCode: 500, Err: err}
		}
		return okJSON(p)

	case "cluster.delete_peer":
		var p struct {
			NodeID string `json:"node_id"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.DeleteClusterPeer(dctx, p.NodeID); err != nil {
			return ApplyResult{StatusCode: 500, Err: err}
		}
		return okJSON(p)

	case "cluster.set_rtt_policy":
		var patch domain.ClusterRTTPolicyPatch
		if err := json.Unmarshal(cmd.Payload, &patch); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		merged, err := st.MergeClusterRTTPolicy(dctx, patch)
		if err != nil {
			return ApplyResult{StatusCode: 500, Err: err}
		}
		return okJSON(merged)

	case "cluster.herdr_app_heartbeat":
		var p domain.HerdrAppPresence
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.UpsertHerdrAppPresence(dctx, p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		return okJSON(p)

	case "host.upsert":
		var h domain.Host
		if err := json.Unmarshal(cmd.Payload, &h); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.UpsertHost(dctx, h); err != nil {
			return ApplyResult{StatusCode: 500, Err: err}
		}
		return okJSON(h)

	case "host.set_online":
		var p struct {
			HostID string `json:"host_id"`
			Online bool   `json:"online"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.SetHostOnline(dctx, p.HostID, p.Online); err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(p)

	case "domain.create":
		var d domain.StorageDomain
		if err := json.Unmarshal(cmd.Payload, &d); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.CreateStorageDomain(dctx, d); err != nil {
			return ApplyResult{StatusCode: 500, Err: err}
		}
		return okJSON(d)

	case "mount.upsert":
		var m domain.HostMount
		if err := json.Unmarshal(cmd.Payload, &m); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.UpsertHostMount(dctx, m); err != nil {
			return ApplyResult{StatusCode: 500, Err: err}
		}
		return okJSON(m)

	case "project.create":
		var p domain.Project
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		created, err := st.CreateProject(dctx, p)
		if err != nil {
			return ApplyResult{StatusCode: 500, Err: err}
		}
		return okJSON(created)

	case "project.update_policy":
		var p struct {
			ProjectID     string   `json:"project_id"`
			AllowedHosts  []string `json:"allowed_hosts"`
			AllowedModels []string `json:"allowed_models"`
			Restricted    bool     `json:"restricted"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		updated, err := st.UpdateProjectPolicy(dctx, p.ProjectID, p.AllowedHosts, p.AllowedModels, p.Restricted)
		if err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(updated)

	case "goal.create":
		var g domain.Goal
		if err := json.Unmarshal(cmd.Payload, &g); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		created, err := st.CreateGoal(dctx, g)
		if err != nil {
			return ApplyResult{StatusCode: 500, Err: err}
		}
		return okJSON(created)

	case "plan.create":
		var p struct {
			GoalID  string           `json:"goal_id"`
			Summary string           `json:"summary"`
			Tasks   []domain.Task    `json:"tasks"`
			Deps    []domain.TaskDep `json:"deps"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		plan, app, err := st.CreatePlanRevision(dctx, p.GoalID, p.Summary, p.Tasks, p.Deps)
		if err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		return okJSON(map[string]any{"plan": plan, "approval": app})

	case "plan.approve":
		var p struct {
			ApprovalID string `json:"approval_id"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		res, err := st.ApprovePlanRevisionTx(dctx, cmd.CommandID, p.ApprovalID, cmd.Actor)
		return fromIdem(res, err)

	case "busy_exception.approve":
		var p struct {
			ApprovalID       string `json:"approval_id"`
			HostID           string `json:"host_id"`
			RequiresTransfer bool   `json:"requires_transfer"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		res, err := st.ApproveBusyExceptionTx(dctx, cmd.CommandID, p.ApprovalID, p.HostID, p.RequiresTransfer, cmd.Actor)
		return fromIdem(res, err)

	case "transfer.create_with_approval":
		var p struct {
			Transfer domain.Transfer       `json:"transfer"`
			Items    []domain.TransferItem `json:"items"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		tr, app, err := st.CreateTransferWithApprovalTx(dctx, p.Transfer, p.Items)
		if err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		return okJSON(map[string]any{"transfer": tr, "approval": app})

	case "transfer.approve":
		var p struct {
			ApprovalID string `json:"approval_id"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		res, err := st.ApproveTransferTx(dctx, cmd.CommandID, p.ApprovalID, cmd.Actor)
		return fromIdem(res, err)

	case "transfer.update_progress":
		var p struct {
			TransferID   string                `json:"transfer_id"`
			Status       domain.TransferStatus `json:"status"`
			MovedBytes   int64                 `json:"moved_bytes"`
			ItemID       string                `json:"item_id"`
			PulledOffset int64                 `json:"pulled_offset"`
			PushedOffset int64                 `json:"pushed_offset"`
			ItemStatus   string                `json:"item_status"`
			ErrMsg       string                `json:"err_msg"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.UpdateTransferProgress(dctx, p.TransferID, p.Status, p.MovedBytes, p.ItemID, p.PulledOffset, p.PushedOffset, p.ItemStatus, p.ErrMsg); err != nil {
			return ApplyResult{StatusCode: 500, Err: err}
		}
		return okJSON(map[string]any{"ok": true})

	case "transfer.complete_out":
		var p struct {
			TaskID    string                   `json:"task_id"`
			AttemptID string                   `json:"attempt_id"`
			Artifacts []domain.ArtifactVersion `json:"artifacts"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		nextSt, err := st.CompleteOutputTransferTx(dctx, p.TaskID, p.AttemptID, p.Artifacts)
		if err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(map[string]any{"status": nextSt})

	case "artifact.review":
		var p struct {
			ApprovalID string `json:"approval_id"`
			Approve    bool   `json:"approve"`
			Note       string `json:"note"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		res, err := st.ReviewArtifactTx(dctx, cmd.CommandID, p.ApprovalID, p.Approve, cmd.Actor, p.Note)
		return fromIdem(res, err)

	case "approval.reject":
		var p struct {
			ApprovalID string `json:"approval_id"`
			Reason     string `json:"reason"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		res, err := st.RejectApprovalTx(dctx, cmd.CommandID, p.ApprovalID, cmd.Actor, p.Reason)
		return fromIdem(res, err)

	case "task.cancel_begin":
		var p struct {
			TaskID string `json:"task_id"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		res, err := st.BeginCancelTaskTx(dctx, cmd.CommandID, p.TaskID, cmd.Actor)
		return fromIdem(res, err)

	case "task.resolve_unknown":
		var p struct {
			TaskID     string `json:"task_id"`
			Resolution string `json:"resolution"`
			Note       string `json:"note"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		res, err := st.ResolveUnknownTaskTx(dctx, cmd.CommandID, p.TaskID, p.Resolution, cmd.Actor, p.Note)
		return fromIdem(res, err)

	case "task.mark_blocked":
		var p struct {
			TaskID  string            `json:"task_id"`
			Reason  domain.WaitReason `json:"reason"`
			Details string            `json:"details"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.MarkTaskBlocked(dctx, p.TaskID, p.Reason, p.Details); err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(map[string]any{"ok": true})

	case "task.mark_waiting_busy":
		var p struct {
			TaskID        string         `json:"task_id"`
			PolicyVersion int64          `json:"policy_version"`
			Payload       map[string]any `json:"payload"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		app, created, err := st.MarkTaskWaitingBusyTx(dctx, p.TaskID, p.PolicyVersion, p.Payload)
		if err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(map[string]any{"approval": app, "created": created})

	case "task.claim_dispatch":
		var p struct {
			TaskID                  string `json:"task_id"`
			ExpectedDispatchVersion int64  `json:"expected_dispatch_version"`
			HostID                  string `json:"host_id"`
			IsException             bool   `json:"is_exception"`
			ExceptionApprovalID     string `json:"exception_approval_id"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		att, err := st.ClaimTaskForDispatchTx(dctx, p.TaskID, p.ExpectedDispatchVersion, p.HostID, p.IsException, p.ExceptionApprovalID)
		if err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(att)

	case "attempt.release_prelaunch":
		var p struct {
			AttemptID string            `json:"attempt_id"`
			Reason    domain.WaitReason `json:"reason"`
			ErrMsg    string            `json:"err_msg"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.ReleaseAttemptPreLaunchTx(dctx, p.AttemptID, p.Reason, p.ErrMsg); err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(map[string]any{"ok": true})

	case "attempt.mark_running":
		var p struct {
			AttemptID       string `json:"attempt_id"`
			TerminalAddress string `json:"terminal_address"`
			StagingDir      string `json:"staging_dir"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.MarkAttemptRunning(dctx, p.AttemptID, p.TerminalAddress, p.StagingDir); err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(map[string]any{"ok": true})

	case "attempt.update_osc":
		var p struct {
			AttemptID string `json:"attempt_id"`
			State     string `json:"state"`
			Kind      string `json:"kind"`
			Msg       string `json:"msg"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.UpdateAttemptOSC(dctx, p.AttemptID, p.State, p.Kind, p.Msg); err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(map[string]any{"ok": true})

	case "attempt.transition_unknown":
		var p struct {
			AttemptID string `json:"attempt_id"`
			Reason    string `json:"reason"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.TransitionAttemptUnknown(dctx, p.AttemptID, p.Reason); err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(map[string]any{"ok": true})

	case "attempt.mark_failed":
		var p struct {
			AttemptID string `json:"attempt_id"`
			ExitCode  *int   `json:"exit_code"`
			ErrMsg    string `json:"err_msg"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.MarkAttemptFailedTx(dctx, p.AttemptID, p.ExitCode, p.ErrMsg); err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(map[string]any{"ok": true})

	case "attempt.publish_artifacts":
		var p struct {
			AttemptID           string                   `json:"attempt_id"`
			ExitCode            int                      `json:"exit_code"`
			Artifacts           []domain.ArtifactVersion `json:"artifacts"`
			NeedsOutputTransfer bool                     `json:"needs_output_transfer"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		stNext, err := st.PublishArtifactsTx(dctx, p.AttemptID, p.ExitCode, p.Artifacts, p.NeedsOutputTransfer)
		if err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(map[string]any{"status": stNext})

	case "attempt.confirm_cancel":
		var p struct {
			AttemptID string `json:"attempt_id"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		if err := st.ConfirmCancelAttemptTx(dctx, p.AttemptID); err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(map[string]any{"ok": true})

	case "panel_call.create":
		var pc domain.PanelCall
		if err := json.Unmarshal(cmd.Payload, &pc); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		created, err := st.CreatePanelCall(dctx, pc)
		if err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(created)

	case "panel_call.update":
		var p struct {
			CallID         string                 `json:"call_id"`
			Status         domain.PanelCallStatus `json:"status"`
			BlockedMessage string                 `json:"blocked_message"`
			ReplyText      string                 `json:"reply_text"`
			ErrorMessage   string                 `json:"error_message"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		updated, err := st.UpdatePanelCallState(dctx, p.CallID, p.Status, p.BlockedMessage, p.ReplyText, p.ErrorMessage)
		if err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(updated)

	case "panel_call.delete":
		var p struct {
			CallID string `json:"call_id"`
		}
		if err := json.Unmarshal(cmd.Payload, &p); err != nil {
			return ApplyResult{StatusCode: 400, Err: err}
		}
		deleted, err := st.DeletePanelCall(dctx, p.CallID)
		if err != nil {
			return ApplyResult{StatusCode: errToHTTP(err), Err: err}
		}
		return okJSON(deleted)

	default:
		return ApplyResult{StatusCode: 400, Err: fmt.Errorf("unknown raft log command %q", cmd.Type)}
	}
}

func errToHTTP(err error) int {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return 404
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrApprovalInvalid), errors.Is(err, store.ErrRetryForbidden), errors.Is(err, store.ErrStaleEpoch), errors.Is(err, store.ErrPublishRevoked):
		return 409
	default:
		return 500
	}
}
