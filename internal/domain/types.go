package domain

import "time"

// Role distinguishes human operators from automated agents.
type Role string

const (
	RoleHuman Role = "human"
	RoleAgent Role = "agent"
)

// TaskStatus models the complete task lifecycle including the Ramulus-inspired `unknown` safety lock.
type TaskStatus string

const (
	TaskPendingApproval         TaskStatus = "pending_approval"
	TaskWaitingDeps             TaskStatus = "waiting_deps"
	TaskQueued                  TaskStatus = "queued"
	TaskWaitingBusy             TaskStatus = "waiting_busy"
	TaskWaitingTransferApproval TaskStatus = "waiting_transfer_approval"
	TaskTransferring            TaskStatus = "transferring"
	TaskRunning                 TaskStatus = "running"
	TaskWaitingHuman            TaskStatus = "waiting_human"
	TaskUnknown                 TaskStatus = "unknown"
	TaskVerifying               TaskStatus = "verifying"
	TaskWaitingOutputTransfer   TaskStatus = "waiting_output_transfer"
	TaskAwaitingReview          TaskStatus = "awaiting_review"
	TaskDone                    TaskStatus = "done"
	TaskFailed                  TaskStatus = "failed"
	TaskCanceling               TaskStatus = "canceling"
	TaskCanceled                TaskStatus = "canceled"
)

// WaitReason provides exact scheduling blockage diagnostics (never faking "busy").
type WaitReason string

const (
	WaitNone                     WaitReason = ""
	WaitNoMountMapping           WaitReason = "no_mount_mapping"
	WaitAllHostsOffline          WaitReason = "all_hosts_offline"
	WaitMissingTool              WaitReason = "missing_tool"
	WaitModelPolicyDenied        WaitReason = "model_policy_denied"
	WaitInsufficientCapacity     WaitReason = "insufficient_capacity"
	WaitBusyAllEligible          WaitReason = "busy_all_eligible"
	WaitAwaitingDeps             WaitReason = "awaiting_deps"
	WaitAwaitingPlanApproval     WaitReason = "awaiting_plan_approval"
	WaitAwaitingTransferApproval WaitReason = "awaiting_transfer_approval"
	WaitUnknownLocked            WaitReason = "unknown_locked"
)

// ApprovalType classifies explicit human gates.
type ApprovalType string

const (
	ApprovalPlan           ApprovalType = "plan"
	ApprovalBusyException  ApprovalType = "busy_exception"
	ApprovalTransferIn     ApprovalType = "transfer_in"
	ApprovalTransferOut    ApprovalType = "transfer_out"
	ApprovalArtifactReview ApprovalType = "artifact_review"
	ApprovalUnknownResolve ApprovalType = "unknown_resolve"
)

// ApprovalStatus represents the lifecycle of an approval card.
type ApprovalStatus string

const (
	ApprovalPending     ApprovalStatus = "pending"
	ApprovalApproved    ApprovalStatus = "approved"
	ApprovalRejected    ApprovalStatus = "rejected"
	ApprovalExpired     ApprovalStatus = "expired"
	ApprovalSuperseded  ApprovalStatus = "superseded"
	ApprovalInvalidated ApprovalStatus = "invalidated"
)

// TransferDirection indicates inbound staging or outbound artifact return.
type TransferDirection string

const (
	TransferIn  TransferDirection = "in"
	TransferOut TransferDirection = "out"
)

// TransferStatus tracks cross-domain staged file movement.
type TransferStatus string

const (
	TransferPendingApproval TransferStatus = "pending_approval"
	TransferApproved        TransferStatus = "approved"
	TransferInProgress      TransferStatus = "transferring"
	TransferCompleted       TransferStatus = "completed"
	TransferFailed          TransferStatus = "failed"
	TransferExpired         TransferStatus = "expired"
	TransferCanceled        TransferStatus = "canceled"
	TransferInvalidated     TransferStatus = "invalidated"
)

// AttemptStatus tracks an individual execution attempt on a host.
type AttemptStatus string

