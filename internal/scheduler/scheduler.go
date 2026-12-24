package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
)

// HostDiagnosis explains why a specific host was admitted, busy, or rejected.
type HostDiagnosis struct {
	HostID          string            `json:"host_id"`
	HostName        string            `json:"host_name"`
	InWhitelist     bool              `json:"in_whitelist"`
	Eligible        bool              `json:"eligible"`
	ReadyNow        bool              `json:"ready_now"`
	Reason          domain.WaitReason `json:"reason,omitempty"`
	Detail          string            `json:"detail,omitempty"`
	DirectMounts    int               `json:"direct_mounts"`
	MissingMounts   []string          `json:"missing_mounts,omitempty"`
	FreeSlots       int               `json:"free_slots"`
	FreeGPU         int               `json:"free_gpu"`
	NeedsCrossTrans bool              `json:"needs_cross_domain_transfer"`
	ScheduleTier    int               `json:"schedule_tier,omitempty"` // 0=normal (always-on), 1=overflow (ephemeral)
}

// Evaluation summarizes scheduling candidacy for a single task.
type Evaluation struct {
	TaskID           string            `json:"task_id"`
	ReadyCandidates  []HostDiagnosis   `json:"ready_candidates"`
	BusyEligible     []HostDiagnosis   `json:"busy_eligible"`
	ExceptionOptions []HostDiagnosis   `json:"exception_options"`
	Rejected         []HostDiagnosis   `json:"rejected"`
	WaitReason       domain.WaitReason `json:"wait_reason"`
	Details          string            `json:"details"`
}

// DispatchClaim is produced when the scheduler atomically claims a task for execution.
type DispatchClaim struct {
	Task    domain.Task
	Host    domain.Host
	Attempt domain.Attempt
}

// Scheduler evaluates admission, ranks eligible nodes, manages deduplicated busy Inbox cards,
// and performs CAS dispatch claims (routed through Replicate when running in Raft cluster mode).
type Scheduler struct {
	Store     *store.Store
	Replicate func(ctx context.Context, typ string, payload any) (json.RawMessage, error)
}

func New(st *store.Store) *Scheduler {
	return &Scheduler{Store: st}
}

