package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

const (
	maxPanelExcerptChars = 3500
	defaultReadLines     = 80
)

// PanelListResult aggregates live/finished panels across all managed hosts.
type PanelListResult struct {
	Panels     []domain.PanelInfo `json:"panels"`
	PanelCalls []domain.PanelCall `json:"panel_calls"`
	HostErrors map[string]string  `json:"host_errors,omitempty"`
}

// SpawnPanelRequest starts an interactive agent/program terminal on any managed herdr-core host.
type SpawnPanelRequest struct {
	HostID     string            `json:"host_id"`
	Name       string            `json:"name,omitempty"`
	Argv       []string          `json:"argv"`
	Prompt     string            `json:"prompt,omitempty"`
	Cwd        string            `json:"cwd,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Labels     map[string]string `json:"labels,omitempty"`
	HerdrSpace string            `json:"herdr_space,omitempty"` // optional herdr.space=<id> label (prefix stripped automatically)
	HerdrTab   string            `json:"herdr_tab,omitempty"`   // optional herdr.tab=<id> label (prefix stripped automatically)
	NoPanel    bool              `json:"no_panel,omitempty"`    // headless background mode: never attach herdr.space/herdr.tab
	Keep       *bool             `json:"keep,omitempty"`
}

// ExecPanelRequest executes a headless one-shot command on any managed host via coordinator transport.
type ExecPanelRequest struct {
	HostID     string            `json:"host_id"`
	Argv       []string          `json:"argv"`
	Cwd        string            `json:"cwd,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	TimeoutSec int               `json:"timeout_sec,omitempty"`
}

// ExecPanelResult holds the output and exit status of ExecPanel.
type ExecPanelResult struct {
	HostID   string `json:"host_id"`
	HostName string `json:"host_name"`
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
}

// SendPanelRequest delivers text to a panel on any managed herdr-core host.
type SendPanelRequest struct {
	HostID   string `json:"host_id"`
	Terminal string `json:"terminal"`
	Text     string `json:"text"`
	IfStatus string `json:"if,omitempty"` // optional: "idle" or "working"
	Force    bool   `json:"force,omitempty"`
}

// HandoffPanelRequest reads context from a source panel and delivers it to a target panel.
type HandoffPanelRequest struct {
	SourceHostID   string `json:"source_host_id"`
	SourceTerminal string `json:"source_terminal"`
	TargetHostID   string `json:"target_host_id"`
	TargetTerminal string `json:"target_terminal"`
	Note           string `json:"note,omitempty"`
	Lines          int    `json:"lines,omitempty"`
	IfStatus       string `json:"if,omitempty"`
	Force          bool   `json:"force,omitempty"`
}

// CallPanelRequest dispatches a prompt to an existing or newly spawned target panel,
// tracks it in Raft-replicated panel_calls, and optionally auto-replies to source panel on completion.
type CallPanelRequest struct {
	SourceHostID   string   `json:"source_host_id,omitempty"`
	SourceTerminal string   `json:"source_terminal,omitempty"`
	TargetHostID   string   `json:"target_host_id"`
	TargetTerminal string   `json:"target_terminal,omitempty"` // optional if SpawnArgv is given
	SpawnArgv      []string `json:"spawn_argv,omitempty"`      // optional: spawn a new target panel when TargetTerminal is empty
	SpawnName      string   `json:"spawn_name,omitempty"`
	SpawnCwd       string   `json:"spawn_cwd,omitempty"`
	HerdrSpace     string   `json:"herdr_space,omitempty"`
	HerdrTab       string   `json:"herdr_tab,omitempty"`
	NoPanel        bool     `json:"no_panel,omitempty"`   // headless spawn without attaching herdr.space/herdr.tab
	AutoClean      bool     `json:"auto_clean,omitempty"` // auto-terminate temporary spawned terminal after capturing reply
	Prompt         string   `json:"prompt"`
	AutoReply      bool     `json:"auto_reply"`
	ResultFile     string   `json:"result_file,omitempty"`
	IfStatus       string   `json:"if,omitempty"`
	Force          bool     `json:"force,omitempty"`
}

func stripMachinePrefix(id string) string {
	id = strings.TrimSpace(id)
	if idx := strings.LastIndex(id, "/"); idx >= 0 && idx+1 < len(id) {
		return id[idx+1:]
	}
	return id
}

