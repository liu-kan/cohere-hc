package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/scheduler"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transfer"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

func TestScenario2MultiNodeSharedStorageDesktopOffline(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	mock := transport.NewMockTransport()
	mock.AddHost(transport.HostIdentity{CoreID: "host-a", CoreName: "desktop-a", Online: false}, "a")
	mock.AddHost(transport.HostIdentity{CoreID: "host-b", CoreName: "node-b", Online: true}, "")
	mock.AddHost(transport.HostIdentity{CoreID: "host-c", CoreName: "node-c", Online: true}, "c")
	mock.SetOffline("host-a", true)

	_ = st.UpsertHost(ctx, domain.Host{ID: "host-a", Name: "desktop-a", Online: false, TotalResources: domain.ResourceSpec{Slots: 1}})
	_ = st.UpsertHost(ctx, domain.Host{ID: "host-b", Name: "node-b", Online: true, TotalResources: domain.ResourceSpec{Slots: 2}})
	_ = st.UpsertHost(ctx, domain.Host{ID: "host-c", Name: "node-c", Online: true, TotalResources: domain.ResourceSpec{Slots: 2}})

	// Create one shared underlying storage dir mounted at two different absolute paths (via symlink) on B and C!
	realShared := filepath.Join(tmp, "real_nfs_lab")
	_ = os.MkdirAll(filepath.Join(realShared, "study"), 0o755)
	_ = os.WriteFile(filepath.Join(realShared, ".sentinel"), []byte("lab-ok"), 0o644)
	_ = os.WriteFile(filepath.Join(realShared, "study", "input.csv"), []byte("x,y\n1,2\n"), 0o644)
	_ = os.WriteFile(filepath.Join(realShared, "study", "paper.txt"), []byte("abstract: cohere"), 0o644)
	sentSHA, _ := domain.FileSHA256(filepath.Join(realShared, ".sentinel"))

	mntB := filepath.Join(tmp, "mnt_on_b")
	mntC := filepath.Join(tmp, "mnt_on_c")
	_ = os.Symlink(realShared, mntB)
	_ = os.Symlink(realShared, mntC)

	_ = st.CreateStorageDomain(ctx, domain.StorageDomain{ID: "lab", Name: "Lab Shared", Restricted: true})
	_ = st.UpsertHostMount(ctx, domain.HostMount{HostID: "host-b", DomainID: "lab", RootID: "papers", LocalPath: mntB, RWMode: "rw", SentinelRelPath: ".sentinel", SentinelSHA256: sentSHA})
	_ = st.UpsertHostMount(ctx, domain.HostMount{HostID: "host-c", DomainID: "lab", RootID: "papers", LocalPath: mntC, RWMode: "rw", SentinelRelPath: ".sentinel", SentinelSHA256: sentSHA})

	proj, _ := st.CreateProject(ctx, domain.Project{
		Name:         "sci-flow",
		AllowedHosts: []string{"host-b", "host-c"},
		Restricted:   true,
	})
	goal, _ := st.CreateGoal(ctx, domain.Goal{ProjectID: proj.ID, Title: "Parallel CSV + Paper -> Report"})
	_, planApp, err := st.CreatePlanRevision(ctx, goal.ID, "v1", []domain.Task{
		{
			ID:           "t-csv",
			Title:        "Analyze CSV",
			Command:      []string{"python3", "csv.py"},
			WorkdirURI:   "lab/papers:study",
			AllowedHosts: []string{"host-b"},
			Inputs:       []domain.TaskInput{{URI: "lab/papers:study/input.csv", Required: true}},
			Outputs:      []domain.TaskOutput{{URI: "lab/papers:study/csv_summary.json", Required: true}},
		},
		{
			ID:           "t-paper",
			Title:        "Extract Paper",
			Command:      []string{"python3", "paper.py"},
			WorkdirURI:   "lab/papers:study",
			AllowedHosts: []string{"host-c"},
			Inputs:       []domain.TaskInput{{URI: "lab/papers:study/paper.txt", Required: true}},
			Outputs:      []domain.TaskOutput{{URI: "lab/papers:study/paper_notes.md", Required: true}},
		},
		{
			ID:                  "t-report",
			Title:               "Merge Report",
			Command:             []string{"python3", "merge.py"},
			WorkdirURI:          "lab/papers:study",
			RequiresHumanReview: true,
			Inputs: []domain.TaskInput{
				{URI: "lab/papers:study/csv_summary.json", UpstreamTaskID: "t-csv", Required: true},
				{URI: "lab/papers:study/paper_notes.md", UpstreamTaskID: "t-paper", Required: true},
			},
			Outputs: []domain.TaskOutput{{URI: "lab/papers:study/final_report.md", Required: true}},
		},
	}, []domain.TaskDep{
		{TaskID: "t-report", UpstreamTaskID: "t-csv"},
		{TaskID: "t-report", UpstreamTaskID: "t-paper"},
	})
	if err != nil {
		t.Fatalf("CreatePlanRevision failed: %v", err)
	}
	if _, err := st.ApprovePlanRevisionTx(ctx, "cmd-plan", planApp.ID, "alice"); err != nil {
		t.Fatal(err)
	}

	xfr := transfer.NewEngine(st, mock, filepath.Join(tmp, "staging"))
	sched := scheduler.New(st)
	run := New(st, mock, xfr)

	// Desktop A is offline; B and C run in parallel.
	claims, err := sched.Tick(ctx)
	if err != nil || len(claims) != 2 {
		t.Fatalf("expected 2 parallel claims on B & C, got %d err=%v", len(claims), err)
	}
	for _, c := range claims {
		if err := run.LaunchAttempt(ctx, c.Attempt.ID, nil); err != nil {
			t.Fatalf("LaunchAttempt %s failed: %v", c.Task.ID, err)
		}
	}

	// Simulate outputs produced directly in shared storage and terminals exiting 0.
	_ = os.WriteFile(filepath.Join(realShared, "study", "csv_summary.json"), []byte(`{"rows":1}`), 0o644)
	_ = os.WriteFile(filepath.Join(realShared, "study", "paper_notes.md"), []byte("# Notes"), 0o644)

	for _, c := range claims {
		att, _ := st.GetAttempt(ctx, c.Attempt.ID)
		mock.FinishTerminal(att.HostID, att.TerminalAddress, 0, "exited")
		if err := run.Reconcile(ctx); err != nil {
			t.Fatal(err)
		}
	}

	// Downstream t-report must now be queued automatically!
	rep, _ := st.GetTask(ctx, "t-report")
	if rep.Status != domain.TaskQueued {
		t.Fatalf("expected t-report unlocked to queued, got %s", rep.Status)
	}

	claims3, _ := sched.Tick(ctx)
	if len(claims3) != 1 || claims3[0].Task.ID != "t-report" {
		t.Fatalf("expected t-report claimed, got %+v", claims3)
	}
	if err := run.LaunchAttempt(ctx, claims3[0].Attempt.ID, nil); err != nil {
		t.Fatal(err)
	}
	// Simulate OSC 7501 blocked -> waiting_human, then working -> running!
	attRep, _ := st.GetAttempt(ctx, claims3[0].Attempt.ID)
	_ = run.HandleTerminalEvent(ctx, transport.TerminalEvent{
		Type:     "status",
		Terminal: attRep.TerminalAddress,
		Labels:   map[string]string{"cohere.attempt": attRep.ID},
		Status:   &transport.OSCStatus{State: "blocked", Kind: "question", Msg: "confirm format?"},
	})
	rep, _ = st.GetTask(ctx, "t-report")
	if rep.Status != domain.TaskWaitingHuman {
		t.Fatalf("expected waiting_human after OSC blocked, got %s", rep.Status)
	}
	_ = run.HandleTerminalEvent(ctx, transport.TerminalEvent{
		Type:     "status",
		Terminal: attRep.TerminalAddress,
		Labels:   map[string]string{"cohere.attempt": attRep.ID},
		Status:   &transport.OSCStatus{State: "working", Msg: "writing report"},
	})
	_ = os.WriteFile(filepath.Join(realShared, "study", "final_report.md"), []byte("# Final Report\n"), 0o644)
	mock.FinishTerminal(attRep.HostID, attRep.TerminalAddress, 0, "exited")
	_ = run.Reconcile(ctx)

	rep, _ = st.GetTask(ctx, "t-report")
	if rep.Status != domain.TaskAwaitingReview {
		t.Fatalf("expected awaiting_review, got %s", rep.Status)
	}
	// Zero bytes transferred across network because B and C share StorageDomain!
	if mock.PulledBytes.Load() != 0 || mock.PushedBytes.Load() != 0 {
		t.Fatalf("expected 0 transfer bytes within shared StorageDomain, got pull=%d push=%d", mock.PulledBytes.Load(), mock.PushedBytes.Load())
	}

	// Human signs off artifact review -> task becomes done!
	pending, _ := st.ListApprovals(ctx, domain.ApprovalPending)
	if len(pending) != 1 || pending[0].Type != domain.ApprovalArtifactReview {
		t.Fatalf("expected 1 artifact_review approval, got %+v", pending)
	}
	if _, err := st.ReviewArtifactTx(ctx, "cmd-signoff", pending[0].ID, true, "alice", "LGTM"); err != nil {
		t.Fatal(err)
	}
	rep, _ = st.GetTask(ctx, "t-report")
	if rep.Status != domain.TaskDone {
		t.Fatalf("expected done after review signoff, got %s", rep.Status)
	}
}

