package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/hashicorp/raft"
	raftboltdb "github.com/hashicorp/raft-boltdb/v2"
	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
)

// Applier unifies single-node local execution and embedded Raft replicated execution.
type Applier interface {
	Apply(ctx context.Context, cmd LogCommand) ApplyResult
	IsLeader() bool
	IsWitness() bool
	VerifyLeader() error
	Term() uint64
	LeaderCh() <-chan bool
	Status() domain.ClusterStatus
	JoinPeer(ctx context.Context, peer domain.ClusterPeer) error
	RemovePeer(ctx context.Context, nodeID string) error
	TransferLeadership() error
	Close() error
}

// SingleApplier executes commands directly against local SQLite with zero Raft overhead.
type SingleApplier struct {
	Store    *store.Store
	NodeID   string
	HTTPURL  string
	leaderCh chan bool
}

func NewSingleApplier(st *store.Store, nodeID, httpURL string) *SingleApplier {
	if nodeID == "" {
		nodeID = "local"
	}
	return &SingleApplier{
		Store:    st,
		NodeID:   nodeID,
		HTTPURL:  httpURL,
		leaderCh: make(chan bool),
	}
}

func (s *SingleApplier) Apply(ctx context.Context, cmd LogCommand) ApplyResult {
	return ApplyToStore(ctx, s.Store, cmd, 1)
}
func (s *SingleApplier) IsLeader() bool          { return true }
func (s *SingleApplier) IsWitness() bool         { return false }
func (s *SingleApplier) VerifyLeader() error     { return nil }
func (s *SingleApplier) Term() uint64            { return 1 }
func (s *SingleApplier) LeaderCh() <-chan bool   { return s.leaderCh }
func (s *SingleApplier) TransferLeadership() error { return nil }
func (s *SingleApplier) Close() error            { return nil }
func (s *SingleApplier) JoinPeer(_ context.Context, _ domain.ClusterPeer) error {
	return errors.New("cluster join requires coordinator running with --mode cluster")
}
func (s *SingleApplier) RemovePeer(_ context.Context, _ string) error {
	return errors.New("cluster remove requires coordinator running with --mode cluster")
}
func (s *SingleApplier) Status() domain.ClusterStatus {
	return domain.ClusterStatus{
		Mode:          "single",
		NodeID:        s.NodeID,
		Role:          "single",
		Witness:       false,
		HasQuorum:     true,
		Term:          1,
		LeaderID:      s.NodeID,
		LeaderHTTPURL: s.HTTPURL,
		Peers: []domain.ClusterPeer{{
			NodeID:  s.NodeID,
			HTTPURL: s.HTTPURL,
			Voter:   true,
		}},
	}
}

// RaftConfig configures an embedded Raft coordinator node.
type RaftConfig struct {
	NodeID         string
	RaftAddr       string // e.g. 100.64.0.1:7421
	AdvertiseAddr  string // optional; defaults to RaftAddr
	HTTPURL        string // e.g. http://100.64.0.1:7420
	StateDir       string
	Bootstrap      bool
	Witness        bool
	ApplyTimeout   time.Duration
	ElectionTimout time.Duration
}

// RaftNode embeds hashicorp/raft + BoltDB log store + SQLiteFSM.
type RaftNode struct {
	cfg       RaftConfig
	store     *store.Store
	fsm       *SQLiteFSM
	raft      *raft.Raft
	logStore  *raftboltdb.BoltStore
	transport *raft.NetworkTransport
	stopCh    chan struct{}
	closeOnce sync.Once
}