func trimPanelExcerpt(raw string, maxChars int) string {
	if maxChars <= 0 {
		maxChars = maxPanelExcerptChars
	}
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	// Trim leading and trailing blank lines.
	start := 0
	for start < len(lines) && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	end := len(lines)
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	cleaned := strings.Join(lines[start:end], "\n")
	if len(cleaned) <= maxChars {
		return cleaned
	}
	// Keep the tail (most recent agent output).
	return "...(truncated)\n" + cleaned[len(cleaned)-maxChars:]
}

func (c *Coordinator) resolveHost(ctx context.Context, hostID string) (domain.Host, error) {
	hostID = strings.TrimSpace(hostID)
	if strings.EqualFold(hostID, "self") || strings.EqualFold(hostID, "local") {
		hostID = ""
	}
	if hostID != "" {
		origHost, origErr := c.Store.GetHost(ctx, hostID)
		if origErr == nil {
			return origHost, nil
		}
		if hosts, lErr := c.Store.ListHosts(ctx); lErr == nil {
			var nameMatches []domain.Host
			for _, h := range hosts {
				if strings.EqualFold(h.Name, hostID) {
					nameMatches = append(nameMatches, h)
				}
			}
			if len(nameMatches) == 1 {
				return nameMatches[0], nil
			}
			if len(nameMatches) > 1 {
				var onlineMatches []domain.Host
				for _, h := range nameMatches {
					if h.Online {
						onlineMatches = append(onlineMatches, h)
					}
				}
				if len(onlineMatches) == 1 {
					return onlineMatches[0], nil
				}
				return domain.Host{}, fmt.Errorf("ambiguous host name %q; specify core.id", hostID)
			}
			if len(hostID) >= 6 {
				lowerPrefix := strings.ToLower(hostID)
				var prefixMatches []domain.Host
				for _, h := range hosts {
					if strings.HasPrefix(strings.ToLower(h.ID), lowerPrefix) {
						prefixMatches = append(prefixMatches, h)
					}
				}
				if len(prefixMatches) == 1 {
					return prefixMatches[0], nil
				}
				if len(prefixMatches) > 1 {
					var onlineMatches []domain.Host
					for _, h := range prefixMatches {
						if h.Online {
							onlineMatches = append(onlineMatches, h)
						}
					}
					if len(onlineMatches) == 1 {
						return onlineMatches[0], nil
					}
					return domain.Host{}, fmt.Errorf("ambiguous host id prefix %q; specify full core.id", hostID)
				}
			}
		}
		return domain.Host{}, origErr
	}
	if c.LocalCoreID != "" {
		if h, err := c.Store.GetHost(ctx, c.LocalCoreID); err == nil {
			return h, nil
		}
	}
	hosts, err := c.Store.ListHosts(ctx)
	if err != nil {
		return domain.Host{}, err
	}
	for _, h := range hosts {
		if h.Online {
			return h, nil
		}
	}
	return domain.Host{}, errors.New("no online host available; specify host_id")
}

