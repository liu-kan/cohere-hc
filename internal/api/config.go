package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/liu-kan/cohere-hc/internal/domain"
)

// ClientConfig is stored privately (mode 0600) at ~/.config/cohere-hc/client.json.
// Credentials are NEVER embedded in Mod source code, CLI arguments, or task logs.
type ClientConfig struct {
	CoordinatorURL  string      `json:"coordinator_url,omitempty"`
	CoordinatorURLs []string    `json:"coordinator_urls,omitempty"`
	Token           string      `json:"token"`
	ClusterSecret   string      `json:"cluster_secret,omitempty"`
	Role            domain.Role `json:"role"`
	ActorName       string      `json:"actor_name,omitempty"`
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

func DefaultClientConfigPath() string {
	if v := os.Getenv("COHERE_HC_CONFIG"); v != "" {
		return v
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "cohere-hc", "client.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "cohere-hc", "client.json")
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
