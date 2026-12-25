package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	coherehc "github.com/liu-kan/cohere-hc"
	"github.com/liu-kan/cohere-hc/internal/api"
	"github.com/liu-kan/cohere-hc/internal/domain"
)

const (
	agentsLocalStart = "<!-- cohere-hc-panels:start -->"
	agentsLocalEnd   = "<!-- cohere-hc-panels:end -->"
)

const agentsLocalSnippet = agentsLocalStart + `
## Cohere HC Multi-Node Agent Orchestration (Panel & NoPanel)

This machine uses ` + "`cohere-hc`" + ` to coordinate coding agents across **in-node** and **cross-node** ` + "`herdr-core`" + ` (` + "`hc`" + `) hosts in both **Panel** and **NoPanel** modes.

- Run ` + "`cohere-hc --skill`" + ` for the full agent coordination manual.
- Inspect online nodes and live panels with ` + "`cohere-hc host ls`" + ` and ` + "`cohere-hc panel ls`" + ` (omit ` + "`--host`" + ` or pass ` + "`self`" + ` for this node; pass a host name or ` + "`core.id`" + ` for another node).
- **Panel mode** (interactive, optionally visible with ` + "`--space <id>`" + `): ` + "`cohere-hc panel spawn`" + ` or ` + "`cohere-hc panel call --to-host <id> --result-file auto --prompt \"...\" -- claude`" + `.
- **NoPanel mode** (headless background, zero window clutter): ` + "`cohere-hc panel call --no-panel --auto-clean --result-file auto --wait --prompt \"...\" -- claude`" + ` or one-shot ` + "`cohere-hc panel exec [--host <name|self>] [--raw] -- <argv...>`" + `.
- **Pull-first status & wait**: ` + "`cohere-hc panel call`" + ` defaults to ` + "`--auto-reply=false`" + ` so results stay out of your stdin. Check live progress with ` + "`cohere-hc panel status <call_id>`" + ` and wait without ` + "`sleep`" + ` via ` + "`cohere-hc panel wait <call_id>`" + ` or ` + "`cohere-hc panel wait --children any|all --timeout 60s`" + ` (check-in timeout exits 0 with ` + "`should_wait: true`" + `).
- **Child reporting**: spawned sub-agents receive ` + "`$COHERE_CALL_ID`" + ` and report clean conclusions via ` + "`cohere-hc panel reply --text \"...\"`" + ` (or ` + "`--file <path>`" + ` / ` + "`--blocked \"<reason>\"`" + `).
- Never use ` + "`--force`" + ` to bypass a ` + "`blocked`" + ` permission prompt; inspect with ` + "`cohere-hc panel read`" + ` and alert the human operator.
` + agentsLocalEnd