// ListPanels aggregates live (or all) terminals across all online hosts plus active/recent panel calls.
func (c *Coordinator) ListPanels(ctx context.Context, hostIDFilter string, includeFinished bool) (PanelListResult, error) {
	if hostIDFilter != "" {
		if rh, rErr := c.resolveHost(ctx, hostIDFilter); rErr == nil {
			hostIDFilter = rh.ID
		}
	}
	hosts, err := c.Store.ListHosts(ctx)
	if err != nil {
		return PanelListResult{}, err
	}
	localCoreID := c.GetLocalCoreID()
	var targets []domain.Host
	for _, h := range hosts {
		if hostIDFilter != "" && h.ID != hostIDFilter {
			continue
		}
		if !h.Online {
			continue
		}
		// During the brief failover/reconnect grace window for a non-local local_hc host without SSH or active bridge,
		// skip silently rather than surfacing a misleading "local hc transport is disabled" error banner.
		if (h.TransportMode == "local_hc" || h.TransportMode == "") && h.HCMachineName == "" && h.SSHTarget == "" &&
			localCoreID != "" && h.ID != localCoreID && (c.ReverseHub == nil || !c.ReverseHub.HasActiveSession(h.ID)) {
			continue
		}
		if (h.TransportMode == "local_hc" || h.TransportMode == "") && h.HCMachineName == "" && h.SSHTarget == "" && localCoreID == "" &&
			(c.ReverseHub == nil || !c.ReverseHub.HasActiveSession(h.ID)) {
			if hyb, ok := c.Transport.(*transport.HybridTransport); ok && hyb.Local == nil {
				continue
			}
		}
		// Skip disconnected reverse_hc-only hosts silently so ListPanels never stalls waiting on gone laptops.
		if h.TransportMode == "reverse_hc" && h.SSHTarget == "" && (c.ReverseHub == nil || !c.ReverseHub.HasActiveSession(h.ID)) {
			continue
		}
		targets = append(targets, h)
	}

	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		panels  = make([]domain.PanelInfo, 0)
		hostErr = make(map[string]string)
	)

	for _, h := range targets {
		host := h
		wg.Add(1)
		go func() {
			defer wg.Done()
			timeout := 5 * time.Second
			if host.TransportMode == "reverse_hc" || host.Ephemeral {
				timeout = 2200 * time.Millisecond
			}
			hCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			terms, tErr := c.Transport.ListTerminals(hCtx, transport.TargetFromHost(host), nil, includeFinished)
			mu.Lock()
			defer mu.Unlock()
			if tErr != nil {
				hostErr[host.ID] = tErr.Error()
				return
			}
			for _, ti := range terms {
				if ti.Labels["cohere.worker"] == "1" {
					continue
				}
				// Defense-in-depth: exclude remote `<machine>/<id>` mirror terminals reflected from paired hc machines.
				if host.HCMachineName == "" && strings.Contains(ti.Address, "/") {
					continue
				}
				oscState := ""
				oscMsg := ""
				title := ti.Title
				if ti.Status != nil {
					oscState = ti.Status.State
					oscMsg = ti.Status.Msg
					if title == "" && ti.Status.Title != "" {
						title = ti.Status.Title
					}
				}
				fgName := ""
				var fgArgv []string
				if ti.Foreground != nil {
					fgName = ti.Foreground.Name
					if len(ti.Foreground.Argv) > 0 {
						fgArgv = append([]string(nil), ti.Foreground.Argv...)
					}
				}
				displayName := strings.TrimSpace(ti.Labels["cohere.name"])
				if displayName == "" {
					displayName = ti.Name
				}
				panels = append(panels, domain.PanelInfo{
					HostID:         host.ID,
					HostName:       host.Name,
					HCMachineName:  host.HCMachineName,
					Address:        ti.Address,
					Name:           displayName,
					Title:          title,
					State:          ti.State,
					OSCState:       oscState,
					OSCMessage:     oscMsg,
					Turn:           ti.Turn,
					Cwd:            ti.LiveCwd(),
					Argv:           ti.Argv,
					ForegroundName: fgName,
					ForegroundArgv: fgArgv,
					Labels:         ti.Labels,
					Parent:         ti.Parent,
					Online:         host.Online,
				})
			}
		}()
	}
	wg.Wait()

	sort.Slice(panels, func(i, j int) bool {
		if panels[i].HostName != panels[j].HostName {
			return panels[i].HostName < panels[j].HostName
		}
		return panels[i].Address < panels[j].Address
	})

	calls, _ := c.Store.ListPanelCalls(ctx, 100)
	if calls == nil {
		calls = []domain.PanelCall{}
	}
	res := PanelListResult{
		Panels:     panels,
		PanelCalls: calls,
	}
	if len(hostErr) > 0 {
		res.HostErrors = hostErr
	}
	return res, nil
}

func hasAnyFlag(args []string, flags ...string) bool {
	for _, a := range args[1:] {
		for _, f := range flags {
			if a == f || strings.HasPrefix(a, f+"=") {
				return true
			}
		}
	}
	return false
}

// BuildAgentSpawnArgv adapts interactive initial-prompt flags per coding agent CLI.
// Unrecognized/custom CLIs receive the prompt as the final positional argument.
func BuildAgentSpawnArgv(baseArgv []string, prompt string) []string {
	argv := append([]string(nil), baseArgv...)
	trimmed := strings.TrimSpace(prompt)
	if len(argv) == 0 || trimmed == "" {
		return argv
	}
	bin := strings.ToLower(filepath.Base(strings.TrimSpace(argv[0])))
	switch bin {
	case "copilot":
		if !hasAnyFlag(argv, "-i", "--interactive", "-p", "--prompt") {
			return append(argv, "-i", trimmed)
		}
	case "gemini":
		if !hasAnyFlag(argv, "-i", "--prompt-interactive", "-p", "--prompt") {
			return append(argv, "-i", trimmed)
		}
	case "opencode":
		if !hasAnyFlag(argv, "--prompt", "-p", "run") {
			return append(argv, "--prompt", trimmed)
		}
	case "aider":
		if !hasAnyFlag(argv, "--message", "-m") {
			return append(argv, "--message", trimmed)
		}
	default:
		// claude, codex, grok, pi, agy, cursor-agent, amp, and custom CLIs accept positional prompt
		return append(argv, trimmed)
	}
	return argv
}

