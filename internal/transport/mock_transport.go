package transport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
)

// MockSentMessage records a text message sent to a terminal via MockTransport.
type MockSentMessage struct {
	HostID   string
	Terminal string
	Text     string
	IfStatus string
	Force    bool
}

// MockTransport is a programmable in-memory NodeTransport backed by real temp files
// for deterministic testing of multi-node scheduling, fault injection, and chunked transfers.
type MockTransport struct {
	mu           sync.Mutex
	Hosts        map[string]HostIdentity
	Machines     []MachineSnapshot
	Offline      map[string]bool
	Terminals    map[string]map[string]*TerminalInfo // hostID -> addr -> info
	Screens      map[string]map[string]string        // hostID -> addr -> screen text
	SentMessages []MockSentMessage
	NextTermNum  map[string]int
	EventCh      chan TerminalEvent
	waitNotify   chan struct{}

	// Fault injection knobs
	DropRunReceipt     map[string]bool // hostID -> launch succeeds on node but returns error to coordinator
	CorruptPulledBytes bool
	CorruptPushedBytes bool
	FailInterrupt      map[string]bool
	FailKill           map[string]bool
	OnRunTerminal      func(target HostTarget, req RunTerminalReq, handle TerminalHandle)

	// Telemetry counters for strict zero-copy / zero-launch assertions
	RunCount    atomic.Int64
	PulledBytes atomic.Int64
	PushedBytes atomic.Int64
}

func NewMockTransport() *MockTransport {
	return &MockTransport{
		Hosts:          make(map[string]HostIdentity),
		Offline:        make(map[string]bool),
		Terminals:      make(map[string]map[string]*TerminalInfo),
		Screens:        make(map[string]map[string]string),
		NextTermNum:    make(map[string]int),
		EventCh:        make(chan TerminalEvent, 256),
		waitNotify:     make(chan struct{}),
		DropRunReceipt: make(map[string]bool),
		FailInterrupt:  make(map[string]bool),
		FailKill:       make(map[string]bool),
	}
}

func (m *MockTransport) AddHost(id HostIdentity, machineName string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Hosts[id.CoreID] = id
	if machineName != "" {
		m.Machines = append(m.Machines, MachineSnapshot{
			Name:                    machineName,
			CoreID:                  id.CoreID,
			Host:                    id.CoreName,
			Version:                 id.HCVersion,
			State:                   "connected",
			KeepsRunningAfterLogout: id.KeepsRunningAfterLogout,
		})
	}
}

func (m *MockTransport) SetOffline(hostID string, offline bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Offline[hostID] = offline
	if h, ok := m.Hosts[hostID]; ok {
		h.Online = !offline
		m.Hosts[hostID] = h
	}
}

func (m *MockTransport) ProbeHost(_ context.Context, target HostTarget) (HostIdentity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := target.HostID
	if key == "" && target.SSHTarget != "" {
		key = target.SSHTarget
	}
	if m.Offline[key] {
		return HostIdentity{}, fmt.Errorf("host %s unreachable", key)
	}
	h, ok := m.Hosts[key]
	if !ok {
		return HostIdentity{}, fmt.Errorf("host %s not found", key)
	}
	return h, nil
}

func (m *MockTransport) ListMachines(_ context.Context) ([]MachineSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]MachineSnapshot, len(m.Machines))
	copy(out, m.Machines)
	for i := range out {
		if m.Offline[out[i].CoreID] {
			out[i].State = "unreachable"
		}
	}
	return out, nil
}

