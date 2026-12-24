package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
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
	MergeRTTPolicy(ctx context.Context, patch domain.ClusterRTTPolicyPatch) (domain.ClusterRTTPolicy, error)
	ReportHerdrAppHeartbeat(ctx context.Context, presence domain.HerdrAppPresence) error
	LocalRTTReport() domain.PeerRTTReport
	Close() error
}

// SingleApplier executes commands directly against local SQLite with zero Raft overhead.
type SingleApplier struct {
	Store    *store.Store
	NodeID   string
	HTTPURL  string
	SSHPort  int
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
func (s *SingleApplier) MergeRTTPolicy(ctx context.Context, patch domain.ClusterRTTPolicyPatch) (domain.ClusterRTTPolicy, error) {
	return s.Store.MergeClusterRTTPolicy(ctx, patch)
}
func (s *SingleApplier) ReportHerdrAppHeartbeat(ctx context.Context, presence domain.HerdrAppPresence) error {
	return s.Store.UpsertHerdrAppPresence(ctx, presence)
}
func (s *SingleApplier) LocalRTTReport() domain.PeerRTTReport {
	return domain.PeerRTTReport{NodeID: s.NodeID, TargetMode: "none", EffectiveRTTMS: 0, MeasuredAt: time.Now().UTC()}
}
func (s *SingleApplier) Close() error { return nil }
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
			SSHPort: s.SSHPort,
			Voter:   true,
		}},
	}
}

const (
	defaultRaftCommitTimeout   = time.Second
	defaultRaftElectionTimeout = 1500 * time.Millisecond
)

// RaftConfig configures an embedded Raft coordinator node.
type RaftConfig struct {
	NodeID            string
	RaftAddr          string // e.g. 100.64.0.1:7421
	AdvertiseAddr     string // optional; defaults to RaftAddr
	HTTPURL           string // e.g. http://100.64.0.1:7420
	SSHPort           int    // announced local SSH port (0 = default 22 / ssh_config)
	StateDir          string
	Bootstrap         bool
	Witness           bool
	ApplyTimeout      time.Duration
	CommitTimeout     time.Duration                 // idle interval for sending the commit index to followers
	ElectionTimout    time.Duration                 // base for heartbeat, election and leader lease timeouts
	RTTPolicyPatch    *domain.ClusterRTTPolicyPatch // only explicitly set fields override existing cluster policy
	TargetProbe       TargetProbeFunc
	PeerReportFetcher func(ctx context.Context, peer domain.ClusterPeer) (domain.PeerRTTReport, error)
}

// RaftNode embeds hashicorp/raft + BoltDB log store + SQLiteFSM.
type RaftNode struct {
	cfg              RaftConfig
	hasExistingState bool
	store            *store.Store
	fsm              *SQLiteFSM
	raft             *raft.Raft
	logStore         *raftboltdb.BoltStore
	transport        *raft.NetworkTransport
	stopCh           chan struct{}
	closeOnce        sync.Once
	rttMu            sync.RWMutex
	localRTT         domain.PeerRTTReport
	streaks          *StreakTracker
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
	if cfg.CommitTimeout == 0 {
		cfg.CommitTimeout = defaultRaftCommitTimeout
	}
	if cfg.ElectionTimout <= 0 {
		cfg.ElectionTimout = defaultRaftElectionTimeout
	}
	rcfg := raft.DefaultConfig()
	rcfg.LocalID = raft.ServerID(cfg.NodeID)
	rcfg.Logger = hclog.New(&hclog.LoggerOptions{Name: "cohere-raft", Output: io.Discard, Level: hclog.Error})
	rcfg.CommitTimeout = cfg.CommitTimeout
	rcfg.HeartbeatTimeout = cfg.ElectionTimout
	rcfg.ElectionTimeout = cfg.ElectionTimout
	rcfg.LeaderLeaseTimeout = cfg.ElectionTimout / 2
	if cfg.Witness {
		// Make witness slightly slower to call elections so full coordinators win naturally.
		rcfg.ElectionTimeout = rcfg.ElectionTimeout * 2
	}

	if err := raft.ValidateConfig(rcfg); err != nil {
		return nil, fmt.Errorf("invalid Raft configuration: %w", err)
	}
	raftDir := filepath.Join(cfg.StateDir, "raft")
	if err := os.MkdirAll(raftDir, 0o700); err != nil {
		return nil, err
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
		cfg:              cfg,
		hasExistingState: hasState,
		store:            st,
		fsm:              fsm,
		raft:             r,
		logStore:         boltStore,
		transport:        tr,
		stopCh:           make(chan struct{}),
		localRTT:         domain.PeerRTTReport{NodeID: cfg.NodeID, TargetMode: "none", EffectiveRTTMS: -1},
		streaks:          NewStreakTracker(),
	}

	// Self-register HTTP metadata, periodically measure RTT to priority targets (herdr-app -> active hc -> online hc),
	// yield leadership if witness, and transfer leadership after lt_times consecutive rounds improving by >= lt_torr.
	go node.maintainRole()
	return node, nil
}

