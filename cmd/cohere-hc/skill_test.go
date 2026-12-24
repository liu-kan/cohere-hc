package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
		filepath.Join(home, ".gemini", "config", "skills", "cohere-hc-panels", "SKILL.md"),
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
