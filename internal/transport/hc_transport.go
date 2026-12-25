package transport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
)

const (
	// MaxChunkBytes stays safely below hc machine.exec's 8 MiB stdin/stdout cap.
	MaxChunkBytes = 2 * 1024 * 1024
)

// HCTargetTransport implements NodeTransport over local/remote herdr-core (`hc`).
type HCTargetTransport struct {
	Binary string   // path to hc binary (default "hc")
	Env    []string // optional extra env vars (e.g., HC_SESSION, XDG_*)
}

// NewHCTargetTransport creates a transport backed by the `hc` CLI & OpenRPC `hc connect`.
func NewHCTargetTransport(binary string, extraEnv ...string) *HCTargetTransport {
	if binary == "" {
		binary = "hc"
	}
	return &HCTargetTransport{Binary: binary, Env: extraEnv}
}

func (h *HCTargetTransport) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, h.Binary, args...)
	if len(h.Env) > 0 {
		cmd.Env = append(os.Environ(), h.Env...)
	}
	return cmd
}

type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int             `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error,omitempty"`
}

// callRPC runs one or more JSON-RPC calls over `hc connect` (always preceded by `hello`).
// It keeps stdin open until the matching response arrives because hc cancels in-flight RPCs
// (such as machine.exec) immediately if the client closes stdin.
func (h *HCTargetTransport) callRPC(ctx context.Context, method string, params any, out any) error {
	var reqPayload bytes.Buffer
	helloBytes, _ := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: 1, Method: "hello", Params: map[string]any{}})
	reqPayload.Write(helloBytes)
	reqPayload.WriteByte('\n')

	wantID := 1
	if method != "hello" {
		wantID = 2
		if params == nil {
			params = map[string]any{}
		}
		reqBytes, err := json.Marshal(rpcRequest{JSONRPC: "2.0", ID: 2, Method: method, Params: params})
		if err != nil {
			return err
		}
		reqPayload.Write(reqBytes)
		reqPayload.WriteByte('\n')
	}

	cmd := h.command(ctx, "connect")
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start hc connect %s: %w", method, err)
	}

	if _, err := stdinPipe.Write(reqPayload.Bytes()); err != nil {
		_ = stdinPipe.Close()
		_ = cmd.Wait()
		return fmt.Errorf("write hc connect %s: %w", method, err)
	}

	var matched *rpcResponse
	sc := bufio.NewScanner(stdoutPipe)
	// Allow up to 16 MiB lines for base64 chunked exec responses.
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var resp rpcResponse
		if err := json.Unmarshal([]byte(line), &resp); err != nil {
			continue
		}
		if resp.ID == wantID {
			cp := resp
			matched = &cp
			break
		}
	}
	scanErr := sc.Err()
	_ = stdinPipe.Close()
	waitErr := cmd.Wait()

	if matched == nil {
		if scanErr != nil {
			return scanErr
		}
		if waitErr != nil {
			return fmt.Errorf("hc connect %s failed: %w (stderr=%s)", method, waitErr, strings.TrimSpace(stderr.String()))
		}
		return fmt.Errorf("hc connect %s returned no matching response (stderr=%s)", method, strings.TrimSpace(stderr.String()))
	}
	if matched.Error != nil {
		return fmt.Errorf("hc rpc %s error (%d): %s", method, matched.Error.Code, matched.Error.Message)
	}
	if out != nil {
		if err := json.Unmarshal(matched.Result, out); err != nil {
			return fmt.Errorf("decode hc rpc %s result: %w", method, err)
		}
	}
	return nil
}

// isRPCCompatError reports whether an error indicates an RPC method/schema mismatch
// where falling back to the standard single-terminal `hc <cmd> --json` CLI should succeed.
func isRPCCompatError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "(-32601)") ||
		strings.Contains(msg, "(-32602)") ||
		strings.Contains(msg, "method not found") ||
		strings.Contains(msg, "unknown method") ||
		strings.Contains(msg, "unknown field") ||
		strings.Contains(msg, "decode hc rpc") ||
		strings.Contains(msg, "decode remote hc rpc")
}

