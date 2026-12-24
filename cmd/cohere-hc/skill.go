package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	coherehc "github.com/liu-kan/cohere-hc"
)

const (
	agentsLocalStart = "<!-- cohere-hc-panels:start -->"
	agentsLocalEnd   = "<!-- cohere-hc-panels:end -->"
)

const agentsLocalSnippet = agentsLocalStart + `
## Cohere HC Multi-Node Agent Panel Coordination

This machine uses ` + "`cohere-hc`" + ` to coordinate coding agents across same-node and remote ` + "`herdr-core`" + ` (` + "`hc`" + `) panels.

- Run ` + "`cohere-hc --skill`" + ` for the full agent coordination manual.
- Inspect online nodes and live panels with ` + "`cohere-hc host ls`" + ` and ` + "`cohere-hc panel ls`" + `.
- Launch interactive sub-agents on any node with ` + "`cohere-hc panel spawn`" + ` (or ` + "`cohere-hc panel call --spawn-argv '[\"claude\"]' --auto-reply=true`" + ` so results automatically route back to ` + "`$HC_TERMINAL_ID`" + `).
- Wait cleanly without ` + "`sleep`" + ` via ` + "`cohere-hc panel wait <call_id>`" + `.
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
	target := fsFlags.String("target", "all", "Comma-separated targets: all,claude,codex,gemini,agents,herdr-templates,herdr-agents-local")
	homeOverride := fsFlags.String("home", "", "Override target home directory (default $HOME)")
	if err := fsFlags.Parse(args[1:]); err != nil {
		return err
	}

	homeDir := *homeOverride
	if homeDir == "" {
		var err error
		homeDir, err = os.UserHomeDir()
		if err != nil || homeDir == "" {
			return errors.New("cannot determine user home directory")
		}
	}

	selected := parseSkillTargets(*target)
	if len(selected) == 0 {
		return errors.New("no valid skill targets selected")
	}

	installed := make([]string, 0, 8)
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
	if selected["gemini"] {
		if err := writeSkillFile(filepath.Join(homeDir, ".gemini", "config", "skills", "cohere-hc-panels", "SKILL.md")); err != nil {
			return err
		}
	}
	if selected["agents"] {
		if err := writeSkillFile(filepath.Join(homeDir, ".agents", "skills", "cohere-hc-panels", "SKILL.md")); err != nil {
			return err
		}
	}

	if selected["herdr-templates"] {
		cfgBase := filepath.Join(homeDir, ".config")
		if *homeOverride == "" {
			if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
				cfgBase = xdg
			}
		}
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

func parseSkillTargets(spec string) map[string]bool {
	allKeys := []string{"claude", "codex", "gemini", "agents", "herdr-templates", "herdr-agents-local"}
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
