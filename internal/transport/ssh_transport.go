package transport

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
)

// SSHDirectTransport implements NodeTransport by speaking hc OpenRPC directly over
// `ssh <target> hc connect` and `ssh <target> hc events --json`.
// The coordinator requires ZERO local Herdr/hc components when using this transport,
// while natively inheriting Tailscale SSH, ~/.ssh/config, ProxyJump, and ssh-agent.
type SSHDirectTransport struct {
	SSHBinary string
	SSHArgs   []string
	PeersFn   func(ctx context.Context) ([]HostTarget, error)
}

func NewSSHDirectTransport(sshBinary string, peersFn func(ctx context.Context) ([]HostTarget, error)) *SSHDirectTransport {
	if strings.TrimSpace(sshBinary) == "" {
		sshBinary = "ssh"
	}
	return &SSHDirectTransport{
		SSHBinary: sshBinary,
		SSHArgs: []string{
			"-o", "BatchMode=yes",
			"-o", "ConnectTimeout=10",
			"-o", "ServerAliveInterval=15",
			"-o", "ServerAliveCountMax=3",
		},
		PeersFn: peersFn,
	}
}

func (s *SSHDirectTransport) sshBin() string {
	if s.SSHBinary != "" {
		return s.SSHBinary
	}
	return "ssh"
}

// ParseSSHTarget normalizes user@host, user@host:port, user@[::1]:port, or ssh://user@host:port
// into a clean OpenSSH destination (`user@host` or `host`) and optional port number.
// An explicitPort > 0 always overrides any port embedded in raw.
func ParseSSHTarget(raw string, explicitPort int) (string, int) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", explicitPort
	}
	userPart := ""
	hostPart := raw
	parsedPort := 0

	if strings.HasPrefix(raw, "ssh://") {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" {
			if u.User != nil && u.User.Username() != "" {
				userPart = u.User.Username()
			}
			hostPart = u.Hostname()
			if pStr := u.Port(); pStr != "" {
				if p, pErr := strconv.Atoi(pStr); pErr == nil && p > 0 && p <= 65535 {
					parsedPort = p
				}
			}
		}
	} else {
		if at := strings.LastIndex(raw, "@"); at >= 0 {
			userPart = raw[:at]
			hostPart = raw[at+1:]
		}
		if h, pStr, err := net.SplitHostPort(hostPart); err == nil && h != "" && pStr != "" {
			if p, pErr := strconv.Atoi(pStr); pErr == nil && p > 0 && p <= 65535 {
				hostPart = h
				parsedPort = p
			}
		}
	}

	dest := hostPart
	if userPart != "" {
		dest = userPart + "@" + hostPart
	}
	port := parsedPort
	if explicitPort > 0 {
		port = explicitPort
	}
	return dest, port
}

func (s *SSHDirectTransport) remoteCommand(target HostTarget, subArgs ...string) ([]string, error) {
	dest, port := ParseSSHTarget(target.SSHTarget, target.SSHPort)
	if dest == "" {
		return nil, fmt.Errorf("ssh_hc host %q has empty ssh_target", target.HostID)
	}
	hcBin := target.HCBinary
	if hcBin == "" {
		hcBin = "hc"
	}
	args := make([]string, 0, len(s.SSHArgs)+len(subArgs)+6)
	if len(s.SSHArgs) > 0 && target.Ephemeral {
		for _, a := range s.SSHArgs {
			switch a {
			case "ConnectTimeout=10":
				args = append(args, "ConnectTimeout=2")
			case "ServerAliveInterval=15":
				args = append(args, "ServerAliveInterval=5")
			case "ServerAliveCountMax=3":
				args = append(args, "ServerAliveCountMax=2")
			default:
				args = append(args, a)
			}
		}
	} else {
		args = append(args, s.SSHArgs...)
	}
	if port > 0 {
		args = append(args, "-p", strconv.Itoa(port))
	}
	args = append(args, dest, hcBin)
	args = append(args, subArgs...)
	if target.HCSession != "" && len(subArgs) > 0 && subArgs[0] == "connect" {
		args = append(args, "--session", target.HCSession)
	}
	return args, nil
}

