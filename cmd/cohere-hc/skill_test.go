package main

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

func TestInstallScriptDesktopRoleSyncsAllSkills(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "scripts", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(scriptPath); err != nil {
		t.Fatalf("install.sh not found at %s: %v", scriptPath, err)
	}

	goEnv := make([]string, 0, 3)
	for _, key := range []string{"GOPATH", "GOMODCACHE", "GOCACHE"} {
		if out, err := exec.Command("go", "env", key).Output(); err == nil {
			if val := strings.TrimSpace(string(out)); val != "" {
				goEnv = append(goEnv, key+"="+val)
			}
		}
	}

	runInstall := func(t *testing.T, home, herdrHome, binDir string, extraArgs ...string) string {
		t.Helper()
		args := append([]string{scriptPath, "--role", "desktop", "--bin-dir", binDir}, extraArgs...)
		cmd := exec.Command("bash", args...)
		env := append(os.Environ(), goEnv...)
		env = append(env,
			"HOME="+home,
			"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
			"HERDR_APP_HOME="+herdrHome,
		)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("install.sh %v failed: %v\n%s", extraArgs, err, string(out))
		}
		return string(out)
	}

	t.Run("default syncs all skills and respects HERDR_APP_HOME", func(t *testing.T) {
		home := t.TempDir()
		herdrHome := filepath.Join(home, "custom-herdr-app")
		binDir := t.TempDir()
		agentsLocal := filepath.Join(herdrHome, "AGENTS.local.md")
		if err := os.MkdirAll(herdrHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(agentsLocal, []byte("# Custom Desktop Notes\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		out := runInstall(t, home, herdrHome, binDir)
		if !strings.Contains(out, "--target all") {
			t.Fatalf("expected output to mention --target all, got:\n%s", out)
		}

		if fi, err := os.Stat(filepath.Join(binDir, "cohere-hc")); err != nil || fi.Size() == 0 {
			t.Fatalf("expected built binary in %s, err=%v", binDir, err)
		}
		for _, link := range []string{
			filepath.Join(herdrHome, "mods", "cohere-hc"),
			filepath.Join(herdrHome, "layouts", "cohere-hc.json"),
		} {
			if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("expected symlink %s, err=%v", link, err)
			}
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
			if b, err := os.ReadFile(p); err != nil || len(b) == 0 {
				t.Fatalf("expected installed file %s, err=%v", p, err)
			}
		}

		alBytes, err := os.ReadFile(agentsLocal)
		if err != nil {
			t.Fatal(err)
		}
		al := string(alBytes)
		if !strings.Contains(al, "# Custom Desktop Notes") {
			t.Fatalf("expected custom notes preserved in AGENTS.local.md, got:\n%s", al)
		}
		if strings.Count(al, agentsLocalStart) != 1 || strings.Count(al, agentsLocalEnd) != 1 {
			t.Fatalf("expected exactly one marked cohere-hc block in AGENTS.local.md, got:\n%s", al)
		}

		for _, forbidden := range []string{
			filepath.Join(home, ".config", "systemd", "user", "cohere-hc-coord.service"),
			filepath.Join(home, ".config", "systemd", "user", "cohere-hc-witness.service"),
			filepath.Join(home, ".config", "systemd", "user", "cohere-hc-worker.service"),
			filepath.Join(home, "Library", "LaunchAgents", "dev.cohere.hc.coord.plist"),
			filepath.Join(home, "Library", "LaunchAgents", "dev.cohere.hc.witness.plist"),
			filepath.Join(home, "Library", "LaunchAgents", "dev.cohere.hc.worker.plist"),
		} {
			if _, err := os.Stat(forbidden); !os.IsNotExist(err) {
				t.Fatalf("desktop role must not generate service file %s", forbidden)
			}
		}
	})

	t.Run("custom target installs only selected skills", func(t *testing.T) {
		home := t.TempDir()
		herdrHome := filepath.Join(home, ".config", "herdr-app")
		binDir := t.TempDir()

		runInstall(t, home, herdrHome, binDir, "--target", "claude,codex")

		for _, p := range []string{
			filepath.Join(home, ".claude", "skills", "cohere-hc-panels", "SKILL.md"),
			filepath.Join(home, ".codex", "skills", "cohere-hc-panels", "SKILL.md"),
		} {
			if b, err := os.ReadFile(p); err != nil || len(b) == 0 {
				t.Fatalf("expected installed file %s, err=%v", p, err)
			}
		}
		if _, err := os.Stat(filepath.Join(home, ".grok", "skills", "cohere-hc-panels", "SKILL.md")); !os.IsNotExist(err) {
			t.Fatalf("did not expect grok skill to be installed for --target claude,codex")
		}
	})

	t.Run("no-install-skills skips skill installation", func(t *testing.T) {
		home := t.TempDir()
		herdrHome := filepath.Join(home, ".config", "herdr-app")
		binDir := t.TempDir()

		runInstall(t, home, herdrHome, binDir, "--no-install-skills")

		for _, link := range []string{
			filepath.Join(herdrHome, "mods", "cohere-hc"),
			filepath.Join(herdrHome, "layouts", "cohere-hc.json"),
		} {
			if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("expected symlink %s, err=%v", link, err)
			}
		}
		if _, err := os.Stat(filepath.Join(home, ".claude", "skills", "cohere-hc-panels", "SKILL.md")); !os.IsNotExist(err) {
			t.Fatalf("did not expect claude skill to be installed with --no-install-skills")
		}
	})
}