// EvaluateTask inspects project whitelist, storage domain mounts, tools, model policy, and capacity.
// It NEVER disguises policy/mount/tool/offline failures as "busy".
func (s *Scheduler) EvaluateTask(ctx context.Context, task domain.Task) (Evaluation, error) {
	proj, err := s.Store.GetProject(ctx, task.ProjectID)
	if err != nil {
		return Evaluation{}, err
	}
	hosts, err := s.Store.ListHosts(ctx)
	if err != nil {
		return Evaluation{}, err
	}
	allMounts, err := s.Store.ListHostMounts(ctx, "")
	if err != nil {
		return Evaluation{}, err
	}

	mountsByHost := make(map[string]map[string]domain.HostMount)
	for _, m := range allMounts {
		if mountsByHost[m.HostID] == nil {
			mountsByHost[m.HostID] = make(map[string]domain.HostMount)
		}
		mountsByHost[m.HostID][m.DomainID+"/"+m.RootID] = m
	}

	// Required storage domain roots (inputs + outputs + workdir).
	reqReadRoots := make(map[string]struct{})
	reqWriteRoots := make(map[string]struct{})
	if task.WorkdirURI != "" {
		if u, err := domain.ParseLogicalURI(task.WorkdirURI); err == nil {
			reqReadRoots[u.DomainID+"/"+u.RootID] = struct{}{}
		}
	}
	for _, in := range task.Inputs {
		if u, err := domain.ParseLogicalURI(in.URI); err == nil {
			reqReadRoots[u.DomainID+"/"+u.RootID] = struct{}{}
		}
	}
	for _, out := range task.Outputs {
		if u, err := domain.ParseLogicalURI(out.URI); err == nil {
			reqWriteRoots[u.DomainID+"/"+u.RootID] = struct{}{}
		}
	}

	// Effective whitelist = project.AllowedHosts ∩ task.AllowedHosts (if non-empty).
	whitelist := make(map[string]bool)
	if len(proj.AllowedHosts) > 0 {
		for _, id := range proj.AllowedHosts {
			whitelist[id] = true
		}
	} else {
		for _, h := range hosts {
			whitelist[h.ID] = true
		}
	}
	if len(task.AllowedHosts) > 0 {
		sub := make(map[string]bool)
		for _, id := range task.AllowedHosts {
			if whitelist[id] {
				sub[id] = true
			}
		}
		whitelist = sub
	}

	// Project-level model check first.
	if task.ModelService != "" && len(proj.AllowedModels) > 0 && !containsStr(proj.AllowedModels, task.ModelService) {
		return Evaluation{
			TaskID:     task.ID,
			WaitReason: domain.WaitModelPolicyDenied,
			Details:    fmt.Sprintf("model %q is denied by project policy", task.ModelService),
		}, nil
	}

	eval := Evaluation{TaskID: task.ID}
	need := task.Resources
	if need.Slots <= 0 {
		need.Slots = 1
	}

	reasonCounts := map[domain.WaitReason]int{}
	whitelistedTotal := 0

	for _, h := range hosts {
		inWL := whitelist[h.ID]
		if inWL {
			whitelistedTotal++
		}
		diag := HostDiagnosis{
			HostID:      h.ID,
			HostName:    h.Name,
			InWhitelist: inWL,
			FreeSlots:   h.FreeResources().Slots,
			FreeGPU:     h.FreeResources().GPU,
		}

		// 1. Connectivity
		if !h.Online {
			diag.Reason = domain.WaitAllHostsOffline
			diag.Detail = "host is offline"
			if inWL {
				reasonCounts[diag.Reason]++
				eval.Rejected = append(eval.Rejected, diag)
			}
			continue
		}

		// 2. Tools
		missingTools := missingFrom(task.RequiredTools, h.AvailableTools)
		if len(missingTools) > 0 {
			diag.Reason = domain.WaitMissingTool
			diag.Detail = "missing tools: " + strings.Join(missingTools, ",")
			if inWL {
				reasonCounts[diag.Reason]++
				eval.Rejected = append(eval.Rejected, diag)
			}
			continue
		}

		// 3. Model service policy (never relaxed even for exception hosts!)
		if task.ModelService != "" && len(h.AllowedModels) > 0 && !containsStr(h.AllowedModels, task.ModelService) {
			diag.Reason = domain.WaitModelPolicyDenied
			diag.Detail = fmt.Sprintf("host does not permit model %q", task.ModelService)
			if inWL {
				reasonCounts[diag.Reason]++
				eval.Rejected = append(eval.Rejected, diag)
			}
			continue
		}

		// 4. Total hardware capacity (never relaxed even for exception hosts!)
		if h.TotalResources.Slots < need.Slots || h.TotalResources.CPU < need.CPU ||
			h.TotalResources.GPU < need.GPU || h.TotalResources.MemoryMB < need.MemoryMB {
			diag.Reason = domain.WaitInsufficientCapacity
			diag.Detail = fmt.Sprintf("host total capacity %+v < required %+v", h.TotalResources, need)
			if inWL {
				reasonCounts[diag.Reason]++
				eval.Rejected = append(eval.Rejected, diag)
			}
			continue
		}

		// 5. Storage domain mount check.
		hm := mountsByHost[h.ID]
		var missingMounts []string
		directCount := 0
		for root := range reqReadRoots {
			if _, ok := hm[root]; ok {
				directCount++
			} else {
				missingMounts = append(missingMounts, root+"(ro)")
			}
		}
		for root := range reqWriteRoots {
			if m, ok := hm[root]; ok && m.RWMode == "rw" {
				directCount++
			} else {
				missingMounts = append(missingMounts, root+"(rw)")
			}
		}
		sort.Strings(missingMounts)
		diag.DirectMounts = directCount
		diag.MissingMounts = missingMounts
		diag.NeedsCrossTrans = len(missingMounts) > 0

		free := h.FreeResources()
		hasFree := free.Slots >= need.Slots && free.CPU >= need.CPU && free.GPU >= need.GPU && free.MemoryMB >= need.MemoryMB
		schedMode := h.EffectiveScheduleMode()
		explicitlyTargeted := len(task.AllowedHosts) > 0 && containsStr(task.AllowedHosts, h.ID)

		if schedMode == domain.HostScheduleManualOnly && !explicitlyTargeted {
			diag.Reason = domain.WaitAllHostsOffline
			diag.Detail = "host schedule_mode is manual_only"
			if inWL {
				reasonCounts[diag.Reason]++
				eval.Rejected = append(eval.Rejected, diag)
			}
			if hasFree {
				diag.Eligible = true
				diag.ReadyNow = true
				diag.ScheduleTier = 1
				eval.ExceptionOptions = append(eval.ExceptionOptions, diag)
			}
			continue
		}
		if schedMode == domain.HostScheduleOverflow || (schedMode == domain.HostScheduleManualOnly && explicitlyTargeted) {
			diag.ScheduleTier = 1
		}

		if !inWL {
			// Candidate for one-time human-approved busy exception (only if tools, model, hardware match & free now).
			if hasFree {
				diag.Eligible = true
				diag.ReadyNow = true
				eval.ExceptionOptions = append(eval.ExceptionOptions, diag)
			}
			continue
		}

		// Whitelisted host must have all required mounts for normal (non-exception) dispatch.
		if len(missingMounts) > 0 {
			diag.Reason = domain.WaitNoMountMapping
			diag.Detail = "missing verified mounts: " + strings.Join(missingMounts, ", ")
			reasonCounts[diag.Reason]++
			eval.Rejected = append(eval.Rejected, diag)
			continue
		}

		diag.Eligible = true
		if hasFree {
			diag.ReadyNow = true
			eval.ReadyCandidates = append(eval.ReadyCandidates, diag)
		} else {
			diag.Reason = domain.WaitBusyAllEligible
			diag.Detail = fmt.Sprintf("busy: free slots=%d gpu=%d", free.Slots, free.GPU)
			eval.BusyEligible = append(eval.BusyEligible, diag)
		}
	}

	// Deterministic ranking: always-on normal tier before ephemeral overflow -> more direct mounts -> more free slots -> stable host ID.
	sort.Slice(eval.ReadyCandidates, func(i, j int) bool {
		a, b := eval.ReadyCandidates[i], eval.ReadyCandidates[j]
		if a.ScheduleTier != b.ScheduleTier {
			return a.ScheduleTier < b.ScheduleTier
		}
		if a.DirectMounts != b.DirectMounts {
			return a.DirectMounts > b.DirectMounts
		}
		if a.FreeSlots != b.FreeSlots {
			return a.FreeSlots > b.FreeSlots
		}
		return a.HostID < b.HostID
	})
	sort.Slice(eval.ExceptionOptions, func(i, j int) bool {
		a, b := eval.ExceptionOptions[i], eval.ExceptionOptions[j]
		if a.NeedsCrossTrans != b.NeedsCrossTrans {
			return !a.NeedsCrossTrans // zero-copy same-domain exceptions first
		}
		return a.HostID < b.HostID
	})

	if len(eval.ReadyCandidates) > 0 {
		eval.WaitReason = domain.WaitNone
		return eval, nil
	}
	if len(eval.BusyEligible) > 0 {
		eval.WaitReason = domain.WaitBusyAllEligible
		eval.Details = fmt.Sprintf("%d eligible whitelisted host(s) currently busy", len(eval.BusyEligible))
		return eval, nil
	}

	// Choose exact non-busy blockage reason.
	if whitelistedTotal == 0 {
		eval.WaitReason = domain.WaitAllHostsOffline
		eval.Details = "no whitelisted hosts registered"
		return eval, nil
	}
	priority := []domain.WaitReason{
		domain.WaitNoMountMapping,
		domain.WaitModelPolicyDenied,
		domain.WaitMissingTool,
		domain.WaitInsufficientCapacity,
		domain.WaitAllHostsOffline,
	}
	for _, r := range priority {
		if reasonCounts[r] > 0 {
			eval.WaitReason = r
			var msgs []string
			for _, rej := range eval.Rejected {
				msgs = append(msgs, fmt.Sprintf("%s:%s", rej.HostID, rej.Detail))
			}
			eval.Details = strings.Join(msgs, "; ")
			return eval, nil
		}
	}
	eval.WaitReason = domain.WaitAllHostsOffline
	eval.Details = "no eligible whitelisted host available"
	return eval, nil
}

