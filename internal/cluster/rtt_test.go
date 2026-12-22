package cluster

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
)

func i64p(v int64) *int64 { return &v }
func ip(v int) *int       { return &v }

func TestThreeTierTargetPriorityAndStreakLogic(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Register 3 online herdr-core hosts: hc-1, hc-2, hc-3.
	for _, id := range []string{"hc-1", "hc-2", "hc-3"} {
		_ = st.UpsertHost(ctx, domain.Host{
			ID: id, Name: id, TransportMode: "ssh_hc", SSHTarget: "u@" + id + ".ts",
			Online: true, TotalResources: domain.ResourceSpec{Slots: 2},
		})
	}

	probe := func(_ context.Context, from string, target RTTTarget) (time.Duration, error) {
		rtts := map[string]map[string]int64{
			"b1": {"app-1": 120, "hc-1": 80, "hc-2": 40, "hc-3": 30},
			"b2": {"app-1": 15, "hc-1": 10, "hc-2": 20, "hc-3": 90},
		}
		return time.Duration(rtts[from][target.ID]) * time.Millisecond, nil
	}

	// Tier 3: no herdr-app online, no active tasks -> average across all online hc hosts (hc-1, hc-2, hc-3).
	// b1: (80+40+30)/3 = 50ms; b2: (10+20+90)/3 = 40ms.
	r1 := MeasureNodeRTT(ctx, st, "b1", probe)
	r2 := MeasureNodeRTT(ctx, st, "b2", probe)
	if r1.TargetMode != "online_hc" || r1.EffectiveRTTMS != 50 || r2.EffectiveRTTMS != 40 {
		t.Fatalf("Tier 3 online_hc mismatch: r1=%+v r2=%+v", r1, r2)
	}

	// Tier 2: create an active running attempt ONLY on hc-1 -> average over active hc hosts ONLY (hc-1)!
	// b1 -> hc-1 = 80ms; b2 -> hc-1 = 10ms.
	proj, _ := st.CreateProject(ctx, domain.Project{Name: "p", AllowedHosts: []string{"hc-1", "hc-2", "hc-3"}})
	goal, _ := st.CreateGoal(ctx, domain.Goal{ProjectID: proj.ID, Title: "g"})
	_, app, _ := st.CreatePlanRevision(ctx, goal.ID, "s", []domain.Task{{ID: "t1", Title: "T1", Command: []string{"echo"}}}, nil)
	_, _ = st.ApprovePlanRevisionTx(ctx, "c1", app.ID, "alice")
	if _, err := st.ClaimTaskForDispatchTx(ctx, "t1", 0, "hc-1", false, ""); err != nil {
		t.Fatal(err)
	}
	r1 = MeasureNodeRTT(ctx, st, "b1", probe)
	r2 = MeasureNodeRTT(ctx, st, "b2", probe)
	if r1.TargetMode != "active_hc" || r1.EffectiveRTTMS != 80 || r2.EffectiveRTTMS != 10 {
		t.Fatalf("Tier 2 active_hc mismatch: r1=%+v r2=%+v", r1, r2)
	}

	// Tier 1: herdr-app comes online -> overrides active_hc & online_hc!
	// b1 -> app-1 = 120ms; b2 -> app-1 = 15ms.
	_ = st.UpsertHerdrAppPresence(ctx, domain.HerdrAppPresence{
		ClientID:   "app-1",
		ProbeAddr:  "100.64.0.99:7425",
		LastSeenAt: time.Now().UTC(),
		ExpiresAt:  time.Now().UTC().Add(2 * time.Minute),
	})
	r1 = MeasureNodeRTT(ctx, st, "b1", probe)
	r2 = MeasureNodeRTT(ctx, st, "b2", probe)
	if r1.TargetMode != "herdr_app" || r1.EffectiveRTTMS != 120 || r2.EffectiveRTTMS != 15 {
		t.Fatalf("Tier 1 herdr_app mismatch: r1=%+v r2=%+v", r1, r2)
	}

	// Verify StreakTracker requires lt_times=2 CONSECUTIVE rounds >= lt_torr=50ms!
	tracker := NewStreakTracker()
	peers := []domain.ClusterPeer{
		{NodeID: "b1", RaftAddr: "127.0.0.1:1", Voter: true},
		{NodeID: "b2", RaftAddr: "127.0.0.1:2", Voter: true},
		{NodeID: "b3", RaftAddr: "127.0.0.1:3", Voter: true, Witness: true},
	}
	pol := domain.ClusterRTTPolicy{Enabled: true, LTTorrMS: 50, LTTimes: 2, LTTimeoutMS: 60000}

	// Round 1: improvement = 105ms >= 50ms -> streak=1 < 2 -> NO transfer yet!
	if w, _ := tracker.EvaluateRound("b1", r1, map[string]domain.PeerRTTReport{"b2": r2}, peers, pol); w != nil {
		t.Fatalf("must not transfer after only 1 round when lt_times=2")
	}
	// Round 2: brief dip (improvement = 20ms < 50ms) -> resets streak to 0!
	r2Slow := r2
	r2Slow.EffectiveRTTMS = 100
	if w, _ := tracker.EvaluateRound("b1", r1, map[string]domain.PeerRTTReport{"b2": r2Slow}, peers, pol); w != nil {
		t.Fatalf("must reset streak when round misses lt_torr")
	}
	// Round 3: improvement = 105ms -> streak=1 < 2 -> still NO transfer!
	if w, _ := tracker.EvaluateRound("b1", r1, map[string]domain.PeerRTTReport{"b2": r2}, peers, pol); w != nil {
		t.Fatalf("expected streak=1 after reset, not immediate transfer")
	}
	// Round 4: improvement = 105ms -> streak=2 == lt_times -> TRANSFER to b2!
	w, imp := tracker.EvaluateRound("b1", r1, map[string]domain.PeerRTTReport{"b2": r2}, peers, pol)
	if w == nil || w.NodeID != "b2" || imp != 105 {
		t.Fatalf("expected transfer to b2 on 2nd consecutive round, got w=%+v imp=%d", w, imp)
	}
}

