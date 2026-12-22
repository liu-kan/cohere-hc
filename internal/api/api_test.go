package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

func TestAPIRoleEnforcementAndScenario3TwoWayExceptionTransfer(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	stateDir := filepath.Join(tmp, "state")
	st, err := store.Open(filepath.Join(stateDir, "cohere.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	tokens, err := LoadOrCreateServerTokens(stateDir)
	if err != nil {
		t.Fatal(err)
	}

	mock := transport.NewMockTransport()
	mock.AddHost(transport.HostIdentity{CoreID: "host-b", CoreName: "node-b", Online: true}, "")
	mock.AddHost(transport.HostIdentity{CoreID: "host-a", CoreName: "desktop-a", Online: true}, "a")

	coord := NewCoordinator(st, mock, stateDir)
	srv := NewServer(coord, tokens)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	human := NewClient(ClientConfig{CoordinatorURL: ts.URL, Token: tokens.HumanToken, Role: domain.RoleHuman, ActorName: "alice"})
	agent := NewClient(ClientConfig{CoordinatorURL: ts.URL, Token: tokens.AgentToken, Role: domain.RoleAgent, ActorName: "claude"})

	// Setup hosts & shared storage dir on host-b ONLY (host-a does NOT mount lab/papers).
	labDir := filepath.Join(tmp, "lab_b")
	_ = os.MkdirAll(filepath.Join(labDir, "study"), 0o755)
	_ = os.WriteFile(filepath.Join(labDir, "study", "desensitized.csv"), []byte("id,val\n1,42\n"), 0o644)
	_ = os.WriteFile(filepath.Join(labDir, "study", "raw_paper.pdf"), []byte("CONFIDENTIAL RAW PAPER"), 0o644)

	_, err = human.Command(ctx, "c-hb", "host.configure", map[string]any{
		"host_id": "host-b", "name": "node-b", "total_resources": domain.ResourceSpec{Slots: 1}, "allowed_models": []string{"local-llm"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = human.Command(ctx, "c-ha", "host.configure", map[string]any{
		"host_id": "host-a", "name": "desktop-a", "hc_machine_name": "a", "total_resources": domain.ResourceSpec{Slots: 1}, "allowed_models": []string{"local-llm"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = human.Command(ctx, "c-dom", "domain.create", domain.StorageDomain{ID: "lab", Name: "Lab", Restricted: true})
	_, err = human.Command(ctx, "c-mnt", "mount.add", domain.HostMount{HostID: "host-b", DomainID: "lab", RootID: "papers", LocalPath: labDir, RWMode: "rw"})
	if err != nil {
		t.Fatal(err)
	}

	// Create project whitelisting ONLY host-b and ONLY local-llm.
	pResp, err := human.Command(ctx, "c-proj", "project.create", domain.Project{
		Name: "bio-study", AllowedHosts: []string{"host-b"}, AllowedModels: []string{"local-llm"}, Restricted: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	_ = json.Unmarshal(pResp.Result, &proj)

	// Agent CAN propose a goal & plan, but MUST be blocked (403) from approving anything!
	gResp, err := agent.Command(ctx, "c-goal", "goal.create", domain.Goal{ProjectID: proj.ID, Title: "Process CSV"})
	if err != nil {
		t.Fatalf("agent should be able to create goal: %v", err)
	}
	var goal domain.Goal
	_ = json.Unmarshal(gResp.Result, &goal)

	planResp, err := agent.Command(ctx, "c-plan", "plan.create", map[string]any{
		"goal_id": goal.ID,
		"summary": "2 tasks to saturate host-b",
		"tasks": []domain.Task{
			{ID: "t-01-occupy", Title: "Occupy B", Command: []string{"sleep", "10"}, ModelService: "local-llm"},
			{
				ID:           "t-02-csv",
				Title:        "Analyze CSV",
				Command:      []string{"python3", "run.py"},
				ModelService: "local-llm",
				Inputs: []domain.TaskInput{
					{URI: "lab/papers:study/desensitized.csv", Required: true},
					{URI: "lab/papers:study/raw_paper.pdf", Required: false},
				},
				Outputs: []domain.TaskOutput{{URI: "lab/papers:study/result.csv", Required: true}},
			},
		},
	})
	if err != nil {
		t.Fatalf("agent plan.create failed: %v", err)
	}
	var planOut struct {
		Approval domain.Approval `json:"approval"`
	}
	_ = json.Unmarshal(planResp.Result, &planOut)

	// Agent attempting to approve its own plan MUST get 403 Forbidden!
	if _, err := agent.Command(ctx, "c-agent-bad", "plan.approve", map[string]any{"approval_id": planOut.Approval.ID}); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected 403 agent_role_forbidden, got %v", err)
	}

	// Human approves plan & triggers coordinator step: t-occupy runs on host-b, t-csv enters waiting_busy with 1 card.
	if _, err := human.Command(ctx, "c-hp", "plan.approve", map[string]any{"approval_id": planOut.Approval.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := human.Command(ctx, "c-step1", "coord.step", nil); err != nil {
		t.Fatal(err)
	}
	snap, err := human.Snapshot(ctx, proj.ID, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Approvals) != 1 || snap.Approvals[0].Type != domain.ApprovalBusyException {
		t.Fatalf("expected 1 busy_exception card, got %+v", snap.Approvals)
	}
	busyAppID := snap.Approvals[0].ID
	runsBeforeException := mock.RunCount.Load()

	// Human selects exception host-a -> MUST enter waiting_transfer_approval with ZERO copy and ZERO launch!
	if _, err := human.Command(ctx, "c-exc", "busy_exception.approve", map[string]any{
		"approval_id": busyAppID, "host_id": "host-a",
	}); err != nil {
		t.Fatal(err)
	}
	if mock.PulledBytes.Load() != 0 || mock.PushedBytes.Load() != 0 || mock.RunCount.Load() != runsBeforeException {
		t.Fatalf("choosing exception host without transfer approval MUST copy 0 bytes and launch 0 tasks!")
	}

	// Prepare inbound transfer ONLY for desensitized.csv (raw_paper.pdf is NOT approved!).
	aInputDir := filepath.Join(tmp, "host_a_inputs")
	prepResp, err := human.Command(ctx, "c-prep", "transfer.prepare_in", map[string]any{
		"task_id":         "t-02-csv",
		"host_id":         "host-a",
		"target_base_dir": aInputDir,
		"only_uris":       []string{"lab/papers:study/desensitized.csv"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var prepOut struct {
		Transfer domain.Transfer `json:"transfer"`
		Approval domain.Approval `json:"approval"`
	}
	_ = json.Unmarshal(prepResp.Result, &prepOut)

	// Approve and execute inbound transfer -> launches t-csv on host-a!
	if _, err := human.Command(ctx, "c-xapp", "transfer.approve", map[string]any{"approval_id": prepOut.Approval.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := human.Command(ctx, "c-xexec", "transfer.execute", map[string]any{"transfer_id": prepOut.Transfer.ID}); err != nil {
		t.Fatal(err)
	}

	// Verify host-a received desensitized.csv and NEVER received raw_paper.pdf!
	if _, err := os.Stat(filepath.Join(aInputDir, "lab", "papers", "study", "desensitized.csv")); err != nil {
		t.Fatalf("expected desensitized.csv on host-a: %v", err)
	}
	if _, err := os.Stat(filepath.Join(aInputDir, "lab", "papers", "study", "raw_paper.pdf")); !os.IsNotExist(err) {
		t.Fatalf("raw_paper.pdf MUST NOT exist on host-a!")
	}

	// Simulate exception attempt on host-a producing output in its staging dir and exiting 0 -> triggers independent transfer_out!
	tCSV, _ := st.GetTask(ctx, "t-02-csv")
	if tCSV.ActiveAttemptID == "" {
		t.Fatalf("expected active attempt on t-02-csv, got task=%+v", tCSV)
	}
	attA, _ := st.GetAttempt(ctx, tCSV.ActiveAttemptID)
	stagedOut := filepath.Join(attA.StagingDir, "lab", "papers", "study", "result.csv")
	_ = os.MkdirAll(filepath.Dir(stagedOut), 0o755)
	_ = os.WriteFile(stagedOut, []byte("score\n99\n"), 0o644)
	mock.FinishTerminal(attA.HostID, attA.TerminalAddress, 0, "exited")
	_, _ = human.Command(ctx, "c-step2", "coord.step", nil)

	// Independent transfer_out approval card MUST exist!
	tCSVAfter, _ := st.GetTask(ctx, "t-02-csv")
	attAfter, _ := st.GetAttempt(ctx, attA.ID)
	snap2, _ := human.Snapshot(ctx, proj.ID, 50, 0)
	var outApp *domain.Approval
	for i := range snap2.Approvals {
		if snap2.Approvals[i].Type == domain.ApprovalTransferOut {
			outApp = &snap2.Approvals[i]
		}
	}
	if outApp == nil {
		t.Fatalf("expected independent transfer_out approval card, got %+v (task=%s details=%s att=%s err=%s)", snap2.Approvals, tCSVAfter.Status, tCSVAfter.WaitDetails, attAfter.Status, attAfter.ErrorMessage)
	}
	// Approve and execute outbound return to host-b's primary storage!
	if _, err := human.Command(ctx, "c-out-app", "transfer.approve", map[string]any{"approval_id": outApp.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := human.Command(ctx, "c-out-exec", "transfer.execute", map[string]any{"transfer_id": outApp.TransferID}); err != nil {
		t.Fatal(err)
	}

	// Output landed atomically on host-b and task is now done!
	gotOut, err := os.ReadFile(filepath.Join(labDir, "study", "result.csv"))
	if err != nil || string(gotOut) != "score\n99\n" {
		t.Fatalf("expected returned result.csv on host-b, got %q err=%v", string(gotOut), err)
	}
	tCSVFinal, _ := st.GetTask(ctx, "t-02-csv")
	if tCSVFinal.Status != domain.TaskDone {
		t.Fatalf("expected t-02-csv done after outbound transfer, got %s", tCSVFinal.Status)
	}

	// Verify incremental events cursor works!
	evResp, err := human.Events(ctx, 0, 100)
	if err != nil || len(evResp.Events) == 0 {
		t.Fatalf("expected non-empty events, got %+v err=%v", evResp, err)
	}
}