// StartRaftNode starts an embedded Raft node backed by BoltDB logs and SQLiteFSM.
func StartRaftNode(st *store.Store, cfg RaftConfig) (*RaftNode, error) {
	if cfg.NodeID == "" {
		return nil, errors.New("raft node_id is required")
	}
	if cfg.RaftAddr == "" {
		return nil, errors.New("raft_addr is required")
	}
	if cfg.ApplyTimeout <= 0 {
		cfg.ApplyTimeout = 10 * time.Second
	}
	raftDir := filepath.Join(cfg.StateDir, "raft")
	if err := os.MkdirAll(raftDir, 0o700); err != nil {
		return nil, err
	}

	rcfg := raft.DefaultConfig()
	rcfg.LocalID = raft.ServerID(cfg.NodeID)
	rcfg.Logger = hclog.New(&hclog.LoggerOptions{Name: "cohere-raft", Output: io.Discard, Level: hclog.Error})
	if cfg.ElectionTimout > 0 {
		rcfg.HeartbeatTimeout = cfg.ElectionTimout
		rcfg.ElectionTimeout = cfg.ElectionTimout
		rcfg.LeaderLeaseTimeout = cfg.ElectionTimout / 2
	}
	if cfg.Witness {
		// Make witness slightly slower to call elections so full coordinators win naturally.
		rcfg.ElectionTimeout = rcfg.ElectionTimeout * 2
	}

	boltPath := filepath.Join(raftDir, "raft.db")
	boltStore, err := raftboltdb.NewBoltStore(boltPath)
	if err != nil {
		return nil, fmt.Errorf("open raft boltdb: %w", err)
	}
	snapStore, err := raft.NewFileSnapshotStoreWithLogger(raftDir, 3, rcfg.Logger)
	if err != nil {
		boltStore.Close()
		return nil, fmt.Errorf("open raft snapshot store: %w", err)
	}

	var advAddr net.Addr
	if cfg.AdvertiseAddr != "" {
		resolved, err := net.ResolveTCPAddr("tcp", cfg.AdvertiseAddr)
		if err != nil {
			boltStore.Close()
			return nil, fmt.Errorf("resolve raft advertise addr %q: %w", cfg.AdvertiseAddr, err)
		}
		advAddr = resolved
	}
	tr, err := raft.NewTCPTransportWithLogger(cfg.RaftAddr, advAddr, 5, 10*time.Second, rcfg.Logger)
	if err != nil {
		boltStore.Close()
		return nil, fmt.Errorf("bind raft tcp transport %q: %w", cfg.RaftAddr, err)
	}
	// Resolve actual bound address when port 0 is used in tests.
	actualAddr := string(tr.LocalAddr())
	cfg.RaftAddr = actualAddr
	if cfg.AdvertiseAddr == "" {
		cfg.AdvertiseAddr = actualAddr
	}

	fsm := NewSQLiteFSM(st)
	r, err := raft.NewRaft(rcfg, fsm, boltStore, boltStore, snapStore, tr)
	if err != nil {
		tr.Close()
		boltStore.Close()
		return nil, fmt.Errorf("start raft: %w", err)
	}

	hasState, err := raft.HasExistingState(boltStore, boltStore, snapStore)
	if err != nil {
		_ = r.Shutdown().Error()
		tr.Close()
		boltStore.Close()
		return nil, err
	}
	if cfg.Bootstrap && !hasState {
		boot := raft.Configuration{
			Servers: []raft.Server{
				{
					Suffrage: raft.Voter,
					ID:       raft.ServerID(cfg.NodeID),
					Address:  raft.ServerAddress(actualAddr),
				},
			},
		}
		if f := r.BootstrapCluster(boot); f.Error() != nil && !errors.Is(f.Error(), raft.ErrCantBootstrap) {
			_ = r.Shutdown().Error()
			tr.Close()
			boltStore.Close()
			return nil, fmt.Errorf("bootstrap raft cluster: %w", f.Error())
		}
	}

	node := &RaftNode{
		cfg:       cfg,
		store:     st,
		fsm:       fsm,
		raft:      r,
		logStore:  boltStore,
		transport: tr,
		stopCh:    make(chan struct{}),
	}

	// Self-register HTTP metadata once leader is ready, and if witness accidentally wins
	// leadership, immediately hand leadership over to a non-witness full voter.
	go node.maintainRole()
	return node, nil
}

