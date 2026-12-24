package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/liu-kan/cohere-hc/internal/domain"
)

// ClientConfig is stored privately (mode 0600) at ~/.config/cohere-hc/client.json.
// Credentials are NEVER embedded in Mod source code, CLI arguments, or task logs.
type ClientConfig struct {
	CoordinatorURL    string      `json:"coordinator_url,omitempty"`
	CoordinatorURLs   []string    `json:"coordinator_urls,omitempty"`
	Token             string      `json:"token"`
	ClusterSecret     string      `json:"cluster_secret,omitempty"`
	Role              domain.Role `json:"role"`
	ActorName         string      `json:"actor_name,omitempty"`
	HerdrAppID        string      `json:"herdr_app_id,omitempty"`
	HerdrAppProbeAddr string      `json:"herdr_app_probe_addr,omitempty"` // optional direct host:port if herdr-app exposes a TCP probe port
	CachePath         string      `json:"-"`                              // optional local peer/leader discovery cache populated by LoadClientConfig
}

// Endpoints returns the ordered deduplicated list of coordinator URLs.
func (c ClientConfig) Endpoints() []string {
	seen := make(map[string]bool)
	var out []string
	for _, u := range c.CoordinatorURLs {
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	if c.CoordinatorURL != "" && !seen[c.CoordinatorURL] {
		out = append(out, c.CoordinatorURL)
	}
	return out
}

// ServerTokens stores the coordinator's human, agent, and cluster bearer tokens (mode 0600).
type ServerTokens struct {
	HumanToken    string `json:"human_token"`
	AgentToken    string `json:"agent_token"`
	ClusterSecret string `json:"cluster_secret"`
}

// CoordConfig holds optional file-based coordinator settings (<state-dir>/coord.json).
// CLI flags take precedence over matching file settings. Raft timeouts apply
// to this process. RTT policy overrides are shared with the cluster.
type CoordConfig struct {
	LTTorrMS            *int64            `json:"lt_torr,omitempty"`       // ms (default 50)
	LTTimes             *int              `json:"lt_times,omitempty"`      // consecutive rounds (default 2)
	LTTimeout           string            `json:"lt_timeout,omitempty"`    // duration string e.g. "60s"
	LTTimeoutMS         *int64            `json:"lt_timeout_ms,omitempty"` // optional ms form
	SSHBinary           string            `json:"ssh_bin,omitempty"`
	SSHPort             *int              `json:"ssh_port,omitempty"` // announced local SSH port (1..65535)
	Transport           string            `json:"transport,omitempty"`
	RaftCommitTimeout   coordRaftDuration `json:"raft_commit_timeout"`
	RaftElectionTimeout coordRaftDuration `json:"raft_election_timeout"`
}

type coordRaftDuration struct {
	time.Duration
}

func (d *coordRaftDuration) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		return err
	}
	if duration <= 0 {
		return fmt.Errorf("Raft duration must be positive, got %q", value)
	}
	d.Duration = duration
	return nil
}

// LoadCoordConfig reads a coordinator JSON config file if present.
// When required is false and the file does not exist, it returns an empty CoordConfig and nil error.
func LoadCoordConfig(path string, required bool) (CoordConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if !required && os.IsNotExist(err) {
			return CoordConfig{}, nil
		}
		return CoordConfig{}, fmt.Errorf("read coord config %s: %w", path, err)
	}
	var cfg CoordConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return CoordConfig{}, fmt.Errorf("parse coord config %s: %w", path, err)
	}
	return cfg, nil
}

func DefaultStateDir() string {
	if v := os.Getenv("COHERE_HC_STATE_DIR"); v != "" {
		return v
	}
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "cohere-hc")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "cohere-hc")
}

func DefaultConfigDir() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "cohere-hc")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "cohere-hc")
}

func DefaultAgentConfigPath() string {
	return filepath.Join(DefaultConfigDir(), "agent.json")
}

func DefaultClientConfigPath() string {
	if v := os.Getenv("COHERE_HC_CLIENT_CONFIG"); v != "" {
		return v
	}
	if v := os.Getenv("COHERE_HC_CONFIG"); v != "" {
		return v
	}
	clientPath := filepath.Join(DefaultConfigDir(), "client.json")
	if _, err := os.Stat(clientPath); errors.Is(err, os.ErrNotExist) {
		agentPath := DefaultAgentConfigPath()
		if _, aErr := os.Stat(agentPath); aErr == nil {
			return agentPath
		}
	}
	return clientPath
}

func LoadClientConfig(path string) (ClientConfig, error) {
	if path == "" {
		path = DefaultClientConfigPath()
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ClientConfig{}, fmt.Errorf("read client config %s: %w", path, err)
	}
	var cfg ClientConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return ClientConfig{}, fmt.Errorf("parse client config: %w", err)
	}
	if cfg.ActorName == "" {
		cfg.ActorName = os.Getenv("USER")
		if cfg.ActorName == "" {
			cfg.ActorName = "operator"
		}
	}
	cfg.CachePath = filepath.Join(filepath.Dir(path), "endpoints_cache.json")
	return cfg, nil
}

func SaveClientConfig(path string, cfg ClientConfig) error {
	if path == "" {
		path = DefaultClientConfigPath()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

func LoadOrCreateServerTokens(stateDir string) (ServerTokens, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return ServerTokens{}, err
	}
	p := filepath.Join(stateDir, "tokens.json")
	if b, err := os.ReadFile(p); err == nil {
		var tok ServerTokens
		if err := json.Unmarshal(b, &tok); err == nil && tok.HumanToken != "" && tok.AgentToken != "" {
			if tok.ClusterSecret == "" {
				tok.ClusterSecret = "chc_c_" + randomHex(24)
				if nb, mErr := json.MarshalIndent(tok, "", "  "); mErr == nil {
					_ = os.WriteFile(p, nb, 0o600)
				}
			}
			return tok, nil
		}
	}
	tok := ServerTokens{
		HumanToken:    "chc_h_" + randomHex(24),
		AgentToken:    "chc_a_" + randomHex(24),
		ClusterSecret: "chc_c_" + randomHex(24),
	}
	b, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return ServerTokens{}, err
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		return ServerTokens{}, err
	}
	return tok, nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