// SpawnPanel launches an interactive agent panel on any managed herdr-core node.
func (c *Coordinator) SpawnPanel(ctx context.Context, req SpawnPanelRequest) (domain.PanelInfo, error) {
	if len(req.Argv) == 0 {
		return domain.PanelInfo{}, errors.New("argv is required (e.g. [\"claude\"], [\"codex\", \"--no-daemon\"], [\"grok\"], or [\"copilot\"])")
	}
	host, err := c.resolveHost(ctx, req.HostID)
	if err != nil {
		return domain.PanelInfo{}, err
	}
	argv := BuildAgentSpawnArgv(req.Argv, req.Prompt)
	labels := make(map[string]string, len(req.Labels)+3)
	for k, v := range req.Labels {
		labels[k] = v
	}
	labels["cohere.panel"] = "1"
	if req.NoPanel {
		labels["cohere.nopanel"] = "1"
	} else {
		if sp := stripMachinePrefix(req.HerdrSpace); sp != "" {
			labels["herdr.space"] = sp
		}
		if tb := stripMachinePrefix(req.HerdrTab); tb != "" {
			labels["herdr.tab"] = tb
		}
	}
	keep := true
	if req.Keep != nil {
		keep = *req.Keep
	}
	env := make(map[string]string, len(req.Env)+2)
	for k, v := range req.Env {
		env[k] = v
	}
	if _, ok := env["COHERE_HOST_ID"]; !ok {
		env["COHERE_HOST_ID"] = host.ID
	}
	if _, ok := env["COHERE_HOST_NAME"]; !ok {
		env["COHERE_HOST_NAME"] = host.Name
	}

	handle, err := c.Transport.RunTerminal(ctx, transport.TargetFromHost(host), transport.RunTerminalReq{
		Argv:          argv,
		Cwd:           req.Cwd,
		Env:           env,
		Labels:        labels,
		Name:          req.Name,
		Keep:          keep,
		OutliveParent: true,
		NoParent:      true,
	})
	if err != nil {
		return domain.PanelInfo{}, err
	}
	return domain.PanelInfo{
		HostID:        host.ID,
		HostName:      host.Name,
		HCMachineName: host.HCMachineName,
		Address:       handle.Address,
		Name:          req.Name,
		State:         "live",
		Cwd:           req.Cwd,
		Argv:          argv,
		Labels:        handle.Labels,
		Online:        host.Online,
	}, nil
}

// ExecPanel runs a headless one-shot command on any managed host without creating a terminal panel.
func (c *Coordinator) ExecPanel(ctx context.Context, req ExecPanelRequest) (ExecPanelResult, error) {
	if len(req.Argv) == 0 {
		return ExecPanelResult{}, errors.New("argv is required")
	}
	host, err := c.resolveHost(ctx, req.HostID)
	if err != nil {
		return ExecPanelResult{}, err
	}
	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 120
	} else if timeoutSec > 600 {
		timeoutSec = 600
	}
	env := make(map[string]string, len(req.Env)+2)
	for k, v := range req.Env {
		env[k] = v
	}
	if _, ok := env["COHERE_HOST_ID"]; !ok {
		env["COHERE_HOST_ID"] = host.ID
	}
	if _, ok := env["COHERE_HOST_NAME"]; !ok {
		env["COHERE_HOST_NAME"] = host.Name
	}
	resp, err := c.Transport.Exec(ctx, transport.TargetFromHost(host), transport.ExecReq{
		Argv:       req.Argv,
		Cwd:        req.Cwd,
		Env:        env,
		TimeoutSec: float64(timeoutSec),
	})
	if err != nil {
		return ExecPanelResult{}, err
	}
	exitCode := 0
	if resp.Code != nil {
		exitCode = *resp.Code
	}
	return ExecPanelResult{
		HostID:   host.ID,
		HostName: host.Name,
		ExitCode: exitCode,
		Stdout:   string(resp.Stdout),
		Stderr:   string(resp.Stderr),
	}, nil
}

// RenamePanel updates the display name of a live (unfinished) panel via herdr-core terminal.label ("cohere.name").
func (c *Coordinator) RenamePanel(ctx context.Context, hostID, terminal, name string) (map[string]any, error) {
	terminal = strings.TrimSpace(terminal)
	if terminal == "" {
		return nil, errors.New("terminal is required")
	}
	host, err := c.resolveHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	target := transport.TargetFromHost(host)
	ti, err := c.Transport.GetTerminal(ctx, target, terminal)
	if err != nil {
		return nil, err
	}
	if ti.State == "finished" {
		return nil, fmt.Errorf("panel %s is already finished and cannot be renamed", terminal)
	}
	trimmed := strings.TrimSpace(name)
	if err := c.Transport.LabelTerminal(ctx, target, terminal, map[string]string{
		"cohere.name": trimmed,
	}); err != nil {
		return nil, err
	}
	effectiveName := trimmed
	if effectiveName == "" {
		effectiveName = ti.Name
	}
	return map[string]any{
		"host_id":   host.ID,
		"host_name": host.Name,
		"terminal":  ti.Address,
		"name":      effectiveName,
	}, nil
}

