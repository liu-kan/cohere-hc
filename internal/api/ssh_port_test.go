package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/liu-kan/cohere-hc/internal/api"
	"github.com/liu-kan/cohere-hc/internal/cluster"
	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

type spySSHProbeTransport struct {
	*transport.MockTransport
	mu         sync.Mutex
	probedPort map[string]int
}

func (s *spySSHProbeTransport) ProbeHost(ctx context.Context, target transport.HostTarget) (transport.HostIdentity, error) {
	s.mu.Lock()
	if s.probedPort == nil {
		s.probedPort = make(map[string]int)
	}
	s.probedPort[target.SSHTarget] = target.SSHPort
	s.mu.Unlock()
	if target.HostID == "" {
		// Return deterministic host identity keyed by SSHTarget for host.add_ssh tests.
		return transport.HostIdentity{
			CoreID:   "core-" + target.SSHTarget,
			CoreName: target.SSHTarget,
			Online:   true,
		}, nil
	}
	return s.MockTransport.ProbeHost(ctx, target)
}

func TestClusterAnnouncedSSHPortPersistenceAndHostInheritance(t *testing.T) {
	ctx := context.Background()
	spy := &spySSHProbeTransport{MockTransport: transport.NewMockTransport()}
	tokens := api.ServerTokens{HumanToken: "h-tok", AgentToken: "a-tok", ClusterSecret: "c-sec"}

	type nodePack struct {
		id    string
		st    *store.Store
		rn    *cluster.RaftNode
		coord *api.Coordinator
		srv   *httptest.Server
	}

	startNode := func(id string, bootstrap bool, sshPort int) *nodePack {
		d := t.TempDir()
		st, err := store.Open(filepath.Join(d, "cohere.db"))
		if err != nil {
			t.Fatal(err)
		}
		var h http.Handler
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if h == nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			h.ServeHTTP(w, r)
		}))
		rn, err := cluster.StartRaftNode(st, cluster.RaftConfig{
			NodeID:         id,
			RaftAddr:       "127.0.0.1:0",
			HTTPURL:        ts.URL,
			SSHPort:        sshPort,
			StateDir:       d,
			Bootstrap:      bootstrap,
			ElectionTimout: 250 * time.Millisecond,
		})
		if err != nil {
			ts.Close()
			t.Fatal(err)
		}
		coord := api.NewClusterCoordinator(st, spy, d, rn)
		h = api.NewServer(coord, tokens).Handler()
		return &nodePack{id: id, st: st, rn: rn, coord: coord, srv: ts}
	}

	b1 := startNode("b1", true, 2201)
	defer func() { b1.srv.Close(); _ = b1.rn.Close(); _ = b1.st.Close() }()
	ld := time.Now().Add(8 * time.Second)
	for time.Now().Before(ld) && (!b1.rn.IsLeader() || b1.rn.VerifyLeader() != nil) {
		time.Sleep(50 * time.Millisecond)
	}
	if !b1.rn.IsLeader() {
		t.Fatalf("b1 failed to become leader")
	}

	b2 := startNode("b2", false, 2222)
	defer func() { b2.srv.Close(); _ = b2.rn.Close(); _ = b2.st.Close() }()

	cli := api.NewClient(api.ClientConfig{
		CoordinatorURLs: []string{b1.srv.URL, b2.srv.URL},
		Token:           "h-tok",
		ClusterSecret:   "c-sec",
		Role:            domain.RoleHuman,
		ActorName:       "alice",
	})

	// Join b2 announcing SSHPort 2222.
	if err := cli.ClusterJoin(ctx, domain.ClusterPeer{
		NodeID:   "b2",
		RaftAddr: b2.rn.RaftAddr(),
		HTTPURL:  b2.srv.URL,
		SSHPort:  2222,
		Voter:    true,
	}); err != nil {
		t.Fatalf("join b2: %v", err)
	}

	// Wait briefly for b1 self-registration & Raft replication to b2.
	var gotB1, gotB2 int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		peers, err := b2.st.ListClusterPeers(ctx)
		if err == nil {
			gotB1, gotB2 = 0, 0
			for _, p := range peers {
				if p.NodeID == "b1" {
					gotB1 = p.SSHPort
				}
				if p.NodeID == "b2" {
					gotB2 = p.SSHPort
				}
			}
			if gotB1 == 2201 && gotB2 == 2222 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if gotB1 != 2201 || gotB2 != 2222 {
		t.Fatalf("expected replicated SSH ports b1=2201 b2=2222 on b2 store, got b1=%d b2=%d", gotB1, gotB2)
	}

	// Simulating restart without --ssh-port (SSHPort=0) must PRESERVE persisted ssh_port=2222!
	if err := cli.ClusterJoin(ctx, domain.ClusterPeer{
		NodeID:   "b2",
		RaftAddr: b2.rn.RaftAddr(),
		HTTPURL:  b2.srv.URL,
		SSHPort:  0,
		Voter:    true,
	}); err != nil {
		t.Fatalf("re-join b2 without ssh_port: %v", err)
	}
	stCluster, err := cli.ClusterStatus(ctx)
	if err != nil {
		t.Fatalf("cluster status: %v", err)
	}
	for _, p := range stCluster.Peers {
		if p.NodeID == "b2" && p.SSHPort != 2222 {
			t.Fatalf("expected b2 persisted ssh_port 2222 to be preserved on empty update, got %d", p.SSHPort)
		}
	}

	// Adding execution host "liuk@b2" WITHOUT specifying --ssh-port automatically inherits 2222 from cluster_peers!
	addResp, err := cli.Command(ctx, "cmd-add-b2", "host.add_ssh", map[string]any{
		"ssh_target": "liuk@b2",
	})
	if err != nil {
		t.Fatalf("host.add_ssh liuk@b2: %v", err)
	}
	var added domain.Host
	_ = json.Unmarshal(addResp.Result, &added)
	if added.SSHPort != 2222 {
		t.Fatalf("expected host liuk@b2 to inherit ssh_port=2222 from cluster peer, got %+v", added)
	}
	spy.mu.Lock()
	probed := spy.probedPort["liuk@b2"]
	spy.mu.Unlock()
	if probed != 2222 {
		t.Fatalf("expected ProbeHost to use inherited ssh_port=2222, got %d", probed)
	}

	// Explicit port in user@host:port syntax works too and persists!
	addResp2, err := cli.Command(ctx, "cmd-add-c", "host.add_ssh", map[string]any{
		"ssh_target": "liuk@100.64.0.9:2299",
	})
	if err != nil {
		t.Fatalf("host.add_ssh explicit port: %v", err)
	}
	var addedC domain.Host
	_ = json.Unmarshal(addResp2.Result, &addedC)
	if addedC.SSHTarget != "liuk@100.64.0.9" || addedC.SSHPort != 2299 {
		t.Fatalf("expected normalized target liuk@100.64.0.9 port 2299, got %+v", addedC)
	}
}
