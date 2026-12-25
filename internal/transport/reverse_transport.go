package transport

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
)

// ErrWorkerNotRegistered is returned when a polling worker session is unknown or expired.
var ErrWorkerNotRegistered = errors.New("worker_not_registered")

const DefaultWorkerLeaseTTL = 18 * time.Second

// ReverseRPCRequest is dispatched by the coordinator to an outbound-connected worker node.
type ReverseRPCRequest struct {
	CallID string          `json:"call_id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// ReverseRPCResponse carries the result or error returned by a worker node for one CallID.
type ReverseRPCResponse struct {
	CallID string          `json:"call_id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

type reverseSession struct {
	hostID   string
	identity HostIdentity
	leaseTTL time.Duration
	lastSeen time.Time
	reqCh    chan ReverseRPCRequest
}

type reverseSub struct {
	ch          chan TerminalEvent
	labelFilter map[string]string
}

// ReverseWorkerHub implements NodeTransport over outbound HTTP long-poll worker sessions.
// Intermittent laptops/macOS nodes connect outward to the active Raft Leader with zero inbound sshd.
type ReverseWorkerHub struct {
	LeaseTTL time.Duration

	mu        sync.Mutex
	sessions  map[string]*reverseSession
	pending   map[string]chan ReverseRPCResponse
	subs      map[int]reverseSub
	nextSubID int
}

func NewReverseWorkerHub(leaseTTL time.Duration) *ReverseWorkerHub {
	if leaseTTL <= 0 {
		leaseTTL = DefaultWorkerLeaseTTL
	}
	return &ReverseWorkerHub{
		LeaseTTL: leaseTTL,
		sessions: make(map[string]*reverseSession),
		pending:  make(map[string]chan ReverseRPCResponse),
		subs:     make(map[int]reverseSub),
	}
}

func newCallID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "rpc_" + hex.EncodeToString(b[:])
}

func (h *ReverseWorkerHub) defaultLease() time.Duration {
	if h.LeaseTTL > 0 {
		return h.LeaseTTL
	}
	return DefaultWorkerLeaseTTL
}

// RegisterSession registers or refreshes an outbound worker session keyed by permanent core.id.
func (h *ReverseWorkerHub) RegisterSession(hostID string, id HostIdentity, leaseTTL time.Duration) {
	if leaseTTL <= 0 {
		leaseTTL = h.defaultLease()
	}
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, ok := h.sessions[hostID]; ok {
		existing.identity = id
		existing.leaseTTL = leaseTTL
		existing.lastSeen = now
		return
	}
	h.sessions[hostID] = &reverseSession{
		hostID:   hostID,
		identity: id,
		leaseTTL: leaseTTL,
		lastSeen: now,
		reqCh:    make(chan ReverseRPCRequest, 64),
	}
}

// UnregisterSession removes a worker session cleanly on shutdown and wakes pending callers.
func (h *ReverseWorkerHub) UnregisterSession(hostID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.sessions, hostID)
}

// HasActiveSession reports whether hostID has a non-expired outbound worker connection.
func (h *ReverseWorkerHub) HasActiveSession(hostID string) bool {
	if hostID == "" {
		return false
	}
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	sess, ok := h.sessions[hostID]
	if !ok {
		return false
	}
	return now.Sub(sess.lastSeen) <= sess.leaseTTL
}

// ExpiredHostIDs removes and returns all worker sessions whose lease has expired at now.
func (h *ReverseWorkerHub) ExpiredHostIDs(now time.Time) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var expired []string
	for id, sess := range h.sessions {
		if now.Sub(sess.lastSeen) > sess.leaseTTL {
			expired = append(expired, id)
			delete(h.sessions, id)
		}
	}
	return expired
}

