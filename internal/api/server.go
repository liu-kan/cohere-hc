package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/liu-kan/cohere-hc/internal/cluster"
	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

// Server exposes the coordinator HTTP+JSON API with strict human/agent role separation,
// Raft cluster management, and transparent Follower-to-Leader forwarding.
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
	mux.HandleFunc("/v1/panels", s.withAuth(s.handlePanels))
	mux.HandleFunc("/v1/panel-calls", s.withAuth(s.handlePanelCalls))
	mux.HandleFunc("/v1/panel-calls/status", s.withAuth(s.handlePanelCallStatus))
	mux.HandleFunc("/v1/panel-calls/wait", s.withAuth(s.handlePanelCallsWait))
	mux.HandleFunc("/v1/commands", s.withAuth(s.handleCommand))
	mux.HandleFunc("/v1/cluster/status", s.withAuth(s.handleClusterStatus))
	mux.HandleFunc("/v1/cluster/join", s.withAuth(s.handleClusterJoin))
	mux.HandleFunc("/v1/cluster/remove", s.withAuth(s.handleClusterRemove))
	mux.HandleFunc("/v1/cluster/transfer-leader", s.withAuth(s.handleClusterTransferLeader))
	mux.HandleFunc("/v1/cluster/policy", s.withAuth(s.handleClusterPolicy))
	mux.HandleFunc("/v1/cluster/herdr-app/heartbeat", s.withAuth(s.handleHerdrAppHeartbeat))
	mux.HandleFunc("/v1/worker/register", s.withAuth(s.handleWorkerRegister))
	mux.HandleFunc("/v1/worker/poll", s.withAuth(s.handleWorkerPoll))
	mux.HandleFunc("/v1/worker/respond", s.withAuth(s.handleWorkerRespond))
	mux.HandleFunc("/v1/worker/events", s.withAuth(s.handleWorkerEvents))
	mux.HandleFunc("/v1/worker/unregister", s.withAuth(s.handleWorkerUnregister))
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
			if strings.HasPrefix(r.URL.Path, "/v1/cluster/") {
				log.Printf("[cluster] auth failed from %s (%s %s): invalid token (check tokens.json matches across nodes)", r.RemoteAddr, r.Method, r.URL.Path)
			}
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

// ensureLeaderOrForward ensures writes (and linearizable reads) execute on the current Raft Leader.
// Returns true if the request was already handled (forwarded or rejected with 503/307).
func (s *Server) ensureLeaderOrForward(w http.ResponseWriter, r *http.Request) bool {
	if s.Coord.Applier.IsLeader() {
		return false
	}
	st := s.Coord.Applier.Status()
	if st.LeaderHTTPURL == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error":          "no_quorum_leader",
			"detail":         "cluster has no elected leader (quorum unavailable; read-only safety mode)",
			"cluster_status": st,
		})
		return true
	}
	w.Header().Set("X-Cohere-Leader-URL", st.LeaderHTTPURL)
	if r.Header.Get("X-Cohere-Forwarded") != "" {
		w.Header().Set("Location", strings.TrimRight(st.LeaderHTTPURL, "/")+r.URL.RequestURI())
		writeJSON(w, http.StatusTemporaryRedirect, map[string]any{
			"error":           "not_leader",
			"leader_http_url": st.LeaderHTTPURL,
		})
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/v1/cluster/") {
		log.Printf("[cluster] forwarding %s %s from %s -> leader %s", r.Method, r.URL.Path, r.RemoteAddr, st.LeaderHTTPURL)
	}
	s.proxyToLeader(w, r, st.LeaderHTTPURL)
	return true
}

func (s *Server) proxyToLeader(w http.ResponseWriter, r *http.Request, leaderBase string) {
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	targetURL := strings.TrimRight(leaderBase, "/") + r.URL.RequestURI()
	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	for _, k := range []string{"Authorization", "Content-Type", "X-Cohere-Actor", "X-Cohere-Cluster-Secret"} {
		if v := r.Header.Get(k); v != "" {
			req.Header.Set(k, v)
		}
	}
	req.Header.Set("X-Cohere-Forwarded", "1")

	cli := fastHTTPClient(10 * time.Second)
	resp, err := cli.Do(req)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error":           "leader_unreachable",
			"detail":          err.Error(),
			"leader_http_url": leaderBase,
		})
		return
	}
	defer resp.Body.Close()

	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.Header().Set("X-Cohere-Leader-URL", leaderBase)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	seq, _ := s.Coord.Store.LatestEventSeq(r.Context())
	cst := s.Coord.Applier.Status()
	rep := s.Coord.Applier.LocalRTTReport()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"seq":            seq,
		"local_core_id":  s.Coord.LocalCoreID,
		"cluster_status": cst,
		"rtt_report":     rep,
		"timestamp":      time.Now().UTC(),
	})
}

func (s *Server) handleClusterStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET required"})
		return
	}
	writeJSON(w, http.StatusOK, s.Coord.Applier.Status())
}

func (s *Server) requireClusterAdmin(w http.ResponseWriter, r *http.Request) bool {
	if getAuth(r.Context()).Role != domain.RoleHuman {
		log.Printf("[cluster] admin rejected from %s (%s %s): agent_role_forbidden", r.RemoteAddr, r.Method, r.URL.Path)
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "agent_role_forbidden"})
		return false
	}
	if s.Tokens.ClusterSecret != "" {
		if sec := r.Header.Get("X-Cohere-Cluster-Secret"); sec != "" && sec != s.Tokens.ClusterSecret {
			log.Printf("[cluster] admin rejected from %s (%s %s): invalid_cluster_secret (check tokens.json matches across nodes)", r.RemoteAddr, r.Method, r.URL.Path)
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "invalid_cluster_secret"})
			return false
		}
	}
	return true
}

