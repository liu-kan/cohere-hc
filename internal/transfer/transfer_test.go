package transfer

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

func setupTransferEnv(t *testing.T) (*store.Store, *transport.MockTransport, *Engine, string, string, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	mock := transport.NewMockTransport()
	mock.AddHost(transport.HostIdentity{CoreID: "host-b", CoreName: "node-b", Online: true}, "b")
	mock.AddHost(transport.HostIdentity{CoreID: "host-c", CoreName: "node-c", Online: true}, "c")
	mock.AddHost(transport.HostIdentity{CoreID: "host-a", CoreName: "desktop-a", Online: true}, "a")

	for _, id := range []string{"host-b", "host-c", "host-a"} {
		_ = st.UpsertHost(ctx, domain.Host{
			ID:             id,
			Name:           id,
			Online:         true,
			TotalResources: domain.ResourceSpec{Slots: 2},
		})
	}
	_ = st.CreateStorageDomain(ctx, domain.StorageDomain{ID: "lab", Name: "Lab Shared", Restricted: true})

	sharedDir := filepath.Join(tmp, "shared_lab")
	destDir := filepath.Join(tmp, "desktop_a_stage")
	stageRoot := filepath.Join(tmp, "coord_staging")
	_ = os.MkdirAll(sharedDir, 0o755)
	_ = os.MkdirAll(destDir, 0o755)

	// Host B and Host C share StorageDomain `lab/data`; Host A does NOT.
	_ = st.UpsertHostMount(ctx, domain.HostMount{HostID: "host-b", DomainID: "lab", RootID: "data", LocalPath: sharedDir, RWMode: "rw"})
	_ = st.UpsertHostMount(ctx, domain.HostMount{HostID: "host-c", DomainID: "lab", RootID: "data", LocalPath: sharedDir, RWMode: "rw"})

	eng := NewEngine(st, mock, stageRoot)
	return st, mock, eng, sharedDir, destDir, stageRoot
}