func (h *HCTargetTransport) runCLI(ctx context.Context, args ...string) ([]byte, error) {
	cmd := h.command(ctx, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("hc %s failed: %w (stderr=%s)", strings.Join(args[:1], " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func buildCLIRunArgs(target HostTarget, req RunTerminalReq) []string {
	args := []string{"run", "--bg", "--json", "--no-parent", "--no-notify"}
	if req.Keep {
		args = append(args, "--keep")
	}
	if req.OutliveParent {
		args = append(args, "--outlive-parent")
	}
	if target.HCMachineName != "" {
		args = append(args, "--on", target.HCMachineName)
	}
	if req.Name != "" {
		args = append(args, "--name", req.Name)
	}
	if req.Cwd != "" {
		args = append(args, "--cwd", req.Cwd)
	}
	for k, v := range req.Labels {
		args = append(args, "--label", k+"="+v)
	}
	for k, v := range req.Env {
		args = append(args, "--env", k+"="+v)
	}
	args = append(args, "--")
	args = append(args, req.Argv...)
	return args
}

func (h *HCTargetTransport) ProbeHost(ctx context.Context, target HostTarget) (HostIdentity, error) {
	if target.HCMachineName == "" {
		var res struct {
			Core struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"core"`
			Generation              uint32 `json:"generation"`
			Version                 string `json:"version"`
			KeepsRunningAfterLogout *bool  `json:"keeps_running_after_logout"`
			LogoutLingerUser        string `json:"logout_linger_user"`
		}
		if err := h.callRPC(ctx, "hello", nil, &res); err != nil {
			return HostIdentity{}, err
		}
		return HostIdentity{
			CoreID:                  res.Core.ID,
			CoreName:                res.Core.Name,
			Generation:              res.Generation,
			HCVersion:               res.Version,
			KeepsRunningAfterLogout: res.KeepsRunningAfterLogout,
			LogoutLingerUser:        res.LogoutLingerUser,
			Online:                  true,
		}, nil
	}

	machines, err := h.ListMachines(ctx)
	if err != nil {
		return HostIdentity{}, err
	}
	for _, m := range machines {
		if m.Name == target.HCMachineName || (target.HostID != "" && m.CoreID == target.HostID) {
			return HostIdentity{
				CoreID:                  m.CoreID,
				CoreName:                m.Host,
				HCVersion:               m.Version,
				KeepsRunningAfterLogout: m.KeepsRunningAfterLogout,
				LogoutLingerUser:        m.LogoutLingerUser,
				Online:                  m.State == "connected",
			}, nil
		}
	}
	return HostIdentity{}, fmt.Errorf("hc machine %q not found", target.HCMachineName)
}

func (h *HCTargetTransport) ListMachines(ctx context.Context) ([]MachineSnapshot, error) {
	var res struct {
		Machines []MachineSnapshot `json:"machines"`
	}
	if err := h.callRPC(ctx, "machine.list", nil, &res); err != nil {
		return nil, err
	}
	return res.Machines, nil
}

func (h *HCTargetTransport) RunTerminal(ctx context.Context, target HostTarget, req RunTerminalReq) (TerminalHandle, error) {
	if len(req.Argv) == 0 {
		return TerminalHandle{}, errors.New("RunTerminal requires non-empty argv")
	}
	params := map[string]any{
		"argv":   req.Argv,
		"labels": req.Labels,
		"keep":   req.Keep,
		"notify": false,
	}
	if req.Cwd != "" {
		params["cwd"] = req.Cwd
	}
	if target.HCMachineName != "" {
		params["on"] = target.HCMachineName
	}
	if req.Name != "" {
		params["name"] = req.Name
	}
	if len(req.Env) > 0 {
		params["env"] = req.Env
	}
	if req.OutliveParent {
		params["outlive_parent"] = true
	}
	if req.NoParent {
		params["no_parent"] = true
	}

	var res struct {
		Address string            `json:"address"`
		Labels  map[string]string `json:"labels"`
		PID     *int              `json:"pid"`
	}
	if err := h.callRPC(ctx, "terminal.run", params, &res); err != nil {
		if !isRPCCompatError(err) {
			return TerminalHandle{}, err
		}
		out, cliErr := h.runCLI(ctx, buildCLIRunArgs(target, req)...)
		if cliErr != nil {
			return TerminalHandle{}, cliErr
		}
		if err := json.Unmarshal(bytes.TrimSpace(out), &res); err != nil {
			return TerminalHandle{}, fmt.Errorf("decode hc run --json: %w", err)
		}
	}
	pid := 0
	if res.PID != nil {
		pid = *res.PID
	}
	return TerminalHandle{
		Address: res.Address,
		HostID:  target.HostID,
		Labels:  res.Labels,
		PID:     pid,
	}, nil
}

func (h *HCTargetTransport) ListTerminals(ctx context.Context, target HostTarget, labels map[string]string, includeFinished bool) ([]TerminalInfo, error) {
	params := map[string]any{
		"all": includeFinished,
	}
	if len(labels) > 0 {
		params["labels"] = labels
	}
	var res struct {
		Terminals []TerminalInfo `json:"terminals"`
	}
	if err := h.callRPC(ctx, "terminal.list", params, &res); err != nil {
		return nil, err
	}
	// Filter out remote `<machine>/<id>` mirrors when listing a core's own local terminals,
	// and match the exact machine prefix when targeting a paired `hc machine` peer.
	var filtered []TerminalInfo
	if target.HCMachineName == "" {
		for _, t := range res.Terminals {
			if !strings.Contains(t.Address, "/") {
				filtered = append(filtered, t)
			}
		}
		return filtered, nil
	}
	prefix := target.HCMachineName + "/"
	for _, t := range res.Terminals {
		if strings.HasPrefix(t.Address, prefix) {
			filtered = append(filtered, t)
		}
	}
	return filtered, nil
}

func (h *HCTargetTransport) SubscribeEvents(ctx context.Context, labelFilter map[string]string) (<-chan TerminalEvent, error) {
	args := []string{"events", "--json"}
	for k, v := range labelFilter {
		args = append(args, "--label", fmt.Sprintf("%s=%s", k, v))
	}
	cmd := h.command(ctx, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	ch := make(chan TerminalEvent, 64)
	go func() {
		defer close(ch)
		defer func() { _ = cmd.Wait() }()
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			var notif struct {
				Method string `json:"method"`
				Params struct {
					Seq      uint64          `json:"seq"`
					Type     string          `json:"type"`
					Terminal string          `json:"terminal"`
					Data     json.RawMessage `json:"data"`
				} `json:"params"`
			}
			if err := json.Unmarshal([]byte(line), &notif); err != nil || notif.Method != "event" {
				continue
			}
			ev := TerminalEvent{
				Seq:      notif.Params.Seq,
				Type:     notif.Params.Type,
				Terminal: notif.Params.Terminal,
			}
			switch ev.Type {
			case "created":
				var d struct {
					Labels map[string]string `json:"labels"`
				}
				_ = json.Unmarshal(notif.Params.Data, &d)
				ev.Labels = d.Labels
			case "status":
				var d struct {
					Status *OSCStatus `json:"status"`
				}
				_ = json.Unmarshal(notif.Params.Data, &d)
				ev.Status = d.Status
			case "finished":
				var d struct {
					ExitCode *int   `json:"exit_code"`
					Reason   string `json:"reason"`
				}
				_ = json.Unmarshal(notif.Params.Data, &d)
				ev.ExitCode = d.ExitCode
				ev.Reason = d.Reason
			}
			select {
			case ch <- ev:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

func (h *HCTargetTransport) qualifyAddr(target HostTarget, addr string) string {
	if target.HCMachineName != "" && !strings.Contains(addr, "/") {
		return target.HCMachineName + "/" + addr
	}
	return addr
}

func (h *HCTargetTransport) GetTerminal(ctx context.Context, target HostTarget, addr string) (TerminalInfo, error) {
	qualified := h.qualifyAddr(target, addr)
	var res TerminalInfo
	if err := h.callRPC(ctx, "terminal.get", map[string]any{
		"terminal": qualified,
	}, &res); err != nil {
		if !isRPCCompatError(err) {
			return TerminalInfo{}, err
		}
		out, cliErr := h.runCLI(ctx, "get", "--json", qualified)
		if cliErr != nil {
			return TerminalInfo{}, cliErr
		}
		if err := json.Unmarshal(bytes.TrimSpace(out), &res); err != nil {
			return TerminalInfo{}, fmt.Errorf("decode hc get --json: %w", err)
		}
	}
	return res, nil
}

func (h *HCTargetTransport) ReadTerminal(ctx context.Context, target HostTarget, addr string, lines int) (ReadTerminalResult, error) {
	if lines < 0 {
		lines = 0
	}
	qualified := h.qualifyAddr(target, addr)
	var res ReadTerminalResult
	if err := h.callRPC(ctx, "terminal.read", map[string]any{
		"terminal": qualified,
		"lines":    lines,
	}, &res); err != nil {
		if !isRPCCompatError(err) {
			return ReadTerminalResult{}, err
		}
		out, cliErr := h.runCLI(ctx, "read", "--lines", strconv.Itoa(lines), qualified)
		if cliErr != nil {
			return ReadTerminalResult{}, cliErr
		}
		return ReadTerminalResult{Text: string(out), Complete: true, How: "cli"}, nil
	}
	return res, nil
}

func (h *HCTargetTransport) SendTerminal(ctx context.Context, target HostTarget, req SendTerminalReq) (SendTerminalResult, error) {
	if strings.TrimSpace(req.Terminal) == "" {
		return SendTerminalResult{}, errors.New("SendTerminal requires terminal address")
	}
	qualified := h.qualifyAddr(target, req.Terminal)
	params := map[string]any{
		"terminal": qualified,
		"text":     req.Text,
	}
	if req.IfStatus != "" {
		params["if"] = req.IfStatus
	}
	if req.Force {
		params["force"] = true
	}
	var res SendTerminalResult
	if err := h.callRPC(ctx, "terminal.send", params, &res); err != nil {
		if !isRPCCompatError(err) {
			return SendTerminalResult{}, err
		}
		args := []string{"send", "--json"}
		if req.IfStatus != "" {
			args = append(args, "--if", req.IfStatus)
		}
		if req.Force {
			args = append(args, "--force")
		}
		args = append(args, qualified, req.Text)
		out, cliErr := h.runCLI(ctx, args...)
		if cliErr != nil {
			return SendTerminalResult{}, cliErr
		}
		if err := json.Unmarshal(bytes.TrimSpace(out), &res); err != nil {
			return SendTerminalResult{}, fmt.Errorf("decode hc send --json: %w", err)
		}
	}
	return res, nil
}

func (h *HCTargetTransport) WaitTerminal(ctx context.Context, target HostTarget, req WaitTerminalReq) (WaitTerminalResult, error) {
	if strings.TrimSpace(req.Terminal) == "" {
		return WaitTerminalResult{}, errors.New("WaitTerminal requires terminal address")
	}
	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	qualified := h.qualifyAddr(target, req.Terminal)
	// Fast check against AfterTurn so we don't wait indefinitely on an already-idle prior turn.
	if req.AfterTurn != nil {
		if ti, gErr := h.GetTerminal(ctx, target, req.Terminal); gErr == nil {
			if ti.State == "finished" {
				return WaitTerminalResult{Terminal: req.Terminal, Ended: true, Reason: "exit", Turn: ti.Turn, ExitCode: ti.ExitCode}, nil
			}
			if ti.Status != nil && (ti.Status.State == "blocked" || ti.Status.State == "error" || (ti.Status.State != "working" && ti.Turn > *req.AfterTurn)) {
				return WaitTerminalResult{Terminal: req.Terminal, Ended: true, Reason: "status", Status: ti.Status.State, Turn: ti.Turn}, nil
			}
		}
	}
	params := map[string]any{
		"terminal": qualified,
		"timeout":  timeoutSec,
	}
	var res WaitTerminalResult
	err := h.callRPC(ctx, "terminal.wait", params, &res)
	if err != nil && isRPCCompatError(err) {
		out, cliErr := h.runCLI(ctx, "wait", "--json", "--timeout", strconv.Itoa(timeoutSec), qualified)
		if cliErr != nil {
			return WaitTerminalResult{}, cliErr
		}
		if uErr := json.Unmarshal(bytes.TrimSpace(out), &res); uErr != nil {
			return WaitTerminalResult{}, fmt.Errorf("decode hc wait --json: %w", uErr)
		}
		err = nil
	}
	if err != nil {
		// Graceful CLI poll fallback when rpc context times out vs real errors.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return WaitTerminalResult{Terminal: req.Terminal, Ended: false, Reason: "timeout"}, nil
		}
		return WaitTerminalResult{}, err
	}
	if res.Terminal == "" {
		res.Terminal = req.Terminal
	}
	// If single-terminal wait returned immediately with stale idle turn, wait briefly up to deadline.
	if req.AfterTurn != nil && res.Ended && res.Reason == "status" && res.Status != "blocked" && res.Status != "error" && res.Turn <= *req.AfterTurn {
		deadline := time.Now().Add(time.Duration(timeoutSec) * time.Second)
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return WaitTerminalResult{Terminal: req.Terminal, Ended: false, Reason: "timeout", Status: res.Status, Turn: res.Turn}, nil
			case <-time.After(350 * time.Millisecond):
			}
			ti, gErr := h.GetTerminal(ctx, target, req.Terminal)
			if gErr != nil {
				continue
			}
			if ti.State == "finished" {
				return WaitTerminalResult{Terminal: req.Terminal, Ended: true, Reason: "exit", Turn: ti.Turn, ExitCode: ti.ExitCode}, nil
			}
			if ti.Status != nil && (ti.Status.State == "blocked" || ti.Status.State == "error" || (ti.Status.State != "working" && ti.Turn > *req.AfterTurn)) {
				return WaitTerminalResult{Terminal: req.Terminal, Ended: true, Reason: "status", Status: ti.Status.State, Turn: ti.Turn}, nil
			}
		}
		return WaitTerminalResult{Terminal: req.Terminal, Ended: false, Reason: "timeout", Status: res.Status, Turn: res.Turn}, nil
	}
	return res, nil
}

func (h *HCTargetTransport) LabelTerminal(ctx context.Context, target HostTarget, addr string, labels map[string]string) error {
	if strings.TrimSpace(addr) == "" {
		return errors.New("LabelTerminal requires terminal address")
	}
	return h.callRPC(ctx, "terminal.label", map[string]any{
		"terminal": h.qualifyAddr(target, addr),
		"labels":   labels,
	}, nil)
}

func (h *HCTargetTransport) InterruptTerminal(ctx context.Context, target HostTarget, addr string) error {
	return h.callRPC(ctx, "terminal.interrupt", map[string]any{
		"terminal": h.qualifyAddr(target, addr),
		"timeout":  5,
	}, nil)
}

func (h *HCTargetTransport) KillTerminal(ctx context.Context, target HostTarget, addr string) error {
	return h.callRPC(ctx, "terminal.kill", map[string]any{
		"terminal": h.qualifyAddr(target, addr),
	}, nil)
}

func (h *HCTargetTransport) Exec(ctx context.Context, target HostTarget, req ExecReq) (ExecResp, error) {
	if len(req.Argv) == 0 {
		return ExecResp{}, errors.New("Exec requires non-empty argv")
	}
	params := map[string]any{
		"argv": req.Argv,
	}
	if target.HCMachineName != "" {
		params["on"] = target.HCMachineName
	}
	if req.Cwd != "" {
		params["cwd"] = req.Cwd
	}
	if len(req.Env) > 0 {
		params["env"] = req.Env
	}
	if len(req.Stdin) > 0 {
		params["input"] = base64.StdEncoding.EncodeToString(req.Stdin)
	}
	if req.TimeoutSec > 0 {
		params["timeout"] = req.TimeoutSec
	}

	var raw struct {
		Code      *int   `json:"code"`
		Signal    *int   `json:"signal"`
		Stdout    string `json:"stdout"`
		Stderr    string `json:"stderr"`
		TimedOut  bool   `json:"timed_out"`
		Truncated bool   `json:"truncated"`
		MS        uint64 `json:"ms"`
	}
	if err := h.callRPC(ctx, "machine.exec", params, &raw); err != nil {
		return ExecResp{}, err
	}
	outBytes, err := base64.StdEncoding.DecodeString(raw.Stdout)
	if err != nil {
		return ExecResp{}, fmt.Errorf("decode exec stdout: %w", err)
	}
	errBytes, err := base64.StdEncoding.DecodeString(raw.Stderr)
	if err != nil {
		return ExecResp{}, fmt.Errorf("decode exec stderr: %w", err)
	}
	return ExecResp{
		Code:       raw.Code,
		Signal:     raw.Signal,
		Stdout:     outBytes,
		Stderr:     errBytes,
		TimedOut:   raw.TimedOut,
		Truncated:  raw.Truncated,
		DurationMS: raw.MS,
	}, nil
}

// VerifyMount validates a mount on local or remote host without ever creating missing mount directories.
func (h *HCTargetTransport) VerifyMount(ctx context.Context, target HostTarget, mount domain.HostMount, checkRelPaths []string) (MountVerifyResult, error) {
	if target.HCMachineName == "" {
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
				sha, shaErr := domain.FileSHA256(resolved)
				if shaErr != nil {
					return MountVerifyResult{OK: false, Error: shaErr.Error()}, nil
				}
				meta.Exists = true
				meta.SHA256 = sha
				meta.SizeBytes = st.Size()
			}
			files[rel] = meta
		}
		return MountVerifyResult{OK: true, Files: files}, nil
	}

	// Remote verification via python3 over hc machine.exec (zero extra binary on execution nodes).
	payload, _ := json.Marshal(map[string]any{
		"local_path":       mount.LocalPath,
		"sentinel_relpath": mount.SentinelRelPath,
		"sentinel_sha256":  mount.SentinelSHA256,
		"check_relpaths":   checkRelPaths,
	})
	const pyScript = `
import hashlib, json, os, sys
req = json.loads(sys.stdin.read())
root = req["local_path"]
if not os.path.isabs(root) or not os.path.isdir(root):
    print(json.dumps({"ok": False, "error": f"mount directory missing: {root}"}))
    sys.exit(0)
if len(os.listdir(root)) == 0:
    print(json.dumps({"ok": False, "error": f"mount point is empty: {root}"}))
    sys.exit(0)
real_root = os.path.realpath(root)
def within(base, cand):
    rel = os.path.relpath(cand, base)
    return rel == "." or (rel != ".." and not rel.startswith(".." + os.sep))
def sha256_file(p):
    h = hashlib.sha256()
    with open(p, "rb") as f:
        for chunk in iter(lambda: f.read(1048576), b""):
            h.update(chunk)
    return h.hexdigest()
def resolve_safe(rel, must_exist):
    if rel.startswith("/") or "\\" in rel or any(s in ("", ".", "..") for s in rel.split("/")):
        raise ValueError(f"forbidden relpath: {rel}")
    joined = os.path.normpath(os.path.join(root, rel))
    if must_exist:
        real_t = os.path.realpath(joined)
        if not os.path.exists(real_t) or not within(real_root, real_t):
            raise ValueError(f"path escapes mount or missing: {rel}")
        return real_t
    cur = joined
    tail = []
    while not os.path.lexists(cur):
        parent = os.path.dirname(cur)
        if parent == cur:
            raise ValueError(f"no ancestor for {rel}")
        tail.append(os.path.basename(cur))
        cur = parent
    real_a = os.path.realpath(cur)
    if not within(real_root, real_a):
        raise ValueError(f"symlink escape in {rel}")
    res = os.path.normpath(os.path.join(real_a, *reversed(tail)))
    if not within(real_root, res):
        raise ValueError(f"path escapes mount: {rel}")
    return res
try:
    if req.get("sentinel_relpath"):
        sp = resolve_safe(req["sentinel_relpath"], True)
        if req.get("sentinel_sha256"):
            got = sha256_file(sp)
            if got.lower() != req["sentinel_sha256"].lower():
                print(json.dumps({"ok": False, "error": f"sentinel sha256 mismatch: {got}"}))
                sys.exit(0)
    files = {}
    for rel in req.get("check_relpaths") or []:
        rp = resolve_safe(rel, False)
        meta = {"rel_path": rel, "resolved_path": rp, "exists": False, "size_bytes": 0}
        if os.path.isfile(rp):
            meta["exists"] = True
            meta["size_bytes"] = os.path.getsize(rp)
            meta["sha256"] = sha256_file(rp)
        files[rel] = meta
    print(json.dumps({"ok": True, "files": files}))
except Exception as e:
    print(json.dumps({"ok": False, "error": str(e)}))
`
	resp, err := h.Exec(ctx, target, ExecReq{
		Argv:       []string{"python3", "-c", pyScript},
		Stdin:      payload,
		TimeoutSec: 30,
	})
	if err != nil {
		return MountVerifyResult{}, err
	}
	if resp.Code == nil || *resp.Code != 0 {
		return MountVerifyResult{OK: false, Error: fmt.Sprintf("remote verify failed: %s", strings.TrimSpace(string(resp.Stderr)))}, nil
	}
	var out MountVerifyResult
	if err := json.Unmarshal(resp.Stdout, &out); err != nil {
		return MountVerifyResult{}, fmt.Errorf("decode remote verify output: %w", err)
	}
	return out, nil
}

func (h *HCTargetTransport) PullFileChunk(ctx context.Context, target HostTarget, absPath string, offset int64, length int64) ([]byte, error) {
	if length <= 0 || length > MaxChunkBytes {
		length = MaxChunkBytes
	}
	const pyRead = `
import sys
p, off, ln = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
with open(p, "rb") as f:
    f.seek(off)
    sys.stdout.buffer.write(f.read(ln))
`
	resp, err := h.Exec(ctx, target, ExecReq{
		Argv:       []string{"python3", "-c", pyRead, absPath, strconv.FormatInt(offset, 10), strconv.FormatInt(length, 10)},
		TimeoutSec: 60,
	})
	if err != nil {
		return nil, err
	}
	if resp.Code == nil || *resp.Code != 0 {
		return nil, fmt.Errorf("pull chunk failed: %s", strings.TrimSpace(string(resp.Stderr)))
	}
	return resp.Stdout, nil
}

func (h *HCTargetTransport) PushFileChunk(ctx context.Context, target HostTarget, stagingPath string, offset int64, data []byte) error {
	if len(data) > MaxChunkBytes {
		return fmt.Errorf("chunk size %d exceeds max %d", len(data), MaxChunkBytes)
	}
	const pyWrite = `
import os, sys
p, off = sys.argv[1], int(sys.argv[2])
os.makedirs(os.path.dirname(p), exist_ok=True)
mode = "r+b" if os.path.exists(p) else "wb"
with open(p, mode) as f:
    f.seek(off)
    f.write(sys.stdin.buffer.read())
`
	resp, err := h.Exec(ctx, target, ExecReq{
		Argv:       []string{"python3", "-c", pyWrite, stagingPath, strconv.FormatInt(offset, 10)},
		Stdin:      data,
		TimeoutSec: 60,
	})
	if err != nil {
		return err
	}
	if resp.Code == nil || *resp.Code != 0 {
		return fmt.Errorf("push chunk failed: %s", strings.TrimSpace(string(resp.Stderr)))
	}
	return nil
}

func (h *HCTargetTransport) FinalizeStagedFile(ctx context.Context, target HostTarget, stagingPath, destPath, expectedSHA256 string) error {
	const pyFinalize = `
import hashlib, os, sys
src, dst, want = sys.argv[1], sys.argv[2], sys.argv[3].lower()
h = hashlib.sha256()
with open(src, "rb") as f:
    for chunk in iter(lambda: f.read(1048576), b""):
        h.update(chunk)
got = h.hexdigest().lower()
if want and got != want:
    os.remove(src)
    sys.stderr.write(f"sha256 mismatch: got {got} want {want}\n")
    sys.exit(2)
os.makedirs(os.path.dirname(dst), exist_ok=True)
os.replace(src, dst)
`
	if target.HCMachineName == "" {
		// Fast local path with atomic rename + SHA-256 verification.
		got, err := domain.FileSHA256(stagingPath)
		if err != nil {
			return err
		}
		if expectedSHA256 != "" && !strings.EqualFold(got, expectedSHA256) {
			_ = os.Remove(stagingPath)
			return fmt.Errorf("staged file sha256 mismatch: got %s want %s", got, expectedSHA256)
		}
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return err
		}
		return os.Rename(stagingPath, destPath)
	}

	resp, err := h.Exec(ctx, target, ExecReq{
		Argv:       []string{"python3", "-c", pyFinalize, stagingPath, destPath, expectedSHA256},
		TimeoutSec: 60,
	})
	if err != nil {
		return err
	}
	if resp.Code == nil || *resp.Code != 0 {
		return fmt.Errorf("finalize staged file failed: %s", strings.TrimSpace(string(resp.Stderr)))
	}
	return nil
}