func (s *Server) handleClusterJoin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	if !s.requireClusterAdmin(w, r) {
		return
	}
	if s.ensureLeaderOrForward(w, r) {
		return
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	// Accept either wrapped {"peer": ..., "rtt_policy": ...} or bare ClusterPeer JSON.
	var wrapped struct {
		Peer      *domain.ClusterPeer           `json:"peer"`
		RTTPolicy *domain.ClusterRTTPolicyPatch `json:"rtt_policy,omitempty"`
	}
	var peer domain.ClusterPeer
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Peer != nil {
		peer = *wrapped.Peer
	} else if err := json.Unmarshal(raw, &peer); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	log.Printf("[cluster] join request from %s: node=%s raft=%s http=%s voter=%t witness=%t ssh_port=%d",
		r.RemoteAddr, peer.NodeID, peer.RaftAddr, peer.HTTPURL, peer.Voter, peer.Witness, peer.SSHPort)
	if err := s.Coord.Applier.JoinPeer(r.Context(), peer); err != nil {
		log.Printf("[cluster] join failed for node=%s: %v", peer.NodeID, err)
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	// Later-started joining node overrides ONLY the named RTT parameters it explicitly configured.
	if wrapped.RTTPolicy != nil && !wrapped.RTTPolicy.IsEmpty() {
		_, _ = s.Coord.Applier.MergeRTTPolicy(r.Context(), *wrapped.RTTPolicy)
	}
	cst := s.Coord.Applier.Status()
	writeJSON(w, http.StatusOK, map[string]any{"joined": true, "peer": peer, "cluster_status": cst})
}

func (s *Server) handleClusterPolicy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	if !s.requireClusterAdmin(w, r) {
		return
	}
	if s.ensureLeaderOrForward(w, r) {
		return
	}
	var patch domain.ClusterRTTPolicyPatch
	if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	merged, err := s.Coord.Applier.MergeRTTPolicy(r.Context(), patch)
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "rtt_policy": merged, "cluster_status": s.Coord.Applier.Status()})
}

func (s *Server) handleHerdrAppHeartbeat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	if getAuth(r.Context()).Role != domain.RoleHuman {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "agent_role_forbidden"})
		return
	}
	if s.ensureLeaderOrForward(w, r) {
		return
	}
	var p domain.HerdrAppPresence
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || strings.TrimSpace(p.ClientID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "client_id required"})
		return
	}
	now := time.Now().UTC()
	p.LastSeenAt = now
	if p.ExpiresAt.IsZero() || !p.ExpiresAt.After(now) {
		ttl := 2 * time.Minute
		if cst := s.Coord.Applier.Status(); cst.RTTPolicy != nil && cst.RTTPolicy.LTTimeoutMS > 0 {
			cand := time.Duration(cst.RTTPolicy.LTTimeoutMS*2) * time.Millisecond
			if cand > ttl {
				ttl = cand
			}
		}
		p.ExpiresAt = now.Add(ttl)
	}
	if err := s.Coord.Applier.ReportHerdrAppHeartbeat(r.Context(), p); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	s.Coord.WakeEphemeralSSHProbe(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "presence": p})
}

func isValidScheduleMode(m domain.HostScheduleMode) bool {
	return m == "" || m == domain.HostScheduleNormal || m == domain.HostScheduleOverflow || m == domain.HostScheduleManualOnly
}

// WorkerRegisterRequest registers or refreshes an outbound reverse_hc worker node.
type WorkerRegisterRequest struct {
	Identity              transport.HostIdentity  `json:"identity"`
	Name                  string                  `json:"name,omitempty"`
	OverrideName          bool                    `json:"override_name,omitempty"`
	PreserveTransportMode bool                    `json:"preserve_transport_mode,omitempty"`
	Ephemeral             *bool                   `json:"ephemeral,omitempty"`
	ScheduleMode          domain.HostScheduleMode `json:"schedule_mode,omitempty"`
	TotalResources        *domain.ResourceSpec    `json:"total_resources,omitempty"`
	AvailableTools        []string                `json:"available_tools,omitempty"`
	AllowedModels         []string                `json:"allowed_models,omitempty"`
	LeaseTTLMS            int64                   `json:"lease_ttl_ms,omitempty"`
}