func cmdSkill(args []string) error {
	if len(args) == 0 || args[0] == "show" || args[0] == "print" {
		fmt.Print(coherehc.SkillMarkdown)
		return nil
	}
	if args[0] != "install" {
		return fmt.Errorf("unknown skill subcommand %q (usage: cohere-hc skill [show|install ...])", args[0])
	}

	fsFlags := flag.NewFlagSet("skill install", flag.ContinueOnError)
	target := fsFlags.String("target", "all", "Comma-separated targets: all,claude,codex,grok,copilot,gemini,antigravity,pi,opencode,cursor,agents,herdr-templates,herdr-agents-local")
	homeOverride := fsFlags.String("home", "", "Override target home directory for local install (default $HOME)")
	hostFlag := fsFlags.String("host", "", "Install remotely on a managed host (<id|name>) or all online hosts (all)")
	withAgentCfg := fsFlags.Bool("with-agent-config", true, "When installing with --host, also write scoped ~/.config/cohere-hc/agent.json (0600)")
	agentTokenFlag := fsFlags.String("agent-token", "", "Explicit agent_token for remote agent.json (default reads <state-dir>/tokens.json)")
	stateDir := fsFlags.String("state-dir", api.DefaultStateDir(), "Local coordinator state directory containing tokens.json")
	if err := fsFlags.Parse(args[1:]); err != nil {
		return err
	}

	selected := parseSkillTargets(*target)
	if len(selected) == 0 {
		return errors.New("no valid skill targets selected")
	}

	if strings.TrimSpace(*hostFlag) != "" {
		return installSkillsRemote(context.Background(), *hostFlag, selected, *withAgentCfg, *agentTokenFlag, *stateDir)
	}

	homeDir := *homeOverride
	if homeDir == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil || homeDir == "" {
			return errors.New("cannot determine user home directory")
		}
	}

	installed := make([]string, 0, 10)
	writeSkillFile := func(dst string) error {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, []byte(coherehc.SkillMarkdown), 0o644); err != nil {
			return err
		}
		installed = append(installed, dst)
		return nil
	}

	cfgBase := filepath.Join(homeDir, ".config")
	if *homeOverride == "" {
		if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
			cfgBase = xdg
		}
	}

	if selected["claude"] {
		if err := writeSkillFile(filepath.Join(homeDir, ".claude", "skills", "cohere-hc-panels", "SKILL.md")); err != nil {
			return err
		}
	}
	if selected["codex"] {
		if err := writeSkillFile(filepath.Join(homeDir, ".codex", "skills", "cohere-hc-panels", "SKILL.md")); err != nil {
			return err
		}
	}
	if selected["grok"] {
		if err := writeSkillFile(filepath.Join(homeDir, ".grok", "skills", "cohere-hc-panels", "SKILL.md")); err != nil {
			return err
		}
	}
	if selected["copilot"] {
		if err := writeSkillFile(filepath.Join(homeDir, ".copilot", "skills", "cohere-hc-panels", "SKILL.md")); err != nil {
			return err
		}
	}
	if selected["gemini"] {
		if err := writeSkillFile(filepath.Join(homeDir, ".gemini", "skills", "cohere-hc-panels", "SKILL.md")); err != nil {
			return err
		}
	}
	if selected["antigravity"] {
		if err := writeSkillFile(filepath.Join(homeDir, ".gemini", "config", "skills", "cohere-hc-panels", "SKILL.md")); err != nil {
			return err
		}
	}
	if selected["pi"] {
		if err := writeSkillFile(filepath.Join(homeDir, ".pi", "agent", "skills", "cohere-hc-panels", "SKILL.md")); err != nil {
			return err
		}
	}
	if selected["opencode"] {
		if err := writeSkillFile(filepath.Join(cfgBase, "opencode", "skills", "cohere-hc-panels", "SKILL.md")); err != nil {
			return err
		}
	}
	if selected["cursor"] {
		if err := writeSkillFile(filepath.Join(homeDir, ".cursor", "skills", "cohere-hc-panels", "SKILL.md")); err != nil {
			return err
		}
	}
	if selected["agents"] {
		if err := writeSkillFile(filepath.Join(homeDir, ".agents", "skills", "cohere-hc-panels", "SKILL.md")); err != nil {
			return err
		}
	}

	if selected["herdr-templates"] {
		tplDir := filepath.Join(cfgBase, "herdr-core", "templates")
		if err := os.MkdirAll(tplDir, 0o755); err != nil {
			return err
		}
		entries, err := fs.ReadDir(coherehc.HerdrTemplatesFS, "herdr/templates")
		if err != nil {
			return err
		}
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			data, err := fs.ReadFile(coherehc.HerdrTemplatesFS, "herdr/templates/"+ent.Name())
			if err != nil {
				return err
			}
			dst := filepath.Join(tplDir, ent.Name())
			if err := os.WriteFile(dst, data, 0o644); err != nil {
				return err
			}
			installed = append(installed, dst)
		}
	}

	if selected["herdr-agents-local"] {
		appHome := filepath.Join(homeDir, ".config", "herdr-app")
		if *homeOverride == "" {
			if v := os.Getenv("HERDR_APP_HOME"); v != "" {
				appHome = v
			} else if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
				appHome = filepath.Join(xdg, "herdr-app")
			}
		}
		agentsLocalPath := filepath.Join(appHome, "AGENTS.local.md")
		if err := upsertMarkedBlock(agentsLocalPath, agentsLocalStart, agentsLocalEnd, agentsLocalSnippet); err != nil {
			return err
		}
		installed = append(installed, agentsLocalPath)
	}

	return printJSON(map[string]any{
		"ok":        true,
		"installed": installed,
	})
}

