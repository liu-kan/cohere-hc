package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

const (
	maxPanelExcerptChars = 3500
	defaultReadLines     = 80
	callExtractReadLines = 200
)

var (
	ansiCSIRegexp  = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	ansiOSCRegexp  = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	dividerLineReg = regexp.MustCompile(`^[\s]*[─━═\-]{16,}[\s]*$`)
	piTookLineReg  = regexp.MustCompile(`^Took \d+(?:\.\d+)?\s*(?:ms|s|m|h)$`)
	codexRanReg    = regexp.MustCompile(`^[›>•\-]?\s*Ran \d+ commands?(?:\s*\(.*\))?$`)
	claudeToolReg  = regexp.MustCompile(`^\s*⎿\s+`)
)

// ExtractPanelCallConclusion strips leading shell/tool execution logs from a captured
// agent reply (Pi `Took 1.4s`, Codex `Ran N commands`, Claude `⎿` tool outputs) while
// preserving the complete final prose and summary tables. Falls back to the full reply
// when no tool boundary exists or when nothing meaningful follows the last tool block.
func ExtractPanelCallConclusion(replyText string) string {
	norm := strings.ReplaceAll(replyText, "\r\n", "\n")
	norm = strings.ReplaceAll(norm, "\r", "\n")
	full := strings.TrimSpace(norm)
	if full == "" {
		return ""
	}
	lines := strings.Split(norm, "\n")
	lastBoundary := -1
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if piTookLineReg.MatchString(trimmed) || codexRanReg.MatchString(trimmed) {
			lastBoundary = i
			continue
		}
		if claudeToolReg.MatchString(line) {
			hasProseAfter := false
			for j := i + 1; j < len(lines); j++ {
				next := strings.TrimSpace(lines[j])
				if next == "" {
					continue
				}
				if !claudeToolReg.MatchString(lines[j]) && !strings.HasPrefix(next, "$ ") {
					hasProseAfter = true
					break
				}
			}
			if hasProseAfter {
				lastBoundary = i
			}
		}
	}
	if lastBoundary >= 0 && lastBoundary+1 < len(lines) {
		tail := strings.TrimSpace(strings.Join(lines[lastBoundary+1:], "\n"))
		if tail != "" {
			return tail
		}
	}
	return full
}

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

// ReplyPanelCallRequest allows a sub-agent to report a clean result or blocker via the HTTP side-channel.
type ReplyPanelCallRequest struct {
	CallID     string `json:"call_id"`
	Text       string `json:"text,omitempty"`
	ResultFile string `json:"result_file,omitempty"`
	Blocked    string `json:"blocked,omitempty"`
}

// PanelCallTargetLive describes the real-time status of a call's target terminal.
type PanelCallTargetLive struct {
	HostID     string `json:"host_id"`
	HostName   string `json:"host_name"`
	Terminal   string `json:"terminal"`
	State      string `json:"state,omitempty"`
	OSCState   string `json:"osc_state,omitempty"`
	OSCMessage string `json:"osc_message,omitempty"`
	Turn       uint64 `json:"turn,omitempty"`
	RecentTail string `json:"recent_tail,omitempty"`
	Error      string `json:"error,omitempty"`
}

// PanelCallStatusView is the agent-friendly decision envelope returned by `panel status` and `panel wait`.
type PanelCallStatusView struct {
	Call              domain.PanelCall     `json:"call"`
	TargetLive        *PanelCallTargetLive `json:"target_live,omitempty"`
	ElapsedSec        int64                `json:"elapsed_sec"`
	Ended             bool                 `json:"ended"`
	ShouldWait        bool                 `json:"should_wait"`
	RecommendedAction string               `json:"recommended_action"` // wait | consume_result | escalate_blocked | handle_error
}

// WaitPanelCallsRequest waits across one or more calls (or all active children of a source panel).
type WaitPanelCallsRequest struct {
	CallIDs        []string `json:"call_ids,omitempty"`
	SourceHostID   string   `json:"source_host_id,omitempty"`
	SourceTerminal string   `json:"source_terminal,omitempty"`
	ChildrenMode   string   `json:"children_mode,omitempty"` // "" | "any" | "all"
	Mode           string   `json:"mode,omitempty"`          // "any" | "all"
	TimeoutSec     int      `json:"timeout_sec,omitempty"`
}

// WaitPanelCallsResponse mirrors bounded check-in wait semantics (timeout is healthy: ended=false, check_in=true).
type WaitPanelCallsResponse struct {
	Ended             bool                  `json:"ended"`
	CheckIn           bool                  `json:"check_in"`
	Reason            string                `json:"reason"` // completed | blocked | failed | canceled | timeout | no_calls
	ShouldWait        bool                  `json:"should_wait"`
	RecommendedAction string                `json:"recommended_action"` // wait | consume_result | escalate_blocked | handle_error
	Calls             []PanelCallStatusView `json:"calls"`
}