func (s *Server) handleWorkerRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	if getAuth(r.Context()).Role != domain.RoleHuman {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "agent_role_forbidden"})
		return
	}
	if s.ensureLeaderOrForward(w, r) {
		return
	}
	if s.Coord.ReverseHub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "reverse_hc transport disabled"})
		return
	}
	var req WorkerRegisterRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Identity.CoreID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "identity.core_id is required"})
		return
	}
	if !isValidScheduleMode(req.ScheduleMode) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid schedule_mode (normal|overflow|manual_only)"})
		return
	}

	ctx := r.Context()
	coreID := strings.TrimSpace(req.Identity.CoreID)
	existing, gErr := s.Coord.Store.GetHost(ctx, coreID)
	hasExisting := gErr == nil

	name := strings.TrimSpace(req.Name)
	if hasExisting && existing.Name != "" && (!req.OverrideName || name == "") {
		if existing.Name != "localhost" || name == "" {
			name = existing.Name
		}
	}
	if name == "" {
		name = req.Identity.CoreName
	}
	if name == "" {
		name = coreID
	}

	transportMode := "reverse_hc"
	if req.PreserveTransportMode {
		transportMode = "local_hc"
		if hasExisting && existing.TransportMode != "" {
			transportMode = existing.TransportMode
		}
	}

	ephemeral := !req.PreserveTransportMode
	if hasExisting {
		ephemeral = existing.Ephemeral
	}
	if req.Ephemeral != nil {
		ephemeral = *req.Ephemeral
	}

	schedMode := req.ScheduleMode
	if schedMode == "" && hasExisting {
		schedMode = existing.ScheduleMode
	}
	if schedMode == "" {
		if ephemeral {
			schedMode = domain.HostScheduleOverflow
		} else {
			schedMode = domain.HostScheduleNormal
		}
	}

	resSpec := domain.ResourceSpec{Slots: 2}
	if hasExisting && existing.TotalResources.Slots > 0 {
		resSpec = existing.TotalResources
	}
	if req.TotalResources != nil && (req.TotalResources.Slots > 0 || req.TotalResources.CPU > 0 || req.TotalResources.GPU > 0) {
		resSpec = *req.TotalResources
	}

	tools := req.AvailableTools
	if tools == nil && hasExisting {
		tools = existing.AvailableTools
	}
	models := req.AllowedModels
	if models == nil && hasExisting {
		models = existing.AllowedModels
	}

	h := domain.Host{
		ID:                      coreID,
		Name:                    name,
		TransportMode:           transportMode,
		Ephemeral:               ephemeral,
		ScheduleMode:            schedMode,
		Generation:              req.Identity.Generation,
		Online:                  true,
		KeepsRunningAfterLogout: req.Identity.KeepsRunningAfterLogout,
		LogoutLingerUser:        req.Identity.LogoutLingerUser,
		HCVersion:               req.Identity.HCVersion,
		TotalResources:          resSpec,
		AvailableTools:          tools,
		AllowedModels:           models,
		LastSeenAt:              time.Now().UTC(),
	}
	if hasExisting {
		h.HCMachineName = existing.HCMachineName
		h.SSHTarget = existing.SSHTarget
		h.SSHPort = existing.SSHPort
		h.HCBinary = existing.HCBinary
		h.HCSession = existing.HCSession
		h.UsedResources = existing.UsedResources
	}

	lease := transport.DefaultWorkerLeaseTTL
	if req.LeaseTTLMS >= 1000 && req.LeaseTTLMS <= 120000 {
		lease = time.Duration(req.LeaseTTLMS) * time.Millisecond
	}
	s.Coord.ReverseHub.RegisterSession(coreID, req.Identity, lease)
	res := s.Coord.ApplyCmd(ctx, "host.upsert", "", getAuth(ctx).Actor, h)
	if res.Err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": res.Err.Error()})
		return
	}
	log.Printf("[worker] registered reverse_hc host: id=%s name=%s ephemeral=%t schedule_mode=%s", h.ID, h.Name, h.Ephemeral, h.ScheduleMode)
	s.Coord.Wake()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "host": h, "lease_ttl_ms": lease.Milliseconds()})
}

func (s *Server) handleWorkerPoll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET required"})
		return
	}
	if getAuth(r.Context()).Role != domain.RoleHuman {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "agent_role_forbidden"})
		return
	}
	if s.ensureLeaderOrForward(w, r) {
		return
	}
	if s.Coord.ReverseHub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "reverse_hc transport disabled"})
		return
	}
	hostID := strings.TrimSpace(r.URL.Query().Get("host_id"))
	if hostID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "host_id is required"})
		return
	}
	waitMS, _ := strconv.Atoi(r.URL.Query().Get("wait_ms"))
	maxWait := 6 * time.Second
	if waitMS > 0 && waitMS <= 8000 {
		maxWait = time.Duration(waitMS) * time.Millisecond
	}
	req, err := s.Coord.ReverseHub.PollRequest(r.Context(), hostID, maxWait)
	if err != nil {
		if errors.Is(err, transport.ErrWorkerNotRegistered) {
			writeJSON(w, http.StatusGone, map[string]any{"error": "worker_not_registered"})
			return
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			writeJSON(w, http.StatusOK, map[string]any{"request": nil})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"request": req})
}

func (s *Server) handleWorkerRespond(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	if getAuth(r.Context()).Role != domain.RoleHuman {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "agent_role_forbidden"})
		return
	}
	if s.ensureLeaderOrForward(w, r) {
		return
	}
	if s.Coord.ReverseHub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "reverse_hc transport disabled"})
		return
	}
	var p struct {
		HostID   string                       `json:"host_id"`
		Response transport.ReverseRPCResponse `json:"response"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || strings.TrimSpace(p.HostID) == "" || strings.TrimSpace(p.Response.CallID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "host_id and response.call_id are required"})
		return
	}
	_ = s.Coord.ReverseHub.DeliverResponse(p.HostID, p.Response)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleWorkerEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	if getAuth(r.Context()).Role != domain.RoleHuman {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "agent_role_forbidden"})
		return
	}
	if s.ensureLeaderOrForward(w, r) {
		return
	}
	if s.Coord.ReverseHub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "reverse_hc transport disabled"})
		return
	}
	var p struct {
		HostID string                    `json:"host_id"`
		Events []transport.TerminalEvent `json:"events"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || strings.TrimSpace(p.HostID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "host_id is required"})
		return
	}
	// Drop cross-machine `<machine>/<id>` mirror events so paired `hc machine` peers never loop back.
	localEvents := make([]transport.TerminalEvent, 0, len(p.Events))
	for _, ev := range p.Events {
		if strings.Contains(ev.Terminal, "/") {
			continue
		}
		localEvents = append(localEvents, ev)
	}
	if len(localEvents) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": 0})
		return
	}
	if err := s.Coord.ReverseHub.PublishEvents(p.HostID, localEvents); err != nil {
		if errors.Is(err, transport.ErrWorkerNotRegistered) {
			writeJSON(w, http.StatusGone, map[string]any{"error": "worker_not_registered"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": len(localEvents)})
}

func (s *Server) handleWorkerUnregister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	if getAuth(r.Context()).Role != domain.RoleHuman {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "agent_role_forbidden"})
		return
	}
	if s.ensureLeaderOrForward(w, r) {
		return
	}
	var p struct {
		HostID string `json:"host_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || strings.TrimSpace(p.HostID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "host_id is required"})
		return
	}
	if s.Coord.ReverseHub != nil {
		s.Coord.ReverseHub.UnregisterSession(p.HostID)
	}
	ctx := r.Context()
	if h, err := s.Coord.Store.GetHost(ctx, p.HostID); err == nil {
		if h.SSHTarget != "" {
			pCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
			_, sshErr := s.Coord.Transport.ProbeHost(pCtx, transport.TargetFromHost(h))
			cancel()
			if sshErr == nil {
				log.Printf("[worker] unregistered reverse_hc host %s (ssh fallback remains online)", p.HostID)
				writeJSON(w, http.StatusOK, map[string]any{"ok": true, "online": true, "fallback": "ssh_hc"})
				return
			}
		}
		_ = s.Coord.ApplyCmd(ctx, "host.set_online", "", getAuth(ctx).Actor, map[string]any{"host_id": p.HostID, "online": false})
	}
	log.Printf("[worker] unregistered reverse_hc host: id=%s (offline)", p.HostID)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "online": false})
}

func (s *Server) handleClusterRemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	if !s.requireClusterAdmin(w, r) {
		return
	}
	if s.ensureLeaderOrForward(w, r) {
		return
	}
	var p struct {
		NodeID string `json:"node_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.NodeID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "node_id required"})
		return
	}
	if err := s.Coord.Applier.RemovePeer(r.Context(), p.NodeID); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"removed": p.NodeID, "cluster_status": s.Coord.Applier.Status()})
}

