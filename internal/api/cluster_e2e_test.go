package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/liu-kan/cohere-hc/internal/cluster"
	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

func TestClusterEndToEndFailoverForwardingAndReconcile(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmp := t.TempDir()
	tokens := ServerTokens{
		HumanToken:    "chc_h_cluster_test",
		AgentToken:    "chc_a_cluster_test",
		ClusterSecret: "chc_c_cluster_test",
	}

	// Shared mock transport simulates Tailscale Mesh where every coordinator can reach execution node C.
	mock := transport.NewMockTransport()
	mock.AddHost(transport.HostIdentity{CoreID: "core-c", CoreName: "gpu-c", Online: true}, "")

	workDir := filepath.Join(tmp, "exec_c_work")
	_ = os.MkdirAll(workDir, 0o755)
	_ = os.WriteFile(filepath.Join(workDir, "input.csv"), []byte("a\n1\n"), 0o644)

	type nodeBundle struct {
		id    string
		st    *store.Store
		rn    *cluster.RaftNode
		coord *Coordinator
		ts    *httptest.Server
	}

	makeNode := func(id string, bootstrap, witness bool) *nodeBundle {
		dir := filepath.Join(tmp, id)
		st, err := store.Open(filepath.Join(dir, "cohere.db"))
		if err != nil {
			t.Fatal(err)
		}
		// Pre-create httptest server so we know its HTTP URL before starting Raft!
		var srvHandler http.Handler
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if srvHandler == nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			srvHandler.ServeHTTP(w, r)
		}))
		rn, err := cluster.StartRaftNode(st, cluster.RaftConfig{
			NodeID:         id,
			RaftAddr:       "127.0.0.1:0",
			HTTPURL:        ts.URL,
			StateDir:       dir,
			Bootstrap:      bootstrap,
			Witness:        witness,
			ElectionTimout: 250 * time.Millisecond,
		})
		if err != nil {
			ts.Close()
			st.Close()
			t.Fatal(err)
		}
		coord := NewClusterCoordinator(st, mock, dir, rn)
		srvHandler = NewServer(coord, tokens).Handler()
		coord.StartLoop(ctx, 200*time.Millisecond)
		return &nodeBundle{id: id, st: st, rn: rn, coord: coord, ts: ts}
	}

	b1 := makeNode("b1", true, false)
	defer b1.ts.Close()
	defer b1.rn.Close()
	defer b1.st.Close()

	// Wait for b1 to become initial Leader.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !b1.rn.IsLeader() {
		time.Sleep(50 * time.Millisecond)
	}
	if !b1.rn.IsLeader() {
		t.Fatalf("b1 failed to become leader")
	}

	b2 := makeNode("b2", false, false)
	defer b2.ts.Close()
	defer b2.rn.Close()
	defer b2.st.Close()

	b3 := makeNode("b3", false, true) // lightweight witness node
	defer b3.ts.Close()
	defer b3.rn.Close()
	defer b3.st.Close()

	cliB1 := NewClient(ClientConfig{
		CoordinatorURL: b1.ts.URL,
		Token:          tokens.HumanToken,
		ClusterSecret:  tokens.ClusterSecret,
		Role:           domain.RoleHuman,
		ActorName:      "alice",
	})
	// b2 joins with lt_times=4 and lt_timeout=45s; then b3 joins later overriding ONLY lt_torr=35!
	ltTimes4 := 4
	ltTimeout45s := int64(45000)
	if err := cliB1.ClusterJoinWithPolicy(ctx, domain.ClusterPeer{NodeID: "b2", RaftAddr: b2.rn.RaftAddr(), HTTPURL: b2.ts.URL, Voter: true}, &domain.ClusterRTTPolicyPatch{
		LTTimes:     &ltTimes4,
		LTTimeoutMS: &ltTimeout45s,
		UpdatedBy:   "b2",
		UpdatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("join b2: %v", err)
	}
	ltTorr35 := int64(35)
	if err := cliB1.ClusterJoinWithPolicy(ctx, domain.ClusterPeer{NodeID: "b3", RaftAddr: b3.rn.RaftAddr(), HTTPURL: b3.ts.URL, Voter: true, Witness: true}, &domain.ClusterRTTPolicyPatch{
		LTTorrMS:  &ltTorr35,
		UpdatedBy: "b3",
		UpdatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("join b3: %v", err)
	}
	// Verify field-level partial override: b3's lt_torr=35 took effect while b2's lt_times=4 and lt_timeout=45s were preserved!
	cstCheck, err := cliB1.ClusterStatus(ctx)
	if err != nil || cstCheck.RTTPolicy == nil ||
		cstCheck.RTTPolicy.LTTorrMS != 35 ||
		cstCheck.RTTPolicy.LTTimes != 4 ||
		cstCheck.RTTPolicy.LTTimeoutMS != 45000 ||
		cstCheck.RTTPolicy.UpdatedBy != "b3" {
		t.Fatalf("expected merged RTT policy (lt_torr=35, lt_times=4, lt_timeout_ms=45000, updated_by=b3), got %+v err=%v", cstCheck.RTTPolicy, err)
	}

	// Client configured with ALL 3 coordinator URLs — start by pointing at Follower b2 to verify transparent forwarding!
	multiCli := NewClient(ClientConfig{
		CoordinatorURLs: []string{b2.ts.URL, b1.ts.URL, b3.ts.URL},
		Token:           tokens.HumanToken,
		ClusterSecret:   tokens.ClusterSecret,
		Role:            domain.RoleHuman,
		ActorName:       "alice",
	})

	// Configure host C via Follower b2 (transparently forwarded to Leader b1!).
	if _, err := multiCli.Command(ctx, "c-host", "host.configure", map[string]any{
		"host_id":         "core-c",
		"name":            "gpu-c",
		"transport_mode":  "ssh_hc",
		"ssh_target":      "liuk@gpu-c.ts",
		"total_resources": domain.ResourceSpec{Slots: 2},
	}); err != nil {
		t.Fatalf("host.configure via follower failed: %v", err)
	}
	if _, err := multiCli.Command(ctx, "c-dom", "domain.create", domain.StorageDomain{ID: "lab", Name: "Lab"}); err != nil {
		t.Fatal(err)
	}
	if _, err := multiCli.Command(ctx, "c-mnt", "mount.add", domain.HostMount{
		HostID: "core-c", DomainID: "lab", RootID: "work", LocalPath: workDir, RWMode: "rw",
	}); err != nil {
		t.Fatal(err)
	}

	pResp, err := multiCli.Command(ctx, "c-proj", "project.create", domain.Project{Name: "mesh-proj", AllowedHosts: []string{"core-c"}})
	if err != nil {
		t.Fatal(err)
	}
	var proj domain.Project
	_ = json.Unmarshal(pResp.Result, &proj)

	gResp, err := multiCli.Command(ctx, "c-goal", "goal.create", domain.Goal{ProjectID: proj.ID, Title: "Failover Goal"})
	if err != nil {
		t.Fatal(err)
	}
	var goal domain.Goal
	_ = json.Unmarshal(gResp.Result, &goal)

	planResp, err := multiCli.Command(ctx, "c-plan", "plan.create", map[string]any{
		"goal_id": goal.ID,
		"summary": "Survive leader crash",
		"tasks": []domain.Task{{
			ID:         "t-survive",
			Title:      "Run on C",
			Command:    []string{"echo", "ok"},
			WorkdirURI: "lab/work",
			Inputs:     []domain.TaskInput{{URI: "lab/work:input.csv", Required: true}},
			Outputs:    []domain.TaskOutput{{URI: "lab/work:output.txt", Required: true}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var planOut struct {
		Approval domain.Approval `json:"approval"`
	}
	_ = json.Unmarshal(planResp.Result, &planOut)

	// Approve plan on Leader b1 (with fixed idempotent command_id).
	if _, err := multiCli.Command(ctx, "cmd-idem-approve", "plan.approve", map[string]any{"approval_id": planOut.Approval.ID}); err != nil {
		t.Fatal(err)
	}

	// Wait for Leader b1 to replicate and launch attempt on node C (via direct store wait).
	deadline = time.Now().Add(5 * time.Second)
	var attID, termAddr string
	for time.Now().Before(deadline) {
		snap, err := multiCli.Snapshot(ctx, proj.ID, 10, 0)
		if err == nil && len(snap.Attempts) == 1 && snap.Attempts[0].TerminalAddress != "" {
			attID = snap.Attempts[0].ID
			termAddr = snap.Attempts[0].TerminalAddress
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if attID == "" {
		t.Fatalf("timed out waiting for b1 to launch attempt on core-c")
	}

	// Simulate Leader b1 crashing while the terminal is still running on execution node C!
	b1.ts.Close()
	_ = b1.rn.Close()

	// Wait for b2 to win leadership (with witness b3 providing quorum!).
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && !b2.rn.IsLeader() {
		time.Sleep(50 * time.Millisecond)
	}
	if !b2.rn.IsLeader() {
		t.Fatalf("expected b2 to take over leadership after b1 crash")
	}

	// Replay exact same plan approval command_id against multiCli (now failing over from dead b1 -> live b2!):
	// MUST return replayed=true without double-executing!
	replayResp, err := multiCli.Command(ctx, "cmd-idem-approve", "plan.approve", map[string]any{"approval_id": planOut.Approval.ID})
	if err != nil {
		t.Fatalf("failover idempotent replay failed: %v", err)
	}
	if !replayResp.Replayed {
		t.Fatalf("expected replayed=true after failover to b2")
	}

	// Execution node C finishes its terminal after failover!
	// New Leader b2 MUST reconcile it automatically and transition t-survive to done!
	_ = os.WriteFile(filepath.Join(workDir, "output.txt"), []byte("done-after-failover"), 0o644)
	mock.FinishTerminal("core-c", termAddr, 0, "exited")

	// Wait for b2's reconciliation loop to pick up the finished terminal and mark task done.
	deadline = time.Now().Add(5 * time.Second)
	var finalStatus domain.TaskStatus
	for time.Now().Before(deadline) {
		snap, err := multiCli.Snapshot(ctx, proj.ID, 10, 0)
		if err == nil && len(snap.Tasks) == 1 {
			finalStatus = snap.Tasks[0].Status
			if finalStatus == domain.TaskDone {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if finalStatus != domain.TaskDone {
		t.Fatalf("expected new leader b2 to reconcile finished task to done, got %s", finalStatus)
	}
}