func (s *SSHDirectTransport) callRPC(ctx context.Context, target HostTarget, method string, params any, out any) error {
	args, err := s.remoteCommand(target, "connect")
	if err != nil {
		return err
	}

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

	cmd := exec.CommandContext(ctx, s.sshBin(), args...)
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
		return fmt.Errorf("start ssh hc connect (%s %s): %w", target.SSHTarget, method, err)
	}
	if _, err := stdinPipe.Write(reqPayload.Bytes()); err != nil {
		_ = stdinPipe.Close()
		_ = cmd.Wait()
		return fmt.Errorf("write ssh hc connect (%s %s): %w", target.SSHTarget, method, err)
	}

	var matched *rpcResponse
	sc := bufio.NewScanner(stdoutPipe)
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
			return fmt.Errorf("ssh hc connect (%s %s) failed: %w (stderr=%s)", target.SSHTarget, method, waitErr, strings.TrimSpace(stderr.String()))
		}
		return fmt.Errorf("ssh hc connect (%s %s) returned no response (stderr=%s)", target.SSHTarget, method, strings.TrimSpace(stderr.String()))
	}
	if matched.Error != nil {
		return fmt.Errorf("remote hc rpc %s on %s error (%d): %s", method, target.SSHTarget, matched.Error.Code, matched.Error.Message)
	}
	if out != nil {
		if err := json.Unmarshal(matched.Result, out); err != nil {
			return fmt.Errorf("decode remote hc rpc %s result: %w", method, err)
		}
	}
	return nil
}

func shellQuoteArg(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func (s *SSHDirectTransport) runRemoteHC(ctx context.Context, target HostTarget, subArgs ...string) ([]byte, error) {
	quoted := make([]string, len(subArgs))
	for i, a := range subArgs {
		quoted[i] = shellQuoteArg(a)
	}
	args, err := s.remoteCommand(target, quoted...)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, s.sshBin(), args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ssh hc %s on %s failed: %w (stderr=%s)", strings.Join(subArgs[:1], " "), target.SSHTarget, err, strings.TrimSpace(stderr.String()))
	}
	return stdout.Bytes(), nil
}

