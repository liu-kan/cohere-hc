package api

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync"
	"time"

	"github.com/liu-kan/cohere-hc/internal/cluster"
	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/runner"
	"github.com/liu-kan/cohere-hc/internal/scheduler"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transfer"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

// Coordinator orchestrates host discovery, scheduling, transfers, execution, and reconciliation.
// In cluster mode, only the active non-witness Raft Leader runs orchestration loops.
type Coordinator struct {
	Store      *store.Store
	Applier    cluster.Applier
	Transport  transport.NodeTransport
	ReverseHub *transport.ReverseWorkerHub
	Transfer   *transfer.Engine
	Scheduler  *scheduler.Scheduler
	Runner     *runner.Runner
	StateDir   string

	LocalCoreID    string
	leaderSince    time.Time
	lastSSHProbeAt time.Time
	lastHBWakeAt   time.Time
	wakeCh         chan struct{}
	mu             sync.Mutex
}

func NewCoordinator(st *store.Store, tr transport.NodeTransport, stateDir string) *Coordinator {
	return NewClusterCoordinator(st, tr, stateDir, cluster.NewSingleApplier(st, "local", ""))
}

func NewClusterCoordinator(st *store.Store, tr transport.NodeTransport, stateDir string, applier cluster.Applier) *Coordinator {
	if applier == nil {
		applier = cluster.NewSingleApplier(st, "local", "")
	}
	stagingRoot := filepath.Join(stateDir, "staging")
	xfr := transfer.NewEngine(st, tr, stagingRoot)
	sched := scheduler.New(st)
	run := runner.New(st, tr, xfr)
	coord := &Coordinator{
		Store:     st,
		Applier:   applier,
		Transport: tr,
		Transfer:  xfr,
		Scheduler: sched,
		Runner:    run,
		StateDir:  stateDir,
		wakeCh:    make(chan struct{}, 1),
	}
	repFn := func(ctx context.Context, typ string, payload any) (json.RawMessage, error) {
		res := coord.ApplyCmd(ctx, typ, "", "coordinator", payload)
		return res.Result, res.Err
	}
	sched.Replicate = repFn
	run.Replicate = repFn
	xfr.Replicate = repFn
	return coord
}

// ApplyCmd submits a deterministic state mutation through the Applier (Raft in cluster mode, local SQLite in single mode).
func (c *Coordinator) ApplyCmd(ctx context.Context, typ, commandID, actor string, payload any) cluster.ApplyResult {
	cmd, err := cluster.NewLogCommand(typ, commandID, actor, payload)
	if err != nil {
		return cluster.ApplyResult{StatusCode: 400, Err: err}
	}
	return c.Applier.Apply(ctx, cmd)
}