func stripMachinePrefix(id string) string {
	id = strings.TrimSpace(id)
	if idx := strings.LastIndex(id, "/"); idx >= 0 && idx+1 < len(id) {
		return id[idx+1:]
	}
	return id
}

func sanitizeTerminalText(raw string) string {
	clean := strings.ToValidUTF8(raw, "")
	clean = ansiOSCRegexp.ReplaceAllString(clean, "")
	clean = ansiCSIRegexp.ReplaceAllString(clean, "")
	clean = strings.ReplaceAll(clean, "\r\n", "\n")
	clean = strings.ReplaceAll(clean, "\r", "\n")
	return clean
}

func trimPanelExcerpt(raw string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = maxPanelExcerptChars
	}
	lines := strings.Split(sanitizeTerminalText(raw), "\n")
	start := 0
	for start < len(lines) && strings.TrimSpace(lines[start]) == "" {
		start++
	}
	end := len(lines)
	for end > start && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	cleaned := strings.Join(lines[start:end], "\n")
	runes := []rune(cleaned)
	if len(runes) <= maxRunes {
		return cleaned
	}
	// Slice strictly on rune boundaries to prevent split UTF-8 replacement characters.
	tail := string(runes[len(runes)-maxRunes:])
	if !utf8.ValidString(tail) {
		tail = strings.ToValidUTF8(tail, "")
	}
	return "...(truncated)\n" + tail
}

func isBareTUIPromptLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	return trimmed == "›" || trimmed == "❯" || trimmed == ">" || trimmed == "$ " || trimmed == "$"
}

func stripTrailingTUIChrome(lines []string) []string {
	end := len(lines)
	for end > 0 && (strings.TrimSpace(lines[end-1]) == "" || isBareTUIPromptLine(lines[end-1])) {
		end--
	}
	if end == 0 {
		return nil
	}
	// Strip trailing TUI status/footer blocks delimited by horizontal dividers within the last 12 lines.
	scanFloor := end - 12
	if scanFloor < 0 {
		scanFloor = 0
	}
	dividerIdx := -1
	for i := end - 1; i >= scanFloor; i-- {
		if dividerLineReg.MatchString(lines[i]) {
			dividerIdx = i
		} else if dividerIdx != -1 && strings.TrimSpace(lines[i]) != "" {
			// Check if there is another divider right above (an empty input box between two dividers).
			if i > scanFloor && dividerLineReg.MatchString(lines[i-1]) {
				continue
			}
			break
		}
	}
	if dividerIdx >= 0 {
		// Ensure it really looks like a footer block (short lines / empty input box / status path).
		footerLines := end - dividerIdx
		if footerLines <= 12 {
			end = dividerIdx
		}
	}
	for end > 0 && (strings.TrimSpace(lines[end-1]) == "" || isBareTUIPromptLine(lines[end-1])) {
		end--
	}
	return lines[:end]
}