// ReadPanel returns the screen and scrollback history of a panel on any managed host.
func (c *Coordinator) ReadPanel(ctx context.Context, hostID, terminal string, lines int) (map[string]any, error) {
	if strings.TrimSpace(terminal) == "" {
		return nil, errors.New("terminal is required")
	}
	if lines <= 0 {
		lines = defaultReadLines
	}
	host, err := c.resolveHost(ctx, hostID)
	if err != nil {
		return nil, err
	}
	target := transport.TargetFromHost(host)
	readRes, err := c.Transport.ReadTerminal(ctx, target, terminal, lines)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"host_id":   host.ID,
		"host_name": host.Name,
		"terminal":  terminal,
		"text":      readRes.Text,
		"complete":  readRes.Complete,
		"how":       readRes.How,
		"why":       readRes.Why,
	}
	if ti, gErr := c.Transport.GetTerminal(ctx, target, terminal); gErr == nil {
		out["state"] = ti.State
		out["turn"] = ti.Turn
		out["cwd"] = ti.LiveCwd()
		if ti.Status != nil {
			out["osc_state"] = ti.Status.State
			out["osc_message"] = ti.Status.Msg
		}
	}
	return out, nil
}

// SendPanel delivers a message to any managed panel across local or remote herdr-core hosts.
func (c *Coordinator) SendPanel(ctx context.Context, req SendPanelRequest) (map[string]any, error) {
	if strings.TrimSpace(req.Terminal) == "" || strings.TrimSpace(req.Text) == "" {
		return nil, errors.New("terminal and text are required")
	}
	host, err := c.resolveHost(ctx, req.HostID)
	if err != nil {
		return nil, err
	}
	res, err := c.Transport.SendTerminal(ctx, transport.TargetFromHost(host), transport.SendTerminalReq{
		Terminal: req.Terminal,
		Text:     req.Text,
		IfStatus: req.IfStatus,
		Force:    req.Force,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"host_id":   host.ID,
		"host_name": host.Name,
		"terminal":  req.Terminal,
		"started":   res.Started,
		"status":    res.Status,
		"turn":      res.Turn,
	}, nil
}

// HandoffPanel extracts recent output from a source panel and injects it into a target panel.
func (c *Coordinator) HandoffPanel(ctx context.Context, req HandoffPanelRequest) (map[string]any, error) {
	if strings.TrimSpace(req.SourceTerminal) == "" || strings.TrimSpace(req.TargetTerminal) == "" {
		return nil, errors.New("source_terminal and target_terminal are required")
	}
	srcHost, err := c.resolveHost(ctx, req.SourceHostID)
	if err != nil {
		return nil, fmt.Errorf("source host: %w", err)
	}
	dstHost, err := c.resolveHost(ctx, req.TargetHostID)
	if err != nil {
		return nil, fmt.Errorf("target host: %w", err)
	}
	lines := req.Lines
	if lines <= 0 {
		lines = 60
	}
	readRes, err := c.Transport.ReadTerminal(ctx, transport.TargetFromHost(srcHost), req.SourceTerminal, lines)
	if err != nil {
		return nil, fmt.Errorf("read source panel %s/%s: %w", srcHost.Name, req.SourceTerminal, err)
	}
	excerpt := trimPanelExcerpt(readRes.Text, maxPanelExcerptChars)

	var sb strings.Builder
	fmt.Fprintf(&sb, "[cohere-handoff from=%s/%s]", srcHost.Name, req.SourceTerminal)
	if note := strings.TrimSpace(req.Note); note != "" {
		sb.WriteString("\n")
		sb.WriteString(note)
	}
	if excerpt != "" {
		sb.WriteString("\n\n--- Context excerpt ---\n")
		sb.WriteString(excerpt)
	}

	sendRes, err := c.Transport.SendTerminal(ctx, transport.TargetFromHost(dstHost), transport.SendTerminalReq{
		Terminal: req.TargetTerminal,
		Text:     sb.String(),
		IfStatus: req.IfStatus,
		Force:    req.Force,
	})
	if err != nil {
		return nil, fmt.Errorf("send to target panel %s/%s: %w", dstHost.Name, req.TargetTerminal, err)
	}
	return map[string]any{
		"source_host_id":  srcHost.ID,
		"source_terminal": req.SourceTerminal,
		"target_host_id":  dstHost.ID,
		"target_terminal": req.TargetTerminal,
		"excerpt_chars":   len(excerpt),
		"turn":            sendRes.Turn,
	}, nil
}

// CallPanel dispatches a sub-task from an optional source panel to an existing or newly spawned target panel,
// persisting the call in Raft so the Leader monitors completion and auto-replies even if herdr-app closes.
func (c *Coordinator) CallPanel(ctx context.Context, commandID, actor string, req CallPanelRequest) (domain.PanelCall, error) {
	if strings.TrimSpace(req.Prompt) == "" {
		return domain.PanelCall{}, errors.New("prompt is required")
	}
	dstHost, err := c.resolveHost(ctx, req.TargetHostID)
	if err != nil {
		return domain.PanelCall{}, fmt.Errorf("target host: %w", err)
	}
	srcHostID := req.SourceHostID
	srcLabel := actor
	if req.SourceTerminal != "" {
		if sh, sErr := c.resolveHost(ctx, req.SourceHostID); sErr == nil {
			srcHostID = sh.ID
			srcLabel = fmt.Sprintf("%s/%s", sh.Name, req.SourceTerminal)
		}
	}

	targetTerminal := strings.TrimSpace(req.TargetTerminal)
	if req.AutoClean && targetTerminal != "" {
		return domain.PanelCall{}, errors.New("auto_clean is only allowed when spawning a new panel with spawn_argv")
	}
	var sentTurn uint64

	if targetTerminal == "" {
		if len(req.SpawnArgv) == 0 {
			return domain.PanelCall{}, errors.New("either target_terminal or spawn_argv is required")
		}
		spawnLabels := map[string]string{
			"cohere.call_source": srcLabel,
			"cohere.created_by":  actor,
		}
		if req.NoPanel {
			spawnLabels["cohere.nopanel"] = "1"
		}
		if req.AutoClean {
			spawnLabels["cohere.auto_clean"] = "1"
		}
		spawned, sErr := c.SpawnPanel(ctx, SpawnPanelRequest{
			HostID:     dstHost.ID,
			Name:       req.SpawnName,
			Argv:       req.SpawnArgv,
			Prompt:     req.Prompt,
			Cwd:        req.SpawnCwd,
			HerdrSpace: req.HerdrSpace,
			HerdrTab:   req.HerdrTab,
			NoPanel:    req.NoPanel,
			Labels:     spawnLabels,
		})
		if sErr != nil {
			return domain.PanelCall{}, sErr
		}
		targetTerminal = spawned.Address
		sentTurn = 0
	} else {
		msg := req.Prompt
		if srcLabel != "" {
			msg = fmt.Sprintf("[cohere-request from=%s]\n%s", srcLabel, req.Prompt)
		}
		sendRes, sErr := c.Transport.SendTerminal(ctx, transport.TargetFromHost(dstHost), transport.SendTerminalReq{
			Terminal: targetTerminal,
			Text:     msg,
			IfStatus: req.IfStatus,
			Force:    req.Force,
		})
		if sErr != nil {
			return domain.PanelCall{}, sErr
		}
		sentTurn = sendRes.Turn
	}

	pc := domain.PanelCall{
		SourceHostID:   srcHostID,
		SourceTerminal: req.SourceTerminal,
		TargetHostID:   dstHost.ID,
		TargetTerminal: targetTerminal,
		Prompt:         req.Prompt,
		AutoReply:      req.AutoReply,
		ResultFile:     strings.TrimSpace(req.ResultFile),
		SentTurn:       sentTurn,
		Status:         domain.PanelCallWaiting,
		CreatedBy:      actor,
	}
	ar := c.ApplyCmd(ctx, "panel_call.create", commandID, actor, pc)
	if ar.Err != nil {
		return domain.PanelCall{}, ar.Err
	}
	var created domain.PanelCall
	_ = json.Unmarshal(ar.Result, &created)
	c.Wake()
	return created, nil
}

// CancelPanelCall cancels an active PanelCall and optionally terminates the target terminal.
func (c *Coordinator) CancelPanelCall(ctx context.Context, commandID, actor, callID string, killTarget bool) (domain.PanelCall, error) {
	pc, err := c.Store.GetPanelCall(ctx, callID)
	if err != nil {
		return domain.PanelCall{}, err
	}
	if killTarget && pc.TargetHostID != "" && pc.TargetTerminal != "" {
		if host, hErr := c.Store.GetHost(ctx, pc.TargetHostID); hErr == nil {
			target := transport.TargetFromHost(host)
			_ = c.Transport.InterruptTerminal(ctx, target, pc.TargetTerminal)
			_ = c.Transport.KillTerminal(ctx, target, pc.TargetTerminal)
		}
	}
	ar := c.ApplyCmd(ctx, "panel_call.update", commandID, actor, map[string]any{
		"call_id": callID,
		"status":  domain.PanelCallCanceled,
	})
	if ar.Err != nil {
		return domain.PanelCall{}, ar.Err
	}
	var updated domain.PanelCall
	_ = json.Unmarshal(ar.Result, &updated)
	return updated, nil
}

// ReconcilePanelCalls checks all waiting/blocked panel calls on the active Leader,
// tracks OSC 7501 blocked/error states for Inbox alerts, and auto-delivers replies to source panels.
func (c *Coordinator) ReconcilePanelCalls(ctx context.Context) error {
	if !c.Applier.IsLeader() || c.Applier.IsWitness() {
		return nil
	}
	activeCalls, err := c.Store.ListPanelCalls(ctx, 100, domain.PanelCallWaiting, domain.PanelCallBlocked, domain.PanelCallPendingReply)
	if err != nil || len(activeCalls) == 0 {
		return err
	}

	for _, pc := range activeCalls {
		// Retry deferred auto-reply delivery once the sleeping/offline source host reconnects.
		if pc.Status == domain.PanelCallPendingReply {
			c.retryPendingPanelReply(ctx, pc)
			continue
		}
		targetHost, hErr := c.Store.GetHost(ctx, pc.TargetHostID)
		if hErr != nil {
			_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
				"call_id":       pc.ID,
				"status":        domain.PanelCallFailed,
				"error_message": fmt.Sprintf("target host %s not found", pc.TargetHostID),
			})
			continue
		}
		target := transport.TargetFromHost(targetHost)
		ti, gErr := c.Transport.GetTerminal(ctx, target, pc.TargetTerminal)
		if gErr != nil {
			// If host is merely temporarily unreachable, keep waiting; if terminal disappeared on online host, fail.
			if strings.Contains(gErr.Error(), "not found") {
				_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
					"call_id":       pc.ID,
					"status":        domain.PanelCallFailed,
					"error_message": gErr.Error(),
				})
			}
			continue
		}

		// Case 1: Target terminal exited.
		if ti.State == "finished" {
			if ti.ExitCode != nil && *ti.ExitCode != 0 {
				_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
					"call_id":       pc.ID,
					"status":        domain.PanelCallFailed,
					"error_message": fmt.Sprintf("target terminal exited with code %d", *ti.ExitCode),
				})
				continue
			}
			c.completePanelCall(ctx, pc, targetHost, target, &ti)
			continue
		}

		if ti.Status == nil {
			continue
		}

		// Case 2: Target needs human intervention (blocked / error) -> surface in Mod Inbox.
		switch ti.Status.State {
		case "blocked", "error":
			msg := ti.Status.Msg
			if msg == "" {
				msg = fmt.Sprintf("target panel reported %s", ti.Status.State)
			}
			if pc.Status != domain.PanelCallBlocked || pc.BlockedMessage != msg {
				_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
					"call_id":         pc.ID,
					"status":          domain.PanelCallBlocked,
					"blocked_message": msg,
				})
			}
		case "working":
			if pc.Status == domain.PanelCallBlocked {
				_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
					"call_id": pc.ID,
					"status":  domain.PanelCallWaiting,
				})
			}
		case "done":
			if ti.Turn > pc.SentTurn || pc.SentTurn == 0 {
				c.completePanelCall(ctx, pc, targetHost, target, &ti)
			}
		case "idle":
			if ti.Turn > pc.SentTurn {
				c.completePanelCall(ctx, pc, targetHost, target, &ti)
			}
		}
	}
	return nil
}

