package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
)

// RTTTarget describes a concrete measurement endpoint (an online herdr-app or a herdr-core host).
type RTTTarget struct {
	Kind      string // "herdr_app" | "active_hc" | "online_hc"
	ID        string // client_id or host core.id
	ProbeAddr string // host:port for TCP RTT probe (empty for local_hc)
	Local     bool   // true when target is this coordinator's local_hc
}

// TargetProbeFunc measures round-trip latency from coordinator `fromNodeID` to `target`.
type TargetProbeFunc func(ctx context.Context, fromNodeID string, target RTTTarget) (time.Duration, error)

// DefaultTargetProbe measures TCP connect RTT to a herdr-app or herdr-core SSH endpoint.
// Local hc targets return 0ms without opening a network socket.
func DefaultTargetProbe(ctx context.Context, _ string, target RTTTarget) (time.Duration, error) {
	if target.Local {
		return 0, nil
	}
	addr := strings.TrimSpace(target.ProbeAddr)
	if addr == "" {
		return 0, fmt.Errorf("target %s (%s) has no probe address", target.ID, target.Kind)
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		// Default SSH port 22 for ssh_hc hosts if no port is specified.
		addr = net.JoinHostPort(addr, "22")
	}
	d := net.Dialer{Timeout: 2 * time.Second}
	start := time.Now()
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return 0, err
	}
	rtt := time.Since(start)
	_ = conn.Close()
	return rtt, nil
}