// ExtractPanelCallAnswer extracts the clean incremental answer produced after a `[cohere-request ...]`
// anchor (or inside `<cohere-result>...</cohere-result>` tags), stripping prior history, echoed prompt
// lines, ANSI codes, trailing TUI dividers/status bars, and invalid UTF-8 sequences.
func ExtractPanelCallAnswer(rawScreen, callID, prompt string, maxRunes int) string {
	if maxRunes <= 0 {
		maxRunes = maxPanelExcerptChars
	}
	clean := sanitizeTerminalText(rawScreen)
	lines := strings.Split(clean, "\n")

	// Locate the most recent request anchor.
	anchorIdx := -1
	if strings.TrimSpace(callID) != "" {
		needle := "[cohere-request id=" + strings.TrimSpace(callID)
		for i := len(lines) - 1; i >= 0; i-- {
			if strings.Contains(lines[i], needle) {
				anchorIdx = i
				break
			}
		}
	}
	if anchorIdx < 0 {
		for i := len(lines) - 1; i >= 0; i-- {
			if strings.Contains(lines[i], "[cohere-request ") {
				anchorIdx = i
				break
			}
		}
	}

	candidates := lines
	if anchorIdx >= 0 && anchorIdx+1 < len(lines) {
		candidates = lines[anchorIdx+1:]
		// Skip leading blank lines and echoed prompt lines.
		promptLines := strings.Split(sanitizeTerminalText(prompt), "\n")
		pSet := make(map[string]bool, len(promptLines))
		for _, pl := range promptLines {
			if t := strings.TrimSpace(pl); t != "" {
				pSet[t] = true
			}
		}
		start := 0
		for start < len(candidates) {
			trimmed := strings.TrimSpace(candidates[start])
			if trimmed == "" || pSet[trimmed] || strings.HasPrefix(trimmed, "[cohere-hc] Write your final concise result") {
				start++
				continue
			}
			break
		}
		candidates = candidates[start:]
	}

	joined := strings.Join(candidates, "\n")
	if sIdx := strings.LastIndex(joined, "<cohere-result>"); sIdx >= 0 {
		inner := joined[sIdx+len("<cohere-result>"):]
		if eIdx := strings.Index(inner, "</cohere-result>"); eIdx >= 0 {
			return trimPanelExcerpt(inner[:eIdx], maxRunes)
		}
	}

	candidates = stripTrailingTUIChrome(candidates)
	return trimPanelExcerpt(strings.Join(candidates, "\n"), maxRunes)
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
// persisting the call in Raft so the Leader tracks progress, supports pull-based `panel wait` / `panel status`,
// and delivers optional idle-gated FIFO `<cohere-reply>` envelopes even if herdr-app closes.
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

	callID := store.NewID("pcall")
	resultFile := strings.TrimSpace(req.ResultFile)
	isAutoResultFile := strings.EqualFold(resultFile, "auto")
	if isAutoResultFile {
		resultFile = fmt.Sprintf("/tmp/cohere-hc-result-%s.md", callID)
	}
	effectivePrompt := req.Prompt
	if isAutoResultFile {
		effectivePrompt = fmt.Sprintf("%s\n\n[cohere-hc] Write your final concise result to %s (or run: cohere-hc panel reply %s --file %s) before finishing.",
			req.Prompt, resultFile, callID, resultFile)
	}

	var sentTurn uint64
	if targetTerminal == "" {
		if len(req.SpawnArgv) == 0 {
			return domain.PanelCall{}, errors.New("either target_terminal or spawn_argv is required")
		}
		spawnLabels := map[string]string{
			"cohere.call_source": srcLabel,
			"cohere.call_id":     callID,
			"cohere.created_by":  actor,
		}
		if srcLabel != "" {
			spawnLabels["cohere.parent"] = srcLabel
		}
		if req.NoPanel {
			spawnLabels["cohere.nopanel"] = "1"
		}
		if req.AutoClean {
			spawnLabels["cohere.auto_clean"] = "1"
		}
		spawnEnv := map[string]string{
			"COHERE_CALL_ID": callID,
		}
		spawned, sErr := c.SpawnPanel(ctx, SpawnPanelRequest{
			HostID:     dstHost.ID,
			Name:       req.SpawnName,
			Argv:       req.SpawnArgv,
			Prompt:     effectivePrompt,
			Cwd:        req.SpawnCwd,
			Env:        spawnEnv,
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
		msg := fmt.Sprintf("[cohere-request id=%s]\n%s", callID, effectivePrompt)
		if srcLabel != "" {
			msg = fmt.Sprintf("[cohere-request id=%s from=%s]\n%s", callID, srcLabel, effectivePrompt)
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
		ID:             callID,
		SourceHostID:   srcHostID,
		SourceTerminal: req.SourceTerminal,
		TargetHostID:   dstHost.ID,
		TargetTerminal: targetTerminal,
		Prompt:         req.Prompt,
		AutoReply:      req.AutoReply,
		ResultFile:     resultFile,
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
	c.notifyCallUpdated()
	c.Wake()
	return created, nil
}

// ReplyPanelCall records an explicit sub-agent report (text, result file, or blocked reason) via the HTTP
// side-channel, bypassing terminal screen scraping and immediately waking any waiting parent caller.
func (c *Coordinator) ReplyPanelCall(ctx context.Context, commandID, actor string, req ReplyPanelCallRequest) (domain.PanelCall, error) {
	callID := strings.TrimSpace(req.CallID)
	if callID == "" {
		return domain.PanelCall{}, errors.New("call_id is required")
	}
	pc, err := c.Store.GetPanelCall(ctx, callID)
	if err != nil {
		return domain.PanelCall{}, err
	}
	if blocked := strings.TrimSpace(req.Blocked); blocked != "" {
		ar := c.ApplyCmd(ctx, "panel_call.update", commandID, actor, map[string]any{
			"call_id":         pc.ID,
			"status":          domain.PanelCallBlocked,
			"blocked_message": blocked,
		})
		if ar.Err != nil {
			return domain.PanelCall{}, ar.Err
		}
		var updated domain.PanelCall
		_ = json.Unmarshal(ar.Result, &updated)
		c.notifyCallUpdated()
		c.Wake()
		return updated, nil
	}

	replyText := strings.TrimSpace(req.Text)
	targetHost, hErr := c.Store.GetHost(ctx, pc.TargetHostID)
	var target transport.HostTarget
	var tiPtr *transport.TerminalInfo
	if hErr == nil {
		target = transport.TargetFromHost(targetHost)
		if ti, gErr := c.Transport.GetTerminal(ctx, target, pc.TargetTerminal); gErr == nil {
			tiPtr = &ti
		}
	}
	if replyText == "" {
		resFile := strings.TrimSpace(req.ResultFile)
		if resFile == "" {
			resFile = pc.ResultFile
		}
		if resFile != "" && hErr == nil {
			resp, eErr := c.Transport.Exec(ctx, target, transport.ExecReq{
				Argv:       []string{"cat", resFile},
				TimeoutSec: 15,
			})
			if eErr == nil && resp.Code != nil && *resp.Code == 0 && len(resp.Stdout) > 0 {
				replyText = trimPanelExcerpt(string(resp.Stdout), maxPanelExcerptChars)
			}
		}
	}
	if replyText == "" {
		if hErr != nil {
			return domain.PanelCall{}, errors.New("text or readable result_file is required")
		}
		replyText = c.capturePanelCallOutput(ctx, pc, target)
	} else {
		replyText = trimPanelExcerpt(replyText, maxPanelExcerptChars)
	}

	updated := c.completePanelCallWithText(ctx, commandID, actor, pc, targetHost, target, tiPtr, replyText, false)
	c.notifyCallUpdated()
	c.Wake()
	return updated, nil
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
	c.notifyCallUpdated()
	return updated, nil
}

// DeletePanelCall deletes a PanelCall record from Raft/SQLite, optionally killing the target terminal,
// and cleans up any auto-managed result file.
func (c *Coordinator) DeletePanelCall(ctx context.Context, commandID, actor, callID string, killTarget bool) (domain.PanelCall, error) {
	callID = strings.TrimSpace(callID)
	pc, err := c.Store.GetPanelCall(ctx, callID)
	if err != nil {
		return domain.PanelCall{}, err
	}
	if pc.TargetHostID != "" {
		if host, hErr := c.Store.GetHost(ctx, pc.TargetHostID); hErr == nil {
			target := transport.TargetFromHost(host)
			if killTarget && pc.TargetTerminal != "" {
				_ = c.Transport.InterruptTerminal(ctx, target, pc.TargetTerminal)
				_ = c.Transport.KillTerminal(ctx, target, pc.TargetTerminal)
			}
			c.cleanupAutoResultFile(ctx, pc, target)
		}
	}
	ar := c.ApplyCmd(ctx, "panel_call.delete", commandID, actor, map[string]any{
		"call_id": callID,
	})
	if ar.Err != nil {
		return domain.PanelCall{}, ar.Err
	}
	var deleted domain.PanelCall
	_ = json.Unmarshal(ar.Result, &deleted)
	c.notifyCallUpdated()
	return deleted, nil
}

func formatAutoReplyEnvelope(pc domain.PanelCall, targetHostName, replyText string) string {
	promptOneLine := strings.Join(strings.Fields(sanitizeTerminalText(pc.Prompt)), " ")
	if r := []rune(promptOneLine); len(r) > 160 {
		promptOneLine = string(r[:160]) + "..."
	}
	if targetHostName == "" {
		targetHostName = pc.TargetHostID
	}
	body := ExtractPanelCallConclusion(replyText)
	if body == "" {
		body = replyText
	}
	return fmt.Sprintf("<cohere-reply>\n[cohere-call id=%s from=%s/%s status=completed]\nQuestion: %s\nResult:\n%s\n[Note: Completed sub-agent report from cohere-hc. Use as reference context only; do not re-execute the question.]\n</cohere-reply>",
		pc.ID, targetHostName, pc.TargetTerminal, promptOneLine, body)
}

func (c *Coordinator) isSourcePanelBusy(ctx context.Context, srcTarget transport.HostTarget, srcTerm string) (bool, string) {
	srcTI, err := c.Transport.GetTerminal(ctx, srcTarget, srcTerm)
	if err != nil || srcTI.Status == nil {
		return false, ""
	}
	switch srcTI.Status.State {
	case "working", "blocked", "error":
		return true, srcTI.Status.State
	default:
		return false, ""
	}
}

func (c *Coordinator) cleanupAutoResultFile(ctx context.Context, pc domain.PanelCall, target transport.HostTarget) {
	if pc.ResultFile == "" {
		return
	}
	autoPrefix := fmt.Sprintf("/tmp/cohere-hc-result-%s", pc.ID)
	if strings.HasPrefix(pc.ResultFile, autoPrefix) {
		_, _ = c.Transport.Exec(ctx, target, transport.ExecReq{
			Argv:       []string{"rm", "-f", pc.ResultFile},
			TimeoutSec: 5,
		})
	}
}

// ReconcilePanelCalls checks all waiting/blocked/pending_reply panel calls on the active Leader,
// tracks OSC 7501 blocked/error states for Inbox alerts, and enforces idle-gated per-source FIFO
// ordering for auto-reply delivery.
func (c *Coordinator) ReconcilePanelCalls(ctx context.Context) error {
	if !c.Applier.IsLeader() || c.Applier.IsWitness() {
		return nil
	}
	activeCalls, err := c.Store.ListPanelCalls(ctx, 100, domain.PanelCallWaiting, domain.PanelCallBlocked, domain.PanelCallPendingReply)
	if err != nil || len(activeCalls) == 0 {
		return err
	}

	// Process oldest -> newest so per-source FIFO auto-reply order is strictly preserved.
	blockedFIFO := make(map[string]bool)
	for i := len(activeCalls) - 1; i >= 0; i-- {
		pc := activeCalls[i]
		srcKey := ""
		if pc.AutoReply && pc.SourceTerminal != "" {
			srcKey = pc.SourceHostID + ":" + pc.SourceTerminal
		}
		deferDelivery := srcKey != "" && blockedFIFO[srcKey]

		stillPending := c.reconcileOnePanelCall(ctx, pc, deferDelivery)
		if srcKey != "" && stillPending {
			blockedFIFO[srcKey] = true
		}
	}
	return nil
}

// reconcileOnePanelCall advances a single PanelCall and returns true if it remains undelivered.
func (c *Coordinator) reconcileOnePanelCall(ctx context.Context, pc domain.PanelCall, deferDelivery bool) bool {
	if pc.Status == domain.PanelCallPendingReply {
		if deferDelivery {
			return true
		}
		return c.retryPendingPanelReply(ctx, pc)
	}
	targetHost, hErr := c.Store.GetHost(ctx, pc.TargetHostID)
	if hErr != nil {
		_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
			"call_id":       pc.ID,
			"status":        domain.PanelCallFailed,
			"error_message": fmt.Sprintf("target host %s not found", pc.TargetHostID),
		})
		c.notifyCallUpdated()
		return false
	}
	target := transport.TargetFromHost(targetHost)
	ti, gErr := c.Transport.GetTerminal(ctx, target, pc.TargetTerminal)
	if gErr != nil {
		if strings.Contains(gErr.Error(), "not found") {
			_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
				"call_id":       pc.ID,
				"status":        domain.PanelCallFailed,
				"error_message": gErr.Error(),
			})
			c.notifyCallUpdated()
			return false
		}
		return true
	}

	// Case 1: Target terminal exited.
	if ti.State == "finished" {
		if ti.ExitCode != nil && *ti.ExitCode != 0 {
			_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
				"call_id":       pc.ID,
				"status":        domain.PanelCallFailed,
				"error_message": fmt.Sprintf("target terminal exited with code %d", *ti.ExitCode),
			})
			c.notifyCallUpdated()
			return false
		}
		updated := c.completePanelCall(ctx, pc, targetHost, target, &ti, deferDelivery)
		c.notifyCallUpdated()
		return updated.Status == domain.PanelCallPendingReply
	}

	if ti.Status == nil {
		return true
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
			c.notifyCallUpdated()
		}
		return true
	case "working":
		if pc.Status == domain.PanelCallBlocked {
			_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
				"call_id": pc.ID,
				"status":  domain.PanelCallWaiting,
			})
			c.notifyCallUpdated()
		}
		return true
	case "done":
		if ti.Turn > pc.SentTurn || pc.SentTurn == 0 {
			updated := c.completePanelCall(ctx, pc, targetHost, target, &ti, deferDelivery)
			c.notifyCallUpdated()
			return updated.Status == domain.PanelCallPendingReply
		}
	case "idle":
		if ti.Turn > pc.SentTurn {
			updated := c.completePanelCall(ctx, pc, targetHost, target, &ti, deferDelivery)
			c.notifyCallUpdated()
			return updated.Status == domain.PanelCallPendingReply
		}
	}
	return true
}

