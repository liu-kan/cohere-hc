package scheduler

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
)

func TestExactWaitReasonsNeverFakeBusy(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sched := New(st)

	_ = st.CreateStorageDomain(ctx, domain.StorageDomain{ID: "lab", Name: "Lab"})
	_ = st.UpsertHost(ctx, domain.Host{
		ID:             "host-b",
		Name:           "node-b",
		Online:         true,
		TotalResources: domain.ResourceSpec{Slots: 1, GPU: 1},
		AvailableTools: []string{"python3"},
		AllowedModels:  []string{"local-llm"},
	})

	proj, _ := st.CreateProject(ctx, domain.Project{
		Name:          "p",
		AllowedHosts:  []string{"host-b"},
		AllowedModels: []string{"local-llm", "claude"},
	})
	goal, _ := st.CreateGoal(ctx, domain.Goal{ProjectID: proj.ID, Title: "diag"})

	// 1. Missing mount -> no_mount_mapping (NOT busy!).
	_, app1, _ := st.CreatePlanRevision(ctx, goal.ID, "v1", []domain.Task{
		{ID: "t-nomount", Title: "No Mount", Command: []string{"python3"}, Inputs: []domain.TaskInput{{URI: "lab/data:in.csv"}}},
	}, nil)
	_, _ = st.ApprovePlanRevisionTx(ctx, "c1", app1.ID, "alice")
	if _, err := sched.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	t1, _ := st.GetTask(ctx, "t-nomount")
	if t1.WaitReason != domain.WaitNoMountMapping || t1.Status == domain.TaskWaitingBusy {
		t.Fatalf("expected no_mount_mapping without busy status, got status=%s reason=%s", t1.Status, t1.WaitReason)
	}
	// No busy_exception card should be created!
	pending, _ := st.ListApprovals(ctx, domain.ApprovalPending)
	if len(pending) != 0 {
		t.Fatalf("expected 0 busy cards for no_mount_mapping, got %d", len(pending))
	}

	// Add mount, test missing_tool, model_policy_denied, insufficient_capacity, all_hosts_offline.
	_ = st.UpsertHostMount(ctx, domain.HostMount{HostID: "host-b", DomainID: "lab", RootID: "data", LocalPath: "/mnt/lab", RWMode: "rw"})

	cases := []struct {
		id         string
		task       domain.Task
		wantReason domain.WaitReason
	}{
		{
			id:         "t-tool",
			task:       domain.Task{ID: "t-tool", Title: "Tool", Command: []string{"codex"}, RequiredTools: []string{"codex"}},
			wantReason: domain.WaitMissingTool,
		},
		{
			id:         "t-model",
			task:       domain.Task{ID: "t-model", Title: "Model", Command: []string{"claude"}, ModelService: "claude"},
			wantReason: domain.WaitModelPolicyDenied,
		},
		{
			id:         "t-cap",
			task:       domain.Task{ID: "t-cap", Title: "GPU", Command: []string{"python3"}, Resources: domain.ResourceSpec{Slots: 1, GPU: 4}},
			wantReason: domain.WaitInsufficientCapacity,
		},
	}
	for _, tc := range cases {
		eval, err := sched.EvaluateTask(ctx, domain.Task{
			ID:            tc.task.ID,
			ProjectID:     proj.ID,
			Title:         tc.task.Title,
			Command:       tc.task.Command,
			RequiredTools: tc.task.RequiredTools,
			ModelService:  tc.task.ModelService,
			Resources:     tc.task.Resources,
		})
		if err != nil {
			t.Fatal(err)
		}
		if eval.WaitReason != tc.wantReason {
			t.Errorf("%s: got reason %s, want %s (details=%s)", tc.id, eval.WaitReason, tc.wantReason, eval.Details)
		}
	}

	// Offline host -> all_hosts_offline.
	_ = st.SetHostOnline(ctx, "host-b", false)
	evalOff, _ := sched.EvaluateTask(ctx, domain.Task{ID: "t-off", ProjectID: proj.ID, Command: []string{"python3"}})
	if evalOff.WaitReason != domain.WaitAllHostsOffline {
		t.Fatalf("expected all_hosts_offline, got %s", evalOff.WaitReason)
	}
}