// DefaultPeerReportFetcher fetches a peer's cached PeerRTTReport from its GET /v1/health endpoint.
func DefaultPeerReportFetcher(ctx context.Context, peer domain.ClusterPeer) (domain.PeerRTTReport, error) {
	if strings.TrimSpace(peer.HTTPURL) == "" {
		return domain.PeerRTTReport{}, fmt.Errorf("peer %s has empty http_url", peer.NodeID)
	}
	u := strings.TrimRight(peer.HTTPURL, "/") + "/v1/health"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return domain.PeerRTTReport{}, err
	}
	cli := &http.Client{Timeout: 2 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return domain.PeerRTTReport{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return domain.PeerRTTReport{}, fmt.Errorf("peer health HTTP %d", resp.StatusCode)
	}
	var body struct {
		RTTReport *domain.PeerRTTReport `json:"rtt_report"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return domain.PeerRTTReport{}, err
	}
	if body.RTTReport == nil {
		return domain.PeerRTTReport{}, fmt.Errorf("peer %s has no rtt_report yet", peer.NodeID)
	}
	return *body.RTTReport, nil
}

// MeasureNodeRTT evaluates latency from `selfNodeID` strictly following the 3-tier priority:
//  1. Online herdr-app client(s) -> average RTT to online herdr-app(s)
//  2. Otherwise, herdr-core hosts with active running attempts -> average RTT to those hosts
//  3. Otherwise, all online herdr-core hosts -> average RTT to all online hosts
//  4. Otherwise, mode "none" with EffectiveRTTMS = -1
func MeasureNodeRTT(
	ctx context.Context,
	st *store.Store,
	selfNodeID string,
	probe TargetProbeFunc,
) domain.PeerRTTReport {
	now := time.Now().UTC()
	report := domain.PeerRTTReport{
		NodeID:         selfNodeID,
		TargetMode:     "none",
		EffectiveRTTMS: -1,
		TargetRTTs:     make(map[string]int64),
		MeasuredAt:     now,
	}
	if probe == nil {
		probe = DefaultTargetProbe
	}

	// Priority 1: Online herdr-app desktop client(s).
	if apps, err := st.ListActiveHerdrAppPresences(ctx, now); err == nil && len(apps) > 0 {
		report.TargetMode = "herdr_app"
		var sum int64
		var count int64
		for _, app := range apps {
			if app.ProbeAddr != "" {
				if d, pErr := probe(ctx, selfNodeID, RTTTarget{
					Kind:      "herdr_app",
					ID:        app.ClientID,
					ProbeAddr: app.ProbeAddr,
				}); pErr == nil {
					ms := d.Milliseconds()
					report.TargetRTTs[app.ClientID] = ms
					sum += ms
					count++
					continue
				}
			}
			// Fallback to symmetric round-trip RTT reported by herdr-app itself for this coordinator node.
			if ms, ok := app.ReportedRTTs[selfNodeID]; ok && ms >= 0 {
				report.TargetRTTs[app.ClientID] = ms
				sum += ms
				count++
			}
		}
		if count > 0 {
			report.EffectiveRTTMS = sum / count
		}
		return report
	}

	hosts, err := st.ListHosts(ctx)
	if err != nil || len(hosts) == 0 {
		return report
	}
	hostByID := make(map[string]domain.Host, len(hosts))
	for _, h := range hosts {
		hostByID[h.ID] = h
	}

	// Priority 2: herdr-core hosts currently running active tasks.
	activeHostIDs, _ := st.ListActiveAttemptHostIDs(ctx)
	var targetHosts []domain.Host
	if len(activeHostIDs) > 0 {
		report.TargetMode = "active_hc"
		for _, hid := range activeHostIDs {
			if h, ok := hostByID[hid]; ok && h.Online {
				targetHosts = append(targetHosts, h)
			}
		}
	}

	// Priority 3: All online herdr-core hosts when no active tasks exist.
	if len(targetHosts) == 0 {
		for _, h := range hosts {
			if h.Online {
				targetHosts = append(targetHosts, h)
			}
		}
		if len(targetHosts) > 0 {
			report.TargetMode = "online_hc"
		} else {
			report.TargetMode = "none"
			return report
		}
	}

	var sum int64
	var count int64
	for _, h := range targetHosts {
		t := hostToRTTTarget(selfNodeID, report.TargetMode, h)
		if d, pErr := probe(ctx, selfNodeID, t); pErr == nil {
			ms := d.Milliseconds()
			report.TargetRTTs[h.ID] = ms
			sum += ms
			count++
		}
	}
	if count > 0 {
		report.EffectiveRTTMS = sum / count
	}
	return report
}

func hostToRTTTarget(selfNodeID, kind string, h domain.Host) RTTTarget {
	if h.TransportMode == "reverse_hc" && h.SSHTarget == "" {
		return RTTTarget{Kind: kind, ID: h.ID}
	}
	if (h.TransportMode == "local_hc" || h.TransportMode == "") && h.SSHTarget == "" && h.HCMachineName == "" {
		isSelf := selfNodeID == "" || h.Name == selfNodeID || h.Name == "localhost"
		if isSelf {
			return RTTTarget{Kind: kind, ID: h.ID, Local: true}
		}
		return RTTTarget{Kind: kind, ID: h.ID}
	}
	addr := strings.TrimSpace(h.SSHTarget)
	port := h.SSHPort
	if strings.HasPrefix(addr, "ssh://") {
		if u, err := url.Parse(addr); err == nil && u.Hostname() != "" {
			addr = u.Hostname()
			if port <= 0 && u.Port() != "" {
				if p, err := strconv.Atoi(u.Port()); err == nil && p > 0 {
					port = p
				}
			}
		}
	} else {
		if idx := strings.LastIndex(addr, "@"); idx >= 0 {
			addr = addr[idx+1:]
		}
		if hostOnly, pStr, err := net.SplitHostPort(addr); err == nil && hostOnly != "" {
			addr = hostOnly
			if port <= 0 {
				if p, err := strconv.Atoi(pStr); err == nil && p > 0 {
					port = p
				}
			}
		}
	}
	if addr == "" {
		addr = h.Name
	}
	if addr != "" && port > 0 {
		addr = net.JoinHostPort(addr, strconv.Itoa(port))
	}
	return RTTTarget{Kind: kind, ID: h.ID, ProbeAddr: addr}
}

// StreakTracker tracks consecutive rounds where each candidate improves over the current Leader
// by at least lt_torr under the same TargetMode.
type StreakTracker struct {
	lastMode string
	streaks  map[string]int
}

func NewStreakTracker() *StreakTracker {
	return &StreakTracker{streaks: make(map[string]int)}
}

func (s *StreakTracker) Reset() {
	s.streaks = make(map[string]int)
}

// EvaluateRound updates consecutive improvement streaks for all eligible non-witness voters and
// returns the optimal candidate once its streak reaches policy.LTTimes.
func (s *StreakTracker) EvaluateRound(
	selfID string,
	selfReport domain.PeerRTTReport,
	peerReports map[string]domain.PeerRTTReport,
	peers []domain.ClusterPeer,
	policy domain.ClusterRTTPolicy,
) (*domain.ClusterPeer, int64) {
	if !policy.Enabled || policy.LTTorrMS <= 0 || selfReport.TargetMode == "none" {
		s.Reset()
		return nil, 0
	}
	needTimes := policy.LTTimes
	if needTimes <= 0 {
		needTimes = 2
	}

	// If measurement target priority changed (e.g. herdr-app came online or went offline),
	// reset streaks so rounds from different target modes are never mixed.
	if s.lastMode != "" && s.lastMode != selfReport.TargetMode {
		s.Reset()
	}
	s.lastMode = selfReport.TargetMode

	var winner *domain.ClusterPeer
	var winnerRTT int64 = -1
	var winnerImprovement int64

	for i := range peers {
		p := peers[i]
		if !p.Voter || p.Witness || p.NodeID == selfID || p.RaftAddr == "" {
			continue
		}
		rep, ok := peerReports[p.NodeID]
		if !ok || rep.TargetMode != selfReport.TargetMode || rep.EffectiveRTTMS < 0 {
			s.streaks[p.NodeID] = 0
			continue
		}

		var improvement int64
		if selfReport.EffectiveRTTMS < 0 {
			improvement = policy.LTTorrMS
		} else {
			improvement = selfReport.EffectiveRTTMS - rep.EffectiveRTTMS
		}

		if improvement >= policy.LTTorrMS {
			s.streaks[p.NodeID]++
		} else {
			s.streaks[p.NodeID] = 0
		}

		if s.streaks[p.NodeID] >= needTimes {
			if winner == nil || rep.EffectiveRTTMS < winnerRTT || (rep.EffectiveRTTMS == winnerRTT && p.NodeID < winner.NodeID) {
				cp := p
				winner = &cp
				winnerRTT = rep.EffectiveRTTMS
				winnerImprovement = improvement
			}
		}
	}

	if winner != nil {
		s.Reset()
		return winner, winnerImprovement
	}
	return nil, 0
}