// Tick scans all queued/waiting_busy tasks, claims ready ones via CAS, or updates exact wait/busy state.
func (s *Scheduler) Tick(ctx context.Context) ([]DispatchClaim, error) {
	tasks, err := s.Store.ListTasks(ctx, "", domain.TaskQueued, domain.TaskWaitingBusy)
	if err != nil {
		return nil, err
	}
	var claims []DispatchClaim
	for _, t := range tasks {
		eval, err := s.EvaluateTask(ctx, t)
		if err != nil {
			return claims, err
		}
		if len(eval.ReadyCandidates) > 0 {
			best := eval.ReadyCandidates[0]
			var att domain.Attempt
			var claimErr error
			if s.Replicate != nil {
				raw, rErr := s.Replicate(ctx, "task.claim_dispatch", map[string]any{
					"task_id":                   t.ID,
					"expected_dispatch_version": t.DispatchVersion,
					"host_id":                   best.HostID,
					"is_exception":              false,
					"exception_approval_id":     "",
				})
				claimErr = rErr
				if rErr == nil {
					_ = json.Unmarshal(raw, &att)
				}
			} else {
				att, claimErr = s.Store.ClaimTaskForDispatchTx(ctx, t.ID, t.DispatchVersion, best.HostID, false, "")
			}
			if claimErr != nil {
				if errors.Is(claimErr, store.ErrConflict) {
					continue // lost CAS race to manual exception or another worker
				}
				return claims, claimErr
			}
			h, err := s.Store.GetHost(ctx, best.HostID)
			if err != nil {
				return claims, err
			}
			tUpdated, _ := s.Store.GetTask(ctx, t.ID)
			claims = append(claims, DispatchClaim{Task: tUpdated, Host: h, Attempt: att})
			continue
		}

		if eval.WaitReason == domain.WaitBusyAllEligible {
			proj, err := s.Store.GetProject(ctx, t.ProjectID)
			if err != nil {
				return claims, err
			}
			busyPayload := map[string]any{
				"task_id":           t.ID,
				"task_title":        t.Title,
				"required":          t.Resources,
				"busy_hosts":        eval.BusyEligible,
				"exception_options": eval.ExceptionOptions,
			}
			var busyErr error
			if s.Replicate != nil {
				_, busyErr = s.Replicate(ctx, "task.mark_waiting_busy", map[string]any{
					"task_id":        t.ID,
					"policy_version": proj.PolicyVersion,
					"payload":        busyPayload,
				})
			} else {
				_, _, busyErr = s.Store.MarkTaskWaitingBusyTx(ctx, t.ID, proj.PolicyVersion, busyPayload)
			}
			if busyErr != nil && !errors.Is(busyErr, store.ErrConflict) {
				return claims, busyErr
			}
			continue
		}

		// Non-busy blockage: record exact diagnostic wait_reason and do NOT create busy_exception card.
		if s.Replicate != nil {
			if _, err := s.Replicate(ctx, "task.mark_blocked", map[string]any{
				"task_id": t.ID,
				"reason":  eval.WaitReason,
				"details": eval.Details,
			}); err != nil {
				return claims, err
			}
		} else if err := s.Store.MarkTaskBlocked(ctx, t.ID, eval.WaitReason, eval.Details); err != nil {
			return claims, err
		}
	}
	return claims, nil
}

func containsStr(slice []string, want string) bool {
	for _, s := range slice {
		if s == want {
			return true
		}
	}
	return false
}

func missingFrom(need, have []string) []string {
	if len(need) == 0 {
		return nil
	}
	set := make(map[string]bool, len(have))
	for _, h := range have {
		set[h] = true
	}
	var missing []string
	for _, n := range need {
		if !set[n] {
			missing = append(missing, n)
		}
	}
	return missing
}