func TestAutoRTTClusterTransferAndPartialNamedOverride(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	var mu sync.RWMutex
	// RTT from coord node -> target ID in ms.
	targetRTT := map[string]map[string]int64{
		"b1": {"hc-1": 20, "app-mac": 20},
		"b2": {"hc-1": 20, "app-mac": 20},
		"b3": {"hc-1": 20, "app-mac": 20},
	}
	setRTT := func(m map[string]map[string]int64) {
		mu.Lock()
		defer mu.Unlock()
		targetRTT = m
	}
	probeFn := func(_ context.Context, from string, target RTTTarget) (time.Duration, error) {
		mu.RLock()
		defer mu.RUnlock()
		if row, ok := targetRTT[from]; ok {
			if ms, ok := row[target.ID]; ok {
				return time.Duration(ms) * time.Millisecond, nil
			}
		}
		return 20 * time.Millisecond, nil
	}

	nodesByID := make(map[string]*RaftNode)
	var nodesMu sync.RWMutex
	fetchReport := func(_ context.Context, peer domain.ClusterPeer) (domain.PeerRTTReport, error) {
		nodesMu.RLock()
		rn := nodesByID[peer.NodeID]
		nodesMu.RUnlock()
		return rn.LocalRTTReport(), nil
	}

	startNode := func(id string, bootstrap, witness bool, patch *domain.ClusterRTTPolicyPatch) (*store.Store, *RaftNode) {
		dir := filepath.Join(tmp, id)
		st, err := store.Open(filepath.Join(dir, "cohere.db"))
		if err != nil {
			t.Fatal(err)
		}
		rn, err := StartRaftNode(st, RaftConfig{
			NodeID:            id,
			RaftAddr:          "127.0.0.1:0",
			HTTPURL:           "http://" + id + ".ts:7420",
			StateDir:          dir,
			Bootstrap:         bootstrap,
			Witness:           witness,
			ElectionTimout:    250 * time.Millisecond,
			RTTPolicyPatch:    patch,
			TargetProbe:       probeFn,
			PeerReportFetcher: fetchReport,
		})
		if err != nil {
			t.Fatal(err)
		}
		nodesMu.Lock()
		nodesByID[id] = rn
		nodesMu.Unlock()
		return st, rn
	}

	// b1 starts with lt_torr=80, lt_times=3, lt_timeout=150ms (fast interval for test).
	st1, n1 := startNode("b1", true, false, &domain.ClusterRTTPolicyPatch{
		LTTorrMS:    i64p(80),
		LTTimes:     ip(3),
		LTTimeoutMS: i64p(150),
		UpdatedBy:   "b1",
		UpdatedAt:   time.Now().UTC(),
	})
	defer st1.Close()
	defer n1.Close()
	waitForLeader(t, []*RaftNode{n1}, 5*time.Second)

	st2, n2 := startNode("b2", false, false, nil)
	defer st2.Close()
	defer n2.Close()

	st3, n3 := startNode("b3", false, true, nil)
	defer st3.Close()
	defer n3.Close()

	if err := n1.JoinPeer(ctx, domain.ClusterPeer{NodeID: "b2", RaftAddr: n2.RaftAddr(), HTTPURL: "http://b2.ts:7420", Voter: true}); err != nil {
		t.Fatal(err)
	}
	if err := n1.JoinPeer(ctx, domain.ClusterPeer{NodeID: "b3", RaftAddr: n3.RaftAddr(), HTTPURL: "http://b3.ts:7420", Voter: true, Witness: true}); err != nil {
		t.Fatal(err)
	}

	// Register one online herdr-core host and one online herdr-app client.
	cHost, _ := NewLogCommand("host.upsert", "h-hc1", "alice", domain.Host{
		ID: "hc-1", Name: "gpu-1", TransportMode: "ssh_hc", SSHTarget: "u@gpu-1.ts",
		Online: true, TotalResources: domain.ResourceSpec{Slots: 2},
	})
	_ = n1.Apply(ctx, cHost)
	_ = n1.ReportHerdrAppHeartbeat(ctx, domain.HerdrAppPresence{
		ClientID:   "app-mac",
		ProbeAddr:  "100.64.0.99:7425",
		LastSeenAt: time.Now().UTC(),
		ExpiresAt:  time.Now().UTC().Add(2 * time.Minute),
	})

	// Test partial named-parameter override: b2 overrides ONLY lt_torr=50 (preserving b1's lt_times=3 and lt_timeout=150ms!).
	merged, err := n1.MergeRTTPolicy(ctx, domain.ClusterRTTPolicyPatch{
		LTTorrMS:  i64p(50),
		UpdatedBy: "b2",
		UpdatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if merged.LTTorrMS != 50 || merged.LTTimes != 3 || merged.LTTimeoutMS != 150 || merged.UpdatedBy != "b2" {
		t.Fatalf("partial named override failed: want (50, 3, 150, b2), got %+v", merged)
	}

	// Now degrade b1 -> app-mac to 130ms while b2 -> app-mac is 15ms (improvement=115ms >= 50ms).
	// After 3 consecutive rounds (lt_times=3 * 150ms), leadership MUST automatically transfer to b2!
	setRTT(map[string]map[string]int64{
		"b1": {"hc-1": 10, "app-mac": 130}, // notice hc-1 is fast on b1, but herdr-app online takes priority!
		"b2": {"hc-1": 200, "app-mac": 15},
		"b3": {"hc-1": 10, "app-mac": 5}, // witness is fastest but MUST NEVER win leadership!
	})

	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) && !n2.IsLeader() {
		time.Sleep(50 * time.Millisecond)
	}
	if !n2.IsLeader() {
		t.Fatalf("expected automatic transfer to b2 based on Priority-1 herdr-app RTT after lt_times=3 rounds; b1=%v b2=%v b3=%v", n1.IsLeader(), n2.IsLeader(), n3.IsLeader())
	}
}