func (m *MockTransport) RunTerminal(_ context.Context, target HostTarget, req RunTerminalReq) (TerminalHandle, error) {
	m.mu.Lock()
	if m.Offline[target.HostID] {
		m.mu.Unlock()
		return TerminalHandle{}, fmt.Errorf("host %s offline", target.HostID)
	}
	m.NextTermNum[target.HostID]++
	addr := fmt.Sprintf("t%d", m.NextTermNum[target.HostID])
	if target.HCMachineName != "" {
		addr = target.HCMachineName + "/" + addr
	}
	labels := make(map[string]string, len(req.Labels))
	for k, v := range req.Labels {
		labels[k] = v
	}
	pid := 1000 + m.NextTermNum[target.HostID]
	info := &TerminalInfo{
		Address: addr,
		Name:    req.Name,
		Labels:  labels,
		State:   "live",
		PID:     &pid,
		Cwd:     req.Cwd,
		Argv:    append([]string(nil), req.Argv...),
	}
	if m.Terminals[target.HostID] == nil {
		m.Terminals[target.HostID] = make(map[string]*TerminalInfo)
	}
	m.Terminals[target.HostID][addr] = info
	drop := m.DropRunReceipt[target.HostID]
	cb := m.OnRunTerminal
	m.mu.Unlock()

	m.RunCount.Add(1)
	handle := TerminalHandle{Address: addr, HostID: target.HostID, Labels: labels, PID: pid}
	if cb != nil {
		cb(target, req, handle)
	}
	if drop {
		return TerminalHandle{}, errors.New("simulated network drop after remote terminal spawn")
	}
	return handle, nil
}

func (m *MockTransport) broadcastWaitLocked() {
	if m.waitNotify == nil {
		m.waitNotify = make(chan struct{})
		return
	}
	close(m.waitNotify)
	m.waitNotify = make(chan struct{})
}

func (m *MockTransport) getWaitChLocked() <-chan struct{} {
	if m.waitNotify == nil {
		m.waitNotify = make(chan struct{})
	}
	return m.waitNotify
}

// FinishTerminal simulates terminal exit and emits a finished event.
func (m *MockTransport) FinishTerminal(hostID, addr string, exitCode int, reason string) {
	m.mu.Lock()
	var labels map[string]string
	if m.Terminals[hostID] != nil && m.Terminals[hostID][addr] != nil {
		ti := m.Terminals[hostID][addr]
		ti.State = "finished"
		ti.ExitCode = &exitCode
		ti.Reason = reason
		labels = ti.Labels
	}
	m.broadcastWaitLocked()
	m.mu.Unlock()
	m.EventCh <- TerminalEvent{
		Type:     "finished",
		Terminal: addr,
		HostID:   hostID,
		Labels:   labels,
		ExitCode: &exitCode,
		Reason:   reason,
	}
}

// EmitOSC simulates an OSC 7501 status event from a live terminal.
func (m *MockTransport) EmitOSC(hostID, addr string, status OSCStatus) {
	m.mu.Lock()
	var labels map[string]string
	if m.Terminals[hostID] != nil && m.Terminals[hostID][addr] != nil {
		ti := m.Terminals[hostID][addr]
		prevWorking := ti.Status != nil && ti.Status.State == "working"
		st := status
		ti.Status = &st
		if prevWorking && status.State != "working" {
			ti.Turn++
		}
		labels = ti.Labels
	}
	m.broadcastWaitLocked()
	m.mu.Unlock()
	st := status
	m.EventCh <- TerminalEvent{
		Type:     "status",
		Terminal: addr,
		HostID:   hostID,
		Labels:   labels,
		Status:   &st,
	}
}

// SetScreen sets simulated terminal output returned by ReadTerminal.
func (m *MockTransport) SetScreen(hostID, addr, text string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Screens[hostID] == nil {
		m.Screens[hostID] = make(map[string]string)
	}
	m.Screens[hostID][addr] = text
}

// GetSentMessages returns a snapshot of messages sent via SendTerminal.
func (m *MockTransport) GetSentMessages() []MockSentMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]MockSentMessage, len(m.SentMessages))
	copy(out, m.SentMessages)
	return out
}

// DeleteTerminal simulates a terminal disappearing (e.g. host reboot / lost holder).
func (m *MockTransport) DeleteTerminal(hostID, addr string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Terminals[hostID] != nil {
		delete(m.Terminals[hostID], addr)
	}
	m.broadcastWaitLocked()
}