func (s *Server) handleClusterTransferLeader(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	if !s.requireClusterAdmin(w, r) {
		return
	}
	if s.ensureLeaderOrForward(w, r) {
		return
	}
	if err := s.Coord.Applier.TransferLeadership(); err != nil {
		log.Printf("[cluster] manual leader transfer failed: %v", err)
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
		return
	}
	log.Printf("[cluster] manual leader transfer triggered by %s", getAuth(r.Context()).Actor)
	writeJSON(w, http.StatusOK, map[string]any{"transferred": true})
}

func (s *Server) handleSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET required"})
		return
	}
	q := r.URL.Query()
	allowStale := q.Get("stale") == "true" || q.Get("stale") == "1"
	if !allowStale && !s.Coord.Applier.IsLeader() {
		st := s.Coord.Applier.Status()
		if st.LeaderHTTPURL != "" && r.Header.Get("X-Cohere-Forwarded") == "" {
			if strings.HasPrefix(r.URL.Path, "/v1/cluster/") {
		log.Printf("[cluster] forwarding %s %s from %s -> leader %s", r.Method, r.URL.Path, r.RemoteAddr, st.LeaderHTTPURL)
	}
	s.proxyToLeader(w, r, st.LeaderHTTPURL)
			return
		}
		// No quorum leader: serve local read-only snapshot with cluster_status so UI displays degraded read-only banner.
	}

	limit, _ := strconv.Atoi(q.Get("limit"))
	offset, _ := strconv.Atoi(q.Get("offset"))
	snap, err := s.Coord.Store.BuildSnapshot(r.Context(), q.Get("project"), limit, offset)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	cst := s.Coord.Applier.Status()
	writeJSON(w, http.StatusOK, SnapshotResponse{
		Snapshot:      snap,
		ClusterStatus: &cst,
	})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET required"})
		return
	}
	q := r.URL.Query()
	allowStale := q.Get("stale") == "true" || q.Get("stale") == "1"
	if !allowStale && !s.Coord.Applier.IsLeader() {
		st := s.Coord.Applier.Status()
		if st.LeaderHTTPURL != "" && r.Header.Get("X-Cohere-Forwarded") == "" {
			if strings.HasPrefix(r.URL.Path, "/v1/cluster/") {
		log.Printf("[cluster] forwarding %s %s from %s -> leader %s", r.Method, r.URL.Path, r.RemoteAddr, st.LeaderHTTPURL)
	}
	s.proxyToLeader(w, r, st.LeaderHTTPURL)
			return
		}
	}

	since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	evs, err := s.Coord.Store.ListEventsSince(r.Context(), since, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	latest, _ := s.Coord.Store.LatestEventSeq(r.Context())
	cst := s.Coord.Applier.Status()
	writeJSON(w, http.StatusOK, EventsResponse{
		Events:        evs,
		LatestSeq:     latest,
		ClusterStatus: &cst,
	})
}

func (s *Server) handlePanels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET required"})
		return
	}
	if !s.Coord.Applier.IsLeader() {
		st := s.Coord.Applier.Status()
		if st.LeaderHTTPURL != "" && r.Header.Get("X-Cohere-Forwarded") == "" {
			if strings.HasPrefix(r.URL.Path, "/v1/cluster/") {
		log.Printf("[cluster] forwarding %s %s from %s -> leader %s", r.Method, r.URL.Path, r.RemoteAddr, st.LeaderHTTPURL)
	}
	s.proxyToLeader(w, r, st.LeaderHTTPURL)
			return
		}
	}
	q := r.URL.Query()
	includeFinished := q.Get("all") == "true" || q.Get("all") == "1"
	res, err := s.Coord.ListPanels(r.Context(), q.Get("host"), includeFinished)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	cst := s.Coord.Applier.Status()
	writeJSON(w, http.StatusOK, PanelsResponse{
		PanelListResult: res,
		ClusterStatus:   &cst,
	})
}

func (s *Server) handlePanelCalls(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET required"})
		return
	}
	if !s.Coord.Applier.IsLeader() {
		st := s.Coord.Applier.Status()
		if st.LeaderHTTPURL != "" && r.Header.Get("X-Cohere-Forwarded") == "" {
			if strings.HasPrefix(r.URL.Path, "/v1/cluster/") {
		log.Printf("[cluster] forwarding %s %s from %s -> leader %s", r.Method, r.URL.Path, r.RemoteAddr, st.LeaderHTTPURL)
	}
	s.proxyToLeader(w, r, st.LeaderHTTPURL)
			return
		}
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id != "" {
		pc, err := s.Coord.Store.GetPanelCall(r.Context(), id)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
				return
			}
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, pc)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	calls, err := s.Coord.Store.ListPanelCalls(r.Context(), limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	if calls == nil {
		calls = []domain.PanelCall{}
	}
	writeJSON(w, http.StatusOK, calls)
}