func (c *Coordinator) completePanelCall(ctx context.Context, pc domain.PanelCall, targetHost domain.Host, target transport.HostTarget, ti *transport.TerminalInfo, deferDelivery bool) domain.PanelCall {
	replyText := c.capturePanelCallOutput(ctx, pc, target)
	return c.completePanelCallWithText(ctx, "", "coordinator", pc, targetHost, target, ti, replyText, deferDelivery)
}

func (c *Coordinator) completePanelCallWithText(ctx context.Context, commandID, actor string, pc domain.PanelCall, targetHost domain.Host, target transport.HostTarget, ti *transport.TerminalInfo, replyText string, deferDelivery bool) domain.PanelCall {
	if ti != nil && ti.Labels["cohere.auto_clean"] == "1" && ti.Labels["cohere.panel"] == "1" && ti.State != "finished" {
		c.cleanupAutoResultFile(ctx, pc, target)
		_ = c.Transport.InterruptTerminal(ctx, target, pc.TargetTerminal)
		_ = c.Transport.KillTerminal(ctx, target, pc.TargetTerminal)
	}
	errNote := ""

	if pc.AutoReply && pc.SourceHostID != "" && pc.SourceTerminal != "" {
		if deferDelivery {
			ar := c.ApplyCmd(ctx, "panel_call.update", commandID, actor, map[string]any{
				"call_id":       pc.ID,
				"status":        domain.PanelCallPendingReply,
				"reply_text":    replyText,
				"error_message": "queued behind an earlier auto-reply for FIFO delivery",
			})
			var updated domain.PanelCall
			_ = json.Unmarshal(ar.Result, &updated)
			return updated
		}
		srcHost, err := c.Store.GetHost(ctx, pc.SourceHostID)
		if err != nil {
			errNote = fmt.Sprintf("source host %s unavailable; reply stored", pc.SourceHostID)
		} else if !srcHost.Online {
			ar := c.ApplyCmd(ctx, "panel_call.update", commandID, actor, map[string]any{
				"call_id":       pc.ID,
				"status":        domain.PanelCallPendingReply,
				"reply_text":    replyText,
				"error_message": fmt.Sprintf("source host %s offline; queued for auto-reply on reconnect", srcHost.Name),
			})
			var updated domain.PanelCall
			_ = json.Unmarshal(ar.Result, &updated)
			return updated
		} else {
			srcTarget := transport.TargetFromHost(srcHost)
			if busy, busyState := c.isSourcePanelBusy(ctx, srcTarget, pc.SourceTerminal); busy {
				ar := c.ApplyCmd(ctx, "panel_call.update", commandID, actor, map[string]any{
					"call_id":       pc.ID,
					"status":        domain.PanelCallPendingReply,
					"reply_text":    replyText,
					"error_message": fmt.Sprintf("source panel %s is %s; holding reply until idle", pc.SourceTerminal, busyState),
				})
				var updated domain.PanelCall
				_ = json.Unmarshal(ar.Result, &updated)
				return updated
			}
			if fresh, fErr := c.Store.GetPanelCall(ctx, pc.ID); fErr != nil || fresh.Status == domain.PanelCallCanceled {
				return fresh
			}
			formatted := formatAutoReplyEnvelope(pc, targetHost.Name, replyText)
			if _, sendErr := c.Transport.SendTerminal(ctx, srcTarget, transport.SendTerminalReq{
				Terminal: pc.SourceTerminal,
				Text:     formatted,
			}); sendErr != nil {
				if !strings.Contains(sendErr.Error(), "not found") {
					ar := c.ApplyCmd(ctx, "panel_call.update", commandID, actor, map[string]any{
						"call_id":       pc.ID,
						"status":        domain.PanelCallPendingReply,
						"reply_text":    replyText,
						"error_message": fmt.Sprintf("source host temporarily unreachable (%v); queued for auto-reply", sendErr),
					})
					var updated domain.PanelCall
					_ = json.Unmarshal(ar.Result, &updated)
					return updated
				}
				errNote = fmt.Sprintf("auto-reply delivery failed: %v", sendErr)
			}
		}
	}

	ar := c.ApplyCmd(ctx, "panel_call.update", commandID, actor, map[string]any{
		"call_id":       pc.ID,
		"status":        domain.PanelCallReplied,
		"reply_text":    replyText,
		"error_message": errNote,
	})
	var updated domain.PanelCall
	_ = json.Unmarshal(ar.Result, &updated)
	return updated
}

