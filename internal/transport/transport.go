package transport

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/liu-kan/cohere-hc/internal/domain"
)

// HostTarget identifies a local or remote hc node across local_hc, hc_machine, ssh_hc, or reverse_hc transports.
type HostTarget struct {
	HostID        string // permanent hc core.id
	HCMachineName string // empty for coordinator's own local hc
	TransportMode string // "" / "local_hc" / "hc_machine" / "ssh_hc" / "reverse_hc"
	SSHTarget     string // e.g. user@node-c.tailnet.ts.net (for ssh_hc)
	SSHPort       int    // optional non-22 SSH port (0 = default/ssh_config)
	HCBinary      string // remote hc binary (default "hc")
	HCSession     string // optional remote HC_SESSION
	Ephemeral     bool   // intermittent workstation (uses tighter SSH connect timeout)
}

// TargetFromHost constructs a HostTarget from a domain.Host record.
func TargetFromHost(h domain.Host) HostTarget {
	mode := h.TransportMode
	if mode == "" {
		if h.SSHTarget != "" {
			mode = "ssh_hc"
		} else if h.HCMachineName != "" {
			mode = "hc_machine"
		} else {
			mode = "local_hc"
		}
	}
	return HostTarget{
		HostID:        h.ID,
		HCMachineName: h.HCMachineName,
		TransportMode: mode,
		SSHTarget:     h.SSHTarget,
		SSHPort:       h.SSHPort,
		HCBinary:      h.HCBinary,
		HCSession:     h.HCSession,
		Ephemeral:     h.Ephemeral,
	}
}

// ResolveHCBinary locates the `hc` binary across PATH and common macOS/Linux install paths.
func ResolveHCBinary(configured string) string {
	if configured != "" && configured != "hc" {
		return configured
	}
	if p, err := exec.LookPath("hc"); err == nil && p != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join(home, ".local", "bin", "hc"),
		"/opt/homebrew/bin/hc",
		"/usr/local/bin/hc",
		"/Applications/Herdr.app/Contents/MacOS/hc",
	}
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
			return cand
		}
	}
	return "hc"
}

// HostIdentity holds permanent identity and runtime metadata from hc hello/status.
type HostIdentity struct {
	CoreID                  string `json:"core_id"`
	CoreName                string `json:"core_name"`
	Generation              uint32 `json:"generation"`
	HCVersion               string `json:"hc_version"`
	KeepsRunningAfterLogout *bool  `json:"keeps_running_after_logout,omitempty"`
	LogoutLingerUser        string `json:"logout_linger_user,omitempty"`
	Online                  bool   `json:"online"`
}

// MachineSnapshot mirrors hc machine.list entries.
type MachineSnapshot struct {
	Name                    string `json:"name"`
	Target                  string `json:"target"`
	CoreID                  string `json:"id"`
	Host                    string `json:"host"`
	Version                 string `json:"version"`
	State                   string `json:"state"` // connecting, connected, needs_login, unreachable
	KeepsRunningAfterLogout *bool  `json:"keeps_running_after_logout,omitempty"`
	LogoutLingerUser        string `json:"logout_linger_user,omitempty"`
}

// RunTerminalReq launches a persistent hc terminal with strict argv array (no shell interpolation).
type RunTerminalReq struct {
	Argv          []string          `json:"argv"`
	Cwd           string            `json:"cwd"`
	Env           map[string]string `json:"env,omitempty"`
	Labels        map[string]string `json:"labels"`
	Name          string            `json:"name,omitempty"`
	Keep          bool              `json:"keep"`
	OutliveParent bool              `json:"outlive_parent,omitempty"`
	NoParent      bool              `json:"no_parent,omitempty"`
}

// TerminalHandle identifies a launched terminal.
type TerminalHandle struct {
	Address string            `json:"address"`
	HostID  string            `json:"host_id"`
	Labels  map[string]string `json:"labels"`
	PID     int               `json:"pid"`
}

// OSCStatus represents an OSC 7501 status record reported by an agent/program.
type OSCStatus struct {
	State    string `json:"state"` // idle, working, done, blocked, error
	Kind     string `json:"kind,omitempty"`
	Msg      string `json:"msg,omitempty"`
	Title    string `json:"title,omitempty"`
	Progress *int   `json:"progress,omitempty"`
}

// TerminalForeground mirrors hc's foreground process snapshot (including live cwd after `cd`).
type TerminalForeground struct {
	Name string   `json:"name,omitempty"`
	PID  int      `json:"pid,omitempty"`
	Cwd  string   `json:"cwd,omitempty"`
	Argv []string `json:"argv,omitempty"`
}

// TerminalInfo represents full terminal state from hc terminal.list / terminal.get.
type TerminalInfo struct {
	Address    string              `json:"address"`
	Name       string              `json:"name,omitempty"`
	Title      string              `json:"title,omitempty"`
	Template   string              `json:"template,omitempty"`
	Parent     string              `json:"parent,omitempty"`
	Labels     map[string]string   `json:"labels"`
	State      string              `json:"state"` // live, finished
	ExitCode   *int                `json:"exit_code,omitempty"`
	Reason     string              `json:"reason,omitempty"`
	Status     *OSCStatus          `json:"status,omitempty"`
	Turn       uint64              `json:"turn,omitempty"`
	PID        *int                `json:"pid,omitempty"`
	Cwd        string              `json:"cwd"`
	Foreground *TerminalForeground `json:"foreground,omitempty"`
	Argv       []string            `json:"argv"`
	FinishedMS *uint64             `json:"finished_ms,omitempty"`
}