func (s *Server) handlePanelCallStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET required"})
		return
	}
	if !s.Coord.Applier.IsLeader() {
		st := s.Coord.Applier.Status()
		if st.LeaderHTTPURL != "" && r.Header.Get("X-Cohere-Forwarded") == "" {
			s.proxyToLeader(w, r, st.LeaderHTTPURL)
			return
		}
	}
	id := strings.TrimSpace(r.URL.Query().Get("id"))
	if id == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "id query parameter is required"})
		return
	}
	includeTail := r.URL.Query().Get("tail") != "false"
	view, err := s.Coord.GetPanelCallStatus(r.Context(), id, includeTail)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handlePanelCallsWait(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	if !s.Coord.Applier.IsLeader() {
		st := s.Coord.Applier.Status()
		if st.LeaderHTTPURL != "" && r.Header.Get("X-Cohere-Forwarded") == "" {
			s.proxyToLeader(w, r, st.LeaderHTTPURL)
			return
		}
	}
	var req WaitPanelCallsRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON: " + err.Error()})
		return
	}
	res, err := s.Coord.WaitPanelCalls(r.Context(), req)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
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

// agentAllowedActions strictly limits what an agent token can invoke:
// human approval / transfer / policy / cluster-admin red lines remain strictly forbidden,
// while safe sub-agent panel coordination is permitted with guardrails (no force bypass, cohere.panel scope on kill).
var agentAllowedActions = map[string]bool{
	"goal.create":       true,
	"plan.create":       true,
	"panel.spawn":       true,
	"panel.exec":        true,
	"panel.rename":      true,
	"panel.read":        true,
	"panel.send":        true,
	"panel.handoff":     true,
	"panel.call":        true,
	"panel.reply":       true,
	"panel.call_cancel": true,
	"panel.interrupt":   true,
	"panel.kill":        true,
}