// PollRequest waits up to maxWait for the next ReverseRPCRequest queued for hostID.
// Returns (nil, nil) on idle timeout, or (nil, ErrWorkerNotRegistered) if unregistered.
func (h *ReverseWorkerHub) PollRequest(ctx context.Context, hostID string, maxWait time.Duration) (*ReverseRPCRequest, error) {
	if maxWait <= 0 {
		maxWait = 6 * time.Second
	}
	h.mu.Lock()
	sess, ok := h.sessions[hostID]
	if !ok {
		h.mu.Unlock()
		return nil, ErrWorkerNotRegistered
	}
	sess.lastSeen = time.Now()
	reqCh := sess.reqCh
	h.mu.Unlock()

	timer := time.NewTimer(maxWait)
	defer timer.Stop()

	select {
	case req := <-reqCh:
		h.touch(hostID)
		cp := req
		return &cp, nil
	case <-timer.C:
		h.touch(hostID)
		return nil, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (h *ReverseWorkerHub) touch(hostID string) {
	h.mu.Lock()
	if sess, ok := h.sessions[hostID]; ok {
		sess.lastSeen = time.Now()
	}
	h.mu.Unlock()
}

// DeliverResponse completes an in-flight RPC call from a worker node.
func (h *ReverseWorkerHub) DeliverResponse(hostID string, resp ReverseRPCResponse) error {
	h.mu.Lock()
	if sess, ok := h.sessions[hostID]; ok {
		sess.lastSeen = time.Now()
	}
	ch, ok := h.pending[resp.CallID]
	if ok {
		delete(h.pending, resp.CallID)
	}
	h.mu.Unlock()
	if ok {
		select {
		case ch <- resp:
		default:
		}
	}
	return nil
}

// PublishEvents broadcasts terminal events pushed by a worker node to active event subscribers.
func (h *ReverseWorkerHub) PublishEvents(hostID string, events []TerminalEvent) error {
	h.mu.Lock()
	sess, ok := h.sessions[hostID]
	if !ok {
		h.mu.Unlock()
		return ErrWorkerNotRegistered
	}
	sess.lastSeen = time.Now()
	subs := make([]reverseSub, 0, len(h.subs))
	for _, s := range h.subs {
		subs = append(subs, s)
	}
	h.mu.Unlock()

	for _, ev := range events {
		if ev.HostID == "" {
			ev.HostID = hostID
		}
		for _, sub := range subs {
			if len(sub.labelFilter) > 0 && !labelsMatch(ev.Labels, sub.labelFilter) {
				continue
			}
			select {
			case sub.ch <- ev:
			default:
			}
		}
	}
	return nil
}

func (h *ReverseWorkerHub) call(ctx context.Context, hostID, method string, params any, out any) error {
	if hostID == "" {
		return errors.New("reverse_hc requires non-empty host_id")
	}
	var rawParams json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			return err
		}
		rawParams = b
	}
	callID := newCallID()
	respCh := make(chan ReverseRPCResponse, 1)

	now := time.Now()
	h.mu.Lock()
	sess, ok := h.sessions[hostID]
	if !ok || now.Sub(sess.lastSeen) > sess.leaseTTL {
		if ok {
			delete(h.sessions, hostID)
		}
		h.mu.Unlock()
		return fmt.Errorf("reverse_hc host %s offline", hostID)
	}
	h.pending[callID] = respCh
	reqCh := sess.reqCh
	h.mu.Unlock()

	defer func() {
		h.mu.Lock()
		delete(h.pending, callID)
		h.mu.Unlock()
	}()

	req := ReverseRPCRequest{
		CallID: callID,
		Method: method,
		Params: rawParams,
	}
	select {
	case reqCh <- req:
	case <-ctx.Done():
		return ctx.Err()
	default:
		return fmt.Errorf("reverse_hc worker %s request queue full", hostID)
	}

	select {
	case resp := <-respCh:
		if resp.Error != "" {
			return errors.New(resp.Error)
		}
		if out != nil && len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("decode reverse_hc %s result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (h *ReverseWorkerHub) ProbeHost(ctx context.Context, target HostTarget) (HostIdentity, error) {
	var id HostIdentity
	if err := h.call(ctx, target.HostID, "probe", nil, &id); err != nil {
		return HostIdentity{}, err
	}
	return id, nil
}

func (h *ReverseWorkerHub) ListMachines(_ context.Context) ([]MachineSnapshot, error) {
	return nil, nil
}

func (h *ReverseWorkerHub) RunTerminal(ctx context.Context, target HostTarget, req RunTerminalReq) (TerminalHandle, error) {
	var res TerminalHandle
	if err := h.call(ctx, target.HostID, "run_terminal", req, &res); err != nil {
		return TerminalHandle{}, err
	}
	if res.HostID == "" {
		res.HostID = target.HostID
	}
	return res, nil
}

func (h *ReverseWorkerHub) ListTerminals(ctx context.Context, target HostTarget, labels map[string]string, includeFinished bool) ([]TerminalInfo, error) {
	var res []TerminalInfo
	if err := h.call(ctx, target.HostID, "list_terminals", map[string]any{
		"labels":           labels,
		"include_finished": includeFinished,
	}, &res); err != nil {
		return nil, err
	}
	return res, nil
}

func (h *ReverseWorkerHub) SubscribeEvents(ctx context.Context, labelFilter map[string]string) (<-chan TerminalEvent, error) {
	ch := make(chan TerminalEvent, 128)
	var filterCopy map[string]string
	if len(labelFilter) > 0 {
		filterCopy = make(map[string]string, len(labelFilter))
		for k, v := range labelFilter {
			filterCopy[k] = v
		}
	}
	h.mu.Lock()
	subID := h.nextSubID
	h.nextSubID++
	h.subs[subID] = reverseSub{ch: ch, labelFilter: filterCopy}
	h.mu.Unlock()

	go func() {
		<-ctx.Done()
		h.mu.Lock()
		delete(h.subs, subID)
		close(ch)
		h.mu.Unlock()
	}()
	return ch, nil
}

func (h *ReverseWorkerHub) GetTerminal(ctx context.Context, target HostTarget, addr string) (TerminalInfo, error) {
	var res TerminalInfo
	if err := h.call(ctx, target.HostID, "get_terminal", map[string]any{"addr": addr}, &res); err != nil {
		return TerminalInfo{}, err
	}
	return res, nil
}

func (h *ReverseWorkerHub) ReadTerminal(ctx context.Context, target HostTarget, addr string, lines int) (ReadTerminalResult, error) {
	var res ReadTerminalResult
	if err := h.call(ctx, target.HostID, "read_terminal", map[string]any{"addr": addr, "lines": lines}, &res); err != nil {
		return ReadTerminalResult{}, err
	}
	return res, nil
}

func (h *ReverseWorkerHub) SendTerminal(ctx context.Context, target HostTarget, req SendTerminalReq) (SendTerminalResult, error) {
	var res SendTerminalResult
	if err := h.call(ctx, target.HostID, "send_terminal", req, &res); err != nil {
		return SendTerminalResult{}, err
	}
	return res, nil
}

// WaitTerminal slices long waits into <=40s worker RPC calls so each round-trip stays well inside
// the worker's 60s per-RPC context budget while preserving full timeout semantics.
func (h *ReverseWorkerHub) WaitTerminal(ctx context.Context, target HostTarget, req WaitTerminalReq) (WaitTerminalResult, error) {
	if strings.TrimSpace(req.Terminal) == "" {
		return WaitTerminalResult{}, errors.New("WaitTerminal requires terminal address")
	}
	total := req.TimeoutSec
	if total <= 0 {
		total = 60
	}
	deadline := time.Now().Add(time.Duration(total) * time.Second)
	var last WaitTerminalResult
	for {
		rem := int(time.Until(deadline).Seconds())
		if rem <= 0 {
			rem = 1
		}
		if rem > 40 {
			rem = 40
		}
		sliceReq := req
		sliceReq.TimeoutSec = rem
		var res WaitTerminalResult
		if err := h.call(ctx, target.HostID, "wait_terminal", sliceReq, &res); err != nil {
			return WaitTerminalResult{}, err
		}
		last = res
		if res.Ended || res.Reason != "timeout" || !time.Now().Before(deadline.Add(-500*time.Millisecond)) {
			if last.Terminal == "" {
				last.Terminal = req.Terminal
			}
			return last, nil
		}
		if ctx.Err() != nil {
			return WaitTerminalResult{Terminal: req.Terminal, Ended: false, Reason: "timeout", Status: last.Status, Turn: last.Turn}, nil
		}
	}
}

func (h *ReverseWorkerHub) LabelTerminal(ctx context.Context, target HostTarget, addr string, labels map[string]string) error {
	return h.call(ctx, target.HostID, "label_terminal", map[string]any{"addr": addr, "labels": labels}, nil)
}

func (h *ReverseWorkerHub) InterruptTerminal(ctx context.Context, target HostTarget, addr string) error {
	return h.call(ctx, target.HostID, "interrupt_terminal", map[string]any{"addr": addr}, nil)
}

func (h *ReverseWorkerHub) KillTerminal(ctx context.Context, target HostTarget, addr string) error {
	return h.call(ctx, target.HostID, "kill_terminal", map[string]any{"addr": addr}, nil)
}

func (h *ReverseWorkerHub) Exec(ctx context.Context, target HostTarget, req ExecReq) (ExecResp, error) {
	var res ExecResp
	if err := h.call(ctx, target.HostID, "exec", req, &res); err != nil {
		return ExecResp{}, err
	}
	return res, nil
}

func (h *ReverseWorkerHub) VerifyMount(ctx context.Context, target HostTarget, mount domain.HostMount, checkRelPaths []string) (MountVerifyResult, error) {
	return verifyMountViaExec(ctx, h, target, mount, checkRelPaths)
}

func (h *ReverseWorkerHub) PullFileChunk(ctx context.Context, target HostTarget, absPath string, offset int64, length int64) ([]byte, error) {
	return pullFileChunkViaExec(ctx, h, target, absPath, offset, length)
}

func (h *ReverseWorkerHub) PushFileChunk(ctx context.Context, target HostTarget, stagingPath string, offset int64, data []byte) error {
	return pushFileChunkViaExec(ctx, h, target, stagingPath, offset, data)
}

func (h *ReverseWorkerHub) FinalizeStagedFile(ctx context.Context, target HostTarget, stagingPath, destPath, expectedSHA256 string) error {
	return finalizeStagedFileViaExec(ctx, h, target, stagingPath, destPath, expectedSHA256)
}

// ExecuteReverseRPC executes a coordinator-issued ReverseRPCRequest against a worker's local NodeTransport.
func ExecuteReverseRPC(ctx context.Context, local NodeTransport, hostID string, req ReverseRPCRequest) ReverseRPCResponse {
	resp := ReverseRPCResponse{CallID: req.CallID}
	target := HostTarget{HostID: hostID, TransportMode: "local_hc"}
	marshal := func(v any) {
		if v == nil {
			resp.Result = json.RawMessage(`{}`)
			return
		}
		b, err := json.Marshal(v)
		if err != nil {
			resp.Error = err.Error()
			return
		}
		resp.Result = b
	}
	fail := func(err error) ReverseRPCResponse {
		resp.Error = err.Error()
		return resp
	}

	switch req.Method {
	case "probe":
		id, err := local.ProbeHost(ctx, target)
		if err != nil {
			return fail(err)
		}
		marshal(id)

	case "run_terminal":
		var p RunTerminalReq
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return fail(err)
		}
		handle, err := local.RunTerminal(ctx, target, p)
		if err != nil {
			return fail(err)
		}
		marshal(handle)

	case "list_terminals":
		var p struct {
			Labels          map[string]string `json:"labels"`
			IncludeFinished bool              `json:"include_finished"`
		}
		if len(req.Params) > 0 {
			if err := json.Unmarshal(req.Params, &p); err != nil {
				return fail(err)
			}
		}
		terms, err := local.ListTerminals(ctx, target, p.Labels, p.IncludeFinished)
		if err != nil {
			return fail(err)
		}
		marshal(terms)

	case "get_terminal":
		var p struct {
			Addr string `json:"addr"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return fail(err)
		}
		ti, err := local.GetTerminal(ctx, target, p.Addr)
		if err != nil {
			return fail(err)
		}
		marshal(ti)

	case "read_terminal":
		var p struct {
			Addr  string `json:"addr"`
			Lines int    `json:"lines"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return fail(err)
		}
		out, err := local.ReadTerminal(ctx, target, p.Addr, p.Lines)
		if err != nil {
			return fail(err)
		}
		marshal(out)

	case "send_terminal":
		var p SendTerminalReq
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return fail(err)
		}
		out, err := local.SendTerminal(ctx, target, p)
		if err != nil {
			return fail(err)
		}
		marshal(out)

	case "wait_terminal":
		var p WaitTerminalReq
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return fail(err)
		}
		out, err := local.WaitTerminal(ctx, target, p)
		if err != nil {
			return fail(err)
		}
		marshal(out)

	case "label_terminal":
		var p struct {
			Addr   string            `json:"addr"`
			Labels map[string]string `json:"labels"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return fail(err)
		}
		if err := local.LabelTerminal(ctx, target, p.Addr, p.Labels); err != nil {
			return fail(err)
		}
		marshal(map[string]any{"ok": true})

	case "interrupt_terminal":
		var p struct {
			Addr string `json:"addr"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return fail(err)
		}
		if err := local.InterruptTerminal(ctx, target, p.Addr); err != nil {
			return fail(err)
		}
		marshal(map[string]any{"ok": true})

	case "kill_terminal":
		var p struct {
			Addr string `json:"addr"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return fail(err)
		}
		if err := local.KillTerminal(ctx, target, p.Addr); err != nil {
			return fail(err)
		}
		marshal(map[string]any{"ok": true})

	case "exec":
		var p ExecReq
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return fail(err)
		}
		out, err := local.Exec(ctx, target, p)
		if err != nil {
			return fail(err)
		}
		marshal(out)

	default:
		return fail(fmt.Errorf("unknown reverse rpc method %q", req.Method))
	}
	return resp
}