func (m *MockTransport) ListTerminals(_ context.Context, target HostTarget, labels map[string]string, includeFinished bool) ([]TerminalInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Offline[target.HostID] {
		return nil, fmt.Errorf("host %s offline", target.HostID)
	}
	var out []TerminalInfo
	for _, ti := range m.Terminals[target.HostID] {
		if !includeFinished && ti.State == "finished" {
			continue
		}
		if !labelsMatch(ti.Labels, labels) {
			continue
		}
		cp := *ti
		out = append(out, cp)
	}
	return out, nil
}

func (m *MockTransport) GetTerminal(_ context.Context, target HostTarget, addr string) (TerminalInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Offline[target.HostID] {
		return TerminalInfo{}, fmt.Errorf("host %s offline", target.HostID)
	}
	if m.Terminals[target.HostID] != nil {
		if ti, ok := m.Terminals[target.HostID][addr]; ok {
			return *ti, nil
		}
		for _, ti := range m.Terminals[target.HostID] {
			if ti.Name != "" && ti.Name == addr {
				return *ti, nil
			}
		}
	}
	return TerminalInfo{}, fmt.Errorf("terminal %s not found on %s", addr, target.HostID)
}

func (m *MockTransport) ReadTerminal(_ context.Context, target HostTarget, addr string, _ int) (ReadTerminalResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Offline[target.HostID] {
		return ReadTerminalResult{}, fmt.Errorf("host %s offline", target.HostID)
	}
	if m.Terminals[target.HostID] == nil || m.Terminals[target.HostID][addr] == nil {
		return ReadTerminalResult{}, fmt.Errorf("terminal %s not found on %s", addr, target.HostID)
	}
	txt := ""
	if m.Screens[target.HostID] != nil {
		txt = m.Screens[target.HostID][addr]
	}
	return ReadTerminalResult{Text: txt, Complete: true, How: "screen"}, nil
}

func (m *MockTransport) SendTerminal(_ context.Context, target HostTarget, req SendTerminalReq) (SendTerminalResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Offline[target.HostID] {
		return SendTerminalResult{}, fmt.Errorf("host %s offline", target.HostID)
	}
	if m.Terminals[target.HostID] == nil || m.Terminals[target.HostID][req.Terminal] == nil {
		return SendTerminalResult{}, fmt.Errorf("terminal %s not found on %s", req.Terminal, target.HostID)
	}
	ti := m.Terminals[target.HostID][req.Terminal]
	curStatus := ""
	if ti.Status != nil {
		curStatus = ti.Status.State
	}
	if curStatus == "blocked" && !req.Force {
		return SendTerminalResult{}, fmt.Errorf("terminal %s is blocked (pass force to override)", req.Terminal)
	}
	if req.IfStatus != "" && curStatus != req.IfStatus {
		return SendTerminalResult{}, fmt.Errorf("status_mismatch: terminal %s is %q want %q", req.Terminal, curStatus, req.IfStatus)
	}
	m.SentMessages = append(m.SentMessages, MockSentMessage{
		HostID:   target.HostID,
		Terminal: req.Terminal,
		Text:     req.Text,
		IfStatus: req.IfStatus,
		Force:    req.Force,
	})
	started := true
	return SendTerminalResult{
		Started: &started,
		Status:  curStatus,
		Turn:    ti.Turn,
	}, nil
}