func (c *Coordinator) retryPendingPanelReply(ctx context.Context, pc domain.PanelCall) bool {
	if !pc.AutoReply || pc.SourceHostID == "" || pc.SourceTerminal == "" {
		_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
			"call_id":    pc.ID,
			"status":     domain.PanelCallReplied,
			"reply_text": pc.ReplyText,
		})
		c.notifyCallUpdated()
		return false
	}
	srcHost, err := c.Store.GetHost(ctx, pc.SourceHostID)
	if err != nil || !srcHost.Online {
		return true
	}
	srcTarget := transport.TargetFromHost(srcHost)
	if busy, _ := c.isSourcePanelBusy(ctx, srcTarget, pc.SourceTerminal); busy {
		return true
	}
	targetName := pc.TargetHostID
	if th, tErr := c.Store.GetHost(ctx, pc.TargetHostID); tErr == nil && th.Name != "" {
		targetName = th.Name
	}
	if fresh, fErr := c.Store.GetPanelCall(ctx, pc.ID); fErr != nil || fresh.Status == domain.PanelCallCanceled {
		return false
	}
	formatted := formatAutoReplyEnvelope(pc, targetName, pc.ReplyText)
	if _, sendErr := c.Transport.SendTerminal(ctx, srcTarget, transport.SendTerminalReq{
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
			c.notifyCallUpdated()
			return false
		}
		return true
	}
	_ = c.ApplyCmd(ctx, "panel_call.update", "", "coordinator", map[string]any{
		"call_id":       pc.ID,
		"status":        domain.PanelCallReplied,
		"reply_text":    pc.ReplyText,
		"error_message": "",
	})
	c.notifyCallUpdated()
	return false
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
	readRes, err := c.Transport.ReadTerminal(ctx, target, pc.TargetTerminal, callExtractReadLines)
	if err != nil {
		return fmt.Sprintf("(completed; unable to read output: %v)", err)
	}
	extracted := ExtractPanelCallAnswer(readRes.Text, pc.ID, pc.Prompt, maxPanelExcerptChars)
	if extracted == "" {
		return "(completed with empty screen output)"
	}
	return extracted
}