func TestUnknownSafetyLockAndCancelSemantics(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	st, _ := store.Open(filepath.Join(tmp, "state.db"))
	defer st.Close()

	mock := transport.NewMockTransport()
	mock.AddHost(transport.HostIdentity{CoreID: "h1", CoreName: "h1", Online: true}, "")
	_ = st.UpsertHost(ctx, domain.Host{ID: "h1", Name: "h1", Online: true, TotalResources: domain.ResourceSpec{Slots: 2}})

	proj, _ := st.CreateProject(ctx, domain.Project{Name: "p", AllowedHosts: []string{"h1"}})
	goal, _ := st.CreateGoal(ctx, domain.Goal{ProjectID: proj.ID, Title: "faults"})
	_, planApp, _ := st.CreatePlanRevision(ctx, goal.ID, "v1", []domain.Task{
		{ID: "t-nonidem", Title: "Side Effects", Command: []string{"echo", "mut"}, IdempotentRetryable: false},
		{ID: "t-down", Title: "Downstream", Command: []string{"echo", "down"}},
	}, []domain.TaskDep{{TaskID: "t-down", UpstreamTaskID: "t-nonidem"}})
	_, _ = st.ApprovePlanRevisionTx(ctx, "c-plan", planApp.ID, "alice")

	sched := scheduler.New(st)
	run := New(st, mock, nil)

	// Simulate dropped run receipt -> task must enter `unknown` safety lock!
	mock.DropRunReceipt["h1"] = true
	claims, _ := sched.Tick(ctx)
	if err := run.LaunchAttempt(ctx, claims[0].Attempt.ID, nil); err == nil {
		t.Fatalf("expected error on dropped receipt")
	}
	t1, _ := st.GetTask(ctx, "t-nonidem")
	if t1.Status != domain.TaskUnknown {
		t.Fatalf("expected task locked in unknown on ambiguous launch, got %s", t1.Status)
	}
	// Controlled retry MUST be forbidden for non-idempotent task!
	if _, err := st.ResolveUnknownTaskTx(ctx, "c-retry", "t-nonidem", "retry", "alice", "try again"); !errors.Is(err, store.ErrRetryForbidden) {
		t.Fatalf("expected ErrRetryForbidden for non-idempotent unknown task, got %v", err)
	}
	// Downstream remains locked in waiting_deps!
	tDown, _ := st.GetTask(ctx, "t-down")
	if tDown.Status != domain.TaskWaitingDeps {
		t.Fatalf("downstream must stay waiting_deps while upstream is unknown, got %s", tDown.Status)
	}
	// Human resolves as fail -> unblocks clean failure state and releases host slot.
	if _, err := st.ResolveUnknownTaskTx(ctx, "c-fail", "t-nonidem", "fail", "alice", "abandoned"); err != nil {
		t.Fatal(err)
	}
	h1, _ := st.GetHost(ctx, "h1")
	if h1.UsedResources.Slots != 0 {
		t.Fatalf("expected host slot released after unknown resolve, used=%d", h1.UsedResources.Slots)
	}
}