func TestInstallScriptCoordinatorServiceUnit(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	scriptPath, err := filepath.Abs(filepath.Join("..", "..", "scripts", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	goEnv := make([]string, 0, 3)
	for _, key := range []string{"GOPATH", "GOMODCACHE", "GOCACHE"} {
		if out, err := exec.Command("go", "env", key).Output(); err == nil {
			if val := strings.TrimSpace(string(out)); val != "" {
				goEnv = append(goEnv, key+"="+val)
			}
		}
	}

	home := t.TempDir()
	binDir := t.TempDir()
	stateDir := filepath.Join(home, "state")

	cmd := exec.Command("bash",
		scriptPath,
		"--role", "coordinator",
		"--bootstrap",
		"--advertise-http", "http://100.64.0.1:7420",
		"--no-install-skills",
		"--bin-dir", binDir,
		"--state-dir", stateDir,
	)
	env := append(os.Environ(), goEnv...)
	env = append(env, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install.sh --role coordinator failed: %v\n%s", err, string(out))
	}

	wantExec := binDir + "/cohere-hc coord serve --state-dir " + stateDir + " --advertise-http http://100.64.0.1:7420 --bootstrap"
	switch runtime.GOOS {
	case "linux":
		unitPath := filepath.Join(home, ".config", "systemd", "user", "cohere-hc-coord.service")
		raw, err := os.ReadFile(unitPath)
		if err != nil {
			t.Fatalf("read systemd unit %s: %v", unitPath, err)
		}
		unit := string(raw)
		for _, want := range []string{
			"ExecStart=" + wantExec,
			"Wants=network-online.target",
			`Environment="PATH=`,
		} {
			if !strings.Contains(unit, want) {
				t.Fatalf("expected systemd unit to contain %q, got:\n%s", want, unit)
			}
		}
		for _, forbidden := range []string{"127.0.0.1:7420", "--mode single", "--node-id"} {
			if strings.Contains(unit, forbidden) {
				t.Fatalf("systemd unit must not hardcode %q, got:\n%s", forbidden, unit)
			}
		}
	case "darwin":
		plistPath := filepath.Join(home, "Library", "LaunchAgents", "dev.cohere.hc.coord.plist")
		raw, err := os.ReadFile(plistPath)
		if err != nil {
			t.Fatalf("read launchd plist %s: %v", plistPath, err)
		}
		plist := string(raw)
		wantDarwin := `exec "` + binDir + `/cohere-hc" coord serve --state-dir "` + stateDir + `" --advertise-http http://100.64.0.1:7420 --bootstrap`
		if !strings.Contains(plist, wantDarwin) {
			t.Fatalf("expected launchd plist to contain %q, got:\n%s", wantDarwin, plist)
		}
		for _, forbidden := range []string{"127.0.0.1:7420", "--mode single", "--node-id"} {
			if strings.Contains(plist, forbidden) {
				t.Fatalf("launchd plist must not hardcode %q, got:\n%s", forbidden, plist)
			}
		}
	default:
		t.Skipf("unsupported OS %s", runtime.GOOS)
	}
}
