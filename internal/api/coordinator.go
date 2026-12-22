package api

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/runner"
	"github.com/liu-kan/cohere-hc/internal/scheduler"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transfer"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

// Coordinator orchestrates host discovery, scheduling, transfers, execution, and reconciliation.
type Coordinator struct {
	Store     *store.Store
	Transport transport.NodeTransport
	Transfer  *transfer.Engine
	Scheduler *scheduler.Scheduler
	Runner    *runner.Runner
	StateDir  string

	LocalCoreID string
	wakeCh      chan struct{}
	mu          sync.Mutex
}

func NewCoordinator(st *store.Store, tr transport.NodeTransport, stateDir string) *Coordinator {
	stagingRoot := filepath.Join(stateDir, "staging")
	xfr := transfer.NewEngine(st, tr, stagingRoot)
	sched := scheduler.New(st)
	run := runner.New(st, tr, xfr)
	return &Coordinator{
		Store:     st,
		Transport: tr,
		Transfer:  xfr,
		Scheduler: sched,
		Runner:    run,
		StateDir:  stateDir,
		wakeCh:    make(chan struct{}, 1),
	}
}

// Wake triggers an immediate orchestration cycle.
func (c *Coordinator) Wake() {
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

// SyncHosts probes the coordinator's local hc and all configured `hc machine` remotes,
// registering/updating each node keyed by its permanent `core.id`.
func (c *Coordinator) SyncHosts(ctx context.Context) ([]domain.Host, error) {
	id, err := c.Transport.ProbeHost(ctx, transport.HostTarget{})
	if err == nil && id.CoreID != "" {
		c.LocalCoreID = id.CoreID
		existing, gErr := c.Store.GetHost(ctx, id.CoreID)
		h := domain.Host{
			ID:                      id.CoreID,
			Name:                    id.CoreName,
			HCMachineName:           "",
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
			h.TotalResources = existing.TotalResources
			h.UsedResources = existing.UsedResources
			h.AvailableTools = existing.AvailableTools
			h.AllowedModels = existing.AllowedModels
		}
		_ = c.Store.UpsertHost(ctx, h)
	}

	machines, err := c.Transport.ListMachines(ctx)
	if err == nil {
		for _, m := range machines {
			if m.CoreID == "" {
				continue
			}
			existing, gErr := c.Store.GetHost(ctx, m.CoreID)
			h := domain.Host{
				ID:                      m.CoreID,
				Name:                    m.Host,
				HCMachineName:           m.Name,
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
				h.TotalResources = existing.TotalResources
				h.UsedResources = existing.UsedResources
				h.AvailableTools = existing.AvailableTools
				h.AllowedModels = existing.AllowedModels
				h.Generation = existing.Generation
			}
			_ = c.Store.UpsertHost(ctx, h)
		}
	}
	return c.Store.ListHosts(ctx)
}

// StepOnce runs one complete reconciliation + scheduling + launch + cleanup pass.
func (c *Coordinator) StepOnce(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.Runner.Reconcile(ctx); err != nil {
		return err
	}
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
func (c *Coordinator) StartLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 2 * time.Second
	}

	// Subscribe to live hc terminal events (best-effort reconnect).
	go func() {
		for {
			if ctx.Err() != nil {
				return
			}
			evCh, err := c.Transport.SubscribeEvents(ctx, nil)
			if err != nil {
				select {
				case <-time.After(2 * time.Second):
					continue
				case <-ctx.Done():
					return
				}
			}
			for ev := range evCh {
				_ = c.Runner.HandleTerminalEvent(ctx, ev)
				c.Wake()
			}
			select {
			case <-time.After(1 * time.Second):
			case <-ctx.Done():
				return
			}
		}
	}()

	// Periodic + wake-driven reconcile/schedule loop.
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-c.wakeCh:
				_ = c.StepOnce(ctx)
			case <-ticker.C:
				_ = c.StepOnce(ctx)
			}
		}
	}()
}