func TestBusyQueueAndAutoSupersedeOnRecovery(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sched := New(st)

	_ = st.UpsertHost(ctx, domain.Host{
		ID:             "host-b",
		Name:           "node-b",
		Online:         true,
		TotalResources: domain.ResourceSpec{Slots: 1},
		AllowedModels:  []string{"local-llm"},
	})
	_ = st.UpsertHost(ctx, domain.Host{
		ID:             "host-a",
		Name:           "desktop-a",
		Online:         true,
		TotalResources: domain.ResourceSpec{Slots: 1},
		AllowedModels:  []string{"local-llm"},
	})
	proj, _ := st.CreateProject(ctx, domain.Project{Name: "p", AllowedHosts: []string{"host-b"}, AllowedModels: []string{"local-llm"}})
	goal, _ := st.CreateGoal(ctx, domain.Goal{ProjectID: proj.ID, Title: "Busy"})
	_, planApp, _ := st.CreatePlanRevision(ctx, goal.ID, "v1", []domain.Task{
		{ID: "t1", Title: "First", Command: []string{"echo", "1"}, ModelService: "local-llm"},
		{ID: "t2", Title: "Second", Command: []string{"echo", "2"}, ModelService: "local-llm"},
	}, nil)
	_, _ = st.ApprovePlanRevisionTx(ctx, "c-plan", planApp.ID, "alice")

	// Tick 1: t1 claims host-b's only slot; t2 enters waiting_busy with 1 deduplicated busy_exception card.
	claims, err := sched.Tick(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(claims) != 1 || claims[0].Task.ID != "t1" {
		t.Fatalf("expected t1 claimed, got %+v", claims)
	}
	t2, _ := st.GetTask(ctx, "t2")
	if t2.Status != domain.TaskWaitingBusy {
		t.Fatalf("expected t2 waiting_busy, got %s", t2.Status)
	}
	// Tick 2: still busy -> still ONLY ONE pending card!
	_, _ = sched.Tick(ctx)
	pending, _ := st.ListApprovals(ctx, domain.ApprovalPending)
	if len(pending) != 1 || pending[0].Type != domain.ApprovalBusyException {
		t.Fatalf("expected exactly 1 deduplicated busy_exception card, got %+v", pending)
	}
	busyCardID := pending[0].ID

	// Finish t1 -> host-b becomes free -> Tick 3 auto-dispatches t2 on host-b and supersedes old busy card!
	if _, err := st.PublishArtifactsTx(ctx, claims[0].Attempt.ID, 0, nil, false); err != nil {
		t.Fatal(err)
	}
	claims2, err := sched.Tick(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(claims2) != 1 || claims2[0].Task.ID != "t2" || claims2[0].Host.ID != "host-b" {
		t.Fatalf("expected t2 auto-dispatched on host-b, got %+v", claims2)
	}
	oldCard, _ := st.GetApproval(ctx, busyCardID)
	if oldCard.Status != domain.ApprovalSuperseded {
		t.Fatalf("expected old busy card to be superseded, got %s", oldCard.Status)
	}
}

func TestEphemeralOverflowAndManualOnlyScheduling(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sched := New(st)

	// Always-on server (1 slot, normal tier=0).
	_ = st.UpsertHost(ctx, domain.Host{
		ID:             "host-srv",
		Name:           "gpu.pve",
		Online:         true,
		TotalResources: domain.ResourceSpec{Slots: 1},
	})
	// Ephemeral Mac laptop (2 slots, default overflow tier=1).
	_ = st.UpsertHost(ctx, domain.Host{
		ID:             "host-mac",
		Name:           "macbook-m1",
		Ephemeral:      true,
		ScheduleMode:   domain.HostScheduleOverflow,
		Online:         true,
		TotalResources: domain.ResourceSpec{Slots: 2},
	})
	// Manual-only ephemeral node (excluded from untargeted queue tasks).
	_ = st.UpsertHost(ctx, domain.Host{
		ID:             "host-manual",
		Name:           "ipad-node",
		Ephemeral:      true,
		ScheduleMode:   domain.HostScheduleManualOnly,
		Online:         true,
		TotalResources: domain.ResourceSpec{Slots: 2},
	})

	proj, _ := st.CreateProject(ctx, domain.Project{
		Name:         "elastic",
		AllowedHosts: []string{"host-srv", "host-mac", "host-manual"},
	})
	goal, _ := st.CreateGoal(ctx, domain.Goal{ProjectID: proj.ID, Title: "Overflow"})
	_, planApp, _ := st.CreatePlanRevision(ctx, goal.ID, "v1", []domain.Task{
		{ID: "t1", Title: "Primary", Command: []string{"echo", "1"}},
		{ID: "t2", Title: "Overflow", Command: []string{"echo", "2"}},
		{ID: "t3", Title: "ExplicitManual", Command: []string{"echo", "3"}, AllowedHosts: []string{"host-manual"}},
	}, nil)
	_, _ = st.ApprovePlanRevisionTx(ctx, "c-plan", planApp.ID, "alice")

	// t1 must prefer always-on host-srv; t2 must automatically overflow to host-mac (no busy card!);
	// t3 explicitly targets host-manual and must claim host-manual.
	claims, err := sched.Tick(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := make(map[string]string)
	for _, cl := range claims {
		got[cl.Task.ID] = cl.Host.ID
	}
	if got["t1"] != "host-srv" {
		t.Fatalf("expected t1 on always-on host-srv, got %v", got)
	}
	if got["t2"] != "host-mac" {
		t.Fatalf("expected t2 overflow to ephemeral host-mac, got %v", got)
	}
	if got["t3"] != "host-manual" {
		t.Fatalf("expected explicitly targeted t3 on host-manual, got %v", got)
	}

	// Untargeted task when only manual_only host is online must NOT auto-claim.
	_ = st.SetHostOnline(ctx, "host-srv", false)
	_ = st.SetHostOnline(ctx, "host-mac", false)
	eval, err := sched.EvaluateTask(ctx, domain.Task{ID: "t-untargeted", ProjectID: proj.ID, Command: []string{"echo", "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(eval.ReadyCandidates) != 0 {
		t.Fatalf("expected manual_only host excluded from untargeted ready candidates, got %+v", eval.ReadyCandidates)
	}
}