func (n *RaftNode) maintainRole() {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	registered := false
	policyPublished := false
	var lastRTTEval time.Time
	lastRole := ""
	lastLeader := ""
	lastPeerCount := -1

	for {
		select {
		case <-n.stopCh:
			return
		case <-ticker.C:
			// Role maintenance uses the local Raft view. Verifying quorum here would
			// send an immediate heartbeat on every tick.
			st := n.status(false)
			if st.Role != lastRole || st.LeaderID != lastLeader || len(st.Peers) != lastPeerCount {
				log.Printf("[cluster] node=%s role=%s term=%d leader=%s (%s) peers=%d",
					n.cfg.NodeID, st.Role, st.Term, st.LeaderID, st.LeaderHTTPURL, len(st.Peers))
				lastRole = st.Role
				lastLeader = st.LeaderID
				lastPeerCount = len(st.Peers)
			}
			policy := n.effectiveRTTPolicy()
			evalInterval := time.Duration(policy.LTTimeoutMS) * time.Millisecond
			if evalInterval < 50*time.Millisecond {
				evalInterval = 50 * time.Millisecond
			}

			// Measure local RTT toward the active priority target set on ALL nodes every lt_timeout.
			now := time.Now()
			if lastRTTEval.IsZero() || now.Sub(lastRTTEval) >= evalInterval {
				probeCtx, probeCancel := context.WithTimeout(context.Background(), 3*time.Second)
				rep := MeasureNodeRTT(probeCtx, n.store, n.cfg.NodeID, n.cfg.TargetProbe)
				probeCancel()
				n.rttMu.Lock()
				n.localRTT = rep
				n.rttMu.Unlock()
				lastRTTEval = now

				if n.raft.State() == raft.Leader && !n.cfg.Witness && policy.Enabled && policy.LTTorrMS > 0 && len(st.Peers) > 1 {
					n.evaluateRTTTransfer(st.Peers, rep, policy)
				} else if n.raft.State() != raft.Leader {
					n.rttMu.Lock()
					n.streaks.Reset()
					n.rttMu.Unlock()
				}
			}

			if n.raft.State() != raft.Leader {
				continue
			}

			if !registered {
				cmd, _ := NewLogCommand("cluster.upsert_peer", fmt.Sprintf("peer_self_%s_%d", n.cfg.NodeID, n.cfg.SSHPort), "system", domain.ClusterPeer{
					NodeID:   n.cfg.NodeID,
					RaftAddr: n.cfg.RaftAddr,
					HTTPURL:  n.cfg.HTTPURL,
					SSHPort:  n.cfg.SSHPort,
					Voter:    true,
					Witness:  n.cfg.Witness,
				})
				res := n.Apply(context.Background(), cmd)
				if res.Err == nil {
					registered = true
				}
			}

			// Initialize cluster RTT policy (applying any explicit startup patch from this bootstrap/restarted leader).
			if !policyPublished {
				existing, err := n.store.GetClusterRTTPolicy(context.Background())
				if errors.Is(err, store.ErrNotFound) {
					patch := domain.ClusterRTTPolicyPatch{UpdatedBy: n.cfg.NodeID, UpdatedAt: time.Now().UTC()}
					if n.cfg.RTTPolicyPatch != nil {
						patch = *n.cfg.RTTPolicyPatch
					}
					if _, mErr := n.MergeRTTPolicy(context.Background(), patch); mErr == nil {
						policyPublished = true
					}
				} else if n.cfg.RTTPolicyPatch != nil && !n.cfg.RTTPolicyPatch.IsEmpty() && n.cfg.RTTPolicyPatch.UpdatedAt.After(existing.UpdatedAt) {
					if _, mErr := n.MergeRTTPolicy(context.Background(), *n.cfg.RTTPolicyPatch); mErr == nil {
						policyPublished = true
					}
				} else {
					policyPublished = true
				}
			}

			if n.cfg.Witness {
				// Witness yields leadership to a REACHABLE non-witness voter so a dead peer never stalls handover.
				n.yieldToHealthyVoter(2 * time.Second)
			}
		}
	}
}