func (m *MockTransport) WaitTerminal(ctx context.Context, target HostTarget, req WaitTerminalReq) (WaitTerminalResult, error) {
	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	timer := time.NewTimer(time.Duration(timeoutSec) * time.Second)
	defer timer.Stop()

	for {
		m.mu.Lock()
		if m.Offline[target.HostID] {
			m.mu.Unlock()
			return WaitTerminalResult{}, fmt.Errorf("host %s offline", target.HostID)
		}
		var ti *TerminalInfo
		if m.Terminals[target.HostID] != nil {
			ti = m.Terminals[target.HostID][req.Terminal]
		}
		if ti == nil {
			m.mu.Unlock()
			return WaitTerminalResult{}, fmt.Errorf("terminal %s not found on %s", req.Terminal, target.HostID)
		}
		curStatus := ""
		if ti.Status != nil {
			curStatus = ti.Status.State
		}
		turn := ti.Turn
		if ti.State == "finished" {
			ec := ti.ExitCode
			m.mu.Unlock()
			return WaitTerminalResult{Terminal: req.Terminal, Ended: true, Reason: "exit", Turn: turn, ExitCode: ec}, nil
		}
		if curStatus == "blocked" || curStatus == "error" || (curStatus != "" && curStatus != "working" && (req.AfterTurn == nil || turn > *req.AfterTurn)) {
			m.mu.Unlock()
			return WaitTerminalResult{Terminal: req.Terminal, Ended: true, Reason: "status", Status: curStatus, Turn: turn}, nil
		}
		waitCh := m.getWaitChLocked()
		m.mu.Unlock()

		select {
		case <-waitCh:
			continue
		case <-ctx.Done():
			return WaitTerminalResult{Terminal: req.Terminal, Ended: false, Reason: "timeout", Status: curStatus, Turn: turn}, nil
		case <-timer.C:
			return WaitTerminalResult{Terminal: req.Terminal, Ended: false, Reason: "timeout", Status: curStatus, Turn: turn}, nil
		}
	}
}

func (m *MockTransport) LabelTerminal(_ context.Context, target HostTarget, addr string, labels map[string]string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Offline[target.HostID] {
		return fmt.Errorf("host %s offline", target.HostID)
	}
	if m.Terminals[target.HostID] == nil || m.Terminals[target.HostID][addr] == nil {
		return fmt.Errorf("terminal %s not found on %s", addr, target.HostID)
	}
	ti := m.Terminals[target.HostID][addr]
	if ti.Labels == nil {
		ti.Labels = make(map[string]string)
	}
	for k, v := range labels {
		if v == "" {
			delete(ti.Labels, k)
		} else {
			ti.Labels[k] = v
		}
	}
	return nil
}

func labelsMatch(have, want map[string]string) bool {
	for k, v := range want {
		if have[k] != v {
			return false
		}
	}
	return true
}

func (m *MockTransport) SubscribeEvents(_ context.Context, _ map[string]string) (<-chan TerminalEvent, error) {
	return m.EventCh, nil
}

func (m *MockTransport) InterruptTerminal(_ context.Context, target HostTarget, addr string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Offline[target.HostID] || m.FailInterrupt[target.HostID] {
		return fmt.Errorf("interrupt failed on %s", target.HostID)
	}
	return nil
}

func (m *MockTransport) KillTerminal(_ context.Context, target HostTarget, addr string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Offline[target.HostID] || m.FailKill[target.HostID] {
		return fmt.Errorf("kill failed on %s", target.HostID)
	}
	if m.Terminals[target.HostID] != nil && m.Terminals[target.HostID][addr] != nil {
		ec := 137
		m.Terminals[target.HostID][addr].State = "finished"
		m.Terminals[target.HostID][addr].ExitCode = &ec
		m.Terminals[target.HostID][addr].Reason = "killed"
	}
	return nil
}

func (m *MockTransport) Exec(_ context.Context, target HostTarget, req ExecReq) (ExecResp, error) {
	m.mu.Lock()
	offline := m.Offline[target.HostID]
	m.mu.Unlock()
	if offline {
		return ExecResp{}, fmt.Errorf("host %s offline", target.HostID)
	}
	// Support built-in file read/write helper commands used by runner/bundle on mock filesystem.
	if len(req.Argv) >= 2 && req.Argv[0] == "cohere-mock-write" {
		p := req.Argv[1]
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return ExecResp{}, err
		}
		if err := os.WriteFile(p, req.Stdin, 0o644); err != nil {
			return ExecResp{}, err
		}
		code := 0
		return ExecResp{Code: &code}, nil
	}
	if len(req.Argv) >= 2 && req.Argv[0] == "cat" {
		b, err := os.ReadFile(req.Argv[1])
		if err != nil {
			code := 1
			return ExecResp{Code: &code, Stderr: []byte(err.Error())}, nil
		}
		code := 0
		return ExecResp{Code: &code, Stdout: b}, nil
	}
	code := 0
	return ExecResp{Code: &code}, nil
}