const (
	AttemptStarting     AttemptStatus = "starting"
	AttemptRunning      AttemptStatus = "running"
	AttemptWaitingHuman AttemptStatus = "waiting_human"
	AttemptUnknown      AttemptStatus = "unknown"
	AttemptVerifying    AttemptStatus = "verifying"
	AttemptSucceeded    AttemptStatus = "succeeded"
	AttemptFailed       AttemptStatus = "failed"
	AttemptCanceling    AttemptStatus = "canceling"
	AttemptCanceled     AttemptStatus = "canceled"
)

// ResourceSpec describes capacity on a host or requirements of a task.
type ResourceSpec struct {
	Slots    int `json:"slots"`
	CPU      int `json:"cpu"`
	GPU      int `json:"gpu"`
	MemoryMB int `json:"memory_mb"`
}

// HostScheduleMode controls how an execution host participates in automatic DAG scheduling.
type HostScheduleMode string

const (
	HostScheduleNormal     HostScheduleMode = "normal"
	HostScheduleOverflow   HostScheduleMode = "overflow"
	HostScheduleManualOnly HostScheduleMode = "manual_only"
)

// Host represents a node identified permanently by its hc core.id.
type Host struct {
	ID                      string           `json:"id"` // hc core.id
	Name                    string           `json:"name"`
	HCMachineName           string           `json:"hc_machine_name"`           // empty for coordinator local host
	TransportMode           string           `json:"transport_mode,omitempty"`  // local_hc | hc_machine | ssh_hc | reverse_hc
	SSHTarget               string           `json:"ssh_target,omitempty"`      // e.g. user@node-c.tailnet.ts.net
	SSHPort                 int              `json:"ssh_port,omitempty"`        // optional non-22 SSH port (0 = default/ssh_config)
	HCBinary                string           `json:"hc_binary,omitempty"`       // default "hc"
	HCSession               string           `json:"hc_session,omitempty"`      // optional remote HC_SESSION
	Ephemeral               bool             `json:"ephemeral,omitempty"`       // laptop / intermittent workstation
	ScheduleMode            HostScheduleMode `json:"schedule_mode,omitempty"`   // normal | overflow | manual_only
	Generation              uint32           `json:"generation"`
	Online                  bool             `json:"online"`
	KeepsRunningAfterLogout *bool            `json:"keeps_running_after_logout,omitempty"`
	LogoutLingerUser        string           `json:"logout_linger_user,omitempty"`
	HCVersion               string           `json:"hc_version,omitempty"`
	TotalResources          ResourceSpec     `json:"total_resources"`
	UsedResources           ResourceSpec     `json:"used_resources"`
	AvailableTools          []string         `json:"available_tools"`
	AllowedModels           []string         `json:"allowed_models"` // host-level configured services (never widens project policy)
	LastSeenAt              time.Time        `json:"last_seen_at"`
	CreatedAt               time.Time        `json:"created_at"`
	UpdatedAt               time.Time        `json:"updated_at"`
}

// EffectiveScheduleMode returns the resolved scheduling policy for this host.
func (h Host) EffectiveScheduleMode() HostScheduleMode {
	switch h.ScheduleMode {
	case HostScheduleNormal, HostScheduleOverflow, HostScheduleManualOnly:
		return h.ScheduleMode
	default:
		if h.Ephemeral {
			return HostScheduleOverflow
		}
		return HostScheduleNormal
	}
}

// FreeResources returns remaining available capacity.
func (h Host) FreeResources() ResourceSpec {
	return ResourceSpec{
		Slots:    h.TotalResources.Slots - h.UsedResources.Slots,
		CPU:      h.TotalResources.CPU - h.UsedResources.CPU,
		GPU:      h.TotalResources.GPU - h.UsedResources.GPU,
		MemoryMB: h.TotalResources.MemoryMB - h.UsedResources.MemoryMB,
	}
}

// StorageDomain represents a logical shared (or single-host) storage namespace.
type StorageDomain struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Restricted  bool      `json:"restricted"`
	CreatedAt   time.Time `json:"created_at"`
}