func (n *RaftNode) effectiveRTTPolicy() domain.ClusterRTTPolicy {
	if p, err := n.store.GetClusterRTTPolicy(context.Background()); err == nil {
		return p
	}
	def := domain.DefaultClusterRTTPolicy(n.cfg.NodeID)
	if n.cfg.RTTPolicyPatch != nil {
		if n.cfg.RTTPolicyPatch.LTTorrMS != nil {
			def.LTTorrMS = *n.cfg.RTTPolicyPatch.LTTorrMS
			def.Enabled = def.LTTorrMS > 0
		}
		if n.cfg.RTTPolicyPatch.LTTimes != nil && *n.cfg.RTTPolicyPatch.LTTimes >= 1 {
			def.LTTimes = *n.cfg.RTTPolicyPatch.LTTimes
		}
		if n.cfg.RTTPolicyPatch.LTTimeoutMS != nil && *n.cfg.RTTPolicyPatch.LTTimeoutMS > 0 {
			def.LTTimeoutMS = *n.cfg.RTTPolicyPatch.LTTimeoutMS
		}
	}
	return def
}

func (n *RaftNode) evaluateRTTTransfer(peers []domain.ClusterPeer, selfRep domain.PeerRTTReport, policy domain.ClusterRTTPolicy) {
	fetcher := n.cfg.PeerReportFetcher
	if fetcher == nil {
		fetcher = DefaultPeerReportFetcher
	}

	reports := make(map[string]domain.PeerRTTReport)
	fetchCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, p := range peers {
		if p.NodeID == n.cfg.NodeID || !p.Voter || p.Witness {
			continue
		}
		if rep, err := fetcher(fetchCtx, p); err == nil {
			reports[p.NodeID] = rep
		}
	}

	n.rttMu.Lock()
	best, improvement := n.streaks.EvaluateRound(n.cfg.NodeID, selfRep, reports, peers, policy)
	n.rttMu.Unlock()
	if best == nil {
		return
	}

	log.Printf("[cluster] rtt auto-transfer: %s -> %s (mode=%s, improvement=%dms, target_raft=%s)",
		n.cfg.NodeID, best.NodeID, selfRep.TargetMode, improvement, best.RaftAddr)
	_ = n.raft.LeadershipTransferToServer(raft.ServerID(best.NodeID), raft.ServerAddress(best.RaftAddr)).Error()
}

func (n *RaftNode) LocalRTTReport() domain.PeerRTTReport {
	n.rttMu.RLock()
	defer n.rttMu.RUnlock()
	cp := n.localRTT
	if len(n.localRTT.TargetRTTs) > 0 {
		cp.TargetRTTs = make(map[string]int64, len(n.localRTT.TargetRTTs))
		for k, v := range n.localRTT.TargetRTTs {
			cp.TargetRTTs[k] = v
		}
	}
	return cp
}

func (n *RaftNode) MergeRTTPolicy(ctx context.Context, patch domain.ClusterRTTPolicyPatch) (domain.ClusterRTTPolicy, error) {
	if n.raft.State() != raft.Leader {
		return domain.ClusterRTTPolicy{}, ErrNotLeader
	}
	if patch.UpdatedAt.IsZero() {
		patch.UpdatedAt = time.Now().UTC()
	}
	cmd, err := NewLogCommand("cluster.set_rtt_policy", "rtt_pol_"+fmt.Sprint(time.Now().UnixNano()), patch.UpdatedBy, patch)
	if err != nil {
		return domain.ClusterRTTPolicy{}, err
	}
	res := n.Apply(ctx, cmd)
	if res.Err != nil {
		return domain.ClusterRTTPolicy{}, res.Err
	}
	var merged domain.ClusterRTTPolicy
	_ = json.Unmarshal(res.Result, &merged)
	log.Printf("[cluster] rtt policy updated by=%s: lt_torr=%dms lt_times=%d lt_timeout=%dms enabled=%t",
		merged.UpdatedBy, merged.LTTorrMS, merged.LTTimes, merged.LTTimeoutMS, merged.Enabled)
	return merged, nil
}

func (n *RaftNode) ReportHerdrAppHeartbeat(ctx context.Context, presence domain.HerdrAppPresence) error {
	if n.raft.State() != raft.Leader {
		return ErrNotLeader
	}
	cmd, err := NewLogCommand("cluster.herdr_app_heartbeat", "happ_"+presence.ClientID+"_"+fmt.Sprint(time.Now().UnixNano()), "herdr-app", presence)
	if err != nil {
		return err
	}
	return n.Apply(ctx, cmd).Err
}

func (n *RaftNode) RaftAddr() string       { return n.cfg.RaftAddr }
func (n *RaftNode) HasExistingState() bool { return n.hasExistingState }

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

