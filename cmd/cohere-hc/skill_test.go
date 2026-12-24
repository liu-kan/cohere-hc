package main

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/liu-kan/cohere-hc/internal/api"
	"github.com/liu-kan/cohere-hc/internal/domain"
	"github.com/liu-kan/cohere-hc/internal/store"
	"github.com/liu-kan/cohere-hc/internal/transport"
)

func TestSkillInstallAndIdempotentAgentsLocal(t *testing.T) {
	home := t.TempDir()
	agentsLocal := filepath.Join(home, ".config", "herdr-app", "AGENTS.local.md")
	if err := os.MkdirAll(filepath.Dir(agentsLocal), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentsLocal, []byte("# My Personal Notes\nKeep dark theme.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := cmdSkill([]string{"install", "--target", "all", "--home", home}); err != nil {
		t.Fatalf("first skill install: %v", err)
	}
	// Second run must be idempotent and preserve existing user notes.
	if err := cmdSkill([]string{"install", "--target", "all", "--home", home}); err != nil {
		t.Fatalf("second skill install: %v", err)
	}

	expectedFiles := []string{
		filepath.Join(home, ".claude", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(home, ".codex", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(home, ".grok", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(home, ".copilot", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(home, ".gemini", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(home, ".gemini", "config", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(home, ".pi", "agent", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(home, ".config", "opencode", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(home, ".cursor", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(home, ".agents", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(home, ".config", "herdr-core", "templates", "cohere-lead.md"),
		filepath.Join(home, ".config", "herdr-core", "templates", "cohere-worker.md"),
	}
	for _, p := range expectedFiles {
		b, err := os.ReadFile(p)
		if err != nil || len(b) == 0 {
			t.Fatalf("expected installed file %s, err=%v", p, err)
		}
	}

	alBytes, err := os.ReadFile(agentsLocal)
	if err != nil {
		t.Fatal(err)
	}
	al := string(alBytes)
	if !strings.Contains(al, "Keep dark theme.") {
		t.Fatalf("user notes were overwritten in AGENTS.local.md: %s", al)
	}
	if strings.Count(al, agentsLocalStart) != 1 || strings.Count(al, agentsLocalEnd) != 1 {
		t.Fatalf("expected exactly one marked cohere-hc block in AGENTS.local.md, got:\n%s", al)
	}
}

type execRunningMockTransport struct {
	*transport.MockTransport
	remoteHome string
}

func (e *execRunningMockTransport) Exec(ctx context.Context, target transport.HostTarget, req transport.ExecReq) (transport.ExecResp, error) {
	if len(req.Argv) == 0 || req.Argv[0] != "python3" {
		return e.MockTransport.Exec(ctx, target, req)
	}
	cmd := exec.CommandContext(ctx, req.Argv[0], req.Argv[1:]...)
	env := append([]string(nil), os.Environ()...)
	env = append(env, "HOME="+e.remoteHome, "XDG_CONFIG_HOME="+filepath.Join(e.remoteHome, ".config"))
	for k, v := range req.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env
	stdout, err := cmd.Output()
	code := 0
	var stderr []byte
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
			stderr = ee.Stderr
		} else {
			return transport.ExecResp{}, err
		}
	}
	return transport.ExecResp{Code: &code, Stdout: stdout, Stderr: stderr}, nil
}

func TestSkillInstallRemoteHostAll(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	ctx := context.Background()
	stateDir := t.TempDir()
	remoteHome := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "client.json")

	st, err := store.Open(filepath.Join(stateDir, "cohere.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	tokens, err := api.LoadOrCreateServerTokens(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	mt := transport.NewMockTransport()
	mt.AddHost(transport.HostIdentity{CoreID: "core-remote-1", CoreName: "gpu-remote", Online: true}, "")
	rt := &execRunningMockTransport{MockTransport: mt, remoteHome: remoteHome}
	coord := api.NewCoordinator(st, rt, stateDir)
	if err := st.UpsertHost(ctx, domain.Host{
		ID:             "core-remote-1",
		Name:           "gpu-remote",
		TransportMode:  "ssh_hc",
		SSHTarget:      "u@gpu-remote",
		Online:         true,
		TotalResources: domain.ResourceSpec{Slots: 2},
	}); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(api.NewServer(coord, tokens).Handler())
	defer srv.Close()

	if err := api.SaveClientConfig(cfgPath, api.ClientConfig{
		CoordinatorURL:  srv.URL,
		CoordinatorURLs: []string{srv.URL},
		Token:           tokens.HumanToken,
		ClusterSecret:   tokens.ClusterSecret,
		Role:            domain.RoleHuman,
		ActorName:       "ops",
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COHERE_HC_CLIENT_CONFIG", cfgPath)

	if err := cmdSkill([]string{"install", "--host", "all", "--target", "all", "--state-dir", stateDir}); err != nil {
		t.Fatalf("remote skill install: %v", err)
	}

	expected := []string{
		filepath.Join(remoteHome, ".claude", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(remoteHome, ".codex", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(remoteHome, ".grok", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(remoteHome, ".copilot", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(remoteHome, ".gemini", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(remoteHome, ".gemini", "config", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(remoteHome, ".pi", "agent", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(remoteHome, ".config", "opencode", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(remoteHome, ".cursor", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(remoteHome, ".agents", "skills", "cohere-hc-panels", "SKILL.md"),
		filepath.Join(remoteHome, ".config", "herdr-core", "templates", "cohere-lead.md"),
		filepath.Join(remoteHome, ".config", "herdr-core", "templates", "cohere-worker.md"),
		filepath.Join(remoteHome, ".config", "herdr-app", "AGENTS.local.md"),
		filepath.Join(remoteHome, ".config", "cohere-hc", "agent.json"),
	}
	for _, p := range expected {
		if b, err := os.ReadFile(p); err != nil || len(b) == 0 {
			t.Fatalf("expected remote installed file %s, err=%v", p, err)
		}
	}
	// Verify agent.json mode is 0600 and contains agent role + token without cluster_secret.
	agentCfgPath := filepath.Join(remoteHome, ".config", "cohere-hc", "agent.json")
	fi, err := os.Stat(agentCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected agent.json mode 0600, got %o", fi.Mode().Perm())
	}
	loaded, err := api.LoadClientConfig(agentCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Role != domain.RoleAgent || loaded.Token != tokens.AgentToken || loaded.ClusterSecret != "" || loaded.ActorName != "agent-gpu-remote" {
		t.Fatalf("unexpected remote agent.json: %+v", loaded)
	}
	if _, err := os.Stat(filepath.Join(remoteHome, ".config", "cohere-hc", "client.json")); !os.IsNotExist(err) {
		t.Fatalf("remote skill install must not touch client.json")
	}
}
