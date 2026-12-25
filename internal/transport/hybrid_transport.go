package transport

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/liu-kan/cohere-hc/internal/domain"
)

// HybridTransport routes each HostTarget seamlessly across local_hc, reverse_hc, and ssh_hc.
// On a dual-configured host (same permanent core.id), an active outbound reverse_hc session
// is preferred over ssh_hc, with automatic fallback to ssh_hc if the worker disconnects.
type HybridTransport struct {
	Local       *HCTargetTransport
	SSH         *SSHDirectTransport
	Reverse     *ReverseWorkerHub
	LocalCoreID string
	mu          sync.RWMutex
}

func (h *HybridTransport) SetLocalCoreID(id string) {
	h.mu.Lock()
	h.LocalCoreID = id
	h.mu.Unlock()
}

func (h *HybridTransport) getLocalCoreID() string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.LocalCoreID
}

func NewHybridTransport(local *HCTargetTransport, ssh *SSHDirectTransport) *HybridTransport {
	return &HybridTransport{Local: local, SSH: ssh}
}

func (h *HybridTransport) pick(target HostTarget) (NodeTransport, error) {
	localCoreID := h.getLocalCoreID()
	// 1. Same-machine local_hc (or hc_machine alias) when enabled and matching local core.
	if h.Local != nil && (target.TransportMode == "local_hc" || target.TransportMode == "hc_machine" || (target.TransportMode == "" && target.SSHTarget == "")) {
		if target.HostID == "" || target.HCMachineName != "" || (localCoreID != "" && target.HostID == localCoreID) {
			return h.Local, nil
		}
	}
	// 2. Active outbound reverse_hc worker session (covers both laptops and Follower local_hc bridges).
	if h.Reverse != nil && target.HostID != "" && h.Reverse.HasActiveSession(target.HostID) {
		return h.Reverse, nil
	}
	// 3. Direct SSH transport (primary for ssh_hc hosts, fallback when reverse worker is offline).
	if target.SSHTarget != "" || target.TransportMode == "ssh_hc" {
		if h.SSH != nil {
			return h.SSH, nil
		}
		return nil, errors.New("ssh_hc transport is not enabled on this coordinator")
	}
	// 4. Reverse-only host currently offline -> route to Reverse so caller gets clean offline error.
	if target.TransportMode == "reverse_hc" {
		if h.Reverse != nil {
			return h.Reverse, nil
		}
		return nil, errors.New("reverse_hc transport is not enabled on this coordinator")
	}
	// 5. Backwards-compatible fallback when LocalCoreID has not been populated yet (e.g. unit tests).
	if h.Local != nil && localCoreID == "" {
		return h.Local, nil
	}
	return nil, fmt.Errorf("host %s is not local to current leader and has no active worker or SSH session", target.HostID)
}

func (h *HybridTransport) ProbeHost(ctx context.Context, target HostTarget) (HostIdentity, error) {
	tr, err := h.pick(target)
	if err != nil {
		return HostIdentity{}, err
	}
	return tr.ProbeHost(ctx, target)
}

func (h *HybridTransport) ListMachines(ctx context.Context) ([]MachineSnapshot, error) {
	if h.Local == nil {
		return nil, nil
	}
	return h.Local.ListMachines(ctx)
}

func (h *HybridTransport) RunTerminal(ctx context.Context, target HostTarget, req RunTerminalReq) (TerminalHandle, error) {
	tr, err := h.pick(target)
	if err != nil {
		return TerminalHandle{}, err
	}
	return tr.RunTerminal(ctx, target, req)
}

func (h *HybridTransport) ListTerminals(ctx context.Context, target HostTarget, labels map[string]string, includeFinished bool) ([]TerminalInfo, error) {
	tr, err := h.pick(target)
	if err != nil {
		return nil, err
	}
	return tr.ListTerminals(ctx, target, labels, includeFinished)
}

func (h *HybridTransport) GetTerminal(ctx context.Context, target HostTarget, addr string) (TerminalInfo, error) {
	tr, err := h.pick(target)
	if err != nil {
		return TerminalInfo{}, err
	}
	return tr.GetTerminal(ctx, target, addr)
}