func classifyCallAction(pc domain.PanelCall) (ended bool, shouldWait bool, action string) {
	switch pc.Status {
	case domain.PanelCallReplied, domain.PanelCallPendingReply:
		return true, false, "consume_result"
	case domain.PanelCallBlocked:
		return true, false, "escalate_blocked"
	case domain.PanelCallFailed, domain.PanelCallCanceled:
		return true, false, "handle_error"
	default:
		return false, true, "wait"
	}
}

// GetPanelCallStatus performs an immediate single-call reconcile (on the active Leader) and returns
// a structured decision view with live OSC 7501 state and optional recent terminal tail.
func (c *Coordinator) GetPanelCallStatus(ctx context.Context, callID string, includeTail bool) (PanelCallStatusView, error) {
	pc, err := c.Store.GetPanelCall(ctx, strings.TrimSpace(callID))
	if err != nil {
		return PanelCallStatusView{}, err
	}
	if c.Applier.IsLeader() && !c.Applier.IsWitness() && (pc.Status == domain.PanelCallWaiting || pc.Status == domain.PanelCallBlocked || pc.Status == domain.PanelCallPendingReply) {
		_ = c.reconcileOnePanelCall(ctx, pc, false)
		if fresh, fErr := c.Store.GetPanelCall(ctx, pc.ID); fErr == nil {
			pc = fresh
		}
	}

	ended, shouldWait, action := classifyCallAction(pc)
	elapsed := int64(time.Since(pc.CreatedAt).Seconds())
	if elapsed < 0 {
		elapsed = 0
	}
	view := PanelCallStatusView{
		Call:              pc,
		ElapsedSec:        elapsed,
		Ended:             ended,
		ShouldWait:        shouldWait,
		RecommendedAction: action,
	}

	targetHost, hErr := c.Store.GetHost(ctx, pc.TargetHostID)
	if hErr != nil {
		view.TargetLive = &PanelCallTargetLive{
			HostID:   pc.TargetHostID,
			Terminal: pc.TargetTerminal,
			Error:    hErr.Error(),
		}
		return view, nil
	}
	live := &PanelCallTargetLive{
		HostID:   targetHost.ID,
		HostName: targetHost.Name,
		Terminal: pc.TargetTerminal,
	}
	target := transport.TargetFromHost(targetHost)
	pCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	ti, gErr := c.Transport.GetTerminal(pCtx, target, pc.TargetTerminal)
	if gErr != nil {
		live.Error = gErr.Error()
	} else {
		live.State = ti.State
		live.Turn = ti.Turn
		if ti.Status != nil {
			live.OSCState = ti.Status.State
			live.OSCMessage = ti.Status.Msg
		}
		if includeTail && ti.State == "live" {
			if readRes, rErr := c.Transport.ReadTerminal(pCtx, target, pc.TargetTerminal, 25); rErr == nil {
				live.RecentTail = trimPanelExcerpt(readRes.Text, 1200)
			}
		}
	}
	view.TargetLive = live
	return view, nil
}