func (c *Coordinator) completePanelCall(ctx context.Context, pc domain.PanelCall, targetHost domain.Host, target transport.HostTarget, ti *transport.TerminalInfo) {
	replyText := c.capturePanelCallOutput(ctx, pc, target)
	if ti != nil && ti.Labels["cohere.auto_clean"] == "1" && ti.Labels["cohere.panel"] == "1" && ti.State != "finished" {
		_ = c.Transport.InterruptTerminal(ctx, target, pc.TargetTerminal)
		_ = c.Transport.KillTerminal(ctx, target, pc.TargetTerminal)
	}
	errNote := ""

	if pc.AutoReply && pc.SourceHostID != "" && pc.SourceTerminal != "" {
		srcHost, err := c.Store.GetHost(ctx, pc.SourceHostID)
		if err != nil {
			errNote = fmt.Sprintf("source host %s unavailable; reply stored", pc.SourceHostID)
		} else if !srcHost.Online {
			// Source laptop/workstation is asleep or offline: queue reply safely in Raft until reconnect.
			_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
				"call_id":       pc.ID,
				"status":        domain.PanelCallPendingReply,
				"reply_text":    replyText,
				"error_message": fmt.Sprintf("source host %s offline; queued for auto-reply on reconnect", srcHost.Name),
			})
			return
		} else {
			srcTarget := transport.TargetFromHost(srcHost)
			formatted := fmt.Sprintf("[cohere-call id=%s from=%s/%s]\n%s", pc.ID, targetHost.Name, pc.TargetTerminal, replyText)
			if _, sendErr := c.Transport.SendTerminal(ctx, srcTarget, transport.SendTerminalReq{
				Terminal: pc.SourceTerminal,
				Text:     formatted,
			}); sendErr != nil {
				// If source terminal is temporarily blocked, retry on next reconcile cycle.
				if strings.Contains(sendErr.Error(), "blocked") {
					return
				}
				if !strings.Contains(sendErr.Error(), "not found") {
					// Transient disconnect (e.g. lid closed mid-flight): hold safely as pending_reply.
					_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
						"call_id":       pc.ID,
						"status":        domain.PanelCallPendingReply,
						"reply_text":    replyText,
						"error_message": fmt.Sprintf("source host temporarily unreachable (%v); queued for auto-reply", sendErr),
					})
					return
				}
				errNote = fmt.Sprintf("auto-reply delivery failed: %v", sendErr)
			}
		}
	}

	_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
		"call_id":       pc.ID,
		"status":        domain.PanelCallReplied,
		"reply_text":    replyText,
		"error_message": errNote,
	})
}