func installSkillsRemote(ctx context.Context, hostSpec string, selected map[string]bool, withAgentCfg bool, explicitAgentToken, stateDir string) error {
	cfg, err := api.LoadClientConfig("")
	if err != nil {
		return err
	}
	cli := api.NewClient(cfg)

	snap, err := cli.Snapshot(ctx, "", 1, 0)
	if err != nil {
		return err
	}
	spec := strings.TrimSpace(hostSpec)
	var targets []domain.Host
	if strings.EqualFold(spec, "all") {
		for _, h := range snap.Hosts {
			if h.Online {
				targets = append(targets, h)
			}
		}
		if len(targets) == 0 {
			return errors.New("no online hosts found for remote skill install")
		}
	} else {
		matched := matchRemoteHost(snap.Hosts, spec)
		if matched == nil {
			return fmt.Errorf("host %q not found in coordinator snapshot", spec)
		}
		targets = []domain.Host{*matched}
	}

	agentToken := strings.TrimSpace(explicitAgentToken)
	if agentToken == "" {
		tokPath := filepath.Join(stateDir, "tokens.json")
		if raw, rErr := os.ReadFile(tokPath); rErr == nil {
			var tok api.ServerTokens
			if json.Unmarshal(raw, &tok) == nil && tok.AgentToken != "" {
				agentToken = tok.AgentToken
			}
		}
	}
	if agentToken == "" && cfg.Role == domain.RoleAgent {
		agentToken = cfg.Token
	}

	templates := map[string]string{}
	if selected["herdr-templates"] {
		entries, err := fs.ReadDir(coherehc.HerdrTemplatesFS, "herdr/templates")
		if err != nil {
			return err
		}
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			data, err := fs.ReadFile(coherehc.HerdrTemplatesFS, "herdr/templates/"+ent.Name())
			if err != nil {
				return err
			}
			templates[ent.Name()] = string(data)
		}
	}

	relSkillPaths := make([]string, 0, 9)
	if selected["claude"] {
		relSkillPaths = append(relSkillPaths, ".claude/skills/cohere-hc-panels/SKILL.md")
	}
	if selected["codex"] {
		relSkillPaths = append(relSkillPaths, ".codex/skills/cohere-hc-panels/SKILL.md")
	}
	if selected["grok"] {
		relSkillPaths = append(relSkillPaths, ".grok/skills/cohere-hc-panels/SKILL.md")
	}
	if selected["copilot"] {
		relSkillPaths = append(relSkillPaths, ".copilot/skills/cohere-hc-panels/SKILL.md")
	}
	if selected["gemini"] {
		relSkillPaths = append(relSkillPaths, ".gemini/skills/cohere-hc-panels/SKILL.md")
	}
	if selected["antigravity"] {
		relSkillPaths = append(relSkillPaths, ".gemini/config/skills/cohere-hc-panels/SKILL.md")
	}
	if selected["pi"] {
		relSkillPaths = append(relSkillPaths, ".pi/agent/skills/cohere-hc-panels/SKILL.md")
	}
	if selected["cursor"] {
		relSkillPaths = append(relSkillPaths, ".cursor/skills/cohere-hc-panels/SKILL.md")
	}
	if selected["agents"] {
		relSkillPaths = append(relSkillPaths, ".agents/skills/cohere-hc-panels/SKILL.md")
	}

	const pyScript = `
import json, os, sys
payload = json.loads(sys.argv[1])
home = os.path.expanduser("~")
installed = []

def write_file(path, content, mode=0o644):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        f.write(content)
    os.chmod(path, mode)
    installed.append(path)

for rel in payload.get("skill_paths", []):
    write_file(os.path.join(home, rel), payload["skill_md"], 0o644)

if payload.get("install_opencode"):
    cfg_base = os.environ.get("XDG_CONFIG_HOME") or os.path.join(home, ".config")
    write_file(os.path.join(cfg_base, "opencode", "skills", "cohere-hc-panels", "SKILL.md"), payload["skill_md"], 0o644)

tpls = payload.get("templates", {})
if tpls:
    cfg_base = os.environ.get("XDG_CONFIG_HOME") or os.path.join(home, ".config")
    tpl_dir = os.path.join(cfg_base, "herdr-core", "templates")
    for name, body in tpls.items():
        write_file(os.path.join(tpl_dir, name), body, 0o644)

if payload.get("agents_local_block"):
    app_home = os.environ.get("HERDR_APP_HOME") or os.path.join(os.environ.get("XDG_CONFIG_HOME") or os.path.join(home, ".config"), "herdr-app")
    al_path = os.path.join(app_home, "AGENTS.local.md")
    start = payload["agents_local_start"]
    end = payload["agents_local_end"]
    block = payload["agents_local_block"]
    existing = ""
    if os.path.exists(al_path):
        with open(al_path, "r", encoding="utf-8") as f:
            existing = f.read()
    if start in existing:
        s_idx = existing.index(start)
        e_idx = existing.find(end, s_idx)
        if e_idx >= 0:
            updated = existing[:s_idx] + block + existing[e_idx + len(end):]
        else:
            updated = existing.rstrip("\n") + "\n\n" + block + "\n"
    elif existing.strip() == "":
        updated = block + "\n"
    else:
        updated = existing.rstrip("\n") + "\n\n" + block + "\n"
    write_file(al_path, updated, 0o644)

agent_cfg = payload.get("agent_config")
if agent_cfg:
    cfg_base = os.environ.get("XDG_CONFIG_HOME") or os.path.join(home, ".config")
    cfg_dir = os.path.join(cfg_base, "cohere-hc")
    os.makedirs(cfg_dir, exist_ok=True)
    os.chmod(cfg_dir, 0o700)
    write_file(os.path.join(cfg_dir, "agent.json"), json.dumps(agent_cfg, indent=2) + "\n", 0o600)

print(json.dumps({"installed": installed}))
`

	hostResults := make([]map[string]any, 0, len(targets))
	allOK := true
	eps := cfg.Endpoints()
	for _, h := range targets {
		payload := map[string]any{
			"skill_paths":      relSkillPaths,
			"install_opencode": selected["opencode"],
			"skill_md":         coherehc.SkillMarkdown,
			"templates":        templates,
		}
		if selected["herdr-agents-local"] {
			payload["agents_local_start"] = agentsLocalStart
			payload["agents_local_end"] = agentsLocalEnd
			payload["agents_local_block"] = agentsLocalSnippet
		}
		if withAgentCfg && agentToken != "" && len(eps) > 0 {
			actor := "agent-" + strings.TrimSpace(h.Name)
			if actor == "agent-" {
				actor = "agent-" + h.ID
			}
			payload["agent_config"] = api.ClientConfig{
				CoordinatorURL:  eps[0],
				CoordinatorURLs: eps,
				Token:           agentToken,
				Role:            domain.RoleAgent,
				ActorName:       actor,
			}
		}
		rawPayload, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		resp, err := cli.Command(ctx, "", "panel.exec", api.ExecPanelRequest{
			HostID:     h.ID,
			Argv:       []string{"python3", "-c", pyScript, string(rawPayload)},
			TimeoutSec: 60,
		})
		if err != nil {
			allOK = false
			hostResults = append(hostResults, map[string]any{"host_id": h.ID, "host_name": h.Name, "ok": false, "error": err.Error()})
			continue
		}
		var execRes api.ExecPanelResult
		if err := json.Unmarshal(resp.Result, &execRes); err != nil {
			allOK = false
			hostResults = append(hostResults, map[string]any{"host_id": h.ID, "host_name": h.Name, "ok": false, "error": err.Error()})
			continue
		}
		if execRes.ExitCode != 0 {
			allOK = false
			hostResults = append(hostResults, map[string]any{"host_id": h.ID, "host_name": h.Name, "ok": false, "exit_code": execRes.ExitCode, "stderr": execRes.Stderr})
			continue
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(execRes.Stdout), &out)
		entry := map[string]any{"host_id": h.ID, "host_name": h.Name, "ok": true, "installed": out["installed"]}
		if withAgentCfg && agentToken == "" {
			entry["agent_config_skipped"] = "no agent_token found (pass --agent-token or run on coordinator with tokens.json)"
		}
		hostResults = append(hostResults, entry)
	}

	if err := printJSON(map[string]any{
		"ok":    allOK,
		"hosts": hostResults,
	}); err != nil {
		return err
	}
	if !allOK {
		return errors.New("remote skill install failed on one or more hosts")
	}
	return nil
}

