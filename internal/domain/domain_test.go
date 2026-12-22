package domain

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseLogicalURI(t *testing.T) {
	u, err := ParseLogicalURI("lab/papers:study/input.csv")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if u.DomainID != "lab" || u.RootID != "papers" || u.RelPath != "study/input.csv" {
		t.Fatalf("unexpected parsed uri: %+v", u)
	}
	if u.String() != "lab/papers:study/input.csv" {
		t.Fatalf("unexpected string: %s", u.String())
	}

	bad := []string{
		"",
		"lab",
		"lab/papers:/etc/passwd",
		"lab/papers:../secret.csv",
		"lab/papers:a/../b.csv",
		"lab/papers:a//b.csv",
		"lab/papers:a\\b.csv",
		"lab/papers:a:b",
		" lab/papers:a.csv",
	}
	for _, raw := range bad {
		if _, err := ParseLogicalURI(raw); !errors.Is(err, ErrInvalidLogicalURI) {
			t.Errorf("expected ErrInvalidLogicalURI for %q, got %v", raw, err)
		}
	}
}

func TestMountVerificationAndSymlinkEscape(t *testing.T) {
	base := t.TempDir()
	mountDir := filepath.Join(base, "mnt")
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(mountDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Empty mount must fail and never create directories.
	m := HostMount{HostID: "h1", DomainID: "lab", RootID: "data", LocalPath: mountDir, RWMode: "rw"}
	if err := VerifyLocalMount(m); !errors.Is(err, ErrMountEmpty) {
		t.Fatalf("expected ErrMountEmpty, got %v", err)
	}

	// Non-existent mount must fail without mkdir.
	missing := filepath.Join(base, "missing")
	mMissing := HostMount{HostID: "h1", DomainID: "lab", RootID: "data", LocalPath: missing, RWMode: "rw"}
	if err := VerifyLocalMount(mMissing); !errors.Is(err, ErrMountNotFound) {
		t.Fatalf("expected ErrMountNotFound, got %v", err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("missing mount directory must never be auto-created")
	}

	// Create sentinel file inside mount.
	sentinelPath := filepath.Join(mountDir, ".cohere-sentinel")
	if err := os.WriteFile(sentinelPath, []byte("lab-sentinel-v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sha, err := FileSHA256(sentinelPath)
	if err != nil {
		t.Fatal(err)
	}
	m.SentinelRelPath = ".cohere-sentinel"
	m.SentinelSHA256 = sha
	if err := VerifyLocalMount(m); err != nil {
		t.Fatalf("expected valid mount, got %v", err)
	}

	// Wrong sentinel SHA must fail.
	mBadSHA := m
	mBadSHA.SentinelSHA256 = strings.Repeat("0", 64)
	if err := VerifyLocalMount(mBadSHA); !errors.Is(err, ErrSentinelMismatch) {
		t.Fatalf("expected ErrSentinelMismatch, got %v", err)
	}

	// Symlink escape detection (existing file).
	secretFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(secretFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(mountDir, "escape.txt")
	if err := os.Symlink(secretFile, escapeLink); err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyPathWithinMount(mountDir, escapeLink, true); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("expected ErrPathEscape for file symlink, got %v", err)
	}

	// Symlink escape detection for non-existent future output through symlinked directory.
	escapeDirLink := filepath.Join(mountDir, "escape_dir")
	if err := os.Symlink(outsideDir, escapeDirLink); err != nil {
		t.Fatal(err)
	}
	futureEscape := filepath.Join(escapeDirLink, "sub", "out.csv")
	if _, err := VerifyPathWithinMount(mountDir, futureEscape, false); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("expected ErrPathEscape for future path under symlink dir, got %v", err)
	}

	// Valid future path inside mount succeeds.
	futureOK := filepath.Join(mountDir, "results", "report.md")
	if _, err := VerifyPathWithinMount(mountDir, futureOK, false); err != nil {
		t.Fatalf("expected valid future path inside mount, got %v", err)
	}
}

func TestValidateAndNormalizePlan(t *testing.T) {
	proj := Project{
		ID:            "p1",
		AllowedHosts:  []string{"host-b", "host-c"},
		AllowedModels: []string{"claude-sonnet", "local-llm"},
	}

	// Valid diamond DAG with sensitivity propagation.
	tasks := []Task{
		{
			ID:           "t1",
			Command:      []string{"python3", "analyze.py"},
			Inputs:       []TaskInput{{URI: "lab/data:raw.csv", Restricted: true, Required: true}},
			Outputs:      []TaskOutput{{URI: "lab/data:clean.csv", Required: true}},
			ModelService: "local-llm",
		},
		{
			ID:      "t2",
			Command: []string{"python3", "summarize.py"},
			Inputs:  []TaskInput{{URI: "lab/data:clean.csv", UpstreamTaskID: "t1", Required: true}},
			Outputs: []TaskOutput{{URI: "lab/data:report.md", Required: true}},
		},
	}
	deps := []TaskDep{{TaskID: "t2", UpstreamTaskID: "t1"}}

	norm, err := ValidateAndNormalizePlan(proj, tasks, deps)
	if err != nil {
		t.Fatalf("expected valid plan, got %v", err)
	}
	if !norm[0].Restricted || !norm[1].Restricted {
		t.Fatalf("expected restricted flag to propagate downstream: %+v", norm)
	}

	// Cycle detection.
	cycleDeps := []TaskDep{
		{TaskID: "t2", UpstreamTaskID: "t1"},
		{TaskID: "t1", UpstreamTaskID: "t2"},
	}
	if _, err := ValidateAndNormalizePlan(proj, tasks, cycleDeps); !errors.Is(err, ErrDAGCycle) {
		t.Fatalf("expected ErrDAGCycle, got %v", err)
	}

	// Multiple writers conflict.
	conflictTasks := []Task{
		{ID: "a", Command: []string{"echo"}, Outputs: []TaskOutput{{URI: "lab/data:same.csv"}}},
		{ID: "b", Command: []string{"echo"}, Outputs: []TaskOutput{{URI: "lab/data:same.csv"}}},
	}
	if _, err := ValidateAndNormalizePlan(proj, conflictTasks, nil); !errors.Is(err, ErrOutputConflict) {
		t.Fatalf("expected ErrOutputConflict, got %v", err)
	}

	// Model policy violation.
	badModel := []Task{
		{ID: "a", Command: []string{"echo"}, ModelService: "unapproved-cloud-model"},
	}
	if _, err := ValidateAndNormalizePlan(proj, badModel, nil); !errors.Is(err, ErrModelPolicyDenied) {
		t.Fatalf("expected ErrModelPolicyDenied, got %v", err)
	}

	// Host whitelist widening violation.
	badHost := []Task{
		{ID: "a", Command: []string{"echo"}, AllowedHosts: []string{"host-a"}},
	}
	if _, err := ValidateAndNormalizePlan(proj, badHost, nil); !errors.Is(err, ErrHostPolicyViolation) {
		t.Fatalf("expected ErrHostPolicyViolation, got %v", err)
	}
}