func TestSameDomainZeroCopyAndCrossDomainChunkedOver8MiB(t *testing.T) {
	ctx := context.Background()
	st, mock, eng, sharedDir, destDir, _ := setupTransferEnv(t)

	// Write a 9 MiB file (> 8 MiB hc exec limit) in shared storage.
	payload := make([]byte, 9*1024*1024+777)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(sharedDir, "big_dataset.bin")
	if err := os.WriteFile(srcFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	proj, _ := st.CreateProject(ctx, domain.Project{Name: "sci", AllowedHosts: []string{"host-b", "host-c"}})
	goal, _ := st.CreateGoal(ctx, domain.Goal{ProjectID: proj.ID, Title: "Transfer Test"})
	_, planApp, err := st.CreatePlanRevision(ctx, goal.ID, "v1", []domain.Task{
		{
			ID:      "t1",
			Title:   "Big File",
			Command: []string{"echo", "ok"},
			Inputs:  []domain.TaskInput{{URI: "lab/data:big_dataset.bin", Required: true}},
		},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.ApprovePlanRevisionTx(ctx, "cmd-p", planApp.ID, "alice")
	task, _ := st.GetTask(ctx, "t1")

	// 1. Same-domain check on host-c requires ZERO transfer!
	reqTransfer, _, err := eng.RequiresInboundTransfer(ctx, task, "host-c")
	if err != nil || reqTransfer {
		t.Fatalf("expected same-domain zero-copy on host-c, got req=%v err=%v", reqTransfer, err)
	}
	if mock.PulledBytes.Load() != 0 || mock.PushedBytes.Load() != 0 {
		t.Fatalf("expected 0 transfer bytes for same domain")
	}

	// 2. Cross-domain on host-a requires explicit approval.
	reqTransfer, _, err = eng.RequiresInboundTransfer(ctx, task, "host-a")
	if err != nil || !reqTransfer {
		t.Fatalf("expected transfer required for host-a")
	}
	tr, xfrApp, err := eng.PrepareInboundTransfer(ctx, task, "host-a", destDir, nil)
	if err != nil {
		t.Fatalf("PrepareInboundTransfer failed: %v", err)
	}

	// Before human approval: executing MUST fail with ErrNotApproved and 0 bytes moved!
	if err := eng.ExecuteTransfer(ctx, tr.ID); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("expected ErrNotApproved before approval, got %v", err)
	}
	if mock.PulledBytes.Load() != 0 || mock.PushedBytes.Load() != 0 {
		t.Fatalf("expected 0 bytes moved before approval")
	}

	// Approve transfer and execute >8 MiB chunked staging + target finalize + staging cleanup.
	if _, err := st.ApproveTransferTx(ctx, "cmd-xfr", xfrApp.ID, "alice"); err != nil {
		t.Fatalf("ApproveTransferTx failed: %v", err)
	}
	if err := eng.ExecuteTransfer(ctx, tr.ID); err != nil {
		t.Fatalf("ExecuteTransfer >8MiB failed: %v", err)
	}

	destFile := filepath.Join(destDir, "lab", "data", "big_dataset.bin")
	got, err := os.ReadFile(destFile)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("transferred 9 MiB file mismatch: err=%v len=%d", err, len(got))
	}
	// Coordinator temporary staging directory MUST be cleaned up!
	if _, err := os.Stat(tr.StagingDir); !os.IsNotExist(err) {
		t.Fatalf("expected coordinator staging dir %s to be deleted after transfer", tr.StagingDir)
	}
}

func TestTransferTamperingPolicyChangeAndTTLExpiry(t *testing.T) {
	ctx := context.Background()
	st, mock, eng, sharedDir, destDir, _ := setupTransferEnv(t)

	_ = os.WriteFile(filepath.Join(sharedDir, "input.csv"), []byte("a,b\n1,2\n"), 0o644)
	proj, _ := st.CreateProject(ctx, domain.Project{Name: "sci", AllowedHosts: []string{"host-b"}})
	goal, _ := st.CreateGoal(ctx, domain.Goal{ProjectID: proj.ID, Title: "Tamper"})
	_, planApp, _ := st.CreatePlanRevision(ctx, goal.ID, "v1", []domain.Task{
		{ID: "t1", Title: "T1", Command: []string{"echo"}, Inputs: []domain.TaskInput{{URI: "lab/data:input.csv", Required: true}}},
	}, nil)
	_, _ = st.ApprovePlanRevisionTx(ctx, "cmd-p", planApp.ID, "alice")
	task, _ := st.GetTask(ctx, "t1")

	// Case A: Tampering during pull is caught by SHA-256 and aborts before push.
	tr1, app1, err := eng.PrepareInboundTransfer(ctx, task, "host-a", destDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = st.ApproveTransferTx(ctx, "cmd-a1", app1.ID, "alice")
	mock.CorruptPulledBytes = true
	if err := eng.ExecuteTransfer(ctx, tr1.ID); !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("expected ErrChecksumMismatch on tampered pull, got %v", err)
	}
	if mock.PushedBytes.Load() != 0 {
		t.Fatalf("tampered pull must never push bytes to target, pushed=%d", mock.PushedBytes.Load())
	}
	mock.CorruptPulledBytes = false

	// Case B: Policy version update invalidates pending approval.
	_, app2, err := eng.PrepareInboundTransfer(ctx, task, "host-a", destDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpdateProjectPolicy(ctx, proj.ID, []string{"host-b"}, []string{"local-llm"}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApproveTransferTx(ctx, "cmd-a2", app2.ID, "alice"); !errors.Is(err, store.ErrApprovalInvalid) {
		t.Fatalf("expected ErrApprovalInvalid after policy change, got %v", err)
	}

	// Case C: TTL expiry blocks transfer and cleans staging.
	eng.DefaultTTL = 10 * time.Millisecond
	tr3, app3, err := eng.PrepareInboundTransfer(ctx, task, "host-a", destDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	if _, err := st.ApproveTransferTx(ctx, "cmd-a3", app3.ID, "alice"); !errors.Is(err, store.ErrApprovalInvalid) {
		t.Fatalf("expected ErrApprovalInvalid for expired approval, got %v", err)
	}
	_ = os.MkdirAll(tr3.StagingDir, 0o700)
	cleaned, err := eng.CleanupStaging(ctx)
	if err != nil || cleaned < 1 {
		t.Fatalf("expected CleanupStaging to clean expired staging dir, cleaned=%d err=%v", cleaned, err)
	}
}