// WaitPanelCalls waits across one or more calls (or all active children matching source_host_id/source_terminal
// inside Raft's panel_calls table) by fanning out single-terminal WaitTerminal calls across targets.
// Timeouts return a healthy check-in envelope (`ended=false, check_in=true, should_wait=true`).
func (c *Coordinator) WaitPanelCalls(ctx context.Context, req WaitPanelCallsRequest) (WaitPanelCallsResponse, error) {
	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 60
	} else if timeoutSec > 600 {
		timeoutSec = 600
	}
	mode := strings.ToLower(strings.TrimSpace(req.ChildrenMode))
	if mode == "" {
		mode = strings.ToLower(strings.TrimSpace(req.Mode))
	}
	if mode != "any" && mode != "all" {
		mode = "all"
	}

	var calls []domain.PanelCall
	if len(req.CallIDs) > 0 {
		for _, id := range req.CallIDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			pc, err := c.Store.GetPanelCall(ctx, id)
			if err != nil {
				return WaitPanelCallsResponse{}, err
			}
			calls = append(calls, pc)
		}
	} else if strings.TrimSpace(req.ChildrenMode) != "" {
		srcTerm := strings.TrimSpace(req.SourceTerminal)
		srcHostID := strings.TrimSpace(req.SourceHostID)
		if srcHostID != "" {
			if sh, err := c.resolveHost(ctx, srcHostID); err == nil {
				srcHostID = sh.ID
			}
		}
		allActive, err := c.Store.ListPanelCalls(ctx, 200, domain.PanelCallWaiting, domain.PanelCallBlocked)
		if err != nil {
			return WaitPanelCallsResponse{}, err
		}
		for _, pc := range allActive {
			if srcTerm != "" && pc.SourceTerminal != srcTerm {
				continue
			}
			if srcHostID != "" && pc.SourceHostID != "" && pc.SourceHostID != srcHostID {
				continue
			}
			calls = append(calls, pc)
		}
	} else {
		return WaitPanelCallsResponse{}, errors.New("call_ids or children_mode (any|all) is required")
	}

	if len(calls) == 0 {
		return WaitPanelCallsResponse{
			Ended:             true,
			Reason:            "no_calls",
			ShouldWait:        false,
			RecommendedAction: "consume_result",
			Calls:             []PanelCallStatusView{},
		}, nil
	}

	evalViews := func(includeTail bool) (views []PanelCallStatusView, satisfied bool, reason string, action string) {
		views = make([]PanelCallStatusView, 0, len(calls))
		doneCount := 0
		anyBlocked := false
		anyFailed := false
		for _, orig := range calls {
			v, err := c.GetPanelCallStatus(ctx, orig.ID, includeTail)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					orig.Status = domain.PanelCallCanceled
					orig.ErrorMessage = "panel call deleted"
					views = append(views, PanelCallStatusView{
						Call:              orig,
						Ended:             true,
						ShouldWait:        false,
						RecommendedAction: "inspect_error",
					})
					anyFailed = true
				}
				continue
			}
			views = append(views, v)
			switch v.Call.Status {
			case domain.PanelCallBlocked:
				anyBlocked = true
			case domain.PanelCallFailed, domain.PanelCallCanceled:
				anyFailed = true
			case domain.PanelCallReplied, domain.PanelCallPendingReply:
				doneCount++
			}
		}
		if anyBlocked {
			return views, true, "blocked", "escalate_blocked"
		}
		if mode == "any" && (doneCount > 0 || anyFailed) {
			if anyFailed && doneCount == 0 {
				return views, true, "failed", "handle_error"
			}
			return views, true, "completed", "consume_result"
		}
		if mode == "all" && anyFailed {
			return views, true, "failed", "handle_error"
		}
		if mode == "all" && doneCount == len(views) {
			return views, true, "completed", "consume_result"
		}
		return views, false, "timeout", "wait"
	}

	// Fast check before starting fan-out WaitTerminal goroutines.
	if views, satisfied, reason, action := evalViews(false); satisfied {
		return WaitPanelCallsResponse{
			Ended:             true,
			CheckIn:           false,
			Reason:            reason,
			ShouldWait:        false,
			RecommendedAction: action,
			Calls:             views,
		}, nil
	}

	deadline := time.Now().Add(time.Duration(timeoutSec) * time.Second)
	waitCtx, cancelWait := context.WithDeadline(ctx, deadline)
	defer cancelWait()

	eventCh := make(chan struct{}, len(calls)+4)
	signalEvent := func() {
		select {
		case eventCh <- struct{}{}:
		default:
		}
	}

	var wg sync.WaitGroup
	for _, orig := range calls {
		pc := orig
		if pc.Status != domain.PanelCallWaiting {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			targetHost, err := c.Store.GetHost(waitCtx, pc.TargetHostID)
			if err != nil {
				signalEvent()
				return
			}
			var afterTurn *uint64
			if pc.SentTurn > 0 {
				t := pc.SentTurn
				afterTurn = &t
			}
			rem := int(time.Until(deadline).Seconds())
			if rem <= 0 {
				rem = 1
			}
			_, _ = c.Transport.WaitTerminal(waitCtx, transport.TargetFromHost(targetHost), transport.WaitTerminalReq{
				Terminal:   pc.TargetTerminal,
				TimeoutSec: rem,
				AfterTurn:  afterTurn,
			})
			signalEvent()
		}()
	}

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()

	for {
		wakeCh := c.callWakeChannel()
		select {
		case <-wakeCh:
		case <-eventCh:
		case <-ticker.C:
		case <-timer.C:
			cancelWait()
			wg.Wait()
			views, satisfied, reason, action := evalViews(true)
			if satisfied {
				return WaitPanelCallsResponse{
					Ended:             true,
					CheckIn:           false,
					Reason:            reason,
					ShouldWait:        false,
					RecommendedAction: action,
					Calls:             views,
				}, nil
			}
			return WaitPanelCallsResponse{
				Ended:             false,
				CheckIn:           true,
				Reason:            "timeout",
				ShouldWait:        true,
				RecommendedAction: "wait",
				Calls:             views,
			}, nil
		case <-ctx.Done():
			cancelWait()
			wg.Wait()
			views, _, _, _ := evalViews(true)
			return WaitPanelCallsResponse{
				Ended:             false,
				CheckIn:           true,
				Reason:            "timeout",
				ShouldWait:        true,
				RecommendedAction: "wait",
				Calls:             views,
			}, nil
		}

		if views, satisfied, reason, action := evalViews(false); satisfied {
			cancelWait()
			wg.Wait()
			return WaitPanelCallsResponse{
				Ended:             true,
				CheckIn:           false,
				Reason:            reason,
				ShouldWait:        false,
				RecommendedAction: action,
				Calls:             views,
			}, nil
		}
	}
}