// Wake triggers an immediate orchestration cycle on the active Leader.
func (c *Coordinator) Wake() {
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

// SSHHostTargets returns HostTargets for all registered ssh_hc hosts (used by SSHDirectTransport.PeersFn).
func (c *Coordinator) SSHHostTargets(ctx context.Context) ([]transport.HostTarget, error) {
	hosts, err := c.Store.ListHosts(ctx)
	if err != nil {
		return nil, err
	}
	var out []transport.HostTarget
	for _, h := range hosts {
		if h.TransportMode == "ssh_hc" || h.SSHTarget != "" {
			out = append(out, transport.TargetFromHost(h))
		}
	}
	return out, nil
}

// SyncHosts probes local hc (if enabled), hc machine remotes, and all registered ssh_hc nodes,
// updating permanent core.id host records through the Applier.
func (c *Coordinator) SyncHosts(ctx context.Context) ([]domain.Host, error) {
	if !c.Applier.IsLeader() || c.Applier.IsWitness() {
		return c.Store.ListHosts(ctx)
	}

	// 1. Probe local hc (ignored cleanly when coordinator runs in zero-hc pure SSH mode).
	if id, err := c.Transport.ProbeHost(ctx, transport.HostTarget{TransportMode: "local_hc"}); err == nil && id.CoreID != "" {
		c.LocalCoreID = id.CoreID
		if hyb, ok := c.Transport.(*transport.HybridTransport); ok {
			hyb.LocalCoreID = id.CoreID
		}
		existing, gErr := c.Store.GetHost(ctx, id.CoreID)
		cst := c.Applier.Status()
		hostName := id.CoreName
		if (hostName == "" || hostName == "localhost") && cst.NodeID != "" && cst.NodeID != "local" {
			hostName = cst.NodeID
		}
		h := domain.Host{
			ID:                      id.CoreID,
			Name:                    hostName,
			HCMachineName:           "",
			TransportMode:           "local_hc",
			Generation:              id.Generation,
			Online:                  id.Online,
			KeepsRunningAfterLogout: id.KeepsRunningAfterLogout,
			LogoutLingerUser:        id.LogoutLingerUser,
			HCVersion:               id.HCVersion,
			TotalResources:          domain.ResourceSpec{Slots: 2},
			AvailableTools:          []string{},
			AllowedModels:           []string{},
			LastSeenAt:              time.Now().UTC(),
		}
		if gErr == nil {
			if existing.Name != "" {
				h.Name = existing.Name
			}
			h.TotalResources = existing.TotalResources
			h.UsedResources = existing.UsedResources
			h.AvailableTools = existing.AvailableTools
			h.AllowedModels = existing.AllowedModels
			h.SSHTarget = existing.SSHTarget
			h.SSHPort = existing.SSHPort
			h.HCBinary = existing.HCBinary
			h.HCSession = existing.HCSession
			h.Ephemeral = existing.Ephemeral
			h.ScheduleMode = existing.ScheduleMode
		}
		// Inherit this coordinator's announced SSH port if set in cluster_peers / status.
		for _, p := range cst.Peers {
			if p.NodeID == cst.NodeID && p.SSHPort > 0 {
				h.SSHPort = p.SSHPort
				break
			}
		}
		_ = c.ApplyCmd(ctx, "host.upsert", "", "system", h)
	}

	// 2. Sync hc machine remotes (if local hc is present).
	if machines, err := c.Transport.ListMachines(ctx); err == nil {
		for _, m := range machines {
			if m.CoreID == "" {
				continue
			}
			existing, gErr := c.Store.GetHost(ctx, m.CoreID)
			h := domain.Host{
				ID:                      m.CoreID,
				Name:                    m.Host,
				HCMachineName:           m.Name,
				TransportMode:           "hc_machine",
				Online:                  m.State == "connected",
				KeepsRunningAfterLogout: m.KeepsRunningAfterLogout,
				LogoutLingerUser:        m.LogoutLingerUser,
				HCVersion:               m.Version,
				TotalResources:          domain.ResourceSpec{Slots: 2},
				AvailableTools:          []string{},
				AllowedModels:           []string{},
				LastSeenAt:              time.Now().UTC(),
			}
			if h.Name == "" {
				h.Name = m.Name
			}
			if gErr == nil {
				if existing.Name != "" {
					h.Name = existing.Name
				}
				h.TotalResources = existing.TotalResources
				h.UsedResources = existing.UsedResources
				h.AvailableTools = existing.AvailableTools
				h.AllowedModels = existing.AllowedModels
				h.Generation = existing.Generation
				h.SSHTarget = existing.SSHTarget
				h.SSHPort = existing.SSHPort
				h.HCBinary = existing.HCBinary
				h.HCSession = existing.HCSession
				h.Ephemeral = existing.Ephemeral
				h.ScheduleMode = existing.ScheduleMode
			}
			_ = c.ApplyCmd(ctx, "host.upsert", "", "system", h)
		}
	}

	// 3. Probe all registered ssh_hc nodes directly over Tailscale/SSH.
	if existingHosts, err := c.Store.ListHosts(ctx); err == nil {
		for _, h := range existingHosts {
			if h.TransportMode != "ssh_hc" && h.SSHTarget == "" {
				continue
			}
			// Skip SSH probe when the host is already actively connected via reverse_hc.
			if c.ReverseHub != nil && c.ReverseHub.HasActiveSession(h.ID) {
				if !h.Online {
					_ = c.ApplyCmd(ctx, "host.set_online", "", "system", map[string]any{"host_id": h.ID, "online": true})
				}
				continue
			}
			timeout := 10 * time.Second
			if h.Ephemeral {
				timeout = 3 * time.Second
			}
			pCtx, cancel := context.WithTimeout(ctx, timeout)
			id, err := c.Transport.ProbeHost(pCtx, transport.TargetFromHost(h))
			cancel()
			if err != nil {
				if h.Online {
					_ = c.ApplyCmd(ctx, "host.set_online", "", "system", map[string]any{"host_id": h.ID, "online": false})
				}
				continue
			}
			h.Online = id.Online
			h.Generation = id.Generation
			h.HCVersion = id.HCVersion
			h.KeepsRunningAfterLogout = id.KeepsRunningAfterLogout
			h.LogoutLingerUser = id.LogoutLingerUser
			h.LastSeenAt = time.Now().UTC()
			_ = c.ApplyCmd(ctx, "host.upsert", "", "system", h)
		}
	}

	return c.Store.ListHosts(ctx)
}

// ReconcileHostsHealth expires dead reverse_hc worker leases and periodically re-probes
// ephemeral or offline ssh_hc hosts with tight timeouts so laptops sleep/wake seamlessly.
func (c *Coordinator) ReconcileHostsHealth(ctx context.Context) {
	if !c.Applier.IsLeader() || c.Applier.IsWitness() {
		return
	}
	now := time.Now()
	expiredSet := make(map[string]bool)
	if c.ReverseHub != nil {
		for _, id := range c.ReverseHub.ExpiredHostIDs(now) {
			expiredSet[id] = true
		}
	}

	hosts, err := c.Store.ListHosts(ctx)
	if err != nil {
		return
	}

	markOfflineOrSSHFallback := func(h domain.Host) {
		if h.SSHTarget != "" {
			pCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
			_, pErr := c.Transport.ProbeHost(pCtx, transport.TargetFromHost(h))
			cancel()
			if pErr == nil {
				if !h.Online {
					_ = c.ApplyCmd(ctx, "host.set_online", "", "system", map[string]any{"host_id": h.ID, "online": true})
				}
				return
			}
		}
		if h.Online {
			_ = c.ApplyCmd(ctx, "host.set_online", "", "system", map[string]any{"host_id": h.ID, "online": false})
		}
	}

	for _, h := range hosts {
		if expiredSet[h.ID] {
			markOfflineOrSSHFallback(h)
			continue
		}
		// After leader failover grace window, mark stale reverse_hc hosts offline if worker didn't reconnect.
		if h.TransportMode == "reverse_hc" && h.Online && (c.ReverseHub == nil || !c.ReverseHub.HasActiveSession(h.ID)) {
			if !c.leaderSince.IsZero() && now.Sub(c.leaderSince) > 20*time.Second && now.Sub(h.LastSeenAt) > 20*time.Second {
				markOfflineOrSSHFallback(h)
			}
		}
	}

	// Periodic lightweight probe for ephemeral or offline SSH hosts.
	if now.Sub(c.lastSSHProbeAt) >= 15*time.Second {
		c.lastSSHProbeAt = now
		for _, h := range hosts {
			if h.SSHTarget == "" {
				continue
			}
			if !h.Ephemeral && h.Online {
				continue
			}
			if c.ReverseHub != nil && c.ReverseHub.HasActiveSession(h.ID) {
				continue
			}
			pCtx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
			id, pErr := c.Transport.ProbeHost(pCtx, transport.TargetFromHost(h))
			cancel()
			if pErr == nil && id.Online {
				if !h.Online {
					h.Online = true
					h.Generation = id.Generation
					h.HCVersion = id.HCVersion
					h.LastSeenAt = now.UTC()
					_ = c.ApplyCmd(ctx, "host.upsert", "", "system", h)
				}
			} else if h.Online {
				_ = c.ApplyCmd(ctx, "host.set_online", "", "system", map[string]any{"host_id": h.ID, "online": false})
			}
		}
	}
}

// WakeEphemeralSSHProbe triggers a debounced background SyncHosts when a herdr-app heartbeat arrives
// while an ephemeral SSH host is marked offline.
func (c *Coordinator) WakeEphemeralSSHProbe(ctx context.Context) {
	c.mu.Lock()
	if time.Since(c.lastHBWakeAt) < 5*time.Second {
		c.mu.Unlock()
		return
	}
	c.lastHBWakeAt = time.Now()
	c.mu.Unlock()

	hosts, err := c.Store.ListHosts(ctx)
	if err != nil {
		return
	}
	for _, h := range hosts {
		if h.Ephemeral && !h.Online && h.SSHTarget != "" {
			go func() {
				bgCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				_, _ = c.SyncHosts(bgCtx)
				c.Wake()
			}()
			return
		}
	}
}

// StepOnce runs one complete reconciliation + scheduling + launch + cleanup pass on the active Leader.
func (c *Coordinator) StepOnce(ctx context.Context) error {
	if !c.Applier.IsLeader() || c.Applier.IsWitness() {
		return nil
	}
	if err := c.Applier.VerifyLeader(); err != nil {
		return nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.ReconcileHostsHealth(ctx)
	if err := c.Runner.Reconcile(ctx); err != nil {
		return err
	}
	_ = c.ReconcilePanelCalls(ctx)
	claims, err := c.Scheduler.Tick(ctx)
	if err != nil {
		return err
	}
	for _, cl := range claims {
		_ = c.Runner.LaunchAttempt(ctx, cl.Attempt.ID, nil)
	}
	_, _ = c.Transfer.CleanupStaging(ctx)
	return nil
}

// StartLoop launches the background event-driven + periodic reconciliation loop.
// In cluster mode, it binds all active orchestration strictly to Raft leadership tenure
// (stopping immediately on step-down and reconciling immediately on takeover).
func (c *Coordinator) StartLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 2 * time.Second
	}

	runAsLeader := func(lCtx context.Context) {
		if c.Applier.IsWitness() {
			return
		}
		c.mu.Lock()
		c.leaderSince = time.Now()
		c.mu.Unlock()
		// On leader takeover: sync hosts, reset any interrupted transfers whose local staging dir
		// lived on the old leader, and reconcile live/finished hc terminals.
		_, _ = c.SyncHosts(lCtx)
		_, _ = c.Store.ResetInterruptedTransfers(lCtx)
		_ = c.Runner.Reconcile(lCtx)
		_ = c.ReconcilePanelCalls(lCtx)

		// Live hc events stream (local + SSH peers).
		go func() {
			for {
				if lCtx.Err() != nil {
					return
				}
				evCh, err := c.Transport.SubscribeEvents(lCtx, nil)
				if err != nil {
					select {
					case <-time.After(2 * time.Second):
						continue
					case <-lCtx.Done():
						return
					}
				}
				for ev := range evCh {
					if lCtx.Err() != nil {
						return
					}
					_ = c.Runner.HandleTerminalEvent(lCtx, ev)
					c.Wake()
				}
				select {
				case <-time.After(1 * time.Second):
				case <-lCtx.Done():
					return
				}
			}
		}()

		// Periodic + wake-driven reconcile/schedule loop.
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-lCtx.Done():
				return
			case <-c.wakeCh:
				_ = c.StepOnce(lCtx)
			case <-ticker.C:
				_ = c.StepOnce(lCtx)
			}
		}
	}

	if c.Applier.Status().Mode == "single" {
		go runAsLeader(ctx)
		return
	}

	// Cluster mode: strictly gate orchestration on Raft LeaderCh().
	go func() {
		var leaderCancel context.CancelFunc
		stopLeader := func() {
			if leaderCancel != nil {
				leaderCancel()
				leaderCancel = nil
			}
		}
		startLeader := func() {
			if c.Applier.IsWitness() || leaderCancel != nil {
				return
			}
			var lCtx context.Context
			lCtx, leaderCancel = context.WithCancel(ctx)
			go runAsLeader(lCtx)
		}

		if c.Applier.IsLeader() {
			startLeader()
		}
		for {
			select {
			case <-ctx.Done():
				stopLeader()
				return
			case isLeader, ok := <-c.Applier.LeaderCh():
				if !ok {
					stopLeader()
					return
				}
				if isLeader {
					startLeader()
				} else {
					stopLeader()
				}
			}
		}
	}()
}
