package store

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/liu-kan/cohere-hc/internal/domain"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestIdempotencyAndBusyDeduplication(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	if err := st.UpsertHost(ctx, domain.Host{
		ID:             "host-b",
		Name:           "node-b",
		Online:         true,
		TotalResources: domain.ResourceSpec{Slots: 1},
	}); err != nil {
		t.Fatal(err)
	}
	proj, err := st.CreateProject(ctx, domain.Project{
		Name:         "research",
		AllowedHosts: []string{"host-b"},
	})
	if err != nil {
		t.Fatal(err)
	}
	goal, err := st.CreateGoal(ctx, domain.Goal{ProjectID: proj.ID, Title: "Analyze"})
	if err != nil {
		t.Fatal(err)
	}
	_, planApp, err := st.CreatePlanRevision(ctx, goal.ID, "v1", []domain.Task{
		{ID: "t1", Title: "Step 1", Command: []string{"echo", "ok"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Double-click approval with same command_id replays cleanly.
	r1, err := st.ApprovePlanRevisionTx(ctx, "cmd-approve-1", planApp.ID, "alice")
	if err != nil {
		t.Fatalf("first approve failed: %v", err)
	}
	if r1.Replayed {
		t.Fatalf("first call must not be replayed")
	}
	r2, err := st.ApprovePlanRevisionTx(ctx, "cmd-approve-1", planApp.ID, "alice")
	if err != nil {
		t.Fatalf("replay failed: %v", err)
	}
	if !r2.Replayed || r2.Receipt.ResponseJSON != r1.Receipt.ResponseJSON {
		t.Fatalf("expected identical replay, got %+v vs %+v", r1, r2)
	}

	// Repeated MarkTaskWaitingBusyTx produces only 1 pending busy_exception card.
	a1, created1, err := st.MarkTaskWaitingBusyTx(ctx, "t1", proj.PolicyVersion, map[string]any{"reason": "busy"})
	if err != nil || !created1 {
		t.Fatalf("first busy card: created=%v err=%v", created1, err)
	}
	a2, created2, err := st.MarkTaskWaitingBusyTx(ctx, "t1", proj.PolicyVersion, map[string]any{"reason": "still busy"})
	if err != nil || created2 || a2.ID != a1.ID {
		t.Fatalf("expected deduplicated busy card %s, got %s created=%v err=%v", a1.ID, a2.ID, created2, err)
	}
	pending, err := st.ListApprovals(ctx, domain.ApprovalPending)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected exactly 1 pending approval, got %d err=%v", len(pending), err)
	}
}

func TestDispatchVsBusyExceptionCASMutex(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	for _, id := range []string{"host-b", "host-a"} {
		if err := st.UpsertHost(ctx, domain.Host{
			ID:             id,
			Name:           id,
			Online:         true,
			TotalResources: domain.ResourceSpec{Slots: 2},
		}); err != nil {
			t.Fatal(err)
		}
	}
	proj, err := st.CreateProject(ctx, domain.Project{Name: "race", AllowedHosts: []string{"host-b"}})
	if err != nil {
		t.Fatal(err)
	}
	goal, err := st.CreateGoal(ctx, domain.Goal{ProjectID: proj.ID, Title: "Race test"})
	if err != nil {
		t.Fatal(err)
	}
	_, planApp, err := st.CreatePlanRevision(ctx, goal.ID, "v1", []domain.Task{
		{ID: "t1", Title: "Work", Command: []string{"echo", "hi"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApprovePlanRevisionTx(ctx, "cmd-plan", planApp.ID, "alice"); err != nil {
		t.Fatal(err)
	}
	busyApp, _, err := st.MarkTaskWaitingBusyTx(ctx, "t1", proj.PolicyVersion, map[string]any{"wait": "slots"})
	if err != nil {
		t.Fatal(err)
	}

	taskBefore, err := st.GetTask(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}

	// Race normal queue recovery on host-b against manual exception approval on host-a!
	var wg sync.WaitGroup
	var winQueue, winException int
	var mu sync.Mutex

	wg.Add(2)
	go func() {
		defer wg.Done()
		if _, err := st.ClaimTaskForDispatchTx(ctx, "t1", taskBefore.DispatchVersion, "host-b", false, ""); err == nil {
			mu.Lock()
			winQueue++
			mu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		if _, err := st.ApproveBusyExceptionTx(ctx, "cmd-exc", busyApp.ID, "host-a", false, "alice"); err == nil {
			mu.Lock()
			winException++
			mu.Unlock()
		}
	}()
	wg.Wait()

	if winQueue+winException != 1 {
		t.Fatalf("expected exactly ONE winner in CAS race, got queue=%d exception=%d", winQueue, winException)
	}
	attempts, err := st.ListAttempts(ctx)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("expected exactly 1 attempt created, got %d err=%v", len(attempts), err)
	}
}

func TestStaleEpochAndCancelPublishRevocation(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	_ = st.UpsertHost(ctx, domain.Host{ID: "h1", Name: "h1", Online: true, TotalResources: domain.ResourceSpec{Slots: 2}})
	proj, _ := st.CreateProject(ctx, domain.Project{Name: "p", AllowedHosts: []string{"h1"}})
	goal, _ := st.CreateGoal(ctx, domain.Goal{ProjectID: proj.ID, Title: "g"})
	_, planApp, _ := st.CreatePlanRevision(ctx, goal.ID, "v1", []domain.Task{
		{ID: "t1", Title: "T1", Command: []string{"echo", "1"}, IdempotentRetryable: true},
		{ID: "t2", Title: "T2", Command: []string{"echo", "2"}},
	}, []domain.TaskDep{{TaskID: "t2", UpstreamTaskID: "t1"}})
	_, _ = st.ApprovePlanRevisionTx(ctx, "cmd-p", planApp.ID, "alice")

	att1, err := st.ClaimTaskForDispatchTx(ctx, "t1", 0, "h1", false, "")
	if err != nil {
		t.Fatal(err)
	}

	// Cancel revokes publish rights FIRST.
	if _, err := st.BeginCancelTaskTx(ctx, "cmd-cancel", "t1", "alice"); err != nil {
		t.Fatal(err)
	}
	_, err = st.PublishArtifactsTx(ctx, att1.ID, 0, []domain.ArtifactVersion{
		{LogicalURI: "lab/data:out.txt", HostID: "h1", LocalPath: "/tmp/out.txt", SHA256: "abc", SizeBytes: 3},
	}, false)
	if !errors.Is(err, ErrPublishRevoked) {
		t.Fatalf("expected ErrPublishRevoked, got %v", err)
	}

	// Downstream t2 must remain waiting_deps!
	t2, _ := st.GetTask(ctx, "t2")
	if t2.Status != domain.TaskWaitingDeps {
		t.Fatalf("downstream task must stay waiting_deps, got %s", t2.Status)
	}

	// Online backup works cleanly.
	backupPath := filepath.Join(t.TempDir(), "backup.db")
	if err := st.Backup(ctx, backupPath); err != nil {
		t.Fatalf("backup failed: %v", err)
	}
}

func TestDeterministicReplayAndSnapshotRestore(t *testing.T) {
	st1 := openTestStore(t)
	st2 := openTestStore(t)

	fixedNow := parseTime("2026-12-22T05:00:00.000000000Z")

	runSequence := func(st *Store) (string, string, string) {
		c1 := WithDeterministic(context.Background(), "log-1", fixedNow, 3)
		if err := st.UpsertHost(c1, domain.Host{
			ID: "h1", Name: "node-1", TransportMode: "ssh_hc", SSHTarget: "liuk@node-1.ts",
			Online: true, TotalResources: domain.ResourceSpec{Slots: 2},
		}); err != nil {
			t.Fatal(err)
		}
		c2 := WithDeterministic(context.Background(), "log-2", fixedNow, 3)
		proj, err := st.CreateProject(c2, domain.Project{Name: "p1", AllowedHosts: []string{"h1"}})
		if err != nil {
			t.Fatal(err)
		}
		c3 := WithDeterministic(context.Background(), "log-3", fixedNow, 3)
		goal, err := st.CreateGoal(c3, domain.Goal{ProjectID: proj.ID, Title: "g1"})
		if err != nil {
			t.Fatal(err)
		}
		c4 := WithDeterministic(context.Background(), "log-4", fixedNow, 3)
		_, app, err := st.CreatePlanRevision(c4, goal.ID, "s1", []domain.Task{
			{ID: "t1", Title: "T1", Command: []string{"echo", "ok"}},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		c5 := WithDeterministic(context.Background(), "log-5", fixedNow, 3)
		if _, err := st.ApprovePlanRevisionTx(c5, "cmd-plan-1", app.ID, "alice"); err != nil {
			t.Fatal(err)
		}
		c6 := WithDeterministic(context.Background(), "log-6", fixedNow, 3)
		att, err := st.ClaimTaskForDispatchTx(c6, "t1", 0, "h1", false, "")
		if err != nil {
			t.Fatal(err)
		}
		if att.LeaderTerm != 3 {
			t.Fatalf("expected LeaderTerm=3, got %d", att.LeaderTerm)
		}
		return proj.ID, app.ID, att.ID
	}

	p1, a1, att1 := runSequence(st1)
	p2, a2, att2 := runSequence(st2)
	if p1 != p2 || a1 != a2 || att1 != att2 {
		t.Fatalf("deterministic replay diverged: (%s,%s,%s) vs (%s,%s,%s)", p1, a1, att1, p2, a2, att2)
	}

	// Verify ExportSnapshotTo + RestoreSnapshotFrom into a fresh Store.
	var snapBuf bytes.Buffer
	if err := st1.ExportSnapshotTo(context.Background(), &snapBuf); err != nil {
		t.Fatalf("ExportSnapshotTo failed: %v", err)
	}

	st3 := openTestStore(t)
	if err := st3.RestoreSnapshotFrom(context.Background(), bytes.NewReader(snapBuf.Bytes())); err != nil {
		t.Fatalf("RestoreSnapshotFrom failed: %v", err)
	}
	h3, err := st3.GetHost(context.Background(), "h1")
	if err != nil || h3.TransportMode != "ssh_hc" || h3.SSHTarget != "liuk@node-1.ts" {
		t.Fatalf("restored host mismatch: %+v err=%v", h3, err)
	}
	att3, err := st3.GetAttempt(context.Background(), att1)
	if err != nil || att3.LeaderTerm != 3 {
		t.Fatalf("restored attempt mismatch: %+v err=%v", att3, err)
	}
}
