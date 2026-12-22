package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

// Server exposes the coordinator HTTP+JSON API with strict human/agent role separation.
type Server struct {
	Coord  *Coordinator
	Tokens ServerTokens
}

func NewServer(coord *Coordinator, tokens ServerTokens) *Server {
	return &Server{Coord: coord, Tokens: tokens}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/health", s.handleHealth)
	mux.HandleFunc("/v1/snapshot", s.withAuth(s.handleSnapshot))
	mux.HandleFunc("/v1/events", s.withAuth(s.handleEvents))
	mux.HandleFunc("/v1/commands", s.withAuth(s.handleCommand))
	return mux
}

type authCtxKey struct{}

type authIdentity struct {
	Role  domain.Role
	Actor string
}

func (s *Server) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		hdr := r.Header.Get("Authorization")
		tok := strings.TrimPrefix(hdr, "Bearer ")
		if tok == "" || tok == hdr {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "missing bearer token"})
			return
		}
		var role domain.Role
		switch tok {
		case s.Tokens.HumanToken:
			role = domain.RoleHuman
		case s.Tokens.AgentToken:
			role = domain.RoleAgent
		default:
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid token"})
			return
		}
		actor := r.Header.Get("X-Cohere-Actor")
		if actor == "" {
			actor = string(role)
		}
		ctx := context.WithValue(r.Context(), authCtxKey{}, authIdentity{Role: role, Actor: actor})
		next(w, r.WithContext(ctx))
	}
}

func getAuth(ctx context.Context) authIdentity {
	id, _ := ctx.Value(authCtxKey{}).(authIdentity)
	return id
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	seq, _ := s.Coord.Store.LatestEventSeq(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"seq":           seq,
		"local_core_id": s.Coord.LocalCoreID,
		"timestamp":     time.Now().UTC(),
	})
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET required"})
		return
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	snap, err := s.Coord.Store.BuildSnapshot(r.Context(), q.Get("project"), limit, offset)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET required"})
		return
	}
	q := r.URL.Query()
	since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	evs, err := s.Coord.Store.ListEventsSince(r.Context(), since, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	latest, _ := s.Coord.Store.LatestEventSeq(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"events":     evs,
		"latest_seq": latest,
	})
}

// CommandRequest is the single idempotent mutation envelope.
type CommandRequest struct {
	CommandID string          `json:"command_id"`
	Action    string          `json:"action"`
	Payload   json.RawMessage `json:"payload"`
}

// CommandResponse wraps the idempotent command receipt.
type CommandResponse struct {
	CommandID string          `json:"command_id"`
	Action    string          `json:"action"`
	Replayed  bool            `json:"replayed"`
	Result    json.RawMessage `json:"result"`
}

// agentAllowedActions strictly limits what an agent token can invoke (human red lines enforced!).
var agentAllowedActions = map[string]bool{
	"goal.create": true,
	"plan.create": true,
}