func (s *SSHDirectTransport) ProbeHost(ctx context.Context, target HostTarget) (HostIdentity, error) {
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
	if err := s.callRPC(ctx, target, "hello", nil, &res); err != nil {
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

func (s *SSHDirectTransport) ListMachines(_ context.Context) ([]MachineSnapshot, error) {
	// SSHDirectTransport manages execution nodes directly from the replicated host registry.
	return nil, nil
}

func (s *SSHDirectTransport) RunTerminal(ctx context.Context, target HostTarget, req RunTerminalReq) (TerminalHandle, error) {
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
	if err := s.callRPC(ctx, target, "terminal.run", params, &res); err != nil {
		if !isRPCCompatError(err) {
			return TerminalHandle{}, err
		}
		out, cliErr := s.runRemoteHC(ctx, target, buildCLIRunArgs(HostTarget{}, req)...)
		if cliErr != nil {
			return TerminalHandle{}, cliErr
		}
		if err := json.Unmarshal(bytes.TrimSpace(out), &res); err != nil {
			return TerminalHandle{}, fmt.Errorf("decode remote hc run --json: %w", err)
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

func (s *SSHDirectTransport) ListTerminals(ctx context.Context, target HostTarget, labels map[string]string, includeFinished bool) ([]TerminalInfo, error) {
	params := map[string]any{"all": includeFinished}
	if len(labels) > 0 {
		params["labels"] = labels
	}
	var res struct {
		Terminals []TerminalInfo `json:"terminals"`
	}
	if err := s.callRPC(ctx, target, "terminal.list", params, &res); err != nil {
		return nil, err
	}
	var filtered []TerminalInfo
	for _, t := range res.Terminals {
		if !strings.Contains(t.Address, "/") {
			filtered = append(filtered, t)
		}
	}
	return filtered, nil
}

func (s *SSHDirectTransport) SubscribeEvents(ctx context.Context, labelFilter map[string]string) (<-chan TerminalEvent, error) {
	ch := make(chan TerminalEvent, 128)
	go func() {
		defer close(ch)
		var mu sync.Mutex
		active := make(map[string]context.CancelFunc)
		defer func() {
			mu.Lock()
			for _, cancel := range active {
				cancel()
			}
			mu.Unlock()
		}()

		syncPeers := func() {
			if s.PeersFn == nil {
				return
			}
			peers, err := s.PeersFn(ctx)
			if err != nil {
				return
			}
			seen := make(map[string]bool, len(peers))
			for _, p := range peers {
				if p.SSHTarget == "" {
					continue
				}
				seen[p.HostID] = true
				mu.Lock()
				_, running := active[p.HostID]
				if !running {
					pCtx, pCancel := context.WithCancel(ctx)
					active[p.HostID] = pCancel
					go s.streamHostEvents(pCtx, p, labelFilter, ch)
				}
				mu.Unlock()
			}
			mu.Lock()
			for id, cancel := range active {
				if !seen[id] {
					cancel()
					delete(active, id)
				}
			}
			mu.Unlock()
		}

		syncPeers()
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				syncPeers()
			}
		}
	}()
	return ch, nil
}

func (s *SSHDirectTransport) streamHostEvents(ctx context.Context, target HostTarget, labelFilter map[string]string, out chan<- TerminalEvent) {
	subArgs := []string{"events", "--json"}
	for k, v := range labelFilter {
		subArgs = append(subArgs, "--label", fmt.Sprintf("%s=%s", k, v))
	}
	for {
		if ctx.Err() != nil {
			return
		}
		args, err := s.remoteCommand(target, subArgs...)
		if err != nil {
			return
		}
		cmd := exec.CommandContext(ctx, s.sshBin(), args...)
		stdout, err := cmd.StdoutPipe()
		if err == nil && cmd.Start() == nil {
			sc := bufio.NewScanner(stdout)
			sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if line == "" {
					continue
				}
				if ev, ok := parseHCEventLine(line, target.HostID); ok {
					select {
					case out <- ev:
					case <-ctx.Done():
						_ = cmd.Wait()
						return
					}
				}
			}
			_ = cmd.Wait()
		}
		select {
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
			return
		}
	}
}

func parseHCEventLine(line, hostID string) (TerminalEvent, bool) {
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
		return TerminalEvent{}, false
	}
	ev := TerminalEvent{
		Seq:      notif.Params.Seq,
		Type:     notif.Params.Type,
		Terminal: notif.Params.Terminal,
		HostID:   hostID,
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
	return ev, true
}

func (s *SSHDirectTransport) GetTerminal(ctx context.Context, target HostTarget, addr string) (TerminalInfo, error) {
	var res TerminalInfo
	if err := s.callRPC(ctx, target, "terminal.get", map[string]any{
		"terminal": addr,
	}, &res); err != nil {
		if !isRPCCompatError(err) {
			return TerminalInfo{}, err
		}
		out, cliErr := s.runRemoteHC(ctx, target, "get", "--json", addr)
		if cliErr != nil {
			return TerminalInfo{}, cliErr
		}
		if err := json.Unmarshal(bytes.TrimSpace(out), &res); err != nil {
			return TerminalInfo{}, fmt.Errorf("decode remote hc get --json: %w", err)
		}
	}
	return res, nil
}

func (s *SSHDirectTransport) ReadTerminal(ctx context.Context, target HostTarget, addr string, lines int) (ReadTerminalResult, error) {
	if lines < 0 {
		lines = 0
	}
	var res ReadTerminalResult
	if err := s.callRPC(ctx, target, "terminal.read", map[string]any{
		"terminal": addr,
		"lines":    lines,
	}, &res); err != nil {
		if !isRPCCompatError(err) {
			return ReadTerminalResult{}, err
		}
		out, cliErr := s.runRemoteHC(ctx, target, "read", "--lines", strconv.Itoa(lines), addr)
		if cliErr != nil {
			return ReadTerminalResult{}, cliErr
		}
		return ReadTerminalResult{Text: string(out), Complete: true, How: "cli"}, nil
	}
	return res, nil
}

func (s *SSHDirectTransport) SendTerminal(ctx context.Context, target HostTarget, req SendTerminalReq) (SendTerminalResult, error) {
	if strings.TrimSpace(req.Terminal) == "" {
		return SendTerminalResult{}, errors.New("SendTerminal requires terminal address")
	}
	params := map[string]any{
		"terminal": req.Terminal,
		"text":     req.Text,
	}
	if req.IfStatus != "" {
		params["if"] = req.IfStatus
	}
	if req.Force {
		params["force"] = true
	}
	var res SendTerminalResult
	if err := s.callRPC(ctx, target, "terminal.send", params, &res); err != nil {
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
		args = append(args, req.Terminal, req.Text)
		out, cliErr := s.runRemoteHC(ctx, target, args...)
		if cliErr != nil {
			return SendTerminalResult{}, cliErr
		}
		if err := json.Unmarshal(bytes.TrimSpace(out), &res); err != nil {
			return SendTerminalResult{}, fmt.Errorf("decode remote hc send --json: %w", err)
		}
	}
	return res, nil
}

func (s *SSHDirectTransport) WaitTerminal(ctx context.Context, target HostTarget, req WaitTerminalReq) (WaitTerminalResult, error) {
	if strings.TrimSpace(req.Terminal) == "" {
		return WaitTerminalResult{}, errors.New("WaitTerminal requires terminal address")
	}
	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	if req.AfterTurn != nil {
		if ti, gErr := s.GetTerminal(ctx, target, req.Terminal); gErr == nil {
			if ti.State == "finished" {
				return WaitTerminalResult{Terminal: req.Terminal, Ended: true, Reason: "exit", Turn: ti.Turn, ExitCode: ti.ExitCode}, nil
			}
			if ti.Status != nil && (ti.Status.State == "blocked" || ti.Status.State == "error" || (ti.Status.State != "working" && ti.Turn > *req.AfterTurn)) {
				return WaitTerminalResult{Terminal: req.Terminal, Ended: true, Reason: "status", Status: ti.Status.State, Turn: ti.Turn}, nil
			}
		}
	}
	var res WaitTerminalResult
	err := s.callRPC(ctx, target, "terminal.wait", map[string]any{
		"terminal": req.Terminal,
		"timeout":  timeoutSec,
	}, &res)
	if err != nil && isRPCCompatError(err) {
		out, cliErr := s.runRemoteHC(ctx, target, "wait", "--json", "--timeout", strconv.Itoa(timeoutSec), req.Terminal)
		if cliErr != nil {
			return WaitTerminalResult{}, cliErr
		}
		if uErr := json.Unmarshal(bytes.TrimSpace(out), &res); uErr != nil {
			return WaitTerminalResult{}, fmt.Errorf("decode remote hc wait --json: %w", uErr)
		}
		err = nil
	}
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return WaitTerminalResult{Terminal: req.Terminal, Ended: false, Reason: "timeout"}, nil
		}
		return WaitTerminalResult{}, err
	}
	if res.Terminal == "" {
		res.Terminal = req.Terminal
	}
	if req.AfterTurn != nil && res.Ended && res.Reason == "status" && res.Status != "blocked" && res.Status != "error" && res.Turn <= *req.AfterTurn {
		deadline := time.Now().Add(time.Duration(timeoutSec) * time.Second)
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return WaitTerminalResult{Terminal: req.Terminal, Ended: false, Reason: "timeout", Status: res.Status, Turn: res.Turn}, nil
			case <-time.After(350 * time.Millisecond):
			}
			ti, gErr := s.GetTerminal(ctx, target, req.Terminal)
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

func (s *SSHDirectTransport) LabelTerminal(ctx context.Context, target HostTarget, addr string, labels map[string]string) error {
	if strings.TrimSpace(addr) == "" {
		return errors.New("LabelTerminal requires terminal address")
	}
	return s.callRPC(ctx, target, "terminal.label", map[string]any{
		"terminal": addr,
		"labels":   labels,
	}, nil)
}

func (s *SSHDirectTransport) InterruptTerminal(ctx context.Context, target HostTarget, addr string) error {
	return s.callRPC(ctx, target, "terminal.interrupt", map[string]any{
		"terminal": addr,
		"timeout":  5,
	}, nil)
}

func (s *SSHDirectTransport) KillTerminal(ctx context.Context, target HostTarget, addr string) error {
	return s.callRPC(ctx, target, "terminal.kill", map[string]any{
		"terminal": addr,
	}, nil)
}

func (s *SSHDirectTransport) Exec(ctx context.Context, target HostTarget, req ExecReq) (ExecResp, error) {
	if len(req.Argv) == 0 {
		return ExecResp{}, errors.New("Exec requires non-empty argv")
	}
	params := map[string]any{"argv": req.Argv}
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
	if err := s.callRPC(ctx, target, "machine.exec", params, &raw); err != nil {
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

func (s *SSHDirectTransport) VerifyMount(ctx context.Context, target HostTarget, mount domain.HostMount, checkRelPaths []string) (MountVerifyResult, error) {
	return verifyMountViaExec(ctx, s, target, mount, checkRelPaths)
}

func (s *SSHDirectTransport) PullFileChunk(ctx context.Context, target HostTarget, absPath string, offset int64, length int64) ([]byte, error) {
	return pullFileChunkViaExec(ctx, s, target, absPath, offset, length)
}

func (s *SSHDirectTransport) PushFileChunk(ctx context.Context, target HostTarget, stagingPath string, offset int64, data []byte) error {
	return pushFileChunkViaExec(ctx, s, target, stagingPath, offset, data)
}

func (s *SSHDirectTransport) FinalizeStagedFile(ctx context.Context, target HostTarget, stagingPath, destPath, expectedSHA256 string) error {
	return finalizeStagedFileViaExec(ctx, s, target, stagingPath, destPath, expectedSHA256)
}

// Shared remote-exec helpers used by SSHDirectTransport (and compatible with HCTargetTransport).

type execRunner interface {
	Exec(ctx context.Context, target HostTarget, req ExecReq) (ExecResp, error)
}

func verifyMountViaExec(ctx context.Context, er execRunner, target HostTarget, mount domain.HostMount, checkRelPaths []string) (MountVerifyResult, error) {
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
	resp, err := er.Exec(ctx, target, ExecReq{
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

func pullFileChunkViaExec(ctx context.Context, er execRunner, target HostTarget, absPath string, offset, length int64) ([]byte, error) {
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
	resp, err := er.Exec(ctx, target, ExecReq{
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

func pushFileChunkViaExec(ctx context.Context, er execRunner, target HostTarget, stagingPath string, offset int64, data []byte) error {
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
	resp, err := er.Exec(ctx, target, ExecReq{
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

func finalizeStagedFileViaExec(ctx context.Context, er execRunner, target HostTarget, stagingPath, destPath, expectedSHA256 string) error {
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
	resp, err := er.Exec(ctx, target, ExecReq{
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