// LiveCwd returns the foreground process's current working directory when available,
// falling back to the terminal's initial launch cwd.
func (t TerminalInfo) LiveCwd() string {
	if t.Foreground != nil && t.Foreground.Cwd != "" {
		return t.Foreground.Cwd
	}
	return t.Cwd
}

// ReadTerminalResult holds text returned by hc terminal.read.
type ReadTerminalResult struct {
	Text     string `json:"text"`
	Complete bool   `json:"complete"`
	How      string `json:"how,omitempty"`
	Why      string `json:"why,omitempty"`
}

// SendTerminalReq delivers text (paste + Enter) into a live hc terminal.
type SendTerminalReq struct {
	Terminal string `json:"terminal"`
	Text     string `json:"text"`
	IfStatus string `json:"if,omitempty"`    // optional: "idle" or "working"
	Force    bool   `json:"force,omitempty"` // allow sending even when blocked
}

// SendTerminalResult mirrors hc terminal.send response.
type SendTerminalResult struct {
	Started *bool  `json:"started,omitempty"`
	Status  string `json:"status,omitempty"`
	Turn    uint64 `json:"turn"`
}

// WaitTerminalReq waits for a single terminal (never coupling to hc's multi-agent children API).
type WaitTerminalReq struct {
	Terminal   string  `json:"terminal"`
	TimeoutSec int     `json:"timeout_sec,omitempty"`
	AfterTurn  *uint64 `json:"after_turn,omitempty"`
}

// WaitTerminalResult mirrors single-terminal wait semantics (timeout is a healthy check-in: ended=false).
type WaitTerminalResult struct {
	Terminal string `json:"terminal"`
	Ended    bool   `json:"ended"`
	Reason   string `json:"reason"` // "status" | "exit" | "timeout" | "not_started"
	Status   string `json:"status,omitempty"`
	Turn     uint64 `json:"turn"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Signal   *int   `json:"signal,omitempty"`
}

// TerminalEvent is emitted by hc events subscription.
type TerminalEvent struct {
	Seq      uint64            `json:"seq"`
	Type     string            `json:"type"` // created, status, finished, lost, restarted, removed
	Terminal string            `json:"terminal"`
	HostID   string            `json:"host_id,omitempty"`
	Labels   map[string]string `json:"labels,omitempty"`
	ExitCode *int              `json:"exit_code,omitempty"`
	Reason   string            `json:"reason,omitempty"`
	Status   *OSCStatus        `json:"status,omitempty"`
}

// ExecReq runs a non-terminal command with strict argv array.
type ExecReq struct {
	Argv       []string          `json:"argv"`
	Cwd        string            `json:"cwd,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Stdin      []byte            `json:"stdin,omitempty"`
	TimeoutSec float64           `json:"timeout_sec,omitempty"`
}

// ExecResp holds the result of a non-terminal command execution.
type ExecResp struct {
	Code       *int   `json:"code"`
	Signal     *int   `json:"signal,omitempty"`
	Stdout     []byte `json:"stdout"`
	Stderr     []byte `json:"stderr"`
	TimedOut   bool   `json:"timed_out"`
	Truncated  bool   `json:"truncated"`
	DurationMS uint64 `json:"ms"`
}

// FileMeta holds verified metadata of a file inside a mount.
type FileMeta struct {
	RelPath      string `json:"rel_path"`
	ResolvedPath string `json:"resolved_path"`
	Exists       bool   `json:"exists"`
	SHA256       string `json:"sha256,omitempty"`
	SizeBytes    int64  `json:"size_bytes"`
}

// MountVerifyResult is returned by VerifyMount.
type MountVerifyResult struct {
	OK    bool                `json:"ok"`
	Error string              `json:"error,omitempty"`
	Files map[string]FileMeta `json:"files,omitempty"`
}

// NodeTransport isolates all host/node interaction behind a clean V1/V2 boundary.
// V1 implements this via hc (`HCTargetTransport`); V2 can plug in a ReverseRelayTransport.
type NodeTransport interface {
	ProbeHost(ctx context.Context, target HostTarget) (HostIdentity, error)
	ListMachines(ctx context.Context) ([]MachineSnapshot, error)

	RunTerminal(ctx context.Context, target HostTarget, req RunTerminalReq) (TerminalHandle, error)
	ListTerminals(ctx context.Context, target HostTarget, labels map[string]string, includeFinished bool) ([]TerminalInfo, error)
	GetTerminal(ctx context.Context, target HostTarget, addr string) (TerminalInfo, error)
	ReadTerminal(ctx context.Context, target HostTarget, addr string, lines int) (ReadTerminalResult, error)
	SendTerminal(ctx context.Context, target HostTarget, req SendTerminalReq) (SendTerminalResult, error)
	WaitTerminal(ctx context.Context, target HostTarget, req WaitTerminalReq) (WaitTerminalResult, error)
	LabelTerminal(ctx context.Context, target HostTarget, addr string, labels map[string]string) error
	SubscribeEvents(ctx context.Context, labelFilter map[string]string) (<-chan TerminalEvent, error)
	InterruptTerminal(ctx context.Context, target HostTarget, addr string) error
	KillTerminal(ctx context.Context, target HostTarget, addr string) error

	Exec(ctx context.Context, target HostTarget, req ExecReq) (ExecResp, error)
	VerifyMount(ctx context.Context, target HostTarget, mount domain.HostMount, checkRelPaths []string) (MountVerifyResult, error)

	PullFileChunk(ctx context.Context, target HostTarget, absPath string, offset int64, length int64) ([]byte, error)
	PushFileChunk(ctx context.Context, target HostTarget, stagingPath string, offset int64, data []byte) error
	FinalizeStagedFile(ctx context.Context, target HostTarget, stagingPath, destPath, expectedSHA256 string) error
}