func (s *Server) handleCommand(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	if s.ensureLeaderOrForward(w, r) {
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

	case "host.add_ssh":
		var p struct {
			SSHTarget      string                  `json:"ssh_target"`
			SSHPort        int                     `json:"ssh_port"`
			Name           string                  `json:"name"`
			HCBinary       string                  `json:"hc_binary"`
			HCSession      string                  `json:"hc_session"`
			Ephemeral      bool                    `json:"ephemeral"`
			ScheduleMode   domain.HostScheduleMode `json:"schedule_mode"`
			TotalResources domain.ResourceSpec     `json:"total_resources"`
			AvailableTools []string                `json:"available_tools"`
			AllowedModels  []string                `json:"allowed_models"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || strings.TrimSpace(p.SSHTarget) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "ssh_target is required"})
			return
		}
		if p.SSHPort < 0 || p.SSHPort > 65535 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "ssh_port must be between 0 and 65535"})
			return
		}
		if !isValidScheduleMode(p.ScheduleMode) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid schedule_mode (normal|overflow|manual_only)"})
			return
		}
		dest, sshPort := transport.ParseSSHTarget(p.SSHTarget, p.SSHPort)
		if sshPort == 0 {
			sshPort = s.lookupPeerSSHPort(ctx, dest)
		}
		id, err := s.Coord.Transport.ProbeHost(ctx, transport.HostTarget{
			TransportMode: "ssh_hc",
			SSHTarget:     dest,
			SSHPort:       sshPort,
			HCBinary:      p.HCBinary,
			HCSession:     p.HCSession,
			Ephemeral:     p.Ephemeral,
		})
		if err != nil || id.CoreID == "" {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": fmt.Sprintf("probe ssh host %s failed: %v", p.SSHTarget, err)})
			return
		}
		existing, gErr := s.Coord.Store.GetHost(ctx, id.CoreID)
		hasExisting := gErr == nil
		name := strings.TrimSpace(p.Name)
		if name == "" && hasExisting && strings.TrimSpace(existing.Name) != "" {
			name = existing.Name
		}
		if name == "" {
			name = id.CoreName
		}
		if name == "" {
			name = dest
		}
		resSpec := p.TotalResources
		if resSpec.Slots <= 0 {
			resSpec.Slots = 2
		}
		ephemeral := p.Ephemeral
		if !ephemeral && hasExisting && existing.Ephemeral {
			ephemeral = true
		}
		schedMode := p.ScheduleMode
		if schedMode == "" && hasExisting {
			schedMode = existing.ScheduleMode
		}
		if schedMode == "" {
			if ephemeral {
				schedMode = domain.HostScheduleOverflow
			} else {
				schedMode = domain.HostScheduleNormal
			}
		}
		h := domain.Host{
			ID:                      id.CoreID,
			Name:                    name,
			TransportMode:           "ssh_hc",
			SSHTarget:               dest,
			SSHPort:                 sshPort,
			HCBinary:                p.HCBinary,
			HCSession:               p.HCSession,
			Ephemeral:               ephemeral,
			ScheduleMode:            schedMode,
			Generation:              id.Generation,
			Online:                  true,
			KeepsRunningAfterLogout: id.KeepsRunningAfterLogout,
			LogoutLingerUser:        id.LogoutLingerUser,
			HCVersion:               id.HCVersion,
			TotalResources:          resSpec,
			AvailableTools:          p.AvailableTools,
			AllowedModels:           p.AllowedModels,
			LastSeenAt:              time.Now().UTC(),
		}
		res := s.Coord.ApplyCmd(ctx, "host.upsert", req.CommandID, auth.Actor, h)
		s.writeApply(w, req, res)
		if res.Err == nil {
			log.Printf("[host] added ssh host: id=%s name=%s target=%s ssh_port=%d ephemeral=%t schedule_mode=%s", h.ID, h.Name, h.SSHTarget, h.SSHPort, h.Ephemeral, h.ScheduleMode)
			s.Coord.Wake()
		}
		return

	case "host.configure":
		var p struct {
			HostID         string                  `json:"host_id"`
			Name           string                  `json:"name"`
			HCMachineName  string                  `json:"hc_machine_name"`
			TransportMode  string                  `json:"transport_mode"`
			SSHTarget      string                  `json:"ssh_target"`
			SSHPort        *int                    `json:"ssh_port"`
			HCBinary       string                  `json:"hc_binary"`
			HCSession      string                  `json:"hc_session"`
			Ephemeral      *bool                   `json:"ephemeral"`
			ScheduleMode   domain.HostScheduleMode `json:"schedule_mode"`
			Online         *bool                   `json:"online"`
			TotalResources domain.ResourceSpec     `json:"total_resources"`
			AvailableTools []string                `json:"available_tools"`
			AllowedModels  []string                `json:"allowed_models"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.HostID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid host.configure payload"})
			return
		}
		if !isValidScheduleMode(p.ScheduleMode) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid schedule_mode (normal|overflow|manual_only)"})
			return
		}
		h, err := s.Coord.Store.GetHost(ctx, p.HostID)
		if errors.Is(err, store.ErrNotFound) {
			h = domain.Host{ID: p.HostID, Name: p.Name, HCMachineName: p.HCMachineName, Online: true}
		} else if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if trimmedName := strings.TrimSpace(p.Name); trimmedName != "" {
			h.Name = trimmedName
		}
		if p.HCMachineName != "" {
			h.HCMachineName = p.HCMachineName
		}
		if p.TransportMode != "" {
			h.TransportMode = p.TransportMode
		}
		if p.SSHTarget != "" {
			explicitPort := 0
			if p.SSHPort != nil {
				explicitPort = *p.SSHPort
			}
			dest, parsedPort := transport.ParseSSHTarget(p.SSHTarget, explicitPort)
			h.SSHTarget = dest
			if parsedPort > 0 {
				h.SSHPort = parsedPort
			}
		}
		if p.SSHPort != nil {
			if *p.SSHPort < 0 || *p.SSHPort > 65535 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "ssh_port must be between 0 and 65535"})
				return
			}
			h.SSHPort = *p.SSHPort
		}
		if p.HCBinary != "" {
			h.HCBinary = p.HCBinary
		}
		if p.HCSession != "" {
			h.HCSession = p.HCSession
		}
		if p.Ephemeral != nil {
			h.Ephemeral = *p.Ephemeral
			if !*p.Ephemeral && p.ScheduleMode == "" && h.ScheduleMode == domain.HostScheduleOverflow {
				h.ScheduleMode = domain.HostScheduleNormal
			}
		}
		if p.ScheduleMode != "" {
			h.ScheduleMode = p.ScheduleMode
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
		res := s.Coord.ApplyCmd(ctx, "host.upsert", req.CommandID, auth.Actor, h)
		s.writeApply(w, req, res)
		if res.Err == nil {
			log.Printf("[host] configured host: id=%s name=%s transport=%s target=%s ssh_port=%d ephemeral=%t schedule_mode=%s", h.ID, h.Name, h.TransportMode, h.SSHTarget, h.SSHPort, h.Ephemeral, h.ScheduleMode)
			s.Coord.Wake()
		}
		return

	case "domain.create":
		var p domain.StorageDomain
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.ID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid domain.create payload"})
			return
		}
		s.writeApply(w, req, s.Coord.ApplyCmd(ctx, "domain.create", req.CommandID, auth.Actor, p))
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
		res, err := s.Coord.Transport.VerifyMount(ctx, transport.TargetFromHost(host), p, nil)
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
		ar := s.Coord.ApplyCmd(ctx, "mount.upsert", req.CommandID, auth.Actor, p)
		s.writeApply(w, req, ar)
		if ar.Err == nil {
			s.Coord.Wake()
		}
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
		res, err := s.Coord.Transport.VerifyMount(ctx, transport.TargetFromHost(host), m, nil)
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
		_ = s.Coord.ApplyCmd(ctx, "mount.upsert", req.CommandID, auth.Actor, m)
		b, _ := json.Marshal(res)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "project.create":
		var p domain.Project
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.Name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid project.create payload"})
			return
		}
		s.writeApply(w, req, s.Coord.ApplyCmd(ctx, "project.create", req.CommandID, auth.Actor, p))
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
		s.writeApply(w, req, s.Coord.ApplyCmd(ctx, "project.update_policy", req.CommandID, auth.Actor, p))
		return

	case "goal.create":
		var p domain.Goal
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.ProjectID == "" || p.Title == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid goal.create payload"})
			return
		}
		s.writeApply(w, req, s.Coord.ApplyCmd(ctx, "goal.create", req.CommandID, auth.Actor, p))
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
		s.writeApply(w, req, s.Coord.ApplyCmd(ctx, "plan.create", req.CommandID, auth.Actor, p))
		return

	case "plan.approve":
		var p struct {
			ApprovalID string `json:"approval_id"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || p.ApprovalID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "approval_id required"})
			return
		}
		res := s.Coord.ApplyCmd(ctx, "plan.approve", req.CommandID, auth.Actor, p)
		s.writeApply(w, req, res)
		if res.Err == nil {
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
		res := s.Coord.ApplyCmd(ctx, "busy_exception.approve", req.CommandID, auth.Actor, map[string]any{
			"approval_id":       p.ApprovalID,
			"host_id":           p.HostID,
			"requires_transfer": reqTransfer,
		})
		if res.Err == nil && !reqTransfer && !res.Replayed {
			var body struct {
				Attempt domain.Attempt `json:"attempt"`
			}
			_ = json.Unmarshal(res.Result, &body)
			if body.Attempt.ID != "" {
				go func(attID string) {
					_ = s.Coord.Runner.LaunchAttempt(context.Background(), attID, nil)
				}(body.Attempt.ID)
			}
		}
		s.writeApply(w, req, res)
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
		res := s.Coord.ApplyCmd(ctx, "transfer.approve", req.CommandID, auth.Actor, map[string]any{"approval_id": p.ApprovalID})
		if res.Err == nil && p.ExecuteNow && !res.Replayed {
			var body struct {
				TransferID string `json:"transfer_id"`
			}
			_ = json.Unmarshal(res.Result, &body)
			if body.TransferID != "" {
				if exErr := s.Coord.Transfer.ExecuteTransfer(ctx, body.TransferID); exErr != nil {
					writeJSON(w, http.StatusBadGateway, map[string]any{"error": exErr.Error()})
					return
				}
			}
		}
		s.writeApply(w, req, res)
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
		if tr.Direction == domain.TransferIn {
			task, err := s.Coord.Store.GetTask(ctx, tr.TaskID)
			if err == nil && task.Status == domain.TaskTransferring {
				claimRes := s.Coord.ApplyCmd(ctx, "task.claim_dispatch", req.CommandID+"_claim", auth.Actor, map[string]any{
					"task_id":                   task.ID,
					"expected_dispatch_version": task.DispatchVersion,
					"host_id":                   tr.TargetHostID,
					"is_exception":              true,
					"exception_approval_id":     task.ExceptionApprovalID,
				})
				if claimRes.Err == nil {
					var att domain.Attempt
					_ = json.Unmarshal(claimRes.Result, &att)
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
			_ = s.Coord.ApplyCmd(ctx, "transfer.complete_out", req.CommandID+"_out", auth.Actor, map[string]any{
				"task_id":    tr.TaskID,
				"attempt_id": tr.AttemptID,
				"artifacts":  updated,
			})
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
		res := s.Coord.ApplyCmd(ctx, "artifact.review", req.CommandID, auth.Actor, p)
		s.writeApply(w, req, res)
		if res.Err == nil {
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
		res := s.Coord.ApplyCmd(ctx, "approval.reject", req.CommandID, auth.Actor, p)
		s.writeApply(w, req, res)
		if res.Err == nil {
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
		res := s.Coord.ApplyCmd(ctx, "task.cancel_begin", req.CommandID, auth.Actor, p)
		if res.Err == nil && !res.Replayed {
			var body struct {
				AttemptID       string `json:"attempt_id"`
				HostID          string `json:"host_id"`
				TerminalAddress string `json:"terminal_address"`
				CancelConfirmed bool   `json:"cancel_confirmed"`
			}
			_ = json.Unmarshal(res.Result, &body)
			if body.AttemptID != "" && !body.CancelConfirmed && body.TerminalAddress != "" {
				if host, err := s.Coord.Store.GetHost(ctx, body.HostID); err == nil {
					target := transport.TargetFromHost(host)
					_ = s.Coord.Transport.InterruptTerminal(ctx, target, body.TerminalAddress)
					if err := s.Coord.Transport.KillTerminal(ctx, target, body.TerminalAddress); err == nil {
						_ = s.Coord.ApplyCmd(ctx, "attempt.confirm_cancel", req.CommandID+"_confirm", auth.Actor, map[string]string{"attempt_id": body.AttemptID})
					}
				}
			}
		}
		s.writeApply(w, req, res)
		if res.Err == nil {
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
		res := s.Coord.ApplyCmd(ctx, "task.resolve_unknown", req.CommandID, auth.Actor, p)
		s.writeApply(w, req, res)
		if res.Err == nil {
			s.Coord.Wake()
		}
		return

	case "panel.spawn":
		var p SpawnPanelRequest
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid panel.spawn payload: " + err.Error()})
			return
		}
		if p.Labels == nil {
			p.Labels = map[string]string{}
		}
		if p.Labels["cohere.created_by"] == "" {
			p.Labels["cohere.created_by"] = auth.Actor
		}
		p.Labels["cohere.created_role"] = string(auth.Role)
		info, err := s.Coord.SpawnPanel(ctx, p)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(info)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "panel.exec":
		var p ExecPanelRequest
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid panel.exec payload: " + err.Error()})
			return
		}
		res, err := s.Coord.ExecPanel(ctx, p)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(res)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "panel.rename":
		var p struct {
			HostID   string `json:"host_id"`
			Terminal string `json:"terminal"`
			Name     string `json:"name"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || strings.TrimSpace(p.Terminal) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "terminal is required"})
			return
		}
		if auth.Role == domain.RoleAgent {
			host, hErr := s.Coord.resolveHost(ctx, p.HostID)
			if hErr != nil {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": hErr.Error()})
				return
			}
			if ti, gErr := s.Coord.Transport.GetTerminal(ctx, transport.TargetFromHost(host), p.Terminal); gErr != nil || ti.Labels["cohere.panel"] != "1" {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error":  "agent_panel_scope_forbidden",
					"detail": "agents may only rename cohere-managed sub-agent panels (label cohere.panel=1)",
				})
				return
			}
		}
		out, err := s.Coord.RenamePanel(ctx, p.HostID, p.Terminal, p.Name)
		if err != nil {
			code := http.StatusBadGateway
			if strings.Contains(err.Error(), "already finished") {
				code = http.StatusConflict
			}
			writeJSON(w, code, map[string]any{"error": err.Error()})
			return
		}
		log.Printf("[panel] renamed host=%v terminal=%v name=%q by=%s", out["host_id"], out["terminal"], out["name"], auth.Actor)
		b, _ := json.Marshal(out)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "panel.read":
		var p struct {
			HostID   string `json:"host_id"`
			Terminal string `json:"terminal"`
			Lines    int    `json:"lines"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || strings.TrimSpace(p.Terminal) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "terminal is required"})
			return
		}
		out, err := s.Coord.ReadPanel(ctx, p.HostID, p.Terminal, p.Lines)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(out)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "panel.send":
		var p SendPanelRequest
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid panel.send payload: " + err.Error()})
			return
		}
		if auth.Role == domain.RoleAgent && p.Force {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":  "agent_force_forbidden",
				"detail": "agents cannot use force=true to bypass a blocked permission prompt",
			})
			return
		}
		out, err := s.Coord.SendPanel(ctx, p)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(out)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "panel.handoff":
		var p HandoffPanelRequest
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid panel.handoff payload: " + err.Error()})
			return
		}
		if auth.Role == domain.RoleAgent && p.Force {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":  "agent_force_forbidden",
				"detail": "agents cannot use force=true to bypass a blocked permission prompt",
			})
			return
		}
		out, err := s.Coord.HandoffPanel(ctx, p)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(out)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "panel.call":
		var p CallPanelRequest
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid panel.call payload: " + err.Error()})
			return
		}
		if auth.Role == domain.RoleAgent && p.Force {
			writeJSON(w, http.StatusForbidden, map[string]any{
				"error":  "agent_force_forbidden",
				"detail": "agents cannot use force=true to bypass a blocked permission prompt",
			})
			return
		}
		call, err := s.Coord.CallPanel(ctx, req.CommandID, auth.Actor, p)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(call)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "panel.reply":
		var p ReplyPanelCallRequest
		if err := json.Unmarshal(req.Payload, &p); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid panel.reply payload: " + err.Error()})
			return
		}
		updated, err := s.Coord.ReplyPanelCall(ctx, req.CommandID, auth.Actor, p)
		if err != nil {
			status := http.StatusBadGateway
			if errors.Is(err, store.ErrNotFound) {
				status = http.StatusNotFound
			}
			writeJSON(w, status, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(updated)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "panel.call_cancel":
		var p struct {
			CallID     string `json:"call_id"`
			KillTarget bool   `json:"kill_target"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || strings.TrimSpace(p.CallID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "call_id is required"})
			return
		}
		updated, err := s.Coord.CancelPanelCall(ctx, req.CommandID, auth.Actor, p.CallID, p.KillTarget)
		if err != nil {
			writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(updated)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "panel.call_delete":
		var p struct {
			CallID     string `json:"call_id"`
			KillTarget bool   `json:"kill_target"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || strings.TrimSpace(p.CallID) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "call_id is required"})
			return
		}
		deleted, err := s.Coord.DeletePanelCall(ctx, req.CommandID, auth.Actor, p.CallID, p.KillTarget)
		if err != nil {
			status := http.StatusConflict
			if errors.Is(err, store.ErrNotFound) {
				status = http.StatusNotFound
			}
			writeJSON(w, status, map[string]any{"error": err.Error()})
			return
		}
		b, _ := json.Marshal(deleted)
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: b})
		return

	case "panel.interrupt":
		var p struct {
			HostID   string `json:"host_id"`
			Terminal string `json:"terminal"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || strings.TrimSpace(p.Terminal) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "terminal is required"})
			return
		}
		host, err := s.Coord.resolveHost(ctx, p.HostID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		target := transport.TargetFromHost(host)
		if auth.Role == domain.RoleAgent {
			if ti, gErr := s.Coord.Transport.GetTerminal(ctx, target, p.Terminal); gErr != nil || ti.Labels["cohere.panel"] != "1" {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error":  "agent_panel_scope_forbidden",
					"detail": "agents may only interrupt cohere-managed sub-agent panels (label cohere.panel=1)",
				})
				return
			}
		}
		if err := s.Coord.Transport.InterruptTerminal(ctx, target, p.Terminal); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: json.RawMessage(`{"ok":true}`)})
		return

	case "panel.kill":
		var p struct {
			HostID   string `json:"host_id"`
			Terminal string `json:"terminal"`
		}
		if err := json.Unmarshal(req.Payload, &p); err != nil || strings.TrimSpace(p.Terminal) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "terminal is required"})
			return
		}
		host, err := s.Coord.resolveHost(ctx, p.HostID)
		if err != nil {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": err.Error()})
			return
		}
		target := transport.TargetFromHost(host)
		if auth.Role == domain.RoleAgent {
			if ti, gErr := s.Coord.Transport.GetTerminal(ctx, target, p.Terminal); gErr != nil || ti.Labels["cohere.panel"] != "1" {
				writeJSON(w, http.StatusForbidden, map[string]any{
					"error":  "agent_panel_scope_forbidden",
					"detail": "agents may only terminate cohere-managed sub-agent panels (label cohere.panel=1)",
				})
				return
			}
		}
		if err := s.Coord.Transport.KillTerminal(ctx, target, p.Terminal); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, CommandResponse{CommandID: req.CommandID, Action: req.Action, Result: json.RawMessage(`{"ok":true}`)})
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