// yieldToHealthyVoter transfers Raft leadership to the first TCP-reachable non-witness voter.
// Skipping unreachable peers avoids blocking LeadershipTransferToServer on a dead node.
func (n *RaftNode) yieldToHealthyVoter(maxWait time.Duration) bool {
	if n.raft.State() != raft.Leader {
		return false
	}
	peers, err := n.store.ListClusterPeers(context.Background())
	if err != nil {
		return false
	}
	deadline := time.Now().Add(maxWait)
	for _, p := range peers {
		if time.Now().After(deadline) {
			break
		}
		if p.NodeID == n.cfg.NodeID || !p.Voter || p.Witness || p.RaftAddr == "" {
			continue
		}
		conn, dErr := net.DialTimeout("tcp", p.RaftAddr, 300*time.Millisecond)
		if dErr != nil {
			continue
		}
		_ = conn.Close()
		if err := n.raft.LeadershipTransferToServer(raft.ServerID(p.NodeID), raft.ServerAddress(p.RaftAddr)).Error(); err == nil {
			log.Printf("[cluster] node %s transferred leadership -> %s (%s)", n.cfg.NodeID, p.NodeID, p.RaftAddr)
			return true
		}
	}
	return false
}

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
	// Detect whether this peer is newly joining or rejoining/updating metadata (e.g. toggling --witness or --ssh-port).
	var prevPeer *domain.ClusterPeer
	if existing, err := n.store.ListClusterPeers(ctx); err == nil {
		for i := range existing {
			if existing[i].NodeID == peer.NodeID {
				cp := existing[i]
				prevPeer = &cp
				break
			}
		}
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
	if res.Err == nil {
		if prevPeer == nil {
			log.Printf("[cluster] peer joined: node=%s raft=%s http=%s voter=%t witness=%t ssh_port=%d",
				peer.NodeID, peer.RaftAddr, peer.HTTPURL, peer.Voter, peer.Witness, peer.SSHPort)
		} else {
			var changes []string
			if prevPeer.Witness != peer.Witness {
				changes = append(changes, fmt.Sprintf("witness %t->%t", prevPeer.Witness, peer.Witness))
			}
			if peer.SSHPort > 0 && prevPeer.SSHPort != peer.SSHPort {
				changes = append(changes, fmt.Sprintf("ssh_port %d->%d", prevPeer.SSHPort, peer.SSHPort))
			}
			if prevPeer.HTTPURL != peer.HTTPURL {
				changes = append(changes, fmt.Sprintf("http %s->%s", prevPeer.HTTPURL, peer.HTTPURL))
			}
			if prevPeer.RaftAddr != peer.RaftAddr {
				changes = append(changes, fmt.Sprintf("raft %s->%s", prevPeer.RaftAddr, peer.RaftAddr))
			}
			if len(changes) > 0 {
				log.Printf("[cluster] peer updated: node=%s (%s)", peer.NodeID, strings.Join(changes, ", "))
			} else {
				log.Printf("[cluster] peer rejoined: node=%s raft=%s http=%s voter=%t witness=%t ssh_port=%d",
					peer.NodeID, peer.RaftAddr, peer.HTTPURL, peer.Voter, peer.Witness, peer.SSHPort)
			}
		}
	}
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
	res := n.Apply(ctx, cmd)
	if res.Err == nil {
		log.Printf("[cluster] peer removed: node=%s", nodeID)
	}
	return res.Err
}

func (n *RaftNode) Status() domain.ClusterStatus {
	return n.status(true)
}

func (n *RaftNode) status(verifyQuorum bool) domain.ClusterStatus {
	leaderAddr, leaderID := n.raft.LeaderWithID()
	state := n.raft.State()
	stateStr := strings.ToLower(state.String())
	hasQuorum := leaderID != ""
	if verifyQuorum && state == raft.Leader {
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
				p.SSHPort = m.SSHPort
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

	pol := n.effectiveRTTPolicy()
	rep := n.LocalRTTReport()
	var repPtr *domain.PeerRTTReport
	if rep.TargetMode != "none" || rep.EffectiveRTTMS >= 0 {
		repPtr = &rep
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
		RTTPolicy:     &pol,
		RTTReport:     repPtr,
	}
}

func (n *RaftNode) Close() error {
	var err error
	n.closeOnce.Do(func() {
		// Gracefully hand off leadership to another reachable non-witness voter before shutdown
		// so exiting the current Leader does not force an election stall or witness takeover.
		if n.raft.State() == raft.Leader {
			n.yieldToHealthyVoter(2 * time.Second)
		}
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