func (h *HybridTransport) ReadTerminal(ctx context.Context, target HostTarget, addr string, lines int) (ReadTerminalResult, error) {
	tr, err := h.pick(target)
	if err != nil {
		return ReadTerminalResult{}, err
	}
	return tr.ReadTerminal(ctx, target, addr, lines)
}

func (h *HybridTransport) SendTerminal(ctx context.Context, target HostTarget, req SendTerminalReq) (SendTerminalResult, error) {
	tr, err := h.pick(target)
	if err != nil {
		return SendTerminalResult{}, err
	}
	return tr.SendTerminal(ctx, target, req)
}

func (h *HybridTransport) WaitTerminal(ctx context.Context, target HostTarget, req WaitTerminalReq) (WaitTerminalResult, error) {
	tr, err := h.pick(target)
	if err != nil {
		return WaitTerminalResult{}, err
	}
	return tr.WaitTerminal(ctx, target, req)
}

func (h *HybridTransport) LabelTerminal(ctx context.Context, target HostTarget, addr string, labels map[string]string) error {
	tr, err := h.pick(target)
	if err != nil {
		return err
	}
	return tr.LabelTerminal(ctx, target, addr, labels)
}

func (h *HybridTransport) SubscribeEvents(ctx context.Context, labelFilter map[string]string) (<-chan TerminalEvent, error) {
	merged := make(chan TerminalEvent, 128)
	var wg sync.WaitGroup

	forward := func(src <-chan TerminalEvent) {
		defer wg.Done()
		for ev := range src {
			select {
			case merged <- ev:
			case <-ctx.Done():
				return
			}
		}
	}

	if h.Local != nil {
		if ch, err := h.Local.SubscribeEvents(ctx, labelFilter); err == nil {
			wg.Add(1)
			go forward(ch)
		}
	}
	if h.Reverse != nil {
		if ch, err := h.Reverse.SubscribeEvents(ctx, labelFilter); err == nil {
			wg.Add(1)
			go forward(ch)
		}
	}
	if h.SSH != nil {
		if ch, err := h.SSH.SubscribeEvents(ctx, labelFilter); err == nil {
			wg.Add(1)
			go forward(ch)
		}
	}
	go func() {
		wg.Wait()
		close(merged)
	}()
	return merged, nil
}

func (h *HybridTransport) InterruptTerminal(ctx context.Context, target HostTarget, addr string) error {
	tr, err := h.pick(target)
	if err != nil {
		return err
	}
	return tr.InterruptTerminal(ctx, target, addr)
}

func (h *HybridTransport) KillTerminal(ctx context.Context, target HostTarget, addr string) error {
	tr, err := h.pick(target)
	if err != nil {
		return err
	}
	return tr.KillTerminal(ctx, target, addr)
}

func (h *HybridTransport) Exec(ctx context.Context, target HostTarget, req ExecReq) (ExecResp, error) {
	tr, err := h.pick(target)
	if err != nil {
		return ExecResp{}, err
	}
	return tr.Exec(ctx, target, req)
}

func (h *HybridTransport) VerifyMount(ctx context.Context, target HostTarget, mount domain.HostMount, checkRelPaths []string) (MountVerifyResult, error) {
	tr, err := h.pick(target)
	if err != nil {
		return MountVerifyResult{}, err
	}
	return tr.VerifyMount(ctx, target, mount, checkRelPaths)
}

func (h *HybridTransport) PullFileChunk(ctx context.Context, target HostTarget, absPath string, offset int64, length int64) ([]byte, error) {
	tr, err := h.pick(target)
	if err != nil {
		return nil, err
	}
	return tr.PullFileChunk(ctx, target, absPath, offset, length)
}

func (h *HybridTransport) PushFileChunk(ctx context.Context, target HostTarget, stagingPath string, offset int64, data []byte) error {
	tr, err := h.pick(target)
	if err != nil {
		return err
	}
	return tr.PushFileChunk(ctx, target, stagingPath, offset, data)
}

func (h *HybridTransport) FinalizeStagedFile(ctx context.Context, target HostTarget, stagingPath, destPath, expectedSHA256 string) error {
	tr, err := h.pick(target)
	if err != nil {
		return err
	}
	return tr.FinalizeStagedFile(ctx, target, stagingPath, destPath, expectedSHA256)
}