func (m *MockTransport) VerifyMount(_ context.Context, target HostTarget, mount domain.HostMount, checkRelPaths []string) (MountVerifyResult, error) {
	m.mu.Lock()
	offline := m.Offline[target.HostID]
	m.mu.Unlock()
	if offline {
		return MountVerifyResult{}, fmt.Errorf("host %s offline", target.HostID)
	}
	if err := domain.VerifyLocalMount(mount); err != nil {
		return MountVerifyResult{OK: false, Error: err.Error()}, nil
	}
	files := make(map[string]FileMeta, len(checkRelPaths))
	for _, rel := range checkRelPaths {
		lex, err := domain.ResolveLexicalPath(mount, rel)
		if err != nil {
			return MountVerifyResult{OK: false, Error: err.Error()}, nil
		}
		resolved, err := domain.VerifyPathWithinMount(mount.LocalPath, lex, false)
		if err != nil {
			return MountVerifyResult{OK: false, Error: err.Error()}, nil
		}
		meta := FileMeta{RelPath: rel, ResolvedPath: resolved}
		if st, statErr := os.Stat(resolved); statErr == nil && !st.IsDir() {
			sha, err := domain.FileSHA256(resolved)
			if err != nil {
				return MountVerifyResult{OK: false, Error: err.Error()}, nil
			}
			meta.Exists = true
			meta.SHA256 = sha
			meta.SizeBytes = st.Size()
		}
		files[rel] = meta
	}
	return MountVerifyResult{OK: true, Files: files}, nil
}

func (m *MockTransport) PullFileChunk(_ context.Context, target HostTarget, absPath string, offset int64, length int64) ([]byte, error) {
	m.mu.Lock()
	offline := m.Offline[target.HostID]
	corrupt := m.CorruptPulledBytes
	m.mu.Unlock()
	if offline {
		return nil, fmt.Errorf("host %s offline", target.HostID)
	}
	f, err := os.Open(absPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	if length <= 0 || length > MaxChunkBytes {
		length = MaxChunkBytes
	}
	buf := make([]byte, length)
	n, err := f.Read(buf)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	chunk := buf[:n]
	if corrupt && len(chunk) > 0 {
		chunk[0] ^= 0xff
	}
	m.PulledBytes.Add(int64(len(chunk)))
	return chunk, nil
}

func (m *MockTransport) PushFileChunk(_ context.Context, target HostTarget, stagingPath string, offset int64, data []byte) error {
	m.mu.Lock()
	offline := m.Offline[target.HostID]
	corrupt := m.CorruptPushedBytes
	m.mu.Unlock()
	if offline {
		return fmt.Errorf("host %s offline", target.HostID)
	}
	if err := os.MkdirAll(filepath.Dir(stagingPath), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(stagingPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	toWrite := append([]byte(nil), data...)
	if corrupt && len(toWrite) > 0 {
		toWrite[0] ^= 0xff
	}
	n, err := f.Write(toWrite)
	if err != nil {
		return err
	}
	m.PushedBytes.Add(int64(n))
	return nil
}

func (m *MockTransport) FinalizeStagedFile(_ context.Context, target HostTarget, stagingPath, destPath, expectedSHA256 string) error {
	m.mu.Lock()
	offline := m.Offline[target.HostID]
	m.mu.Unlock()
	if offline {
		return fmt.Errorf("host %s offline", target.HostID)
	}
	got, err := domain.FileSHA256(stagingPath)
	if err != nil {
		return err
	}
	if expectedSHA256 != "" && !strings.EqualFold(got, expectedSHA256) {
		_ = os.Remove(stagingPath)
		return fmt.Errorf("sha256 mismatch: got %s want %s", got, expectedSHA256)
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	return os.Rename(stagingPath, destPath)
}