func (n *RaftNode) maintainRole() {
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	registered := false
	for {
		select {
		case <-n.stopCh:
			return
		case <-ticker.C:
			if n.raft.State() != raft.Leader {
				continue
			}
			if !registered {
				cmd, _ := NewLogCommand("cluster.upsert_peer", "peer_self_"+n.cfg.NodeID, "system", domain.ClusterPeer{
					NodeID:   n.cfg.NodeID,
					RaftAddr: n.cfg.RaftAddr,
					HTTPURL:  n.cfg.HTTPURL,
					Voter:    true,
					Witness:  n.cfg.Witness,
				})
				res := n.Apply(context.Background(), cmd)
				if res.Err == nil {
					registered = true
				}
			}
			if n.cfg.Witness {
				// Witness should yield leadership to a healthy non-witness voter whenever one is available.
				peers, err := n.store.ListClusterPeers(context.Background())
				if err == nil {
					for _, p := range peers {
						if p.NodeID != n.cfg.NodeID && p.Voter && !p.Witness && p.RaftAddr != "" {
							if err := n.raft.LeadershipTransferToServer(raft.ServerID(p.NodeID), raft.ServerAddress(p.RaftAddr)).Error(); err == nil {
								break
							}
						}
					}
				}
			}
		}
	}
}

func (n *RaftNode) RaftAddr() string { return n.cfg.RaftAddr }

func (n *RaftNode) Apply(_ context.Context, cmd LogCommand) ApplyResult {
	if n.raft.State() != raft.Leader {
		_, leaderID := n.raft.LeaderWithID()
		if leaderID == "" {
			return ApplyResult{StatusCode: 503, Err: ErrNoQuorumLeader}
		}
		return ApplyResult{StatusCode: 307, Err: ErrNotLeader}
	}
	if cmd.Now.IsZero() {
		cmd.Now = time.Now().UTC()
	}
	raw, err := json.Marshal(cmd)
	if err != nil {
		return ApplyResult{StatusCode: 400, Err: err}
	}
	fut := n.raft.Apply(raw, n.cfg.ApplyTimeout)
	if err := fut.Error(); err != nil {
		if errors.Is(err, raft.ErrNotLeader) || errors.Is(err, raft.ErrLeadershipLost) {
			return ApplyResult{StatusCode: 503, Err: ErrNoQuorumLeader}
		}
		return ApplyResult{StatusCode: 500, Err: err}
	}
	res, ok := fut.Response().(ApplyResult)
	if !ok {
		return ApplyResult{StatusCode: 500, Err: fmt.Errorf("unexpected fsm response type %T", fut.Response())}
	}
	return res
}

func (n *RaftNode) IsLeader() bool          { return n.raft.State() == raft.Leader }
func (n *RaftNode) IsWitness() bool         { return n.cfg.Witness }
func (n *RaftNode) VerifyLeader() error     { return n.raft.VerifyLeader().Error() }
func (n *RaftNode) Term() uint64            { return n.raft.CurrentTerm() }
func (n *RaftNode) LeaderCh() <-chan bool   { return n.raft.LeaderCh() }
func (n *RaftNode) TransferLeadership() error { return n.raft.LeadershipTransfer().Error() }

// SnapshotNow triggers an immediate Raft snapshot (useful for testing and compaction).
func (n *RaftNode) SnapshotNow() error {
	return n.raft.Snapshot().Error()
}

func (n *RaftNode) JoinPeer(ctx context.Context, peer domain.ClusterPeer) error {
	if n.raft.State() != raft.Leader {
		return ErrNotLeader
	}
	if peer.NodeID == "" || peer.RaftAddr == "" {
		return errors.New("peer node_id and raft_addr are required")
	}
	var fut raft.IndexFuture
	if peer.Voter || peer.Witness {
		fut = n.raft.AddVoter(raft.ServerID(peer.NodeID), raft.ServerAddress(peer.RaftAddr), 0, 10*time.Second)
	} else {
		fut = n.raft.AddNonvoter(raft.ServerID(peer.NodeID), raft.ServerAddress(peer.RaftAddr), 0, 10*time.Second)
	}
	if err := fut.Error(); err != nil {
		return err
	}
	cmd, err := NewLogCommand("cluster.upsert_peer", "peer_join_"+peer.NodeID+"_"+fmt.Sprint(time.Now().UnixNano()), "system", peer)
	if err != nil {
		return err
	}
	res := n.Apply(ctx, cmd)
	return res.Err
}

func (n *RaftNode) RemovePeer(ctx context.Context, nodeID string) error {
	if n.raft.State() != raft.Leader {
		return ErrNotLeader
	}
	if err := n.raft.RemoveServer(raft.ServerID(nodeID), 0, 10*time.Second).Error(); err != nil {
		return err
	}
	cmd, _ := NewLogCommand("cluster.delete_peer", "peer_rm_"+nodeID+"_"+fmt.Sprint(time.Now().UnixNano()), "system", map[string]string{"node_id": nodeID})
	return n.Apply(ctx, cmd).Err
}