func (c *Coordinator) retryPendingPanelReply(ctx context.Context, pc domain.PanelCall) {
	if !pc.AutoReply || pc.SourceHostID == "" || pc.SourceTerminal == "" {
		_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
			"call_id":    pc.ID,
			"status":     domain.PanelCallReplied,
			"reply_text": pc.ReplyText,
		})
		return
	}
	srcHost, err := c.Store.GetHost(ctx, pc.SourceHostID)
	if err != nil || !srcHost.Online {
		return
	}
	targetName := pc.TargetHostID
	if th, tErr := c.Store.GetHost(ctx, pc.TargetHostID); tErr == nil && th.Name != "" {
		targetName = th.Name
	}
	formatted := fmt.Sprintf("[cohere-call id=%s from=%s/%s]\n%s", pc.ID, targetName, pc.TargetTerminal, pc.ReplyText)
	if _, sendErr := c.Transport.SendTerminal(ctx, transport.TargetFromHost(srcHost), transport.SendTerminalReq{
		Terminal: pc.SourceTerminal,
		Text:     formatted,
	}); sendErr != nil {
		if strings.Contains(sendErr.Error(), "not found") {
			_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
				"call_id":       pc.ID,
				"status":        domain.PanelCallReplied,
				"reply_text":    pc.ReplyText,
				"error_message": "source terminal closed before reconnect; reply preserved in call log",
			})
		}
		return
	}
	_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
		"call_id":       pc.ID,
		"status":        domain.PanelCallReplied,
		"reply_text":    pc.ReplyText,
		"error_message": "",
	})
}

func (c *Coordinator) capturePanelCallOutput(ctx context.Context, pc domain.PanelCall, target transport.HostTarget) string {
	if pc.ResultFile != "" {
		resp, err := c.Transport.Exec(ctx, target, transport.ExecReq{
			Argv:       []string{"cat", pc.ResultFile},
			TimeoutSec: 15,
		})
		if err == nil && resp.Code != nil && *resp.Code == 0 && len(resp.Stdout) > 0 {
			return trimPanelExcerpt(string(resp.Stdout), maxPanelExcerptChars)
		}
	}
	readRes, err := c.Transport.ReadTerminal(ctx, target, pc.TargetTerminal, defaultReadLines)
	if err != nil {
		return fmt.Sprintf("(completed; unable to read output: %v)", err)
	}
	trimmed := trimPanelExcerpt(readRes.Text, maxPanelExcerptChars)
	if trimmed == "" {
		return "(completed with empty screen output)"
	}
	return trimmed
}