// HostMount maps (domain_id, root_id) to an absolute path on a specific host.
type HostMount struct {
	HostID          string     `json:"host_id"`
	DomainID        string     `json:"domain_id"`
	RootID          string     `json:"root_id"`
	LocalPath       string     `json:"local_path"`
	RWMode          string     `json:"rw_mode"` // "ro" or "rw"
	SentinelRelPath string     `json:"sentinel_relpath,omitempty"`
	SentinelSHA256  string     `json:"sentinel_sha256,omitempty"`
	VerifiedAt      *time.Time `json:"verified_at,omitempty"`
	LastError       string     `json:"last_error,omitempty"`
}

// Project logically aggregates folders/mounts across hosts (no .git required).
type Project struct {
	ID            string    `json:"id"`
	Name          string    `json:"name"`
	Description   string    `json:"description,omitempty"`
	AllowedHosts  []string  `json:"allowed_hosts"`
	AllowedModels []string  `json:"allowed_models"`
	Restricted    bool      `json:"restricted"`
	PolicyVersion int64     `json:"policy_version"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// ProjectMount binds a storage domain root to a project.
type ProjectMount struct {
	ProjectID string `json:"project_id"`
	DomainID  string `json:"domain_id"`
	RootID    string `json:"root_id"`
	Primary   bool   `json:"primary"`
}

// Goal groups versioned execution plans under a project.
type Goal struct {
	ID          string    `json:"id"`
	ProjectID   string    `json:"project_id"`
	Title       string    `json:"title"`
	Description string    `json:"description,omitempty"`
	Status      string    `json:"status"` // draft, active, completed, canceled
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// PlanRevision is an immutable DAG revision for a Goal.
type PlanRevision struct {
	ID            string    `json:"id"`
	GoalID        string    `json:"goal_id"`
	ProjectID     string    `json:"project_id"`
	Revision      int       `json:"revision"`
	Status        string    `json:"status"` // pending_approval, approved, rejected, superseded
	PolicyVersion int64     `json:"policy_version"`
	Summary       string    `json:"summary,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

// TaskInput declares a logical input file/dataset required by a task.
type TaskInput struct {
	URI            string `json:"uri"`                        // domain/root:rel/path
	UpstreamTaskID string `json:"upstream_task_id,omitempty"` // optional producer task
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
	Restricted     bool   `json:"restricted,omitempty"`
	Required       bool   `json:"required"`
}

// TaskOutput declares an expected logical output path produced by a task.
type TaskOutput struct {
	URI        string `json:"uri"` // domain/root:rel/path
	Required   bool   `json:"required"`
	Restricted bool   `json:"restricted,omitempty"`
}

// TaskDep links a task to an upstream dependency within the same PlanRevision.
type TaskDep struct {
	TaskID         string `json:"task_id"`
	UpstreamTaskID string `json:"upstream_task_id"`
}

// Task is a single unit of work in a PlanRevision DAG.
type Task struct {
	ID                  string       `json:"id"`
	PlanRevisionID      string       `json:"plan_revision_id"`
	ProjectID           string       `json:"project_id"`
	Title               string       `json:"title"`
	Command             []string     `json:"command"` // strict argv array (no shell concatenation)
	WorkdirURI          string       `json:"workdir_uri"`
	Inputs              []TaskInput  `json:"inputs"`
	Outputs             []TaskOutput `json:"outputs"`
	RequiredTools       []string     `json:"required_tools,omitempty"`
	Resources           ResourceSpec `json:"resources"`
	ModelService        string       `json:"model_service,omitempty"`
	AllowedHosts        []string     `json:"allowed_hosts,omitempty"` // optional subset of project whitelist
	VerifyCommand       []string     `json:"verify_command,omitempty"`
	RequiresHumanReview bool         `json:"requires_human_review"`
	IdempotentRetryable bool         `json:"idempotent_retryable"`
	Restricted          bool         `json:"restricted"`
	Status              TaskStatus   `json:"status"`
	WaitReason          WaitReason   `json:"wait_reason,omitempty"`
	WaitDetails         string       `json:"wait_details,omitempty"`
	DispatchVersion     int64        `json:"dispatch_version"`
	ActiveEpoch         int64        `json:"active_epoch"`
	ActiveAttemptID     string       `json:"active_attempt_id,omitempty"`
	ExceptionHostID     string       `json:"exception_host_id,omitempty"`
	ExceptionApprovalID string       `json:"exception_approval_id,omitempty"`
	CreatedAt           time.Time    `json:"created_at"`
	UpdatedAt           time.Time    `json:"updated_at"`
}

// Attempt records one concrete execution of a Task on a Host.
type Attempt struct {
	ID                string        `json:"id"`
	TaskID            string        `json:"task_id"`
	PlanRevisionID    string        `json:"plan_revision_id"`
	ProjectID         string        `json:"project_id"`
	HostID            string        `json:"host_id"`
	Epoch             int64         `json:"epoch"`
	LeaderTerm        uint64        `json:"leader_term,omitempty"`
	Status            AttemptStatus `json:"status"`
	PublishRevoked    bool          `json:"publish_revoked"`
	IsException       bool          `json:"is_exception"`
	TerminalAddress   string        `json:"terminal_address,omitempty"`
	StagingDir        string        `json:"staging_dir,omitempty"`
	ExitCode          *int          `json:"exit_code,omitempty"`
	CancelConfirmed   bool          `json:"cancel_confirmed"`
	ErrorMessage      string        `json:"error_message,omitempty"`
	OSCState          string        `json:"osc_state,omitempty"`
	OSCKind           string        `json:"osc_kind,omitempty"`
	OSCMessage        string        `json:"osc_message,omitempty"`
	StartedAt         time.Time     `json:"started_at"`
	FinishedAt        *time.Time    `json:"finished_at,omitempty"`
	UpdatedAt         time.Time     `json:"updated_at"`
}

// ClusterPeer describes one Raft member in a multi-coordinator cluster.
type ClusterPeer struct {
	NodeID   string `json:"node_id"`
	RaftAddr string `json:"raft_addr"`
	HTTPURL  string `json:"http_url,omitempty"`
	SSHPort  int    `json:"ssh_port,omitempty"` // announced local SSH port (0 = default 22 / ssh_config)
	Voter    bool   `json:"voter"`
	Witness  bool   `json:"witness"`
}

// ClusterRTTPolicy governs automatic RTT-based leader selection across a Raft cluster.
// Parameters:
//   - lt_torr: improvement threshold in milliseconds (default 50ms; <=0 disables auto transfer)
//   - lt_times: required consecutive rounds meeting lt_torr (default 2)
//   - lt_timeout_ms: interval between RTT evaluation rounds in milliseconds (default 60000ms = 60s)
// When a later-started node joins or restarts with explicitly set parameters, its named parameters
// override the matching fields in the cluster-wide policy while preserving unset fields.
type ClusterRTTPolicy struct {
	Enabled     bool      `json:"enabled"`
	LTTorrMS    int64     `json:"lt_torr"`       // ms (default 50)
	LTTimes     int       `json:"lt_times"`      // consecutive rounds (default 2)
	LTTimeoutMS int64     `json:"lt_timeout_ms"` // interval in ms (default 60000 = 60s)
	UpdatedBy   string    `json:"updated_by,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
}

// ClusterRTTPolicyPatch carries only explicitly configured fields from a node so
// later-started nodes override ONLY the named parameters they set.
type ClusterRTTPolicyPatch struct {
	LTTorrMS    *int64    `json:"lt_torr,omitempty"`
	LTTimes     *int      `json:"lt_times,omitempty"`
	LTTimeoutMS *int64    `json:"lt_timeout_ms,omitempty"`
	UpdatedBy   string    `json:"updated_by,omitempty"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
}

func (p ClusterRTTPolicyPatch) IsEmpty() bool {
	return p.LTTorrMS == nil && p.LTTimes == nil && p.LTTimeoutMS == nil
}

// DefaultClusterRTTPolicy returns the default policy (lt_torr=50ms, lt_times=2, lt_timeout=60s).
func DefaultClusterRTTPolicy(nodeID string) ClusterRTTPolicy {
	return ClusterRTTPolicy{
		Enabled:     true,
		LTTorrMS:    50,
		LTTimes:     2,
		LTTimeoutMS: 60000,
		UpdatedBy:   nodeID,
		UpdatedAt:   time.Now().UTC(),
	}
}

// HerdrAppPresence tracks an online herdr-app desktop client for Priority-1 RTT evaluation.
type HerdrAppPresence struct {
	ClientID     string           `json:"client_id"`
	ProbeAddr    string           `json:"probe_addr,omitempty"`    // optional direct TCP host:port of herdr-app
	ReportedRTTs map[string]int64 `json:"reported_rtts,omitempty"` // client-measured RTT to each coord node_id (ms)
	LastSeenAt   time.Time        `json:"last_seen_at"`
	ExpiresAt    time.Time        `json:"expires_at"`
}

// PeerRTTReport summarizes a coordinator node's measured latency toward the active priority target set:
//   1. "herdr_app"  — online herdr-app client(s)
//   2. "active_hc"  — average RTT to herdr-core hosts currently running active attempts
//   3. "online_hc"  — average RTT to all online herdr-core hosts
//   4. "none"       — no reachable targets
type PeerRTTReport struct {
	NodeID         string           `json:"node_id"`
	TargetMode     string           `json:"target_mode"` // herdr_app | active_hc | online_hc | none
	EffectiveRTTMS int64            `json:"effective_rtt_ms"`
	TargetRTTs     map[string]int64 `json:"target_rtts,omitempty"`
	MeasuredAt     time.Time        `json:"measured_at,omitempty"`
}

// ClusterStatus summarizes single-node or Raft cluster health for CLI, API, and Herdr Mod.
type ClusterStatus struct {
	Mode          string            `json:"mode"` // "single" or "cluster"
	NodeID        string            `json:"node_id"`
	Role          string            `json:"role"` // "leader", "follower", "candidate", "shutdown", "single"
	Witness       bool              `json:"witness"`
	HasQuorum     bool              `json:"has_quorum"`
	Term          uint64            `json:"term"`
	CommitIndex   uint64            `json:"commit_index"`
	AppliedIndex  uint64            `json:"applied_index"`
	LeaderID      string            `json:"leader_id,omitempty"`
	LeaderRaft    string            `json:"leader_raft,omitempty"`
	LeaderHTTPURL string            `json:"leader_http_url,omitempty"`
	Peers         []ClusterPeer     `json:"peers,omitempty"`
	RTTPolicy     *ClusterRTTPolicy `json:"rtt_policy,omitempty"`
	RTTReport     *PeerRTTReport    `json:"rtt_report,omitempty"`
}

// ArtifactVersion is an immutable, verified output record produced by an Attempt.
type ArtifactVersion struct {
	ID          string    `json:"id"`
	TaskID      string    `json:"task_id"`
	AttemptID   string    `json:"attempt_id"`
	Epoch       int64     `json:"epoch"`
	LogicalURI  string    `json:"logical_uri"`
	HostID      string    `json:"host_id"`
	LocalPath   string    `json:"local_path"`
	SHA256      string    `json:"sha256"`
	SizeBytes   int64     `json:"size_bytes"`
	IsEffective bool      `json:"is_effective"`
	ReviewedBy  string    `json:"reviewed_by,omitempty"`
	Summary     string    `json:"summary,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// Approval represents an Inbox card requiring explicit human confirmation.
type Approval struct {
	ID             string         `json:"id"`
	Type           ApprovalType   `json:"type"`
	Status         ApprovalStatus `json:"status"`
	ProjectID      string         `json:"project_id"`
	PlanRevisionID string         `json:"plan_revision_id,omitempty"`
	TaskID         string         `json:"task_id,omitempty"`
	AttemptID      string         `json:"attempt_id,omitempty"`
	TransferID     string         `json:"transfer_id,omitempty"`
	DedupKey       string         `json:"dedup_key,omitempty"`
	TargetRevision int64          `json:"target_revision"`
	TargetSHA256   string         `json:"target_sha256,omitempty"`
	PolicyVersion  int64          `json:"policy_version"`
	PayloadJSON    string         `json:"payload_json"`
	DecisionJSON   string         `json:"decision_json,omitempty"`
	DecidedBy      string         `json:"decided_by,omitempty"`
	ExpiresAt      *time.Time     `json:"expires_at,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
	UpdatedAt      time.Time      `json:"updated_at"`
}

// Transfer represents an explicitly authorized cross-domain file transfer batch.
type Transfer struct {
	ID             string            `json:"id"`
	Direction      TransferDirection `json:"direction"`
	Status         TransferStatus    `json:"status"`
	ProjectID      string            `json:"project_id"`
	PlanRevisionID string            `json:"plan_revision_id"`
	TaskID         string            `json:"task_id"`
	AttemptID      string            `json:"attempt_id,omitempty"`
	ApprovalID     string            `json:"approval_id,omitempty"`
	SourceHostID   string            `json:"source_host_id"`
	TargetHostID   string            `json:"target_host_id"`
	ManifestSHA256 string            `json:"manifest_sha256"`
	PolicyVersion  int64             `json:"policy_version"`
	TotalBytes     int64             `json:"total_bytes"`
	MovedBytes     int64             `json:"moved_bytes"`
	StagingDir     string            `json:"staging_dir"`
	ExpiresAt      time.Time         `json:"expires_at"`
	Items          []TransferItem    `json:"items,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

// TransferItem describes one concrete file within a Transfer manifest.
type TransferItem struct {
	ID              string `json:"id"`
	TransferID      string `json:"transfer_id"`
	LogicalURI      string `json:"logical_uri"`
	SourceLocalPath string `json:"source_local_path"`
	TargetLocalPath string `json:"target_local_path"`
	StagingPath     string `json:"staging_path"`
	ExpectedSHA256  string `json:"expected_sha256"`
	SizeBytes       int64  `json:"size_bytes"`
	PulledOffset    int64  `json:"pulled_offset"`
	PushedOffset    int64  `json:"pushed_offset"`
	Status          string `json:"status"` // pending, pulling, staged, pushing, verified, cleaned, failed
	ErrorMessage    string `json:"error_message,omitempty"`
}

// CommandReceipt provides idempotency for all client mutating commands.
type CommandReceipt struct {
	CommandID    string    `json:"command_id"`
	Action       string    `json:"action"`
	ActorRole    Role      `json:"actor_role"`
	StatusCode   int       `json:"status_code"`
	ResponseJSON string    `json:"response_json"`
	CreatedAt    time.Time `json:"created_at"`
}

// Event is an append-only monotonically sequenced state change record.
type Event struct {
	Seq         int64     `json:"seq"`
	Type        string    `json:"type"`
	ProjectID   string    `json:"project_id,omitempty"`
	TaskID      string    `json:"task_id,omitempty"`
	AttemptID   string    `json:"attempt_id,omitempty"`
	ApprovalID  string    `json:"approval_id,omitempty"`
	PayloadJSON string    `json:"payload_json"`
	CreatedAt   time.Time `json:"created_at"`
}

// PanelInfo represents a live (or finished) herdr-core terminal/agent panel across any managed host.
type PanelInfo struct {
	HostID        string            `json:"host_id"`
	HostName      string            `json:"host_name"`
	HCMachineName string            `json:"hc_machine_name,omitempty"`
	Address       string            `json:"address"`
	Name          string            `json:"name,omitempty"`
	Title         string            `json:"title,omitempty"`
	State         string            `json:"state"`               // live | finished
	OSCState      string            `json:"osc_state,omitempty"` // idle | working | done | blocked | error
	OSCMessage    string            `json:"osc_message,omitempty"`
	Turn           uint64            `json:"turn,omitempty"`
	Cwd            string            `json:"cwd,omitempty"`
	Argv           []string          `json:"argv,omitempty"`
	ForegroundName string            `json:"foreground_name,omitempty"`
	ForegroundArgv []string          `json:"foreground_argv,omitempty"`
	Labels         map[string]string `json:"labels,omitempty"`
	Parent        string            `json:"parent,omitempty"`
	Online        bool              `json:"online"`
}

// PanelCallStatus tracks an asynchronous cross-panel or same-panel call with optional auto-reply.
type PanelCallStatus string

const (
	PanelCallWaiting      PanelCallStatus = "waiting"
	PanelCallBlocked      PanelCallStatus = "blocked"
	PanelCallPendingReply PanelCallStatus = "pending_reply"
	PanelCallReplied      PanelCallStatus = "replied"
	PanelCallFailed       PanelCallStatus = "failed"
	PanelCallCanceled     PanelCallStatus = "canceled"
)

// PanelCall is a Raft-replicated record of one agent panel calling another (same node or cross-node),
// allowing the active Raft Leader to monitor OSC 7501 status and auto-reply even if herdr-app closes.
type PanelCall struct {
	ID             string          `json:"id"`
	SourceHostID   string          `json:"source_host_id,omitempty"`
	SourceTerminal string          `json:"source_terminal,omitempty"`
	TargetHostID   string          `json:"target_host_id"`
	TargetTerminal string          `json:"target_terminal"`
	Prompt         string          `json:"prompt"`
	AutoReply      bool            `json:"auto_reply"`
	ResultFile     string          `json:"result_file,omitempty"`
	SentTurn       uint64          `json:"sent_turn"`
	Status         PanelCallStatus `json:"status"`
	BlockedMessage string          `json:"blocked_message,omitempty"`
	ReplyText      string          `json:"reply_text,omitempty"`
	ErrorMessage   string          `json:"error_message,omitempty"`
	CreatedBy      string          `json:"created_by,omitempty"`
	CreatedAt      time.Time       `json:"created_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
	CompletedAt    *time.Time      `json:"completed_at,omitempty"`
}

// ValidTaskTransition validates state transitions against the V1 state machine.
func ValidTaskTransition(from, to TaskStatus) bool {
	if from == to {
		return true
	}
	allowed := map[TaskStatus][]TaskStatus{
		TaskPendingApproval:         {TaskWaitingDeps, TaskQueued, TaskCanceled},
		TaskWaitingDeps:             {TaskQueued, TaskCanceled},
		TaskQueued:                  {TaskWaitingBusy, TaskWaitingTransferApproval, TaskRunning, TaskCanceled},
		TaskWaitingBusy:             {TaskQueued, TaskWaitingTransferApproval, TaskRunning, TaskCanceled},
		TaskWaitingTransferApproval: {TaskTransferring, TaskQueued, TaskWaitingBusy, TaskCanceled},
		TaskTransferring:            {TaskRunning, TaskFailed, TaskCanceled},
		TaskRunning:                 {TaskWaitingHuman, TaskUnknown, TaskVerifying, TaskCanceling, TaskFailed},
		TaskWaitingHuman:            {TaskRunning, TaskUnknown, TaskVerifying, TaskCanceling, TaskFailed},
		TaskUnknown:                 {TaskVerifying, TaskFailed, TaskQueued, TaskCanceling, TaskCanceled},
		TaskVerifying:               {TaskWaitingOutputTransfer, TaskAwaitingReview, TaskDone, TaskFailed},
		TaskWaitingOutputTransfer:   {TaskAwaitingReview, TaskDone, TaskFailed, TaskCanceled},
		TaskAwaitingReview:          {TaskDone, TaskFailed},
		TaskCanceling:               {TaskCanceled},
	}
	for _, next := range allowed[from] {
		if next == to {
			return true
		}
	}
	return false
}
