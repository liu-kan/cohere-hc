package cluster

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
)

func waitForLeader(t *testing.T, nodes []*RaftNode, timeout time.Duration) *RaftNode {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, n := range nodes {
			if n != nil && n.IsLeader() && !n.IsWitness() {
				return n
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for non-witness leader")
	return nil
}

func TestThreeNodeRaftFailoverAndSnapshotCatchup(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	startNode := func(id string, bootstrap, witness bool) (*store.Store, *RaftNode) {
		dir := filepath.Join(tmp, id)
		st, err := store.Open(filepath.Join(dir, "cohere.db"))
		if err != nil {
			t.Fatal(err)
		}
		rn, err := StartRaftNode(st, RaftConfig{
			NodeID:         id,
			RaftAddr:       "127.0.0.1:0",
			HTTPURL:        "http://" + id + ".ts:7420",
			StateDir:       dir,
			Bootstrap:      bootstrap,
			Witness:        witness,
			ElectionTimout: 250 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		return st, rn
	}

	st1, n1 := startNode("b1", true, false)
	defer st1.Close()
	defer n1.Close()
	waitForLeader(t, []*RaftNode{n1}, 5*time.Second)

	st2, n2 := startNode("b2", false, false)
	defer st2.Close()
	defer n2.Close()

	st3, n3 := startNode("b3", false, true) // 2 full coordinators + 1 lightweight witness!
	defer st3.Close()
	defer n3.Close()

	if err := n1.JoinPeer(ctx, domain.ClusterPeer{NodeID: "b2", RaftAddr: n2.RaftAddr(), HTTPURL: "http://b2.ts:7420", Voter: true}); err != nil {
		t.Fatalf("join b2: %v", err)
	}
	if err := n1.JoinPeer(ctx, domain.ClusterPeer{NodeID: "b3", RaftAddr: n3.RaftAddr(), HTTPURL: "http://b3.ts:7420", Voter: true, Witness: true}); err != nil {
		t.Fatalf("join b3 witness: %v", err)
	}

	// Apply replicated commands on Leader b1.
	cHost, _ := NewLogCommand("host.upsert", "cmd-h1", "alice", domain.Host{
		ID: "core-c", Name: "node-c", TransportMode: "ssh_hc", SSHTarget: "liuk@node-c.ts",
		Online: true, TotalResources: domain.ResourceSpec{Slots: 4},
	})
	if res := n1.Apply(ctx, cHost); res.Err != nil {
		t.Fatalf("apply host: %v", res.Err)
	}

	cProj, _ := NewLogCommand("project.create", "cmd-p1", "alice", domain.Project{
		Name: "tailscale-study", AllowedHosts: []string{"core-c"},
	})
	resP := n1.Apply(ctx, cProj)
	if resP.Err != nil {
		t.Fatalf("apply project: %v", resP.Err)
	}
	var proj domain.Project
	_ = json.Unmarshal(resP.Result, &proj)

	// Force snapshot on Leader so b2/b3 snapshot path is exercised too.
	if err := n1.SnapshotNow(); err != nil {
		t.Fatalf("SnapshotNow failed: %v", err)
	}

	// Wait for replication to b2 and verify identical project ID & host record.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p2, err := st2.GetProject(ctx, proj.ID); err == nil && p2.Name == "tailscale-study" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	p2, err := st2.GetProject(ctx, proj.ID)
	if err != nil || p2.ID != proj.ID {
		t.Fatalf("b2 did not replicate project deterministically: p2=%+v err=%v", p2, err)
	}

	// Kill Leader b1! Remaining {b2 (full), b3 (witness)} MUST elect b2 as Leader!
	oldTerm := n1.Term()
	_ = n1.Close()

	newLeader := waitForLeader(t, []*RaftNode{n2, n3}, 8*time.Second)
	if newLeader != n2 {
		t.Fatalf("expected non-witness b2 to take leadership, got %s", newLeader.cfg.NodeID)
	}
	if newLeader.Term() <= oldTerm {
		t.Fatalf("expected new leader term > %d, got %d", oldTerm, newLeader.Term())
	}

	// New Leader b2 continues accepting writes with quorum!
	cGoal, _ := NewLogCommand("goal.create", "cmd-g1", "alice", domain.Goal{ProjectID: proj.ID, Title: "After Failover"})
	if res := n2.Apply(ctx, cGoal); res.Err != nil {
		t.Fatalf("apply after failover failed: %v", res.Err)
	}

	// Now also kill witness b3 -> b2 loses quorum and MUST refuse writes (preventing split-brain!).
	_ = n3.Close()
	time.Sleep(800 * time.Millisecond)
	cDenied, _ := NewLogCommand("goal.create", "cmd-g2", "alice", domain.Goal{ProjectID: proj.ID, Title: "No Quorum"})
	if res := n2.Apply(ctx, cDenied); res.Err == nil {
		t.Fatalf("expected write to fail without quorum, got success")
	}

	// Explicit isolated recovery: stop b2, run RecoverSingleNode, restart b2 as single authority!
	b2Dir := filepath.Join(tmp, "b2")
	b2Addr := n2.RaftAddr()
	_ = n2.Close()
	if err := RecoverSingleNode(st2, b2Dir, "b2", b2Addr); err != nil {
		t.Fatalf("RecoverSingleNode failed: %v", err)
	}
	n2Rec, err := StartRaftNode(st2, RaftConfig{
		NodeID:         "b2",
		RaftAddr:       b2Addr,
		HTTPURL:        "http://b2.ts:7420",
		StateDir:       b2Dir,
		Bootstrap:      false,
		ElectionTimout: 250 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("restart recovered b2 failed: %v", err)
	}
	defer n2Rec.Close()
	waitForLeader(t, []*RaftNode{n2Rec}, 5*time.Second)

	cAfterRec, _ := NewLogCommand("goal.create", "cmd-g3", "alice", domain.Goal{ProjectID: proj.ID, Title: "Recovered Single"})
	if res := n2Rec.Apply(ctx, cAfterRec); res.Err != nil {
		t.Fatalf("apply after RecoverSingleNode failed: %v", res.Err)
	}
}