func (n *RaftNode) Status() domain.ClusterStatus {
	leaderAddr, leaderID := n.raft.LeaderWithID()
	stateStr := strings.ToLower(n.raft.State().String())
	hasQuorum := leaderID != ""
	if n.raft.State() == raft.Leader {
		if err := n.raft.VerifyLeader().Error(); err != nil {
			hasQuorum = false
		}
	}

	metaMap := make(map[string]domain.ClusterPeer)
	if stored, err := n.store.ListClusterPeers(context.Background()); err == nil {
		for _, p := range stored {
			metaMap[p.NodeID] = p
		}
	}

	var peers []domain.ClusterPeer
	if cf := n.raft.GetConfiguration(); cf.Error() == nil {
		for _, srv := range cf.Configuration().Servers {
			id := string(srv.ID)
			p := domain.ClusterPeer{
				NodeID:   id,
				RaftAddr: string(srv.Address),
				Voter:    srv.Suffrage == raft.Voter,
			}
			if m, ok := metaMap[id]; ok {
				p.HTTPURL = m.HTTPURL
				p.Witness = m.Witness
			}
			if id == n.cfg.NodeID {
				p.HTTPURL = n.cfg.HTTPURL
				p.Witness = n.cfg.Witness
			}
			peers = append(peers, p)
		}
	}

	leaderHTTP := ""
	if leaderID != "" {
		if string(leaderID) == n.cfg.NodeID {
			leaderHTTP = n.cfg.HTTPURL
		} else if m, ok := metaMap[string(leaderID)]; ok {
			leaderHTTP = m.HTTPURL
		}
	}

	return domain.ClusterStatus{
		Mode:          "cluster",
		NodeID:        n.cfg.NodeID,
		Role:          stateStr,
		Witness:       n.cfg.Witness,
		HasQuorum:     hasQuorum,
		Term:          n.raft.CurrentTerm(),
		CommitIndex:   n.raft.CommitIndex(),
		AppliedIndex:  n.raft.AppliedIndex(),
		LeaderID:      string(leaderID),
		LeaderRaft:    string(leaderAddr),
		LeaderHTTPURL: leaderHTTP,
		Peers:         peers,
	}
}

func (n *RaftNode) Close() error {
	var err error
	n.closeOnce.Do(func() {
		close(n.stopCh)
		if f := n.raft.Shutdown(); f.Error() != nil {
			err = f.Error()
		}
		_ = n.transport.Close()
		_ = n.logStore.Close()
	})
	return err
}

// RecoverSingleNode explicitly downgrades an offline stranded Raft node's state directory
// back into a single-node authoritative cluster (for intentional isolated recovery only).
func RecoverSingleNode(st *store.Store, stateDir, nodeID, raftAddr string) error {
	if nodeID == "" || raftAddr == "" {
		return errors.New("node_id and raft_addr are required for recover-single")
	}
	raftDir := filepath.Join(stateDir, "raft")
	rcfg := raft.DefaultConfig()
	rcfg.LocalID = raft.ServerID(nodeID)
	rcfg.Logger = hclog.New(&hclog.LoggerOptions{Name: "cohere-recover", Output: io.Discard, Level: hclog.Error})

	boltStore, err := raftboltdb.NewBoltStore(filepath.Join(raftDir, "raft.db"))
	if err != nil {
		return err
	}
	defer boltStore.Close()

	snapStore, err := raft.NewFileSnapshotStoreWithLogger(raftDir, 3, rcfg.Logger)
	if err != nil {
		return err
	}

	_, tr := raft.NewInmemTransport(raft.ServerAddress(raftAddr))
	defer tr.Close()

	cfg := raft.Configuration{
		Servers: []raft.Server{{
			Suffrage: raft.Voter,
			ID:       raft.ServerID(nodeID),
			Address:  raft.ServerAddress(raftAddr),
		}},
	}
	return raft.RecoverCluster(rcfg, NewSQLiteFSM(st), boltStore, boltStore, snapStore, tr, cfg)
}