func (s *Server) lookupPeerSSHPort(ctx context.Context, sshDest string) int {
	hostOnly := strings.TrimSpace(sshDest)
	if at := strings.LastIndex(hostOnly, "@"); at >= 0 {
		hostOnly = hostOnly[at+1:]
	}
	hostOnly = strings.Trim(hostOnly, "[]")
	if hostOnly == "" {
		return 0
	}
	peers, err := s.Coord.Store.ListClusterPeers(ctx)
	if err != nil {
		return 0
	}
	for _, peer := range peers {
		if peer.SSHPort <= 0 {
			continue
		}
		if strings.EqualFold(peer.NodeID, hostOnly) {
			return peer.SSHPort
		}
		if peer.HTTPURL != "" {
			if u, uErr := url.Parse(peer.HTTPURL); uErr == nil && strings.EqualFold(u.Hostname(), hostOnly) {
				return peer.SSHPort
			}
		}
		if peer.RaftAddr != "" {
			if rh, _, sErr := net.SplitHostPort(peer.RaftAddr); sErr == nil && strings.EqualFold(rh, hostOnly) {
				return peer.SSHPort
			}
		}
	}
	return 0
}

func (s *Server) writeApply(w http.ResponseWriter, req CommandRequest, res cluster.ApplyResult) {
	if res.Err != nil {
		code := res.StatusCode
		if code == 0 {
			code = http.StatusInternalServerError
		}
		writeJSON(w, code, map[string]any{"error": res.Err.Error()})
		return
	}
	code := res.StatusCode
	if code == 0 {
		code = http.StatusOK
	}
	writeJSON(w, code, CommandResponse{
		CommandID: req.CommandID,
		Action:    req.Action,
		Replayed:  res.Replayed,
		Result:    res.Result,
	})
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