func matchRemoteHost(hosts []domain.Host, spec string) *domain.Host {
	for i := range hosts {
		if hosts[i].ID == spec {
			return &hosts[i]
		}
	}
	var matches []domain.Host
	for _, h := range hosts {
		if strings.EqualFold(h.Name, spec) {
			matches = append(matches, h)
		}
	}
	if len(matches) == 1 {
		return &matches[0]
	}
	if len(matches) > 1 {
		for i := range matches {
			if matches[i].Online {
				return &matches[i]
			}
		}
		return &matches[0]
	}
	if len(spec) >= 6 {
		lower := strings.ToLower(spec)
		for i := range hosts {
			if strings.HasPrefix(strings.ToLower(hosts[i].ID), lower) {
				return &hosts[i]
			}
		}
	}
	return nil
}

func parseSkillTargets(spec string) map[string]bool {
	allKeys := []string{"claude", "codex", "grok", "copilot", "gemini", "antigravity", "pi", "opencode", "cursor", "agents", "herdr-templates", "herdr-agents-local"}
	out := make(map[string]bool)
	for _, tok := range splitCSV(spec) {
		tok = strings.ToLower(tok)
		if tok == "all" {
			for _, k := range allKeys {
				out[k] = true
			}
			continue
		}
		for _, k := range allKeys {
			if tok == k {
				out[k] = true
			}
		}
	}
	return out
}

func upsertMarkedBlock(path, startMarker, endMarker, block string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	existingBytes, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	existing := string(existingBytes)
	var updated string
	if sIdx := strings.Index(existing, startMarker); sIdx >= 0 {
		if eIdx := strings.Index(existing[sIdx:], endMarker); eIdx >= 0 {
			endPos := sIdx + eIdx + len(endMarker)
			updated = existing[:sIdx] + block + existing[endPos:]
		} else {
			updated = strings.TrimRight(existing, "\n") + "\n\n" + block + "\n"
		}
	} else if strings.TrimSpace(existing) == "" {
		updated = block + "\n"
	} else {
		updated = strings.TrimRight(existing, "\n") + "\n\n" + block + "\n"
	}
	return os.WriteFile(path, []byte(updated), 0o644)
}