func (s *Server) handleCommand(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	var req CommandRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON: " + err.Error()})
		return
	}
	if strings.TrimSpace(req.CommandID) == "" || strings.TrimSpace(req.Action) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "command_id and action are required"})
		return
	}

	auth := getAuth(r.Context())
	if auth.Role == domain.RoleAgent && !agentAllowedActions[req.Action] {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"error":  "agent_role_forbidden",
			"detail": fmt.Sprintf("action %q requires human operator role", req.Action),
		})
		return
	}

	ctx := r.Context()
	switch req.Action {
	case "host.sync":
		hosts, err := s.Coord.SyncHosts(ctx)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(map[string]any{"hosts": hosts})
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "host.configure":
		var p struct {
			HostID         string              `json:"host_id"`
			Name           string              `json:"name"`
			HCMachineName  string              `json:"hc_machine_name"`
			Online         *bool               `json:"online"`
			TotalResources domain.ResourceSpec `json:"total_resources"`
			AvailableTools []string            `json:"available_tools"`
			AllowedModels  []string            `json:"allowed_models"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.HostID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid host.configure payload"})
			return
		}
		h, err := s.Coord.Store.GetHost(ctx, p.HostID)
		if errors.Is(err, store.ErrNotFound) {
			h = domain.Host{ID: p.HostID, Name: p.Name, HCMachineName: p.HCMachineName, Online: true}
		} else if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if p.Name != "" {
			h.Name = p.Name
		}
		if p.HCMachineName != "" {
			h.HCMachineName = p.HCMachineName
		}
		if p.Online != nil {
			h.Online = *p.Online
		}
		if p.TotalResources.Slots > 0 || p.TotalResources.CPU > 0 || p.TotalResources.GPU > 0 {
			h.TotalResources = p.TotalResources
		}
		if p.AvailableTools != nil {
			h.AvailableTools = p.AvailableTools
		}
		if p.AllowedModels != nil {
			h.AllowedModels = p.AllowedModels
		}
		if err := s.Coord.Store.UpsertHost(ctx, h); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		s.Coord.Wake()
		b, _ := json.Marshal(h)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "domain.create":
		var p domain.StorageDomain
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.ID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid domain.create payload"})
			return
		}
		if err := s.Coord.Store.CreateStorageDomain(ctx, p); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(p)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "mount.add":
		var p domain.HostMount
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.HostID == "" || p.DomainID == "" || p.RootID == "" || p.LocalPath == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid mount.add payload"})
			return
		}
		host, err := s.Coord.Store.GetHost(ctx, p.HostID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "host not found: " + err.Error()})
			return
		}
		res, err := s.Coord.Transport.VerifyMount(ctx, transport.HostTarget{HostID: host.ID, HCMachineName: host.HCMachineName}, p, nil)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		if !res.OK {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "mount verification failed: " + res.Error})
			return
		}
		now := time.Now().UTC()
		p.VerifiedAt = &now
		p.LastError = ""
		if err := s.Coord.Store.UpsertHostMount(ctx, p); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		s.Coord.Wake()
		b, _ := json.Marshal(p)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "mount.verify":
		var p struct {
			HostID   string `json:"host_id"`
			DomainID string `json:"domain_id"`
			RootID   string `json:"root_id"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid mount.verify payload"})
			return
		}
		m, err := s.Coord.Store.GetHostMount(ctx, p.HostID, p.DomainID, p.RootID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		host, err := s.Coord.Store.GetHost(ctx, p.HostID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		res, err := s.Coord.Transport.VerifyMount(ctx, transport.HostTarget{HostID: host.ID, HCMachineName: host.HCMachineName}, m, nil)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		if res.OK {
			now := time.Now().UTC()
			m.VerifiedAt = &now
			m.LastError = ""
		} else {
			m.LastError = res.Error
		}
		_ = s.Coord.Store.UpsertHostMount(ctx, m)
		b, _ := json.Marshal(res)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "project.create":
		var p domain.Project
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.Name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid project.create payload"})
			return
		}
		created, err := s.Coord.Store.CreateProject(ctx, p)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(created)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "project.update_policy":
		var p struct {
			ProjectID     string   `json:"project_id"`
			AllowedHosts  []string `json:"allowed_hosts"`
			AllowedModels []string `json:"allowed_models"`
			Restricted    bool     `json:"restricted"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.ProjectID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid project.update_policy payload"})
			return
		}
		updated, err := s.Coord.Store.UpdateProjectPolicy(ctx, p.ProjectID, p.AllowedHosts, p.AllowedModels, p.Restricted)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(updated)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "goal.create":
		var p domain.Goal
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.ProjectID == "" || p.Title == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid goal.create payload"})
			return
		}
		created, err := s.Coord.Store.CreateGoal(ctx, p)
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(created)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "plan.create":
		var p struct {
			GoalID  string           `json:"goal_id"`
			Summary string           `json:"summary"`
			Tasks   []domain.Task    `json:"tasks"`
			Deps    []domain.TaskDep `json:"deps"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.GoalID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid plan.create payload"})
			return
		}
		plan, app, err := s.Coord.Store.CreatePlanRevision(ctx, p.GoalID, p.Summary, p.Tasks, p.Deps)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(map[string]any{"plan": plan, "approval": app})
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "plan.approve":
		var p struct {
			ApprovalID string `json:"approval_id"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.ApprovalID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "approval_id required"})
			return
		}
		res, err := s.Coord.Store.ApprovePlanRevisionTx(ctx, req.CommandID, p.ApprovalID, auth.Actor)
		s.writeIdem(w, req, res, err)
		if err == nil {
			s.Coord.Wake()
		}
		return

	case "busy_exception.approve":
		var p struct {
			ApprovalID string `json:"approval_id"`
			HostID     string `json:"host_id"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.ApprovalID == "" || p.HostID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "approval_id and host_id required"})
			return
		}
		app, err := s.Coord.Store.GetApproval(ctx, p.ApprovalID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		task, err := s.Coord.Store.GetTask(ctx, app.TaskID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		reqTransfer, _, err := s.Coord.Transfer.RequiresInboundTransfer(ctx, task, p.HostID)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		res, err := s.Coord.Store.ApproveBusyExceptionTx(ctx, req.CommandID, p.ApprovalID, p.HostID, reqTransfer, auth.Actor)
		if err == nil && !reqTransfer && !res.Replayed {
			var body struct {
				Attempt domain.Attempt `json:"attempt"`
			}
			_ = json.Unmarshal([]byte(res.Receipt.ResponseJSON), &body)
			if body.Attempt.ID != "" {
				go func(attID string) {
					_ = s.Coord.Runner.LaunchAttempt(context.Background(), attID, nil)
				}(body.Attempt.ID)
			}
		}
		s.writeIdem(w, req, res, err)
		return

	case "transfer.prepare_in":
		var p struct {
			TaskID        string   `json:"task_id"`
			HostID        string   `json:"host_id"`
			TargetBaseDir string   `json:"target_base_dir"`
			OnlyURIs      []string `json:"only_uris"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.TaskID == "" || p.HostID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "task_id and host_id required"})
			return
		}
		task, err := s.Coord.Store.GetTask(ctx, p.TaskID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		if p.TargetBaseDir == "" {
			p.TargetBaseDir = filepath.Join("/tmp", "cohere-hc-inputs", task.ID)
		}
		var only map[string]bool
		if len(p.OnlyURIs) > 0 {
			only = make(map[string]bool, len(p.OnlyURIs))
			for _, u := range p.OnlyURIs {
				only[u] = true
			}
		}
		tr, app, err := s.Coord.Transfer.PrepareInboundTransfer(ctx, task, p.HostID, p.TargetBaseDir, only)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(map[string]any{"transfer": tr, "approval": app})
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "transfer.approve":
		var p struct {
			ApprovalID string `json:"approval_id"`
			ExecuteNow bool   `json:"execute_now"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.ApprovalID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "approval_id required"})
			return
		}
		res, err := s.Coord.Store.ApproveTransferTx(ctx, req.CommandID, p.ApprovalID, auth.Actor)
		if err == nil && p.ExecuteNow && !res.Replayed {
			var body struct {
				TransferID string `json:"transfer_id"`
			}
			_ = json.Unmarshal([]byte(res.Receipt.ResponseJSON), &body)
			if body.TransferID != "" {
				if exErr := s.Coord.Transfer.ExecuteTransfer(ctx, body.TransferID); exErr != nil {
					writeJSON(w, http.StatusBadGateway, map[string]any{"error": exErr.Error()})
					return
				}
			}
		}
		s.writeIdem(w, req, res, err)
		return

	case "transfer.execute":
		var p struct {
			TransferID string `json:"transfer_id"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.TransferID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "transfer_id required"})
			return
		}
		if err := s.Coord.Transfer.ExecuteTransfer(ctx, p.TransferID); err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		tr, _ := s.Coord.Store.GetTransfer(ctx, p.TransferID)
		// If inbound transfer completed, claim & launch on exception host!
		if tr.Direction == domain.TransferIn {
			task, err := s.Coord.Store.GetTask(ctx, tr.TaskID)
			if err == nil && task.Status == domain.TaskTransferring {
				att, claimErr := s.Coord.Store.ClaimTaskForDispatchTx(ctx, task.ID, task.DispatchVersion, tr.TargetHostID, true, task.ExceptionApprovalID)
				if claimErr == nil {
					overrides := make(map[string]string, len(tr.Items))
					for _, it := range tr.Items {
						overrides[it.LogicalURI] = it.TargetLocalPath
					}
					_ = s.Coord.Runner.LaunchAttempt(ctx, att.ID, overrides)
				}
			}
		} else if tr.Direction == domain.TransferOut {
			var updated []domain.ArtifactVersion
			for _, it := range tr.Items {
				updated = append(updated, domain.ArtifactVersion{
					LogicalURI: it.LogicalURI,
					HostID:     tr.TargetHostID,
					LocalPath:  it.TargetLocalPath,
					SHA256:     it.ExpectedSHA256,
					SizeBytes:  it.SizeBytes,
				})
			}
			_, _ = s.Coord.Store.CompleteOutputTransferTx(ctx, tr.TaskID, tr.AttemptID, updated)
			s.Coord.Wake()
		}
		b, _ := json.Marshal(tr)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "artifact.review":
		var p struct {
			ApprovalID string `json:"approval_id"`
			Approve    bool   `json:"approve"`
			Note       string `json:"note"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.ApprovalID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "approval_id required"})
			return
		}
		res, err := s.Coord.Store.ReviewArtifactTx(ctx, req.CommandID, p.ApprovalID, p.Approve, auth.Actor, p.Note)
		s.writeIdem(w, req, res, err)
		if err == nil {
			s.Coord.Wake()
		}
		return

	case "approval.reject":
		var p struct {
			ApprovalID string `json:"approval_id"`
			Reason     string `json:"reason"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.ApprovalID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "approval_id required"})
			return
		}
		res, err := s.Coord.Store.RejectApprovalTx(ctx, req.CommandID, p.ApprovalID, auth.Actor, p.Reason)
		s.writeIdem(w, req, res, err)
		if err == nil {
			s.Coord.Wake()
		}
		return

	case "task.cancel":
		var p struct {
			TaskID string `json:"task_id"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.TaskID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "task_id required"})
			return
		}
		res, err := s.Coord.Runner.CancelTask(ctx, req.CommandID, p.TaskID, auth.Actor)
		s.writeIdem(w, req, res, err)
		if err == nil {
			s.Coord.Wake()
		}
		return

	case "task.resolve_unknown":
		var p struct {
			TaskID     string `json:"task_id"`
			Resolution string `json:"resolution"`
			Note       string `json:"note"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.TaskID == "" || p.Resolution == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "task_id and resolution required"})
			return
		}
		res, err := s.Coord.Store.ResolveUnknownTaskTx(ctx, req.CommandID, p.TaskID, p.Resolution, auth.Actor, p.Note)
		s.writeIdem(w, req, res, err)
		if err == nil {
			s.Coord.Wake()
		}
		return

	case "coord.step":
		if err := s.Coord.StepOnce(ctx); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: json.RawMessage(`{"ok":true}`)})
		return

	case "coord.backup":
		var p struct {
			DestPath string `json:"dest_path"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.DestPath == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "dest_path required"})
			return
		}
		res, err := s.Coord.Store.WithIdempotentTx(ctx, req.CommandID, req.Action, auth.Role, func(_ *sql.Tx) (int, any, error) {
			return 200, map[string]any{"dest_path": p.DestPath}, nil
		})
		if err == nil && !res.Replayed {
			if bErr := s.Coord.Store.Backup(ctx, p.DestPath); bErr != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": bErr.Error()})
				return
			}
		}
		s.writeIdem(w, req, res, err)
		return

	default:
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unknown action: " + req.Action})
	}
}

func (s *Server) writeIdem(w http.ResponseWriter, req CommandRequest, res store.IdempotentResult, err error) {
	if err != nil {
		code := http.StatusInternalServerError
		switch {
		case errors.Is(err, store.ErrNotFound):
			code = http.StatusNotFound
		case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrApprovalInvalid), errors.Is(err, store.ErrRetryForbidden):
			code = http.StatusConflict
		}
		writeJSON(w, code, map[string]any{"error": err.Error()})
		return
	}
	status := res.Receipt.StatusCode
	if status == 0 {
		status = http.StatusOK
	}
	writeJSON(w, status, CommandResponse{
		CommandID: req.CommandID,
		Action:    req.Action,
		Replayed:  res.Replayed,
		Result:    json.RawMessage(res.Receipt.ResponseJSON),
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
